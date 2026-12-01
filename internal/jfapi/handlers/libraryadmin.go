package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sysadmin/blockbustr/internal/auth"
	"github.com/sysadmin/blockbustr/internal/events"
	"github.com/sysadmin/blockbustr/internal/jfapi"
	"github.com/sysadmin/blockbustr/internal/jfapi/dto"
	"github.com/sysadmin/blockbustr/internal/library"
	"github.com/sysadmin/blockbustr/internal/store/pg/db"
	"github.com/sysadmin/blockbustr/internal/stremio"
)

// The admin's Libraries page: every enabled library in the order users
// get them, which the admin changes, hides from all users, or (a Stremio
// catalog library) renames. Libraries are named by their folder's item id,
// what clients and the admin UI know.

func (a *api) registerLibraryAdmin(rt *jfapi.Router) {
	rt.Get("/blockbustr/libraries", a.requireAdmin(a.listLibraries))
	rt.Post("/blockbustr/libraries/order", a.requireAdmin(a.orderLibraries))
	rt.Post("/blockbustr/libraries/{folderId}", a.requireAdmin(a.updateLibrary))
	if a.CatalogSync != nil {
		rt.Get("/blockbustr/libraries/cleanup", a.requireAdmin(a.catalogCleanup(false)))
		rt.Get("/blockbustr/libraries/cleanup/status", a.requireAdmin(a.catalogJobStatus))
		rt.Post("/blockbustr/libraries/cleanup", a.requireAdmin(a.catalogCleanup(true)))
		rt.Get("/blockbustr/libraries/reset", a.requireAdmin(a.catalogReset(false)))
		rt.Post("/blockbustr/libraries/reset", a.requireAdmin(a.catalogReset(true)))
	}
}

// CatalogSyncer is stremio.Syncer as the handlers use it.
type CatalogSyncer interface {
	Trigger()
	CleanupLeftovers(ctx context.Context, dryRun bool) (stremio.Cleanup, error)
	ResetCatalogs(ctx context.Context, dryRun bool) (stremio.Cleanup, error)
}

// catalogCleanup serves /blockbustr/libraries/cleanup: GET reports what
// deleting the catalog libraries of removed addons and catalogs would do,
// POST starts it (stremio.Syncer.CleanupLeftovers) as a background job.
// Watched titles are kept.
func (a *api) catalogCleanup(apply bool) func(http.ResponseWriter, *http.Request, auth.Session) {
	return func(w http.ResponseWriter, r *http.Request, _ auth.Session) {
		if apply {
			a.startCatalogJob(w, r, "cleanup", a.CatalogSync.CleanupLeftovers)
			return
		}
		res, err := a.CatalogSync.CleanupLeftovers(r.Context(), true)
		a.writeCleanup(w, r, res, err)
	}
}

// resetConfirm is the body POST /blockbustr/libraries/reset needs: the
// reset deletes watch history, so a stray request mustn't do it.
const resetConfirm = "DELETE CATALOGS"

// catalogReset serves /blockbustr/libraries/reset: GET reports what
// deleting every catalog library, its titles and their watch history would
// do, POST {"Confirm": "DELETE CATALOGS"} starts it as a background job,
// which then re-syncs the enabled catalogs (stremio.Syncer.ResetCatalogs).
func (a *api) catalogReset(apply bool) func(http.ResponseWriter, *http.Request, auth.Session) {
	return func(w http.ResponseWriter, r *http.Request, _ auth.Session) {
		if apply {
			var body struct{ Confirm string }
			if err := jfapi.DecodeJSON(w, r, &body); err != nil || body.Confirm != resetConfirm {
				jfapi.WriteJSON(w, r, http.StatusBadRequest, map[string]string{"Error": `body must be {"Confirm": "` + resetConfirm + `"}`})
				return
			}
			a.startCatalogJob(w, r, "reset", a.CatalogSync.ResetCatalogs)
			return
		}
		res, err := a.CatalogSync.ResetCatalogs(r.Context(), true)
		a.writeCleanup(w, r, res, err)
	}
}

