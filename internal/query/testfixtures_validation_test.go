package query

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/testutil/tbmock"
)

func TestBuild_CopiesAreIndependent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	first, cleanup := buildStandardTestData(t).Build()
	t.Cleanup(cleanup)
	second, cleanup := buildStandardTestData(t).Build()
	t.Cleanup(cleanup)
	require.NotEqual(first, second)

	require.NoError(os.Remove(filepath.Join(first, "messages", "year=2024", "data.parquet")))
	readiness, err := cachepub.InspectCacheReadiness(second)
	require.NoError(err)
	assert.Equal(cachepub.CacheReady, readiness)
	readiness, err = cachepub.InspectCacheReadiness(first)
	require.NoError(err)
	assert.Equal(cachepub.CacheInterrupted, readiness)
}

func TestAddMessage_ExplicitSourceID_BypassesCheck(t *testing.T) {
	t.Parallel()
	// Explicit SourceID bypasses the "no sources" check.
	b := NewTestDataBuilder(t)
	id := b.AddMessage(MessageOpt{
		Subject:  "test",
		SourceID: 99, // explicit, so no sources needed
	})
	assert.Equal(t, int64(1), id)
}

func TestTestDataBuilder_ValidationFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fn   func(*TestDataBuilder)
	}{
		{
			name: "AddMessage_WithoutSources",
			fn:   func(b *TestDataBuilder) { b.AddMessage(MessageOpt{Subject: "fail"}) },
		},
		{
			name: "AddAttachment_MissingMessage",
			fn: func(b *TestDataBuilder) {
				b.AddSource("a@test.com")
				b.AddMessage(MessageOpt{Subject: "ok"})
				b.AddAttachment(999, 1024, "missing.txt")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mtb := tbmock.NewMockTB(t)
			tbmock.ExpectFatal(mtb, func() {
				b := NewTestDataBuilder(mtb)
				tc.fn(b)
			})
			assert.True(t, mtb.Failed(), "expected builder to fail")
		})
	}
}

func TestAddMessage_UsesFirstSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := NewTestDataBuilder(t)
	srcID := b.AddSource("a@test.com")
	b.AddSource("b@test.com") // Add a second source to ensure first is selected
	msgID := b.AddMessage(MessageOpt{Subject: "test"})
	assert.Equal(int64(1), msgID)

	// Verify the message uses the first source ID (not the second)
	require.Len(b.messages, 1, "messages in builder")
	assert.Equal(srcID, b.messages[0].SourceID, "message should use first source ID")

	// Also verify through the engine that the data is correctly built
	engine := b.BuildEngine()
	defer func() { _ = engine.Close() }()

	stats, err := engine.GetTotalStats(t.Context(), StatsOptions{})
	require.NoError(err, "GetTotalStats")
	assert.Equal(int64(1), stats.MessageCount)
}

func TestAddAttachment_SetsHasAttachments(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("a@test.com")
	msgID := b.AddMessage(MessageOpt{Subject: "with attachment"})

	assert.False(t, b.messages[0].HasAttachments, "HasAttachments should be false before AddAttachment")

	b.AddAttachment(msgID, 1024, "file.txt")

	assert.True(t, b.messages[0].HasAttachments, "HasAttachments should be true after AddAttachment")
}
