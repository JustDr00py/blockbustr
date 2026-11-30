package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/sysadmin/blockbustr/internal/cache"
	"github.com/sysadmin/blockbustr/internal/events"
	"github.com/sysadmin/blockbustr/internal/jfapi/dto"
	"github.com/sysadmin/blockbustr/internal/media"
	"github.com/sysadmin/blockbustr/internal/provider"
	"github.com/sysadmin/blockbustr/internal/redact"
	"github.com/sysadmin/blockbustr/internal/resolve"
	"github.com/sysadmin/blockbustr/internal/store/pg/db"
	"github.com/sysadmin/blockbustr/internal/stremio"
	"github.com/sysadmin/blockbustr/internal/subtitles"
	"github.com/sysadmin/blockbustr/internal/testutil"
	"github.com/sysadmin/blockbustr/internal/urlsign"
)

// fakeAccount is a debrid account holding one torrent, downloading until
// ready is set; its file links point at cdn.
type fakeAccount struct {
	provider.Provider
	cdn   string
	added atomic.Value
	ready atomic.Bool
}

func (f *fakeAccount) Name() provider.Name { return provider.RealDebrid }

func (f *fakeAccount) AddMagnet(_ context.Context, magnet string) (string, bool, error) {
	f.added.Store(strings.TrimPrefix(magnet, "magnet:?xt=urn:btih:"))
	return "T1", false, nil
}

func (f *fakeAccount) InstantCheck(context.Context, []string) ([]provider.InstantResult, error) {
	return nil, nil
}

func (f *fakeAccount) Torrent(context.Context, string) (provider.Torrent, error) {
	if !f.ready.Load() {
		return provider.Torrent{ID: "T1", Status: provider.StatusDownloading}, nil
	}
	return provider.Torrent{ID: "T1", Status: provider.StatusReady, Files: []provider.File{
		{ID: "1", Path: "info.txt"}, {ID: "2", Path: "sample.mkv", SizeBytes: 1}, {ID: "3", Path: "The.Matrix.1999.2160p.UHD.BluRay.x265.HDR-GRP.mkv", SizeBytes: 9},
	}}, nil
}

func (f *fakeAccount) FileLink(_ context.Context, _, fileID string) (string, time.Time, error) {
	if fileID != "3" {
		return "", time.Time{}, fmt.Errorf("wrong file %s", fileID)
	}
	return f.cdn + "/matrix.mkv", time.Now().Add(time.Hour), nil
}

type fakeStreams struct {
	offers map[string][]stremio.Offer         // by "type/id"
	subs   map[string][]stremio.SubtitleOffer // by "type/id"
	calls  atomic.Int32
	mu     sync.Mutex
	asked  []string // "streams type/id", "subtitles type/id"
}

func (f *fakeStreams) Subtitles(_ context.Context, typ, id string) ([]stremio.SubtitleOffer, error) {
	f.mu.Lock()
	f.asked = append(f.asked, "subtitles "+typ+"/"+id)
	f.mu.Unlock()
	return f.subs[typ+"/"+id], nil
}

func (f *fakeStreams) Collect(_ context.Context, typ, id string) ([]stremio.Offer, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.asked = append(f.asked, "streams "+typ+"/"+id)
	f.mu.Unlock()
	return f.offers[typ+"/"+id], nil
}

func fileIdx(i int) *int { return &i }

type playbackSources struct {
	MediaSources []struct {
		Id, Name, Path, Protocol, Container string
		IsRemote                            bool
		Size                                int64
		SupportsDirectPlay                  bool
		MediaStreams                        []struct {
			Index                                       int
			Type, Language, DeliveryMethod, DeliveryUrl string
			IsExternal                                  bool
		}
	}
	PlaySessionId string
}

// h264Profile is a client that plays H.264 in MKV/MP4 but not HEVC.
const h264Profile = `{"DeviceProfile":{"MaxStreamingBitrate":120000000,
	"DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac,ac3"}],
	"TranscodingProfiles":[{"Type":"Video","Container":"ts","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls"}]}}`

// cappedProfile is h264Profile plus a 1080p height cap (a CodecProfile
// condition, as clients like Findroid send it).
const cappedProfile = `{"DeviceProfile":{
	"DirectPlayProfiles":[{"Type":"Video","Container":"mkv,mp4","VideoCodec":"h264","AudioCodec":"aac,ac3"}],
	"CodecProfiles":[{"Type":"Video","Conditions":[{"Condition":"LessThanEqual","Property":"Height","Value":"1080"}]}]}}`

func TestCatalogStreamsAsMediaSources(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/subs/") {
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:02,000\nWake up, " + strings.TrimPrefix(r.URL.Path, "/subs/") + "\n"))
			return
		}
		w.Header().Set("Content-Type", "video/x-matroska")
		serveVideo(w, "matroska bytes")
	}))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "Torrentio\n4k HDR", Title: "The.Matrix.1999.2160p.UHD.BluRay.x265.HDR-GRP\n👤 99 💾 35.09 GB", InfoHash: "aaaa", FileIdx: fileIdx(2),
			Hints: stremio.StreamHints{Filename: "The.Matrix.1999.2160p.UHD.BluRay.x265.HDR-GRP.mkv"}}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "Torrentio\n720p", Title: "The.Matrix.1999.720p.BluRay.x264-GRP\n💾 1.1 GB", InfoHash: "bbbb"}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "Torrentio\n1080p", Title: "The.Matrix.1999.1080p.BluRay.x264-BAD", InfoHash: "cccc"}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "Torrentio\n1080p", Title: "The.Matrix.1999.HDCAM.x264-CAMGRP", InfoHash: "dddd"}},
		{Addon: "Direct", Stream: stremio.Stream{Name: "Direct 1080p", Title: "The Matrix 1080p x264 💾 1.5 GB", URL: cdn.URL + "/matrix.mkv"}},
	}}, subs: map[string][]stremio.SubtitleOffer{"movie/tt0133093": {
		{Addon: "OpenSubtitles v3", Subtitle: stremio.Subtitle{Lang: "ger", URL: cdn.URL + "/subs/de1"}},
		{Addon: "OpenSubtitles v3", Subtitle: stremio.Subtitle{Lang: "eng", URL: cdn.URL + "/subs/en1"}},
		{Addon: "OpenSubtitles v3", Subtitle: stremio.Subtitle{Lang: "pob", URL: cdn.URL + "/subs/pt1"}},
		{Addon: "OpenSubtitles v3", Subtitle: stremio.Subtitle{Lang: "eng", URL: cdn.URL + "/subs/en2"}},
	}}}
	var rc *cache.Cache
	rd := &fakeAccount{cdn: cdn.URL}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard(),
			Providers: map[provider.Name]provider.Provider{provider.RealDebrid: rd}}
		d.Config.Stremio.Streams.DenyGroups = []string{"bad"}
		d.Config.Stremio.Subtitles.Languages = []string{"en", "pt"}
		d.Subtitles = &subtitles.Store{Dir: t.TempDir()}
		d.StreamSigner = &urlsign.Signer{Key: []byte("test stream key, thirty-two byte"), TTL: time.Hour}
		rc = d.Cache
	})
	sf.syncAll(t)
	moviesID := sf.views(t)["Popular Movies"].Id
	matrix := sf.children(t, moviesID)[0]
	if matrix.Name != "The Matrix" {
		t.Fatalf("first movie: %+v", matrix)
	}
	auth := `MediaBrowser Token="` + captureToken + `"`
	playback := func(body string) playbackSources {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", auth, body)
		if rec.Code != 200 {
			t.Fatalf("PlaybackInfo: %d %s", rec.Code, rec.Body)
		}
		var out playbackSources
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// The top three, ranked for an H.264 client: the direct URL (ready),
	// then 4K HEVC (penalised, still the better picture), then 720p; the
	// 4K's label names a codec the client can't play, so it goes after
	// the 720p, which plays as is. The denied group and the CAM rip are
	// left out.
	got := playback(h264Profile)
	var names []string
	for _, s := range got.MediaSources {
		names = append(names, s.Name)
	}
	want := []string{
		"1080p H.264 • 1.5 GB",
		"720p H.264 • 1.1 GB",
		"2160p HDR HEVC • 35.1 GB",
	}
	if strings.Join(names, " | ") != strings.Join(want, " | ") {
		t.Fatalf("sources:\n %q\nwant\n %q", names, want)
	}
	srcs := got.MediaSources
	if srcs[0].Id != matrix.Id || srcs[1].Id == matrix.Id || srcs[1].Id == srcs[2].Id {
		t.Errorf("ids: item %s, sources %s %s %s", matrix.Id, srcs[0].Id, srcs[1].Id, srcs[2].Id)
	}
	for _, s := range srcs {
		if !s.IsRemote || s.Protocol != "Http" || !strings.Contains(s.Path, "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+s.Id) {
			t.Errorf("source %s: remote %v, %s, path %s", s.Name, s.IsRemote, s.Protocol, s.Path)
		}
		if strings.Contains(s.Path, "magnet:") || strings.Contains(s.Path, cdn.URL) {
			t.Errorf("source %s leaks its target: %s", s.Name, s.Path)
		}
	}
	if srcs[0].Container != "mkv" || srcs[2].Container != "mkv" || srcs[2].Size == 0 {
		t.Errorf("container/size: %q %q %d", srcs[0].Container, srcs[2].Container, srcs[2].Size)
	}

	// Subtitles in the configured languages (en first, then pt from
	// OpenSubtitles' "pob"), as external tracks of every choice, delivered
	// as files.
	for _, src := range srcs {
		var subs []string
		for _, st := range src.MediaStreams {
			if st.Type != "Subtitle" || !st.IsExternal || st.DeliveryMethod != "External" || !strings.Contains(st.DeliveryUrl, "/"+src.Id+"/Subtitles/") {
				t.Errorf("%s: subtitle %+v", src.Name, st)
			}
			subs = append(subs, fmt.Sprintf("%d:%s", st.Index, st.Language))
		}
		if strings.Join(subs, " ") != "100:eng 101:eng 102:por" {
			t.Errorf("%s: subtitles %v", src.Name, subs)
		}
		if !src.SupportsDirectPlay {
			t.Errorf("%s: an undecided source lost direct play", src.Name)
		}
	}

	// Asking again gives the same ids (they're derived from the streams).
	again := playback(h264Profile)
	if again.MediaSources[1].Id != srcs[1].Id {
		t.Errorf("ids changed: %s, then %s", srcs[1].Id, again.MediaSources[1].Id)
	}
	// The item id (the details' placeholder) gets every choice; a choice's
	// own id gets just that one.
	if n := len(playback(`{"MediaSourceId":"` + matrix.Id + `"}`).MediaSources); n != 3 {
		t.Errorf("by item id: %d sources", n)
	}
	one := playback(`{"MediaSourceId":"` + srcs[2].Id + `"}`)
	if len(one.MediaSources) != 1 || one.MediaSources[0].Id != srcs[2].Id {
		t.Errorf("by choice id: %+v", one.MediaSources)
	}

	// Streams: the direct URL plays (by the item id); the torrent is found
	// but can't be resolved before P3.8; unknown ids 404.
	stream := func(ms string) int {
		return call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+ms, "", "").Code
	}
	// Addon links are always proxied (they may carry the addon's
	// credentials), even a plain CDN URL whose scheme matches.
	if rec := call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+matrix.Id, "", ""); rec.Code != 200 || rec.Header().Get("Location") != "" {
		t.Errorf("stream by item id: %d, Location %q; want proxied", rec.Code, rec.Header().Get("Location"))
	}
	// Paths are signed: as given they play; altered, moved to another
	// source or expired they're refused; unsigned ones play (Findroid).
	for _, src := range srcs {
		if !strings.Contains(src.Path, "&Expires=") || !strings.Contains(src.Path, "&Signature=") {
			t.Errorf("%s: unsigned path %s", src.Name, src.Path)
		}
	}
	_, rest, found := strings.Cut(srcs[0].Path, "/Videos/")
	if !found {
		t.Fatalf("path %s", srcs[0].Path)
	}
	signed := "/Videos/" + rest
	if code := call(t, sf.h, "GET", signed, "", "").Code; code != 200 {
		t.Errorf("signed path: %d", code)
	}
	if code := call(t, sf.h, "GET", strings.Replace(signed, "&Signature=", "&Signature=x", 1), "", "").Code; code != 403 {
		t.Errorf("tampered signature: %d", code)
	}
	if code := call(t, sf.h, "GET", strings.Replace(signed, "MediaSourceId="+srcs[0].Id, "MediaSourceId="+srcs[2].Id, 1), "", "").Code; code != 403 {
		t.Errorf("signature moved to another source: %d", code)
	}
	expired := regexp.MustCompile(`Expires=\d+`).ReplaceAllString(signed, "Expires=1000")
	if code := call(t, sf.h, "GET", expired, "", "").Code; code != 403 {
		t.Errorf("expired/altered expiry: %d", code)
	}
	// The torrent goes to the debrid account; while it downloads the
	// stream is 503 with Retry-After, then it plays.
	rec := call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+srcs[2].Id, "", "")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("downloading torrent: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if rd.added.Load() != "aaaa" {
		t.Errorf("added %v, want the stream's hash", rd.added.Load())
	}
	// Its subtitles don't wait for the torrent.
	subURL := srcs[2].MediaStreams[1].DeliveryUrl
	if rec := call(t, sf.h, "GET", subURL, "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Wake up, en2") {
		t.Errorf("subtitle while downloading: %d %q", rec.Code, rec.Body.String())
	}
	if rec := call(t, sf.h, "GET", strings.Replace(subURL, "Stream.srt", "Stream.vtt", 1), "", ""); rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "WEBVTT") {
		t.Errorf("subtitle as WebVTT: %d %q", rec.Code, rec.Body.String())
	}
	rd.ready.Store(true)
	// A debrid link never reaches the client: proxied.
	if rec := call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+srcs[2].Id, "", ""); rec.Code != 200 || rec.Body.String() != "matroska bytes" || rec.Header().Get("Location") != "" {
		t.Errorf("ready torrent: %d %q, Location %q", rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}
	if code := stream(strings.Repeat("0", 31) + "1"); code != 404 {
		t.Errorf("unknown source: %d", code)
	}

	// Details list the remembered choices as versions, without asking the
	// addons again; lists don't either.
	calls := fs.calls.Load()
	var detail struct{ MediaSources []struct{ Id, Name string } }
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	if len(detail.MediaSources) != 3 || detail.MediaSources[0].Name != want[0] || detail.MediaSources[0].Id != matrix.Id {
		t.Errorf("details: %+v", detail.MediaSources)
	}
	var list struct{ Items []struct{ Name string } }
	getJSON(t, sf.h, "/Items?ParentId="+moviesID+"&Fields=MediaSources", &list)
	if fs.calls.Load() != calls {
		t.Error("details or lists asked the addons")
	}

	// Expired choices and pool: a stream request collects again.
	id, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []cache.Key{cache.StreamSetKey(id.UUID().String()), cache.StreamPoolKey(id.UUID().String())} {
		if err := rc.Delete(t.Context(), k); err != nil {
			t.Fatal(err)
		}
	}
	if code := stream(matrix.Id); code != 200 && code != 302 {
		t.Errorf("stream after expiry: %d", code)
	}
	if n := fs.calls.Load() - calls; n != 1 {
		t.Errorf("collections after expiry: %d, want 1", n)
	}
}

