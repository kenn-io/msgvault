package store_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const erasedObservationQuote = "I run along the secret violet trail"

// hardDeleteObservationMessage permanently deletes the fixture's cited message
// by folding it into a newer message, and returns the cited and kept IDs.
func hardDeleteObservationMessage(t *testing.T, f personSweepJournalFixture, batch string) (int64, int64) {
	t.Helper()
	ctx := t.Context()
	var cited int64
	require.NoError(t, f.store.DB().QueryRowContext(ctx,
		`SELECT id FROM messages WHERE source_message_id='observation'`).Scan(&cited))
	kept := f.insertMessage(t, batch+"-kept", "email", f.aliceID, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	_, err := f.store.MergeDuplicates(ctx, kept, []int64{cited}, batch)
	require.NoError(t, err)
	_, err = f.store.DeleteDedupedBatchContext(ctx, batch)
	require.NoError(t, err)
	var remaining int
	require.NoError(t, f.store.DB().QueryRowContext(ctx, f.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id=?`), cited).Scan(&remaining))
	require.Zero(t, remaining, "the cited message is permanently deleted")
	return cited, kept
}

func storedObservationText(t *testing.T, st *store.Store) []string {
	t.Helper()
	var texts []string
	for _, query := range []string{
		`SELECT retained_citations FROM person_observations`,
		`SELECT detail FROM person_observation_events`,
	} {
		func() {
			rows, err := st.DB().QueryContext(t.Context(), query)
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var text string
				require.NoError(t, rows.Scan(&text))
				texts = append(texts, text)
			}
			require.NoError(t, rows.Err())
		}()
	}
	return texts
}

// Deleting a cited message for good erases every quote copy an observation
// keeps, after a merge as well, while the statement itself stays.
func TestObservationMessageHardDeleteErasesQuoteCopies(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, in, generation := observationBatchFixture(t, erasedObservationQuote)
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	applyObservationInput(t, f.store, in, generation) // Reinforcement history also holds the quote.
	// A later reinforcement quotes a different span of the same evidence.
	const partial = "secret violet trail"
	alternate := in
	alternate.Proposals = slices.Clone(in.Proposals)
	support := in.Proposals[0].Support[0]
	offset := strings.Index(support.Evidence.Excerpt, partial)
	require.NotEqual(-1, offset)
	support.Quote = partial
	support.QuoteStart = utf8.RuneCountInString(support.Evidence.Excerpt[:offset])
	alternate.Proposals[0].Support = []personobs.SupportInput{support}
	applyObservationInput(t, f.store, alternate, generation)
	_, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content, Actor: "owner"})
	require.NoError(err)
	observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	stored := strings.Join(storedObservationText(t, f.store), "\n")
	require.Contains(stored, erasedObservationQuote)
	require.Contains(stored, `"`+partial+`"`, "the partial span is stored as its own quote")
	// The merge kept a retained copy of the quote as well as the event.
	var retained string
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
		`SELECT retained_citations FROM person_observations WHERE id=?`), id).Scan(&retained))
	require.Contains(retained, erasedObservationQuote)

	hardDeleteObservationMessage(t, f, "observation-erase-copies")

	for _, text := range storedObservationText(t, f.store) {
		assert.NotContains(text, partial)
	}
	detail := observationGet(t, f.store, id)
	assert.Equal(in.Proposals[0].Content, detail.Content)
	assert.NotEmpty(detail.Events)
	for _, citation := range detail.Evidence {
		assert.Empty(citation.Quote)
	}
}

// A message imported after a purge can take the purged message's ID. A
// profile subset must match the cited message by its source coordinates, so
// a quote that erasure has not reached yet is not exported under the new
// message.
func TestSubsetSkipsCitationWhoseMessageIDWasReused(t *testing.T) {
	testutil.SkipIfPostgres(t, "subset export reads a SQLite archive")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f, in, generation := observationBatchFixture(t, erasedObservationQuote)
	id := applyObservationInput(t, f.store, in, generation).Items[0].ObservationID
	_, err := f.store.AddOwnerObservation(ctx, personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content, Actor: "owner"})
	require.NoError(err)
	var cited int64
	require.NoError(f.store.DB().QueryRowContext(ctx,
		`SELECT id FROM messages WHERE source_message_id='observation'`).Scan(&cited))
	// Delete the only message without the erase pass, as a purge whose
	// erasure has not run yet would leave it.
	_, err = f.store.DB().ExecContext(ctx, `DELETE FROM messages WHERE id=?`, cited)
	require.NoError(err)
	reused := f.insertMessage(t, "observation-reused", "email", f.aliceID, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	require.Equal(cited, reused, "the next import takes the purged message's ID")
	var excerpt string
	require.NoError(f.store.DB().QueryRowContext(ctx,
		`SELECT excerpt FROM person_fact_evidence ORDER BY id LIMIT 1`).Scan(&excerpt))
	require.Contains(excerpt, erasedObservationQuote, "the stale quote is still stored")

	var sequence int
	var database, sourcePath string
	require.NoError(f.store.DB().QueryRowContext(ctx, `PRAGMA database_list`).Scan(&sequence, &database, &sourcePath))
	require.NoError(f.store.Close())
	destinationDir := t.TempDir()
	_, err = store.CopySubsetWithOptions(ctx, sourcePath, destinationDir, 100, store.CopySubsetOptions{IncludeIdentity: true, IncludeProfiles: true, IncludeAttributes: true, IncludeVCardResources: true})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	for _, text := range storedObservationText(t, destination) {
		assert.NotContains(text, erasedObservationQuote)
	}
	detail, err := destination.GetPersonObservation(ctx, id)
	require.NoError(err)
	assert.Equal(in.Proposals[0].Content, detail.Content)
	assert.Empty(detail.Evidence)
}

// A merged observation's retained citation stops counting as support once
// its message is purged, even when a later import reuses the message ID.
func TestRetainedCitationSupportIgnoresReusedMessageID(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite reuses the highest message ID")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f, in, generation := observationBatchFixture(t, erasedObservationQuote)
	applyObservationInput(t, f.store, in, generation)
	_, err := f.store.AddOwnerObservation(ctx, personobs.OwnerInput{PersonID: in.PersonID, Content: in.Proposals[0].Content, Actor: "owner"})
	require.NoError(err)
	observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	cited, kept := hardDeleteObservationMessage(t, f, "observation-retained-reuse")
	supported := func() int {
		page, err := f.store.ListPersonObservations(ctx, f.bobPersonID, personobs.Filter{})
		require.NoError(err)
		require.Len(page.Items, 1)
		return page.Items[0].SupportedCount
	}
	before := supported()
	_, err = f.store.DB().ExecContext(ctx, `DELETE FROM messages WHERE id=?`, kept)
	require.NoError(err)
	reused := f.insertMessage(t, "observation-reused", "email", f.aliceID, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	require.Equal(cited, reused, "the next import takes the purged message's ID")
	assert.Equal(before, supported())
}
