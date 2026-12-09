package cligrammar

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

func TestMovesAreUniqueBijectionAndRoundTrip(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	all := Moves()
	require.NotEmpty(all)
	legacySeen := make(map[string]bool, len(all))
	canonicalSeen := make(map[string]bool, len(all))
	for _, move := range all {
		require.NotEmpty(move.Legacy)
		require.NotEmpty(move.Canonical)
		assert.False(legacySeen[move.Legacy], "duplicate legacy %q", move.Legacy)
		assert.False(canonicalSeen[move.Canonical], "duplicate canonical %q", move.Canonical)
		legacySeen[move.Legacy] = true
		canonicalSeen[move.Canonical] = true

		legTokens := strings.Fields(move.Legacy)
		canTokens := strings.Fields(move.Canonical)
		assert.Equal(canTokens, Canonical(legTokens))
		assert.Equal(legTokens, Legacy(canTokens))
	}
}

func TestTranslatePreservesSubcommandsFlagsAndArguments(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	assert.Equal([]string{"sync-beeper", "reanchor", "--account", "signal"},
		Legacy([]string{"source", "beeper", "sync", "reanchor", "--account", "signal"}))
	assert.Equal([]string{"source", "beeper", "sync", "reanchor", "--account", "signal"},
		Canonical([]string{"sync-beeper", "reanchor", "--account", "signal"}))

	assert.Equal([]string{"embeddings", "build", "--full"},
		Canonical([]string{"build-embeddings", "--full"}))
	assert.Equal([]string{"sync", "full"},
		Legacy([]string{"sync", "full"}))
	assert.Equal([]string{"sync", "full"},
		Canonical([]string{"sync", "full"}))
}

func TestTranslateRoundTripProperty(t *testing.T) {
	t.Parallel()
	all := Moves()
	rapid.Check(t, func(rt *rapid.T) {
		move := all[rapid.IntRange(0, len(all)-1).Draw(rt, "move")]
		suffix := rapid.SliceOfN(rapid.String(), 0, 6).Draw(rt, "suffix")
		leg := append(strings.Fields(move.Legacy), suffix...)
		can := append(strings.Fields(move.Canonical), suffix...)
		assert.Equal(rt, can, Canonical(leg))
		assert.Equal(rt, leg, Legacy(can))
	})
}
