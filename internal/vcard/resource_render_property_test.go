//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package vcard

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestGeneratedV4CardsRoundTripAndCanonicalizeIdempotently(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		assert := assert.New(ht)
		require := require.New(ht)
		raw := drawV4Card(ht)
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(err, "card: %q", raw)

		rendered := forcedRender(ht, envelope)
		reparsed, err := ParseResourceEnvelope(rendered)
		require.NoError(err, "rendered card: %q", rendered)
		assertSameProperties(ht, envelope.PropertyTree, reparsed.PropertyTree)

		envelope.RenderMetadata.RenderRequired = true
		first, err := envelope.PrepareCanonicalRender()
		require.NoError(err, "card: %q", raw)
		first.RenderMetadata.RenderRequired = true
		second, err := first.PrepareCanonicalRender()
		require.NoError(err, "card: %q", raw)
		assert.Equal(string(first.StoredBody), string(second.StoredBody), "card: %q", raw)
		assert.Equal(first.PropertyTree, second.PropertyTree, "card: %q", raw)

		v3, err := first.RenderView(Version30)
		require.NoError(err, "canonical card: %q", first.StoredBody)
		_, err = ParseResourceEnvelope(v3)
		require.NoError(err, "v3 card: %q", v3)
	}, hegel.WithTestCases(200))
}

func drawV4Card(ht *hegel.T) []byte {
	names := []string{"EMAIL", "TEL", "NOTE", "ADR", "N", "X-FOO", "URL", "BDAY", "GEO", "PHOTO"}
	values := []string{
		"alice@example.com", "tel:+12025550123", "+1 (202) 555-0123", "plain text",
		"escaped\\, comma\\; semicolon\\\\ backslash\\nnewline", ";;1 Main St;Town;;;",
		"Doe;Jane;;;", strings.Repeat("long value ", 20), "https://example.com/a?b=c&d=e",
		"19850412", "geo:37.386013,-122.082932", "data:image/png;base64,AA==",
		"Ünïcödé ✓ value", "",
	}
	parameters := []string{
		"TYPE=home", "TYPE=work,voice", "VALUE=text", "VALUE=uri", "PREF=1", "PID=1.1",
		"ALTID=1", "LANGUAGE=en", "X-KEEP=\"a,b\"", "X-CARET=A^^B^'C", "TYPE=pref",
		"MEDIATYPE=image/png", "LABEL=\"1 Main St\\, Town\"", "GEO=\"geo:1,2\"",
	}
	groups := []string{"", "", "item1", "ITEM2"}
	var card strings.Builder
	card.WriteString("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice Example\r\n")
	for range hegel.Draw(ht, hegel.Integers(1, 8)) {
		if group := hegel.Draw(ht, hegel.SampledFrom(groups)); group != "" {
			card.WriteString(group + ".")
		}
		card.WriteString(hegel.Draw(ht, hegel.SampledFrom(names)))
		for range hegel.Draw(ht, hegel.Integers(0, 2)) {
			card.WriteString(";" + hegel.Draw(ht, hegel.SampledFrom(parameters)))
		}
		card.WriteString(":" + hegel.Draw(ht, hegel.SampledFrom(values)) + "\r\n")
	}
	card.WriteString("END:VCARD\r\n")
	return []byte(card.String())
}
