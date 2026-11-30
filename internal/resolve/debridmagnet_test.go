package resolve

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/sysadmin/blockbustr/internal/provider"
)

// addonLink serves an addon's resolve link: it answers with a video, and
// counts how often it was asked.
func addonLink(t *testing.T) (link string, hits *atomic.Int32) {
	hits = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-0/5000000000")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/resolve/realdebrid/KEY/aaaa/null/1/S01E02.mkv", hits
}

func TestDebridMagnetRoundTrip(t *testing.T) {
	link := "https://torrentio.example/resolve/realdebrid/K/h/null/0/a b.mkv?x=1&y=2"
	src := FromURL(DebridMagnet("AAAA", 3, "Show S01E02.mkv", provider.RealDebrid, link))
	if src.Kind != Torrent || src.InfoHash != "aaaa" || src.FileIdx != 3 || src.FileName != "Show S01E02.mkv" ||
		src.Via != provider.RealDebrid || src.Fallback != link {
		t.Errorf("FromURL = %+v", src)
	}
	if plain := FromURL(Magnet("aaaa", -1, "")); plain.Via != "" || plain.Fallback != "" {
		t.Errorf("plain magnet = %+v", plain)
	}
}

func TestDebridMagnetPlaysThroughAccount(t *testing.T) {
	link, hits := addonLink(t)
	// TorBox first by priority, but the addon's link is for Real-Debrid.
	tb := newCloud(provider.TorBox, "aaaa")
	rd := newCloud(provider.RealDebrid, "aaaa")
	r, store := torrentResolver(tb, rd)
	l, err := r.Resolve(t.Context(), FromURL(DebridMagnet("aaaa", -1, "S01E02 - The Kingsroad.mkv", provider.RealDebrid, link)))
	if err != nil || l.URL != "https://cdn.realdebrid/t1/2" {
		t.Fatalf("Resolve = %+v, %v", l, err)
	}
	if tb.addCount() != 0 || hits.Load() != 0 {
		t.Errorf("TorBox adds %d, addon asked %d times: want neither", tb.addCount(), hits.Load())
	}
	if _, ok := store.get(provider.RealDebrid, "aaaa"); !ok {
		t.Error("not remembered on Real-Debrid")
	}
}

func TestDebridMagnetFallsBackToLink(t *testing.T) {
	link, hits := addonLink(t)
	target := DebridMagnet("aaaa", -1, "x.mkv", provider.RealDebrid, link)

	// No Real-Debrid account here: the addon's link, as before.
	r, _ := torrentResolver(newCloud(provider.TorBox, "aaaa"))
	l, err := r.Resolve(t.Context(), FromURL(target))
	if err != nil || l.URL != link || hits.Load() != 1 {
		t.Fatalf("no account: %+v, %v, %d hits", l, err, hits.Load())
	}

	// The account refuses it: the addon's link.
	rd := newCloud(provider.RealDebrid)
	rd.refuse = true
	r, _ = torrentResolver(rd)
	if _, err := r.Resolve(t.Context(), FromURL(target)); err != nil || hits.Load() != 2 {
		t.Fatalf("refused: %v, %d hits", err, hits.Load())
	}

	// Still downloading on that account: the link would only start the
	// same download.
	r, _ = torrentResolver(newCloud(provider.RealDebrid))
	if _, err := r.Resolve(t.Context(), FromURL(DebridMagnet("bbbb", -1, "x.mkv", provider.RealDebrid, link))); err == nil || hits.Load() != 2 {
		t.Errorf("downloading: %v, %d hits", err, hits.Load())
	}
}
