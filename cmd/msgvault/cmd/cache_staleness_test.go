package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
)

func TestLabelsOnNewMessageNeedOnlyIncrementalCacheBuild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := singleMessageArchive.open(t)
	_, err := s.DB().ExecContext(t.Context(), `INSERT INTO messages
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
}
