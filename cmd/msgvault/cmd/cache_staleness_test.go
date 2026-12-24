package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
)

func TestLabelsOnNewMessageKeepCacheBuildIncremental(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
        INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
        INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
            VALUES (1, 1, 'thread-1', 'email_thread');
        INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
            VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
        INSERT INTO labels (id, name) VALUES (1, 'synthetic');
    `)
	require.NoError(err)
	_, err = cachebuild.Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	shards, err := filepath.Glob(filepath.Join(c.AnalyticsDir(), "messages", "*", "*.parquet"))
	require.NoError(err)
	require.NotEmpty(shards)
	original, err := os.ReadFile(shards[0])
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO messages
        (id, source_id, source_message_id, conversation_id, message_type, sent_at)
        VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')`)
	require.NoError(err)
	before, err := cachebuild.NeedsBuildForServing(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	require.False(before.FullRebuild, "append alone: %s", before.Reason)
	require.NoError(s.AddMessageLabels(t.Context(), 2, []int64{1}))
	after, err := cachebuild.NeedsBuildForServing(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	assert.True(after.HasNew)
	assert.False(after.FullRebuild, "labels on the new message are exported by append: %s", after.Reason)
	built, err := cachebuild.BuildAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	assert.Equal(int64(1), built.StagedCount)
	preserved, err := os.ReadFile(shards[0])
	require.NoError(err)
	assert.Equal(original, preserved, "append must preserve the committed message shard")
	engine, err := cachebuild.OpenDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	result, err := engine.QuerySQL(t.Context(), "SELECT message_id, label_id FROM message_labels")
	require.NoError(err)
	require.Len(result.Rows, 1)
	assert.EqualValues(2, result.Rows[0][0])
	assert.EqualValues(1, result.Rows[0][1])
	assert.False(cachebuild.NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
}
