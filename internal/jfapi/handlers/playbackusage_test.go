package handlers

import (
	"testing"

	"github.com/sysadmin/blockbustr/internal/store/pg/db"
)

func TestHostDomain(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		"lon1-4.download.real-debrid.com": "real-debrid.com",
		"store-021.weur.tb-cdn.st":        "tb-cdn.st",
		"cdn.example.co.uk":               "example.co.uk",
		"example.co.uk":                   "example.co.uk",
		"Torbox.App.":                     "torbox.app",
		"localhost":                       "localhost",
		"192.168.1.20":                    "192.168.1.20",
		"::1":                             "::1",
	} {
		if got := hostDomain(in); got != want {
			t.Errorf("hostDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSummarizeUsage(t *testing.T) {
	u := summarizeUsage([]db.PlaybackUsageRow{
		{Addon: "AIOStreams", Client: "Infuse", Delivery: "redirected", LinkHost: "a.download.real-debrid.com", Plays: 3, Seconds: 300, Bytes: 0},
		{Addon: "AIOStreams", Client: "Streamyfin", Delivery: "proxied", LinkHost: "b.download.real-debrid.com", Plays: 2, Seconds: 200, Bytes: 1000},
		{Addon: "Torrentio", Client: "Infuse", Delivery: "proxied", LinkHost: "x.tb-cdn.st", Plays: 1, Seconds: 50, Bytes: 500},
		{Addon: "", Client: "Infuse", Delivery: "local", LinkHost: "", Plays: 4, Seconds: 10},
	})
	if u.Plays != 10 || u.Seconds != 560 || u.Bytes != 1500 {
		t.Fatalf("totals = %d plays, %d s, %d bytes", u.Plays, u.Seconds, u.Bytes)
	}
	if len(u.Addons) != 3 || u.Addons[0].Name != "AIOStreams" || u.Addons[0].Plays != 5 || u.Addons[1].Name != "" {
		t.Fatalf("addons = %+v", u.Addons)
	}
	if d := u.Addons[0].Deliveries; d["redirected"] != 3 || d["proxied"] != 2 {
		t.Errorf("AIOStreams deliveries = %v", d)
	}
	if len(u.Clients) != 2 || u.Clients[0].Name != "Infuse" || u.Clients[0].Plays != 8 || u.Clients[0].Bytes != 500 {
		t.Errorf("clients = %+v", u.Clients)
	}
	if len(u.Hosts) != 3 || u.Hosts[0].Name != "real-debrid.com" || u.Hosts[0].Plays != 5 || u.Hosts[0].Bytes != 1000 {
		t.Errorf("hosts = %+v", u.Hosts)
	}
}
