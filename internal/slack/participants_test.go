package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolverUsesMergedParticipantForCachedSlackIDs(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source.ID, "C01", conversationpolicy.Full))
	imp := NewImporter(st, nil, "T01")
	imp.res.users["UC"] = User{ID: "UC", Profile: UserProfile{Email: "old@example.com"}}
	old, err := imp.res.resolveID(t.Context(), "UC", room)
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UA")))
	fallback, err := imp.res.resolveID(t.Context(), "UA", room)
	require.NoError(t, err)
	require.Equal(t, old, fallback)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierValue("UB")))
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "user@example.com"}}
	merged, err := imp.res.resolveID(t.Context(), "UB", room)
	require.NoError(t, err)
	require.NotEqual(t, old, merged)
	// Each sighting is admitted against the room again, and a later
	// resolution can fold an earlier participant into a new one. The page's
	// writes must still get one participant that exists for every Slack ID.
	msgs := []Message{{User: "UA", Text: "<@UB> <@UC>"}}
	require.NoError(t, imp.res.resolvePage(t.Context(), room, msgs))
	ids := []int64{imp.res.page["UA"], imp.res.page["UB"], imp.res.page["UC"]}
	assert.Equal(t, []int64{ids[0], ids[0], ids[0]}, ids)
	var exists bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants WHERE id = ?)`), ids[0]).Scan(&exists))
	assert.True(t, exists, "a page must not write a participant a later resolution folded away")
}