// Opening a title's details with no remembered choices collects them in
// the background (TASKS P3.7 follow-up): this answer keeps the placeholder,
// and a later one lists the versions without playing first. A cached
// version ranks first, and lists never collect.
func TestDetailsPrefetchStreamChoices(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIOStreams", Stream: stremio.Stream{Name: "🚀 FHD", Description: "The Matrix (1999)\n⚡Ready (RD)", URL: "https://cdn.example/m.mkv"}},
		{Addon: "AIOStreams", Stream: stremio.Stream{Name: "🚀 4k", Description: "The Matrix (1999)\n[RD download]", URL: "https://cdn.example/m4.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	moviesID := sf.views(t)["Popular Movies"].Id
	matrix := sf.children(t, moviesID)[0]

	// A quick addon: the first details view waits for it and lists them.
	var detail struct{ MediaSources []struct{ Name string } }
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	var names []string
	for _, s := range detail.MediaSources {
		names = append(names, s.Name)
	}
	want := "1080p • cached | 2160p • not cached"
	if strings.Join(names, " | ") != want {
		t.Errorf("versions:\n %q\nwant\n %q", names, want)
	}
	// The set is remembered, so a list collects nothing.
	calls := fs.calls.Load()
	var list struct{ Items []struct{ Name string } }
	getJSON(t, sf.h, "/Items?ParentId="+moviesID+"&Fields=MediaSources", &list)
	if fs.calls.Load() != calls {
		t.Errorf("collections after the set: %d", fs.calls.Load()-calls)
	}
}

// The prefetch lock keeps one collection per title: while one is in flight,
// opening details again doesn't start another.
func TestDetailsPrefetchLockGuarded(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/m.mkv"}},
	}}}
	var rc *cache.Cache
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs; rc = d.Cache })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	id, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}

	lock, ok, err := rc.TryLock(t.Context(), cache.StreamPrefetchKey(id.UUID().String()), time.Minute)
	if err != nil || !ok {
		t.Fatalf("hold the prefetch lock: %v, %v", ok, err)
	}
	var detail struct{ MediaSources []struct{ Name string } }
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	time.Sleep(100 * time.Millisecond)
	if n := fs.calls.Load(); n != 0 {
		t.Fatalf("collected with the lock held: %d", n)
	}
	_ = lock.Unlock(t.Context())
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	for range 200 {
		if fs.calls.Load() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := fs.calls.Load(); n != 1 {
		t.Errorf("collections after unlock: %d, want 1", n)
	}
}

// Clients ask for a title's details twice at once (two connections): both
// answers list the versions. The second answered at once without them,
// and that was the one the app showed until the title was opened again
// (2026-10-11).
func TestDetailsTwiceAtOnceBothListVersions(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/m.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = slowStreams{fs, 300 * time.Millisecond} })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]

	recs := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Go(func() {
			recs[i] = call(t, sf.h, "GET", "/Items/"+matrix.Id, `MediaBrowser Token="`+captureToken+`"`, "")
		})
	}
	wg.Wait()
	for i, rec := range recs {
		var detail struct{ MediaSources []struct{ Name string } }
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || rec.Code != 200 {
			t.Fatalf("details %d: %d %s", i, rec.Code, rec.Body)
		}
		if len(detail.MediaSources) != 1 || !strings.HasPrefix(detail.MediaSources[0].Name, "1080p") {
			t.Errorf("details %d: versions %+v, want the 1080p", i, detail.MediaSources)
		}
	}
	if n := fs.calls.Load(); n != 1 {
		t.Errorf("collections: %d, want 1", n)
	}
}

// versionNames plays the title and returns its offered version labels.
func versionNames(t *testing.T, h http.Handler, item, auth, body string) []string {
	t.Helper()
	rec := call(t, h, "POST", "/Items/"+item+"/PlaybackInfo", auth, body)
	if rec.Code != 200 {
		t.Fatalf("PlaybackInfo: %d %s", rec.Code, rec.Body)
	}
	var out playbackSources
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range out.MediaSources {
		names = append(names, s.Name)
	}
	return names
}

// counted reports how many of names start with label ("2160p", "1080p"…).
func counted(names []string, label string) int {
	n := 0
	for _, s := range names {
		if strings.HasPrefix(s, label+" ") || s == label {
			n++
		}
	}
	return n
}

// The picker reserves uhd_slots for 2160p-and-up and hd_slots for the rest,
// so several cached 4K releases can't crowd 1080p out (the quotas are 3/4
// by default).
func TestCatalogVersionsQuotas(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4b.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4c.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4d.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4e.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f2.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f3.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "720p", URL: "https://cdn.example/s1.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	names := versionNames(t, sf.h, matrix.Id, auth, `{}`)
	if len(names) != 7 || counted(names, "2160p") != 3 || counted(names, "1080p") != 3 || counted(names, "720p") != 1 {
		t.Errorf("versions (%d): %v", len(names), names)
	}
	if names[0] != "2160p" {
		t.Errorf("first version: %q", names[0])
	}
}

// Slots a bucket can't fill spill to the best remaining: one 4K and five
// 1080p releases offer all six, 4K first.
func TestCatalogVersionsSpillToBest(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f2.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f3.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f4.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f5.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	names := versionNames(t, sf.h, matrix.Id, auth, `{}`)
	if len(names) != 6 || counted(names, "2160p") != 1 || counted(names, "1080p") != 5 || names[0] != "2160p" {
		t.Errorf("versions (%d): %v", len(names), names)
	}
}

