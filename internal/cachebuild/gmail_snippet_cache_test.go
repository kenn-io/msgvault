package cachebuild_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func TestGmailSnippetBackfillInvalidatesAndRebuildsAnalyticsCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "archive.db")
	analyticsDir := filepath.Join(tmpDir, "analytics")

	st, err := store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchemaContext(ctx))

	src, err := st.GetOrCreateSource("gmail", "cache-snippet@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "thread-cache-1", "Cache Thread")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "gmail-cache-1",
		MessageType:     store.MessageTypeEmail,
		Subject:         sql.NullString{String: "Vendor note", Valid: true},
		Snippet:         sql.NullString{String: "Here&#39;s Sam&#39;s &amp; Alex&#39;s note", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)

	// Initial cache build exports the legacy HTML-escaped snippet.
	initial, err := cachebuild.Build(ctx, dbPath, analyticsDir, false)
	require.NoError(err)
	require.False(initial.Skipped)

	// Simulate upgrading an older archive through the Gmail snippet backfill.
	_, err = st.DB().ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = 'gmail_snippet_unescape_v1'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = '68' WHERE key = 'schema_version'`)
	require.NoError(err)
	require.NoError(st.InitSchemaContext(ctx))

	// A normal (non-forced) cache refresh must see derived_data_revision advance
	// and rebuild the Parquet shards with the unescaped snippet.
	rebuilt, err := cachebuild.Build(ctx, dbPath, analyticsDir, false)
	require.NoError(err)
	assert.False(rebuilt.Skipped, "snippet backfill must invalidate an existing analytics cache")

	eng, err := analytics.Open(ctx, analyticsDir, dbPath, st.DB())
	require.NoError(err)
	t.Cleanup(func() { _ = eng.Close() })

	hits, err := eng.SearchFast(ctx, search.Parse(`"Sam's"`), query.MessageFilter{}, 10, 0)
	require.NoError(err)
	require.Len(hits, 1)
	assert.Equal(msgID, hits[0].ID)
	assert.Equal("Here's Sam's & Alex's note", hits[0].Snippet)
}
