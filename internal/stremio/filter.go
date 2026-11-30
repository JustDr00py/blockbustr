package stremio

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/sysadmin/blockbustr/internal/config"
)

// Filter drops the streams the admin never wants offered
// (stremio.streams.filters), before they are ranked. The zero value drops
// nothing.
type Filter struct {
	spec     config.StreamFilters
	keywords []*regexp.Regexp
	regex    []*regexp.Regexp
}

// NewFilter compiles spec. An expression that doesn't compile is an error
// (config validation reports it first).
func NewFilter(spec config.StreamFilters) (Filter, error) {
	f := Filter{spec: spec}
	for _, k := range spec.ExcludeKeywords {
		// Matched as words on the labels as Parse reads them: dots and
		// underscores are spaces, so "HC" finds "Movie.2024.HC.1080p".
		if k = strings.TrimSpace(wordSep.Replace(k)); k != "" {
			f.keywords = append(f.keywords, regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}])`+regexp.QuoteMeta(k)+`(?:$|[^\p{L}\p{N}])`))
		}
	}
	for _, r := range spec.ExcludeRegex {
		re, err := regexp.Compile(r)
		if err != nil {
			return Filter{}, err
		}
		f.regex = append(f.regex, re)
	}
	return f, nil
}

// Why a stream was filtered out (Drops).
const (
	DropUncached   = "uncached"
	DropResolution = "resolution"
	DropVisualTag  = "visual tag"
	DropEncode     = "encode"
	DropSize       = "size"
	DropSeeders    = "seeders"
	DropLanguage   = "language"
	DropKeyword    = "keyword"
	DropRegex      = "regex"
)

// Drops says why s (whose labels read as in) is filtered out; "" keeps it.
// What a release doesn't say (its size, its seeders) never drops it.
func (f Filter) Drops(s Stream, in Info) string {
	sp := f.spec
	switch {
	case sp.ExcludeUncached && !in.Cached:
		return DropUncached
	case containsFold(sp.ExcludeResolutions, resolutionName(in.Height)):
		return DropResolution
	case slices.ContainsFunc(visualTags(in), func(t string) bool { return containsFold(sp.ExcludeVisualTags, t) }):
		return DropVisualTag
	case containsFold(sp.ExcludeEncodes, cmp.Or(in.Codec, "unknown")):
		return DropEncode
	case in.Size > 0 && sp.MinSizeMB > 0 && in.Size < int64(sp.MinSizeMB)<<20,
		in.Size > 0 && sp.MaxSizeGB > 0 && in.Size > int64(sp.MaxSizeGB)<<30:
		return DropSize
	case sp.MinSeeders > 0 && !in.Cached && in.SeedersKnown && in.Seeders < sp.MinSeeders:
		return DropSeeders
	case len(sp.ExcludeLanguages) > 0 && onlyLanguages(in.Languages, sp.ExcludeLanguages):
		return DropLanguage
	}
	if len(f.keywords) > 0 {
		words := wordSep.Replace(s.Name + "\n" + s.Details() + "\n" + s.Hints.Filename)
		for _, re := range f.keywords {
			if re.MatchString(words) {
				return DropKeyword
			}
		}
	}
	if len(f.regex) > 0 {
		raw := s.Name + "\n" + s.Details() + "\n" + s.Hints.Filename
		for _, re := range f.regex {
			if re.MatchString(raw) {
				return DropRegex
			}
		}
	}
	return ""
}

// resolutionName is a height as config.FilterResolutions names it.
func resolutionName(height int) string {
	if height == 0 {
		return "unknown"
	}
	return strconv.Itoa(height) + "p"
}

// visualTags are the config.FilterVisualTags in has.
func visualTags(in Info) []string {
	var tags []string
	if in.HDR {
		tags = append(tags, "hdr")
	}
	if in.DV {
		tags = append(tags, "dv")
	}
	if in.DVOnly {
		tags = append(tags, "dv_only")
	}
	if !in.HDR && !in.DV {
		tags = append(tags, "sdr")
	}
	if in.ThreeD {
		tags = append(tags, "3d")
	}
	return tags
}

// onlyLanguages reports whether every language the release has is in
// excluded. As in ranking, an unflagged release is English, and a
// multi-language one always has another.
func onlyLanguages(have, excluded []string) bool {
	if slices.Contains(have, "multi") {
		return false
	}
	if len(have) == 0 {
		have = []string{"en"}
	}
	for _, h := range have {
		if !containsFold(excluded, h) {
			return false
		}
	}
	return true
}
