package preprocess

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"pgregory.net/rapid"
)

// tagGrammar states the tag grammar documented on stripHTMLTags. Its output is
// part of the preprocessing version, so the scanner must match it exactly.
var tagGrammar = regexp.MustCompile(
	`</?[a-z][a-zA-Z0-9-]*` +
		`(?:\s+[a-zA-Z_:][a-zA-Z0-9_:.-]*\s*=\s*` +
		`(?:"[^"]{0,400}"|'[^']{0,400}'|[^\s>"']{1,400}))*` +
		`\s*/?>`,
)

func TestStripHTMLTagsMatchesGrammar(t *testing.T) {
	pieces := []string{
		"<", "</", "<a", "<b>", "<First", ">", "/>", "/", " ", "\n", "\t", "\v", "x", "9", "-", ":", "=", `"`, "'",
		" x=", ` y="`, "é", "\xff", strings.Repeat("v", 399), strings.Repeat("é", 400),
	}
	rapid.Check(t, func(t *rapid.T) {
		body := strings.Join(rapid.SliceOfN(rapid.SampledFrom(pieces), 0, 40).Draw(t, "body"), "")
		assert.Equal(t, tagGrammar.ReplaceAllString(body, " "), stripHTMLTags(body))
	})
}

func TestStripHTMLTagsValueLimit(t *testing.T) {
	full := strings.Repeat("v", 400)
	for _, tc := range []struct{ name, body, want string }{
		{"unquoted at limit", "<a x=" + full + ">", " "},
		{"unquoted at limit self-closing", "<a x=" + full + "/>", " "},
		{"unquoted over limit", "<a x=" + full + "v>", "<a x=" + full + "v>"},
		{"quoted at limit", `<a x="` + full + `">`, " "},
		{"quoted over limit", `<a x="` + full + `v">`, `<a x="` + full + `v">`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stripHTMLTags(tc.body))
		})
	}
}

func TestPreprocessKeepsURLPunctuation(t *testing.T) {
	got, _ := Preprocess("", "See (https://example.com/a?utm_source=x&id=1).,;:!?)] now", 0, Config{StripURLTracking: true})
	assert.Equal(t, "See (https://example.com/a?id=1).,;:!?)] now", got)
}

// BenchmarkStripHTMLTagsUnfinished covers tags that never end around tags that do.
func BenchmarkStripHTMLTagsUnfinished(b *testing.B) {
	body := "<a" + strings.Repeat(` x=<a y="<b>"`, 8<<10)
	b.SetBytes(int64(len(body)))
	b.Run("scanner", func(b *testing.B) {
		for b.Loop() {
			stripHTMLTags(body)
		}
	})
	b.Run("regexp", func(b *testing.B) {
		for b.Loop() {
			tagGrammar.ReplaceAllString(body, " ")
		}
	})
}
