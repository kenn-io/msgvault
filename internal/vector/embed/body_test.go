package embed

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBodyTextForEmbedding(t *testing.T) {
	t.Run("stored links and legacy fallback", func(t *testing.T) {
		const markup = `<a href="https://shop.example">Sale</a>`
		const stored = "Sale (https://shop.example)"
		assert.Equal(t, stored, BodyTextForEmbedding(stored, markup))
		assert.Equal(t, "Sale", BodyTextForEmbedding("", markup))
	})

	t.Run("prefers plain text", func(t *testing.T) {
		assert.Equal(t, "plain body", BodyTextForEmbedding("plain body", "<p>HTML body</p>"))
	})

	t.Run("converts HTML-only body with MIME pipeline", func(t *testing.T) {
		assert.Equal(t, "semantic needle", BodyTextForEmbedding("", "<p>semantic <strong>needle</strong></p>"))
	})

	t.Run("preserves control character from HTML-only body", func(t *testing.T) {
		assert.Equal(t, "\x7f", BodyTextForEmbedding("", "<p>\x7f</p>"))
	})
}

func TestHydrationBodyText_MatchesPerFamilyAssembly(t *testing.T) {
	assert := assert.New(t)
	// Chat chunks were assembled with the whitespace-aware HTML fallback;
	// every other family stored offsets against plain BodyTextForEmbedding.
	assert.Equal("hello",
		HydrationBodyText("beeper", " \n\t", "<p>hello</p>"),
		"chat hydration must apply the whitespace-aware HTML fallback")
	assert.Equal(" \n\t",
		HydrationBodyText("email", " \n\t", "<p>hello</p>"),
		"non-chat hydration must keep the plain derivation its offsets used")
	assert.Equal("plain",
		HydrationBodyText("beeper", "plain", "<p>hello</p>"))
	assert.Equal("hello",
		HydrationBodyText("meeting_transcript", "", "<p>hello</p>"),
		"empty body_text falls back to HTML in both derivations")
}
