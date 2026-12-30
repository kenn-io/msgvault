package testutil

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// MessageDirection classifies the fixture message with the given unique body pattern.
func MessageDirection(t *testing.T, st *store.Store, body string) store.ActivityDirection {
	t.Helper()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_id FROM message_bodies WHERE body_text LIKE ?"), body).Scan(&id))
	candidates, err := st.LoadActivityCandidatesByIDContext(t.Context(), []int64{id})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	return store.ClassifyActivityCandidate(candidates[0], 0).Direction
}
