package handlers

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sysadmin/blockbustr/internal/stremio"
)

// cleanupFixture: Cinemeta's popular catalogs and a rated movie catalog
// that also lists The Matrix, synced. Someone favourited The Matrix
// Reloaded and played an episode of Game of Thrones.
func cleanupFixture(t *testing.T) (sf *syncFixture, admin string, ids map[string]string) {
	t.Helper()
	sf = newSyncFixture(t)
	admin = `MediaBrowser Token="` + captureToken + `"`
	sf.f.extra = map[string][]map[string]any{
		"movie/imdbRating": {{"id": "tt0133093", "type": "movie", "name": "The Matrix", "releaseInfo": "1999"}},
	}
	if rec := call(t, sf.h, "POST", "/blockbustr/addons/"+sf.id+"/catalogs/movie/imdbRating", admin, `{"Enabled":true}`); rec.Code != 200 {
		t.Fatalf("enable: %d %s", rec.Code, rec.Body)
	}
	sf.syncAll(t)

	ids = map[string]string{}
	rows, err := testPool.Query(t.Context(), `SELECT name, replace(id::text, '-', '') FROM items
		WHERE canonical_key IS NOT NULL OR path = 'stremio:series:tt0944947:1:1'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, id string
		_ = rows.Scan(&name, &id)
		ids[name] = id
	}
	rows.Close()
	for _, n := range []string{"The Matrix", "The Matrix Reloaded", "The Matrix Resurrections", "Game of Thrones", "Winter Is Coming"} {
		if ids[n] == "" {
			t.Fatalf("no %q among %v", n, ids)
		}
	}
	if rec := call(t, sf.h, "POST", "/UserFavoriteItems/"+ids["The Matrix Reloaded"], admin, ""); rec.Code != 200 {
		t.Fatalf("favourite: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, sf.h, "POST", "/UserPlayedItems/"+ids["Winter Is Coming"], admin, ""); rec.Code != 200 {
		t.Fatalf("played: %d %s", rec.Code, rec.Body)
	}
	return sf, admin, ids
}

func cleanupCall(t *testing.T, sf *syncFixture, method, path, admin, body string) stremio.Cleanup {
	t.Helper()
	rec := call(t, sf.h, method, path, admin, body)
	if rec.Code != 200 {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	var c stremio.Cleanup
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// runCatalogJob starts the cleanup or reset at path (POST: 202) and waits
// for the background job, returning what it did.
func runCatalogJob(t *testing.T, sf *syncFixture, path, admin, body string) stremio.Cleanup {
	t.Helper()
	if rec := call(t, sf.h, "POST", path, admin, body); rec.Code != http.StatusAccepted {
		t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var st catalogJobStatus
		rec := call(t, sf.h, "GET", "/blockbustr/libraries/cleanup/status", admin, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if !st.Running {
			if st.Error != "" || st.Result == nil {
				t.Fatalf("job %s: error %q, result %v", st.Kind, st.Error, st.Result)
			}
			return *st.Result
		}
		if time.Now().After(deadline) {
			t.Fatal("job still running after 30 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func catalogLibraryCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM libraries WHERE kind = 'stremio'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCatalogCleanupLeftovers(t *testing.T) {
	sf, admin, ids := cleanupFixture(t)

	// The addon drops its popular catalogs (as when AIOStreams is
	// replaced): their libraries are switched off and left behind.
	if _, err := testPool.Exec(t.Context(), `DELETE FROM stremio_catalogs WHERE catalog_id = 'top'`); err != nil {
		t.Fatal(err)
	}
	sf.syncAll(t)
	if n := catalogLibraryCount(t); n != 3 {
		t.Fatalf("catalog libraries before: %d, want 3", n)
	}
	// A second copy of the played episode, in another library (a title
	// that changed home kept its old episode rows), favourited: folded
	// into the played one, history merged, instead of the move into one
	// library breaking items_library_path_key (2026-12-01, prod).
	const ep1 = "stremio:series:tt0944947:1:1"
	execSQL(t, `INSERT INTO items (library_id, parent_id, top_parent_id, type, name, sort_name, source_kind, path, stremio_ref)
		SELECT (SELECT l.id FROM libraries l WHERE l.kind = 'stremio' AND l.id <> e.library_id LIMIT 1),
		       e.parent_id, e.top_parent_id, 'Episode', e.name, e.sort_name, 'stremio', e.path, e.stremio_ref
		FROM items e WHERE e.path = $1`, ep1)
	execSQL(t, `INSERT INTO user_data (user_id, item_id, is_favorite)
		SELECT (SELECT user_id FROM user_data LIMIT 1), id, true
		FROM items WHERE path = $1 AND replace(id::text, '-', '') <> $2`, ep1, ids["Winter Is Coming"])

	// A sync running meanwhile doesn't lock the cleanup out: it waits for
	// the catalog being written, not the whole sync.
	done := make(chan error, 1)
	go func() { done <- sf.sync.SyncAll(t.Context()) }()
	cleanupCall(t, sf, "GET", "/blockbustr/libraries/cleanup", admin, "")
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The preview changes nothing.
	want := stremio.Cleanup{Libraries: []string{"Popular Movies", "Popular Shows"}, Titles: 1, Kept: 2}
	if got := cleanupCall(t, sf, "GET", "/blockbustr/libraries/cleanup", admin, ""); !slices.Equal(got.Libraries, want.Libraries) || got.Titles != want.Titles || got.Kept != want.Kept {
		t.Errorf("preview: %+v, want %+v", got, want)
	}
	if n := catalogLibraryCount(t); n != 3 {
		t.Fatalf("catalog libraries after the preview: %d, want 3", n)
	}

	if got := runCatalogJob(t, sf, "/blockbustr/libraries/cleanup", admin, ""); !slices.Equal(got.Libraries, want.Libraries) || got.Titles != want.Titles || got.Kept != want.Kept {
		t.Errorf("cleanup: %+v, want %+v", got, want)
	}
	if n := catalogLibraryCount(t); n != 1 {
		t.Errorf("catalog libraries after: %d, want the rated one", n)
	}

	// The Matrix stays in the rated library, the same item.
	views := sf.views(t)
	if len(views) != 1 {
		t.Fatalf("views: %v", views)
	}
	for _, v := range views {
		if got := sf.children(t, v.Id); len(got) != 1 || got[0].Id != ids["The Matrix"] {
			t.Errorf("rated library: %v", got)
		}
	}
	// The favourite and the played series are kept, with their state; the
	// title nobody watched is gone.
	var fav struct{ UserData struct{ IsFavorite bool } }
	getJSON(t, sf.h, "/Items/"+ids["The Matrix Reloaded"], &fav)
	if !fav.UserData.IsFavorite {
		t.Error("The Matrix Reloaded lost its favourite")
	}
	var ep struct {
		UserData struct{ Played, IsFavorite bool }
	}
	getJSON(t, sf.h, "/Items/"+ids["Winter Is Coming"], &ep)
	if !ep.UserData.Played || !ep.UserData.IsFavorite {
		t.Errorf("Winter Is Coming: %+v, want played (its own) and favourite (its copy's)", ep.UserData)
	}
	var copies int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM items WHERE path = $1`, ep1).Scan(&copies); err != nil || copies != 1 {
		t.Errorf("copies of the episode: %d (%v), want 1", copies, err)
	}
	var favs struct{ Items []viewItem }
	getJSON(t, sf.h, "/Items?Recursive=true&Filters=IsFavorite", &favs)
	// The episode's favourite came from its folded copy.
	if got := itemNames(favs.Items); !strings.Contains(got, "The Matrix Reloaded") || !strings.Contains(got, "Winter Is Coming") || len(favs.Items) != 2 {
		t.Errorf("favourites: %s", got)
	}
	if rec := call(t, sf.h, "GET", "/Items/"+ids["The Matrix Resurrections"], admin, ""); rec.Code != 404 {
		t.Errorf("unwatched title kept: %d", rec.Code)
	}

	// Nothing left to clean up.
	if got := cleanupCall(t, sf, "GET", "/blockbustr/libraries/cleanup", admin, ""); len(got.Libraries) != 0 || got.Titles != 0 {
		t.Errorf("second preview: %+v", got)
	}
}