func (a *api) writeCleanup(w http.ResponseWriter, r *http.Request, res stremio.Cleanup, err error) {
	switch {
	case errors.Is(err, stremio.ErrSyncRunning):
		jfapi.WriteJSON(w, r, http.StatusConflict, map[string]string{"Error": "a catalog sync is busy; try again in a minute"})
		return
	case err != nil:
		a.internalError(w, r, err)
		return
	}
	if res.Libraries == nil {
		res.Libraries = []string{}
	}
	jfapi.WriteJSON(w, r, http.StatusOK, res)
}

// catalogJob is the cleanup or reset running, or the last one that ran.
// They run in the background: on a large database they take minutes,
// longer than a proxy (Cloudflare: 100 s) waits for an answer, and a
// request cut off would cancel the transaction and undo it all.
type catalogJob struct {
	mu     sync.Mutex
	status catalogJobStatus
}

// catalogJobStatus is GET /blockbustr/libraries/cleanup/status.
type catalogJobStatus struct {
	Kind     string // "cleanup" or "reset"; "" before the first job
	Running  bool
	Started  *time.Time       `json:",omitempty"`
	Finished *time.Time       `json:",omitempty"`
	Result   *stremio.Cleanup `json:",omitempty"`
	Error    string           `json:",omitempty"`
}

func (a *api) catalogJobStatus(w http.ResponseWriter, r *http.Request, _ auth.Session) {
	a.catalogJob.mu.Lock()
	st := a.catalogJob.status
	a.catalogJob.mu.Unlock()
	jfapi.WriteJSON(w, r, http.StatusOK, st)
}

// startCatalogJob runs run as the background job kind, answering 202 with
// its status, or 409 while another runs.
func (a *api) startCatalogJob(w http.ResponseWriter, r *http.Request, kind string, run func(context.Context, bool) (stremio.Cleanup, error)) {
	j := &a.catalogJob
	j.mu.Lock()
	if j.status.Running {
		j.mu.Unlock()
		jfapi.WriteJSON(w, r, http.StatusConflict, map[string]string{"Error": "a catalog " + j.status.Kind + " is already running"})
		return
	}
	now := time.Now()
	j.status = catalogJobStatus{Kind: kind, Running: true, Started: &now}
	st := j.status
	j.mu.Unlock()

	// Not the request's context: the job outlives the request.
	ctx := context.WithoutCancel(r.Context())
	go func() {
		res, err := run(ctx, false)
		if res.Libraries == nil {
			res.Libraries = []string{}
		}
		done := time.Now()
		j.mu.Lock()
		j.status.Running, j.status.Finished = false, &done
		if err != nil {
			j.status.Error = err.Error()
			if errors.Is(err, stremio.ErrSyncRunning) {
				j.status.Error = "a catalog sync is busy; try again in a minute"
			}
			a.Log.ErrorContext(ctx, "catalog "+kind+" failed", "err", err)
		} else {
			j.status.Result = &res
		}
		j.mu.Unlock()
	}()
	jfapi.WriteJSON(w, r, http.StatusAccepted, st)
}

// adminLibrary is one row of GET /blockbustr/libraries.
type adminLibrary struct {
	Id             string
	Name           string
	CollectionType string
	Locations      []string
	Catalog        bool // a Stremio catalog library: renamable here
	Hidden         bool
}

func (a *api) listLibraries(w http.ResponseWriter, r *http.Request, _ auth.Session) {
	fs, err := a.folders(r, nil)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	out := make([]adminLibrary, len(fs))
	for i, f := range fs {
		out[i] = adminLibrary{
			Id: dto.IDFromUUID(f.row.ID).String(), Name: f.row.Name, CollectionType: f.row.Kind,
			Locations: append([]string{}, f.row.Paths...), Catalog: len(f.row.Paths) == 0, Hidden: f.row.Hidden,
		}
	}
	jfapi.WriteJSON(w, r, http.StatusOK, out)
}

