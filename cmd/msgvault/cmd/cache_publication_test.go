package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/query"
)

func TestDomainMembershipPublishedAfterCacheUpdates(t *testing.T) {
	f := newUnsentSourceFixture(t)
	dbPath, analyticsDir := f.dbPath, f.analytics
	db := f.store.DB()
	oldID, err := f.store.EnsureParticipant("old@old.example", "Old", "old.example")
	require.NoError(t, err)
	newID, err := f.store.EnsureParticipant("new@new.example", "New", "new.example")
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id) VALUES (?, ?)`, f.conversationID, oldID)
	require.NoError(t, err)
	_, err = cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	count := func(domain string) int64 {
		t.Helper()
		engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, engine.Close()) }()
		result, err := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{Domains: []string{domain}},
			Page:    query.PageSpec{Limit: 10},
		})
		require.NoError(t, err)
		return result.TotalCount
	}
	assert.Equal(t, int64(2), count("old.example"))
	assert.Zero(t, count("new.example"))

	_, err = db.ExecContext(t.Context(), `DELETE FROM conversation_participants WHERE conversation_id = ? AND participant_id = ?`, f.conversationID, oldID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id) VALUES (?, ?)`, f.conversationID, newID)
	require.NoError(t, err)
	_, err = cachebuild.RefreshDerivedDatasetsOnly(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	assert.Zero(t, count("old.example"))
	assert.Equal(t, int64(2), count("new.example"))
}
