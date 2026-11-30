// Command blockbustr is a media server that speaks the Jellyfin client API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata" // zone names work in the slim container image, which has no tzdata

	"github.com/sysadmin/blockbustr/internal/auth"
	"github.com/sysadmin/blockbustr/internal/cache"
	"github.com/sysadmin/blockbustr/internal/config"
	debridpkg "github.com/sysadmin/blockbustr/internal/debrid"
	"github.com/sysadmin/blockbustr/internal/discovery"
	"github.com/sysadmin/blockbustr/internal/events"
	"github.com/sysadmin/blockbustr/internal/images"
	"github.com/sysadmin/blockbustr/internal/jfapi"
	"github.com/sysadmin/blockbustr/internal/jfapi/dto"
	"github.com/sysadmin/blockbustr/internal/jfapi/handlers"
	"github.com/sysadmin/blockbustr/internal/library"
	"github.com/sysadmin/blockbustr/internal/logbuf"
	"github.com/sysadmin/blockbustr/internal/media"
	"github.com/sysadmin/blockbustr/internal/metadata"
	"github.com/sysadmin/blockbustr/internal/metadata/tmdb"
	"github.com/sysadmin/blockbustr/internal/metrics"
	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/provider/offcloud"
	"github.com/sysadmin/blockbustr/internal/provider/realdebrid"
	"github.com/sysadmin/blockbustr/internal/provider/torbox"
	"github.com/sysadmin/blockbustr/internal/redact"
	"github.com/sysadmin/blockbustr/internal/resolve"
	"github.com/sysadmin/blockbustr/internal/secret"
	"github.com/sysadmin/blockbustr/internal/segments"
	"github.com/sysadmin/blockbustr/internal/settings"
	"github.com/sysadmin/blockbustr/internal/store/pg"
	sqlcdb "github.com/sysadmin/blockbustr/internal/store/pg/db"
	"github.com/sysadmin/blockbustr/internal/stremio"
	"github.com/sysadmin/blockbustr/internal/subtitles"
	"github.com/sysadmin/blockbustr/internal/transcode"
	"github.com/sysadmin/blockbustr/internal/urlsign"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "blockbustr:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "config.yaml", "path to config.yaml")
	showVersion := flag.Bool("version", false, "print version and exit")
	healthCheck := flag.Bool("healthcheck", false, "probe the running server's /healthz and exit (for container healthchecks)")
	migrateCmd := flag.String("migrate", "", "run a database migration command (up, down, down-all, status) and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *healthCheck {
		return healthcheck(cfg.Server.Listen)
	}
	logs := logbuf.New(logBufferSize, slog.LevelInfo)
	log := newLogger(os.Stdout, cfg.Log, logs)
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := pg.Open(ctx, cfg.Database.URL, 30*time.Second, log)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if *migrateCmd != "" {
		return pg.Migrate(ctx, db, *migrateCmd, log)
	}
	// The server listens from here on, answering 503 until it's ready, so a
	// long start (a schema upgrade) shows clients and the admin what's
	// happening rather than a refused connection.
	front := &startingHandler{}
	front.starting("blockbustr is starting")
	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           front,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: video streams and HLS sessions are long-lived.
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	defer func() { _ = srv.Close() }() // a start that fails part way; Shutdown below otherwise

	// Schema upgrades run on every start, like Jellyfin's own migrations.
	if pending, err := pg.PendingMigrations(ctx, db); err == nil && pending {
		log.Info("running database migrations; clients are told the server is upgrading")
		front.starting("blockbustr is upgrading its database")
	}
	if err := pg.Migrate(ctx, db, pg.MigrateUp, log); err != nil {
		return err
	}
	front.starting("blockbustr is starting")
	rc, err := cache.New(ctx, cfg.Redis.URL)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	pool, err := pg.NewPool(ctx, cfg.Database.URL)
	if err != nil {
		return err
	}
	defer pool.Close()
	queries := sqlcdb.New(pool)
	serverID, err := pg.EnsureServerID(ctx, queries)
	if err != nil {
		return err
	}
	streamKey, err := pg.EnsureStreamKey(ctx, queries)
	if err != nil {
		return err
	}
	authSvc := auth.New(queries, rc, log)
	if err := authSvc.Bootstrap(ctx, cfg.Server.AdminUsername, cfg.Server.AdminPassword); err != nil {
		return err
	}
	if err := bootstrapDebrid(ctx, queries, cfg, log); err != nil {
		return err
	}
	// The admin UI's settings, over config.yaml and the environment: what
	// the admin set applies from the start, and changes apply live
	// (OnChange below).
	settingsKey, _ := secret.ParseKey(cfg.SecretKey) // nil when unset or invalid (validated at load)
	settingsStore := settings.New(cfg, queries, settingsKey, log)
	if err := settingsStore.Load(ctx); err != nil {
		return err
	}
	cfg = settingsStore.Config()
	debrid, debridOrder, err := loadProviders(ctx, queries, cfg, log)
	if err != nil {
		return err
	}
	scanner := library.NewScanner(pool, rc, media.Prober{}, cfg.Scan, log)
	// Without a key it's off (metadata from .nfo files only) until one is
	// set on the Settings page.
	tmdbClient := tmdb.New(cfg.Metadata.TMDBAPIKey, cfg.Metadata.Language)
	if !tmdbClient.Enabled() {
		log.Info("no TMDB API key (Settings page or BLOCKBUSTR_TMDB_API_KEY); metadata comes from .nfo files only")
	}
	refresher := metadata.NewRefresher(pool, tmdbClient, log)
	scanner.SetMetadata(refresher)
	imageStore := images.New(cfg.Paths.ImagesDir())
	scanner.AddPostScan("images", images.Prefetcher{Store: imageStore, Q: queries, Log: log}.Run)
	libs, err := scanner.SyncLibraries(ctx, cfg.Libraries)
	if err != nil {
		return err
	}

	log.Info("blockbustr starting", "version", version, "listen", cfg.Server.Listen,
		"reported_version", cfg.Compat.ReportedVersion, "server_id", dto.IDFromUUID(serverID).String())

	// Transcoding (TASKS P2.5/P2.6): test-encode each backend, pick one,
	// and reap idle ffmpeg sessions.
	hw := transcode.Probe(ctx, "")
	encoder := transcode.Choose(hw, cfg.Transcode.HWAccel)
	log.Info("transcoding", "encoder", encoder, "available", hw.Available, "device", hw.Device, "software", cfg.Transcode.Software)
	if encoder == transcode.CapSoftware && !cfg.Transcode.Software {
		log.Warn("no hardware encoder and transcode.software is off: video plays as is or not at all")
	}
	transcoder := transcode.NewManager(cfg.Paths.TranscodeDir(), cfg.Transcode.MaxSessions)
	transcoder.Log = log
	if err := transcoder.RemoveStale(); err != nil {
		log.Warn("could not clear old transcode sessions", "dir", cfg.Paths.TranscodeDir(), "err", err)
	}
	go transcoder.Run(ctx)

	// Live updates (TASKS P2.10): events over Redis pub/sub, delivered to
	// WebSocket clients by the hub.
	bus := &events.Bus{Cache: rc, Log: log}
	scanner.SetEvents(bus)
	hub := handlers.NewHub()
	go func() {
		if err := hub.Run(ctx, bus); err != nil {
			log.Error("websocket events unavailable", "err", err)
		}
	}()

	go pruneDaily(ctx, queries, log)
	monthly := metrics.NewMonthlyBytes(monthStore{queries}, log)
	go monthly.Run(ctx, time.Minute)

	router := jfapi.NewRouter(log, jfapi.Options{LegacyAuth: cfg.Compat.LegacyAuth})
	addons := &stremio.Registry{Pool: pool, Client: &stremio.Client{Cache: rc}}
	if cfg.SecretKey != "" {
		if addons.Key, err = secret.ParseKey(cfg.SecretKey); err != nil {
			log.Warn("secret_key is invalid; Stremio addons can't be added or used", "err", err)
		}
	}
	catalogs := &stremio.Syncer{
		Registry: addons, Cache: rc, Log: log, Pages: cfg.Stremio.CatalogPages,
		MissingGrace: cfg.Scan.MissingGrace, Refresh: refresher.Refresh, Events: bus, IMDb: tmdbClient,
	}
	if cfg.Search.CinemetaFallback {
		catalogs.MetaFallback = stremio.CinemetaURL
	}
	// Skip times for anime episodes whose versions have no intro chapters:
	// the MAL mappings load in the background and refresh daily.
	animeList := &segments.AnimeList{Log: log}
	skipTimes := &segments.AniSkip{Cache: rc, Log: log}
	torrents := resolve.PGTorrents{Q: queries}
	// The debrid accounts, live: the admin UI can change them (P4.3).
	accounts := provider.NewSet(debrid, debridOrder)
	accountKey, _ := secret.ParseKey(cfg.SecretKey) // nil when unset or invalid (validated at load)
	debridAdmin := &debridpkg.Manager{
		Q: queries, Key: accountKey, Set: accounts, Log: log,
		Load: func(ctx context.Context) (map[provider.Name]provider.Provider, []provider.Name, error) {
			return loadProviders(ctx, queries, cfg, log)
		},
	}
	streams := &stremio.Collector{Registry: addons, Timeout: cfg.Stremio.Streams.Timeout, Log: log, Accounts: accounts, Known: torrents.Ready}
	var remote handlers.RemoteSearch
	if cfg.Search.Enabled {
		discover := &stremio.Discover{
			Registry: addons, Cache: rc, Log: log, Timeout: cfg.Search.Timeout, Retention: cfg.Search.Retention,
			Refresh: refresher.Refresh,
		}
		discover.TMDB = &stremio.TMDBSearch{Client: tmdbClient, Cache: rc}
		if cfg.Search.CinemetaFallback {
			discover.Fallback = stremio.CinemetaURL
		}
		go discover.Run(ctx)
		remote = discover
	}
	metrics.Gauge("blockbustr_transcode_sessions", "HLS transcode sessions running.", func() float64 { return float64(transcoder.Count()) })
	metrics.Gauge("blockbustr_debrid_accounts_active", "Debrid accounts in use.", func() float64 { return float64(accounts.Len()) })
	metrics.Gauge("blockbustr_db_connections_in_use", "Postgres connections in use.", func() float64 { return float64(pool.Stat().AcquiredConns()) })
	metrics.Gauge("blockbustr_db_connections_idle", "Idle Postgres connections.", func() float64 { return float64(pool.Stat().IdleConns()) })
	transcoding := &handlers.Transcoding{Sessions: transcoder, Encoder: encoder, Device: hw.Device, SegmentSeconds: cfg.Transcode.SegmentSeconds}
	transcoding.NoCPU.Store(!cfg.Transcode.Software)
	settingsStore.OnChange(func(c config.Config) {
		tmdbClient.SetKey(c.Metadata.TMDBAPIKey)
		transcoder.SetMaxSessions(c.Transcode.MaxSessions)
		transcoding.NoCPU.Store(!c.Transcode.Software)
		if encoder == transcode.CapSoftware && !c.Transcode.Software {
			log.Warn("no hardware encoder and transcode.software is off: video plays as is or not at all")
		}
		catalogs.SetPages(c.Stremio.CatalogPages)
		catalogs.SetInterval(c.Stremio.SyncInterval)
	})
	handlers.Register(router, handlers.Deps{
		Config: cfg, ServerID: dto.IDFromUUID(serverID), Auth: authSvc, Queries: queries, DB: pool, Log: log, Library: scanner, Images: imageStore, Cache: rc,
		Resolver: &resolve.Resolver{Cache: rc, Accounts: accounts, Torrents: torrents, Log: log, Usage: resolve.PGUsage{Q: queries}}, Probe: scanner,
		Transcoding: transcoding, MonthlyBytes: monthly,
		Settings:  settingsStore,
		Subtitles: &subtitles.Store{Dir: filepath.Join(cfg.Paths.Cache, "subtitles")},
		Events:    bus, Hub: hub, Addons: addons, CatalogSync: catalogs, Streams: streams, RemoteSearch: remote,
		StreamSigner: &urlsign.Signer{Key: streamKey, TTL: cfg.Server.StreamURLTTL},
		Debrid:       debridAdmin,
		ChoiceProber: media.Prober{},
		Logs:         logs,
		SkipTimes:    skipTimes, AnimeList: animeList,
	})
	router.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})

	front.ready(router)

	// LAN discovery (TASKS P2.11): answer "who is JellyfinServer?".
	if cfg.Server.Discovery {
		_, port, _ := net.SplitHostPort(cfg.Server.Listen)
		ds, err := discovery.Listen(fmt.Sprintf(":%d", discovery.Port), discovery.Info{
			ExternalURL: cfg.Server.ExternalURL, HTTPPort: port, ID: dto.IDFromUUID(serverID).String(), Name: cfg.Server.ServerName,
		}, log)
		if err != nil {
			log.Warn("LAN discovery unavailable", "port", discovery.Port, "err", err)
		} else {
			go func() { _ = ds.Serve(ctx) }()
		}
	}

	// Scans run in the background so the server answers while a large
	// library is first indexed.
	go scanner.Run(ctx, libs)
	go catalogs.Run(ctx, cfg.Stremio.SyncInterval)
	go animeList.Run(ctx)
	if cfg.Scan.Watch {
		go func() {
			if err := scanner.Watch(ctx, libs); err != nil {
				log.Warn("file watching unavailable; libraries are rescanned every scan.interval", "err", err)
			}
		}()
	}

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	log.Info("shutting down", "timeout", cfg.Server.ShutdownTimeout)
	hub.Shutdown() // tells clients, and closes the sockets srv.Shutdown wouldn't
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	// The last streams have finished: store what they proxied.
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer flushCancel()
	monthly.Flush(flushCtx)
	return nil
}

