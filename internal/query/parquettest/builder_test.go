package parquettest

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
	first, cleanup := Standard(t).Build()
	t.Cleanup(cleanup)
	second, cleanup := Standard(t).Build()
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
	b := NewBuilder(t)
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
		fn   func(*Builder)
	}{
		{
			name: "AddMessage_WithoutSources",
			fn:   func(b *Builder) { b.AddMessage(MessageOpt{Subject: "fail"}) },
		},
		{
			name: "AddAttachment_MissingMessage",
			fn: func(b *Builder) {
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
				b := NewBuilder(mtb)
				tc.fn(b)
			})
			assert.True(t, mtb.Failed(), "expected builder to fail")
		})
	}
}

func TestAddAttachment_SetsHasAttachments(t *testing.T) {
	t.Parallel()
	b := NewBuilder(t)
	b.AddSource("a@test.com")
	msgID := b.AddMessage(MessageOpt{Subject: "with attachment"})

	assert.False(t, b.Messages[0].HasAttachments, "HasAttachments should be false before AddAttachment")

	b.AddAttachment(msgID, 1024, "file.txt")

	assert.True(t, b.Messages[0].HasAttachments, "HasAttachments should be true after AddAttachment")
}
