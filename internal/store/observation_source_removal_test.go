package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/subsetcopy"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestConversationPolicyObservationMergeSubsetRoundTrip(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	// Subset is a SQLite export API; exercise its real file-backed path.
	path := filepath.Join(t.TempDir(), "source.db")
	s, err := store.Open(path)
	requirements.NoError(err)
	defer func() { require.NoError(t, s.Close()) }()
	requirements.NoError(s.InitSchema())
	source, err := s.GetOrCreateSource("beeper", "merge-account")
	requirements.NoError(err)
	full, err := s.EnsureConversation(t.Context(), source.ID, "full", "Full")
	requirements.NoError(err)
	cold, err := s.EnsureConversation(t.Context(), source.ID, "cold", "Cold")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "full", conversationpolicy.Full))
	left, err := s.EnsureParticipantByIdentifier("test", "merge-left", "")
	requirements.NoError(err)
	right, err := s.EnsureParticipantByIdentifier("test", "merge-right", "")
	requirements.NoError(err)
	survivor, err := s.RecordContactObservationContext(t.Context(), left, storetest.PolicyObservationInput(source.ID, &cold))
	requirements.NoError(err)
	_, err = s.RecordContactObservationContext(t.Context(), right, storetest.PolicyObservationInput(source.ID, &full))
	requirements.NoError(err)
	requirements.NoError(s.MergeParticipants(right, left))
	assertions.Equal([]int64{full, cold}, storetest.PolicyObservationSupport(t, s, survivor.Observation.Envelope.ID))
	for _, room := range []int64{full, cold} {
		_, err = s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: map[int64]string{full: "full-message", cold: "cold-message"}[room], MessageType: "beeper", SenderID: sql.NullInt64{Int64: left, Valid: true}})
		requirements.NoError(err)
	}
	dst := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), path, dst, 10, subsetcopy.Options{IncludeProfiles: true})
	requirements.NoError(err)
	copied, err := store.Open(filepath.Join(dst, "msgvault.db"))
	requirements.NoError(err)
	defer func() { require.NoError(t, copied.Close()) }()
	assertions.Equal([]int64{full, cold}, storetest.PolicyObservationSupport(t, copied, survivor.Observation.Envelope.ID))
	requirements.NoError(copied.RemoveSource(source.ID))
	assertions.Empty(storetest.PolicyObservationSupport(t, copied, survivor.Observation.Envelope.ID))
}

func TestRecordingTheSameObservationFromTwoSourcesKeepsBothProvenances(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()
	participantID, err := st.EnsureParticipantByIdentifier(
		"beeper", "@multi-source:example.org", "Multi Source",
	)
	require.NoError(err)
	otherSource, err := st.GetOrCreateSource("gmail", "other-source@example.org")
	require.NoError(err)

	var ids []int64
	for _, sourceID := range []int64{f.Source.ID, otherSource.ID} {
		result, err := st.RecordContactObservationContext(
			ctx, participantID, store.ParticipantContactObservationInput{
				SourceID: &sourceID, AddressKind: store.ContactAddressEmail,
				OriginalValue: "shared@example.org",
				Envelope: store.ValueEnvelopeInput{
					Source: store.ProvenanceArchiveObservation,
				},
			},
		)
		require.NoError(err)
		assert.True(result.Created, "source %d", sourceID)
		ids = append(ids, result.Observation.Envelope.ID)
	}
	assert.NotEqual(ids[0], ids[1])

	require.NoError(st.RemoveSource(f.Source.ID))
	observations, err := st.ListParticipantObservationsContext(ctx, participantID, true)
	require.NoError(err)
	require.Len(observations, 1)
	require.NotNil(observations[0].SourceID)
	assert.Equal(otherSource.ID, *observations[0].SourceID)
}
