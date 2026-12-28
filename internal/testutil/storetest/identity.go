package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// MergedAliasEnvelopeFixture persists a non-source-native sent message whose
// sender is an alias participant, then merges that participant into the
// primary one — after which the alias survives ONLY in the message's 'from'
// envelope snapshot. Confirming the alias afterwards must still repair the
// message's identity attribution.
func MergedAliasEnvelopeFixture(t *testing.T) (*Fixture, int64) {
	t.Helper()
	f := New(t)

	aliasID := f.EnsureParticipant("alias@example.test", "Alias", "example.test")
	primaryID := f.EnsureParticipant("primary@example.test", "Primary", "example.test")

	messageID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			ConversationID:  f.ConvID,
			SourceID:        f.Source.ID,
			SourceMessageID: "sent-from-merged-alias",
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC), Valid: true},
			SenderID:        sql.NullInt64{Int64: aliasID, Valid: true},
			SizeEstimate:    100,
		},
		Recipients: []store.RecipientSet{{
			Type:           "from",
			ParticipantIDs: []int64{aliasID},
			DisplayNames:   []string{"Alias"},
			EmailAddresses: []string{"alias@example.test"},
		}},
	})
	require.NoError(t, err, "persist message sent from alias")

	require.NoError(t, f.Store.MergeParticipants(aliasID, primaryID), "merge alias into primary")

	var isFromMe, identityIsFromMe bool
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT is_from_me, identity_is_from_me FROM messages WHERE id = ?
	`), messageID).Scan(&isFromMe, &identityIsFromMe), "read pre-confirmation attribution")
	require.False(t, isFromMe, "fixture message must start unattributed")
	require.False(t, identityIsFromMe, "fixture message must start without identity attribution")

	return f, messageID
}

// NormalizeEdge orders a participant pair for lookup in participant_links.
func NormalizeEdge(a, b int64) (int64, int64) {
	if a > b {
		return b, a
	}
	return a, b
}

func PolicyObservationFixture(t *testing.T) (*store.Store, int64, int64, int64, int64) {
	t.Helper()
	s := testutil.NewTestStore(t)
	s.DB().SetMaxOpenConns(1)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	source, err := s.GetOrCreateSource("beeper", "observation-account")
	require.NoError(t, err)
	full, err := s.EnsureConversation(t.Context(), source.ID, "full", "Full")
	require.NoError(t, err)
	cold, err := s.EnsureConversation(t.Context(), source.ID, "cold", "Cold")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "full", conversationpolicy.Full))
	pid, err := s.EnsureParticipantByIdentifier("beeper", "synthetic-user", "Synthetic User")
	require.NoError(t, err)
	return s, source.ID, full, cold, pid
}

func PolicyObservationInput(source int64, room *int64) store.ParticipantContactObservationInput {
	return store.ParticipantContactObservationInput{SourceID: &source, ConversationID: room, AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.org", ProviderUserID: new("provider:synthetic-user"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}}
}

func PolicyObservationSupport(t *testing.T, s *store.Store, id int64) []int64 {
	t.Helper()
	rows, err := s.DB().QueryContext(t.Context(), s.Rebind(`SELECT conversation_id FROM participant_contact_observation_conversations WHERE observation_id=? ORDER BY conversation_id`), id)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// SeedFullObservationSupport gives legacy matching fixtures explicit full
// conversation provenance. Production never infers these support edges.
func SeedFullObservationSupport(t *testing.T, s *store.Store) {
	t.Helper()
	rows, err := s.DB().QueryContext(t.Context(), `SELECT id,source_id FROM participant_contact_observations WHERE source_id IS NOT NULL`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	type support struct{ observation, source int64 }
	var pending []support
	for rows.Next() {
		var item support
		require.NoError(t, rows.Scan(&item.observation, &item.source))
		pending = append(pending, item)
	}
	require.NoError(t, rows.Err())
	rooms := map[int64]int64{}
	for _, item := range pending {
		room, ok := rooms[item.source]
		if !ok {
			room = FullObservationRoom(t, s, item.source)
			rooms[item.source] = room
		}
		_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO participant_contact_observation_conversations(observation_id,conversation_id) VALUES(?,?) ON CONFLICT(observation_id,conversation_id) DO NOTHING`), item.observation, room)
		require.NoError(t, err)
	}
}
