package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A recipient filter must stay plannable from the rare participant on PostgreSQL.
func TestSearchOperatorsRecipientPlan(t *testing.T) {
	f := storetest.NewPostgresRecipientPlan(t)
	where, args := f.Store.MessageSearchWhereForTest(t.Context(), search.Parse("to:p7@example.org"))
	query := "SELECT COUNT(*) FROM messages m WHERE " + where
	// Without statistics, a semi-join can choose a costly nested loop.
	assert.NotContains(t, f.ExplainPostgres(query, args...), "Nested Loop Semi Join")
	_, err := f.Store.DB().ExecContext(t.Context(), "ANALYZE messages, participants, message_recipients")
	require.NoError(t, err)
	assert.NotContains(t, f.ExplainPostgres(query, args...), "Seq Scan on messages m")
}
