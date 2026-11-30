package resolve

import (
	"context"
	"maps"
	"sync"
	"testing"

	"github.com/sysadmin/blockbustr/internal/provider"
)

type memUsage struct {
	mu sync.Mutex
	n  map[string]int // "provider outcome" → count
}

func (u *memUsage) Record(_ context.Context, p provider.Name, outcome string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.n[string(p)+" "+outcome]++
	return nil
}

// take returns the counts so far and starts over.
func (u *memUsage) take() map[string]int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := u.n
	u.n = map[string]int{}
	return n
}

func TestUsageOutcomes(t *testing.T) {
	rd := newCloud(provider.RealDebrid)
	tb := newCloud(provider.TorBox, "aaaa")
	tb.instant = true
	r, _ := torrentResolver(rd, tb)
	u := &memUsage{n: map[string]int{}}
	r.Usage = u
	check := func(name string, want map[string]int) {
		t.Helper()
		if got := u.take(); !maps.Equal(got, want) {
			t.Errorf("%s: recorded %v, want %v", name, got, want)
		}
	}

	// TorBox has it cached: RD, first by priority, is passed over.
	if _, err := r.Resolve(t.Context(), FromURL(Magnet("aaaa", -1, ""))); err != nil {
		t.Fatal(err)
	}
	check("cached on the second account", map[string]int{"realdebrid cached_elsewhere": 1, "torbox served": 1})

	// Nobody has it: RD, first by priority, downloads it.
	if _, err := r.Resolve(t.Context(), FromURL(Magnet("bbbb", -1, ""))); err == nil {
		t.Fatal("uncached torrent resolved")
	}
	check("uncached", map[string]int{"realdebrid not_cached": 1})

	// RD refuses; TorBox takes it and it fails.
	rd.refuse = true
	if _, err := r.Resolve(t.Context(), FromURL(Magnet("dead", -1, ""))); err == nil {
		t.Fatal("dead torrent resolved")
	}
	check("refused, then failed", map[string]int{"realdebrid refused": 1, "torbox failed": 1})
}
