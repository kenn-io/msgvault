package store

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personobs"
)

func TestSubsetOwnerObservationsRequireProfileOptIn(t *testing.T) {
	sourcePath := createTestSourceDB(t, t.TempDir(), 5)
	source, err := Open(sourcePath)
	require.NoError(t, err)
	person, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(t, err)
	row, err := source.AddOwnerObservation(t.Context(), personobs.OwnerInput{
		PersonID: person.ID, Content: "[PERSON] prefers morning calls", Actor: "owner",
	})
	require.NoError(t, err)
	row, err = source.DecidePersonObservation(t.Context(), personobs.Decision{
		ObservationID: row.ID, Action: personobs.DecisionActionPin, ExpectedUpdatedAt: row.UpdatedAt, Actor: "owner",
	})
	require.NoError(t, err)
	require.NoError(t, source.Close())
	for _, include := range []bool{false, true} {
		t.Run(map[bool]string{false: "without-profiles", true: "with-profiles"}[include], func(t *testing.T) {
			destinationDir := t.TempDir()
			_, err := CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 5, CopySubsetOptions{
				IncludeIdentity: true, IncludeProfiles: include,
			})
			require.NoError(t, err)
			destination, err := Open(filepath.Join(destinationDir, "msgvault.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, destination.Close()) })
			page, err := destination.ListPersonObservations(t.Context(), person.ID, personobs.Filter{})
			require.NoError(t, err)
			if !include {
				assert.Empty(t, page.Items)
				return
			}
			require.Len(t, page.Items, 1)
			assert.Equal(t, row.Content, page.Items[0].Content)
			assert.True(t, page.Items[0].Pinned)
			detail, err := destination.GetPersonObservation(t.Context(), row.ID)
			require.NoError(t, err)
			assert.NotEmpty(t, detail.Events)
		})
	}
}
