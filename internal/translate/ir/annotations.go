package ir

import (
	"sort"
	"strings"
	"unicode"
)

// Source is one address and title a text block may cite: a web search result
// or a fetched page.
type Source struct {
	URL   string
	Title string
}

// Annotation is one citation found in a text block. Start is the rune offset
// of the first address character, End the rune offset just past the last.
type Annotation struct {
	URL   string
	Title string
	Start int
	End   int
}

// sourceAnnotationLimit bounds the citations a single text block yields;
// longer lists only add noise to a rendered answer.
const sourceAnnotationLimit = 20

// beforeBlockerRunes continue an address into the match, so a match preceded
// by one of them is only the tail of a longer address. "(" is absent because
// it opens a Markdown link target rather than continuing an address.
const beforeBlockerRunes = "-._~:/?#[]@!$&')*+,;=%"

// afterRunes may legitimately follow a cited address in prose.
const afterRunes = ")]>\"',.;:!?"

// SourceAnnotations finds every citation of the given sources in text and
// returns them in text order, at most sourceAnnotationLimit. Positions are
// rune offsets. When several sources share a URL, the first one wins.
func SourceAnnotations(text string, sources []Source) []Annotation {
	runes := []rune(text)
	var out []Annotation
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		if src.URL == "" || seen[src.URL] {
			continue
		}
		seen[src.URL] = true
		address := []rune(src.URL)
		for i := 0; i+len(address) <= len(runes); i++ {
			if !hasPrefixRunes(runes[i:], address) {
				continue
			}
			if i > 0 && isAddressRune(runes[i-1]) {
				continue
			}
			end := i + len(address)
			if end < len(runes) && !isBoundaryRune(runes[end]) {
				continue
			}
			out = append(out, Annotation{URL: src.URL, Title: src.Title, Start: i, End: end})
			i = end - 1
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Start < out[b].Start })
	if len(out) > sourceAnnotationLimit {
		out = out[:sourceAnnotationLimit]
	}
	return out
}

func hasPrefixRunes(s, prefix []rune) bool {
	for i, r := range prefix {
		if s[i] != r {
			return false
		}
	}
	return true
}

func isAddressRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(beforeBlockerRunes, r)
}

func isBoundaryRune(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(afterRunes, r)
}
