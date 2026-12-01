// Package torbox implements provider.Provider against the TorBox API
// (https://docs.torbox.app/).
package torbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/ratelimit"
)

const (
	defaultBaseURL = "https://api.torbox.app/v1/api"
	defaultRPM     = 280 // documented limit 300/min; stay under it
)

// Client talks to TorBox. It is safe for concurrent use.
type Client struct {
	apiKey  string
	baseURL string
	http    *provider.Client

	// cooldownUntil: TorBox put the account in a download cooldown (its
	// adds are queued, not started) until then; AddMagnet refuses without
	// asking, so playback moves to the next account instead of piling
	// torrents into TorBox's queue.
	mu            sync.Mutex
	cooldownUntil time.Time
}

// unqueuedBackoff is how long adds are skipped after one came back queued
// when /user/me doesn't say when the cooldown ends.
const unqueuedBackoff = time.Hour

func (c *Client) cooldown() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cooldownUntil
}

func (c *Client) setCooldown(t time.Time) {
	c.mu.Lock()
	c.cooldownUntil = t
	c.mu.Unlock()
}

// parseTime reads TorBox's timestamps: RFC 3339, sometimes without a zone
// (UTC).
func parseTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// New builds a TorBox client with an API key from TorBox settings.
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
func (c *Client) Name() provider.Name { return provider.TorBox }

// SetBaseURL overrides the API root (self-hosted proxies, tests).
func (c *Client) SetBaseURL(u string) { c.baseURL = strings.TrimSuffix(u, "/") }

