package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolverUsesMergedParticipantForCachedSlackIDs(t *testing.T) {
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UC"] = User{ID: "UC", Profile: UserProfile{Email: "old@example.com"}}
	old, err := imp.res.resolveID(t.Context(), "UC")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UA")))
	fallback, err := imp.res.resolveID(t.Context(), "UA")
	require.NoError(t, err)
	require.Equal(t, old, fallback)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UB")))
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "user@example.com"}}
	merged, err := imp.res.resolveID(t.Context(), "UB")
	require.NoError(t, err)
	require.NotEqual(t, old, merged)
	for _, user := range []string{"UA", "UC"} {
		got, err := imp.res.resolveID(t.Context(), user)
		require.NoError(t, err)
		assert.Equal(t, merged, got)
	}
}