// A client that caps its height still sees the 4K versions: the set is
// decided by the user's policy cap (here none), and a device's height only
// reorders what it can play (a 4K version transcodes down), never drops it.
func TestCatalogVersionsHeightCapped(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4b.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f2.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	if names := versionNames(t, sf.h, matrix.Id, auth, `{}`); len(names) != 4 || counted(names, "2160p") != 2 {
		t.Errorf("uncapped versions (%d): %v", len(names), names)
	}
	names := versionNames(t, sf.h, matrix.Id, auth, cappedProfile)
	if len(names) != 4 || counted(names, "2160p") != 2 || counted(names, "1080p") != 2 {
		t.Errorf("capped versions (%d): %v", len(names), names)
	}
}

// Every device projects the same offered versions from the shared pool: a
// client's height or codec only reorders and decides transcode-vs-direct, it
// never drops a version (the policy cap decides what exists). The details
// picker and PlaybackInfo agree on the set, and a version picked by id still
// plays after the switches above replaced the set.
func TestVersionsSameAcrossDevices(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4b.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f2.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "720p", URL: "https://cdn.example/s1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "720p", URL: "https://cdn.example/s2.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	type src struct{ Id, Name string }
	playback := func(body string) []src {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", auth, body)
		var out struct{ MediaSources []src }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("PlaybackInfo: %d %v %s", rec.Code, err, rec.Body)
		}
		return out.MediaSources
	}
	// rest is the versions after the first, whose id the item stands for, as a
	// sorted key: the same versions whatever order this device ranks them in.
	rest := func(srcs []src) string {
		var ids []string
		for _, s := range srcs[min(1, len(srcs)):] {
			ids = append(ids, s.Id)
		}
		slices.Sort(ids)
		return strings.Join(ids, ",")
	}
	uncapped, capped := playback(h264Profile), playback(cappedProfile)
	low := playback(strings.Replace(cappedProfile, `"1080"`, `"720"`, 1))
	if len(uncapped) != 6 {
		t.Fatalf("versions (%d): %v", len(uncapped), uncapped)
	}
	if rest(uncapped) != rest(capped) || rest(uncapped) != rest(low) {
		t.Errorf("a device changed the offered set:\n uncapped %v\n 1080 %v\n 720 %v", uncapped, capped, low)
	}
	// The details picker lists the same versions, so one it shows plays.
	var detail struct{ MediaSources []src }
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	if rest(detail.MediaSources) != rest(uncapped) {
		t.Errorf("details picker %v != playback %v", detail.MediaSources, uncapped)
	}
	// A version picked by id plays, though the switches above replaced the set.
	pick := uncapped[3]
	if got := playback(`{"MediaSourceId":"` + pick.Id + `"}`); len(got) != 1 || got[0].Name != pick.Name {
		t.Errorf("picked version %s (%s): %+v", pick.Id, pick.Name, got)
	}
}

// Two users project different versions from one shared pool: the pool is
// collected once (device- and user-neutral), and each request keeps only what
// its policy cap allows. The details picker agrees with playback for each.
func TestPoolProjectsPerUserCaps(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: "https://cdn.example/4b.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/f2.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	admin := `MediaBrowser Token="` + captureToken + `"`
	rec := call(t, sf.h, "POST", "/Users/New", admin, `{"Name":"hd","Password":"pw"}`)
	var u struct{ Id string }
	if json.Unmarshal(rec.Body.Bytes(), &u) != nil || u.Id == "" {
		t.Fatalf("create hd: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, sf.h, "POST", "/Users/"+u.Id+"/Policy", admin, `{"MaxVideoHeight":1080,"EnableMediaPlayback":true}`); rec.Code != 204 {
		t.Fatalf("policy hd: %d %s", rec.Code, rec.Body)
	}
	hd := userClient(t, sf, "hd", "pw")

	if names := versionNames(t, sf.h, matrix.Id, admin, `{}`); len(names) != 4 || counted(names, "2160p") != 2 {
		t.Errorf("uncapped versions (%d): %v", len(names), names)
	}
	hdNames := versionNames(t, sf.h, matrix.Id, hd, `{}`)
	if len(hdNames) != 2 || counted(hdNames, "2160p") != 0 || counted(hdNames, "1080p") != 2 {
		t.Errorf("capped versions (%d): %v", len(hdNames), hdNames)
	}
	// One collection serves both users: the second projection reused the pool.
	if n := fs.calls.Load(); n != 1 {
		t.Errorf("pool collected %d times, want 1", n)
	}
	// The capped user's picker shows no 4K either, so nothing it lists fails.
	drec := call(t, sf.h, "GET", "/Items/"+matrix.Id, hd, "")
	var detail struct{ MediaSources []struct{ Name string } }
	if drec.Code != 200 || json.Unmarshal(drec.Body.Bytes(), &detail) != nil {
		t.Fatalf("hd details: %d %s", drec.Code, drec.Body)
	}
	if len(detail.MediaSources) != 2 {
		t.Errorf("hd picker (%d): %v", len(detail.MediaSources), detail.MediaSources)
	}
	for _, s := range detail.MediaSources {
		if strings.HasPrefix(s.Name, "2160p") {
			t.Errorf("hd picker shows 4K: %v", detail.MediaSources)
		}
	}
}

// A version the projection's slots dropped still plays when a client asks for
// it by id: it's in the shared pool, within the user's caps.
func TestPickedVersionOutsideSlots(t *testing.T) {
	var rc *cache.Cache
	var offers []stremio.Offer
	for i, h := range []string{"2160p", "2160p", "2160p", "1080p", "1080p", "1080p", "720p", "576p"} {
		offers = append(offers, stremio.Offer{Addon: "A", Stream: stremio.Stream{Name: h, URL: fmt.Sprintf("https://cdn.example/%d-%s.mkv", i, h)}})
	}
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": offers}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs; rc = d.Cache })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	// 3 uhd + 4 hd slots (7) from 8 offers: the lowest (576p) is dropped.
	if offered := versionNames(t, sf.h, matrix.Id, auth, `{}`); len(offered) != 7 || counted(offered, "576p") != 0 {
		t.Fatalf("offered (%d): %v", len(offered), offered)
	}
	id, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	var pool streamPool
	if ok, err := rc.GetJSON(t.Context(), cache.StreamPoolKey(id.UUID().String()), &pool); !ok || err != nil {
		t.Fatalf("pool: %v %v", ok, err)
	}
	var want StreamChoice
	for _, r := range pool.Ranked {
		if r.Info.Height == 576 {
			want = streamChoice(id.UUID(), r, 0)
		}
	}
	if want.ID == uuid.Nil {
		t.Fatal("576p not in the pool")
	}
	got := versionNames(t, sf.h, matrix.Id, auth, `{"MediaSourceId":"`+dto.IDFromUUID(want.ID).String()+`"}`)
	if len(got) != 1 || !strings.HasPrefix(got[0], "576p") {
		t.Errorf("picked 576p (%s): %v", want.ID, got)
	}
}

func TestCatalogWithoutStreamsKeepsPlaceholder(t *testing.T) {
	fs := &fakeStreams{}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, h264Profile)
	var out playbackSources
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || len(out.MediaSources) != 1 || out.MediaSources[0].Id != matrix.Id || out.MediaSources[0].Name != "The Matrix" {
		t.Errorf("PlaybackInfo: %d %+v", rec.Code, out.MediaSources)
	}
	if fs.calls.Load() != 1 {
		t.Errorf("collector called %d times", fs.calls.Load())
	}
}

