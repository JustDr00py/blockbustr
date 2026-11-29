// Package offcloud implements provider.Provider against the Offcloud API
// (https://github.com/Offcloud/offcloud-api).
//
// The public docs cover adding a link, request status, a request's file
// links and the hash cache check, but not the cloud listing, deleting or
// account details, nor most response fields. Checked against the live API:
// account info, the cache check, adding a magnet, status ({"status": {…}})
// and explore. Still UNVERIFIED: ListCloud and Delete.
package offcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/ratelimit"
)

const (
	defaultBaseURL = "https://offcloud.com/api"
	defaultRPM     = 60 // no documented limit; start low
	// linkTTL is a guess: Offcloud cloud links are stable files on their
	// storage, not short-lived CDN tokens, but the docs don't say.
	linkTTL = 6 * time.Hour
)

// Client talks to Offcloud. It is safe for concurrent use.
type Client struct {
	apiKey  string
	baseURL string // .../api
	http    *provider.Client
}

// New builds an Offcloud client with an API key from offcloud.com/#/account.
func New(apiKey string, rpm int) *Client {
	if rpm <= 0 {
		rpm = defaultRPM
	}
	return &Client{
		apiKey:  apiKey,
		baseURL: defaultBaseURL,
		http: &provider.Client{
			HTTP:      &http.Client{Timeout: 60 * time.Second},
			Limiter:   ratelimit.New(rpm),
			UserAgent: "blockbustr/0.1",
		},
	}
}

// Name implements provider.Provider.
func (c *Client) Name() provider.Name { return provider.Offcloud }

// SetBaseURL overrides the API root (tests).
func (c *Client) SetBaseURL(u string) { c.baseURL = strings.TrimSuffix(u, "/") }

// do calls base+p with the key as ?key= (the only documented auth; there is
// no header form). A non-nil form is sent as a POST body, otherwise it's a
// GET. The key sits in the URL, so errors here never include the URL.
func (c *Client) do(ctx context.Context, base, p string, form url.Values, out any) error {
	raw := base + p + "?" + url.Values{"key": {c.apiKey}}.Encode()
	method, body := http.MethodGet, io.Reader(nil)
	if form != nil {
		method, body = http.MethodPost, strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, raw, body)
	if err != nil {
		return err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("offcloud %s: HTTP %d: %s", p, resp.StatusCode, snippet(b))
	}
	// Errors come back as JSON too, possibly with HTTP 200.
	var e struct {
		Error        string `json:"error"`
		NotAvailable string `json:"not_available"`
	}
	if json.Unmarshal(b, &e) == nil {
		if e.Error != "" {
			return fmt.Errorf("offcloud %s: %s", p, e.Error)
		}
		if e.NotAvailable != "" { // premium, links, proxy, cloud or video
			return fmt.Errorf("offcloud %s: not available (%s)", p, e.NotAvailable)
		}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("offcloud %s: decode: %w", p, err)
	}
	return nil
}

