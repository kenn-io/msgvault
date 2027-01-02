package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/subsetcopy"
)

func TestCopySubsetPreservesInferenceDebtWithoutApproval(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir(), 5)
	source, err := Open(sourcePath)
	r.NoError(err)

	// Every person except the last takes part in a selected message.
	people := map[string]int64{}
	for i, name := range []string{"approved", "historical", "without state", "manual", "nonportable", "employed", "excluded"} {
		person := inferencePerson(t, source, fmt.Sprintf("subset-person-%d@example.test", i))
		people[name] = person.ID
		if name != "excluded" {
			_, err = source.db.ExecContext(ctx, `INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (1, ?, 'cc')`, person.ParticipantIDs[0])
			r.NoError(err)
		}
	}
	for _, name := range []string{"approved", "historical", "without state", "excluded"} {
		inferenceNote(t, source, people[name], ProvenanceExtraction, "Inferred note")
	}
	inferenceNote(t, source, people["historical"], ProvenanceUser, "Declared replacement")
	inferenceNote(t, source, people["manual"], ProvenanceUser, "Declared note")
	channel := "chat"
	_, err = source.SetPersonAttributeValueContext(ctx, PersonAttributeValueInput{
		PersonID: people["nonportable"], DefinitionSlug: AttributeSlugPrimaryChannel,
		Value: AttributeValue{Type: AttributeValueText, Text: &channel}, Source: ProvenanceExtraction,
	})
	r.NoError(err)
	org, err := source.CreateOrganizationContext(ctx, OrganizationInput{Name: "Example Org"})
	r.NoError(err)
	for name, provenance := range map[string]Provenance{"employed": ProvenanceExtraction, "manual": ProvenanceUser} {
		_, err = source.AddEmploymentContext(ctx, EmploymentInput{PersonID: people[name], OrganizationID: org.ID, Title: new("Engineer"), Source: provenance})
		r.NoError(err)
	}
	// A merged enrichment-created person keeps its inferred name row as the owner
	// of display_name.
	created, err := source.CreateStandalonePersonContext(ctx, PersonCreateInput{Name: "Alex Agent", Source: ProvenanceEnrichment})
	r.NoError(err)
	promoted, _, err := source.CreatePersonFromParticipant(1)
	r.NoError(err)
	_, err = source.MergePersonsContext(ctx, PersonMergeRequest{
		SurvivorID: created.ID, AbsorbedID: promoted.ID,
		ExpectedSurvivorRevision: created.Revision, ExpectedAbsorbedRevision: promoted.Revision,
		IdempotencyKey: "subset-display-name-owner", Actor: "test",
	})
	r.NoError(err)
	people["inferred name"] = created.ID
	book := inferenceMigrationBook(t, source)
	approved := map[string]int64{"approved": 9, "historical": 7, "employed": 6}
	for name, revision := range approved {
		_, err = source.db.ExecContext(ctx, `UPDATE person_carddav_inference_state SET inference_revision=?, approved_revision=?,
 approved_connection_generation=1, approved_address_book_id=? WHERE person_id=?`, revision, revision, book.ID, people[name])
		r.NoError(err)
	}
	_, err = source.db.ExecContext(ctx, `DELETE FROM person_carddav_inference_state WHERE person_id IN (?, ?)`, people["without state"], people["inferred name"])
	r.NoError(err)

	// A saved revision is copied whenever profiles or attributes are, even if
	// the inferred value itself is left out. Without one, only a copied inferred
	// value starts a review.
	for _, test := range []struct {
		name        string
		options     subsetcopy.Options
		legacyTable bool
		want        map[string]int64
	}{
		{name: "attributes", options: subsetcopy.Options{IncludeAttributes: true}, want: map[string]int64{"approved": 9, "historical": 7, "without state": 1, "employed": 6}},
		{name: "profiles", options: subsetcopy.Options{IncludeProfiles: true}, want: map[string]int64{"approved": 9, "historical": 7, "employed": 6, "inferred name": 1}},
		{name: "identity only", want: map[string]int64{}},
		// This case drops the source table, so it runs last.
		{
			name: "source without table", options: subsetcopy.Options{IncludeProfiles: true, IncludeAttributes: true}, legacyTable: true,
			want: map[string]int64{"approved": 1, "without state": 1, "employed": 1, "inferred name": 1},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			if test.legacyTable {
				_, err := source.db.ExecContext(t.Context(), `DROP TABLE person_carddav_inference_state`)
				require.NoError(err)
			}
			destinationDir := filepath.Join(t.TempDir(), "subset")
			_, err := CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 5, test.options)
			require.NoError(err)
			destination, err := Open(filepath.Join(destinationDir, "msgvault.db"))
			require.NoError(err)
			t.Cleanup(func() { require.NoError(destination.Close()) })
			checkRevisions := func() {
				t.Helper()
				var stateRows int
				require.NoError(destination.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM person_carddav_inference_state`).Scan(&stateRows))
				assert.Equal(len(test.want), stateRows)
				for name, id := range people {
					assert.Equal(test.want[name], inferenceRevision(t, destination, id), name)
				}
			}
			// Check before InitSchema: the completed transfer itself must establish
			// debt, including when the empty destination already ledgered migration.
			checkRevisions()
			require.NoError(destination.withReadSnapshotContext(t.Context(), func(tx *loggedTx) error {
				for name := range test.want {
					state, err := destination.getCardDAVInferenceExportStateTx(t.Context(), tx, people[name])
					require.NoError(err)
					assert.Zero(state.ApprovedRevision, name)
					assert.Nil(state.ApprovedConnectionGeneration, name)
					assert.Nil(state.ApprovedAddressBookID, name)
					assert.Empty(state.ApprovedVCardVersion, name)
				}
				return nil
			}))
			// The excluded person has no selected message, so inference state alone
			// must not carry them into the subset.
			_, err = destination.GetPersonContext(t.Context(), people["excluded"])
			require.ErrorIs(err, ErrPersonNotFound)
			var accounts, books int
			require.NoError(destination.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM carddav_accounts), (SELECT COUNT(*) FROM carddav_address_books)`).Scan(&accounts, &books))
			assert.Zero(accounts)
			assert.Zero(books)
			if test.legacyTable {
				require.NoError(destination.InitSchema())
				checkRevisions()
				return
			}
			names, err := destination.ListPersonNamesContext(t.Context(), created.ID, true)
			require.NoError(err)
			if test.options.IncludeProfiles {
				// Retiring the copied name must clear the display name it owns, or the
				// stale name stays exported as FN.
				require.Len(names, 1)
				require.NoError(destination.SupersedePersonNameContext(t.Context(), created.ID, names[0].Envelope.ID, nil))
			} else {
				assert.Empty(names)
			}
			copied, err := destination.GetPersonContext(t.Context(), created.ID)
			require.NoError(err)
			assert.Nil(copied.DisplayName, "an inferred display name must not become a declared one")
			for name, revision := range approved {
				var kept int64
				require.NoError(source.db.QueryRowContext(t.Context(), `SELECT approved_revision FROM person_carddav_inference_state WHERE person_id=? AND inference_revision=?`, people[name], revision).Scan(&kept))
				assert.Equal(revision, kept, "copy must not revoke source approval")
			}
		})
	}
	r.NoError(source.Close())
}
