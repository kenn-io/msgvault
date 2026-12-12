package embed

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"

	"go.kenn.io/msgvault/internal/vector"
)

func TestChunkSpanCap(t *testing.T) {
	assert.Equal(t, 64, chunkSpanCap(2000))
	assert.Equal(t, 64, chunkSpanCap(4000))
	assert.Equal(t, 64, chunkSpanCap(32768))
	assert.Equal(t, 265, chunkSpanCap(510))
	assert.Equal(t, 320, chunkSpanCap(8))
	assert.Equal(t, 320, chunkSpanCap(100))
}

func arcticRecipe(maxRunes int) vector.EmbeddingsConfig {
	return vector.EmbeddingsConfig{LocalOnly: true, Model: embedlocal.ArcticXSModel, MaxInputChars: maxRunes}
}

func TestChunkPolicyForWidensOnlyBuiltinArcticXS(t *testing.T) {
	assert.Equal(t, 265, EmbeddingChunkPolicyFor(arcticRecipe(510)).MaxSpans)
	assert.Equal(t, 510*265*rawBodyMultiplier, EmbeddingChunkPolicyFor(arcticRecipe(510)).MaxBodyRunes)
	for name, recipe := range map[string]vector.EmbeddingsConfig{
		"nomic":          {LocalOnly: true, Model: "nomic-embed-text", MaxInputChars: 2000},
		"small custom":   {Model: "custom", MaxInputChars: 510},
		"remote arctic":  {Model: embedlocal.ArcticXSModel, MaxInputChars: 510},
		"unset window":   {LocalOnly: true, Model: embedlocal.ArcticXSModel},
		"tiny custom":    {Model: "custom", MaxInputChars: 100},
		"stock built-in": {LocalOnly: true, Model: "nomic-embed-text:v1.5", MaxInputChars: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			policy := EmbeddingChunkPolicyFor(recipe)
			assert.Equal(t, EmbeddingChunkPolicy(recipe.MaxInputChars), policy)
			assert.Equal(t, 64, policy.MaxSpans)
		})
	}
}

func TestWorkerChunkPolicyUsesConfiguredSpans(t *testing.T) {
	assert.Equal(t, 64, (&Worker{deps: WorkerDeps{MaxInputChars: 510}}).chunkPolicy().MaxSpans)
	assert.Equal(t, 265, (&Worker{deps: WorkerDeps{MaxInputChars: 510, MaxSpans: 265}}).chunkPolicy().MaxSpans)
}

func lastChunkEnd(t *testing.T, maxRunes int, text string) (end int, dropped bool) {
	t.Helper()
	policy := EmbeddingChunkPolicy(maxRunes)
	if maxRunes == 510 {
		policy = EmbeddingChunkPolicyFor(arcticRecipe(maxRunes))
	}
	spans, dropped := policy.Chunk(text)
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
