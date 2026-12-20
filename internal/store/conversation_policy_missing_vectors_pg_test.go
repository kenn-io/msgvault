package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConversationPolicyCleanupPostgresRejectsDamagedVectorSchema(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	ctx := t.Context()
	present, err := st.ConversationPolicyNativeVectorsPresent(ctx)
	require.NoError(t, err)
	assert.False(t, present)
	_, err = st.DB().ExecContext(ctx, `CREATE TABLE index_generations (id integer); CREATE TABLE embeddings (id integer)`)
	require.NoError(t, err)
	present, err = st.ConversationPolicyNativeVectorsPresent(ctx)
	require.NoError(t, err)
	assert.True(t, present)
	tx, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	require.ErrorContains(t, st.confirmConversationPolicyVectorsMissing(ctx, tx, ""), "appeared during cleanup")
	require.NoError(t, tx.Rollback())
	_, err = st.DB().ExecContext(ctx, `DROP TABLE embeddings`)
	require.NoError(t, err)
	_, err = st.ConversationPolicyNativeVectorsPresent(ctx)
	require.ErrorContains(t, err, "native vector schema is incomplete")
}
