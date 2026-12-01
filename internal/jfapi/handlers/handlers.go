// Package handlers implements the Jellyfin API endpoints (DESIGN §3.5) on
// top of jfapi's router and encoders. Each file covers one API area.
package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/sysadmin/blockbustr/internal/adminui"
	"github.com/sysadmin/blockbustr/internal/auth"
	"github.com/sysadmin/blockbustr/internal/cache"
	"github.com/sysadmin/blockbustr/internal/config"
	"github.com/sysadmin/blockbustr/internal/events"
	"github.com/sysadmin/blockbustr/internal/images"
	"github.com/sysadmin/blockbustr/internal/jfapi"
	"github.com/sysadmin/blockbustr/internal/jfapi/dto"
	"github.com/sysadmin/blockbustr/internal/logbuf"
	"github.com/sysadmin/blockbustr/internal/metrics"
	"github.com/sysadmin/blockbustr/internal/resolve"
	"github.com/sysadmin/blockbustr/internal/settings"
	"github.com/sysadmin/blockbustr/internal/store/pg/db"
	"github.com/sysadmin/blockbustr/internal/stremio"
	"github.com/sysadmin/blockbustr/internal/subtitles"
	"github.com/sysadmin/blockbustr/internal/urlsign"
)

// Deps is what the handlers need from the rest of the server.
type Deps struct {
	Config   config.Config
	ServerID dto.ID
	Auth     *auth.Service
	Queries  *db.Queries
	// DB is the pool behind Queries, for dynamic queries (pg.QueryItems).
	DB  db.DBTX
	Log *slog.Logger
	// Library starts a scan of every library (library.Scanner); nil disables
	// manual refreshes.
	Library interface{ Trigger() }
	// Images serves artwork; nil answers every image request with 404.
	Images *images.Store
	// RemoteSearch adds titles outside the library to search results; nil
	// searches the library only.
	RemoteSearch RemoteSearch
	// Cache holds play sessions (PlaybackInfo decisions).
	Cache *cache.Cache
	// Resolver turns remote sources into fetchable links (nil: remote
	// streams answer 404).
	Resolver *resolve.Resolver
	// Probe probes a .strm item's source at first play (library.Scanner);
	// nil leaves unprobed sources undecided.
	Probe RemoteProber
	// MonthlyBytes stores the proxied-bytes total per month; nil leaves the
	// Stats page without monthly totals beyond the unstored ones.
	MonthlyBytes *metrics.MonthlyBytes
	// Transcoding runs HLS sessions; nil answers HLS requests with 404.
	Transcoding *Transcoding
	// Subtitles extracts and converts text subtitles; nil answers subtitle
	// requests with 404 and can't burn in text subtitles.
	Subtitles *subtitles.Store
	// Events announces user data changes (and feeds the WebSocket hub); nil
	// drops them.
	Events *events.Bus
	// Hub serves /socket; nil leaves the route out.
	Hub *Hub
	// Addons is the Stremio addon registry behind /blockbustr/addons; nil
	// leaves those routes out.
	Addons *stremio.Registry
	// CatalogSync re-syncs catalog libraries after an addon or catalog
	// changes, and cleans them up (stremio.Syncer); nil waits for the next
	// scheduled sync and leaves the cleanup routes out.
	CatalogSync CatalogSyncer
	// Streams collects addon streams for catalog titles at PlaybackInfo
	// (stremio.Collector); nil leaves them with a placeholder source.
	Streams StreamCollector
	// StreamSigner signs remote sources' stream URLs; nil leaves them
	// unsigned.
	StreamSigner *urlsign.Signer
	// Debrid manages the debrid accounts behind /blockbustr/debrid; nil
	// leaves those routes out.
	Debrid DebridManager
	// ChoiceProber probes addon stream choices for their tracks; nil
	// leaves them unprobed.
	ChoiceProber ChoiceProber
	// SkipTimes and AnimeList give anime episodes skip times when their
	// version's chapters don't (segments.AniSkip, segments.AnimeList); nil
	// leaves segments to the chapters.
	SkipTimes SkipTimes
	AnimeList AnimeList
	// Settings holds the admin UI's settings over Config, and serves
	// /blockbustr/settings; nil uses Config as it is and leaves those
	// routes out.
	Settings *settings.Store
	// Logs holds recent log records for /blockbustr/logs; nil leaves
	// those routes out.
	Logs *logbuf.Buffer
}

