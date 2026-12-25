package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestAddMessage_UsesFirstSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	srcID := b.AddSource("a@test.com")
	b.AddSource("b@test.com") // Add a second source to ensure first is selected
	msgID := b.AddMessage(parquettest.MessageOpt{Subject: "test"})
	assert.Equal(int64(1), msgID)

	// Verify the message uses the first source ID (not the second)
	require.Len(b.Messages, 1, "messages in builder")
	assert.Equal(srcID, b.Messages[0].SourceID, "message should use first source ID")

	// Also verify through the engine that the data is correctly built
	engine := BuildEngine(b)
	defer func() { _ = engine.Close() }()

	stats, err := engine.GetTotalStats(t.Context(), StatsOptions{})
	require.NoError(err, "GetTotalStats")
	assert.Equal(int64(1), stats.MessageCount)
}