func TestStreamPrefs(t *testing.T) {
	cases := []struct {
		name string
		p    media.DeviceProfile
		max  int64
		want stremio.Prefs
	}{
		{"no profile plays anything", media.DeviceProfile{}, 0, stremio.Prefs{HEVC: true, AV1: true, HDR: true, DV: true}},
		{"h264 only", media.DeviceProfile{MaxStreamingBitrate: 8_000_000, DirectPlayProfiles: []media.DirectPlayProfile{{Type: "Video", VideoCodec: "h264"}, {Type: "Audio"}}},
			0, stremio.Prefs{MaxBitrate: 8_000_000, HDR: true, DV: true}},
		{"any codec", media.DeviceProfile{DirectPlayProfiles: []media.DirectPlayProfile{{Type: "Video", Container: "mkv"}}},
			20_000_000, stremio.Prefs{MaxBitrate: 20_000_000, HEVC: true, AV1: true, HDR: true, DV: true}},
		{"SDR, 1080p wide", media.DeviceProfile{
			DirectPlayProfiles: []media.DirectPlayProfile{{Type: "Video", VideoCodec: "h264,hevc"}},
			CodecProfiles: []media.CodecProfile{{Type: "Video", Codec: "hevc", Conditions: []media.ProfileCondition{
				{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR"},
				{Condition: "LessThanEqual", Property: "Width", Value: "1920"},
			}}},
		}, 0, stremio.Prefs{HEVC: true, MaxHeight: 1080}},
		{"HDR10 and DV, height cap", media.DeviceProfile{
			DirectPlayProfiles: []media.DirectPlayProfile{{Type: "Video", VideoCodec: "hevc,av1"}},
			CodecProfiles: []media.CodecProfile{
				{Type: "Video", Conditions: []media.ProfileCondition{{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|DOVI"}}},
				{Type: "Video", Conditions: []media.ProfileCondition{{Condition: "LessThanEqual", Property: "Height", Value: "2160"}}},
			},
		}, 0, stremio.Prefs{HEVC: true, AV1: true, HDR: true, DV: true, MaxHeight: 2160}},
		{"HDR10, DV only through its HDR10 base", media.DeviceProfile{
			DirectPlayProfiles: []media.DirectPlayProfile{{Type: "Video", VideoCodec: "hevc"}},
			CodecProfiles: []media.CodecProfile{{Type: "Video", Codec: "hevc", Conditions: []media.ProfileCondition{
				{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|HLG|DOVIWithHDR10|DOVIWithHLG"}}}},
		}, 0, stremio.Prefs{HEVC: true, HDR: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := streamPrefs(c.p, c.max)
			if got.HEVC != c.want.HEVC || got.AV1 != c.want.AV1 || got.HDR != c.want.HDR || got.DV != c.want.DV || got.MaxHeight != c.want.MaxHeight || got.MaxBitrate != c.want.MaxBitrate {
				t.Errorf("streamPrefs = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestStreamLabel(t *testing.T) {
	cases := []struct {
		r       stremio.Ranked
		runtime time.Duration
		want    string
	}{
		{stremio.Ranked{Offer: stremio.Offer{Addon: "Torrentio", Stream: stremio.Stream{InfoHash: "a"}},
			Info: stremio.Info{Height: 2160, DV: true, HDR: true, Codec: "hevc", Remux: true, Size: 29 << 30, Cached: true, Debrid: true}}, 0,
			"2160p DV HDR HEVC Remux • 29.0 GB • cached"},
		// The audio, and the bitrate over the title's runtime, else the
		// addon's own duration.
		{stremio.Ranked{Offer: stremio.Offer{Stream: stremio.Stream{InfoHash: "a"}},
			Info: stremio.Info{Height: 2160, DV: true, Codec: "hevc", Audio: "Atmos TrueHD 7.1", Size: 62_500_000_000}}, 152 * time.Minute,
			"2160p DV HEVC • Atmos TrueHD 7.1 • 58.2 GB • ~55 Mbps"},
		{stremio.Ranked{Offer: stremio.Offer{Stream: stremio.Stream{InfoHash: "a"}},
			Info: stremio.Info{Height: 1080, Size: 6_000_000_000, Duration: 100 * time.Minute}}, 0,
			"1080p • 5.6 GB • ~8 Mbps"},
		{stremio.Ranked{Offer: stremio.Offer{Addon: "Torrentio", Stream: stremio.Stream{InfoHash: "a"}}, Info: stremio.Info{Height: 1080, Uncached: true}}, 0,
			"1080p • not cached"},
		{stremio.Ranked{Offer: stremio.Offer{Addon: "Direct", Stream: stremio.Stream{URL: "https://x"}}, Info: stremio.Info{Cached: true}}, 0,
			"Stream"},
	}
	for _, c := range cases {
		if got := streamLabel(c.r, c.runtime); got != c.want {
			t.Errorf("streamLabel = %q, want %q", got, c.want)
		}
	}
}

func TestStremioRef(t *testing.T) {
	item := func(kind, path string) db.Item { return db.Item{SourceKind: kind, Path: &path} }
	for path, want := range map[string]string{
		"stremio:movie:tt0133093":      "movie/tt0133093",
		"stremio:series:tt0944947:1:2": "series/tt0944947:1:2",
		"stremio:movie:":               "",
		"/media/Movies/Matrix.mkv":     "",
	} {
		typ, id, ok := stremioRef(item("stremio", path))
		got := ""
		if ok {
			got = typ + "/" + id
		}
		if got != want {
			t.Errorf("stremioRef(%q) = %q, want %q", path, got, want)
		}
	}
	if _, _, ok := stremioRef(item("file", "stremio:movie:tt1")); ok {
		t.Error("a file item counted as a catalog title")
	}
}

func TestPickSubtitles(t *testing.T) {
	offer := func(lang, url string) stremio.SubtitleOffer {
		return stremio.SubtitleOffer{Addon: "A", Subtitle: stremio.Subtitle{Lang: lang, URL: url}}
	}
	offers := []stremio.SubtitleOffer{
		offer("ger", "de1"), offer("eng", "en1"), offer("en", "en2"), offer("eng", "en1"), // a duplicate URL
		offer("eng", "en3"), offer("eng", "en4"), offer("pob", "pt1"), offer("xx-bogus", "x"), offer("", "y"),
	}
	cases := []struct {
		want []string
		per  int
		got  string
	}{
		{nil, 3, "eng:en1 eng:en2 eng:en3"},
		{[]string{"de", "en"}, 1, "deu:de1 eng:en1"},
		{[]string{"pt"}, 3, "por:pt1"},
		{[]string{"fr"}, 3, ""},
	}
	for _, c := range cases {
		var got []string
		for _, s := range pickSubtitles(offers, c.want, c.per) {
			got = append(got, s.Language+":"+s.URL)
		}
		if strings.Join(got, " ") != c.got {
			t.Errorf("pickSubtitles(%v, %d) = %q, want %q", c.want, c.per, strings.Join(got, " "), c.got)
		}
	}
	var many []stremio.SubtitleOffer
	for i := range 50 {
		many = append(many, offer("eng", fmt.Sprint(i)))
	}
	if n := len(pickSubtitles(many, nil, 10)); n != 10 {
		t.Errorf("per-language cap: %d", n)
	}
}

// A version that fails falls back to the next when the player didn't pick
// one, and isn't offered again; one the player picked fails as itself.
func TestCatalogStreamFallback(t *testing.T) {
	var blockedHits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blocked.mkv" {
			blockedHits.Add(1)
			w.WriteHeader(http.StatusUnavailableForLegalReasons)
			return
		}
		serveVideo(w, "matroska bytes")
	}))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "Torrentio RD", Stream: stremio.Stream{Name: "[RD+] Torrentio\n4k", Title: "Blocked.2160p.mkv", URL: cdn.URL + "/blocked.mkv"}},
		{Addon: "Torrentio RD", Stream: stremio.Stream{Name: "[RD+] Torrentio\n1080p", Title: "Works.1080p.mkv", URL: cdn.URL + "/works.mkv"}},
		{Addon: "Torrentio RD", Stream: stremio.Stream{Name: "[RD download] Torrentio\n4k", Title: "Uncached.2160p.mkv", URL: cdn.URL + "/uncached.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	itemID, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	blocked := dto.IDFromUUID(testChoiceID(itemID.UUID(), fs.offers["movie/tt0133093"][0].Stream)).String()
	auth := `MediaBrowser Token="` + captureToken + `"`
	offered := func() []string {
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", auth, `{}`)
		var out playbackSources
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		var names []string
		for _, s := range out.MediaSources {
			names = append(names, s.Name)
		}
		return names
	}
	stream := func(ms string) *httptest.ResponseRecorder {
		return call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+ms, "", "")
	}

	// [RD+] links rank as cached; the [RD download] one is offered last.
	if names := offered(); len(names) != 3 || !strings.HasPrefix(names[0], "2160p") || !strings.HasSuffix(names[2], "not cached") {
		t.Fatalf("offered %q", names)
	}
	// Picked in a version picker, the blocked one fails as itself.
	if code := stream(blocked).Code; code != http.StatusBadGateway {
		t.Errorf("picked blocked version: %d", code)
	}
	// Remembered as bad: the default (item id) goes straight to the 1080p,
	// and it's no longer offered.
	hits := blockedHits.Load()
	if rec := stream(matrix.Id); rec.Code != 200 || rec.Body.String() != "matroska bytes" {
		t.Errorf("default stream: %d %q", rec.Code, rec.Body.String())
	}
	if blockedHits.Load() != hits {
		t.Error("a version known bad was tried again")
	}
	if names := offered(); len(names) != 2 || strings.HasPrefix(names[0], "2160p") {
		t.Errorf("offered after the failure: %q", names)
	}
}

// Without anything remembered, the default stream tries the versions in
// order and plays the first that works.
func TestCatalogStreamFallsBack(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blocked.mkv" {
			w.WriteHeader(http.StatusUnavailableForLegalReasons)
			return
		}
		serveVideo(w, "matroska bytes")
	}))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "[RD+] 4k", URL: cdn.URL + "/blocked.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "[RD+] 1080p", URL: cdn.URL + "/works.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	if rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec := call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+matrix.Id, "", ""); rec.Code != 200 || rec.Body.String() != "matroska bytes" {
		t.Errorf("default stream: %d %q", rec.Code, rec.Body.String())
	}
}

// Catalogs keyed by TMDB (AIOStreams' "tmdb:603"): addons are asked by the
// IMDb id first (most, and the services behind aggregators, only know
// that), then by the catalog's own id; episodes as "tt…:season:episode".
func TestAddonIDsPreferIMDb(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{
		"movie/tt0133093":      {{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/m.mkv"}}},
		"series/tt0944947:1:1": {{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/e.mkv"}}},
		"movie/tmdb:604":       {{Addon: "A", Stream: stremio.Stream{Name: "720p", URL: "https://cdn.example/r.mkv"}}},
	}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	// Re-key titles the way a TMDB-keyed catalog stores them.
	for _, q := range []string{
		`UPDATE items SET path = 'stremio:movie:tmdb:603' WHERE name = 'The Matrix'`,
		`UPDATE items SET path = 'stremio:movie:tmdb:604', provider_ids = '{}' WHERE name = 'The Matrix Reloaded'`,
		`UPDATE items SET path = 'stremio:series:tmdb:1399:1:1' WHERE type = 'Episode' AND name = 'Winter Is Coming'`,
	} {
		if _, err := testPool.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	movies := map[string]string{}
	for _, it := range sf.children(t, sf.views(t)["Popular Movies"].Id) {
		movies[it.Name] = it.Id
	}
	var episode string
	if err := testPool.QueryRow(t.Context(), `SELECT replace(id::text, '-', '') FROM items WHERE type = 'Episode' AND name = 'Winter Is Coming'`).Scan(&episode); err != nil {
		t.Fatal(err)
	}
	auth := `MediaBrowser Token="` + captureToken + `"`
	play := func(id string) []string {
		t.Helper()
		fs.mu.Lock()
		fs.asked = nil
		fs.mu.Unlock()
		rec := call(t, sf.h, "POST", "/Items/"+id+"/PlaybackInfo", auth, `{}`)
		var out playbackSources
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		var names []string
		for _, s := range out.MediaSources {
			names = append(names, s.Name)
		}
		fs.mu.Lock()
		defer fs.mu.Unlock()
		slices.Sort(fs.asked)
		return append(names, fs.asked...)
	}
	cases := map[string]string{
		// IMDb known: asked by it, which answers; subtitles by it too.
		movies["The Matrix"]: "1080p | streams movie/tt0133093 | subtitles movie/tt0133093",
		// No IMDb id: the catalog's own.
		movies["The Matrix Reloaded"]: "720p | streams movie/tmdb:604 | subtitles movie/tmdb:604",
		// Episode of a series with an IMDb id.
		episode: "1080p | streams series/tt0944947:1:1 | subtitles series/tt0944947:1:1",
	}
	for id, want := range cases {
		if got := strings.Join(play(id), " | "); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

// When the IMDb id finds nothing, the catalog's own id is tried.
func TestAddonIDsFallBackToCatalogID(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{
		"movie/tmdb:603": {{Addon: "A", Stream: stremio.Stream{Name: "2160p", URL: "https://cdn.example/m.mkv"}}},
	}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	if _, err := testPool.Exec(t.Context(), `UPDATE items SET path = 'stremio:movie:tmdb:603' WHERE name = 'The Matrix'`); err != nil {
		t.Fatal(err)
	}
	var id string
	for _, it := range sf.children(t, sf.views(t)["Popular Movies"].Id) {
		if it.Name == "The Matrix" {
			id = it.Id
		}
	}
	rec := call(t, sf.h, "POST", "/Items/"+id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
	var out playbackSources
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.MediaSources) != 1 || out.MediaSources[0].Name != "2160p" {
		t.Errorf("sources: %+v", out.MediaSources)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !slices.Contains(fs.asked, "streams movie/tt0133093") || !slices.Contains(fs.asked, "streams movie/tmdb:603") {
		t.Errorf("asked %v", fs.asked)
	}
}

// multiAudioProber reports a multi-audio release: Italian first (and default),
// English second, plus an embedded subtitle.
type multiAudioProber struct{ calls atomic.Int32 }

func (f *multiAudioProber) Probe(_ context.Context, target string, _ media.Options) (*media.Info, error) {
	f.calls.Add(1)
	return &media.Info{Container: "matroska,webm", Bitrate: 12_000_000, Duration: 2 * time.Hour, Streams: []media.Stream{
		{Index: 0, Type: media.StreamVideo, Codec: "h264", Width: 1920, Height: 1080},
		{Index: 1, Type: media.StreamAudio, Codec: "ac3", Language: "ita", Channels: 6, IsDefault: true},
		{Index: 2, Type: media.StreamAudio, Codec: "ac3", Language: "eng", Channels: 6},
		{Index: 3, Type: media.StreamSubtitle, Codec: "subrip", Language: "eng"},
	}}, nil
}

// Ready addon choices are probed: they carry their real tracks (so clients
// can switch audio) with the preferred language's audio as the default.
// Choices still downloading and torrents aren't probed ahead of play.
func TestChoiceProbes(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "x") }))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ FHD", Description: "iTA-ENG", URL: cdn.URL + "/ready.mkv", Hints: stremio.StreamHints{Filename: "The.Matrix.1999.iTA-ENG.1080p.mkv"}}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "[RD download] 4k", URL: cdn.URL + "/uncached.mkv"}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "720p", InfoHash: "aaaa"}},
	}}}
	pr := &multiAudioProber{}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.ChoiceProber = pr
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
		d.Config.Metadata.Language = "en-US"
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	type source struct {
		Name                    string
		Container               string
		DefaultAudioStreamIndex *int
		MediaStreams            []struct {
			Index          int
			Type, Language string
		}
	}
	playback := func() []source {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
		var out struct{ MediaSources []source }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("PlaybackInfo: %d %v", rec.Code, err)
		}
		return out.MediaSources
	}
	srcs := playback()
	if pr.calls.Load() != 1 {
		t.Errorf("probes = %d, want 1 (only the ready URL)", pr.calls.Load())
	}
	var probed *source
	for i := range srcs {
		if strings.Contains(srcs[i].Name, "1080p") {
			probed = &srcs[i]
		} else if len(srcs[i].MediaStreams) > 0 {
			t.Errorf("unprobed choice %q has streams %v", srcs[i].Name, srcs[i].MediaStreams)
		}
	}
	if probed == nil {
		t.Fatalf("no probed choice among %v", srcs)
	}
	var tracks []string
	for _, st := range probed.MediaStreams {
		tracks = append(tracks, st.Type+":"+st.Language)
	}
	if strings.Join(tracks, " ") != "Video: Audio:ita Audio:eng Subtitle:eng" || probed.Container != "mkv" {
		t.Errorf("tracks %v, container %q", tracks, probed.Container)
	}
	if probed.DefaultAudioStreamIndex == nil || *probed.DefaultAudioStreamIndex != 2 {
		t.Errorf("default audio = %v, want 2 (English)", probed.DefaultAudioStreamIndex)
	}
	// Cached: the next PlaybackInfo doesn't probe again.
	playback()
	if pr.calls.Load() != 1 {
		t.Errorf("probed again: %d", pr.calls.Load())
	}
}

// targetProber probes each URL as given.
type targetProber struct{ byTarget map[string]media.Info }

func (f targetProber) Probe(_ context.Context, target string, _ media.Options) (*media.Info, error) {
	in, ok := f.byTarget[target]
	if !ok {
		return nil, fmt.Errorf("unexpected probe target %s", target)
	}
	return &in, nil
}

// A version that direct-plays is offered before one that needs the
// transcoder: the client takes the first source, so a mid-play quality
// change (a lower MaxStreamingBitrate) switches to the version that fits
// the cap instead of transcoding. Rank works from labels, so the 4K
// (no size hint, nothing to penalise) still ranks first; its probe says
// 60 Mb/s, and the probe is what the offered order listens to.
func TestPlaybackInfoPrefersDirectPlaySource(t *testing.T) {
	// The CDN answers with the path asked for, so a stream shows which version it got.
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveVideo(w, r.URL.Path) }))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "4k", Title: "The.Matrix.1999.2160p.BluRay.x264-GRP", URL: cdn.URL + "/uhd.mkv"}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "720p", Title: "The.Matrix.1999.720p.BluRay.x264-GRP\n💾 2 GB", URL: cdn.URL + "/sd.mkv"}},
	}}}
	video := func(height int) []media.Stream {
		return []media.Stream{
			{Index: 0, Type: media.StreamVideo, Codec: "h264", Height: height},
			{Index: 1, Type: media.StreamAudio, Codec: "ac3", Channels: 6},
		}
	}
	pr := targetProber{byTarget: map[string]media.Info{
		cdn.URL + "/uhd.mkv": {Container: "matroska,webm", Bitrate: 60_000_000, Streams: video(2160)},
		cdn.URL + "/sd.mkv":  {Container: "matroska,webm", Bitrate: 3_000_000, Streams: video(720)},
	}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.ChoiceProber = pr
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	type source struct {
		Id, Name, Path     string
		SupportsDirectPlay bool
	}
	var playSession string
	playback := func(body string) []source {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, body)
		var out struct {
			MediaSources  []source
			PlaySessionId string
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("PlaybackInfo: %d %v", rec.Code, err)
		}
		playSession = out.PlaySessionId
		return out.MediaSources
	}

	// Uncapped: the 4K direct-plays and keeps its ranked place.
	if got := playback(h264Profile); got[0].Name != "2160p H.264" || !got[0].SupportsDirectPlay {
		t.Errorf("uncapped first = %+v", got[0])
	}
	// Capped at 8 Mb/s: the 4K is transcode-only, so the 720p that fits
	// is offered first and direct-plays.
	capped := strings.Replace(h264Profile, "120000000", "8000000", 1)
	got := playback(capped)
	if len(got) != 2 {
		t.Fatalf("sources = %+v", got)
	}
	if got[0].Name != "720p H.264 • 2.0 GB" || !got[0].SupportsDirectPlay {
		t.Errorf("capped first = %+v", got[0])
	}
	if got[1].SupportsDirectPlay {
		t.Errorf("4k over the cap still direct-plays: %+v", got[1])
	}
	// The default (the item id) is that first version, here and when the
	// client streams it: Streamyfin asks for the item id, not a version.
	if !sameID(got[0].Id, matrix.Id) || sameID(got[1].Id, matrix.Id) {
		t.Errorf("item id on %q, want the first offered (%q)", got[0].Id, got[0].Name)
	}
	rec := call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&mediaSourceId="+matrix.Id+"&PlaySessionId="+playSession, "", "")
	if rec.Code != 200 || rec.Body.String() != "/sd.mkv" {
		t.Errorf("default stream of the session = %d %q, want the 720p (/sd.mkv)", rec.Code, rec.Body)
	}
	// The Roku opens Path as is, adding no PlaySessionId: Path carries it.
	u, err := url.Parse(got[0].Path)
	if err != nil || u.Query().Get("PlaySessionId") != playSession {
		t.Fatalf("Path %q lacks the play session %q", got[0].Path, playSession)
	}
	rec = call(t, sf.h, "GET", u.RequestURI(), "", "")
	if rec.Code != 200 || rec.Body.String() != "/sd.mkv" {
		t.Errorf("default version's Path = %d %q, want the 720p (/sd.mkv)", rec.Code, rec.Body)
	}
}

