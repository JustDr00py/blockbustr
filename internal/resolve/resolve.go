// Package resolve turns a source into the URL its bytes come from (DESIGN
// §6 .strm, §7.3, §8.2):
//   - File: a local path, served as is.
//   - URL: a .strm target or a Stremio stream `url`, followed through its
//     redirects. A jellybird `/stream/{provider}/{torrent}/{file}` target is
//     resolved straight through the same debrid account when blockbustr has
//     it, skipping jellybird; otherwise (or if that fails) it is followed.
//   - Debrid: a file of a torrent on a debrid account, via FileLink.
//   - Torrent: a Stremio infoHash stream, found on or added to a debrid
//     account (torrent.go).
//
// Resolved links are cached in Redis (link:*) for the provider's link
// lifetime (cache.LinkTTL when it doesn't say), and concurrent resolves of
// one source share a single provider call.
package resolve

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/sysadmin/blockbustr/internal/cache"
	"github.com/sysadmin/blockbustr/internal/metrics"
	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/redact"
)

// Kind is what a Source points at.
type Kind int

// Source kinds.
const (
	File    Kind = iota + 1 // Path
	URL                     // URL
	Debrid                  // Provider, TorrentID, FileID
	Torrent                 // InfoHash, FileIdx
)

// String names k for metrics and logs.
func (k Kind) String() string {
	switch k {
	case File:
		return "file"
	case URL:
		return "url"
	case Debrid:
		return "debrid"
	case Torrent:
		return "torrent"
	}
	return "unknown"
}

// Source is something playable.
type Source struct {
	Kind Kind
	Path string // File
	URL  string // URL

	Provider          provider.Name // Debrid
	TorrentID, FileID string

	InfoHash string // Torrent
	FileIdx  int    // -1: unknown
	FileName string // the file's name, when the addon gave it
	// Via is the account an addon's debrid link was for (DebridMagnet):
	// the torrent is found on or added to it first. Fallback is that link,
	// followed when no such account is set up or it fails.
	Via      provider.Name
	Fallback string
}

// FromURL is a .strm target or a Stremio stream url.
func FromURL(u string) Source {
	if src, ok := fromMagnet(u); ok {
		return src
	}
	return Source{Kind: URL, URL: u}
}

// Magnet is the target string a Torrent source is stored as (a Stremio
// infoHash stream chosen at PlaybackInfo): a magnet link, plus the file
// index and name when the addon gave them. FromURL reads it back.
func Magnet(infoHash string, fileIdx int, fileName string) string {
	m := "magnet:?xt=urn:btih:" + strings.ToLower(infoHash)
	if fileIdx >= 0 {
		m += "&bb.file=" + strconv.Itoa(fileIdx)
	}
	if fileName != "" {
		m += "&bb.name=" + url.QueryEscape(fileName)
	}
	return m
}

func fromMagnet(u string) (Source, bool) {
	rest, ok := strings.CutPrefix(u, "magnet:?")
	if !ok {
		return Source{}, false
	}
	q, err := url.ParseQuery(rest)
	if err != nil {
		return Source{}, false
	}
	hash, ok := strings.CutPrefix(q.Get("xt"), "urn:btih:")
	if !ok || hash == "" {
		return Source{}, false
	}
	src := Source{Kind: Torrent, InfoHash: strings.ToLower(hash), FileIdx: -1}
	if n, err := strconv.Atoi(q.Get("bb.file")); err == nil && n >= 0 {
		src.FileIdx = n
	}
	src.FileName = q.Get("bb.name")
	src.Via, src.Fallback = provider.Name(q.Get("bb.via")), q.Get("bb.url")
	return src, true
}

// DebridMagnet is the target of an addon's debrid link to a torrent file
// (Torrentio configured with a key): played through blockbustr's own
// account for via, so the addon isn't asked again at play time, and by
// following link when blockbustr has no such account or it fails.
func DebridMagnet(infoHash string, fileIdx int, fileName string, via provider.Name, link string) string {
	return Magnet(infoHash, fileIdx, fileName) + "&bb.via=" + url.QueryEscape(string(via)) + "&bb.url=" + url.QueryEscape(link)
}

// ErrNotResolvable is returned for sources this build can't play yet (an
// infoHash before P3.8) or whose provider isn't configured.
var ErrNotResolvable = errors.New("resolve: source can't be resolved")

