package line

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/line/linetest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// Beeper bridges LINE, so a LINE contact can also appear in a Cold Beeper
// room. The LINE import still supports the LINE ID it archived.
func TestLineIDStaysEligibleBesideColdChatSighting(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	_, err := Import(t.Context(), st, ImportOptions{Path: linetest.Write(t, t.TempDir(), sampleFixture())})
	require.NoError(err)
	var participant int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT participant_id FROM participant_identifiers
		WHERE identifier_type = ? AND identifier_value = ?`), SourceType, aliceMID).Scan(&participant))

	beeper, err := st.GetOrCreateSource("beeper", "bridge-account")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), beeper.ID, "cold-room", "Cold room")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(t.Context(), beeper.ID, "cold-room", conversationpolicy.Cold))
	_, err = st.UpsertMessage(&store.Message{
		SourceID: beeper.ID, ConversationID: room, SourceMessageID: "cold-sighting",
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: participant, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))

	eligible := store.FullParticipantIdentifierWhereSQLite("pi")
	if st.IsPostgreSQL() {
		eligible = store.FullParticipantIdentifierWherePostgres("pi")
	}
	var supported bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participant_identifiers pi
		WHERE pi.participant_id = ? AND pi.identifier_type = ? AND `+eligible+`)`), participant, SourceType).Scan(&supported))
	assert.True(t, supported, "the LINE import supports the LINE ID it archived")
}