// RemoteProber probes a remote (.strm) item's source and stores it.
type RemoteProber interface {
	ProbeRemote(ctx context.Context, item uuid.UUID) (bool, error)
}

// live is the configuration with the admin UI's settings applied, for the
// settings they cover (stream preferences, proxy hosts); Config otherwise.
func (a *api) live() config.Config {
	if a.Settings != nil {
		return a.Settings.Config()
	}
	return a.Config
}

type api struct {
	Deps
	lastTouch sync.Map // device id → last session write (touchSession)
	// prefetch bounds the background stream collections that opening a
	// title's details, or searching, starts (prefetchStreamChoices).
	prefetch chan struct{}
	// prefetches are the collections in flight, by item, for a second
	// details request to wait on.
	prefetches sync.Map
	// catalogJob is the background catalog cleanup or reset (libraryadmin.go).
	catalogJob catalogJob
	// setMu serializes changes to stream sets (a pick, its late subtitles).
	setMu sync.Mutex
	// probeSem and probeFlight bound stream choice probes (probeChoice).
	probeSem    chan struct{}
	probeFlight singleflight.Group
	// probeHosts bounds probe resolves per addon host (probeHostParallel).
	probeHosts hostSlots
	// hlsIn is the loopback ffmpeg reads remote sources through (hlsinput.go).
	hlsIn hlsInput
}

// Register mounts every implemented endpoint on rt.
func Register(rt *jfapi.Router, d Deps) {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	a := &api{Deps: d, prefetch: make(chan struct{}, 2), probeSem: make(chan struct{}, probeParallel)}
	a.registerSystem(rt)
	registerBranding(rt)
	a.registerUsers(rt)
	a.registerUserAdmin(rt)
	a.registerDebrid(rt)
	a.registerOps(rt)
	// The admin web UI (P4.3); it signs in like any client.
	ui := adminui.Handler()
	rt.Get("/blockbustr/ui", func(w http.ResponseWriter, r *http.Request) {
		// Routing trims a trailing slash, so look at what was asked for:
		// "/blockbustr/ui/" is the app, "/blockbustr/ui" redirects to it.
		if p, _, _ := strings.Cut(r.RequestURI, "?"); strings.HasSuffix(p, "/") {
			ui.ServeHTTP(w, r)
			return
		}
		http.Redirect(w, r, adminui.Prefix, http.StatusFound)
	})
	rt.Get("/blockbustr/ui/*", ui.ServeHTTP)
	a.registerQuickConnect(rt)
	a.registerLibrary(rt)
	a.registerImages(rt)
	a.registerViews(rt)
	a.registerItems(rt)
	a.registerItemDetail(rt)
	a.registerShows(rt)
	a.registerNames(rt)
	a.registerMisc(rt)
	a.registerSegments(rt)
	a.registerUserData(rt)
	a.registerPlayback(rt)
	a.registerStream(rt)
	a.registerDownload(rt)
	a.registerSettings(rt)
	a.registerLogs(rt)
	a.registerPlaybackLog(rt)
	a.registerQuota(rt)
	a.registerHLS(rt)
	a.registerSubtitles(rt)
	a.registerSessions(rt)
	a.registerSocket(rt)
	a.registerAddons(rt)
}

func ptr[T any](v T) *T { return &v }

// errorText is Jellyfin's body for failed requests such as a bad login:
// "Error processing request." as text/plain.
func errorText(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("Error processing request."))
}

// internalError logs err and answers 500. A request whose client went away
// (a search superseded by the next keystroke) failed through no fault of
// ours: it answers jfapi.StatusClientClosed, logged at debug.
func (a *api) internalError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		a.Log.DebugContext(r.Context(), "request canceled", "path", r.URL.Path, "err", err)
		w.WriteHeader(jfapi.StatusClientClosed)
		return
	}
	a.Log.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "err", err)
	errorText(w, http.StatusInternalServerError)
}
