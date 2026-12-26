package storetest

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

// LinkedPair reports whether a and b are in one participant cluster.
func LinkedPair(t *testing.T, st *store.Store, a, b int64) bool {
	t.Helper()
	require := require.New(t)

	members, err := st.ClusterMembers(a)
	require.NoError(err, "ClusterMembers")
	return slices.Contains(members, b)
}

// FullObservationRoom sets full coverage for a fixture room on sources with conversation policies.
func FullObservationRoom(t *testing.T, s *store.Store, source int64) int64 {
	t.Helper()
	room, err := s.EnsureConversation(t.Context(), source, "identity-test-room", "Identity fixture")
	require.NoError(t, err)
	var kind string
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT source_type FROM sources WHERE id=?`), source).Scan(&kind))
	if conversationpolicy.Supported(kind) {
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source, "identity-test-room", conversationpolicy.Full))
	}
	return room
}
