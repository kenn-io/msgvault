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
	owner, err := st.EnsureParticipantContext(t.Context(), "user@example.com", "User", "example.com")
	require.NoError(t, err)
	// Three Slack IDs share a contact without an address. The profile of one of
	// them names the address of an existing contact.
	bare, err := imp.res.resolveID(t.Context(), "UC", room)
	require.NoError(t, err)
	for _, user := range []string{"UA", "UB"} {
		require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), bare, participantIdentifierType, imp.res.identifierValue(user)))
	}
	imp.res.users["UB"] = User{ID: "UB", Profile: UserProfile{Email: "user@example.com"}}
	// Each sighting is admitted against the room again, and a later
	// resolution can fold an earlier participant into a new one. The page's
	// writes must still get one participant that exists for every Slack ID.
	msgs := []Message{{User: "UA", Text: "<@UB> <@UC>"}}
	require.NoError(t, imp.res.resolvePage(t.Context(), room, msgs))
	ids := []int64{imp.res.page["UA"], imp.res.page["UB"], imp.res.page["UC"]}
	assert.Equal(t, []int64{owner, owner, owner}, ids, "a page must not write a participant a later resolution folded away")
}
