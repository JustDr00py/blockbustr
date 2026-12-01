package stremio

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/sysadmin/blockbustr/internal/events"
	"github.com/sysadmin/blockbustr/internal/store/pg/db"
)

// Cleaning up catalog libraries, for moving to other addons (AIOStreams to
// Torrentio and a catalog addon, say). Streams are asked of every enabled
// addon by IMDb id and a title is one item whichever catalogs list it, so
// switching addons keeps titles and watch history; what's left behind is
// the removed catalogs' libraries, switched off but kept in case the
// catalog comes back (AdoptStremioLibrary). CleanupLeftovers deletes them;
// foldDuplicateEpisodes leaves one episode per path among titles' episodes
// bound for the same library, the others' user data merged into it
// (DuplicateEpisodesOfTitles), so moving them home can't collide.
func foldDuplicateEpisodes(ctx context.Context, q *db.Queries, titles []uuid.UUID) error {
	dups, err := q.DuplicateEpisodesOfTitles(ctx, titles)
	if err != nil || len(dups) == 0 {
		return err
	}
	losers, winners := make([]uuid.UUID, len(dups)), make([]uuid.UUID, len(dups))
	for i, d := range dups {
		losers[i], winners[i] = d.Loser, d.Winner
	}
	if err := q.MergeUserDataInto(ctx, db.MergeUserDataIntoParams{Losers: losers, Winners: winners}); err != nil {
		return err
	}
	return q.DeleteItemsByID(ctx, losers)
}

// ResetCatalogs deletes every catalog library. Users, devices, addons,
// debrid accounts, settings and stats are never touched.

// ErrSyncRunning: a catalog's library was being written for longer than a
// cleanup waits (lockWait).
var ErrSyncRunning = errors.New("stremio: a catalog sync is busy; try again in a minute")

// Cleanup is what a cleanup removed, or would remove (a dry run).
type Cleanup struct {
	Libraries []string // names of the libraries deleted
	Titles    int64    // movies and series deleted with them
	Kept      int64    // CleanupLeftovers: watched titles moved to the hidden search library
	History   int64    // ResetCatalogs: watch history (played, favourite, in progress) deleted
}

// errDryRun rolls a dry run's transaction back.
var errDryRun = errors.New("dry run")

// CleanupLeftovers deletes the catalog libraries no catalog links to any
// more. Titles another catalog library lists stay, in that library; titles
// someone watched, favourited or is partway through (or an episode of)
// move to the hidden search library, so Continue Watching and Favourites
// keep them; the rest are deleted. dryRun reports without changing
// anything.
func (s *Syncer) CleanupLeftovers(ctx context.Context, dryRun bool) (Cleanup, error) {
	var out Cleanup
	var libs []uuid.UUID
	err := s.exclusive(ctx, func(q *db.Queries) error {
		rows, err := q.LeftoverStremioLibraries(ctx)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, r := range rows {
			libs = append(libs, r.ID)
			out.Libraries = append(out.Libraries, r.Name)
		}
		titles, err := q.TitlesOfLibraries(ctx, libs)
		if err != nil {
			return err
		}
		if err := q.DeleteLibraryMemberships(ctx, libs); err != nil {
			return err
		}
		if err := q.RehomeTitlesOutOf(ctx, db.RehomeTitlesOutOfParams{Titles: titles, Libs: libs}); err != nil {
			return err
		}
		discover, err := q.EnsureDiscoverLibrary(ctx)
		if err != nil {
			return err
		}
		if out.Kept, err = q.KeepWatchedTitles(ctx, db.KeepWatchedTitlesParams{Discover: discover.ID, Titles: titles, Libs: libs}); err != nil {
			return err
		}
		if err := q.RefreshTitlesLibraryIDs(ctx, titles); err != nil {
			return err
		}
		// What goes is known now; the rest moves episodes and deletes
		// (~30 s for 200k items), which a preview needn't wait for.
		if out.Titles, err = q.CountTitlesHomedIn(ctx, libs); err != nil || dryRun {
			return err
		}
		if err := foldDuplicateEpisodes(ctx, q, titles); err != nil {
			return err
		}
		if err := q.SyncTitlesDescendants(ctx, titles); err != nil {
			return err
		}
		return q.DeleteLibrariesByID(ctx, libs)
	}, dryRun)
	if err != nil {
		return Cleanup{}, err
	}
	if !dryRun && len(libs) > 0 {
		s.Log.Info("leftover catalog libraries deleted", "libraries", out.Libraries, "titles", out.Titles, "kept", out.Kept)
		s.Events.Publish(ctx, events.Event{Kind: events.LibraryChanged, Libraries: libs})
	}
	return out, nil
}

// ResetCatalogs deletes every catalog library and the hidden search
// library, with all their titles and the watch history on them, then
// triggers a sync that builds the enabled catalogs' libraries again.
// File libraries (config.yaml) stay. dryRun reports without changing
// anything.
func (s *Syncer) ResetCatalogs(ctx context.Context, dryRun bool) (Cleanup, error) {
	var out Cleanup
	var libs []uuid.UUID
	err := s.exclusive(ctx, func(q *db.Queries) error {
		rows, err := q.CatalogLibraries(ctx)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, r := range rows {
			libs = append(libs, r.ID)
			if r.Kind == "stremio" {
				out.Libraries = append(out.Libraries, r.Name)
			}
		}
		if out.Titles, err = q.CountTitlesHomedIn(ctx, libs); err != nil {
			return err
		}
		if out.History, err = q.CountUserHistoryIn(ctx, libs); err != nil || dryRun {
			return err
		}
		return q.DeleteLibrariesByID(ctx, libs)
	}, dryRun)
	if err != nil {
		return Cleanup{}, err
	}
	if !dryRun && len(libs) > 0 {
		s.Log.Warn("catalog libraries reset", "libraries", out.Libraries, "titles", out.Titles, "history", out.History)
		s.Events.Publish(ctx, events.Event{Kind: events.LibraryChanged, Libraries: libs})
		s.Trigger()
	}
	return out, nil
}

// lockWait is how long a cleanup waits for the catalog being synced to be
// written; the next one waits for the cleanup.
const lockWait = 2 * time.Minute

// exclusive runs fn in a transaction while no catalog's library is being
// written (a running sync pauses before its next catalog), rolled back if
// dryRun. A dry run doesn't wait for the sync: it changes nothing, and a
// preview shouldn't hang behind a long catalog.
func (s *Syncer) exclusive(ctx context.Context, fn func(*db.Queries) error, dryRun bool) error {
	if dryRun {
		err := pgx.BeginFunc(ctx, s.Registry.Pool, func(tx pgx.Tx) error {
			if err := fn(db.New(tx)); err != nil {
				return err
			}
			return errDryRun
		})
		if errors.Is(err, errDryRun) {
			return nil
		}
		return err
	}
	wait, cancel := context.WithTimeout(ctx, lockWait)
	err := s.lock(wait)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrSyncRunning
	}
	defer s.unlock()
	return pgx.BeginFunc(ctx, s.Registry.Pool, func(tx pgx.Tx) error { return fn(db.New(tx)) })
}
