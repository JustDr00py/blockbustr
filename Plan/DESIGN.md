# DESIGN.md — blockbustr technical design

Status: **draft v0.2** (2026-10-05). This file is the source of truth. Change it before you change direction in code.

---

## 1. Goals
1. Unmodified Jellyfin native clients work: Findroid, Jellyfin Android / Android TV, Swiftfin, Streamyfin, Infuse, Jellyfin for Kodi.
2. Fast at scale. A library of 50k items should give `/Items` p95 < 50 ms with Redis warm, and a scan should never block browsing.
3. Remote media is first-class: `.strm`, debrid, and Stremio addon streams appear as normal items.
4. **In-client search finds anything (§7.4).** The search box in any Jellyfin app returns library matches plus movies and shows from Stremio addons/TMDB that you don't have yet. Picking one plays it through Stremio streams + debrid. No plugin page or separate web UI is needed (unlike jellybird).
5. A single Go binary, plus Postgres and Redis. Docker-first.

## 2. Architecture

```
 Jellyfin clients (Findroid, Swiftfin, Infuse, Kodi, …)
            │  HTTP + WebSocket (/socket)
            ▼
 ┌──────────────────────────── blockbustr ─────────────────────────────┐
 │ jfapi  (router, case-insensitive mw, auth, DTOs, handlers)          │
 │   │                                                                 │
 │   ├─ library ── scanner ── strm / naming parser ── media (ffprobe)  │
 │   ├─ catalog ── stremio (addon client, registry) ── metadata/tmdb   │
 │   ├─ playback ─ media.decide ── transcode (HLS/remux) ── resolve    │
 │   │                                         │                       │
 │   │                                         └─ provider (RD/TorBox) │
 │   ├─ userdata / sessions ── events (pub/sub) ── websocket hub       │
 │   └─ images (fetch/resize/cache)                                    │
 │ store/pg (sqlc) ────────────── cache (redis)                        │
 └─────────────┬──────────────────────────────┬────────────────────────┘
               ▼                              ▼
          PostgreSQL 17                    Redis 8
```

### Repo layout
```
cmd/blockbustr/main.go
internal/
  config/                  YAML + env
  jfapi/
    router.go              chi; case-insensitive path + query middleware
    authmw.go              MediaBrowser header parsing → ctx(User, Device, Session)
    dto/                   generated (oapi-codegen types) + small hand helpers (ids, ticks, time)
    handlers/              system.go users.go views.go items.go shows.go userdata.go
                           playback.go videos.go hls.go subtitles.go images.go
                           sessions.go socket.go search.go misc.go (Localization, DisplayPreferences, Plugins…)
  auth/                    password hashing, token issue/revoke, QuickConnect
  library/                 libraries, scanner, item hierarchy builder, watcher (fsnotify)
  strm/                    release-name parsing, .strm read/write   (ported from jellybird)
  media/                   ffprobe wrapper, DeviceProfile → decision (ported from jollyrogarr)
  transcode/               ffmpeg HLS sessions, hwaccel detection    (ported from jollyrogarr)
  stremio/                 addon protocol client, registry, catalog sync, stream ranking
  provider/                debrid Provider interface + realdebrid/ torbox/ (ported from jellybird)
  resolve/                 Source → playable URL, Redis-cached
  metadata/tmdb/           TMDB client                               (ported from jellybird)
  images/                  remote fetch, resize, disk cache, blurhash
  events/                  typed events, Redis pub/sub, WebSocket hub
  store/pg/                migrations/ (goose), queries/ (sqlc), generated code
  cache/                   Redis helpers (keys, TTLs, locks)
testdata/jellyfin/         scrubbed request/response fixtures from real Jellyfin
scripts/                   gen-dto, scrub-fixtures, capture (mitmproxy)
deploy/docker-compose.yml
```

Rule: `jfapi` depends on the domain packages, never the other way round. Domain packages expose plain Go types, and `jfapi` maps them to DTOs.

## 3. Jellyfin compatibility layer

### 3.1 Wire conventions
| Thing | Rule |
|---|---|
| JSON keys | **PascalCase by default** for every endpoint (no Accept, `*/*`, `application/json`, …). **camelCase only** when the first JSON-capable Accept range (in descending q order) carries `profile=CamelCase`. **Dictionary keys are never renamed** (`ImageTags`, `ProviderIds`, `ImageBlurHashes`…; generated list `dto.MapProperties`). Content-Type echoes the profile only when one was requested. Verified on the recon server, plus golden camel/Pascal pairs in `internal/jfapi/testdata/casing`. *(The camelCase seen in P0.1 came from a fresh server before the setup wizard finished.)* |
| IDs | uuid in PG, `dto.ID` on the wire: every spec field with `format: uuid` is 32 lower-case hex (N). Input accepts N/dashed/braced/upper-case. Dashed GUID *text* also appears in plain string fields (`UserData.Key`, client `DeviceId`), so don't reformat those |
| Time | `dto.Time`: UTC + `Z`, 100 ns. Non-zero fractions are trimmed (`…34.529331Z`), zero fractions are `.0000000Z` (verified on 851 captured responses) |
| Duration / position | ticks (int64, 100 ns) |
| Paging | `StartIndex`, `Limit` → `{ "Items": [...], "TotalRecordCount": N, "StartIndex": S }` |
| `Fields` param | comma list; optional heavy fields (Overview, People, MediaSources, Chapters, Genres…) are only filled when asked for |
| Errors | auth failure → 401; otherwise prefer an empty valid result to 4xx/5xx |

