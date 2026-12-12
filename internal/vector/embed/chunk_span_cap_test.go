package embed

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChunkSpanCap(t *testing.T) {
	assert.Equal(t, 64, chunkSpanCap(2000))
	assert.Equal(t, 64, chunkSpanCap(4000))
	assert.Equal(t, 64, chunkSpanCap(32768))
	assert.Equal(t, 265, chunkSpanCap(510))
	assert.Equal(t, 320, chunkSpanCap(8))
	assert.Equal(t, 320, chunkSpanCap(100))
}

func lastChunkEnd(t *testing.T, maxRunes int, text string) (end int, dropped bool) {
	t.Helper()
	spans, dropped := EmbeddingChunkPolicy(maxRunes).Chunk(text)
	require.NotEmpty(t, spans)
	return spans[len(spans)-1].CharEnd, dropped
}

func TestChunkSpanCapKeepsNomicReach(t *testing.T) {
	hardCut := strings.Repeat("a", nomicReachRunes)
	for _, maxRunes := range []int{510, 2000} {
		end, dropped := lastChunkEnd(t, maxRunes, hardCut)
		assert.Equal(t, nomicReachRunes, end, "window %d", maxRunes)
		assert.False(t, dropped, "window %d", maxRunes)
	}
}

func TestChunkSpanCapCoversNomicOnSoftBreaks(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	prose := func() string {
		var b strings.Builder
		for b.Len() < 300000 {
			for range 4 + rng.IntN(12) {
				b.WriteString(strings.Repeat("x", 1+rng.IntN(9)))
				b.WriteByte(' ')
			}
			b.WriteString(". ")
		}
		return b.String()
	}
	long := strings.Repeat("w", 300)
	fixtures := map[string]string{
		"unbroken":   strings.Repeat("a", 300000),
		"words":      strings.Repeat("word ", 60000),
		"sentences":  strings.Repeat("A short sentence here. ", 14000),
		"long words": strings.Repeat(long+" ", 1000),
		"prose":      prose(),
		"paragraphs": strings.Repeat("A paragraph of a few words.\n\n", 11000),
	}
	for name, text := range fixtures {
		t.Run(name, func(t *testing.T) {
			small, _ := lastChunkEnd(t, 510, text)
			nomic, _ := lastChunkEnd(t, 2000, text)
			assert.GreaterOrEqual(t, small, nomic)
		})
	}
}
