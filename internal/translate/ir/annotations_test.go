package ir

import (
	"reflect"
	"strings"
	"testing"
)

func TestSourceAnnotations(t *testing.T) {
	const u = "https://example.com"

	many := strings.Repeat(u+"/q ", 25)
	manyWant := make([]Annotation, 20)
	for i := range manyWant {
		manyWant[i] = Annotation{URL: u + "/q", Title: "Q", Start: i * 22, End: i*22 + 21}
	}

	tests := []struct {
		name    string
		text    string
		sources []Source
		want    []Annotation
	}{
		{
			name:    "bare address",
			text:    "see " + u + "/page for details",
			sources: []Source{{URL: u + "/page", Title: "Example"}},
			want:    []Annotation{{URL: u + "/page", Title: "Example", Start: 4, End: 28}},
		},
		{
			name:    "address followed by a period",
			text:    "Visit " + u + "/a. Then",
			sources: []Source{{URL: u + "/a", Title: "A"}},
			want:    []Annotation{{URL: u + "/a", Title: "A", Start: 6, End: 27}},
		},
		{
			name:    "address followed by a comma",
			text:    "See " + u + "/b, too",
			sources: []Source{{URL: u + "/b", Title: "B"}},
			want:    []Annotation{{URL: u + "/b", Title: "B", Start: 4, End: 25}},
		},
		{
			name:    "markdown link target",
			text:    "[Titel](" + u + "/x)",
			sources: []Source{{URL: u + "/x", Title: "X"}},
			want:    []Annotation{{URL: u + "/x", Title: "X", Start: 8, End: 29}},
		},
		{
			name:    "angle brackets",
			text:    "<" + u + "/y>",
			sources: []Source{{URL: u + "/y", Title: "Y"}},
			want:    []Annotation{{URL: u + "/y", Title: "Y", Start: 1, End: 22}},
		},
		{
			name:    "same address twice",
			text:    u + "/z and " + u + "/z",
			sources: []Source{{URL: u + "/z", Title: "Z"}},
			want: []Annotation{
				{URL: u + "/z", Title: "Z", Start: 0, End: 21},
				{URL: u + "/z", Title: "Z", Start: 26, End: 47},
			},
		},
		{
			name:    "no match",
			text:    "nothing to cite here",
			sources: []Source{{URL: u + "/missing", Title: "Missing"}},
			want:    nil,
		},
		{
			name:    "address is a prefix of a longer address",
			text:    u + "/path",
			sources: []Source{{URL: u, Title: "Example"}},
			want:    nil,
		},
		{
			name:    "address preceded by an address character",
			text:    "x" + u,
			sources: []Source{{URL: u, Title: "Example"}},
			want:    nil,
		},
		{
			name:    "umlauts and an emoji before the address",
			text:    "Grüße 😀 " + u + "/u",
			sources: []Source{{URL: u + "/u", Title: "U"}},
			want:    []Annotation{{URL: u + "/u", Title: "U", Start: 8, End: 29}},
		},
		{
			name:    "twenty-five occurrences cap at twenty",
			text:    many,
			sources: []Source{{URL: u + "/q", Title: "Q"}},
			want:    manyWant,
		},
		{
			name: "duplicate source URLs keep the first title",
			text: "link " + u + "/d",
			sources: []Source{
				{URL: u + "/d", Title: "First"},
				{URL: u + "/d", Title: "Second"},
			},
			want: []Annotation{{URL: u + "/d", Title: "First", Start: 5, End: 26}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SourceAnnotations(tt.text, tt.sources)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("SourceAnnotations(%q, %v) = %v, want %v", tt.text, tt.sources, got, tt.want)
			}
		})
	}
}