// slowStreams answers after delay.
type slowStreams struct {
	*fakeStreams
	delay time.Duration
}

func (s slowStreams) Collect(ctx context.Context, typ, id string) ([]stremio.Offer, error) {
	time.Sleep(s.delay)
	return s.fakeStreams.Collect(ctx, typ, id)
}

// An addon slower than detailsCap: the first view keeps the placeholder,
// and clients are told (ItemsUpdated) once the versions are in.
func TestDetailsSlowCollectionAnnounced(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "Slow", Stream: stremio.Stream{Name: "1080p", URL: "https://cdn.example/m.mkv"}},
	}}}
	var bus *events.Bus
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = slowStreams{fs, detailsCap + time.Second}
		bus = &events.Bus{Cache: d.Cache}
		d.Events = bus
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	id, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := bus.Subscribe(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var detail struct{ MediaSources []struct{ Name string } }
	getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
	if took := time.Since(start); len(detail.MediaSources) != 1 || took < detailsCap || took > detailsCap+time.Second {
		t.Fatalf("first view: %+v after %s (want the placeholder after ~%s)", detail.MediaSources, took, detailsCap)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-evs:
			if e.Kind == events.LibraryChanged && len(e.Updated) == 1 && e.Updated[0] == id.UUID() {
				getJSON(t, sf.h, "/Items/"+matrix.Id, &detail)
				if len(detail.MediaSources) != 1 || detail.MediaSources[0].Name != "1080p" {
					t.Errorf("after the event: %+v", detail.MediaSources)
				}
				return
			}
		case <-deadline:
			t.Fatal("no ItemsUpdated after the versions came in")
		}
	}
}

// slowProber takes a while, like a probe through an addon's proxy.
type slowProber struct{ multiAudioProber }

func (p *slowProber) Probe(ctx context.Context, target string, o media.Options) (*media.Info, error) {
	time.Sleep(2 * time.Second)
	return p.multiAudioProber.Probe(ctx, target, o)
}