func (c *Client) api(ctx context.Context, p string, form url.Values, out any) error {
	return c.do(ctx, c.baseURL, p, form, out)
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// ocRequest is one cloud download ("request" in Offcloud's terms; it plays
// the role of a torrent).
type ocRequest struct {
	RequestID    string  `json:"requestId"`
	FileName     string  `json:"fileName"`
	Status       string  `json:"status"`
	OriginalLink string  `json:"originalLink"`
	URL          string  `json:"url"`
	CreatedOn    string  `json:"createdOn"`
	FileSize     flexInt `json:"fileSize"`    // UNVERIFIED
	IsDirectory  bool    `json:"isDirectory"` // UNVERIFIED
}

// flexInt decodes a JSON number or numeric string; anything else is 0.
type flexInt int64

func (n *flexInt) UnmarshalJSON(b []byte) error {
	v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	if err == nil {
		*n = flexInt(v)
	}
	return nil
}

func mapStatus(s string) provider.TorrentStatus {
	switch strings.ToLower(s) {
	case "downloaded":
		return provider.StatusReady
	case "created", "queued", "downloading", "processing":
		return provider.StatusDownloading
	case "error", "canceled", "cancelled":
		return provider.StatusError
	}
	return provider.StatusUnknown
}

func (r ocRequest) torrent() provider.Torrent {
	t := provider.Torrent{
		ID:        r.RequestID,
		Name:      r.FileName,
		Hash:      hashFromMagnet(r.OriginalLink),
		Status:    mapStatus(r.Status),
		SizeBytes: int64(r.FileSize),
	}
	if ts, err := parseTime(r.CreatedOn); err == nil {
		t.AddedAt = ts
	}
	return t
}

// hashFromMagnet pulls the lowercase BTIH out of a magnet link.
func hashFromMagnet(m string) string {
	u, err := url.Parse(m)
	if err != nil || u.Scheme != "magnet" {
		return ""
	}
	for _, xt := range u.Query()["xt"] {
		if h, ok := strings.CutPrefix(xt, "urn:btih:"); ok {
			return strings.ToLower(h)
		}
	}
	return ""
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 1e11 { // seconds, not milliseconds
			return time.Unix(n, 0), nil
		}
		return time.UnixMilli(n), nil
	}
	return time.Time{}, fmt.Errorf("bad time %q", s)
}

// AccountInfo implements provider.Provider via /account/info. The docs
// don't cover it and its fields are unknown, so it takes the first email or
// username-like field, and any field whose name mentions expiry as the
// premium end.
func (c *Client) AccountInfo(ctx context.Context) (provider.Account, error) {
	var m map[string]any
	if err := c.api(ctx, "/account/info", nil, &m); err != nil {
		return provider.Account{}, err
	}
	var a provider.Account
	for _, k := range []string{"email", "username", "userName", "userId"} {
		if v, ok := m[k].(string); ok && v != "" {
			a.Username = v
			break
		}
	}
	for k, v := range m {
		if !strings.Contains(strings.ToLower(k), "expir") {
			continue
		}
		var s string
		switch v := v.(type) {
		case string:
			s = v
		case float64:
			s = strconv.FormatInt(int64(v), 10)
		}
		if ts, err := parseTime(s); err == nil {
			a.PremiumUntil = ts
			break
		}
	}
	return a, nil
}

// ListCloud implements provider.Provider. UNVERIFIED: /cloud/history isn't in
// the public docs. Offcloud's history also holds plain-link downloads, so
// only magnets are kept.
func (c *Client) ListCloud(ctx context.Context) ([]provider.Torrent, error) {
	var rs []ocRequest
	if err := c.api(ctx, "/cloud/history", url.Values{}, &rs); err != nil {
		return nil, err
	}
	out := make([]provider.Torrent, 0, len(rs))
	for _, r := range rs {
		if strings.HasPrefix(r.OriginalLink, "magnet:") {
			out = append(out, r.torrent())
		}
	}
	return out, nil
}

// Torrent implements provider.Provider: status from /cloud/status, then,
// once downloaded, the files from /cloud/explore.
func (c *Client) Torrent(ctx context.Context, id string) (provider.Torrent, error) {
	r, err := c.status(ctx, id)
	if err != nil {
		return provider.Torrent{}, err
	}
	t := r.torrent()
	if t.Status != provider.StatusReady {
		return t, nil
	}
	links, err := c.explore(ctx, r)
	if err != nil {
		return provider.Torrent{}, err
	}
	for _, l := range links {
		// Offcloud has no file IDs; each file's link is stable and serves as one.
		t.Files = append(t.Files, provider.File{ID: l, Path: fileName(l)})
	}
	return t, nil
}

