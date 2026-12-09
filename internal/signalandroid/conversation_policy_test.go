package signalandroid

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/signalfixture"
)

// Beeper bridges Signal, so a Signal contact often also appears in a Cold
// Beeper room. The Signal import still supports the number and account ID it
// archived, and the account ID keeps blocking matches with other accounts.
func TestSignalEvidenceStaysEligibleBesideColdChatSighting(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	st := testutil.NewTestStore(t)
	runImport(t, st, dir, t.TempDir())
	var participant int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE phone_number = ?`), signalfixture.AlicePhone).Scan(&participant))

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

	var eligible bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
		store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), participant).Scan(&eligible))
	assert.True(t, eligible, "the Signal import supports the number")

	var other int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT participant_id FROM participant_identifiers
		WHERE identifier_type = ? AND identifier_value = ?`), ACIIdentifierType, signalfixture.CarolACI).Scan(&other))
	summaries, err := st.PersonMatchPairSummariesContext(t.Context(), participant, other)
	require.NoError(err)
	var guards []string
	for _, guard := range summaries.LeftGuardIdentifiers {
		guards = append(guards, guard.Type+":"+guard.Value)
	}
	assert.Contains(t, guards, ACIIdentifierType+":"+signalfixture.AliceACI,
		"the Signal account ID still separates this contact from other accounts")
}
