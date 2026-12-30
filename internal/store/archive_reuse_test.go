package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// reuseArchive deletes every source, person, and participant from st and
// returns a storetest.New fixture on it. The cases of one test can then share
// an archive, which saves opening it and compiling the same statements again.
func reuseArchive(t *testing.T, st *store.Store) *storetest.Fixture {
	t.Helper()
	require := require.New(t)
	for _, table := range []string{
		"person_merge_rows", "person_merge_participants", "person_splits", "person_merges",
		"sources", "persons", "participants",
	} {
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM `+table)
		require.NoError(err, "clear %s", table)
	}
	source, err := st.GetOrCreateSource("gmail", storetest.OwnerAddress)
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "default-thread", "Default Thread")
	require.NoError(err)
	return &storetest.Fixture{T: t, Store: st, Source: source, ConvID: conversation}
}
