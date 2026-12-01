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

-- name: DuplicateEpisodesOfTitles :many
-- Episodes of @titles that share a path with another episode of theirs
-- bound for the same library (their title's home), and the one each is
-- folded into: the copy already there, else one with someone's history,
-- else a live one, else the newest. A title that changed home kept its
-- old home's episode rows (missing) beside the new home's, and two title
-- rows of one show (IMDb- and TMDB-keyed) can hold the same paths:
-- moving them all into one library would break items_library_path_key.
WITH titles AS (
    SELECT t.id, t.library_id FROM items t WHERE t.id = ANY(@titles::uuid[])
), eps AS (
    SELECT e.id, e.path, e.library_id AS cur, t.library_id AS target, e.missing_since, e.date_created
    FROM titles t
    JOIN items s ON s.parent_id = t.id AND s.type = 'Season'
    JOIN items e ON e.parent_id = s.id AND e.type = 'Episode'
    WHERE e.path IS NOT NULL
    UNION ALL
    SELECT e.id, e.path, e.library_id, t.library_id, e.missing_since, e.date_created
    FROM titles t JOIN items e ON e.parent_id = t.id AND e.type = 'Episode'
    WHERE e.path IS NOT NULL
), dup AS (
    SELECT eps.*, EXISTS (SELECT 1 FROM user_data ud WHERE ud.item_id = eps.id) AS watched
    FROM eps
    WHERE (eps.target, eps.path) IN (SELECT target, path FROM eps GROUP BY 1, 2 HAVING count(*) > 1)
), ranked AS (
    SELECT dup.id,
           first_value(dup.id) OVER w AS winner,
           row_number() OVER w AS rn
    FROM dup
    WINDOW w AS (PARTITION BY dup.target, dup.path
                 ORDER BY (dup.cur = dup.target) DESC, dup.watched DESC, (dup.missing_since IS NULL) DESC,
                          dup.date_created DESC, dup.id)
)
SELECT id AS loser, winner::uuid AS winner FROM ranked WHERE rn > 1;

-- name: MergeUserDataInto :exec
-- Each @losers[i]'s user data joins @winners[i]'s (played and favourite
-- if either was, the resume point and tracks of the one played last), as
-- the one-title migration (00023) merged titles.
WITH pairs AS (
    SELECT l.loser, w.winner
    FROM unnest(@losers::uuid[]) WITH ORDINALITY AS l(loser, i)
    JOIN unnest(@winners::uuid[]) WITH ORDINALITY AS w(winner, i) USING (i)
), src AS (
    SELECT ud.*, p.winner AS target FROM user_data ud JOIN pairs p ON p.loser = ud.item_id
    UNION ALL
    SELECT ud.*, ud.item_id FROM user_data ud WHERE ud.item_id IN (SELECT winner FROM pairs)
), merged AS (
    SELECT user_id, target AS item_id,
           bool_or(played) AS played,
           max(play_count) AS play_count,
           (array_agg(playback_position_ticks ORDER BY last_played_at DESC NULLS LAST, updated_at DESC))[1] AS playback_position_ticks,
           bool_or(is_favorite) AS is_favorite,
           (array_agg(rating ORDER BY rating IS NULL, updated_at DESC))[1] AS rating,
           max(last_played_at) AS last_played_at,
           (array_agg(audio_stream_idx ORDER BY last_played_at DESC NULLS LAST, updated_at DESC))[1] AS audio_stream_idx,
           (array_agg(subtitle_stream_idx ORDER BY last_played_at DESC NULLS LAST, updated_at DESC))[1] AS subtitle_stream_idx,
           max(updated_at) AS updated_at
    FROM src GROUP BY user_id, target
)
INSERT INTO user_data (user_id, item_id, played, play_count, playback_position_ticks, is_favorite, rating,
                       last_played_at, audio_stream_idx, subtitle_stream_idx, updated_at)
SELECT user_id, item_id, played, play_count, playback_position_ticks, is_favorite, rating,
       last_played_at, audio_stream_idx, subtitle_stream_idx, updated_at
FROM merged
ON CONFLICT (user_id, item_id) DO UPDATE SET
    played = EXCLUDED.played, play_count = EXCLUDED.play_count,
    playback_position_ticks = EXCLUDED.playback_position_ticks, is_favorite = EXCLUDED.is_favorite,
    rating = EXCLUDED.rating, last_played_at = EXCLUDED.last_played_at,
    audio_stream_idx = EXCLUDED.audio_stream_idx, subtitle_stream_idx = EXCLUDED.subtitle_stream_idx,
    updated_at = EXCLUDED.updated_at;

-- name: DeleteItemsByID :exec
DELETE FROM items WHERE id = ANY(@ids::uuid[]);

-- name: SyncTitlesDescendants :exec
-- Seasons and episodes of @titles follow their title's home and libraries
-- (SyncTitleDescendants, by title). An episode whose path the home already
-- has (another show's row) stays where it is: a leftover library's goes
-- with it.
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
  AND (c.library_id, c.top_parent_id, c.library_ids) IS DISTINCT FROM (k.library_id, k.top_parent_id, k.library_ids)
  AND (c.path IS NULL OR c.library_id = k.library_id
       OR NOT EXISTS (SELECT 1 FROM items o WHERE o.library_id = k.library_id AND o.path = c.path));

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