// status reads one request. The docs don't give the response; live it's
// {"status": {…request…}}. {"requests": […]} and a bare request are
// accepted too.
func (c *Client) status(ctx context.Context, id string) (ocRequest, error) {
	var raw json.RawMessage
	if err := c.api(ctx, "/cloud/status", url.Values{"requestId": {id}}, &raw); err != nil {
		return ocRequest{}, err
	}
	var env struct {
		Status   json.RawMessage `json:"status"`
		Requests []ocRequest     `json:"requests"`
	}
	var r ocRequest
	err := json.Unmarshal(raw, &env)
	switch {
	case err == nil && len(env.Requests) > 0:
		r = env.Requests[0]
	case err == nil && len(env.Status) > 0 && env.Status[0] == '{':
		err = json.Unmarshal(env.Status, &r)
	default:
		err = json.Unmarshal(raw, &r)
	}
	if err != nil {
		return ocRequest{}, fmt.Errorf("offcloud status %s: decode: %w (%s)", id, err, snippet(raw))
	}
	if r.RequestID == "" {
		r.RequestID = id
	}
	return r, nil
}

// explore returns one download link per file. A single-file request may
// answer with an error instead of a list; its own url is then the one file.
func (c *Client) explore(ctx context.Context, r ocRequest) ([]string, error) {
	var links []string
	err := c.api(ctx, "/cloud/explore/"+url.PathEscape(r.RequestID), nil, &links)
	if err == nil && len(links) > 0 {
		return links, nil
	}
	if r.URL != "" && !r.IsDirectory {
		return []string{r.URL}, nil
	}
	if err == nil {
		err = errors.New("no files")
	}
	return nil, fmt.Errorf("offcloud explore %s: %w", r.RequestID, err)
}

func fileName(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return link
	}
	base := path.Base(u.Path)
	if n, err := url.PathUnescape(base); err == nil {
		return n
	}
	return base
}

// AddMagnet implements provider.Provider. A cached magnet comes back already
// "downloaded". Adding isn't idempotent, so 5xx responses aren't retried.
func (c *Client) AddMagnet(ctx context.Context, magnet string) (string, bool, error) {
	var r ocRequest
	if err := c.api(provider.WithoutServerRetries(ctx), "/cloud", url.Values{"url": {magnet}}, &r); err != nil {
		return "", false, err
	}
	if r.RequestID == "" {
		return "", false, errors.New("offcloud add: no requestId")
	}
	return r.RequestID, mapStatus(r.Status) == provider.StatusReady, nil
}

// InstantCheck implements provider.Provider. The docs give the hashes param
// but not the response; third-party clients read {"cachedItems":[hash…]}.
// Offcloud reports whole torrents, not files, so FileIDs stays empty.
func (c *Client) InstantCheck(ctx context.Context, hashes []string) ([]provider.InstantResult, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	form := url.Values{}
	for _, h := range hashes {
		form.Add("hashes[]", strings.ToLower(h))
	}
	var r struct {
		CachedItems []string `json:"cachedItems"`
	}
	if err := c.api(ctx, "/cache", form, &r); err != nil {
		return nil, err
	}
	cached := make(map[string]bool, len(r.CachedItems))
	for _, h := range r.CachedItems {
		cached[strings.ToLower(h)] = true
	}
	out := make([]provider.InstantResult, len(hashes))
	for i, h := range hashes {
		h = strings.ToLower(h)
		out[i] = provider.InstantResult{Hash: h, Cached: cached[h]}
	}
	return out, nil
}

// FileLink implements provider.Provider. The file ID already is the link
// (see Torrent), so there's nothing to unrestrict.
func (c *Client) FileLink(_ context.Context, torrentID, fileID string) (string, time.Time, error) {
	if !strings.HasPrefix(fileID, "https://") {
		return "", time.Time{}, fmt.Errorf("offcloud %s: bad file id", torrentID)
	}
	return fileID, time.Now().Add(linkTTL), nil
}

// Delete implements provider.Provider. Not in the public docs; the route
// is GET /cloud/remove/{id}.
func (c *Client) Delete(ctx context.Context, torrentID string) error {
	return c.api(ctx, "/cloud/remove/"+url.PathEscape(torrentID), nil, nil)
}