// Background collections release their slot once the versions are picked:
// slow probes running afterwards don't stop the next titles opened from
// collecting (they once held both slots, so a third title got none).
func TestDetailsCollectWhileProbing(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "x") }))
	t.Cleanup(cdn.Close)
	offers := map[string][]stremio.Offer{}
	for _, id := range []string{"tt0133093", "tt0234215", "tt10838180"} {
		offers["movie/"+id] = []stremio.Offer{{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 1080p", URL: cdn.URL + "/" + id + ".mkv"}}}
	}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = &fakeStreams{offers: offers}
		d.ChoiceProber = &slowProber{}
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	movies := sf.children(t, sf.views(t)["Popular Movies"].Id)
	if len(movies) != 3 {
		t.Fatalf("movies: %d", len(movies))
	}
	for _, m := range movies {
		var detail struct{ MediaSources []struct{ Name string } }
		getJSON(t, sf.h, "/Items/"+m.Id, &detail)
		if len(detail.MediaSources) != 1 || detail.MediaSources[0].Name == m.Name {
			t.Errorf("%s: first view %+v, want its version", m.Name, detail.MediaSources)
		}
	}
}

// The stream and HLS endpoints give a remembered (earlier) choice its
// probed tracks too, not only the latest pick's: without them a transcode
// didn't know the source codec and decoded HEVC on the CPU instead of the
// GPU (2026-10-07, a 1080p HEVC "Earlier" version at 450% CPU).
func TestPlaySourcesUseEarlierChoiceProbes(t *testing.T) {
	_, d := newIntegrationServer(t)
	c := d.Cache
	a := &api{Deps: d}
	path := "stremio:movie:tt0295297"
	it := insertCatalogMovie(t, path)
	latest := StreamChoice{ID: uuid.New(), Name: "1080p", Target: "https://cdn/latest.mkv", Ready: true}
	earlier := StreamChoice{ID: uuid.New(), Name: "1080p HEVC", Target: "https://cdn/earlier.mkv", Ready: true}
	set := streamSet{Choices: []StreamChoice{latest}, Earlier: []StreamChoice{earlier}}
	if err := c.SetJSON(t.Context(), cache.StreamSetKey(it.ID.String()), set, time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []StreamChoice{latest, earlier} {
		p := choiceProbe{Container: "mkv", Streams: []db.MediaStream{{Idx: 0, Type: "Video", Codec: ptr("hevc")}}}
		saveChoiceProbe(t, d.Queries, it.ID, ch.ID, p)
	}
	b := &itemBatch{sources: map[uuid.UUID][]db.MediaSource{}, streams: map[uuid.UUID][]db.MediaStream{}}
	if err := a.addStreamChoices(t.Context(), b, it, false, stremio.Prefs{}); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []StreamChoice{latest, earlier} {
		st := b.streams[ch.ID]
		if len(st) == 0 || st[0].Type != "Video" || deref(st[0].Codec) != "hevc" {
			t.Errorf("%s: streams %v, want its probed video track", ch.Name, st)
		}
	}
}

// With stremio.redirect_hosts, an addon link on a stream proxy the admin
// runs is redirected to, so its bytes skip blockbustr; a link blockbustr
// resolved through a debrid account still isn't.
func TestCatalogStreamRedirectHosts(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-matroska")
		serveVideo(w, "matroska bytes")
	}))
	t.Cleanup(proxy.Close)
	proxied := proxy.URL + "/proxy/stream?d=https%3A%2F%2Fcdn.example%2Fm.mkv&api_password=pw"
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIOStreams", Stream: stremio.Stream{Name: "1080p", Title: "The Matrix 1080p x264 💾 1.5 GB", URL: proxied}},
		{Addon: "Torrentio", Stream: stremio.Stream{Name: "Torrentio\n720p", Title: "The.Matrix.1999.720p.BluRay.x264-GRP\n💾 1.1 GB", InfoHash: "bbbb"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard(),
			Providers: map[provider.Name]provider.Provider{provider.RealDebrid: &fakeAccount{cdn: proxy.URL}}}
		d.Config.Stremio.RedirectHosts = []string{"127.0.0.1"}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
	var got playbackSources
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != 200 || err != nil || len(got.MediaSources) != 2 {
		t.Fatalf("PlaybackInfo: %d %v %s", rec.Code, err, rec.Body)
	}
	for _, src := range got.MediaSources {
		if strings.Contains(src.Path, "api_password") {
			t.Errorf("%s: PlaybackInfo leaks the proxy link: %s", src.Name, src.Path)
		}
	}
	stream := func(ms string) *httptest.ResponseRecorder {
		return call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+ms, "", "")
	}
	for _, src := range got.MediaSources {
		rec := stream(src.Id)
		switch src.Name {
		case "1080p H.264 • 1.5 GB":
			if rec.Code != 302 || rec.Header().Get("Location") != proxied {
				t.Errorf("proxy link: %d, Location %q; want a redirect to it", rec.Code, rec.Header().Get("Location"))
			}
		default: // the torrent, resolved through the debrid account (still downloading there: 503)
			if rec.Code == 302 || rec.Header().Get("Location") != "" {
				t.Errorf("%s: %d, Location %q; a debrid link must not be redirected to", src.Name, rec.Code, rec.Header().Get("Location"))
			}
		}
	}
}

// A user's MaxVideoHeight caps the addon versions they're offered, listed
// and able to play, whichever device asks, even while another user's pick
// keeps the 4K among the remembered versions; clearing it brings 4K back.
func TestCatalogVersionsUserCapped(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "bytes") }))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "A", Stream: stremio.Stream{Name: "4k", URL: cdn.URL + "/4a.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: cdn.URL + "/f1.mkv"}},
		{Addon: "A", Stream: stremio.Stream{Name: "1080p", URL: cdn.URL + "/f2.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	itemID, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	uhd := dto.IDFromUUID(testChoiceID(itemID.UUID(), fs.offers["movie/tt0133093"][0].Stream)).String()
	admin := `MediaBrowser Token="` + captureToken + `"`
	rec := call(t, sf.h, "POST", "/Users/New", admin, `{"Name":"guest","Password":"pw"}`)
	var guest struct{ Id string }
	if json.Unmarshal(rec.Body.Bytes(), &guest) != nil || guest.Id == "" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	setPolicy := func(body string) {
		t.Helper()
		if rec := call(t, sf.h, "POST", "/Users/"+guest.Id+"/Policy", admin, body); rec.Code != 204 {
			t.Fatalf("policy: %d %s", rec.Code, rec.Body)
		}
	}
	setPolicy(`{"MaxVideoHeight":1080,"EnableMediaPlayback":true}`)
	auth := userClient(t, sf, "guest", "pw")
	var u struct{ Policy struct{ MaxVideoHeight int } }
	if rec := call(t, sf.h, "GET", "/Users/"+guest.Id, admin, ""); json.Unmarshal(rec.Body.Bytes(), &u) != nil || u.Policy.MaxVideoHeight != 1080 {
		t.Errorf("stored cap reads back as %d: %s", u.Policy.MaxVideoHeight, rec.Body)
	}

	// The admin's pick remembers the 4K; the guest's leaves it among the
	// earlier versions, where it stays hidden from them.
	if names := versionNames(t, sf.h, matrix.Id, admin, `{}`); counted(names, "2160p") != 1 {
		t.Fatalf("admin's versions: %v", names)
	}
	rec = call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", auth, `{}`)
	var pb playbackSources
	if json.Unmarshal(rec.Body.Bytes(), &pb) != nil || len(pb.MediaSources) != 2 {
		t.Fatalf("guest's PlaybackInfo: %d %s", rec.Code, rec.Body)
	}
	for _, s := range pb.MediaSources {
		if strings.HasPrefix(s.Name, "2160p") {
			t.Errorf("guest offered %q", s.Name)
		}
	}
	var details struct{ MediaSources []struct{ Id, Name string } }
	if rec := call(t, sf.h, "GET", "/Items/"+matrix.Id, auth, ""); json.Unmarshal(rec.Body.Bytes(), &details) != nil || len(details.MediaSources) != 2 {
		t.Errorf("guest's details: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, sf.h, "GET", "/Items/"+matrix.Id+"/Download?mediaSourceId="+uhd, auth, ""); rec.Code != 404 {
		t.Errorf("guest's 4K download: %d", rec.Code)
	}
	stream := func(ps string) int {
		return call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&MediaSourceId="+uhd+"&PlaySessionId="+ps, "", "").Code
	}
	if code := stream(pb.PlaySessionId); code != 404 {
		t.Errorf("4K stream in the guest's play session: %d", code)
	}
	// The admin isn't capped.
	rec = call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", admin, `{}`)
	var apb playbackSources
	_ = json.Unmarshal(rec.Body.Bytes(), &apb)
	if code := stream(apb.PlaySessionId); code != 200 {
		t.Errorf("4K stream in the admin's play session: %d", code)
	}
	if names := versionNames(t, sf.h, matrix.Id, auth, `{"MediaSourceId":"`+uhd+`"}`); counted(names, "2160p") != 0 {
		t.Errorf("4K offered to the guest asking for it: %v", names)
	}

	setPolicy(`{"MaxVideoHeight":0,"EnableMediaPlayback":true}`)
	if names := versionNames(t, sf.h, matrix.Id, auth, `{}`); counted(names, "2160p") != 1 {
		t.Errorf("guest's versions with the cap cleared: %v", names)
	}
}

// stremio.streams.probe_versions bounds the versions probed ahead of play,
// best first; a version the client picks is probed when it's asked for.
func TestChoiceProbesLimited(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "x") }))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 4k", URL: cdn.URL + "/a.mkv"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 1080p", URL: cdn.URL + "/b.mkv"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 720p", URL: cdn.URL + "/c.mkv"}},
	}}}
	pr := &multiAudioProber{}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.ChoiceProber = pr
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
		d.Config.Stremio.Streams.ProbeVersions = 1
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	itemID, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	auth := `MediaBrowser Token="` + captureToken + `"`
	if names := versionNames(t, sf.h, matrix.Id, auth, `{}`); len(names) != 3 {
		t.Fatalf("versions: %v", names)
	}
	if n := pr.calls.Load(); n != 1 {
		t.Errorf("probes = %d, want 1 (probe_versions)", n)
	}
	sd := dto.IDFromUUID(testChoiceID(itemID.UUID(), fs.offers["movie/tt0133093"][2].Stream)).String()
	versionNames(t, sf.h, matrix.Id, auth, `{"MediaSourceId":"`+sd+`"}`)
	if n := pr.calls.Load(); n != 2 {
		t.Errorf("probes after picking the 720p = %d, want 2", n)
	}
}

