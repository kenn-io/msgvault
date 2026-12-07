package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSubsetOwnerObservationEvidenceStaysWithinSelectedMessages(t *testing.T) {
	testutil.SkipIfPostgres(t, "subset export reads a SQLite archive")
	for _, merged := range []bool{false, true} {
		name := "adopted"
		if merged {
			name = "merged"
		}
		t.Run(name, func(t *testing.T) {
			const quote = "I run along the secret violet trail"
			f, in, generation := observationBatchFixture(t, quote)
			id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
			applyObservationInput(t, f.store, in, generation) // Reinforcement history also contains a quote.
			_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content, Actor: "owner"})
			require.NoError(t, err)
			f.insertMessage(t, "selected-newer", "email", f.aliceID, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			if merged {
				observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			}
			var sourceEventDetails string
			require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT COALESCE(group_concat(detail,''),'') FROM person_observation_events WHERE observation_id=?`, id).Scan(&sourceEventDetails))
			require.Contains(t, sourceEventDetails, quote)
			var sequence int
			var database, sourcePath string
			require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `PRAGMA database_list`).Scan(&sequence, &database, &sourcePath))
			require.NoError(t, f.store.Close())
			for _, count := range []int{1, 100} {
				destinationDir := t.TempDir()
				result, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, count, store.CopySubsetOptions{IncludeIdentity: true, IncludeProfiles: true, IncludeAttributes: true, IncludeVCardResources: true})
				require.NoError(t, err)
				destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, destination.Close()) })
				var storedEventDetails string
				require.NoError(t, destination.DB().QueryRowContext(t.Context(), `SELECT COALESCE(group_concat(detail,''),'') FROM person_observation_events WHERE observation_id=?`, id).Scan(&storedEventDetails))
				if count == 100 {
					assert.Contains(t, storedEventDetails, quote)
				} else {
					assert.NotContains(t, storedEventDetails, quote)
				}
				detail, err := destination.GetPersonObservation(t.Context(), id)
				require.NoError(t, err)
				if count == 100 {
					require.Len(t, detail.Evidence, 1)
					assert.Equal(t, quote, detail.Evidence[0].Quote)
					assert.Equal(t, 1, detail.MentionCount)
					assert.NotNil(t, detail.FirstSeenAt)
				} else {
					assert.Empty(t, detail.Evidence)
					var retained string
					require.NoError(t, destination.DB().QueryRowContext(t.Context(), `SELECT retained_citations FROM person_observations WHERE id=?`, id).Scan(&retained))
					assert.NotContains(t, retained, quote)
					for _, event := range detail.Events {
						assert.NotContains(t, event.Detail, quote)
					}
				}
				if merged {
					t.Run("incomplete-history-packet", func(t *testing.T) {
						assert.Zero(t, result.PersonMergePackets)
						assert.Positive(t, result.OmittedPersonMergePackets)
					})
				}
			}
		})
	}
}