// startingHandler serves the router once it's ready (ready) and, until
// then, 503 with a Retry-After and what the server is doing (starting): a
// schema upgrade can take a while, and a client should say so rather than
// fail to connect. /healthz answers 200 meanwhile, so a container
// healthcheck doesn't restart the server in the middle of an upgrade.
type startingHandler struct {
	router atomic.Pointer[http.Handler]
	status atomic.Pointer[string]
}

func (h *startingHandler) starting(status string) { h.status.Store(&status) }

func (h *startingHandler) ready(router http.Handler) { h.router.Store(&router) }

func (h *startingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if router := h.router.Load(); router != nil {
		(*router).ServeHTTP(w, r)
		return
	}
	status := *h.status.Load()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if r.URL.Path == "/healthz" {
		_, _ = io.WriteString(w, "starting: "+status+"\n")
		return
	}
	w.Header().Set("Retry-After", "30")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = io.WriteString(w, status+"; try again in a minute.\n")
}

// monthStore keeps the hourly proxied-bytes totals in Postgres (metrics.MonthStore).
type monthStore struct{ q *sqlcdb.Queries }

func (s monthStore) AddProxiedBytes(ctx context.Context, hour time.Time, n int64) error {
	return s.q.AddProxiedBytes(ctx, sqlcdb.AddProxiedBytesParams{Hour: hour, Bytes: n})
}