// A version a client picked is offered even after the addon's fresh
// collection drops it (a burst of PlaybackInfo re-collects the title): the
// remembered set still has it, and picking it pins it across the next picks.
func TestPickedVersionFromRememberedSet(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "x") }))
	t.Cleanup(cdn.Close)
	keep := stremio.Stream{Name: "2160p", URL: cdn.URL + "/keep.mkv"}
	other := stremio.Stream{Name: "1080p", URL: cdn.URL + "/other.mkv"}
	// The addon's fresh collection offers only the 1080p: keep was a version
	// an earlier pick remembered.
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {{Addon: "A", Stream: other}}}}
	var dep *Deps
	sf := newSyncFixture(t, func(d *Deps) {
		dep = d
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	itemID, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	key := cache.StreamSetKey(itemID.UUID().String())
	choice := func(s stremio.Stream) StreamChoice {
		return streamChoice(itemID.UUID(), stremio.Ranked{Offer: stremio.Offer{Stream: s}, Info: stremio.Parse(s)}, 0)
	}
	keepChoice, otherChoice := choice(keep), choice(other)
	// As an earlier pick left it: the remembered set has keep a generation
	// back, the latest pick only the 1080p.
	if err := dep.Cache.SetJSON(t.Context(), key, streamSet{Choices: []StreamChoice{otherChoice}, Earlier: []StreamChoice{keepChoice}}, cache.StreamSetTTL); err != nil {
		t.Fatal(err)
	}
	auth := `MediaBrowser Token="` + captureToken + `"`
	keepID := dto.IDFromUUID(keepChoice.ID).String()

	// Picked: offered though the fresh collection dropped it.
	if names := versionNames(t, sf.h, matrix.Id, auth, `{"MediaSourceId":"`+keepID+`"}`); counted(names, "2160p") != 1 {
		t.Fatalf("picked version from the remembered set: %v", names)
	}
	// A default play re-picks (the 1080p only); keep survives as a pin.
	versionNames(t, sf.h, matrix.Id, auth, `{}`)
	var set streamSet
	if ok, err := dep.Cache.GetJSON(t.Context(), key, &set); err != nil || !ok {
		t.Fatalf("stream set: %v %v", ok, err)
	}
	if hasChoice(set.Choices, keepChoice.ID) {
		t.Error("keep is in the latest pick, not only pinned")
	}
	if !hasChoice(set.Pinned, keepChoice.ID) {
		t.Errorf("picked version not pinned across the re-pick: %+v", set)
	}
	// Still offered when picked again.
	if names := versionNames(t, sf.h, matrix.Id, auth, `{"MediaSourceId":"`+keepID+`"}`); counted(names, "2160p") != 1 {
		t.Errorf("pinned version no longer offered: %v", names)
	}
}

func TestEstimateBitrate(t *testing.T) {
	const gib = 1 << 30
	hour := int64(3600 * 10_000_000)
	for _, tc := range []struct {
		name          string
		size, runtime int64
		want          int32
	}{
		{"1.5 GB over 94 min", 3 * gib / 2, 94 * 60 * 10_000_000, 2_283_000},
		{"no size", 0, hour, 0},
		{"no runtime", gib, 0, 0},
		// size*8*10_000_000 overflowed int64 from ~115 GB and came out negative.
		{"2 TB episode is clamped, not negative", 2000 * gib, hour, 1<<31 - 1},
		{"324 GB episode is 773 Mbps, positive", 324 * gib, hour, 773_094_113},
	} {
		got := estimateBitrate(tc.size, tc.runtime)
		if tc.want == 2_283_000 {
			if got < tc.want-20_000 || got > tc.want+20_000 {
				t.Errorf("%s = %d, want about %d", tc.name, got, tc.want)
			}
			continue
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Moonfin asks for a version picked from the list as an item of its own
// (stock Jellyfin's alternate versions are items): its id answers with the
// title, and PlaybackInfo on it plays that version.
func TestVersionIDAsItem(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { serveVideo(w, "bytes") }))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIOStreams", Stream: stremio.Stream{Name: "1080p", Title: "The Matrix 1080p x264 💾 1.5 GB", URL: cdn.URL + "/a.mkv"}},
		{Addon: "AIOStreams", Stream: stremio.Stream{Name: "720p", Title: "The Matrix 720p x264 💾 900 MB", URL: cdn.URL + "/b.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	auth := `MediaBrowser Token="` + captureToken + `"`
	rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", auth, `{}`)
	var all playbackSources
	if err := json.Unmarshal(rec.Body.Bytes(), &all); rec.Code != 200 || err != nil || len(all.MediaSources) != 2 {
		t.Fatalf("PlaybackInfo: %d %v %s", rec.Code, err, rec.Body)
	}
	version := all.MediaSources[1].Id
	if version == matrix.Id {
		t.Fatalf("second version has the item's id %s", version)
	}

	rec = call(t, sf.h, "GET", "/Items/"+version, auth, "")
	var item struct{ Id string }
	if err := json.Unmarshal(rec.Body.Bytes(), &item); rec.Code != 200 || err != nil || item.Id != matrix.Id {
		t.Fatalf("GET /Items/{version}: %d %v %s; want the title %s", rec.Code, err, rec.Body, matrix.Id)
	}

	rec = call(t, sf.h, "POST", "/Items/"+version+"/PlaybackInfo", auth, `{}`)
	var got playbackSources
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != 200 || err != nil {
		t.Fatalf("PlaybackInfo on the version: %d %v %s", rec.Code, err, rec.Body)
	}
	if len(got.MediaSources) != 1 || got.MediaSources[0].Id != version {
		t.Errorf("PlaybackInfo on the version offered %+v; want just %s", got.MediaSources, version)
	}

	if rec := call(t, sf.h, "GET", "/Items/"+strings.ReplaceAll(uuid.NewString(), "-", ""), auth, ""); rec.Code != 404 {
		t.Errorf("GET /Items/{unknown}: %d, want 404", rec.Code)
	}
}

// serveVideo answers like a debrid CDN serving a video (the bytes stand in
// for it): untyped, a few bytes would be sniffed as text and refused.
func serveVideo(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "video/x-matroska")
	_, _ = w.Write([]byte(body))
}

// garbageProber finds no media in links whose path says garbage, as ffprobe
// does in a web page or text file; the rest are a plain video.
type garbageProber struct {
	mu    sync.Mutex
	calls map[string]int
}

func (f *garbageProber) Probe(_ context.Context, target string, _ media.Options) (*media.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, _ := url.Parse(target)
	f.calls[u.Path]++
	if strings.Contains(target, "garbage") {
		return nil, fmt.Errorf("ffprobe: exit status 1: %s: Invalid data found when processing input", target)
	}
	return &media.Info{Container: "matroska,webm", Streams: []media.Stream{{Index: 0, Type: media.StreamVideo, Codec: "h264"}}}, nil
}

func (f *garbageProber) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

// A choice whose link serves no video (production: TorBox served
// "Downloaded from TPB.txt", 54 bytes of text/plain, probed three times in
// 15 s) is marked bad: not offered again, nor probed again. One ffprobe
// can't read is probed once more on a fresh link first.
func TestChoiceServingNoVideo(t *testing.T) {
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/txt") {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Range", "bytes 0-0/54")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("D"))
			return
		}
		serveVideo(w, "x")
	}))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 2160p", URL: cdn.URL + "/txt/Downloaded from TPB.txt?token=SECRET"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 1080p", URL: cdn.URL + "/garbage.mkv"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 720p", URL: cdn.URL + "/good.mkv"}},
	}}}
	pr := &garbageProber{calls: map[string]int{}}
	var logs bytes.Buffer
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.ChoiceProber = pr
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
		d.Log = slog.New(redact.Handler(slog.NewTextHandler(&logs, nil)))
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	playback := func() []string {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
		var out struct{ MediaSources []struct{ Name string } }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 {
			t.Fatalf("PlaybackInfo: %d %v", rec.Code, err)
		}
		var names []string
		for _, s := range out.MediaSources {
			names = append(names, s.Name)
		}
		return names
	}
	playback()
	// The probes PlaybackInfo started may outlive its wait.
	for deadline := time.Now().Add(5 * time.Second); pr.total() < 3 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	pr.mu.Lock()
	calls := maps.Clone(pr.calls)
	pr.mu.Unlock()
	if calls["/txt/Downloaded from TPB.txt"] != 0 || calls["/garbage.mkv"] != 2 || calls["/good.mkv"] != 1 {
		t.Errorf("probes = %v, want the text file none (refused at resolve), the garbage twice (a fresh link), the good once", calls)
	}
	names := playback()
	if len(names) != 1 || !strings.Contains(names[0], "720p") {
		t.Errorf("offered after the probes: %q, want only the 720p", names)
	}
	before := pr.total()
	playback()
	if pr.total() != before {
		t.Errorf("probed again: %d → %d", before, pr.total())
	}
	if strings.Contains(logs.String(), "SECRET") {
		t.Errorf("token logged:\n%s", logs.String())
	}
}

// A link that turns out to serve no video at play time (it changed since it
// was resolved) isn't passed on: the client gets a 502, and the choice
// isn't offered again.
func TestStreamServingNoVideo(t *testing.T) {
	var text atomic.Bool
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if text.Load() {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>gone</html>"))
			return
		}
		serveVideo(w, "x")
	}))
	t.Cleanup(cdn.Close)
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 1080p", URL: cdn.URL + "/a.mkv"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "⚡ 720p", URL: cdn.URL + "/b.mkv"}},
	}}}
	sf := newSyncFixture(t, func(d *Deps) {
		d.Streams = fs
		d.Resolver = &resolve.Resolver{Cache: d.Cache, Log: testutil.Discard()}
	})
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
	var out struct{ MediaSources []struct{ Id, Name string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.MediaSources) != 2 {
		t.Fatalf("PlaybackInfo: %d %s", rec.Code, rec.Body)
	}
	first := out.MediaSources[0]
	stream := func() int {
		return call(t, sf.h, "GET", "/Videos/"+matrix.Id+"/stream?static=true&mediaSourceId="+first.Id, `MediaBrowser Token="`+captureToken+`"`, "").Code
	}
	if code := stream(); code != 200 {
		t.Fatalf("stream while it's a video: %d", code)
	}
	text.Store(true)
	if code := stream(); code != http.StatusBadGateway {
		t.Errorf("stream of a web page: %d, want 502", code)
	}
	rec = call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo", `MediaBrowser Token="`+captureToken+`"`, `{}`)
	if strings.Contains(rec.Body.String(), first.Name) {
		t.Errorf("%q still offered: %s", first.Name, rec.Body)
	}
}