// envelope is the common TorBox response wrapper.
type envelope struct {
	Success bool            `json:"success"`
	Detail  string          `json:"detail,omitempty"`
	Error   string          `json:"error,omitempty"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, form url.Values, out any) error {
	raw := c.baseURL + path
	if len(query) > 0 {
		raw += "?" + query.Encode()
	}
	var req *http.Request
	var err error
	switch method {
	case http.MethodGet:
		req, err = http.NewRequestWithContext(ctx, method, raw, nil)
	default:
		body := strings.NewReader("")
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err = http.NewRequestWithContext(ctx, method, raw, body)
	}
	if err != nil {
		return err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return c.handleResponse(resp, out)
}

// doJSON issues a request with a JSON-encoded body. Some TorBox endpoints
// (e.g. controltorrent) validate the body as JSON and reject a
// form-urlencoded POST with 422 Unprocessable Entity.
func (c *Client) doJSON(ctx context.Context, method, path string, payload, out any) error {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return c.handleResponse(resp, out)
}

func (c *Client) handleResponse(resp *http.Response, out any) error {
	if resp.StatusCode >= 400 {
		return fmt.Errorf("torbox: HTTP %d %s", resp.StatusCode, resp.Status)
	}
	if out == nil {
		return nil
	}
	var env envelope
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&env); err != nil {
		return fmt.Errorf("torbox: decode response: %w", err)
	}
	if !env.Success {
		msg := env.Error
		if msg == "" {
			msg = env.Detail
		}
		return fmt.Errorf("torbox: %s", msg)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("torbox: decode data: %w", err)
	}
	return nil
}

type tbTorrent struct {
	// IDs arrive as JSON numbers; fileID() normalizes them to strings.
	ID        any    `json:"id"`
	Name      string `json:"name"`
	Hash      string `json:"hash"`
	Status    string `json:"download_state"`
	Size      int64  `json:"size"`
	CreatedAt string `json:"created_at"`
	Files     []struct {
		ID   any    `json:"id"`
		Name string `json:"short_name"`
		Size int64  `json:"size"`
	} `json:"files"`
}

func mapStatus(s string) provider.TorrentStatus {
	switch s {
	case "cached", "completed":
		return provider.StatusReady
	case "downloading", "queued", "metaDL", "checking", "resolving":
		return provider.StatusDownloading
	case "uploading", "seeding", "stalled":
		return provider.StatusSeeding
	case "paused", "error", "failed":
		return provider.StatusError
	}
	return provider.StatusUnknown
}

func fileID(v any) string {
	switch t := v.(type) {
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case string:
		return t
	}
	return fmt.Sprintf("%v", v)
}

// AccountInfo implements provider.Provider.
func (c *Client) AccountInfo(ctx context.Context) (provider.Account, error) {
	// Envelope data for /user/me is the user object itself.
	var u struct {
		Email          string `json:"email"`
		PremiumExpires string `json:"premium_expires_at"`
		PlanExpires    string `json:"plan_expires_at"` // older responses
		CooldownUntil  string `json:"cooldown_until"`
	}
	if err := c.do(ctx, http.MethodGet, "/user/me", nil, nil, &u); err != nil {
		return provider.Account{}, err
	}
	acct := provider.Account{Username: u.Email}
	if t, ok := parseTime(u.PremiumExpires); ok {
		acct.PremiumUntil = t
	} else if t, ok := parseTime(u.PlanExpires); ok {
		acct.PremiumUntil = t
	}
	if t, ok := parseTime(u.CooldownUntil); ok {
		c.setCooldown(t)
	} else {
		c.setCooldown(time.Time{})
	}
	return acct, nil
}

// ListCloud implements provider.Provider.
func (c *Client) ListCloud(ctx context.Context) ([]provider.Torrent, error) {
	// bypass_cache=false uses TorBox's own 600s cache to save quota.
	return c.listCloud(ctx, false)
}

// ListCloudFresh implements provider.FreshLister, skipping TorBox's listing
// cache so just-deleted torrents are no longer reported.
func (c *Client) ListCloudFresh(ctx context.Context) ([]provider.Torrent, error) {
	return c.listCloud(ctx, true)
}

func (c *Client) listCloud(ctx context.Context, bypassCache bool) ([]provider.Torrent, error) {
	var list []tbTorrent
	q := url.Values{"bypass_cache": {strconv.FormatBool(bypassCache)}}
	if err := c.do(ctx, http.MethodGet, "/torrents/mylist", q, nil, &list); err != nil {
		return nil, err
	}
	out := make([]provider.Torrent, 0, len(list))
	for _, t := range list {
		out = append(out, t.torrent())
	}
	return out, nil
}

// Torrent implements provider.Provider, skipping TorBox's listing cache.
func (c *Client) Torrent(ctx context.Context, id string) (provider.Torrent, error) {
	q := url.Values{"id": {id}, "bypass_cache": {"true"}}
	var t tbTorrent
	if err := c.do(ctx, http.MethodGet, "/torrents/mylist", q, nil, &t); err != nil {
		return provider.Torrent{}, err
	}
	if fileID(t.ID) != id {
		return provider.Torrent{}, fmt.Errorf("torbox: torrent %s not found", id)
	}
	return t.torrent(), nil
}

func (t tbTorrent) torrent() provider.Torrent {
	pt := provider.Torrent{
		ID:        fileID(t.ID),
		Name:      t.Name,
		Hash:      strings.ToLower(t.Hash),
		Status:    mapStatus(t.Status),
		SizeBytes: t.Size,
	}
	if pt.Status == provider.StatusReady {
		for _, f := range t.Files {
			pt.Files = append(pt.Files, provider.File{
				ID:        fileID(f.ID),
				Path:      f.Name,
				SizeBytes: f.Size,
			})
		}
	}
	if t.CreatedAt != "" {
		if ts, err := time.Parse(time.RFC3339, t.CreatedAt); err == nil {
			pt.AddedAt = ts.UTC()
		}
	}
	return pt
}

// AddMagnet implements provider.Provider. TorBox queues instantly when the
// content is cached. During a download cooldown TorBox only queues the
// torrent (a queued_id, no torrent_id) and won't start it for hours: that
// is a refusal, so the next account serves it, and further adds are
// skipped until the cooldown ends.
func (c *Client) AddMagnet(ctx context.Context, magnet string) (string, bool, error) {
	if until := c.cooldown(); time.Now().Before(until) {
		return "", false, fmt.Errorf("torbox: account in download cooldown until %s", until.Format(time.RFC3339))
	}
	form := url.Values{
		"magnet":    {magnet},
		"seed":      {"3"},
		"as_queued": {"true"},
	}
	var created struct {
		TorrentID any    `json:"torrent_id"`
		QueuedID  any    `json:"queued_id"`
		Name      string `json:"name"`
		Status    string `json:"status"`
	}
	if err := c.do(ctx, http.MethodPost, "/torrents/createtorrent", nil, form, &created); err != nil {
		return "", false, err
	}
	id := fileID(created.TorrentID)
	if (id == "" || id == "<nil>") && created.QueuedID != nil {
		// Ask when the cooldown ends; failing that, back off a while.
		if _, err := c.AccountInfo(ctx); err != nil || !time.Now().Before(c.cooldown()) {
			c.setCooldown(time.Now().Add(unqueuedBackoff))
		}
		return "", false, fmt.Errorf("torbox: torrent only queued (download cooldown until %s); left to the next account",
			c.cooldown().Format(time.RFC3339))
	}
	if id == "" || id == "<nil>" {
		return "", false, fmt.Errorf("torbox: createtorrent returned no torrent id")
	}
	cached := mapStatus(created.Status) == provider.StatusReady
	return id, cached, nil
}

type checkCached struct {
	Hash      string `json:"hash"`
	TorrentID any    `json:"torrent_id"`
	FileIDs   []struct {
		ID any `json:"id"`
	} `json:"files"`
}

// InstantCheck implements provider.Provider. TorBox accepts ~100 hashes per
// call and caches results for an hour.
func (c *Client) InstantCheck(ctx context.Context, hashes []string) ([]provider.InstantResult, error) {
	var out []provider.InstantResult
	const batch = 50
	for start := 0; start < len(hashes); start += batch {
		end := min(start+batch, len(hashes))
		q := url.Values{
			"hash":   {strings.Join(hashes[start:end], ",")},
			"format": {"object"},
		}
		var results []checkCached
		if err := c.do(ctx, http.MethodGet, "/torrents/checkcached", q, nil, &results); err != nil {
			continue // a failed batch must not sink the rest
		}
		for _, r := range results {
			ir := provider.InstantResult{Hash: strings.ToLower(r.Hash), Cached: true}
			for _, f := range r.FileIDs {
				ir.FileIDs = append(ir.FileIDs, fileID(f.ID))
			}
			out = append(out, ir)
		}
	}
	return out, nil
}

// FileLink implements provider.Provider. requestdl returns a stable CDN URL
// that redirects to the current download host.
func (c *Client) FileLink(ctx context.Context, torrentID, fileID string) (string, time.Time, error) {
	q := url.Values{
		"token":      {c.apiKey},
		"torrent_id": {torrentID},
		"file_id":    {fileID},
		"zip_link":   {"false"},
		"user_ip":    {"0.0.0.0"},
	}
	var link string
	if err := c.do(ctx, http.MethodGet, "/torrents/requestdl", q, nil, &link); err != nil {
		return "", time.Time{}, err
	}
	if link == "" {
		return "", time.Time{}, fmt.Errorf("torbox: requestdl returned empty link")
	}
	// requestdl permalinks stay valid; refresh periodically anyway.
	return link, time.Now().Add(12 * time.Hour), nil
}

// Delete implements provider.Provider via the controltorrent endpoint.
// controltorrent validates its body as JSON (torrent_id as a number,
// operation as "delete"/"pause"/"resume"/"reannounce") and 422s on the
// form-urlencoded "action" field (a form body is rejected the same way).
func (c *Client) Delete(ctx context.Context, torrentID string) error {
	id, err := strconv.Atoi(torrentID)
	if err != nil {
		return fmt.Errorf("torbox: invalid torrent id %q: %w", torrentID, err)
	}
	payload := struct {
		TorrentID int    `json:"torrent_id"`
		Operation string `json:"operation"`
	}{TorrentID: id, Operation: "delete"}
	return c.doJSON(ctx, http.MethodPost, "/torrents/controltorrent", payload, nil)
}