// bootstrapDebrid adds the configured debrid API keys, sealed with
// AES-256-GCM under secret_key, to debrid_accounts (DESIGN §4) for
// providers that have no account yet. An existing account keeps its key
// (the Debrid page changes it); a different one in the environment is
// logged. With no key configured nothing is written; removing a key
// leaves the row in place.
func bootstrapDebrid(ctx context.Context, q *sqlcdb.Queries, cfg config.Config, log *slog.Logger) error {
	accounts := map[string]string{
		"realdebrid": cfg.Debrid.RealDebridAPIKey,
		"torbox":     cfg.Debrid.TorBoxAPIKey,
	}
	stored, err := q.ListDebridAccounts(ctx)
	if err != nil {
		return err
	}
	var key []byte
	for provider, apiKey := range accounts {
		if apiKey == "" {
			continue
		}
		if key == nil {
			parsed, err := secret.ParseKey(cfg.SecretKey)
			if err != nil {
				return err
			}
			key = parsed
		}
		// The variable only adds an account: once stored, the Debrid page
		// owns its key, so a key changed there survives restarts.
		if i := slices.IndexFunc(stored, func(a sqlcdb.ListDebridAccountsRow) bool { return a.Provider == provider }); i >= 0 {
			if plain, err := secret.Open(key, stored[i].ApiKeyEnc); err != nil || string(plain) != apiKey {
				log.Warn("debrid API key in the environment differs from the stored one; keeping the stored one (change it on the Debrid page, and remove the variable)",
					"provider", provider)
			}
			continue
		}
		enc, err := secret.Seal(key, []byte(apiKey))
		if err != nil {
			return err
		}
		if err := q.UpsertDebridAccount(ctx, sqlcdb.UpsertDebridAccountParams{Provider: provider, ApiKeyEnc: enc}); err != nil {
			return err
		}
		log.Info("debrid account added from the environment", "provider", provider)
	}
	return nil
}

