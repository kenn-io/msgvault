//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package preprocess

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestStripHTMLTagsMatchesGrammar(t *testing.T) {
	pieces := []string{
		"<", "</", "<a", "<b>", "<First", ">", "/>", "/", " ", "\n", "\t", "\v", "x", "9", "-", ":", "=", `"`, "'",
		" x=", ` y="`, "é", "\xff", strings.Repeat("v", 399), strings.Repeat("é", 400),
	}
	hegel.Test(t, func(ht *hegel.T) {
		body := strings.Join(hegel.Draw(ht, hegel.Lists(hegel.SampledFrom(pieces)).MaxSize(40)), "")
		assert.Equal(ht, tagGrammar.ReplaceAllString(body, " "), stripHTMLTags(body))
	})
}