// key is the source's link:* cache key; "" for sources that aren't cached.
func (s Source) key() string {
	var id string
	switch s.Kind {
	case URL:
		id = s.URL // unchanged from P2.4b, so cached .strm links survive the upgrade
	case Debrid:
		id = "debrid\x00" + string(s.Provider) + "\x00" + s.TorrentID + "\x00" + s.FileID
	case Torrent:
		id = "torrent\x00" + s.InfoHash + "\x00" + strconv.Itoa(s.FileIdx) + "\x00" + s.FileName
	default:
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// jellybird maps a jellybird stream URL (…/stream/{provider}/{torrent}/{file},
// any base path, any query) to the debrid file it stands for.
func jellybird(target string) (Source, bool) {
	u, err := url.Parse(target)
	if err != nil {
		return Source{}, false
	}
	seg := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(seg) < 4 || seg[len(seg)-4] != "stream" {
		return Source{}, false
	}
	seg = seg[len(seg)-3:]
	name, err := provider.ParseName(seg[0])
	if err != nil || seg[1] == "" || seg[2] == "" {
		return Source{}, false
	}
	return Source{Kind: Debrid, Provider: name, TorrentID: seg[1], FileID: seg[2]}, true
}

// ErrPlaceholder is a link that plays an addon's notice video instead of
// the title: a debrid-configured addon (Torrentio, AIOStreams) never fails
// with an error, it redirects to "failed_access.mp4" and the like.
var ErrPlaceholder = errors.New("resolve: the addon answered with a notice video")

// notice matches an addon's notice video by name: Torrentio's
// /videos/{failed_access,failed_infringement,downloading,…}_vN.mp4 and
// look-alikes under /static/.
var notice = regexp.MustCompile(`(?i)/(?:videos?|static)/(?:[^/]+/)*((?:failed|downloading|download|error|limit|limits|unavailable|not_?ready|no_)[a-z0-9_-]*)\.mp4$`)

// placeholder reports whether l is an addon's notice video. "downloading"
// ones mean the debrid service is fetching the torrent.
func placeholder(l Link) error {
	u, err := url.Parse(l.URL)
	if err != nil {
		return nil
	}
	m := notice.FindStringSubmatch(u.Path)
	if m == nil {
		return nil
	}
	if strings.HasPrefix(strings.ToLower(m[1]), "downloading") {
		return fmt.Errorf("%w (%s)", ErrDownloading, m[1])
	}
	return fmt.Errorf("%w (%s)", ErrPlaceholder, m[1])
}

// ErrNotVideo is a link that serves something other than a video: a web
// page, a JSON error, or a file too small to be one (a torrent's "Downloaded
// from …txt" picked by an addon).
var ErrNotVideo = errors.New("resolve: the link serves no video")

// minLinkBytes is the smallest a link's file can be and be a video.
const minLinkBytes = 1 << 20

// notVideo reports whether resp, for a file of size bytes (0: unknown),
// can't be a video: a web page or JSON, or a small file the host doesn't
// call a video. A big file with the wrong type still plays.
func notVideo(resp *http.Response, size int64) error {
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case mt == "text/html" || mt == "application/xhtml+xml" || mt == "application/json":
		return fmt.Errorf("%w (%s)", ErrNotVideo, mt)
	case size > 0 && size < minLinkBytes && !strings.HasPrefix(mt, "video/"):
		return fmt.Errorf("%w (%d bytes of %s)", ErrNotVideo, size, cmp.Or(mt, "unknown type"))
	}
	return nil
}

// CheckVideo is ErrNotVideo when resp, a link's answer, can't be a video
// (notVideo).
func CheckVideo(resp *http.Response) error { return notVideo(resp, fileSize(resp)) }

// fileSize is the size of the file resp is (part of): Content-Range's
// total, else a whole answer's length; 0 when unknown.
func fileSize(resp *http.Response) int64 {
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		n, _ := strconv.ParseInt(cr[strings.LastIndex(cr, "/")+1:], 10, 64)
		return n
	}
	if resp.StatusCode == http.StatusOK {
		return max(resp.ContentLength, 0)
	}
	return 0
}

// UserAgent is sent when following and fetching links. Some addon hosts
// (Torrentio's resolve URLs, behind Cloudflare) answer Go's default agent
// with 403.
const UserAgent = "blockbustr"

// Link is a resolved source.
type Link struct {
	URL  string // final URL after redirects; the path for a File
	Size int64  // bytes; 0 if unknown
	// Private links are bound to a debrid account: they must never reach a
	// client (AGENTS Safety), so they're proxied, not redirected to.
	Private bool
}

// debridHosts are the download hosts of debrid services. A followed URL
// (a .strm target, an addon's resolve URL) that ends on one is private too.
var debridHosts = []string{
	"real-debrid.com", "rdeb.io", "rdb.so", "torbox.app", "tb-cdn.st", "tb-cdn.io",
	"alldebrid.com", "alldebrid.fr", "debrid.it", "premiumize.me", "debrid-link.com", "debrid-link.fr",
	"offcloud.com", "energycdn.com", "easydebrid.com",
}

