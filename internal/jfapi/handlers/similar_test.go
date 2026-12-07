package handlers

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/sysadmin/blockbustr/internal/jfapi/dto"
)

// TestSimilarRanking checks /Items/{id}/Similar's order: shared genres
// first, then shared people and studios, then community rating. The item
// itself never comes back, and an episode or season answers with other
// series.
func TestSimilarRanking(t *testing.T) {
	h, d := newIntegrationServer(t)
	seedCaptureToken(t, d)

	movies, shows := uuid.New(), uuid.New()
	execSQL(t, `INSERT INTO libraries (id, name, kind, paths) VALUES ($1, 'Movies', 'movies', '{/m}'), ($2, 'Shows', 'tvshows', '{/s}')`, movies, shows)
	item := func(lib uuid.UUID, parent *uuid.UUID, typ, name string, rating float64) uuid.UUID {
		id := uuid.New()
		execSQL(t, `INSERT INTO items (id, library_id, parent_id, type, name, sort_name, community_rating, source_kind)
			VALUES ($1, $2, $3, $4, $5, lower($5), nullif($6, 0), 'virtual')`, id, lib, parent, typ, name, rating)
		return id
	}
	genre := func(it uuid.UUID, names ...string) {
		for _, n := range names {
			execSQL(t, `INSERT INTO genres (name) VALUES ($1) ON CONFLICT DO NOTHING`, n)
			execSQL(t, `INSERT INTO item_genres (item_id, genre_id) SELECT $1, id FROM genres WHERE name = $2`, it, n)
		}
	}
	person := uuid.New()
	execSQL(t, `INSERT INTO people (id, name) VALUES ($1, 'Shared Actor')`, person)
	actor := func(it uuid.UUID) {
		execSQL(t, `INSERT INTO item_people (item_id, person_id, kind) VALUES ($1, $2, 'Actor')`, it, person)
	}

	src := item(movies, nil, "Movie", "Source", 5)
	genre(src, "Action", "Drama")
	actor(src)
	twoGenres := item(movies, nil, "Movie", "Two Genres", 1)
	genre(twoGenres, "Action", "Drama")
	oneGenreActor := item(movies, nil, "Movie", "One Genre Actor", 2)
	genre(oneGenreActor, "Action")
	actor(oneGenreActor)
	oneGenreHigh := item(movies, nil, "Movie", "One Genre High", 9)
	genre(oneGenreHigh, "Drama")
	oneGenreLow := item(movies, nil, "Movie", "One Genre Low", 3)
	genre(oneGenreLow, "Drama")
	item(movies, nil, "Movie", "Nothing Shared", 10)

	series := item(shows, nil, "Series", "My Show", 7)
	genre(series, "Comedy")
	season := item(shows, &series, "Season", "Season 1", 0)
	episode := item(shows, &season, "Episode", "Pilot", 0)
	other := item(shows, nil, "Series", "Other Show", 6)
	genre(other, "Comedy")
	item(shows, nil, "Series", "Unrelated Show", 8)

	names := func(id uuid.UUID) string {
		t.Helper()
		rec := call(t, h, "GET", "/Items/"+dto.IDFromUUID(id).String()+"/Similar?limit=10", `MediaBrowser Token="`+captureToken+`"`, "")
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		var page struct {
			Items            []struct{ Name, Type string }
			TotalRecordCount int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, it := range page.Items {
			out = append(out, it.Name)
		}
		if page.TotalRecordCount != len(out) {
			t.Errorf("TotalRecordCount %d for %d items", page.TotalRecordCount, len(out))
		}
		return strings.Join(out, "|")
	}

	if got := names(src); got != "Two Genres|One Genre Actor|One Genre High|One Genre Low|Nothing Shared" {
		t.Errorf("movie similar: %s", got)
	}
	for _, id := range []uuid.UUID{series, season, episode} {
		if got := names(id); got != "Other Show|Unrelated Show" {
			t.Errorf("similar for %s: %s", id, got)
		}
	}
}
