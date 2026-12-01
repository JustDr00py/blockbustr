-- Cleaning up catalog libraries (stremio.Syncer.CleanupLeftovers and
-- ResetCatalogs, the admin's Libraries page).

-- name: LeftoverStremioLibraries :many
-- Catalog libraries no catalog links to any more: their addon was removed
-- or its manifest dropped the catalog (DisableOrphanStremioLibraries
-- switched them off).
SELECT l.id, l.name FROM libraries l
WHERE l.kind = 'stremio'
  AND NOT EXISTS (SELECT 1 FROM stremio_catalogs c WHERE c.library_id = l.id)
ORDER BY l.name;

-- name: TitlesOfLibraries :many
-- The catalog titles homed in, or listed by, any of @libs.
SELECT i.id FROM items i
WHERE i.canonical_key IS NOT NULL
  AND (i.library_id = ANY(@libs::uuid[])
       OR EXISTS (SELECT 1 FROM item_libraries m
                  WHERE m.item_id = i.id AND m.library_id = ANY(@libs::uuid[])));

-- name: DeleteLibraryMemberships :exec
DELETE FROM item_libraries WHERE library_id = ANY(@libs::uuid[]);

-- name: RehomeTitlesOutOf :exec
-- Titles homed in @libs that another catalog library still lists move
-- there: a live membership first, then an enabled library, then the most
-- recently seen.
UPDATE items i SET library_id = n.library_id, parent_id = n.folder_id, top_parent_id = n.folder_id
FROM (
    SELECT DISTINCT ON (t.id) t.id, il.library_id, f.id AS folder_id
    FROM items t
    JOIN item_libraries il ON il.item_id = t.id
    JOIN libraries l ON l.id = il.library_id
    JOIN items f ON f.library_id = il.library_id AND f.type = 'CollectionFolder'
    WHERE t.id = ANY(@titles::uuid[]) AND t.library_id = ANY(@libs::uuid[])
    ORDER BY t.id, (il.missing_since IS NULL) DESC, l.enabled DESC, il.seen_at DESC, il.library_id
) n
WHERE i.id = n.id;

-- name: KeepWatchedTitles :execrows
-- Titles still homed in @libs that someone played, favourited or is
-- partway through (themselves or an episode) move to the hidden discover
-- library, like a search result: Continue Watching, Favourites and their
-- ids keep working. The rest go with their library.
UPDATE items i SET library_id = @discover::uuid, parent_id = NULL, top_parent_id = NULL,
    library_ids = '{}', is_missing = false, missing_since = NULL, date_last_refreshed = now()
WHERE i.id = ANY(@titles::uuid[]) AND i.library_id = ANY(@libs::uuid[])
  AND EXISTS (
    SELECT 1 FROM user_data ud JOIN items d ON d.id = ud.item_id
    WHERE (ud.played OR ud.is_favorite OR ud.playback_position_ticks > 0)
      AND (d.id = i.id OR d.parent_id = i.id
           OR d.parent_id IN (SELECT s.id FROM items s WHERE s.parent_id = i.id)));

-- name: RefreshTitlesLibraryIDs :exec
-- @titles' library_ids are the catalog libraries they're live in, as
-- RefreshTitleLibraries keeps them; titles in the discover library have
-- none and aren't missing.
WITH live AS (
    SELECT il.item_id, array_agg(il.library_id ORDER BY il.library_id) AS ids
    FROM item_libraries il
    WHERE il.item_id = ANY(@titles::uuid[]) AND il.missing_since IS NULL
    GROUP BY il.item_id
)
UPDATE items t SET
    library_ids   = coalesce(live.ids, '{}'),
    is_missing    = live.ids IS NULL,
    missing_since = CASE WHEN live.ids IS NULL THEN coalesce(t.missing_since, now()) END
FROM items x
JOIN libraries l ON l.id = x.library_id AND l.kind <> 'discover'
LEFT JOIN live ON live.item_id = x.id
WHERE t.id = x.id AND x.id = ANY(@titles::uuid[])
  AND (t.library_ids, t.is_missing) IS DISTINCT FROM (coalesce(live.ids, '{}'), live.ids IS NULL);

-- name: SyncTitlesDescendants :exec
-- Seasons and episodes of @titles follow their title's home and libraries
-- (SyncTitleDescendants, by title).
WITH titles AS (
    SELECT t.id, t.library_id, t.top_parent_id, t.library_ids
    FROM items t WHERE t.id = ANY(@titles::uuid[])
), children AS (
    SELECT c.id, t.library_id, t.top_parent_id, t.library_ids
    FROM titles t JOIN items c ON c.parent_id = t.id AND c.type IN ('Season', 'Episode')
    UNION ALL
    SELECT e.id, t.library_id, t.top_parent_id, t.library_ids
    FROM titles t
    JOIN items s ON s.parent_id = t.id AND s.type = 'Season'
    JOIN items e ON e.parent_id = s.id AND e.type = 'Episode'
)
UPDATE items c SET library_id = k.library_id, top_parent_id = k.top_parent_id, library_ids = k.library_ids
FROM children k
WHERE c.id = k.id
  AND (c.library_id, c.top_parent_id, c.library_ids) IS DISTINCT FROM (k.library_id, k.top_parent_id, k.library_ids);

-- name: CountTitlesHomedIn :one
SELECT count(*) FROM items
WHERE canonical_key IS NOT NULL AND library_id = ANY(@libs::uuid[]);

-- name: DeleteLibrariesByID :exec
-- Their items (folder, titles, seasons, episodes) and everything on them
-- go too (ON DELETE CASCADE).
DELETE FROM libraries WHERE id = ANY(@libs::uuid[]);

-- name: CatalogLibraries :many
-- Every catalog library and the hidden discover library: what
-- ResetCatalogs deletes.
SELECT id, name, kind FROM libraries WHERE kind IN ('stremio', 'discover') ORDER BY kind, name;

-- name: CountUserHistoryIn :one
-- Watch history (played, favourite, in progress) on items of @libs.
SELECT count(*) FROM user_data ud JOIN items i ON i.id = ud.item_id
WHERE i.library_id = ANY(@libs::uuid[])
  AND (ud.played OR ud.is_favorite OR ud.playback_position_ticks > 0);