// IsPrivate reports whether l must stay on the server: resolved through a
// debrid account, or on a debrid download host. (Links cached before the
// flag existed are caught by their host.)
func IsPrivate(l Link) bool {
	if l.Private {
		return true
	}
	u, err := url.Parse(l.URL)
	if err != nil {
		return true
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range debridHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// Resolver resolves and caches links.
type Resolver struct {
	// HTTP follows the redirects; nil means a client with a 15s timeout.
	HTTP *http.Client
	// Cache stores resolved links for cache.LinkTTL; nil disables caching.
	Cache *cache.Cache
	// Stream fetches link bytes for proxying; nil means a client that waits
	// at most 20s for response headers and never times out a body.
	Stream *http.Client
	// Providers are the configured debrid accounts; Order lists them by
	// priority, for adding torrents.
	Providers map[provider.Name]provider.Provider
	Order     []provider.Name
	// Accounts, when set, replaces Providers/Order: the live set an admin
	// can change without a restart.
	Accounts *provider.Set
	// Torrents remembers the torrents added to the accounts; nil adds a
	// torrent on every resolve that misses the link cache.
	Torrents TorrentStore
	// Log reports a jellybird target that had to be followed after all.
	Log *slog.Logger
	// Usage counts what the accounts answered (usage.go); nil counts
	// nothing.
	Usage UsageRecorder

	flight singleflight.Group
}

var defaultStream = &http.Client{Transport: &http.Transport{
	Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 20 * time.Second, IdleConnTimeout: 90 * time.Second,
}}

// Open requests a resolved link for proxying, passing the client's Range
// and If-Range on. method is GET or HEAD.
func (r *Resolver) Open(ctx context.Context, method, link string, from http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	for _, k := range []string{"Range", "If-Range"} {
		if v := from.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	c := r.Stream
	if c == nil {
		c = defaultStream
	}
	resp, err := c.Do(req)
	return resp, redact.Error(err) // the link carries the account's key
}

func (r *Resolver) client() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Resolve returns where src's bytes are, from the cache when it's there.
func (r *Resolver) Resolve(ctx context.Context, src Source) (l Link, err error) {
	cached := false
	defer func() {
		result := "ok"
		switch {
		case errors.Is(err, ErrDownloading):
			result = "downloading"
		case err != nil:
			result = "error"
		case cached:
			result = "cached"
		}
		metrics.Resolves.WithLabelValues(src.Kind.String(), result).Inc()
	}()
	switch src.Kind {
	case File:
		fi, err := os.Stat(src.Path)
		if err != nil {
			return Link{}, fmt.Errorf("resolve: %w", err)
		}
		return Link{URL: src.Path, Size: fi.Size()}, nil
	case URL, Debrid, Torrent:
	default:
		return Link{}, fmt.Errorf("%w: kind %d", ErrNotResolvable, src.Kind)
	}
	key := src.key()
	if r.Cache != nil {
		if ok, err := r.Cache.GetJSON(ctx, cache.LinkKey(key), &l); err == nil && ok {
			cached = true
			return l, nil
		}
	}
	v, err, _ := r.flight.Do(key, func() (any, error) {
		l, ttl, err := r.resolve(ctx, src)
		if err == nil && r.Cache != nil {
			_ = r.Cache.SetJSON(ctx, cache.LinkKey(key), l, ttl) // a cache failure only costs a re-resolve
		}
		return l, err
	})
	if err != nil {
		return Link{}, err
	}
	return v.(Link), nil
}

func (r *Resolver) resolve(ctx context.Context, src Source) (Link, time.Duration, error) {
	switch src.Kind {
	case Debrid:
		return r.debrid(ctx, src)
	case Torrent:
		if src.Fallback == "" {
			return r.torrent(ctx, src)
		}
		if src.Via == "" || r.account(src.Via) == nil {
			return r.resolve(ctx, Source{Kind: URL, URL: src.Fallback})
		}
		l, ttl, err := r.torrent(ctx, src)
		// Still downloading on the very account the addon's link is for:
		// the link would only start the same download.
		if err == nil || errors.Is(err, ErrDownloading) {
			return l, ttl, err
		}
		r.warn(ctx, "debrid torrent not playable through the account; following the addon's link", "provider", src.Via, "err", err)
		return r.resolve(ctx, Source{Kind: URL, URL: src.Fallback})
	}
	if d, ok := jellybird(src.URL); ok && r.account(d.Provider) != nil {
		l, ttl, err := r.debrid(ctx, d)
		if err == nil {
			return l, ttl, nil
		}
		// Not on this account (jellybird may use another), or the provider
		// is down: jellybird may still manage.
		if r.Log != nil {
			r.Log.WarnContext(ctx, "jellybird target not resolvable directly; following it", "provider", d.Provider, "err", err)
		}
	}
	l, err := r.follow(ctx, src.URL)
	if err == nil || errors.Is(err, ErrNotVideo) && l.URL != "" {
		// An addon's notice video is small: say what it means (still
		// downloading, blocked) rather than that it's no video.
		if perr := placeholder(l); perr != nil {
			err = perr
		}
	}
	l.Private = err == nil && IsPrivate(l)
	return l, cache.LinkTTL, err
}

// debrid asks the provider for a fresh link to a file, cached for the
// lifetime the provider gives (clamped to 5 min–24 h).
func (r *Resolver) debrid(ctx context.Context, src Source) (Link, time.Duration, error) {
	p := r.account(src.Provider)
	if p == nil {
		return Link{}, 0, fmt.Errorf("%w: no %s account", ErrNotResolvable, src.Provider)
	}
	link, expiry, err := p.FileLink(ctx, src.TorrentID, src.FileID)
	if err != nil {
		r.record(ctx, src.Provider, UsageFailed)
		return Link{}, 0, fmt.Errorf("resolve: %s: %w", src.Provider, err)
	}
	// What the file is, before it's offered or played. Only a link that
	// answers with no video fails: one that doesn't answer in time may
	// still play, as before the check.
	cctx, cancel := context.WithTimeout(ctx, checkTimeout)
	_, err = r.follow(cctx, link)
	cancel()
	if errors.Is(err, ErrNotVideo) {
		r.record(ctx, src.Provider, UsageFailed)
		return Link{}, 0, fmt.Errorf("resolve: %s file %s: %w", src.Provider, src.FileID, err)
	}
	r.record(ctx, src.Provider, UsageServed)
	return Link{URL: link, Private: true}, linkTTL(expiry, time.Now()), nil
}

// checkTimeout bounds the look at a debrid link's file.
const checkTimeout = 5 * time.Second

func linkTTL(expiry, now time.Time) time.Duration {
	if expiry.IsZero() {
		return cache.LinkTTL
	}
	return min(max(expiry.Sub(now), 5*time.Minute), 24*time.Hour)
}

// follow follows target's redirects with a one-byte range GET (cheap, and
// accepted where HEAD often isn't) and returns the final URL and size.
func (r *Resolver) follow(ctx context.Context, target string) (Link, error) {
	var l Link
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return l, fmt.Errorf("resolve: %w", err)
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("User-Agent", UserAgent)
	resp, err := r.client().Do(req)
	if err != nil {
		return l, fmt.Errorf("resolve: %w", redact.Error(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return l, &RefusedError{Host: resp.Request.URL.Host, Status: resp.StatusCode, StatusText: resp.Status}
	}
	l.URL = resp.Request.URL.String()
	l.Size = fileSize(resp)
	if err := notVideo(resp, l.Size); err != nil {
		return l, err
	}
	return l, nil
}

// RefusedError is a followed link's host answering with an error status.
type RefusedError struct {
	Host       string
	Status     int    // 400, 404…
	StatusText string // "400 Bad Request"
}

func (e *RefusedError) Error() string {
	return fmt.Sprintf("resolve: %s answered %s", e.Host, e.StatusText)
}

// Passing reports whether err is a refusal that may not last: a 4xx other
// than 404, 410 and 451 (gone, or blocked for good: a debrid service's
// takedown), or a 5xx. AIOStreams answers a burst of resolves with 400s,
// a rate limit with 429. Such a refusal says nothing about the version:
// worth a retry, never a reason to drop it.
func Passing(err error) bool {
	var re *RefusedError
	if !errors.As(err, &re) {
		return false
	}
	switch re.Status {
	case http.StatusNotFound, http.StatusGone, http.StatusUnavailableForLegalReasons:
		return false
	}
	return re.Status >= 400
}

// account is the debrid account for name, or nil.
func (r *Resolver) account(name provider.Name) provider.Provider {
	if r.Accounts != nil {
		return r.Accounts.Get(name)
	}
	return r.Providers[name]
}

// Forget drops src's cached link (it expired or stopped working).
func (r *Resolver) Forget(ctx context.Context, src Source) {
	if key := src.key(); key != "" && r.Cache != nil {
		_ = r.Cache.Delete(ctx, cache.LinkKey(key))
	}
}