func TestCatalogReset(t *testing.T) {
	sf, admin, ids := cleanupFixture(t)

	preview := cleanupCall(t, sf, "GET", "/blockbustr/libraries/reset", admin, "")
	if len(preview.Libraries) != 3 || preview.Titles != 4 || preview.History != 2 {
		t.Errorf("preview: %+v, want 3 libraries, 4 titles, 2 history", preview)
	}
	if n := catalogLibraryCount(t); n != 3 {
		t.Fatalf("catalog libraries after the preview: %d", n)
	}
	if rec := call(t, sf.h, "POST", "/blockbustr/libraries/reset", admin, `{}`); rec.Code != 400 {
		t.Errorf("reset without confirming: %d", rec.Code)
	}
	if got := runCatalogJob(t, sf, "/blockbustr/libraries/reset", admin, `{"Confirm":"DELETE CATALOGS"}`); got.Titles != 4 || got.History != 2 {
		t.Errorf("reset: %+v, want 4 titles, 2 history", got)
	}
	if n := catalogLibraryCount(t); n != 0 {
		t.Errorf("catalog libraries after the reset: %d", n)
	}
	var history int
	if err := testPool.QueryRow(t.Context(), `SELECT count(*) FROM user_data`).Scan(&history); err != nil || history != 0 {
		t.Errorf("user data after the reset: %d (%v)", history, err)
	}
	var users, addons int
	if err := testPool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM stremio_addons)`).Scan(&users, &addons); err != nil || users == 0 || addons != 1 {
		t.Errorf("users %d, addons %d (%v): the reset took them", users, addons, err)
	}

	// The next sync builds the enabled catalogs again, as new items.
	sf.syncAll(t)
	if n := catalogLibraryCount(t); n != 3 {
		t.Errorf("catalog libraries after syncing: %d, want 3", n)
	}
	if _, ok := sf.views(t)["Popular Movies"]; !ok {
		t.Errorf("views after syncing: %v", sf.views(t))
	}
	// Titles come back under their ids (from their IMDb ids), without the
	// history they had.
	var reloaded struct{ UserData struct{ IsFavorite bool } }
	getJSON(t, sf.h, "/Items/"+ids["The Matrix Reloaded"], &reloaded)
	if reloaded.UserData.IsFavorite {
		t.Error("The Matrix Reloaded is still a favourite after the reset")
	}
}