// loadProviders opens the enabled debrid accounts (DESIGN §4) for the
// resolver. Stored accounts that can't be opened (secret_key removed or
// changed since they were sealed) are skipped with a warning, so playback
// of everything else still works.
func loadProviders(ctx context.Context, q *sqlcdb.Queries, cfg config.Config, log *slog.Logger) (map[provider.Name]provider.Provider, []provider.Name, error) {
	rows, err := q.ListDebridAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := map[provider.Name]provider.Provider{}
	var order []provider.Name // by priority, as listed
	if len(rows) == 0 {
		return out, order, nil
	}
	key, kerr := secret.ParseKey(cfg.SecretKey)
	for _, row := range rows {
		if !row.Enabled {
			continue
		}
		name, err := provider.ParseName(row.Provider)
		if err != nil {
			log.Warn("debrid account skipped", "provider", row.Provider, "err", err)
			continue
		}
		if kerr != nil {
			log.Warn("debrid account skipped: secret_key missing or invalid", "provider", name)
			continue
		}
		apiKey, err := secret.Open(key, row.ApiKeyEnc)
		if err != nil {
			log.Warn("debrid account skipped: sealed under another secret_key", "provider", name)
			continue
		}
		switch name {
		case provider.RealDebrid:
			out[name] = realdebrid.New(string(apiKey), 0)
		case provider.TorBox:
			out[name] = torbox.New(string(apiKey), 0)
		case provider.Offcloud:
			out[name] = offcloud.New(string(apiKey), 0)
		}
		order = append(order, name)
		log.Info("debrid account enabled", "provider", name)
		go checkDebridAccount(ctx, out[name], log)
	}
	return out, order, nil
}