### 3.2 Auth
- **Observed on 12.1.0:** `EnableLegacyAuthorization` defaults to **false**. Jellyfin then accepts only `Authorization: MediaBrowser …` and `?ApiKey=`, and **rejects** (401) `X-Emby-Authorization`, `X-Emby-Token`, `X-MediaBrowser-Token` and `?api_key=`. Every captured client uses the accepted forms.
- blockbustr accepts the legacy forms too, controlled by `compat.legacy_auth` (default **true**), because older clients (some Kodi/Infuse builds) still send them, and accepting more forms costs nothing in compatibility.
- **Implemented (P1.8):** `jfapi.ParseAuth(r, legacy)` → `AuthInfo{Client, Device, DeviceID, Version, Token, TokenSource}`. A router middleware stores it in the context (`jfapi.AuthFrom(ctx)`); resolving the token to a user is P1.10.
  - Client fields come from `Authorization: MediaBrowser …`, falling back to legacy `X-Emby-Authorization` (and the legacy `Emby` scheme).
  - The token is the first real one from: header `Token` → legacy `X-Emby-Token` → legacy `X-MediaBrowser-Token` → `?ApiKey=` → legacy `?api_key=`.
  - **Placeholder tokens are ignored**: Jellyfin for Android sends `Token="null"` and Streamyfin sends `Token=""` before login, so a real `?ApiKey=` still counts.
  - Values are URL-decoded (clients send both `Jellyfin%20for%20Android` and `Jellyfin+for+Android`). Quoted values may contain commas and `\"`. Scheme and keys are case-insensitive, and the first duplicate wins. DeviceIds are opaque strings (Streamyfin's is a dashed GUID).
  - Verified against all 1,227 captured requests.
- Fields: `Client`, `Device`, `DeviceId`, `Version`, `Token`. Values may be URL-encoded.
- `POST /Users/AuthenticateByName` `{Username, Pw}` → `AuthenticationResult {User, SessionInfo, AccessToken, ServerId}`.
- **Implemented (P1.10):** `internal/auth` (domain) + `handlers/users.go`, `authmw.go`. Observed 12.1.0 behaviour that is copied:
  - Login without client/device fields → **400**; bad user or password → **401**. Both have a `text/plain` body of `Error processing request.`.
  - A protected endpoint with no or invalid token → **bare 401** (no body, no Content-Type).
  - After login, a token-only header (`MediaBrowser Token="…"`) or `?ApiKey=` is enough.
  - Usernames are case-insensitive. A passwordless user signs in with an empty `Pw`.
  - **Logging in again on a device revokes that device's earlier tokens**, in Postgres and in the Redis token cache. A `devtok:{deviceId}` set records which cached token hashes belong to the device, so a revoked token never survives in cache.
  - `UserDto.Configuration`/`Policy` = Jellyfin's defaults (embedded from a real response, `handlers/defaults/*.json`), then `users.configuration`/`users.policy` overrides, then `is_admin`/`is_disabled` from the row. Default `IsHidden: true` means `/Users/Public` is `[]`, as in 12.1.0. *Open:* verify non-admin default policy values against a non-admin created on Jellyfin (P4.1).
  - **Policy enforcement (P4.1, `pg.Access`):**
    - A session carries what its user's stored policy allows, read when the token resolves (cached with it): `EnableAllFolders`/`EnabledFolders` (library folder ids), `MaxParentalRating`, `BlockUnratedItems` and `EnableMediaPlayback`.
    - `requireUser` puts that access on the request, and every `pg.QueryItems`/`QueryNames`/`ItemFilters` applies it. Browsing, details (`visibleItem`, hence 404), search, Latest, Resume, Suggestions, Seasons/Episodes and PlaybackInfo agree. `/UserViews` filters its folders; Next Up and other by-id loads go through the item query when restricted.
    - **Ratings** use Jellyfin's scores (G/TV-Y/TV-G 0, TV-Y7 7, PG/TV-PG 10, PG-13 13, TV-14 14, R/TV-MA 17, NC-17 18). Seasons and episodes take their series' rating, since TMDB rates series. Unknown or missing ratings count as unrated: allowed unless their type is in `BlockUnratedItems`, where Series also covers episodes. Libraries and seasons are never hidden by rating; their content is.
    - **Remote search** is off for restricted users, because found titles aren't in any library.
    - `EnableMediaPlayback: false` makes PlaybackInfo 403. The stream endpoint stays anonymous, as in Jellyfin.
    - **`MaxVideoHeight` (2026-10-08, blockbustr's own policy field):** caps the height of the addon versions a user gets, to save debrid remote traffic (1080: no 4K). PlaybackInfo picks with it as a height cap (like a device's, so the 4K slots go to versions the user can play), and the versions listed in details, downloads, HLS and streams leave out choices above it, even ones another user's pick keeps remembered. The stream endpoint has no token, so it takes the cap from the play session (`PlaySession.MaxHeight`); a stream request without one isn't capped. A choice whose labels don't say its height isn't capped either. Library sources aren't affected. `UserDto.Policy` carries the field (`handlers.userPolicy` embeds `dto.UserPolicy`); a client that doesn't know it (Jellyfin's dashboard) clears it when it saves a policy.
  - **User management (P4.1, `handlers/useradmin.go`), Jellyfin's routes:**
    - Admin: `POST /Users/New` (`{Name, Password}`; a name taken in any case is 400), `DELETE /Users/{id}`, and `POST /Users/{id}/Policy`. A policy update stores the body's keys as overrides, with `IsAdministrator`/`IsDisabled` going to their columns.
    - Self or admin: `POST /Users/{id}/Password` (`CurrentPw` must match unless an admin sets someone else's; `ResetPassword` clears it, admin only) and `POST /Users/{id}` (rename).
    - A policy change or rename drops the user's cached sessions, so it applies at once. Disabling or deleting revokes every token.
    - An admin can't demote, disable or delete themselves, and the last enabled admin can't be demoted, disabled or deleted.
- **Admin web UI (P4.3, `web/admin`, `internal/adminui`):**
  - **App:** a React + Vite + TypeScript app with no UI library (about 75 KB gzipped). It's built into `internal/adminui/dist` (`make ui`; the Docker image builds it in a Node stage), embedded with `go:embed`, and served at **`/blockbustr/ui/`**. Hashed assets are cached for a year and other paths get `index.html`. A plain `go build` without the UI serves a page explaining how to build it.
  - **Sign-in:** Jellyfin's own `AuthenticateByName`, administrators only. The token is kept in the browser's localStorage.
  - **Pages:**
    - Dashboard: server, devices, now playing.
    - Libraries: the list, plus `POST /Library/Refresh` and the new `POST /blockbustr/catalogs/sync`.
    - Users: the P4.1 API.
    - Addons: the P3.4 API.
    - Debrid: below.
  - **Debrid admin API (`/blockbustr/debrid`, `debrid.Manager`):**
    - `GET` lists the accounts and whether keys can be stored (needs `secret_key`).
    - `POST /{provider}` takes `{ApiKey?, Enabled?, Priority?}`; a key is sealed like the config bootstrap and enables the account.
    - `DELETE /{provider}` removes the account and its remembered torrents.
    - `GET /{provider}/status` runs a live `AccountInfo` check.
    - Keys are never returned. Every change reloads the live **`provider.Set`** shared by the resolver and the stream collector, so it applies without a restart. Keys from config are re-applied on the next start.
- **Metrics and profiling (P4.4, `internal/metrics`):**
  - **`/metrics`:** Prometheus, on the main port, only with `metrics.enabled`. `metrics.token` (env `BLOCKBUSTR_METRICS_TOKEN`) makes scrapes need `Authorization: Bearer <token>`, compared in constant time.
  - **Metrics** (own registry, plus the Go and process collectors):
    - `blockbustr_http_requests_total{route,method,code}` and `blockbustr_http_request_duration_seconds{route}`. **route is the chi pattern** (`/Items/{itemId}`), so labels stay bounded; unmatched paths are "unmatched".
    - Streams: `blockbustr_stream_proxied_bytes_total` (counted as bytes flow) and `blockbustr_stream_active_proxies`.
    - Resolver: `blockbustr_resolve_total{kind,result}` (file/url/debrid/torrent × ok/cached/downloading/error).
    - Addons: `blockbustr_addon_requests_total{resource,result}` and `blockbustr_addon_request_duration_seconds{resource}`; cache hits aren't requests.
    - Search: `blockbustr_search_duration_seconds`.
    - Gauges: `blockbustr_transcode_sessions`, `blockbustr_debrid_accounts_active`, `blockbustr_db_connections_in_use|idle`.
  - **Admin UI stats (`GET /blockbustr/stats`, admins only, always on):** `metrics.Snapshot` summarises the same registry for the UI's Stats page: live proxied streams and bytes, transcodes, DB pool, heap and goroutines, debrid accounts, and per-route / per-addon-resource counts, errors (5xx / failed), average and p95 (interpolated in the bucket like `histogram_quantile`; in the first bucket only its bound is known, shown as "≤ 5 ms"), resolver outcomes and search latency. The page polls every 5 s and shows proxy throughput from the byte counter's change; it hides stream/HLS routes (their time is the client's) and its own asset requests.
  - **pprof:** Go's `/debug/pprof/*` (index, named profiles, profile, trace, symbol, cmdline), for admins only (Jellyfin auth).
  - The admin is bootstrapped from `server.admin_username/admin_password` (env `BLOCKBUSTR_ADMIN_*`): created if missing, otherwise password reset and made an enabled admin (recovery). bcrypt hashes; >72-byte passwords are rejected.
  - Endpoints: `/Users/Me`, `/Users/{id}` (self or admin, otherwise 403), `/Users` (admin), `/Users/Public`, `POST /Sessions/Logout` (204), `/System/Info`, `/System/Endpoint` (IsLocal = loopback/private/link-local/CGNAT), `/QuickConnect/Enabled` → `false` until P2.12.
  - SessionInfo has a stable per-device `Id` (UUIDv5 of the DeviceId); live session state is P2.9.
- A token is 32 random hex chars. It is stored hashed (sha256) in PG and cached in Redis `tok:{sha}` → `{userId, deviceId}` for 24h (sliding).
- QuickConnect: `/QuickConnect/Enabled|Initiate|Connect|Authorize`, with state in Redis (`qc:{secret}`, 10 min TTL). **Implemented (P2.12: `auth/quickconnect.go`, `handlers/quickconnect.go`).**
  - **Enabled:** answers `true`, as captured.
  - **Initiate:** needs no token but needs client/device info (400 otherwise, like a password login). It returns a 64-hex secret (upper case) and a unique 6-digit code; `qc:code:{code}` maps the code back to the secret.
  - **Connect** polls by secret, case-insensitively; an unknown secret is 404.
  - **Authorize** (signed in) approves a code for the caller, or for `userId` when an admin asks (403 otherwise). An unknown code is 404 and success answers `true`.
  - **AuthenticateWithQuickConnect** `{Secret}` logs the *requesting* device in as the approving user. It's single use, records the login like a password login, and returns the same AuthenticationResult through the shared `writeLogin` path; 12.1.0 leaves `SessionInfo.RemoteEndPoint` out here. Not yet approved, unknown or used → 401.
  - **Contract:** the captured Enabled/Initiate replay directly, and Connect and AuthenticateWithQuickConnect replay with a secret we issued; all match Jellyfin's shapes. `TestFixturesRoundTrip` now covers 916 responses across 34 endpoints.

### 3.1a HTTP layer (implemented, P1.7: `internal/jfapi`)
- **Case-insensitive routing.** `Router` wraps chi. A canonicalizer built from the registered patterns rewrites only the *literal* parts of the request path to their registered casing before chi routes it (`/items/x/images/Primary` → `/Items/x/Images/Primary`). Parameter values, including in-segment ones such as `stream.{container}` and `{segmentId}.{ext}`, keep their original text. Literal segments beat parameters (`/Items/Latest` before `/Items/{itemId}`), and `*` wildcards are supported. Unregistered paths fall through to 404.
- **JSON out:** `WriteJSON(w, r, status, dto)` → `json.Marshal`, then `camelJSON` (the .NET `JsonNamingPolicy.CamelCase` algorithm on property names, dictionary keys kept, key order and numbers preserved) when negotiated.
- **JSON in:** `DecodeJSON` uses Go's case-insensitive field matching, so camelCase bodies (Streamyfin) decode into the PascalCase DTOs. 10 MB cap. An empty body leaves the target unchanged.
- **Query:** `QueryOf(r)`: case-insensitive names, values in URL order across casings, comma lists split, `Bool`/`Int` helpers.
- **Middleware:** panic → logged 500. One log line per request, with the **canonical path only and never the query** (tokens live in `?ApiKey=`); 2xx/3xx at debug because clients poll. CORS like Jellyfin: `Access-Control-Allow-Origin: *` everywhere, and preflight → 204 echoing the requested method and headers.

### 3.1b Library views (implemented, P1.18)
- `/UserViews` and legacy `/Users/{id}/Views` return each **enabled** library's CollectionFolder with Jellyfin's full field set: always-present empty lists, `ChannelId: null`, `PlayAccess: Full`, `DateLastMediaAdded: 0001-01-01…`, `ChildCount` = visible direct children.
  - `UserData.Key` is the dashed item GUID. `ParentId` is a stable root-folder id (UUIDv5 of the server id).
  - The library order is the sort name. Per-user library access and ordering come in P4.1.
- `/Library/VirtualFolders` and `/Library/MediaFolders` are admin-only. VirtualFolders carries Jellyfin's default `LibraryOptions` for the kind, with `PathInfos` from the configured paths. Jellyfin's built-in "Playlists" folder is not listed (no playlists yet).
- **Libraries removed from `config.yaml` are disabled, not deleted** (`libraries.enabled`), so their items and users' history survive a mistaken edit.

### 3.3 DTO generation (implemented, P1.6)
- `internal/jfapi/dto/openapi.json` is the pinned 12.1.0 spec (OpenAPI 3.0.4, 357 schemas, 294 paths), fetched from the recon server's `/api-docs/openapi.json` and stored unmodified.
- `scripts/gen-dto.py` (`make dto`) preprocesses it and runs oapi-codegen v2.8 (models only, `skip-prune`) → `types.gen.go` (~17.5k lines):
  - `format: uuid` → `dto.ID`, `format: date-time` → `dto.Time`
  - `BaseItemDto.ChannelId` is marked `x-omitempty: false`, because Jellyfin always sends it, even as `null`.
  - `ImageBlurHashes` (BaseItemDto, BaseItemPerson) is rewritten from the spec's per-ImageType inline object to `map[type]map[tag]hash`, the C# Dictionary it really is (same JSON).
  - `make dto-check` fails on drift.
- Optional fields are pointers with `omitempty`, matching Jellyfin's omit-nulls behaviour. Optional collections are `*[]T`, so "absent" and `[]` stay distinct.
- `TestFixturesRoundTrip` decodes every captured 200 response for 21 endpoints (851 responses) with unknown fields disallowed, re-encodes it, and requires the identical JSON value.
- `BaseItemDto` builders (domain → DTO) come with the endpoints that need them (P1.20).

### 3.4 Reported identity (implemented, P1.9)
- `Id` is generated once and kept in `server_settings.server_id` (`pg.EnsureServerID`, first writer wins), so it survives restarts and reinstalls that keep the database. Clients key saved servers on it.
- `LocalAddress` is `server.external_url` if set, otherwise the scheme and host the request arrived on (honouring `X-Forwarded-Proto: https`).
- `OperatingSystem` is sent as `""`, like 12.1.0.
- `/System/Ping` (GET/POST) returns `compat.product_name` as a JSON string. `/Branding/Configuration` returns `{"SplashscreenEnabled":false}` and `/Branding/Css` an empty `text/css` body, until the admin UI makes them configurable.

Original sketch:
`/System/Info/Public`: `ServerName`, `Version: "12.1.0"` (pinned; see Q1), `ProductName: "Jellyfin Server"` (some clients check it; see Q2), `Id` (stable server uuid), `StartupWizardCompleted: true`, `LocalAddress`.

### 3.5 MVP endpoints (grouped)
- **System:** `GET /System/Info/Public`, `/System/Info`, `/System/Ping` (GET/POST), `/System/Endpoint`, `/Branding/Configuration`, `/Branding/Css`
- **Users/Auth:** `POST /Users/AuthenticateByName`, `GET /Users/Me`, `/Users/Public`, `/Users/{id}`, `POST /Sessions/Logout`, QuickConnect `GET /QuickConnect/Enabled`, `/QuickConnect/Initiate|Connect|Authorize` (§3.2), `POST /Users/AuthenticateWithQuickConnect`
- **Views:** `GET /UserViews` (+ legacy `/Users/{id}/Views`), `/UserViews/GroupingOptions`
- **Items:** `GET /Items` (+ `/Users/{id}/Items`), `/Items/{id}` (+ `/Users/{id}/Items/{id}`), `/Items/Latest`, `/UserItems/Resume`, `/Items/{id}/Similar`, `/Items/{id}/Ancestors`, `/Items/Filters`, `/Items/Filters2`, `/Items/{id}/ThemeMedia` (empty), `/Items/{id}/SpecialFeatures` (empty), `/Items/{id}/LocalTrailers` (empty)
- **Shows:** `/Shows/NextUp`, `/Shows/{id}/Seasons`, `/Shows/{id}/Episodes`
- **Seen in Jellyfin for Android 2.7.3 (jellyfin-web in a WebView + native Media3 player):**
  - static: `GET /` (redirects to `/web/`), `GET /web/{file}` (the jellyfin-web bundle, Phase 5), `GET /web/config.json`
  - `GET /Playback/BitrateTest` (bandwidth probe: returns N random bytes; `?Size=`), `GET /Users/{id}/Items/{id}/Intros` → `{Items:[]}`, `GET /Items/{id}/Collections` → `[]`-style empty result, `GET /LiveTv/Programs/Recommended` → `{Items:[]}`, `GET /SyncPlay/List` → `[]`
  - QuickConnect: the app polls `GET /QuickConnect/Connect?Secret=` about every 5s while the code is shown
  - **Search** doesn't use `/Search/Hints`. It fires three parallel `GET /Items?searchTerm=…&recursive=true` calls split by type (`excludeItemTypes=Movie,Episode,TvChannel&mediaTypes=Video`; `includeItemTypes=LiveTvProgram`; then Movie/Series/Episode/BoxSet/… with `limit=800`) plus `GET /Artists?searchTerm=` → `{Items:[]}`. The `/Items` filter builder must support `searchTerm`, `includeItemTypes`, `excludeItemTypes`, `mediaTypes`, `isMissing` and `enableTotalRecordCount=false` (omit the count)
  - **Favourites** use the legacy `POST/DELETE /Users/{id}/FavoriteItems/{id}`, which return the updated `UserItemDataDto` (`IsFavorite`, `PlayCount`, `PlaybackPositionTicks`, `LastPlayedDate`, …) with 200, not 204
- **Client plugin probes:** `GET /Streamyfin/config` must return **404** (that's what Jellyfin without the Streamyfin companion plugin returns; Streamyfin treats 404 as "plugin not installed"). Never answer unknown plugin routes with an empty 200.
- **Seen in Findroid capture, missing before:** `/Items/Suggestions`, `/MediaSegments/{id}` (intro/credits segments; return `{Items:[]}` until Phase 5). Image paths arrive as lowercase `/items/{id}/Images/...`, which confirms the case-insensitive routing
- **Browse aux:** `/Genres`, `/Studios`, `/Persons`, `/Search/Hints`, `/Library/VirtualFolders`, `/Library/MediaFolders`
- **User data:** `POST/DELETE /UserPlayedItems/{id}`, `POST/DELETE /UserFavoriteItems/{id}`, legacy `/Users/{u}/PlayedItems/{id}`, `/Users/{u}/FavoriteItems/{id}`, `POST /UserItems/{id}/UserData`
- **Playback:** `POST|GET /Items/{id}/PlaybackInfo`, `GET|HEAD /Videos/{id}/stream[.{container}]`, `/Videos/{id}/master.m3u8`, `/Videos/{id}/main.m3u8`, `/Videos/{id}/hls1/{playlistId}/{segmentId}.{ext}`, `DELETE /Videos/ActiveEncodings`, `/Videos/{id}/{msId}/Subtitles/{idx}/[{startTicks}/]Stream.{fmt}`
- **Sessions:** `POST /Sessions/Capabilities[/Full]`, `/Sessions/Playing`, `/Sessions/Playing/Progress`, `/Sessions/Playing/Stopped`, `/Sessions/Playing/Ping`, `GET /Sessions`, WebSocket `/socket`
- **Images:** `GET|HEAD /Items/{id}/Images/{type}[/{index}]` with `maxWidth,maxHeight,fillWidth,fillHeight,quality,tag,format`
- **Misc:** `/DisplayPreferences/{key}` (GET/POST, stored per user+client; keys like `usersettings`), `/Localization/Cultures|Countries|ParentalRatings|Options`, `/Plugins` (`[]`), `/Packages` (`[]`), `/ScheduledTasks` (`[]`), `/web/ConfigurationPages` (`[]`)
- **Kodi (Phase 4):** Kodi Sync Queue plugin endpoints `/Jellyfin.Plugin.KodiSyncQueue/{UserId}/GetItems?LastUpdateDT=…`

### 3.6 Item queries and BaseItemDto (implemented, P1.19)
- **`/Items` and legacy `/Users/{id}/Items`** map onto `pg.ItemQuery` (`internal/store/pg/itemquery.go`). It builds parameterised SQL, so every value is a bind argument.
  - **Filters:** parentId (+ recursive), include/exclude types, mediaTypes, ids, excludeItemIds, personIds, genreIds, `|`-separated genres and officialRatings, years, anyProviderIdEquals, nameStartsWith/OrGreater/LessThan, isPlayed/isFavorite, `filters=` (IsFolder, IsPlayed, IsResumable…), minCommunityRating.
  - **Always applied:** only enabled libraries, never missing items. `isMissing=true` and an unparsable parentId return an empty result, like Jellyfin. `parentId` = the root folder means "no parent".
  - **Search:** accent-insensitive prefix full-text **or** substring match. With no explicit sort, results rank exact title, then title prefix, then trigram similarity.
  - **Sorting:** per-key `sortOrder` (missing entries take the first). Nulls compare as the minimum, as in Jellyfin. Unknown keys are ignored, and `i.id` is always the final tie-break.
  - **Counts:** `TotalRecordCount` only runs a count query when the page can't tell (a full page, or past the end). With `enableTotalRecordCount=false` it is the page length, as Jellyfin reports it.
  - **Played:** a Series or Season is Played when it has episodes and all are played.
- **DTO builder** (`handlers/itembuild.go`): a per-kind base set plus the requested `fields`. Everything is batch-loaded, about 8 queries a page whatever its size: parents, images, media summary, user data, episode counts, genres, studios, people, chapters. Rules matched from captures:
  - **Media:** `HasSubtitles` only when true. `Width`/`Height`/`IsHD` are omitted for unprobed `.strm`.
  - **UserData:** `PlayedPercentage` = position ÷ runtime for partly watched videos, and played ÷ total for a Series or Season, which also get `UnplayedItemCount`.
  - **Images:** an episode borrows the series' Primary/Backdrop/Logo/Thumb and the season's poster (`Parent*ImageTag`, `SeriesPrimaryImageTag`), and the matching blurhashes are added to its own `ImageBlurHashes`. `enableImages`, `imageTypeLimit` and `enableImageTypes` are honoured.
  - **Series:** `Status` is derived from the TMDB end date (stored only for ended or cancelled shows).
  - **`OriginalLanguage`** (ISO 639-1, from TMDB `original_language`) is part of the base set for Movie and Series on every endpoint (P1.21); seasons and episodes never carry it.
  - **Not yet:** Tags/keywords, remote trailers (`RemoteTrailers` sent empty), `ProductionLocations` (sent empty), person blurhashes.
- **Remote search hook:** `Deps.RemoteSearch` (`SearchItems(term, types, limit)`), nil until P3.12. On a search's first page, its results are appended **after** library matches, de-duplicated and within `limit`, using `remoteTypes` (Movie/Series only, honouring include/exclude/mediaTypes). A failing source is logged and never fails the search (§7.4).
- **Contract tests** seed the **recon library under its recon IDs** (`handlers/recon_test.go`, from every captured response), so all captured `/Items` requests replay unchanged.
  - They return the same items in the same order as Jellyfin (random sorts are compared as sets), with the same JSON shape.
  - Ignored paths are documented in `items_test.go`.

### 3.7 Item details and media sources (implemented, P1.20)
- **`/Items/{id}` and legacy `/Users/{userId}/Items/{id}`** use the §3.6 builder with Jellyfin's **full detail field set**, whatever `fields` says (`detailFields`).
  - Visibility is the same `pg.QueryItems` rule as browsing: enabled library, not missing. Anything else is 404.
  - Library folders use the views DTO. The root folder id gives a `UserRootFolder` ("Media Folders").
- **`/Items/{id}/Ancestors`:** parents nearest first, ending with the root folder (Season → Series → CollectionFolder → UserRootFolder).
- **MediaSources** (`handlers/mediasource.go`, reused by PlaybackInfo in P2.1):
  - The first source's `Id` is the item id, as in Jellyfin. Every `Supports*` flag is true in details; the play decision is P2's.
  - An unprobed `.strm` reports `Container: "strm"` and `Path` = its URL, as Jellyfin does.
  - **A playable item always has ≥1 source**: with no source row yet, a placeholder is built from the item (§7.4).
  - `DefaultAudioStreamIndex`: the default-flagged audio track, else the first. `DefaultSubtitleStreamIndex`: the default-flagged subtitle, else `-1`.
- **MediaStreams:**
  - **`DisplayTitle`** follows Jellyfin's rules (`internal/media/display.go`): resolution/codec/range for video; language, codec friendly name (Dolby Digital+…), layout and Default/Original for audio; Hearing Impaired/Default/Forced/codec for subtitles. A stream title is kept, with only the attributes it lacks appended. All 107 distinct captured streams match.
  - **Other fields:** `IsAVC`/`NalLengthSize` only for H.264, `RefFrames` for everything but HEVC, `Localized*` strings, text-subtitle flags and the full Dolby Vision record.
  - **`TimeBase`** comes from ffprobe. Migration 00009 added it and the remaining Dolby Vision fields, and cleared local sources' etags so each file is re-probed once.
- **Contract:** every captured `/Items/{id}`, legacy and Ancestors request matches Jellyfin's shape. Captures taken before Jellyfin probed a `.strm` are replayed against an unprobed item. The ignored paths are documented in `itemdetail_test.go`.

### 3.8 Home rows and TV endpoints (implemented, P1.21)
- **`/Items/Latest`** answers with a **bare array** (no QueryResult wrapper). One pass per library (the `parentId` one, or every enabled library), newest `date_created` first. With no `includeItemTypes`, a movies library contributes Movies and a TV library **Series** (observed; not episodes). With `groupItems=true` and Episode among the types, each episode is replaced by **its series at the episode's position** — one per series — and that entry (only) carries `ChildCount` = the series' episode count; a Series entry earlier in the list is *not* deduplicated against it, matching Jellyfin (captured: `[Season 1, MF GHOST, MF GHOST+ChildCount]`).
- **`/UserItems/Resume`:** recursive, unplayed and `playback_position_ticks > 0`, sorted `DatePlayed` descending. `excludeActiveSessions` waits for live sessions (P2.9).
- **`/Shows/NextUp`** (`pg.NextUpEpisodeIDs`): the first unplayed episode (season, number) of every series the user has **started** — some episode played, begun or re-watched. A series nobody touched is *not* next up (observed: fresh captures answered `[]`). Half-watched episodes only count when `enableResumable=true`, and then they win over later fresh ones; `enableRewatching` is accepted but inert until P2.9; `nextUpDateCutoff` drops later-airing episodes; `seriesId` narrows to one series. Ordered by the series' most recent activity. `TotalRecordCount` comes from a window count, so full pages report the real total.
- **`/Shows/{id}/Seasons`:** the series' seasons by `IndexNumber` (ParentId + Season type via `pg.ItemQuery`).
- **`/Shows/{id}/Episodes`:** aired order (`parent_index_number, index_number`), optionally narrowed to `seasonId`. **`adjacentTo`** returns the episode before, the named one and the one after (as many as exist), capped by `limit` — what clients ask around autoplay (captured: E1 → `[E1, E2]`, total 2).
- **`/Items/{id}/Similar`** (`pg.SimilarItemIDs`): **every** other Movie/Series (Jellyfin also lists items that share nothing), scored 3 per shared genre + 2 per studio + 1 per person, ties broken by the closer production year then sort name. `ProviderIds` is always sent on similar items, whatever `fields` says. Episodes/seasons get an empty result.
- **`/Items/Suggestions`** (+ legacy `/Users/{id}/Suggestions`): **random** items, recursive, of the `type` list (Findroid sends `Movie,Series`), narrowed by `mediaType` (Streamyfin: `Video`, so no Series), paged like `/Items`. Every entry uses the **full item-detail field set** (media sources, streams, people…), as Jellyfin 12.1.0 sends. All 29 captures return Jellyfin's items and shapes; Findroid's early ones are replayed against the `.strm` files as unprobed as they were then. *(Added after P2.12: Streamyfin's home called it on every load.)*
- **Not yet:** Redis caching of the §5 `q:latest`/`q:nextup` keys (cheap queries so far), `excludeActiveSessions` (P2.9), `enableRewatching`.

### 3.9 Browse aux: names, filters, search hints (implemented, P1.22)
- **`/Genres`, `/Studios`, `/Persons`** (`pg.QueryNames`) list only names that a **visible item uses**. The item scope is the `/Items` filter clause (`ItemQuery.from`): recursive under `parentId` (the user root means everything), plus `includeItemTypes`/`excludeItemTypes`/`mediaTypes`. Names are filtered by `searchTerm` (accent-insensitive substring), `nameStartsWith[OrGreater]`/`nameLessThan`, `personTypes`/`excludePersonTypes` and `appearsInItemId`, sorted by name (`sortOrder=Descending` reverses it), and paged.
  - **DTO (from the `/Studios` capture):** `Type` Genre/Studio/Person, `UserData.Key` = `"<Type>-<Name>"`, `ChildCount` = distinct matching items, `MovieCount`/`SeriesCount`/`EpisodeCount`, and every other count 0. `ImageTags`/`ImageBlurHashes` are always objects. Only people have artwork (`people.image_url`); Jellyfin's studio logos (Thumb) come from an artwork provider blockbustr doesn't have, and that is the contract's one ignore.
  - **`enableTotalRecordCount=false` gives `TotalRecordCount: 0`** here (observed), not the page length as on `/Items`.
  - `isFavorite=true` returns an empty result: names can't be favourites yet.
- **`/Artists`** returns an empty QueryResult (no music). Jellyfin Android's search always asks for it.
- **`/Items/Filters`** (legacy: genre names, ratings, years) and **`/Items/Filters2`** (genre `{Name, Id}`, `AudioLanguages`/`SubtitleLanguages` as `{Name: "English (eng)", Value: "eng"}` sorted by label) are aggregated in one query (`pg.ItemFilters`) over the same scope. Filters2 may set `recursive=false`. `Tags` is always `[]` until tags are stored. All captures match Jellyfin's **values**, genre ids included.
- **`/Search/Hints`** (no captured client uses it): library items ranked as in `/Items` search, plus remote matches (§7.4), then genres, studios and people. `includeItemTypes`/`excludeItemTypes` and `includeMedia|Genres|Studios|People=false` choose the kinds. Paging is applied over the combined list, and the total is the sum. Hints carry their own or the series' thumb/backdrop and `Artists: []`.

### 3.10 Valid empties and display preferences (implemented, P1.23: `handlers/misc.go`)
- **Empty QueryResult** (`{Items:[], TotalRecordCount:0, StartIndex:0}`): `/Items/{id}/Collections`, `/Items/{id}/Intros` (+ legacy `/Users/{u}/Items/{id}/Intros`), `/MediaSegments/{id}`, `/LiveTv/Programs/Recommended`.
- **Bare `[]`:** SpecialFeatures and LocalTrailers (+ legacy), `/SyncPlay/List`, `/web/ConfigurationPages`, `/Localization/Cultures|Countries|ParentalRatings|Options`; admin only: `/Plugins`, `/Packages`, `/ScheduledTasks`.
- **ThemeMedia:** theme songs and videos owned by the requested item, soundtracks by the zero id, all empty. `/Items/{id}/ThemeSongs|ThemeVideos` return one empty `ThemeMediaResult`.
- **Unknown routes** get a bare 404 with no body, like Kestrel, so plugin probes such as `/Streamyfin/config` read as "not installed".
- **`/DisplayPreferences/{key}`** (GET/POST, `?client=`, default `emby`) is stored per (user, key, client) in `display_preferences.data`. GET returns 12.1.0's defaults for a key nobody saved (SortName/Ascending, 250×250, Horizontal, ShowBackdrop) with `CustomPrefs: {}`. POST fills unset fields with those defaults and answers 204. **`Id` is the MD5 of the key's UTF-16LE bytes as a .NET Guid, dashed** (observed: `usersettings` → `3ce5b65d-e116-d731-65d1-efc4a30ec35c`). Prefs saved from the jellyfin-web capture read back value-identical.

### 3.11 User data writes (implemented, P1.24: `handlers/userdata.go`, `queries/userdata.sql`)
- **Routes:** `POST`/`DELETE /UserPlayedItems/{id}` and `/UserFavoriteItems/{id}`, the legacy `/Users/{u}/PlayedItems/{id}` and `/Users/{u}/FavoriteItems/{id}` (not in 12.1.0's spec, but Jellyfin Android uses the favourite one), and `GET`/`POST /UserItems/{id}/UserData`.
- **Response:** every route answers **200 with the item's updated `UserItemDataDto`**, built by the listing builder, so a Series or Season includes `UnplayedItemCount`/`PlayedPercentage`. The item must be visible (§3.7), otherwise the answer is 404. A non-admin naming another user gets 403.
- **Played** applies to every Movie/Episode at or below the item (an episode, a season's or series' episodes, or a whole library):
  - Played = true and the resume point is cleared.
  - PlayCount becomes at least 1, and **only increments when `datePlayed` is given**, so re-ticking "watched" isn't a new play.
  - The last played date is `datePlayed`, else the stored date, else now.
- **Unplayed** resets the same set: not played, PlayCount 0, no resume point, no last played date. A series reset this way drops out of NextUp, because it no longer counts as started (§3.8).
- **Favourite** applies to the item itself; favouriting a series doesn't touch its episodes.
- **`POST /UserItems/{id}/UserData`** stores only the fields the body sets (Played, PlayCount, PlaybackPositionTicks, IsFavorite, Rating, LastPlayedDate) on the item itself. `Likes`, `Key` and the derived counts are ignored.
- **Not yet:**
  - `UserDataChanged` WebSocket events (P2.10).
  - `/UserItems/{id}/Rating` (likes).
  - Jellyfin's user-data `Key` for library items is a provider id (a movie's TMDB id, e.g. `"931285"`); blockbustr sends the dashed item id. Only the shape is checked, and no captured client reads it.

## 4. Data model (PostgreSQL)

Extensions: `pgcrypto`, `pg_trgm`, `unaccent`.

```sql
libraries(id uuid pk, name, kind text check in ('movies','tvshows','mixed','stremio'),
          paths text[], options jsonb, created_at)

items(id uuid pk, library_id fk, parent_id uuid null fk items, top_parent_id uuid,
      type text  -- Movie|Series|Season|Episode|Folder|CollectionFolder|BoxSet
      name, original_title, sort_name, forced_sort_name,
      index_number int, parent_index_number int,          -- episode / season numbers
      production_year int, premiere_date date, end_date date,
      overview text, tagline text, official_rating text,
      community_rating real, critic_rating real, runtime_ticks bigint,
      provider_ids jsonb,          -- {"Tmdb":"603","Imdb":"tt0133093","Tvdb":"…"}
      source_kind text check in ('file','strm','stremio','virtual'),
      path text, strm_url text, stremio_ref jsonb,         -- {addonId,type,id}
      etag text, date_created timestamptz, date_modified timestamptz,
      date_last_refreshed timestamptz, is_missing bool default false,
      search tsvector generated always as (to_tsvector('simple', unaccent(name)||' '||coalesce(original_title,''))) stored)
  idx: (parent_id, sort_name), (library_id, type, date_created desc),
       (top_parent_id, type), gin(search), gin(name gin_trgm_ops), gin(provider_ids jsonb_path_ops),
       unique(library_id, path) where path is not null

media_sources(id uuid pk, item_id fk, name, container, size bigint, bitrate int,
              path_or_url text, protocol text check in ('File','Http'),
              is_remote bool, probed_at timestamptz, probe_error text)
media_streams(media_source_id fk, idx int, type text  -- Video|Audio|Subtitle
              codec, language, title, is_default bool, is_forced bool, is_external bool,
              width int, height int, bitrate int, channels int, channel_layout text,
              video_range text, profile text, level real, pixel_format text, delivery_url text,
              pk(media_source_id, idx))
chapters(item_id, idx, start_ticks, name)

genres(id pk, name unique) ; item_genres(item_id, genre_id)
studios(id pk, name unique) ; item_studios(item_id, studio_id)
people(id uuid pk, name, provider_ids jsonb) ; item_people(item_id, person_id, kind, role, sort_order)
images(item_id, type text, idx int, source_url text, local_path text, tag text, blurhash text,
       width int, height int, pk(item_id, type, idx))

users(id uuid pk, name unique citext, password_hash, is_admin bool, is_disabled bool,
      policy jsonb, configuration jsonb, created_at, last_login_at)
devices(id text pk  -- client DeviceId
        user_id fk, name, app_name, app_version, last_seen_at, capabilities jsonb)
access_tokens(token_sha bytea pk, user_id fk, device_id fk, created_at, last_used_at, revoked_at)
user_data(user_id, item_id, played bool, play_count int, playback_position_ticks bigint,
          is_favorite bool, rating real, last_played_at timestamptz, audio_stream_idx int,
          subtitle_stream_idx int, updated_at, pk(user_id, item_id))
  idx: (user_id, last_played_at desc) where playback_position_ticks > 0   -- Resume
display_preferences(user_id, pref_id, client, data jsonb, pk(user_id, pref_id, client))

stremio_addons(id uuid pk, manifest_url unique, manifest jsonb, config jsonb,
               enabled bool, priority int, last_fetched_at)
stremio_catalogs(addon_id fk, catalog_type, catalog_id, library_id fk null, enabled bool,
                 pk(addon_id, catalog_type, catalog_id))

debrid_accounts(id uuid pk, provider text, api_key_enc bytea, enabled bool, priority int)
debrid_torrents(provider text fk→debrid_accounts.provider on delete cascade, info_hash text lowercase, torrent_id text, status text, added_at, checked_at, pk(provider, info_hash))
library_events(id bigserial pk, item_id, kind text, at timestamptz)  -- powers Kodi sync + LibraryChanged
```

**Implemented (P1.3)** in `internal/store/pg/migrations/0000{1..4}_*.sql`, embedded in the binary and applied automatically on every start (`blockbustr -migrate up|down|down-all|status` for manual control). Differences from the sketch above:
- Enumerations (`items.type`, `source_kind`, `media_streams.type`, `images.type`, `libraries.kind`) are `text` + `CHECK`, not Postgres enums, so adding a value is a one-line migration.
- Full-text search is an **expression index** on the IMMUTABLE `item_search_vector(name, original_title)` (which uses `f_unaccent()`, because `unaccent()` itself is only STABLE), not a stored `search` column. That keeps `SELECT *` mapped onto sqlc's `db.Item`. Queries must filter with `item_search_vector(name, original_title) @@ …` to use the index. The trigram index is on `f_unaccent(name)`.
- Added `items.index_number_end` (multi-episode files) and CHECKs (`strm` needs `strm_url`, `stremio` needs `stremio_ref`). `images.tag` is NOT NULL. `access_tokens.token_sha` must be 32 bytes.
- `genres`, `studios`, `people`, `chapters`, `stremio_*`, `debrid_accounts` and `library_events` come with the tasks that use them (P1.16, P3.x, P4.2). `items.original_language` (TMDB ISO 639-1) was added by migration 00010, which also re-opens matched movies/series for one metadata refresh so the language is filled in.
- **`debrid_torrents` (P3.8, migration 00014):** the torrents blockbustr added to an account for infoHash streams, with their last seen status (`ready`, `downloading`…). A hash played again is found instead of added again (Real-Debrid keeps duplicates). A torrent missing from the cloud, or failed, is forgotten; removing an account drops its rows.
- **`debrid_accounts` (P3.1):** one account per provider (`provider` is UNIQUE). Keys configured in `debrid.realdebrid_api_key`/`debrid.torbox_api_key` (env `BLOCKBUSTR_REALDEBRID_API_KEY`/`BLOCKBUSTR_TORBOX_API_KEY`) are sealed with **AES-256-GCM** (`internal/secret`) under `secret_key` (top-level config, env `BLOCKBUSTR_SECRET_KEY`; exactly 32 bytes, hex or base64) and upserted on every start; `api_key_enc` = 12-byte nonce ‖ ciphertext+tag, so blobs are unique per write. Config validation rejects a debrid key without a parsable `secret_key`. Removing a key from config leaves the row in place until an admin API can manage it (P4.3); a changed key re-seals on the next start.
- **`stremio_addons` / `stremio_catalogs` (P3.4, migration 00013):** unlike the sketch, there is no plain `manifest_url`. An addon URL often embeds a debrid key, so it's stored like a debrid key: `url_enc` (AES-256-GCM under `secret_key`), `url_sha` (sha256 of the normalised base URL, UNIQUE, so one row per addon configuration) and `host` (display only). There's no `config` column, since the configuration lives in the URL. The manifest is stored as re-encoded by blockbustr (fields it doesn't read are dropped). Catalogs have a `name`, start **disabled**, and are deleted with their addon. `library_id` is set by the sync (P3.5) and nulled if that library goes.

Queries live in `internal/store/pg/queries/*.sql` and are compiled with sqlc (`sqlc.yaml`, pgx/v5) into `internal/store/pg/db`. Types: `uuid.UUID`, `json.RawMessage` (jsonb, nil = NULL), `time.Time`, pointers for nullable columns. Request handling uses a `pgxpool.Pool` (`pg.NewPool`); migrations use `database/sql`. **Never edit `internal/store/pg/db` by hand.** Run `make generate`; `make sqlc-check` (part of `make check`) fails on drift. `/Items` filtering is built with a small query builder (squirrel-style, hand-rolled) over sqlc, because the filter space is too large for static queries.

## 5. Redis keys

| Key | Value | TTL |
|---|---|---|
| `tok:{sha256}` | `{userId,deviceId}` | 24h sliding |
| `sess:{deviceId}` | session JSON (now playing, position, capabilities) | 10 min, refreshed by ping/progress |
| `sessions` | set of active deviceIds | — |
| `link:{sourceHash}` | resolved CDN URL | provider-specific, default 4h (RD links ~ 1 day) |
| `probe:choicefail:{choice}` | an addon version whose probe failed (the probes themselves are in PG: `media_streams` for files, `choice_probes` for addon versions) | 10 min |
| `stremio:streams:{addon}:{type}:{id}` | addon stream list | 30 min |
| `stremio:meta:{addon}:{type}:{id}` | addon meta | 24h |
| `q:gen` | counter bumped by every `LibraryChanged` / `UserDataChanged` event (`events.Bus.Publish`) | — |
| `q:{kind}:{gen}:{hash}` | cached query result for one generation: `count` (item query totals), `nextup` (Next Up ids), `children` (library child counts); hash = SHA-256 of the SQL/parameters, user included | 5 min; the next event retires it |
| `play:{playSessionId}` | PlaybackInfo decisions per media source + chosen tracks, user, device (P2.2) | 24h |
| `lock:transcode:{playSessionId}` | owner | 30s, renewed |
| `lock:scan:{libraryId}` | owner | 10 min, renewed |
| `lock:streamprefetch:{item}` | owner | 1 min |
| `rl:{provider}` | token bucket | — |
| `qc:{secret}` | QuickConnect state | 10 min |
| `search:{source}:{kind}:{term}` | remote search results for one source (normalised lower-case term) | 1h |
| channel `events` | pub/sub of typed events | — |

Redis is a **cache and coordination layer only**. Everything has to be rebuildable from Postgres, and a cold Redis must never lose user data.
- **Checked (P4.6):** `TestRedisRebuildFromPostgres` writes a favourite and a progress report, empties Redis, and gets byte-identical answers (signed-in user, views, lists, Latest, Resume, Next Up, details). Tokens fall back to `access_tokens`, and stream choices are collected again (their ids are deterministic).
- **Query generation:** `q:gen` is the time of the last event, not a counter. Redis may evict it (`allkeys-lru`) while `q:*` results remain; a counter would start over and bring them back. A lost generation is set to the current time on the next read.
- **Backups (P4.6):** `deploy/backup.sh` (`pg_dump --format=custom` in the Postgres container, newest `KEEP` kept), plus `BLOCKBUSTR_SECRET_KEY`, without which sealed addon URLs and debrid keys can't be read. Restore with `pg_restore --clean --if-exists`, then restart Redis. Steps and a systemd timer are in `deploy/README.md`.

**Implemented (P1.5)** in `internal/cache`, on go-redis v9:
- Every key is prefixed `bb:`, so a Redis can be shared with other apps.
- Key builders and TTL constants live in `keys.go`. Never build key strings anywhere else.
- `SetJSON`, `GetJSON`, and `GetJSONEx` (sliding TTL, for tokens) all treat a miss as `ok=false`, not an error.
- `TryLock` / `Unlock` / `Refresh` is a single-instance lock: `SET NX PX` plus a random owner token, with owner-checked Lua for unlock and refresh. It's meant for scans and transcode sessions.
- Startup fails fast if Redis is unreachable.

## 6. Library and scanning

1. A scan is triggered by startup, fsnotify, a schedule (default 6h), `POST /Library/Refresh`, or a Stremio catalog sync.
2. Walk the paths and classify each file by extension: video, `.strm`, `.nfo`, images, subtitles (`.srt/.ass/.vtt` sidecars).
3. Parse names with the ported jellybird parser into Movie (Title, Year) or Episode (Series, Season, Episode[, EpisodeEnd]). Specials go to Season 0, and extras folders (`Featurettes`, `Extras`, `Behind The Scenes`…) are excluded from Movies.
4. Upsert the hierarchy `CollectionFolder → Series → Season → Episode` or `CollectionFolder → Movie`. A Series is keyed by folder, a Season by `(series, number)`.
5. Local files go through ffprobe in a bounded worker pool (default `NumCPU/2`). **`.strm` files are not probed during a scan.**
6. Metadata: local `.nfo` wins, otherwise TMDB lookup (title + year → tmdb id → details, credits, images). Images are stored as `source_url` and fetched lazily on first request.
7. Diff the file set against the DB. Missing files are marked `is_missing`, then deleted after a grace period (default 24h, so a flaky mount doesn't wipe the library).
8. Emit `LibraryChanged` with added/updated/removed ids, coalesced over 2s windows.

### Images (implemented, P1.17: `internal/images`, `handlers/images.go`)
- `GET`/`HEAD /Items/{id}/Images/{type}[/{index}]` is **public**, as in Jellyfin. Type names are case-insensitive. People are addressed by the same URL (`/Items/{personId}/Images/Primary` → `people.image_url`).
- The original is fetched once (TMDB URL or local file; http(s), must decode as an image, ≤30 MB) to `paths.images/orig/xx/<tag>`. Each requested size is rendered once to `paths.images/r/xx/<tag>/<w>x<h>-q<q>.jpg`.
- Sizing: `width/height` and `maxWidth/maxHeight` fit inside the box; `fillWidth/fillHeight` cover it (the client crops). Images are never upscaled, and results round up to 20 px to bound the cache. Concurrent identical requests share one fetch/render (singleflight); files are written atomically.
- **Headers like 12.1.0:** `Cache-Control: public, max-age=31536000, immutable` when the URL has `tag=`, otherwise `public`; `ETag: "<tag>"`; `Last-Modified`; `304` on revalidation. A missing image returns 404 with a JSON string: `"Luca does not have an image of type Thumb"`.
- **Format:** JPEG, or PNG for PNG sources (logos). Jellyfin answers WebP to browsers that accept it, but there's no pure-Go WebP encoder and every captured client accepts JPEG, so `Vary: Accept` is not sent.
- A post-scan `images` hook computes dimensions and **blurhash** (3×4/4×3 components from a 32 px thumbnail) for each library's images, so `ImageBlurHashes` can be sent before an image is ever requested.
- **Not yet:** cache eviction, prefetching person images, local artwork (`poster.jpg`, `fanart.jpg`).

### Metadata (implemented, P1.16: `internal/metadata`)
- Runs after every successful library scan for items that were never refreshed, are unmatched and older than 7 days, or are matched and older than 30 days. Series run before Seasons before Episodes.
- **Local `.nfo` first:** `<stem>.nfo` or `movie.nfo` for movies, `tvshow.nfo` in the series folder, `<stem>.nfo` for episodes. A URL-only nfo contributes its IMDb/TMDB id.
- **TMDB:** the id comes from the nfo, from `/find` by IMDb id, or from a search by title + year. A match needs an exact title (case, accents and punctuation ignored) within ±1 year, or a single result with a fitting year. **A wrong match is worse than none.** Seasons and episodes use the parent series' TMDB id, and each season is fetched once per run.
- **Merge rule:** the nfo wins wherever it has a value; TMDB fills the rest (`metadata_source` = `nfo`, `tmdb` or `nfo+tmdb`).
- **Stored:** names (sort names re-derived for movies/series; episode/season sort names stay number-based), overview, tagline, certification for the metadata language's country, community rating, premiere/end dates, year, provider ids, genres, studios (TMDB networks for shows, like Jellyfin), people (top-25 cast, directors, writers, episode guest stars; deterministic person ids so people are shared across titles), and Primary/Backdrop/Logo URLs. Image tags are a hash of the URL.
- TMDB season names that only repeat the show name are ignored ("Season 1" stays).
- **Rescans never overwrite** a name/sort name/year once metadata is applied.
- Without `BLOCKBUSTR_TMDB_API_KEY`, only `.nfo` files are used.

### Probing (implemented, P1.13: `internal/media`)
- `Prober.Probe(ctx, target, Options{Remote})` runs `ffprobe -show_format -show_streams -show_chapters`. Remote targets add `-probesize 10M -analyzeduration 5M`, and the caller's context deadline (15 s for `.strm`) kills a stuck probe.
- `media.Info` keeps **all** streams (Jellyfin lists image subtitles too), chapters, and an attachment count (MKV fonts, needed for ASS burn-in later).
- Per-stream bitrate falls back to Matroska's `BPS` tag. `VideoRange`/`VideoRangeType` use Jellyfin's enum names: SDR, HDR10, HLG, DOVI, DOVIWithHDR10/HLG/SDR/EL. **HDR10+ is not detected** (it needs frame-level side data), so DV + HDR10+ reports `DOVIWithHDR10`.

### Scanner (implemented, P1.14: `internal/library`)
- Libraries come from `config.yaml` `libraries:` and are synced by name at startup, each with one CollectionFolder item.
- Scans run on start, every `scan.interval` (6h), and on `POST /Library/Refresh`, one library at a time under the Redis scan lock (refreshed during long scans).
- **Movies:** one item per file; title and year from the file name, falling back to the folder (`folderTitle`, which keeps "The Office (US)" intact).
- **TV:** top-level folder = Series. A `Season NN`/`S03`/`Specials` folder or the parsed SxxEyy gives the Season. The episode title is the text after `SxxEyy… - `, up to the release tags.
- **Files:** a file etag is `size-mtime`, and a `.strm` etag is a hash of the target. Only items whose source etag differs are (re)probed, in a pool of `scan.probe_workers`. Probe failures are stored on the source and not retried until the file changes.
- **Missing files:** unseen items get `missing_since` (hidden) and are deleted after `scan.missing_grace` (24h); empty Seasons/Series are removed afterwards.
- Seen-ness is compared on the **database clock** (`DBNow`), not the app's.
- **Watching (P1.14b, `library/watch.go`):** with `scan.watch` (default on), every folder under each library path is watched with fsnotify (inotify isn't recursive, so new folders are added as they appear). A change rescans **that library only** (`TriggerLibrary`), once nothing under it has changed for `scan.watch_delay` (30s), so a long copy is one scan. Ignored: hidden files and folders, and partial downloads (`.part`, `.tmp`, `.crdownload`, `.!qB`…). A lost-events overflow rescans every library. A missing root, or hitting `fs.inotify.max_user_watches`, is logged; those folders rely on `scan.interval`, as do network shares, which send no events. Changes on the host reach the container through the bind mount (verified live).
- **Sidecar subtitles (P2.8, `library/sidecar.go`):** `<stem>.srt|.ass|.ssa|.vtt` and `<stem>.<tags>.<ext>` next to a video or `.strm`.
  - Tags: a language (`en`, `eng`, `pt-BR` → ISO 639-2 via x/text), `forced`/`foreign`, `default`, and `sdh`/`hi`/`cc` (hearing impaired).
  - They're stored as external Subtitle streams numbered after the probed ones, with `media_streams.external_path` (migration 00011). `delivery_url` is client-facing, so it can't hold the path.
  - Their names, sizes and mtimes are folded into the source etag, so adding or editing a sidecar re-reads the source at the next scan (or watcher event), and unchanged ones don't.
- **Not yet:** multi-file movie versions grouped into one item.

### `.strm`
- **Observed in Jellyfin 12.1.0 (recon, Findroid 1.1.0):** for a `.strm`, `PlaybackInfo` returns a MediaSource with `Protocol: "Http"`, `IsRemote: true`, `Path` = **the raw `.strm` URL**, and `SupportsDirectPlay/DirectStream/Transcoding` all `false`, even though the streams were probed. The client then opens `Path` itself and never calls `/Videos/{id}/stream`. So playback only works if the *client device* can reach the `.strm` host, and the URL (including any `sig=`/token) is exposed to every client.
- **blockbustr does it differently:** `Path` and `DirectStreamUrl` always point at blockbustr's own `/Videos/{id}/stream?static=true&MediaSourceId=…`, with `Protocol: "File"`-style semantics. That endpoint 302s to the resolved URL (or proxies it, §8.2; debrid links are always proxied). Clients only need to reach blockbustr, and raw URLs are never sent. Remote sources' `Path` is signed with an expiry (P3.10, §8.2). Contract tests must allow this deliberate difference.
- Content is a single URL (trimmed; `#` comments ignored).
- A jellybird target (`…/stream/{realdebrid|torbox}/{torrent}/{file}`, any host or base path; the `sig` is ignored) is resolved straight through blockbustr's own account for that provider, skipping jellybird. If blockbustr has no such account, or the torrent isn't on it (jellybird may use another account), the URL is followed as before, with a warning. *(Implemented P3.2.)* What clients receive is blockbustr's signed, expiring stream URL (P3.10, §8.2), never the target.
- On first PlaybackInfo, resolve and ffprobe (`-analyzeduration 5M -probesize 10M`, 15s timeout), then persist the streams. If probing fails, return a MediaSource with minimal info (container guessed from the URL, `SupportsDirectPlay: true`) so playback can still be tried.
- **Implemented (P2.4b):**
  - `Scanner.ProbeRemote` (`library/remote.go`) runs on the first PlaybackInfo of a source never probed. One probe runs per item (singleflight), and the result replaces the item's source. A failure is recorded (`probe_error`) and not retried until the `.strm` changes.
  - **Media sources never carry the target.** A remote source's `Path` is `{server}/Videos/{id}/stream?static=true&MediaSourceId={msId}` (`Protocol: Http`, so clients open it), built from `server.external_url` or the request's scheme and host. This is a deliberate difference from Jellyfin, which exposes the URL.

## 7. Stremio addons

### 7.1 Protocol client
- `GET {base}/manifest.json` → id, name, version, `resources` (catalog, meta, stream, subtitles), `types`, `catalogs[]`, `idPrefixes`.
- `GET {base}/catalog/{type}/{id}[/{extra}].json` → `{metas:[…]}`. Extras: `skip=N`, `search=…`, `genre=…`.
- `GET {base}/meta/{type}/{id}.json` → `{meta:{…, videos:[{id, season, episode, title, released}]}}`.
- `GET {base}/stream/{type}/{id}.json` → `{streams:[{url | infoHash+fileIdx | externalUrl, name, title, behaviorHints:{bingeGroup, filename, videoSize}}]}`. Series ids look like `tt1234567:1:2`.
- `GET {base}/subtitles/{type}/{id}.json` → `{subtitles:[{url, lang}]}`.
- Configured addons (Torrentio, Comet, …) embed their config in the base URL. Treat the whole URL as a secret.
- **Implemented (P3.3, `internal/stremio`):**
  - **Addon URL:** `BaseURL` accepts what users paste (`…/manifest.json`, `stremio://…`) and keeps the base. Errors name only the scheme and host (`Redact`); cache keys use `AddonKey` (16 hex of the base's sha256), so a changed configuration is a different addon.
  - **Requests:** 6 s each (`DefaultTimeout`, or the caller's earlier deadline), 16 MB body cap, `User-Agent: blockbustr`. Paths are sent exactly as encoded: extras are `name=value` joined by `&`, values escaped like `encodeURIComponent` (space `%20`). Go would otherwise turn an escaped `/` or `&` in a search term into a separator.
  - **Caching:** streams for 30 min and metas for 24 h under `stremio:streams|meta:{addonKey}:{type}:{id}`. An empty stream list is cached too. Errors are never cached.
  - **Manifest:** `resources` may be bare names or objects narrowing `types`/`idPrefixes` (Torrentio uses objects). `Supports(resource, type, id)` applies that. `CatalogDef.Accepts`/`Requires` read `extra` and the legacy `extraSupported`/`extraRequired`.
  - **Real shapes (Cinemeta, Torrentio, 2026-10-06):** numbers where strings are documented (`moviedb_id`, sometimes `imdbRating`, read through `Text`), a null `director`, episodes named by `name` with both `episode` and legacy `number`, and stream details in `title` (newer addons use `description`; `Details()` picks). An infoHash is lower-cased. `Playable()` is a `url` or an `infoHash`; `externalUrl`/`ytId` aren't.
  - **Tests:** real trimmed responses in `internal/stremio/testdata`; a live test against Cinemeta and Torrentio runs with `BLOCKBUSTR_LIVE_STREMIO=1` (passed 2026-10-06).

### 7.1b Admin API (implemented, P3.4: `stremio.Registry`, `handlers/addons.go`)
blockbustr's own routes, under `/blockbustr`, admin token required, JSON errors `{"Error": "…"}`. An addon's URL is **write-only**: no response or log carries it, only its `Host`.
- `GET /blockbustr/addons` lists addons, highest `Priority` first, with their catalogs. `GET /blockbustr/addons/{id}` returns one.
- `POST /blockbustr/addons {Url, Priority}` takes the URL as pasted (`…/manifest.json`, `stremio://…`), fetches the manifest and stores the addon with its catalogs, all disabled. Errors: 400 for a bad URL, 409 if the same configuration exists (`|` and `%7C` count as the same), 502 if the addon can't be fetched or isn't a manifest, and **503 without a valid `secret_key`**.
- `POST /blockbustr/addons/{id} {Enabled?, Priority?}` changes the given fields. `DELETE` answers 204 and takes the catalogs with it.
- `POST /blockbustr/addons/{id}/refresh` refetches the manifest. New catalogs appear disabled, renamed ones keep their state, and ones it no longer lists are removed.
- `POST /blockbustr/addons/{id}/catalogs/{type}/{catalogId} {Enabled}` enables or disables a catalog as a library. A catalog that `Requires` an extra (search-only, or genre-required like Cinemeta's `year`) can't be enabled (400).
- `Registry.Base(row)` opens an addon's URL for the sync and stream jobs.

### 7.2 Catalogs as libraries
- **Names (2026-10-07):** a new catalog library is named after the catalog alone, with the kind added when the name doesn't say it (`stremio.LibraryName`: "Popular" → "Popular Movies" / "Popular Shows"; AIOStreams' "Popular Movies" stays). The addon's name was dropped ("AIOStreams | name Popular" read badly in the apps); a clash still gets " (2)". Admins rename a catalog library with `POST /blockbustr/libraries/{folderId}` `{"Name"}` (admin UI, Libraries page): library and folder together, 404 for config.yaml libraries (named there), 409 for a taken name, and a `LibraryChanged` event so apps refresh. Syncs keep the name.
- Each enabled `stremio_catalogs` row maps to a `stremio` library (or a BoxSet inside one).
- A sync job pages the catalog (default 2 pages / 100 items, configurable) and upserts items with `source_kind='stremio'` and `stremio_ref`. Metadata is enriched from TMDB when the id is IMDb.
- Series episodes are created from `meta.videos`.
- Search across addons is the core feature described in §7.4.
- **Implemented (P3.5, `stremio.Syncer`):**
  - **When:** at start, every `stremio.sync_interval` (6 h; `0s` means only at start and on changes), and right after the admin API changes an addon or catalog.
  - **Libraries:** one `libraries` row per enabled movie/series catalog: `kind='stremio'`, named "{addon} {catalog}" with a `(2)`… suffix if the name is taken. `options` holds `collectionType` (`movies`/`tvshows`, which `ListCollectionFolders` reports as the kind so every handler treats the library like a normal one), `addonId`, `catalogType` and `catalogId`. A disabled catalog or addon disables its library; re-enabling brings the same library and items back. Startup's config library sync no longer disables `stremio` libraries.
  - **Titles:** the first `stremio.catalog_pages` pages (default 2; `skip` = titles so far, since page sizes differ; only when the catalog accepts `skip`), deduplicated. Each is upserted with `source_kind='stremio'`, `path` = `stremio:{type}:{id}` (the unique upsert key), `stremio_ref` = `{addonId, type, id}`, an Imdb id (`tt…`) and Cinemeta's `moviedb_id` as Tmdb, year, release date and overview. Artwork (Primary/Backdrop/Logo) comes from the catalog until metadata takes over. As with files, applied metadata wins over the catalog's name, year and overview.
  - **Episodes:** for series, `meta.videos` from the catalog's addon, or else the highest-priority addon serving `meta` for that id, 4 at a time and cached 24 h. Episodes that haven't aired yet are skipped, season 0 is "Specials", and `thumbnail` becomes the episode's Primary image.
  - **Change:** titles that leave the catalog are hidden at once and deleted after `scan.missing_grace` (24 h). A series whose meta fails keeps its episodes. A catalog whose first page fails, or which comes back empty, is left as it was. Empty series are kept (episodes may come later, P3.15).
  - **Enrichment:** the metadata refresher runs on the library afterwards. It now looks up a stored Imdb id with TMDB `/find` (catalog items have no `.nfo`), and it skips `.nfo` lookups for `stremio:` paths.
  - **Playback placeholder:** until streams are collected (P3.7), a catalog title's one MediaSource is a remote placeholder. It's named after the title, `Protocol: Http`, and its `Path` is this server's stream URL, never the `stremio:` path. Play answers 502 for now.
  - **Live (2026-10-06, test DB):** Cinemeta's popular movies and series synced 95 movies, 100 series and 9,421 episodes in 11 s.

### 7.3 Stream resolution (at PlaybackInfo)
1. Collect streams from every enabled addon that lists `stream` for the type and id prefix, in parallel, with a 6s timeout per addon. Cache the results (§5).
2. **Rank** with a score: resolution (2160 > 1080 > 720), whether it's cached on debrid (a big bonus; addons often mark `[RD+]`, or we check with the provider), codec preference vs the DeviceProfile (HEVC/AV1 penalised if the client can't decode them), size within the user's bitrate cap, the release-group allow/deny list, and the language.
3. Take the pick → one `MediaSource` each, with `Name` = a short label (`2160p HDR • 18.2 GB • RD+`). **Quotas before rank** (2026-10-06): `uhd_slots` (3) for 2160p-and-up and `hd_slots` (4) for everything below, filled best-first from the device-ranked list; slots a bucket can't fill spill to the best remaining ("best available"), and the final list is best-first. A profile with a height cap never sees past it — over-cap streams are dropped from that PlaybackInfo's pick, so their slots go to versions the client can play.
4. Resolve when the stream is requested, not at PlaybackInfo: `url` is used directly. `infoHash` goes through `provider.AddMagnet` → select file (`fileIdx`, or the largest video) → unrestrict → CDN URL, cached in `link:*`.
5. Not cached on any debrid: return the source with `Name` suffixed `• not cached` and start the debrid download in the background. Never block PlaybackInfo for more than ~8s.
- **Implemented (P3.6, `stremio.Collector` and `stremio.Rank`):**
  - **Collection:** every enabled addon whose manifest serves `stream` for the type and id prefix is asked in parallel, with `stremio.streams.timeout` (6 s) each. A slow or failing addon is logged by host and left out. Offers keep the addons' priority order. Enabled debrid accounts are then asked about the torrents' hashes (`InstantCheck`, 2 s budget, failures ignored). Real-Debrid no longer offers that check, so for RD the addon's own markers carry it.
  - **Labels (`Parse`):** best effort from the name, details and filename. Height (`2160p`…, or `4k`/`UHD`), HDR, Dolby Vision, codec (hevc/av1/vp9/h264), size (`videoSize`, or `💾 15.98 GB`), seeders (`👤`), the release group (`…-GROUP[.ext]`, `- GROUP`, minus a trailing `[TGx]`), languages from Torrentio's flags plus `multi`, the cached markers `[RD+]`/`⚡`, the uncached marker `[RD download]`, CAM/TS/screener (release name only), and remux. A direct `url` counts as cached.
  - **Score:**
    - +1000 when cached;
    - height 2160 = 400, 1080 = 300, 720 = 200, 576 = 120, 480 = 100, unknown = 150;
    - −250 when the height is above the client's cap;
    - −150 for HEVC or AV1 the client can't decode;
    - −50 for HDR/DV on an SDR client;
    - −200 when size ÷ runtime is over the bitrate cap;
    - +100 for an allowed group;
    - language +80 for a match, +40 for multi, −300 for a miss (an unflagged release counts as English; no preference is neutral);
    - up to +10 for seeders, so they only break ties.
    - A denied group is never offered, and neither is a CAM / telesync / screener rip, even a cached one (user decision 2026-10-07; it used to score −2000 and could fill an empty HD slot).
  - **Rank:** only playable streams (`url` or `infoHash`). Duplicates by infoHash+fileIdx or URL keep the first copy, from the higher-priority addon. The sort is stable, so equal scores keep addon order.
  - **Config:** `stremio.streams: { timeout: 6s, uhd_slots: 3, hd_slots: 4, languages: [], allow_groups: [], deny_groups: [], probe_versions: 0 }` (0–10 each, sum ≥ 1; `uhd_slots` counts 2160p-and-up, `hd_slots` the rest, with spill). The client side (`Prefs`: height and bitrate caps, HEVC/AV1/HDR support, runtime) comes from the DeviceProfile in P3.7.
- **Implemented (P3.7, `handlers/streams.go`):**
  - **When:** PlaybackInfo on a catalog title (`source_kind='stremio'`, `path` = `stremio:{type}:{id}`) that has no stored sources collects and ranks its streams, and returns the quota pick (`uhd_slots` + `hd_slots` with spill, §7.3 step 3) as MediaSources, best first. If collection fails or finds nothing, the placeholder stays. **Opening a title's details with no set remembered also collects in the background** (P3.7 follow-up, 2026-10-06): the details answer itself keeps the placeholder, and the next refresh lists the versions without playing first (Infuse only shows them after its metadata refresh either way). One collection per title at a time (`lock:streamprefetch:{item}`, 1 min — which also throttles retries while an addon fails), at most 2 across titles, so a client syncing a whole catalog library can't flood the addons; PlaybackInfo still re-picks with the client's profile on every play, so the prefetch never changes what a play offers.
  - **Client preferences** (`streamPrefs`), read from the DeviceProfile:
    - HEVC/AV1: a Video DirectPlayProfile lists the codec, or lists no codecs at all.
    - HDR: a Video CodecProfile `VideoRangeType` condition names HDR or DOVI (no such condition means HDR is fine).
    - Height cap: `LessThanEqual` on Height, or on Width mapped to a height (3840→2160, 1920→1080, 1280→720).
    - Bitrate cap: the request's `MaxStreamingBitrate`, else the profile's.
    - Runtime: the item's.
    - With no profile at all (GET PlaybackInfo), anything plays, so nothing is penalised on a guess.
  - **Sources:**
    - `Protocol: Http`, `IsRemote`; `Path` is the server's own stream URL, so the target never reaches clients.
    - `Container` comes from the file name or URL extension, `Size` from the labels, and `Bitrate` is estimated from size ÷ runtime. No MediaStreams and no play decision until the source is probed (P3.8), like an unprobed `.strm`.
    - `Name` is a label: `2160p DV HEVC Remux • 29.2 GB • Torrentio • cached`. `cached` appears only for torrents known to be cached; `not cached` only when the addon says so.
  - **IDs:** each choice's id is UUIDv5(item id, `url:{url}` or `bt:{magnet}`), so it is stable across calls. The first source in a response also answers to the item id, so the details placeholder's id keeps working.
    - A PlaybackInfo asking for the item id gets every choice.
    - Asking for a choice's id gets that one, even if it has dropped out of the latest pick.
  - **Remembered choices:** the Redis key `streamset:{item}` (12 h, refreshed by each PlaybackInfo) holds the latest choices first, then earlier ones (up to 12), so a client still playing an older pick finds it.
    - Stream, HLS and subtitle requests look sources up through it (`loadPlaySources`). If it has expired, they collect again with permissive prefs.
    - The details of a single item list the remembered choices as versions. Lists and details never ask the addons themselves.
  - **Probed choices and audio language (2026-10-07, AIOStreams):**
    - Multi-audio releases ("iTA-ENG", Russian dubs first) default to another language, and unprobed choices had no tracks to switch to. Ready choices (a direct URL or cached on debrid, never a torrent or `[RD download]`, which would start a download) are now resolved and ffprobed: after a pick, up to 3 at a time across requests, with PlaybackInfo waiting at most 5 s. Opening a title's details probes in the background. A torrent choice is probed after its first successful play. Results are stored per choice in Postgres (`choice_probes`, 2026-10-12; Redis `probe:choice:{id}` before, lost on every Redis restart). Reads mark a probe used at most daily, and a daily job drops probes of versions not offered for 30 days; a title's probes go with it. A probe whose turn comes after the same version's probe was stored isn't redone (details and PlaybackInfo both queue a title's versions; live, one version was probed twice on play).
    - A probed choice reports its container, bitrate, runtime and every track (addon subtitles stay at 100+), so clients can switch audio and subtitles, and PlaybackInfo decides direct play or transcode as for any probed source. Its default audio is the first track in the preferred language.
    - **Preferred language:** `stremio.streams.languages`, else `metadata.language`'s ("en-US" → en). A release in the wanted language only ranks slightly (−20) above one that mixes it with others.
    - Live: Conclave and Dune: Part Two (AIOStreams) list up to 18 audio tracks; Russian- or Italian-first releases start in English; probes take 4–13 s each, so a title's first PlaybackInfo may not have them yet.
    - **Speed (2026-10-07):**
      - Probes mostly wait on round trips through the addon's proxy, not on data (2 MB vs 10 MB probe size made no difference). So **8 run at once**, slots are taken in rank order (the likely pick first), and chapters aren't read. A title's versions now finish together in about 8 s instead of about 20 s.
      - Turning off AIOStreams' own proxy (MediaFlow/StremThru) for debrid streams would cut a hop for probes and playback. Links stay private either way, since blockbustr proxies addon links.
    - **Probe limit (2026-10-08):** each probe reads up to 10 MB through the debrid service (remote traffic when it runs from a datacenter). `stremio.streams.probe_versions` (0–20, 0 = all; on the Settings page) probes only the first N ready choices of a pick, best first. The choice a client asks for by id goes first, so it's always probed. An unprobed choice still plays; its decision just has no tracks to go on.
    - **First open shows versions:** a title's details wait up to **5 s** for its first collection (AIOStreams answers a new title in 3.5–4 s); live, six new titles each showed 7 versions on first open in 2.8–4.5 s.
      - A slower collection finishes in the background and publishes `LibraryChanged`/`ItemsUpdated` for the item, so apps that listen refresh it. Another event follows once its versions are probed.
      - **Two at once (2026-10-12):** clients ask for a title's details twice at the same moment, on two connections. The second request found the first's collection running and answered at once without versions, and that was the answer the app showed, until the title was opened again. Requests for a title now share its collection in flight (`api.prefetches`), so both wait for it.
      - A background collection now frees its slot as soon as the versions are picked. Holding it through probing had made titles opened in quick succession skip their collection.
  - **Targets:** a `url` stream keeps its URL. An infoHash stream is stored as `magnet:?xt=urn:btih:{hash}&bb.file={fileIdx}&bb.name={filename}`, which `resolve.FromURL` reads back as a Torrent source.
- **Implemented (P3.8, `resolve/torrent.go`):** a Torrent source resolves through a debrid account.
  1. **Find:** a torrent already on an account (`debrid_torrents`, accounts in priority order) is used if the account still has it.
  2. **Add:** otherwise the magnet goes to the first account (by `debrid_accounts.priority`) that reports the hash cached, or else to the first account. One add per hash at a time (singleflight). The account and torrent id are remembered.
  3. **Status:** a ready torrent picks its file, then `FileLink` gives the CDN link, cached in `link:*` for the provider's lifetime. The file is matched by the addon's `filename` (base name, case-insensitive), else by `fileIdx` (counting every file in torrent order, which the accounts list once all files are selected), else it's the largest video.
     - A torrent still downloading answers `resolve.ErrDownloading`. The stream endpoint and HLS master then return **503 with `Retry-After: 60`**, and the account keeps downloading.
     - A failed torrent is deleted from the account and forgotten.
  4. **Uncached at PlaybackInfo:** nothing is added when sources are offered, so browsing never fills an account. The download starts on the first stream request of an uncached choice; that's how step 5's "start it in the background" is done.
  5. **Feedback into ranking:** torrents `ready` in `debrid_torrents` count as cached when ranking (`Collector.Known`). Real-Debrid can't be asked about its cache any more, so a title played once ranks as cached afterwards.
  - Providers gained `Torrent(ctx, id)`: RD `/torrents/info/{id}`, TorBox `/torrents/mylist?id=` (bypassing TorBox's list cache).
- **Implemented (P3.9, addon subtitles):** at PlaybackInfo on a catalog title, every enabled addon serving `subtitles` for the type and id prefix is asked in parallel with the streams (same timeout; lists cached 6 h in `stremio:subs:*`). OpenSubtitles v3 lists dozens per title (92 for one Game of Thrones episode).
  - **Picked:** the languages in `stremio.subtitles.languages` (ISO 639-1; empty means English), up to `per_language` (3) each and 20 in all, in that language order and then the addons' order, deduplicated by URL. Codes are read as ISO 639-2 (`eng`, `ger`→`deu`, and OpenSubtitles' own `pob`→`por`, `scc`→`srp`, `chi`/`zht`→`zho`).
  - **Offered:** remembered with the stream set and attached to **every** choice as external SubRip tracks from index 100, which leaves the low indexes free for the choice's own tracks once probed. The track's `Title` is the addon's name. An undecided source (no video stream known) still gets `DeliveryMethod: External` and a `DeliveryUrl` for them, and its direct-play answer is left alone.
  - **Served:** through the usual subtitle endpoint. The subtitle store downloads a remote track once into its cache (at most 5 MB), so conversion (SRT/WebVTT/ASS, `startTicks` shift) and burn-in work as they do for a sidecar file. A request for an external track never resolves the video, so subtitles load even while a torrent is still downloading.
  - **Config:** `stremio.subtitles: { languages: [], per_language: 3 }`.
- **Hardening from the first live test (2026-10-07, Torrentio with an RD key):**
  - **Markers beat URLs.** A debrid-configured addon gives every stream a `url`. `[RD+]` marks one cached (`Info.Debrid`); `[RD download]` marks it uncached and ranked as such, because playing it starts a download and plays a placeholder video. Only an unmarked URL counts as ready.
  - **Notice videos are failures.** Torrentio (and look-alikes) never return an error: a resolve URL redirects to `/videos/failed_access_v3.mp4`, `failed_infringement…`, `downloading…`. `resolve` treats an `.mp4` under `/video(s)/` or `/static/` named `failed…`, `error…`, `limit…`, `unavailable…`, `no_…` as `ErrPlaceholder`, and `downloading…` as `ErrDownloading`. These are never cached as links.
  - **`User-Agent: blockbustr`** on following and proxying links: Torrentio's Cloudflare answers Go's default agent with 403.
  - **Addon links are always proxied** for catalog titles, never redirected. A URL from a configured addon may carry its credentials (a debrid key in Torrentio's or AIOStreams' resolve URL), and a proxy host (StremThru, MediaFlow) isn't recognisable as debrid.
  - **Fallback (`playLink`, stream and HLS).** When the player asks for the default source (no id, or the item id), versions are tried in ranked order and the first that resolves plays.
    - A version that fails for good (anything but still downloading) is remembered in `streambad:{item}` for 6 h. It's skipped by the default and no longer offered by PlaybackInfo.
    - A version picked by its own id fails as itself (502, or 503 while downloading).
  - **Accounts:** adding a torrent falls through to the next account when one refuses (a revoked key, an outage), though not for a blocked torrent (RD `451 infringing_file`), which no account will take. Each account's key is checked at start (`AccountInfo`), and a refusal is logged as a warning.

### 7.4 In-client search and discovery (core feature)
Every captured client searches through `GET /Items?searchTerm=…&recursive=true` (Jellyfin Android sends three in parallel, split by `includeItemTypes`/`excludeItemTypes`/`mediaTypes`; §3.5). blockbustr answers those with **library matches first, then remote matches**, so the app's normal search becomes "search everything".

1. **Sources** (pluggable `search.Provider`, queried in parallel with a ~1.5s budget, results cached in Redis `search:*`):
   - **Cinemeta** (`https://v3-cinemeta.strem.io`, Stremio's official metadata addon): `/catalog/{movie|series}/top/search={term}.json`. No API key; this is the default.
   - **TMDB** `/search/multi` when `metadata.tmdb_api_key` is set (better artwork, localisation).
   - Every enabled **Stremio addon with a search-capable catalog** (`extra: [{name: "search"}]` in its manifest).
2. **Merging:**
   - Dedupe by provider IDs (IMDb > TMDB > TVDB). If a title is already in the library, show only the library item.
   - Map the request's `includeItemTypes`/`excludeItemTypes`/`mediaTypes` to movie/series and respect them. Remote items never match `LiveTvProgram`, `Audio`, etc.
   - Respect `limit` per source.
3. **Stable, addressable items.** Clients immediately call `/Items/{id}`, `/Items/{id}/Images/Primary`, `PlaybackInfo`, favourites, and so on with the IDs they got.
   - Each remote result is **upserted into Postgres** as an item in a hidden built-in `discover` library (`source_kind='stremio'`, `stremio_ref` = `{type, id: "tt0133093"}`, provider IDs, poster/backdrop URLs in `images`).
   - The item ID is **deterministic**: UUIDv5(namespace, `"imdb:tt0133093"`, or `"tmdb:movie:603"` if there's no IMDb ID). A repeated search returns the same ID, and a client's cached ID keeps working.
   - The `discover` library is not listed in `/UserViews`.
   - GC: `discover` items nobody has played, favourited or resumed are deleted after `search.retention` (default 7 days). Playing or favouriting one keeps it.
4. **Series on demand.** When a remote Series is opened (`/Shows/{id}/Seasons` or `/Episodes`), fetch its episode list from the addon's `meta` (`videos[]`) or TMDB, and upsert Seasons/Episodes with deterministic IDs (`"imdb:tt0944947:1:2"`).
5. **Playback:** `PlaybackInfo` on a remote item runs the §7.3 stream collection and ranking, then debrid resolution. Nothing has to be "added" first. Optionally (config), playing a title also adds it to the debrid cloud so it's cached next time.
6. **Client presentation, to verify with real apps (risk R6):**
   - Remote items carry `LocationType: "FileSystem"`, because some apps hide `Virtual`.
   - They carry a **placeholder MediaSource** (`Protocol: Http`, no streams yet) because some apps hide the Play button when `MediaSources` is empty.
   - The `Overview` gets a short source line ("Not in your library · via Torrentio").
   - Verify per client in the P3 manual matrix.
7. **Later (optional):** `/Items/Suggestions` and the home rows can also be filled from addon catalogs ("Trending on Cinemeta"), driven by the same machinery.
8. **Implemented (P3.12–P3.15, `stremio.Discover`, migration 00015):**
   - **Sources:**
     - **TMDB** (`stremio.TMDBSearch`, when `metadata.tmdb_api_key` is set) is the primary source. It runs `/search/multi` (`metadata.language`), maps the top 12 results to IMDb ids through `/external_ids` in parallel, and drops results without one. Mappings are cached 30 days, a missing one 1 day; transient errors aren't cached.
     - **Addons:** each enabled addon with a movie or series catalog that accepts `search` (and requires nothing else), one catalog per addon and kind. Their results are merged in after TMDB's.
     - **Cinemeta** is built in for a kind neither TMDB nor an addon covers (`search.cinemeta_fallback`): blockbustr without a TMDB key.
     - **Timing:** sources run in parallel within `search.timeout` (3 s). Once TMDB has answered, the others get at most 1 s more. A source that misses the cut finishes in the background and caches its answer.
     - **Caching:** each source's results are cached 1 h (`search:{source}:{kind}:{term}`). Only IMDb-keyed results (`tt…`) are kept, because stream addons look titles up by them.
     - **Live:** uncached searches take 0.2–1.3 s; TMDB finds misspellings ("oppenhiemer").
   - **Merge:** kinds interleaved by rank (movie 1, series 1, movie 2…), each IMDb id once, higher-priority addons first. A title already in an enabled library (`LibraryItemsByImdb`) is returned as the library's item. `/Items` and `/Search/Hints` put remote matches after the library's (`withRemoteMatches`).
   - **Discover library:** `kind='discover'`, named `blockbustr:discover`. It has no CollectionFolder, so it isn't a view, and `DisableLibrariesExcept` skips it.
     - Items are upserted with **id = UUIDv5(ns, "imdb:tt…")**, `path` = `stremio:{type}:{id}` (so P3.7–P3.9 streams and subtitles work unchanged), the addon's poster/backdrop/logo, year and overview. The metadata refresher (TMDB) then runs on the library in the background.
     - `pg.ItemQuery` leaves discover items out unless the query is by ids, by parent, or by the user's state (played, favourite, resumable). Browsing, Latest and the library part of a search never show them.
   - **Series on demand:** opening a discover series (`/Shows/{id}/Seasons|Episodes`, or `/Items?ParentId=`) fetches its `meta.videos`, from an addon serving `meta` or else Cinemeta, through the catalog sync's episode writer. This happens once per 12 h (`discover:eps:{id}`). Season and episode ids are stable while the series exists (keyed by path), not UUIDv5.
   - **Cleanup:** hourly, titles not found by a search for `search.retention` (7 days) are dropped, together with their seasons and episodes. A title stays while anyone has played, favourited or started it or one of its episodes. Found again later, it gets the same id.
   - **Presentation (P3.16):**
     - What found titles report: `LocationType: FileSystem`, `PlayAccess: Full`, `MediaType: Video`, the TMDB runtime, genres and cast.
     - Sources: a remote placeholder MediaSource before the first PlaybackInfo, and the stream choices after.
     - Overview: ends with "Not in your library · streams from your addons", added at DTO time only, for top-level addon titles with no library folder (`foundBySearch`).
     - **Open question for the client checks:** they have no `ParentId`, where Jellyfin always reports the library folder.
   - **Live (2026-10-07):** "paddington" and "breaking bad" in 1.0–1.4 s, with titles not in any library. *Paddington in Peru* plays through Torrentio RD; *Breaking Bad* shows 6 seasons when opened.

## 8. Playback

### 8.1 PlaybackInfo
Input: `DeviceProfile`, `MaxStreamingBitrate`, `StartTimeTicks`, `AudioStreamIndex`, `SubtitleStreamIndex`, `MediaSourceId`, `EnableDirectPlay/DirectStream/Transcoding`, `AutoOpenLiveStream`.

For each MediaSource, run `media.Decide(profile, source)` (ported from jollyrogarr's `decide.go`, extended to read Jellyfin's `DirectPlayProfiles`, `TranscodingProfiles`, `CodecProfiles` and `SubtitleProfiles`):
- **DirectPlay**: container, video codec and audio codec are all supported, and the bitrate is under the cap → `SupportsDirectPlay=true`, `Path`/`DirectStreamUrl` = `/Videos/{id}/stream?static=true&MediaSourceId=…&api_key=…`.
- **DirectStream (remux)**: the codecs are OK but the container isn't (e.g. MKV → client wants MP4/TS) → HLS with `-c copy`.
- **Transcode**: otherwise → `TranscodingUrl=/Videos/{id}/master.m3u8?…`, `TranscodingSubProtocol=hls`, `TranscodingContainer=ts|mp4`.

The response carries a `PlaySessionId` (uuid). Remember the chosen decision in Redis under that id.

**Decision engine (implemented, P2.1: `internal/media/decide.go`).** `media.Decide(profile, source, options)` has its own `DeviceProfile` types mirroring Jellyfin's JSON (media doesn't import jfapi), so the request's profile decodes straight into them.
- **Direct play** needs all of:
  - a Video DirectPlayProfile that takes the container and both codecs (empty list = any);
  - Container and CodecProfile conditions that hold;
  - a source bitrate within `MaxStreamingBitrate` (the request's, else the profile's);
  - a chosen subtitle that doesn't need burning in.
- **Direct stream** = direct play, or *only* the container is wrong and the video can be copied into the first Video TranscodingProfile (remux). **Transcoding** = the profile has a Video TranscodingProfile. Each flag can be disabled per request.
- **Reasons** are Jellyfin TranscodeReason names, **sorted in its enum order**:
  - the direct play failures;
  - plus `VideoCodecNotSupported`/`AudioCodecNotSupported` when the transcoding profile can't take the source codec;
  - a failed condition maps to its property's reason (VideoLevel → VideoLevelNotSupported…);
  - an unknown property value fails a condition only when `IsRequired`.
- **Container** is the alias the client listed, in ffprobe order: a stored `mp4` is `mov` to Streamyfin and `mp4` to Jellyfin Android, as observed. Codec aliases: hevc/h265, srt/subrip, pgs/pgssub/hdmv_pgs_subtitle, vtt/webvtt, dts/dca, and `pcm` covers `pcm_*`.
- **Transcode target:**
  - the profile's codecs filtered to what we encode (video h264/hevc; audio aac/mp3/ac3/eac3/opus/flac/vorbis; observed, Jellyfin drops dts, mp1/mp2 and truehd);
  - `MaxAudioChannels`, with audio copied at its own bitrate when the profile takes it, else 192/384 kbps;
  - **video bitrate = limit − audio bitrate** (observed 6,000,000 − 160,461 = 5,839,539), never above the source's;
  - `MaxFramerate` = the source's frame rate.
- **Subtitles:** every subtitle stream gets a delivery method. **Embed** when playing or remuxing the file and the profile embeds that format. Otherwise **External** for text formats the profile takes as files, then **Hls** (text, HLS transcode), else **Encode** (burn-in). Observed: Findroid gets External SRT/ASS and Encode PGS; Streamyfin gets Embed for everything.
- **Verified against all 25 captured PlaybackInfo exchanges** (Findroid, Jellyfin Android, Streamyfin): the same DirectPlay/DirectStream/Transcoding flags, container name, every subtitle's delivery method (85 streams), and for the two transcodes the same reasons, codecs, bitrates, frame rate, channel limit and segment container as Jellyfin's TranscodingUrl. The one difference is intended: a remote `.strm` over the limit (Luca at 4 Mbps) transcodes, where Jellyfin ignores the limit (§8.3a, P2.4).

**PlaybackInfo endpoint (implemented, P2.2: `handlers/playback.go`).**
- **Routes:** `GET`/`POST /Items/{id}/PlaybackInfo`.
- **Request:** the PlaybackInfoDto body (camelCase accepted), with the query string filling anything the body leaves out. GET has no profile, so nothing is supported, as for Findroid's empty profile. Findroid builds its own `/Videos/{id}/stream` URL either way.
- **Response:** `{MediaSources, PlaySessionId}`, with a new 32-hex `PlaySessionId` per call. Each source is the §3.7 MediaSourceInfo with the §8.1 decision applied:
  - the Supports\* flags and the client's container name;
  - for a transcode or remux, `TranscodingUrl`, `TranscodingSubProtocol` and `TranscodingContainer`;
  - per subtitle, `DeliveryMethod`, plus for External a `DeliveryUrl` of the form `/Videos/{dashed id}/{msId}/Subtitles/{idx}/0/Stream.{srt|ass|ssa|vtt}?ApiKey={token}`.
- **Not in the response:** a direct-play stream URL. Jellyfin sends none either; clients build `/Videos/{id}/stream`.
- **TranscodingUrl:** `/videos/{dashed id}/master.m3u8?` followed by Jellyfin's parameter names in Jellyfin's order: DeviceId, MediaSourceId, VideoCodec, AudioCodec, AudioStreamIndex, [SubtitleStreamIndex], VideoBitrate, AudioBitrate, MaxFramerate, SegmentContainer, PlaySessionId, ApiKey, [TranscodingMaxAudioChannels], RequireAvc, EnableAudioVbrEncoding, Tag (= source ETag), SubtitleMethod, [AllowVideoStreamCopy for a remux], TranscodeReasons.
  - Jellyfin's per-codec hints (`av1-level=…`, `hevc-rangetype=…`) are left out; our HLS endpoint (P2.6) is the only reader.
  - The `ApiKey` is the caller's token, as in Jellyfin, because players fetch playlists without headers.
- **Filtering and errors:** `mediaSourceId` narrows the sources. A non-playable item (series, season) or a hidden one is 404, a malformed body 400, and another user's `userId` 403 unless admin.
- **Unprobed sources:** a `.strm` without streams isn't decided; it keeps the item-details answer until P2.4b probes it on first PlaybackInfo.
- **Play session:** the decisions are stored in Redis as `play:{playSessionId}` (24h, `cache.PlaySessionKey`), together with the user, device, item, chosen audio/subtitle tracks and start time. P2.3/P2.6 read it.
- **Contract:** all 25 captured requests replay with Jellyfin's shape and the same flags, container, transcoding protocol and container, subtitle delivery methods and URLs, and every TranscodingUrl parameter apart from session/device and the codec hints. The one exception is the intended remote-over-limit divergence (§8.3a).

### 8.2 Stream endpoint
`/Videos/{id}/stream?static=true`:
- Local file: `http.ServeContent` (Range support). **Implemented (P2.3: `handlers/stream.go`).**
  - Routes: `GET`/`HEAD /Videos/{id}/stream[.{container}]`.
  - **Public, like Jellyfin 12.1.0:** Findroid sends no token at all. The item only has to be visible (enabled library, not missing) and playable.
  - The source is picked by `mediaSourceId` (default: the first).
  - **Headers as captured:** `Content-Length`, `Accept-Ranges: bytes`, `Last-Modified` (file mtime), `Content-Range` on 206, and no ETag. `bytes=0-` answers 206 with the whole file, and `If-Modified-Since` gives 304.
  - **`Content-Type`** follows the container the client names (`container=` or the route extension: Streamyfin's `container=mov` → `video/quicktime`), else the probed container, else the extension.
  - All 14 captured stream requests (Findroid, Jellyfin Android, Streamyfin) replay with Jellyfin's status and headers, against sparse stand-ins of the recorded size and mtime.
  - Not static yet: `static=false` still serves the file. Progressive transcodes go through HLS (P2.6).
- Remote source: **implemented (P2.4b: `internal/resolve`, `remoteStream` in `handlers/stream.go`).**
  - `resolve.Resolver` follows the `.strm` target's redirects with a one-byte range GET and keeps the final URL and size in Redis `link:{sha256(target)}` for 4h. A play doesn't re-run jellybird's unrestrict.
  - **Sources (P3.2):** `resolve.Source` is one of `File` (a path), `URL` (a `.strm` target or a Stremio stream `url`), `Debrid` (provider + torrent + file, via `FileLink`) or `Torrent` (a Stremio infoHash, which returns `ErrNotResolvable` until P3.8). Keys: `link:{sha256(url)}` (unchanged, so cached links survived the upgrade) and `link:{sha256("debrid\0"+provider+"\0"+torrent+"\0"+file)}`. A debrid link is cached for the lifetime the provider gives, clamped to 5 min–24 h (4 h when it doesn't say). Concurrent resolves of one source share one provider call (singleflight), so an HLS start plus a client's range requests unrestrict once.
  - **Accounts:** at start, `loadProviders` opens each enabled `debrid_accounts` row with `secret_key`. An account that can't be opened (no `secret_key`, or sealed under another one) is skipped with a warning rather than stopping the server.
  - **Redirect or proxy:** the client is redirected (302) when `compat.redirect_clients` names it, or when the link keeps the request's scheme (TLS or `X-Forwarded-Proto: https`). Otherwise the link is **proxied**: GET/HEAD with `Range`/`If-Range` passed on, and `Content-Length`/`Content-Range`/`Accept-Ranges`/`Last-Modified` passed back. `compat.proxy_clients` always proxies.
  - A 401/403/404/410 from the CDN drops the cached link and resolves once more. An unresolvable source is 502.
  - Content-Type: as for local files, plus the resolved URL's extension for an unprobed `.strm`.
  - Verified live: Luca `.strm` → jellybird → https CDN, proxied over http as 206 `video/x-matroska`, and the bytes are Matroska.
- Remote (strm/debrid/stremio): **302 to the resolved URL** if the redirect is safe for this client, otherwise **reverse-proxy** with Range passthrough.
  - **Observed (recon, 2026-10-05):** Findroid 1.1.0 with **ExoPlayer** silently fails on `http://` → 302 → `https://` CDN. Its position stays at 0 and it reports "paused", because ExoPlayer refuses cross-protocol redirects by default. The same item plays with Findroid's **mpv** player. Most Android clients (Jellyfin Android, Android TV, Findroid default) use ExoPlayer/Media3.
  - **Rule:** only redirect when the scheme is kept (https → https, or http → http). When blockbustr is reached over plain `http` and the target is `https`, proxy by default. Override per client with `compat.redirect_clients` / `compat.proxy_clients` (matched on the `Client` auth field).
- **Private links never leave the server (P3.10, AGENTS Safety):** a link resolved through a debrid account (`Debrid`/`Torrent` sources, jellybird targets resolved directly), or a followed URL that ends on a debrid download host (`real-debrid.com`, `rdeb.io`, `torbox.app`, `tb-cdn.st`, AllDebrid, Premiumize, Debrid-Link, Offcloud and its `energycdn.com` file host…), is **always proxied**. `compat.redirect_clients` can't override this. `resolve.IsPrivate` checks the host too, so links cached before the flag existed are caught.
- **Signed stream URLs (P3.10, `internal/urlsign`):** a remote source's `Path` is `{server}/Videos/{id}/stream?static=true&MediaSourceId={ms}&Expires={unix}&Signature={HMAC-SHA256 over item, source and expiry, base64url}`, valid for `server.stream_url_ttl` (48 h; 1 h–30 d).
  - **Key:** 32 random bytes generated on first start in `server_settings` (`stream_url_key`), so signatures survive restarts.
  - **Checking:** a request **with** a `Signature` must match and must not have expired, or it gets 403. The source id may be in any spelling.
  - **Unsigned requests:** still served, because Jellyfin serves `/Videos/{id}/stream` anonymously and Findroid 1.1.0 builds its own URL with no credentials (captures). A signed URL therefore can't be altered to reach another source, or used after it expires; the unsigned endpoint stays as open as Jellyfin's.
  - Recommended deployment: put blockbustr behind https (Tailscale `serve`, Caddy). Then redirects work for every client and the CDN bytes never pass through the server.

### 8.3 HLS (remux and transcode)
- `master.m3u8` gives one variant. `main.m3u8` is generated up front from the duration (segment length 3s, as Jellyfin 12.1.0), so seeking is possible before transcoding catches up.
- A segment request for `n` that's far from the current ffmpeg position restarts ffmpeg with `-ss` at `n × segment length` (a seek-aware session). That fixes jollyrogarr's "no seek during transcode" gap.
- Input is a local path or the resolved URL (ffmpeg reads http with `-reconnect 1 -reconnect_streamed 1`).
- Hwaccel comes from the ported `hwaccel.go` (VAAPI/QSV, NVENC later). Sessions are killed after 60s with no segment requests, or on `DELETE /Videos/ActiveEncodings?PlaySessionId=`.
- **Implemented (P2.5: `internal/transcode`).**
  - **Encoder:** `hwaccel.go` was ported unchanged. At startup each backend gets a real test encode and `transcode.hwaccel` picks one; the dev container logs `encoder=qsv available=[vaapi qsv software]`. The image needs `libmfx-gen1.2` (the oneVPL GPU runtime) for QSV; without it every QSV session fails with MFX error -9.
  - **`Manager`:** one ffmpeg per play session writes `{n}.ts` (MPEG-TS) into `paths.transcode/{playSessionId}/`. It enforces `transcode.max_sessions`, closes sessions idle for 60s, and clears stale directories at startup. `Start` waits for the first segment; `Restart(id, n)` relaunches from segment n with the same options and keeps segments already written.
  - **ffmpeg arguments:**
    - Input is a path or a URL (`-reconnect*` for remote).
    - Explicit `-map 0:v:0` plus the chosen audio track; subtitles never go in the TS.
    - Video is copied or encoded at the client's bitrate (`-b:v`/`-maxrate`, `-bufsize` 2×). Audio is copied or encoded with bitrate and channel limit.
    - The CPU tonemap chain is used for HDR, as in jollyrogarr.
    - `-force_key_frames` every segment, plus **`-forced_idr 1` on QSV** (`-forced-idr` on NVENC). Without it h264_qsv writes 10.7s segments, which was caught live; VAAPI and x264 honour forced keyframes as is.
    - `-ss`/`-output_ts_offset` and `-start_number` let a restart continue the timeline.
    - `hls_flags temp_file`, so a segment file only exists once complete.
  - **Hardware decode (2026-10-07).** When the encoder is QSV or VAAPI, the source codec is one the iGPU decodes (`h264 hevc vp9 av1`), and no filter needs the frames on the CPU, the input gets `-hwaccel qsv -hwaccel_output_format qsv` (QSV decode derived from a VAAPI device, `-init_hw_device vaapi=va + qsv=qs@va`, as Jellyfin runs it) or the VAAPI pair, and the only filter is `scale_qsv=format=nv12` / `scale_vaapi=format=nv12` — frames go decoder → encoder without touching system memory. Measured on this machine (Core Ultra Arc 130V, 4K 10-bit HEVC, 6s): 11.1 CPU-seconds → **0.89**. Tonemap and burn-in sessions keep software decode on purpose: downloading P010 for the CPU tonemap costs more than SW decode saves (16-bit planes, 48 CPU-s against 38, measured) — that case waits for VPP tonemapping. `Manager.Start` retries once with software decode when a GPU-decode session can't start (codec profile or driver quirk), warns through `Manager.Log`, and leaves alone failures whose stderr says the input never opened — a dead URL or a 5XX fails the same way in software (seen live: one flaky 5XX from a debrid proxy silently pinned a whole session to software decode). Real-hardware test: `TestSessionQSVHWDecodeRealHardware` (10-bit HEVC).
  - **AAC channel layouts (2026-10-07).** Audio re-encoded to AAC (no downmix asked) goes through `aformat=channel_layouts=7.1|5.1|stereo|mono`. A layout AAC has no code for — DD+'s usual 5.1(side) — is written as a PCE that only the first frames carry, so every HLS segment after the first decoded to nothing (0 channels, "Invalid data"); seen live on a 5.1 DD+ source, and a real-ffmpeg test decodes each segment alone.
  - **Throttling (2026-10-07, `transcode/throttle.go`).** A GPU-decoded transcode runs at 17× real time (seen live: 1080p HEVC), so left alone ffmpeg encodes to the end of the film, keeping the CPU busy (~150%) and pulling the whole remote file. Like Jellyfin's throttler, a session is paused (`SIGSTOP`) once it has written 120 s past the last segment the player requested, and resumed (`SIGCONT`) when the player is within 60 s; the segment handler records each request (`Session.Requested`, resuming at once), and `Manager.Run` re-checks every second. A paused process still stops on seek or close (SIGKILL), and a remote input the server dropped while paused is reopened by ffmpeg's `-reconnect` flags.
  - **Embedded subtitles of remote files (2026-10-07, `media.Decide`).** Extracting a text track reads the whole file; for a remote one that's the whole download again. Streamyfin fetches every External track when playback starts (seen live with no subtitle selected: a second ffmpeg pulling the 5.6 GB file for two SRT tracks). So an embedded text track of a remote source is External only when it's the selected one; the others are offered as Encode (apps list them, picking one asks PlaybackInfo again with it selected, and then it's a file). Local files and addon/sidecar subtitles are unchanged. Deliberately unlike Jellyfin (`TestPlaybackInfoSameAsJellyfin` allows it).
  - **Verified:** real ffmpeg tests (remux, transcode with the chosen track and downmix, exact segment lengths, restart at segment 6 ≈ 12s, missing input) and a real-QSV test on this machine. Live in the container: Mortal Kombat II (AV1 1080p) → h264_qsv at 5.84 Mbps gives 6.0s segments at about 3.9× real time, and VAAPI is the same.
  - **Not yet:** hardware tonemapping (VPP; until then HDR transcodes decode and tonemap on the CPU), scaling to the client's max resolution, image-subtitle burn-in (P2.8), and the Redis `lock:transcode:*` (single instance for now).
- Subtitles: text subs are delivered as external `.vtt` via the Subtitles endpoint, and image subs (PGS) are burned in only when the client requires it.
- **Subtitles (implemented, P2.8).**
  - **Files:** `GET /Videos/{id}/{msId}/Subtitles/{idx}[/{startTicks}]/Stream.{srt|vtt|ass|ssa}` (`handlers/subtitles.go`, `internal/subtitles`) serves the External `DeliveryUrl`s PlaybackInfo hands out. It's public like `/stream`.
    - All embedded text tracks of a source are extracted in **one ffmpeg pass** (copied as they are; `mov_text` becomes SRT) into `paths.cache/subtitles/{hash(source id, etag)}/{idx}.{srt|ass|vtt}`. Each extraction reads the whole file, possibly over the network. Concurrent requests share the pass.
    - Sidecar files are served as they are. Other formats are converted with ffmpeg.
    - `startTicks` drops cues that end before it and shifts the rest **in Go** (SRT, WebVTT and ASS timing parsed). ffmpeg's `-ss` on subtitle inputs snaps to an earlier cue.
    - Image tracks (PGS, VobSub), unknown tracks and other formats are 404.
  - **Burn-in:** a TranscodingUrl with `SubtitleStreamIndex` and `SubtitleMethod=Encode` makes the HLS session render the subtitle and stops copying the video.
    - The URL's `SubtitleMethod` now carries the chosen subtitle's delivery, `Encode` when none is chosen, as Jellyfin does.
    - **Image subtitles** are overlaid from the input with `-filter_complex [0:v:0](tonemap)[base];[base][0:N]overlay=eof_action=pass,(upload)[vout]`, so `-ss` keeps video and subtitle in step.
    - **Text subtitles** go through libass `subtitles=` on the cached extract (a sidecar is copied into the cache under a safe name first). After a seek restart they're wrapped in `setpts=PTS+start/TB … setpts=PTS-start/TB`, because libass needs source times.
    - Filter option values are escaped for both filtergraph levels; a file named `it's, a: [test].srt` works.
    - Verified: real text burn-in (at the cue, and after a seek); end to end PlaybackInfo → HLS on a black video (bright text exactly in the cue's segment); live PGS burn-in from Little Fockers via jellybird after a seek with QSV (peak luma difference 198 against the plain encode).
  - **`Decide`:** a sidecar is never *Embed*, since it isn't in the file. *Hls* delivery (subtitle renditions in the playlist) isn't served yet, so such streams are burned in; no captured client asks for Hls. All 85 captured subtitle methods still match.
  - **Not yet:** HLS subtitle renditions, external image subtitles (`.sub/.idx`), embedded fonts for ASS burn-in (system fonts are used), and pruning the subtitle cache.
- **Endpoints (implemented, P2.6: `handlers/hls.go`):** `GET`/`HEAD /Videos/{id}/master.m3u8`, `GET /Videos/{id}/main.m3u8`, `GET /Videos/{id}/hls1/{playlist}/{n}.ts` and `DELETE /Videos/ActiveEncodings`. All need a token; players use the URL's `ApiKey`.
  - **Stateless:** the transcoding URL carries everything (codecs, bitrates, `AudioStreamIndex`, `AllowVideoStreamCopy`, channel limit), so the ffmpeg options are derived from the query plus the item's stored streams, as in Jellyfin. A Redis flush or a server restart mid-play only costs a new ffmpeg start.
  - **master.m3u8:** one variant with `BANDWIDTH` = `AVERAGE-BANDWIDTH` = VideoBitrate + AudioBitrate, `VIDEO-RANGE`, `CODECS` (`avc1.640029` for our H.264 output, source codec when copied), `RESOLUTION` and `FRAME-RATE` of the source. It links to `main.m3u8?{same query}`, with `AudioCodec=copy` when the audio is copied, as Jellyfin does. Matches every captured master apart from CODECS and the scaled RESOLUTION (no scaling yet).
  - **main.m3u8:** the whole VOD playlist from the runtime, in Jellyfin's exact format: `#EXT-X-PLAYLIST-TYPE:VOD`, `VERSION:3`, `TARGETDURATION`, `#EXTINF:3.000000, nodesc`, `hls1/main/{n}.ts?{query}&runtimeTicks=…&actualSegmentLengthTicks=…`, `#EXT-X-ENDLIST`. **Streamyfin's captured request reproduces Jellyfin's 1,747,624-byte playlist byte for byte in size.** Segments are 3s, as in Jellyfin 12.1.0 (`transcode.segment_seconds`, default changed from 6).
  - **Segments:** ffmpeg starts on the first segment request, at that segment. An existing segment is served at once (`ServeContent`: 206 for `bytes=0-`, `video/mp2t`). One at most 4 segments ahead of ffmpeg is waited for (30s). Anything else, a seek forward or behind this run's start, restarts ffmpeg at that segment. A per-play-session lock serialises starts and restarts, and segments past the runtime are 404.
  - **ActiveEncodings:** stops the `playSessionId`'s session, else every session of `deviceId` (or of the caller's device). Answers 204.
  - **Remux (P2.7):** when the decision is a direct stream (only the container is wrong, e.g. MKV H.264 to a client that takes TS but not Matroska), the URL carries `AllowVideoStreamCopy=true`. ffmpeg then copies the video, and the audio too when the profile takes its codec and channel count.
    - Only codecs MPEG-TS can carry are copied (h264, hevc, mpeg2video; aac, mp3, mp2, ac3, eac3, dts, truehd, opus). FLAC, PCM, Vorbis, ALAC and VP9 are re-encoded even when the profile lists them.
    - `CODECS` for copied H.264 comes from the source's profile and level (RFC 6381, e.g. Main@4.0 → `avc1.4d0028`).
    - **Timeline:** copied video can only be cut at source keyframes. Segment n starts at the first keyframe at or after n×3s (no drift; within ±0.5s on the MF Ghost Blu-ray), and a restart starts at the keyframe before n×3s with `-output_ts_offset`. **`-copyts` was tried and rejected:** with `-ss` its first segment came out invalid in MPEG-TS.
    - Verified: a remuxed segment keeps the source's H.264 profile (no re-encode), and segment 7 after a restart starts at ≈21s. Live in the container, MF Ghost (H.264 + FLAC) was remuxed with AAC audio.
  - **Not yet:** scaling down for low bitrates (Jellyfin gave Streamyfin 1280x536 at 4 Mbps), fMP4 segments, and `-re`-style throttling (ffmpeg runs ahead at full speed).

### 8.3a Observed client behaviour (recon)
- **Streamyfin 0.55.0** (libmpv): sends a DeviceProfile that allows everything, so Jellyfin answers `SupportsDirectPlay=true` even for `.strm` (`Protocol: Http`). The player then fetches the raw `.strm` URL itself and follows the http→https redirect (mpv). Local MKV played as `DirectStream` through `/Videos/{id}/stream` using Range requests (`bytes=0-`, a tail read near EOF for MKV cues, then mid-file).
- **Request bodies can be camelCase.** Streamyfin posts `PlaybackInfo` as `{"userId", "deviceProfile", "maxStreamingBitrate": 8000000, "audioStreamIndex": 2, "mediaSourceId", "isPlayback", "autoOpenLiveStream"}`. **JSON decoding must be case-insensitive on keys** (Go's `encoding/json` already is; keep it that way and never switch to a strict decoder for Jellyfin DTOs).
- **Jellyfin 12.1.0 ignores `maxStreamingBitrate` for remote (`.strm`) sources.** This was checked by replaying Streamyfin's own `PlaybackInfo` at a 4 Mbps cap: the local MF Ghost (38 Mbps) gets a `TranscodingUrl`, but Luca `.strm` (7.9 Mbps) still gets `SupportsDirectPlay: true` and no transcode. Remote items only transcode when the client can't decode the codec. **blockbustr enforces the cap for every source kind** (file, strm, debrid, stremio). That's one of the main reasons to transcode debrid content at all: a phone on cellular can't pull a 60 Mbps remux.
- **Bitrate cap vs source bitrate:** with an 8 Mbps cap, Luca (4K HEVC DV, probed at 7.9 Mbps total) is correctly direct-played. `media.Decide` compares the cap with `MediaSource.Bitrate`, so remote sources **need a probed bitrate**. If one is missing, assume it's over the cap (prefer a transcode over a stall). **Implemented (P2.4):** the cap applies to every source, and a remote source of unknown bitrate counts as `media.UnknownRemoteBitrate` = 80 Mbps. So "maximum" client settings (≥ 120 Mbps) still direct play, while a 10 Mbps phone transcodes.
- **Jellyfin bug to avoid:** for `.strm`, `MediaSource.Size` is **80**, the size of the `.strm` file itself. blockbustr reports the remote `Content-Length` (from the resolver's HEAD/Range probe), or leaves `Size` out.
- Streamyfin **polls `GET /Sessions` about every 2s** while open (74 calls in the session). That endpoint must be cheap, so serve it from Redis `sessions`/`sess:*` (§5).
- Streamyfin uses `/socket`: the server sends `ForceKeepAlive`, then both sides exchange `KeepAlive`; the server pushes `UserDataChanged` and `LibraryChanged`. Clients send `POST /Sessions/Capabilities/Full` once after login.
- **WebSocket implemented (P2.10: `handlers/socket.go`, `internal/events`).**
  - **Connecting:** `GET /socket` (and `/embywebsocket`) needs a token: header or the `ApiKey` query parameter that Jellyfin Android and Streamyfin send. Without one it's refused with **403** "Error processing request.", as captured (7×). Origins aren't checked, since auth is by token.
  - **Keep-alive:** the server opens with `ForceKeepAlive` (Data 60) and echoes every client `KeepAlive`, which also refreshes the device's session. A socket silent for 120s is closed.
  - **Message format:** messages are `{MessageId (32 hex), Data, MessageType}` in PascalCase for every client, as captured.
  - **Events:** `internal/events` publishes typed events on Redis pub/sub (`bb:events`), so every instance's hub sees changes made anywhere and domain code never imports jfapi.
  - **`UserDataChanged`** comes from every user-data write (P1.24) and every saved play state (P2.9), and goes only to that user's sockets. Data is `{UserId, UserDataList}` for the item plus its season and series, whose counts change with it. Jellyfin also lists the library folder; ours doesn't yet.
  - **`LibraryChanged`** goes to every socket:
    - after a scan that found, re-read or lost files, sent after metadata and artwork are done, with that library's folder in `CollectionFolders`;
    - after a first-play probe, with the item in `ItemsUpdated`, as Jellyfin did for Luca.
  - **Shutdown:** `ServerShuttingDown` is sent, then the sockets are closed; `http.Server.Shutdown` leaves hijacked connections open.
  - **Verified:** handshake, keep-alive, per-user delivery, episode/season/series lists, LibraryChanged and shutdown, with real sockets; every message shape matches a captured one. The scanner publishes only when a scan changed something.
  - **Not yet:** `Sessions`/`SessionsStart` subscriptions (jellyfin-web), the library folder in UserDataList, `ItemsAdded`/`ItemsRemoved` ids from scans.

### 8.4 Progress
`/Sessions/Playing*` → update the `sess:*` session in Redis on every call, and write `user_data` on Start, every 30s, and on Stop:
- watched past 90% → `played=true`, position reset
- under 5% → position not saved

Publish `UserDataChanged`.

**Implemented (P2.9: `handlers/sessions.go`; `UserDataChanged` waits for P2.10).**
- **Sessions:** one per device in Redis `sess:{deviceId}` (10 min sliding) plus the `sessions` set.
  - The id is UUIDv5(server, user|device).
  - **Any authenticated request** refreshes it (`requireUser` → `touchSession`, at most one write per device per 30s, per server instance), so `GET /Sessions?activeWithinSeconds=360` lists the devices in use.
  - It records the client, device, version, remote address and capabilities. `Capabilities[/Full]` stores media types, commands, media control, persistent id and the client's `AppStoreUrl`/`IconUrl` (Streamyfin sends them and Jellyfin echoes them).
- **Reporting:** `POST /Sessions/Playing`, `/Playing/Progress`, `/Playing/Stopped`, `/Playing/Ping`, and the legacy `POST|DELETE [/Users/{u}]/PlayingItems/{id}[/Progress]` with query parameters. All answer **204** whatever happens, since clients ignore the answer.
  - They keep the session's now-playing state: position, paused, muted, volume, tracks, media source, play session, method/repeat/order. `LastPausedDate` is set when playback pauses.
  - **user_data is written on Stop (unless `Failed`), on pause/resume or a track change, and at most every 30s of progress.** Start writes nothing, so it can't clobber a resume point.
  - Rules (`resumePoint`, Jellyfin's defaults): ≥ 90% → played, play count +1, position 0; under 5% → position 0 and not a play; items under 5 min keep no resume point; unknown runtime → keep the position.
  - The chosen audio/subtitle stream is remembered per item (`user_data.audio_stream_idx`/`subtitle_stream_idx`).
  - Stopped also closes the play session's transcode.
- **`GET /Sessions`:** sessions active within `activeWithinSeconds`, an admin sees all and a user their own, `deviceId` narrows it, most recent first, and stale set members are pruned.
  - Shape as captured: `PlayState` with idle defaults, `Capabilities`, empty `AdditionalUsers`/`NowPlayingQueue`, `LastPlaybackCheckIn` = .NET zero until a play.
  - `NowPlayingItem` uses Jellyfin's field set (chapters, streams, overview, provider ids…, no user data or sources).
  - Cheap enough for Streamyfin's 2s polling: Redis reads plus the playing items only.
- **Contract:** every captured Capabilities/Playing/Progress/Stopped request answers 204, and every captured idle `GET /Sessions` and the playing one match Jellyfin's shape (ignored: `LastPausedDate`, which depends on each capture's history).

## 9. Testing strategy
1. **Fixtures (Phase 0):** a stock Jellyfin (same version as the reported `Version`) behind mitmproxy, driven by each client app. `scripts/capture` dumps request/response JSON into `testdata/jellyfin/{client}/{scenario}/NNN.json`, and `scripts/scrub-fixtures` strips tokens and IDs.
2. **Contract tests:** for each fixture, send the same request to blockbustr (seeded with an equivalent library) and compare the **shape**: key sets, value types, and the null/omit pattern. Values are ignored except for enums and an allowlist. Lives in `internal/jfapi/contract_test.go`.
3. **Unit tests:** parser, decision, ranking, auth header parsing, ID/tick/time helpers. Table-driven.
4. **Integration:** testcontainers (PG+Redis) for login → views → items → playbackinfo → stream (302 / range), using a generated Jellyfin SDK client where practical.
5. **Manual client matrix:** run each phase's checklist in TASKS.md on real apps.
6. **Perf:** synthetic 50k-item seed (`scripts/seed`), `vegeta` against `/Items` and `/Shows/NextUp`.
   - **Implemented (P4.5, 2026-10-07):** `scripts/seed` bulk-loads (COPY) 30k movies and 300 shows × 5 seasons × 13 episodes (51,302 items) with genres, people, probed media sources, image rows and a user `perf` with a watch history, into its own database (`blockbustr_perf`; it refuses one holding other libraries). `scripts/loadtest/run.sh` (`make loadtest`) starts the server from `scripts/loadtest/config.yaml` (Redis DB 1, scans/search/discovery off), warms it, and sends 12 client-shaped queries (from `testdata/jellyfin`) at 50 req/s each, failing any p95 ≥ 50 ms.
   - **First run:** NextUp 9 s per request (quadratic CTE), `/Items` pages 80–200 ms, deep pages and genre filters timing out under load.
   - **Fixes:**
     - NextUp finds the started series first and picks one episode per series with `DISTINCT ON`.
     - Item types are compared as stored (`i.type = ANY`, not `lower(i.type)`), and libraries are an id-array filter instead of a join; both had wrecked the planner's row estimates.
     - The recursive parent filter and the season branch of the episode counts take the child ids as an array (`= ANY(ARRAY(…))`), which an index can serve.
     - Pages select their ids first (`unnest(ARRAY(…)) WITH ORDINALITY`) and read only those rows.
     - Migration 00016 adds covering partial indexes for name order and newest-first order.
     - Totals, Next Up ids and library child counts are cached per event generation (§5 `q:*`).
   - **Result (laptop, Postgres/Redis in podman):** every endpoint p95 13–44 ms at 50 req/s with Redis warm. A cold Next Up (first after an event) still takes about 60 ms.

## 10. Configuration
Implemented in `internal/config`. Annotated example: `config.example.yaml`. Precedence is defaults < YAML < `BLOCKBUSTR_*` env vars (an empty env var doesn't override). Unknown YAML keys are an error, so typos fail fast, and `Validate` reports every problem at once.
```yaml
server:    { listen: ":8096", external_url: "", server_name: blockbustr, shutdown_timeout: 10s, stream_url_ttl: 48h }
database:  { url: "postgres://blockbustr:…@postgres:5432/blockbustr?sslmode=disable" }   # BLOCKBUSTR_DATABASE_URL
redis:     { url: "redis://redis:6379/0" }                                                # BLOCKBUSTR_REDIS_URL
paths:     { cache: /cache }        # transcode/ and images/ default to subdirs of cache
compat:    { reported_version: "12.1.0", product_name: "Jellyfin Server", proxy_clients: [], redirect_clients: [] }
transcode: { hwaccel: auto, segment_seconds: 3, max_sessions: 4 }   # hwaccel: auto|none|qsv|vaapi
metadata:  { tmdb_api_key: "", language: en-US }                    # BLOCKBUSTR_TMDB_API_KEY
debrid:    { realdebrid_api_key: "", torbox_api_key: "" }           # BLOCKBUSTR_REALDEBRID_API_KEY / _TORBOX_API_KEY
search:    { enabled: true, timeout: 3s, retention: 168h, cinemeta_fallback: true }
metrics:   { enabled: false, token: "" }                                 # BLOCKBUSTR_METRICS_TOKEN
stremio:   { sync_interval: 6h, catalog_pages: 2,                  # addons themselves: /blockbustr/addons
             streams: { timeout: 6s, uhd_slots: 3, hd_slots: 4, languages: [], allow_groups: [], deny_groups: [], probe_versions: 0 },
             subtitles: { languages: [], per_language: 3 } }
log:       { level: info, format: text }                            # format: text|json
```
Port 8096 matches Jellyfin, so clients find it with the default port. Secrets belong in env (`.env.example`), not YAML.

## 11. Open questions and risks
- **Q1 Reported version. Resolved 2026-10-05:** we claim **Jellyfin 12.1.0** (latest stable, released 2026-09-15; image `jellyfin/jellyfin:12.1.20260915-010956`). Fixtures and `openapi.json` come from that version.
- **Q2 ProductName.** Do any clients reject a server whose `ProductName` isn't "Jellyfin Server"? Test in Phase 0. If none do, use "blockbustr".
- **Q3 Server discovery.** Should we answer UDP 7359 "who is JellyfinServer?" discovery? **Answered: yes (P2.11, `internal/discovery`).**
  - **Protocol:** the server replies to datagrams containing `who is JellyfinServer?` or `who is EmbyServer?` (any case) with `{"Address","Id","Name","EndpointAddress":null}`. Anything else gets no reply.
  - **Address:** `server.external_url` when set, else `http://<local IP on the route back to the asker>:<listen port>`.
  - **Config:** `server.discovery` (default on, env `BLOCKBUSTR_DISCOVERY`); compose publishes `7359/udp`.
  - **In a container the derived address is the container's own** (seen live: `http://10.89.2.4:8096`), so **set `BLOCKBUSTR_EXTERNAL_URL`** for discovery to be useful.
  - **Broadcast reach:** through rootless podman a limited broadcast (`255.255.255.255`) reaches the container, while a subnet-directed one sent from the same host didn't. Untested from another LAN device.
  - **Tailscale:** discovery doesn't cross it (no broadcast), so clients there enter the address by hand.
- **Q4 Kodi.** The add-on's "native/add-on paths" mode wants file paths. `.strm` / remote may only work in add-on mode, so verify.
- **R1 Uncached debrid streams** make first play slow. Mitigate by ranking cached streams first and pre-warming on "Add to favourites".
- **R6 Remote search items in clients.** Apps may hide items without MediaSources or with `LocationType: Virtual`, and may cache search results. Mitigate with a placeholder MediaSource, `FileSystem` location type, and deterministic IDs persisted in Postgres (§7.4). Verify per client.
- **R5 Redirect compatibility.** ExoPlayer clients won't follow http→https redirects (confirmed). Proxying costs server bandwidth, so recommend https.
- **R2 Remote ffprobe latency.** Probe lazily, cache, and fall back to minimal MediaSource info.
- **R3 Legal/trademark.** Clean-room API only. Branding must not use Jellyfin marks. Users are responsible for the addons they configure.
- **R4 API drift.** New Jellyfin releases change DTOs. Pin the openapi version and regenerate deliberately.
