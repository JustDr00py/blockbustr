package stremio

import (
	"testing"

	"github.com/sysadmin/blockbustr/internal/config"
)

func TestFilterDrops(t *testing.T) {
	cached := func(name, details string) Stream {
		return Stream{Name: "[TB+] Torrentio\n" + name, Title: details, InfoHash: "h"}
	}
	uncached := func(name, details string) Stream {
		return Stream{Name: "Torrentio\n" + name, Title: details, InfoHash: "h"}
	}
	for _, tc := range []struct {
		name   string
		spec   config.StreamFilters
		stream Stream
		want   string
	}{
		{"no filters", config.StreamFilters{}, uncached("4k", "Movie.2160p.CAM.x265\n👤 0"), ""},
		{"uncached", config.StreamFilters{ExcludeUncached: true}, uncached("1080p", "Movie.1080p.x264-GRP"), DropUncached},
		{"cached kept", config.StreamFilters{ExcludeUncached: true}, cached("1080p", "Movie.1080p.x264-GRP"), ""},
		{"direct link counts as cached", config.StreamFilters{ExcludeUncached: true}, Stream{Name: "Addon 1080p", URL: "https://x/y.mkv"}, ""},
		{"resolution", config.StreamFilters{ExcludeResolutions: []string{"720p"}}, cached("720p", "Movie.720p.WEB"), DropResolution},
		{"unknown resolution", config.StreamFilters{ExcludeResolutions: []string{"unknown"}}, cached("", "Movie.WEB"), DropResolution},
		{"other resolution kept", config.StreamFilters{ExcludeResolutions: []string{"720p"}}, cached("4k", "Movie.2160p.WEB"), ""},
		{"dv only", config.StreamFilters{ExcludeVisualTags: []string{"dv_only"}}, cached("4k", "Movie.2160p.WEB-DL.DV.x265"), DropVisualTag},
		{"dv with hdr10 kept by dv_only", config.StreamFilters{ExcludeVisualTags: []string{"dv_only"}}, cached("4k", "Movie.2160p.WEB-DL.DV.HDR.x265"), ""},
		{"sdr", config.StreamFilters{ExcludeVisualTags: []string{"SDR"}}, cached("1080p", "Movie.1080p.x264"), DropVisualTag},
		{"3d", config.StreamFilters{ExcludeVisualTags: []string{"3d"}}, cached("1080p", "Movie.2010.1080p.BluRay.Half-SBS.x264"), DropVisualTag},
		{"encode", config.StreamFilters{ExcludeEncodes: []string{"av1"}}, cached("1080p", "Movie.1080p.WEB.AV1"), DropEncode},
		{"too small", config.StreamFilters{MinSizeMB: 500}, cached("720p", "Movie.720p\n💾 300 MB"), DropSize},
		{"too big", config.StreamFilters{MaxSizeGB: 40}, cached("4k", "Movie.2160p.Remux\n💾 61.2 GB"), DropSize},
		{"unknown size kept", config.StreamFilters{MinSizeMB: 500, MaxSizeGB: 40}, cached("4k", "Movie.2160p.Remux"), ""},
		{"few seeders", config.StreamFilters{MinSeeders: 5}, uncached("1080p", "Movie.1080p\n👤 2"), DropSeeders},
		{"dead torrent", config.StreamFilters{MinSeeders: 1}, uncached("1080p", "Movie.1080p\n👤 0"), DropSeeders},
		{"unknown seeders kept", config.StreamFilters{MinSeeders: 5}, uncached("1080p", "Movie.1080p"), ""},
		{"cached ignores seeders", config.StreamFilters{MinSeeders: 5}, cached("1080p", "Movie.1080p\n👤 0"), ""},
		{"language only", config.StreamFilters{ExcludeLanguages: []string{"it"}}, cached("1080p", "Movie.1080p\n🇮🇹"), DropLanguage},
		{"language among others kept", config.StreamFilters{ExcludeLanguages: []string{"it"}}, cached("1080p", "Movie.1080p\n🇮🇹 / 🇬🇧"), ""},
		{"multi kept", config.StreamFilters{ExcludeLanguages: []string{"it"}}, cached("1080p", "Movie.1080p MULTi\n🇮🇹"), ""},
		{"unflagged is english", config.StreamFilters{ExcludeLanguages: []string{"en"}}, cached("1080p", "Movie.1080p"), DropLanguage},
		{"keyword", config.StreamFilters{ExcludeKeywords: []string{"hc"}}, cached("1080p", "Movie.2024.HC.1080p.WEB"), DropKeyword},
		{"keyword is a whole word", config.StreamFilters{ExcludeKeywords: []string{"hc"}}, cached("1080p", "Movie.2024.HCX.1080p.WEB"), ""},
		{"keyword phrase", config.StreamFilters{ExcludeKeywords: []string{"dual audio"}}, cached("1080p", "Movie.1080p.Dual.Audio"), DropKeyword},
		{"keyword in filename", config.StreamFilters{ExcludeKeywords: []string{"dubbed"}},
			Stream{Name: "[TB+] X 1080p", InfoHash: "h", Hints: StreamHints{Filename: "Movie.DUBBED.1080p.mkv"}}, DropKeyword},
		{"regex", config.StreamFilters{ExcludeRegex: []string{`(?i)\bhdts\b`}}, cached("1080p", "Movie HDTS 1080p"), DropRegex},
		{"regex case sensitive", config.StreamFilters{ExcludeRegex: []string{`\bhdts\b`}}, cached("1080p", "Movie HDTS 1080p"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := NewFilter(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			if got := f.Drops(tc.stream, Parse(tc.stream)); got != tc.want {
				t.Errorf("Drops = %q, want %q (info %+v)", got, tc.want, Parse(tc.stream))
			}
		})
	}
}

func TestNewFilterBadRegex(t *testing.T) {
	if _, err := NewFilter(config.StreamFilters{ExcludeRegex: []string{"("}}); err == nil {
		t.Error("bad regex compiled")
	}
}

func TestRankFilters(t *testing.T) {
	f, err := NewFilter(config.StreamFilters{ExcludeUncached: true})
	if err != nil {
		t.Fatal(err)
	}
	offers := []Offer{
		{Stream: Stream{Name: "Torrentio\n4k", Title: "Movie.2160p", InfoHash: "a"}},
		{Stream: Stream{Name: "Torrentio\n1080p", Title: "Movie.1080p", InfoHash: "b"}, Cached: true}, // checked on an account
	}
	got := Rank(offers, Prefs{Filter: f})
	if len(got) != 1 || got[0].Stream.InfoHash != "b" {
		t.Errorf("Rank = %+v, want only the cached one", got)
	}
}