// checkDebridAccount logs whether the account accepts its key, so a revoked
// or mistyped key shows at start rather than as failed playback.
func checkDebridAccount(ctx context.Context, p provider.Provider, log *slog.Logger) {
	// A reload from the Debrid page runs in its request, which ends before
	// the check does.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	acct, err := p.AccountInfo(ctx)
	switch {
	case err != nil:
		log.Warn("debrid account check failed: is the API key right?", "provider", p.Name(), "err", err)
	case !acct.PremiumUntil.IsZero() && acct.PremiumUntil.Before(time.Now()):
		log.Warn("debrid account is not premium", "provider", p.Name(), "premium_until", acct.PremiumUntil)
	default:
		log.Info("debrid account ok", "provider", p.Name(), "premium_until", acct.PremiumUntil)
	}
}

// healthcheck GETs /healthz on the local listener so the container image
// doesn't need curl or wget.
func healthcheck(listen string) error {
	url, err := healthURL(listen)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: %s returned %s", url, resp.Status)
	}
	return nil
}

// healthURL turns a listen address like ":8096" or "0.0.0.0:8096" into a
// loopback URL that reaches it.
func healthURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", fmt.Errorf("healthcheck: bad listen address %q: %w", listen, err)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

// logBufferSize is how many recent records the admin UI's Logs page keeps.
const logBufferSize = 5000

// newLogger logs to w at the configured level, and into buf (the Logs
// page) at buf's level, which starts at the configured one too. URLs are
// cut to their host in both: addon and debrid URLs carry keys.
func newLogger(w io.Writer, c config.Log, buf *logbuf.Buffer) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(c.Level)) // validated by config.Validate
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(w, opts)
	if c.Format == "json" {
		h = slog.NewJSONHandler(w, opts)
	}
	buf.SetLevel(level)
	return slog.New(redact.Handler(buf.Handler(h)))
}

// playbackLogKeep is how long the playback log keeps a play.
const playbackLogKeep = 365 * 24 * time.Hour

// choiceProbeKeep is how long an addon version's probe is kept after the
// version was last offered.
const choiceProbeKeep = 30 * 24 * time.Hour

// pruneDaily drops plays older than playbackLogKeep and probes of versions
// not offered for choiceProbeKeep, at start and daily after.
func pruneDaily(ctx context.Context, q *sqlcdb.Queries, log *slog.Logger) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		if n, err := q.PrunePlaybackLog(ctx, time.Now().Add(-playbackLogKeep)); err != nil {
			if ctx.Err() == nil {
				log.Warn("pruning the playback log failed", "err", err)
			}
		} else if n > 0 {
			log.Info("pruned the playback log", "plays", n)
		}
		// Quota usage only ever looks at this month: a year is plenty.
		if _, err := q.PruneUserBytes(ctx, time.Now().Add(-playbackLogKeep)); err != nil && ctx.Err() == nil {
			log.Warn("pruning per-user bytes failed", "err", err)
		}
		if _, err := q.PruneDebridUsage(ctx, time.Now().Add(-playbackLogKeep)); err != nil && ctx.Err() == nil {
			log.Warn("pruning debrid usage failed", "err", err)
		}
		if n, err := q.PruneChoiceProbes(ctx, time.Now().Add(-choiceProbeKeep)); err != nil {
			if ctx.Err() == nil {
				log.Warn("pruning choice probes failed", "err", err)
			}
		} else if n > 0 {
			log.Info("pruned choice probes", "probes", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