func TestShortStreamLabel(t *testing.T) {
	for _, c := range []struct{ full, short, audio string }{
		{"2160p DV HEVC Remux • Atmos TrueHD 7.1 • 60.3 GB • ~26 Mbps • cached", "2160p DV Remux • 60 GB", "Atmos TrueHD 7.1"},
		{"2160p DV HDR HEVC • DD+ 5.1 • 12.4 GB • ~9 Mbps", "2160p DV HDR • 12 GB", "DD+ 5.1"},
		{"1080p HEVC • 1.5 GB • cached", "1080p • 1.5 GB", ""},
		{"720p H.264 • AAC 2.0 • 0.9 GB • ~2 Mbps • not cached", "720p • 0.9 GB • not cached", "AAC 2.0"},
		{"1080p • 9.9 GB", "1080p • 9.9 GB", ""},
		{"1080p • 10.0 GB", "1080p • 10 GB", ""},
		{"Stream • 3.2 GB • cached", "Stream • 3.2 GB", ""},
		{"HEVC • 2.0 GB", "Stream • 2.0 GB", ""},
		{"2160p Remux • cached", "2160p Remux", ""},
	} {
		short, audio, ok := shortStreamLabel(c.full)
		if !ok || short != c.short || audio != c.audio {
			t.Errorf("shortStreamLabel(%q) = %q, %q, %v; want %q, %q", c.full, short, audio, ok, c.short, c.audio)
		}
	}
	// Names streamLabel didn't make (a title's placeholder, a file) as is.
	for _, name := range []string{"Step Brothers", "The.Movie.2008.1080p.mkv", "1917", "1080p HEVC • Torrentio • 2.0 GB • x"} {
		if short, _, ok := shortStreamLabel(name); ok || short != name {
			t.Errorf("shortStreamLabel(%q) = %q, %v; want it unchanged", name, short, ok)
		}
	}
}

// Versions that shorten alike get their audio back; the rest don't.
func TestShortStreamLabelsTellApart(t *testing.T) {
	got := shortStreamLabels([]string{
		"2160p HEVC Remux • Atmos TrueHD 7.1 • 60.3 GB • ~40 Mbps • cached",
		"2160p HEVC Remux • DTS-HD MA 5.1 • 59.8 GB • ~39 Mbps • cached",
		"1080p HEVC • DD+ 5.1 • 1.5 GB • cached",
		"Step Brothers",
	})
	want := []string{"2160p Remux • 60 GB • Atmos TrueHD 7.1", "2160p Remux • 60 GB • DTS-HD MA 5.1", "1080p • 1.5 GB", "Step Brothers"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("got\n %q\nwant\n %q", got, want)
	}
}

// VidHub (compat.short_label_clients) gets short version names; other
// clients the full ones. Ids are the same, and the stored names stay full
// for labelVideo.
func TestPlaybackInfoShortLabels(t *testing.T) {
	fs := &fakeStreams{offers: map[string][]stremio.Offer{"movie/tt0133093": {
		{Addon: "AIO", Stream: stremio.Stream{Name: "AIO 4k", Title: "The.Matrix.1999.2160p.UHD.BluRay.REMUX.DV.HEVC.TrueHD.7.1.Atmos 💾 60.3 GB", URL: "https://cdn.example/a.mkv"}},
		{Addon: "AIO", Stream: stremio.Stream{Name: "AIO 1080p", Title: "The.Matrix.1999.1080p.BluRay.x265.HEVC.DDP5.1 💾 1.5 GB", URL: "https://cdn.example/b.mkv"}},
	}}}
	var rc *cache.Cache
	sf := newSyncFixture(t, func(d *Deps) { d.Streams = fs; rc = d.Cache })
	sf.syncAll(t)
	matrix := sf.children(t, sf.views(t)["Popular Movies"].Id)[0]
	sources := func(client string) playbackSources {
		t.Helper()
		rec := call(t, sf.h, "POST", "/Items/"+matrix.Id+"/PlaybackInfo",
			`MediaBrowser Client="`+client+`", Device="d", DeviceId="d1", Version="1", Token="`+captureToken+`"`, `{}`)
		if rec.Code != 200 {
			t.Fatalf("PlaybackInfo (%s): %d %s", client, rec.Code, rec.Body)
		}
		var out playbackSources
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	full, short := sources("Infuse-Direct"), sources("VidHub")
	if len(full.MediaSources) != 2 || len(short.MediaSources) != 2 {
		t.Fatalf("sources: %d full, %d short", len(full.MediaSources), len(short.MediaSources))
	}
	var fullNames []string
	for _, s := range full.MediaSources {
		fullNames = append(fullNames, s.Name)
	}
	want := shortStreamLabels(fullNames)
	for i, s := range short.MediaSources {
		if s.Id != full.MediaSources[i].Id {
			t.Errorf("source %d: id %s for VidHub, %s for Infuse", i, s.Id, full.MediaSources[i].Id)
		}
		if s.Name != want[i] || s.Name == fullNames[i] || strings.Contains(s.Name, "Mbps") || strings.HasSuffix(s.Name, " • cached") {
			t.Errorf("source %d: VidHub got %q (full %q), want %q", i, s.Name, fullNames[i], want[i])
		}
	}
	// Item details too.
	rec := call(t, sf.h, "GET", "/Items/"+matrix.Id+"?Fields=MediaSources",
		`MediaBrowser Client="VidHub", Device="d", DeviceId="d1", Version="1", Token="`+captureToken+`"`, "")
	var detail struct{ MediaSources []struct{ Name string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || rec.Code != 200 {
		t.Fatalf("details: %d %s", rec.Code, rec.Body)
	}
	for _, s := range detail.MediaSources {
		if !slices.Contains(want, s.Name) {
			t.Errorf("VidHub details: %q, want a short name of %q", s.Name, want)
		}
	}
	id, err := dto.ParseID(matrix.Id)
	if err != nil {
		t.Fatal(err)
	}
	var set streamSet
	if ok, err := rc.GetJSON(t.Context(), cache.StreamSetKey(id.UUID().String()), &set); err != nil || !ok {
		t.Fatalf("stream set: %v %v", ok, err)
	}
	for _, c := range set.All() {
		if !slices.Contains(fullNames, c.Name) {
			t.Errorf("stored name %q isn't a full name", c.Name)
		}
		if codec, height := labelVideo(c.Name); codec != "hevc" || height == 0 {
			t.Errorf("labelVideo(%q) = %q %d", c.Name, codec, height)
		}
	}
}

// testChoiceID is the id streamChoice gives a fixture stream (no addon id),
// for tests that name a version by its id.
func testChoiceID(item uuid.UUID, s stremio.Stream) uuid.UUID {
	return streamChoice(item, stremio.Ranked{Offer: stremio.Offer{Stream: s}, Info: stremio.Parse(s)}, 0).ID
}

// An addon's debrid link to a torrent file plays through blockbustr's own
// account, the link kept as the fallback; its version's id keys on the
// torrent, not the (unstable) link.
func TestStreamChoiceDebridLink(t *testing.T) {
	item := uuid.New()
	link := "https://torrentio.strem.fun/resolve/realdebrid/KEY/0123456789abcdef0123456789abcdef01234567/null/1/Show.S01E02.mkv"
	s := stremio.Stream{Name: "[RD+] Torrentio\n1080p", URL: link, Hints: stremio.StreamHints{Filename: "Show.S01E02.mkv"}}
	c := streamChoice(item, stremio.Ranked{Offer: stremio.Offer{Stream: s}, Info: stremio.Parse(s)}, 0)
	src := resolve.FromURL(c.Target)
	if src.Kind != resolve.Torrent || src.InfoHash != "0123456789abcdef0123456789abcdef01234567" || src.FileName != "Show.S01E02.mkv" ||
		src.Via != provider.RealDebrid || src.Fallback != link {
		t.Errorf("target %q reads as %+v", c.Target, src)
	}
	if c.ID != uuid.NewSHA1(item, []byte("bt:0123456789abcdef0123456789abcdef01234567/-1")) {
		t.Error("the version's id doesn't key on the torrent")
	}
	// A fresh link for the same torrent keeps the id.
	s.URL = "https://torrentio.strem.fun/resolve/realdebrid/KEY/0123456789abcdef0123456789abcdef01234567/null/1/Show.S01E02.mkv?z=2"
	if other := streamChoice(item, stremio.Ranked{Offer: stremio.Offer{Stream: s}, Info: stremio.Parse(s)}, 0); other.ID != c.ID {
		t.Error("a new link for the same torrent changed the id")
	}
	// Without a file name it stays the link.
	s.Hints.Filename = ""
	if c := streamChoice(item, stremio.Ranked{Offer: stremio.Offer{Stream: s}, Info: stremio.Parse(s)}, 0); c.Target != s.URL {
		t.Errorf("no file name: target %q", c.Target)
	}
}

// A plain-URL stream that names no torrent keeps its id when the addon hands
// out a new URL for the same release: the id fingerprints the labels.
func TestStreamChoiceReleaseFingerprint(t *testing.T) {
	item, addon := uuid.New(), uuid.New()
	mk := func(link, filename string) stremio.Ranked {
		s := stremio.Stream{Name: "Addon\n1080p", URL: link, Title: "Movie.2026.1080p.WEB-DL-FLUX\n💾 4.5 GB",
			Hints: stremio.StreamHints{Filename: filename}}
		return stremio.Ranked{Offer: stremio.Offer{Stream: s, AddonID: addon}, Info: stremio.Parse(s)}
	}
	a := streamChoice(item, mk("https://cdn.example/a/one", "Movie.2026.1080p.WEB-DL-FLUX.mkv"), 0)
	b := streamChoice(item, mk("https://cdn.example/b/two", "Movie.2026.1080p.WEB-DL-FLUX.mkv"), 0)
	if a.ID != b.ID {
		t.Errorf("a new URL changed the id: %s vs %s", a.ID, b.ID)
	}
	c := streamChoice(item, mk("https://cdn.example/c/three", "Movie.2026.2160p.WEB-DL-OTHER.mkv"), 0)
	if c.ID == a.ID {
		t.Error("a different release got the same id")
	}
}