// orderLibraries serves POST /blockbustr/libraries/order {"Ids": [...]}:
// the libraries in that order, first to last (a user's own order, from
// their app's settings, still comes first for them).
func (a *api) orderLibraries(w http.ResponseWriter, r *http.Request, _ auth.Session) {
	var body struct{ Ids []string }
	if err := jfapi.DecodeJSON(w, r, &body); err != nil || len(body.Ids) == 0 {
		jfapi.WriteJSON(w, r, http.StatusBadRequest, map[string]string{"Error": "a JSON body with Ids"})
		return
	}
	ids := make([]uuid.UUID, len(body.Ids))
	for i, s := range body.Ids {
		id, err := dto.ParseID(s)
		if err != nil {
			jfapi.WriteJSON(w, r, http.StatusBadRequest, map[string]string{"Error": "not a library id: " + s})
			return
		}
		ids[i] = id.UUID()
	}
	libs, err := a.Queries.SetLibraryOrder(r.Context(), ids)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	a.librariesChanged(r, libs, ids)
	noContent(w)
}

// updateLibrary serves POST /blockbustr/libraries/{folderId} with Name
// and/or Hidden. Hidden takes any library out of every user's views and
// Latest rows (it keeps syncing, and stays searchable). Name renames a
// Stremio catalog library, the name clients show (its folder is renamed
// with it); libraries from config.yaml are named there: 404. A name
// another library has: 409.
func (a *api) updateLibrary(w http.ResponseWriter, r *http.Request, _ auth.Session) {
	id, err := dto.ParseID(jfapi.URLParam(r, "folderId"))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body struct {
		Name   *string
		Hidden *bool
	}
	if err := jfapi.DecodeJSON(w, r, &body); err != nil || (body.Name == nil && body.Hidden == nil) {
		jfapi.WriteJSON(w, r, http.StatusBadRequest, map[string]string{"Error": "a JSON body with Name or Hidden"})
		return
	}
	var name string
	if body.Name != nil {
		name = strings.TrimSpace(*body.Name)
		if name == "" || len(name) > 100 {
			jfapi.WriteJSON(w, r, http.StatusBadRequest, map[string]string{"Error": "Name must be 1–100 characters"})
			return
		}
	}
	var lib uuid.UUID
	if body.Hidden != nil {
		lib, err = a.Queries.SetLibraryHidden(r.Context(), db.SetLibraryHiddenParams{Hidden: *body.Hidden, FolderID: id.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			jfapi.WriteJSON(w, r, http.StatusNotFound, map[string]string{"Error": "no such library"})
			return
		}
		if err != nil {
			a.internalError(w, r, err)
			return
		}
	}
	if body.Name != nil {
		lib, err = a.Queries.RenameCatalogLibrary(r.Context(), db.RenameCatalogLibraryParams{
			Name: name, SortName: library.SortName(name), FolderID: id.UUID(),
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			jfapi.WriteJSON(w, r, http.StatusNotFound, map[string]string{"Error": "not an addon catalog library (file libraries are named in config.yaml)"})
			return
		case isUniqueViolation(err):
			jfapi.WriteJSON(w, r, http.StatusConflict, map[string]string{"Error": "another library already has that name"})
			return
		case err != nil:
			a.internalError(w, r, err)
			return
		}
	}
	a.librariesChanged(r, []uuid.UUID{lib}, []uuid.UUID{id.UUID()})
	noContent(w)
}

// librariesChanged tells listening apps to refresh their library list.
func (a *api) librariesChanged(r *http.Request, libs, folders []uuid.UUID) {
	if a.Events != nil {
		a.Events.Publish(r.Context(), events.Event{Kind: events.LibraryChanged, Libraries: libs, Updated: folders})
	}
}
