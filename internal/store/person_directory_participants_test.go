package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectoryPeopleForParticipantsResolvesCadenceAndOmitsUnbound(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	participantID, err := st.EnsureParticipantContext(t.Context(), "lookup-cadence@example.test", "Cadence Person", "")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	days := int64(21)
	_, err = st.SetPersonAttributeValueContext(t.Context(), PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: AttributeSlugContactFrequency,
		Value: AttributeValue{Type: AttributeValueInteger, Integer: &days}, Source: ProvenanceUser,
	})
	require.NoError(err)

	people, err := st.DirectoryPeopleForParticipantsAtContext(t.Context(), []int64{participantID, 999999, participantID, 0, -1}, time.Now().UTC())
	require.NoError(err)
	require.Len(people, 1)
	got, ok := people[participantID]
	require.True(ok)
	assert.Equal(person.ID, got.ID)
	assert.Equal(&days, got.Cadence.FrequencyDays)
	assert.Equal("A", got.Cadence.List)
	assert.Equal(CadenceUnknown, got.Cadence.Status)
	assert.NotContains(people, int64(999999))
}

func TestDirectoryPeopleForParticipantsReturnsEmptyForEmptyInput(t *testing.T) {
	st := openTestStore(t)
	people, err := st.DirectoryPeopleForParticipantsAtContext(t.Context(), nil, time.Now().UTC())
	require.NoError(t, err)
	assert.Empty(t, people)
}

func TestDirectoryPeopleForParticipantsBatchesLookupsAcrossChunks(t *testing.T) {
	// serial: overrides package-level directoryParticipantLookupBatchSize.
	assert := assert.New(t)
	require := require.New(t)

	previous := directoryParticipantLookupBatchSize
	directoryParticipantLookupBatchSize = 2
	t.Cleanup(func() { directoryParticipantLookupBatchSize = previous })

	st := openTestStore(t)
	wantPersonByParticipant := make(map[int64]int64, 5)
	participantIDs := make([]int64, 0, 6)
	for i := 1; i <= 5; i++ {
		pid, err := st.EnsureParticipantContext(
			t.Context(),
			fmt.Sprintf("batch-%d@example.test", i),
			fmt.Sprintf("Batch Person %d", i),
			"",
		)
		require.NoError(err)
		person, _, err := st.CreatePersonFromParticipantContext(t.Context(), pid)
		require.NoError(err)
		wantPersonByParticipant[pid] = person.ID
		participantIDs = append(participantIDs, pid)
	}
	participantIDs = append(participantIDs, 999999)

	people, err := st.DirectoryPeopleForParticipantsAtContext(t.Context(), participantIDs, time.Now().UTC())
	require.NoError(err)
	require.Len(people, 5)
	for pid, wantPersonID := range wantPersonByParticipant {
		got, ok := people[pid]
		require.True(ok, "participant %d missing", pid)
		assert.Equal(wantPersonID, got.ID)
	}
	assert.NotContains(people, int64(999999))
}
