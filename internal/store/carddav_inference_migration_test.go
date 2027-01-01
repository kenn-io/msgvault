package store

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/vcard"
)

func inferenceMigrationBook(t *testing.T, st *Store) carddavrecord.AddressBook {
	t.Helper()
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example.test/dav", Username: "example", PrincipalURL: "https://contacts.example.test/principal/", HomeURL: "https://contacts.example.test/books/",
		Books: []CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example.test/books/personal/", DisplayName: "Personal", CanCreate: &allowed}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)
	return books[0]
}

func inferenceMigrationPublication(t *testing.T, st *Store, id int64, book carddavrecord.AddressBook, pending bool) {
	t.Helper()
	if pending {
		snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), id)
		require.NoError(t, err)
		// Persist the legacy fixture directly: current preparation now correctly
		// refuses the historical unreviewed inference this upgrade test models.
		_, err = st.db.Exec(`INSERT INTO carddav_publications
   (person_id, desired, address_book_id, href, pending_operation, outgoing_body,
    outgoing_semantic_hash, local_hash, connection_generation, book_sync_revision,
    mapping_revision, mutation_revision, pending_started_at)
   SELECT ?, TRUE, ?, ?, 'create', ?, 'legacy', ?, connection_generation, ?, 0, 1, CURRENT_TIMESTAMP
   FROM carddav_accounts WHERE id = 1`, id, book.ID, fmt.Sprintf("%s%d.vcf", book.CanonicalURL, id),
			[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Example\r\nEND:VCARD\r\n"), snapshot.Fingerprint, book.SyncRevision)
		require.NoError(t, err)
		return
	}
	_, err := st.db.Exec(`INSERT INTO carddav_publications (person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`, id, book.ID, fmt.Sprintf("%s%d.vcf", book.CanonicalURL, id))
	require.NoError(t, err)
}

func runLegacyInferenceUpgrade(t *testing.T, st *Store) {
	t.Helper()
	// Remove only the new table and ledger entry, then let actual InitSchema
	// recreate the table and run the migration against persisted legacy data.
	_, err := st.db.Exec(`DROP TABLE person_carddav_inference_state`)
	require.NoError(t, err)
	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportState)
	require.NoError(t, err)
	require.NoError(t, st.InitSchema())
}

// inferenceMigrationPerson adds another tracked person, so one upgrade can
// cover many histories.
func inferenceMigrationPerson(t *testing.T, st *Store, name string) int64 {
	t.Helper()
	participantID, err := st.EnsureParticipant(name+"@example.com", name, "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(t, err)
	return person.ID
}

func TestCardDAVInferenceMigrationCurrentAndHistoricalContributors(t *testing.T) {
	st, _, targets := newPersonFactProjectionStore(t)
	book := inferenceMigrationBook(t, st)
	type migrated struct {
		scenario string
		person   int64
		want     int64
	}
	var people []migrated
	for i, scenario := range []string{"current", "desired history", "pending history", "unpublished history", "nonportable history", "rejected", "deleted employment", "unpublished deleted employment", "legacy mapped attribute"} {
		t.Run(scenario, func(t *testing.T) {
			require := require.New(t)
			id := inferenceMigrationPerson(t, st, fmt.Sprintf("contributor-%d", i))
			want := int64(1)
			switch scenario {
			case "deleted employment", "unpublished deleted employment":
				name, domain := fmt.Sprintf("Example Org %d", i), fmt.Sprintf("employer-%d.example", i)
				org := createPersonFactOrganization(t, st, name, domain)
				target := projectionTargetBySlug(t, st, "employment")
				claim := personFactProjectionClaim(id, target, fmt.Sprintf(`{"organization":{"id":%d,"name":%q,"domain":%q},"title":"Engineer"}`, org.ID, name, domain), "employment")
				result, err := st.ApplyPersonFactGenerationContext(t.Context(), personFactProjectionInput(id, "employment", []personfacts.ProposedClaim{claim}, nil), nil)
				require.NoError(err)
				require.Len(result.Projections, 1)
				emp, err := st.GetEmploymentContext(t.Context(), result.Projections[0].RowID)
				require.NoError(err)
				require.NoError(st.DeleteEmploymentContext(t.Context(), emp.ID, emp.Revision))
				if scenario == "unpublished deleted employment" {
					want = 0
				}
			case "rejected":
				claim := personFactProjectionClaim(id, targets[AttributeSlugNotes], `42`, "invalid")
				result, err := st.ApplyPersonFactGenerationContext(t.Context(), personFactProjectionInput(id, "invalid", []personfacts.ProposedClaim{claim}, nil), nil)
				require.NoError(err)
				require.Empty(result.Projections)
				want = 0
			case "nonportable history":
				_, err := st.SetPersonAttributeValueContext(t.Context(), PersonAttributeValueInput{PersonID: id, DefinitionSlug: AttributeSlugPrimaryChannel, Value: AttributeValue{Type: AttributeValueText, Text: new("chat")}, Source: ProvenanceExtraction})
				require.NoError(err)
				want = 0
			default:
				slug := AttributeSlugNotes
				if scenario == "legacy mapped attribute" {
					definition, err := st.CreateAttributeDefinitionContext(t.Context(), AttributeDefinitionInput{
						UniversalID: "legacy-review-field", ObjectType: AttributeObjectPerson, Slug: "legacy_review_field", Label: "Legacy review field", ValueType: AttributeValueText, FieldType: AttributeFieldText, Cardinality: AttributeCardinalitySingle, Ownership: AttributeOwnershipUser, APIMutable: true, VCardProperty: new("X-LEGACY"),
					})
					require.NoError(err)
					slug = definition.Slug
				}
				_, err := st.SetPersonAttributeValueContext(t.Context(), PersonAttributeValueInput{PersonID: id, DefinitionSlug: slug, Value: AttributeValue{Type: AttributeValueText, Text: new("Earlier note")}, Source: ProvenanceExtraction})
				require.NoError(err)
				if scenario == "legacy mapped attribute" {
					values, err := st.ListPersonAttributeValuesContext(t.Context(), id, PersonAttributeQuery{DefinitionSlug: slug})
					require.NoError(err)
					require.Len(values, 1)
					envelope, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:example\r\nFN:Example\r\nNOTE:Earlier note\r\nEND:VCARD\r\n"))
					require.NoError(err)
					envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
					envelope.SourceResourceUID = fmt.Sprintf("%s%d.vcf", book.CanonicalURL, id)
					for _, property := range envelope.PropertyTree {
						if property.Property.Name == "NOTE" {
							envelope.NativeMappings = []vcard.NativeMapping{{Identity: property.Identity, Table: "person_attribute_values", RowID: values[0].ID, Field: "value", Kind: vcard.HandlingNative}}
						}
					}
					envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
					_, err = st.PutVCardResourceEnvelopeContext(t.Context(), VCardResourceEnvelopeInput{PersonID: id, Envelope: envelope})
					require.NoError(err)
					// Model an old custom mapping whose definition no longer exports.
					_, err = st.db.Exec(`UPDATE attribute_definitions SET vcard_property = NULL, is_active = FALSE WHERE id = ?`, values[0].DefinitionID)
					require.NoError(err)
				}
				if scenario != "current" && scenario != "legacy mapped attribute" {
					inferenceNote(t, st, id, ProvenanceUser, "Declared replacement")
				}
				if scenario == "unpublished history" {
					want = 0
				}
			}
			if scenario != "current" && scenario != "unpublished history" && scenario != "unpublished deleted employment" {
				inferenceMigrationPublication(t, st, id, book, scenario == "pending history")
			}
			people = append(people, migrated{scenario, id, want})
		})
	}
	counts := func() (values, decisions int) {
		require.NoError(t, st.db.QueryRow(`SELECT COUNT(*) FROM person_attribute_values`).Scan(&values))
		require.NoError(t, st.db.QueryRow(`SELECT COUNT(*) FROM person_fact_decisions`).Scan(&decisions))
		return values, decisions
	}
	valuesBefore, decisionsBefore := counts()
	runLegacyInferenceUpgrade(t, st)
	for _, person := range people {
		assert.Equal(t, person.want, inferenceRevision(t, st, person.person), person.scenario)
	}
	require.NoError(t, st.InitSchema())
	for _, person := range people {
		assert.Equal(t, person.want, inferenceRevision(t, st, person.person), "%s after another open", person.scenario)
	}
	valuesAfter, decisionsAfter := counts()
	assert.Equal(t, valuesBefore, valuesAfter)
	assert.Equal(t, decisionsBefore, decisionsAfter)
}

func TestCardDAVInferenceMigrationPreservesNewerState(t *testing.T) {
	require := require.New(t)
	st, id, _ := newPersonFactProjectionStore(t)
	book := inferenceMigrationBook(t, st)
	inferenceNote(t, st, id, ProvenanceExtraction, "Current")
	_, err := st.db.Exec(`UPDATE person_carddav_inference_state SET inference_revision=9, approved_revision=8, approved_connection_generation=1, approved_address_book_id=? WHERE person_id=?`, book.ID, id)
	require.NoError(err)
	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name=?`, migrationCardDAVInferenceExportState)
	require.NoError(err)
	for range 2 {
		require.NoError(st.InitSchema())
		require.NoError(st.withReadSnapshotContext(t.Context(), func(tx *loggedTx) error {
			state, err := st.getCardDAVInferenceExportStateTx(t.Context(), tx, id)
			require.NoError(err)
			assert.Equal(t, carddavrecord.InferenceExportState{PersonID: id, InferenceRevision: 9, ApprovedRevision: 8, ApprovedConnectionGeneration: new(int64(1)), ApprovedAddressBookID: &book.ID}, state)
			return nil
		}))
	}
}

func TestCardDAVInferenceMigrationRunsAfterLegacyColumnMigrations(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "legacy.db")
	st := sqliteTestStoreAt(t, path)
	_, err := st.db.Exec(`INSERT INTO persons(vcard_uid, display_name) VALUES ('legacy', 'Legacy Person')`)
	require.NoError(err)
	// An archive from before is_sensitive existed gains that column only from
	// LegacyColumnMigrations, so the backfill's projection must not run first.
	_, err = st.db.Exec(`ALTER TABLE attribute_definitions DROP COLUMN is_sensitive`)
	require.NoError(err)
	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportState)
	require.NoError(err)
	require.NoError(st.Close())

	reopened, err := Open(path)
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	applied, err := reopened.IsMigrationAppliedContext(t.Context(), migrationCardDAVInferenceExportState, 1)
	require.NoError(err)
	require.True(applied)
}

func TestCardDAVInferenceMigrationV2MarksInferredContactProfilesForReview(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "upgraded.db")
	st := sqliteTestStoreAt(t, path)
	var contactOnly, declared int64
	require.NoError(st.db.QueryRow(`INSERT INTO persons(vcard_uid, display_name) VALUES ('contact-only', 'Contact Only') RETURNING id`).Scan(&contactOnly))
	require.NoError(st.db.QueryRow(`INSERT INTO persons(vcard_uid, display_name) VALUES ('declared', 'Declared') RETURNING id`).Scan(&declared))
	require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
		for _, person := range []struct {
			id     int64
			source Provenance
		}{{contactOnly, ProvenanceEnrichment}, {declared, ProvenanceUser}} {
			if _, err := st.addPersonContactPointTx(t.Context(), tx, person.id, PersonContactPointInput{
				AddressKind: ContactAddressEmail, OriginalValue: "person" + strconv.FormatInt(person.id, 10) + "@example.com",
				Envelope: ValueEnvelopeInput{Source: person.source},
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err := st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportStateV2)
	require.NoError(err)
	require.NoError(st.Close())

	reopened, err := Open(path)
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	for _, name := range []string{migrationCardDAVInferenceExportState, migrationCardDAVInferenceExportStateV2} {
		applied, err := reopened.IsMigrationAppliedContext(t.Context(), name, 1)
		require.NoError(err)
		assert.True(applied, name)
	}
	assert.Equal(int64(1), inferenceRevision(t, reopened, contactOnly))
	assert.Zero(inferenceRevision(t, reopened, declared))
}

func TestCardDAVInferenceMigrationV2FindsPendingUpdateMappingsForRetiredInferredContacts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, personID, _ := newPersonFactProjectionStore(t)
	book := inferenceMigrationBook(t, st)
	contact, err := st.AddPersonContactPointContext(t.Context(), personID, PersonContactPointInput{
		AddressKind: ContactAddressEmail, OriginalValue: "retired@example.test",
		Envelope: ValueEnvelopeInput{Source: ProvenanceEnrichment},
	})
	require.NoError(err)
	envelope, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Retired Contact\r\nEMAIL:retired@example.test\r\nEND:VCARD\r\n"))
	require.NoError(err)
	var emailIdentity vcard.PropertyIdentity
	for _, occurrence := range envelope.PropertyTree {
		if occurrence.Property.Name == "EMAIL" {
			emailIdentity = occurrence.Identity
			break
		}
	}
	require.NotEmpty(emailIdentity)
	envelope.NativeMappings = []vcard.NativeMapping{{
		Identity: emailIdentity, Table: personmerge.PersonContactPointsTableName, RowID: contact.Envelope.ID,
		Field: "original_value", Kind: vcard.HandlingNative,
	}}
	envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	metadata, err := vcard.MarshalResourceMetadata(envelope)
	require.NoError(err)
	inferenceMigrationPublication(t, st, personID, book, false)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.db.Exec(`UPDATE carddav_publications
        SET pending_operation=?, outgoing_body=?, outgoing_semantic_hash=?, local_hash=?,
            connection_generation=(SELECT connection_generation FROM carddav_accounts WHERE id=1),
            book_sync_revision=?, mapping_revision=1, mutation_revision=1,
            outgoing_envelope_metadata=?, pending_started_at=CURRENT_TIMESTAMP
        WHERE person_id=?`, carddavrecord.MutationUpdate, envelope.StoredBody, "legacy-update", snapshot.Fingerprint,
		book.SyncRevision, metadata, personID)
	require.NoError(err)
	require.NoError(st.SupersedePersonContactPointContext(t.Context(), personID, contact.Envelope.ID, nil))
	// Model the pre-V2 archive: its inferred contact and pending intent exist,
	// but writer mutations did not create inference export state.
	_, err = st.db.Exec(`DELETE FROM person_carddav_inference_state WHERE person_id=?`, personID)
	require.NoError(err)
	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name=?`, migrationCardDAVInferenceExportStateV2)
	require.NoError(err)

	require.NoError(st.InitSchema())
	assert.Equal(int64(1), inferenceRevision(t, st, personID))
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(carddavrecord.MutationUpdate, publication.PendingOperation)
	assert.Equal(metadata, publication.OutgoingEnvelopeMetadata)
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	assert.True(source.Inference.ReviewRequired(source.ConnectionGeneration, book.ID, source.PublicationVersion()))
}

func TestCardDAVInferenceMigrationV2InvalidatesApprovalForNewContributors(t *testing.T) {
	st, _, _ := newPersonFactProjectionStore(t)
	book := inferenceMigrationBook(t, st)
	type approved struct {
		kind     string
		person   int64
		revision int64
	}
	var people []approved
	for i, kind := range []string{"contact", "name", "address", "declared contact", "nonrendering contact", "notes only"} {
		t.Run(kind, func(t *testing.T) {
			require := require.New(t)
			id := inferenceMigrationPerson(t, st, fmt.Sprintf("approved-%d", i))
			inferenceNote(t, st, id, ProvenanceExtraction, "Approved note")
			source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
			require.NoError(err)
			require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
				if err := st.approveCardDAVInferenceTx(t.Context(), tx, source.Inference, source.ConnectionGeneration, book.ID, source.PublicationVersion()); err != nil {
					return err
				}
				// Old writers did not track these rows in the inference revision.
				envelope := ValueEnvelopeInput{Source: ProvenanceEnrichment}
				switch kind {
				case "name":
					_, err = st.addPersonNameTx(t.Context(), tx, id, PersonNameInput{
						NameKind: PersonNameFormatted, Formatted: new("Alex Example"), OriginalValue: "Alex Example", Envelope: envelope,
					})
				case "address":
					_, err = st.addPersonAddressTx(t.Context(), tx, id, PersonAddressInput{
						AddressKind: PersonAddressPostal, StreetAddress: new("1 Example Street"), OriginalValue: "1 Example Street", Envelope: envelope,
					})
				case "contact", "declared contact", "nonrendering contact":
					input := PersonContactPointInput{AddressKind: ContactAddressEmail, OriginalValue: fmt.Sprintf("alex-%d@example.com", i), Envelope: envelope}
					switch kind {
					case "declared contact":
						input.Envelope.Source = ProvenanceUser
					case "nonrendering contact":
						input.AddressKind, input.OriginalValue = ContactAddressUsername, fmt.Sprintf("@alice-%d", i)
					}
					_, err = st.addPersonContactPointTx(t.Context(), tx, id, input)
				}
				return err
			}))
			people = append(people, approved{kind, id, source.Inference.InferenceRevision})
		})
	}
	_, err := st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportStateV2)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, st.InitSchema())
		for _, person := range people {
			after, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), person.person)
			require.NoError(t, err)
			wantReview := person.kind == "contact" || person.kind == "name" || person.kind == "address"
			wantRevision := person.revision
			if wantReview {
				wantRevision++
			}
			assert.Equal(t, wantReview, after.Inference.ReviewRequired(after.ConnectionGeneration, book.ID, after.PublicationVersion()), person.kind)
			assert.Equal(t, wantRevision, after.Inference.InferenceRevision, person.kind)
		}
	}
}

func TestCardDAVInferenceMigrationV2IgnoresMalformedRetiredDeclaredAddress(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, personID, _ := newPersonFactProjectionStore(t)
	address, err := st.AddPersonAddressContext(t.Context(), personID, PersonAddressInput{
		AddressKind: PersonAddressPostal, StreetAddress: new("10 Example Street"),
		OriginalValue: "10 Example Street",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(st.SupersedePersonAddressContext(t.Context(), personID, address.Envelope.ID, nil))
	_, err = st.db.Exec(`UPDATE person_addresses SET extended_components = ? WHERE id = ?`, "apartment\rline", address.Envelope.ID)
	require.NoError(err)
	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportStateV2)
	require.NoError(err)

	require.NoError(st.InitSchema())
	applied, err := st.IsMigrationAppliedContext(t.Context(), migrationCardDAVInferenceExportStateV2, 1)
	require.NoError(err)
	assert.True(applied)
	assert.Zero(inferenceRevision(t, st, personID))
}

func TestCardDAVInferenceMigrationV2AllowsRepairOfMalformedCurrentInferredAddress(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, personID, _ := newPersonFactProjectionStore(t)
	address, err := st.AddPersonAddressContext(t.Context(), personID, PersonAddressInput{
		AddressKind: PersonAddressPostal, StreetAddress: new("10 Example Street"),
		ExtendedComponents: new("Apartment 2;Floor 3"), OriginalValue: "10 Example Street",
		Envelope: ValueEnvelopeInput{Source: ProvenanceEnrichment},
	})
	require.NoError(err)
	_, err = st.db.Exec(`UPDATE person_addresses SET extended_components = ? WHERE id = ?`, "apartment\rline", address.Envelope.ID)
	require.NoError(err)
	profile, err := st.GetPersonProfileContext(t.Context(), personID)
	require.NoError(err)
	require.Len(profile.Addresses, 1)
	_, _, err = profile.Addresses[0].VCardProjection()
	require.Error(err, "publication projection must still reject malformed stored values")

	_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportStateV2)
	require.NoError(err)
	require.NoError(st.InitSchema())
	applied, err := st.IsMigrationAppliedContext(t.Context(), migrationCardDAVInferenceExportStateV2, 1)
	require.NoError(err)
	assert.True(applied)
	assert.GreaterOrEqual(inferenceRevision(t, st, personID), int64(1))

	require.NoError(st.SupersedePersonAddressContext(t.Context(), personID, address.Envelope.ID, nil))
}

func TestCardDAVInferenceMigrationV2AllowsRepairOfMalformedCurrentInferredPhoneticName(t *testing.T) {
	st, _, _ := newPersonFactProjectionStore(t)
	for i, test := range []struct {
		name  string
		value string
	}{
		{name: "carriage return", value: "Alice\rExample"},
		{name: "NUL", value: "Alice\x00Example"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			personID := inferenceMigrationPerson(t, st, fmt.Sprintf("phonetic-%d", i))
			if test.name == "NUL" && st.dialect.DriverName() == postgresDriverName {
				t.Skip("PostgreSQL TEXT rejects embedded NUL bytes")
			}
			name, err := st.AddPersonNameContext(t.Context(), personID, PersonNameInput{
				NameKind: PersonNamePhonetic, FamilyName: new("Example"), GivenName: new("Alice"),
				OriginalValue: "Example;Alice",
				Envelope:      ValueEnvelopeInput{Source: ProvenanceEnrichment},
			})
			require.NoError(err)
			_, err = st.db.Exec(`UPDATE person_names SET given_name = ? WHERE id = ?`, test.value, name.Envelope.ID)
			require.NoError(err)
			_, err = st.db.Exec(`DELETE FROM person_carddav_inference_state WHERE person_id = ?`, personID)
			require.NoError(err)
			_, err = st.db.Exec(`DELETE FROM applied_migrations WHERE name = ?`, migrationCardDAVInferenceExportStateV2)
			require.NoError(err)

			require.NoError(st.InitSchema())
			applied, err := st.IsMigrationAppliedContext(t.Context(), migrationCardDAVInferenceExportStateV2, 1)
			require.NoError(err)
			assert.True(applied)
			assert.GreaterOrEqual(inferenceRevision(t, st, personID), int64(1),
				"malformed inferred names still carry publication review debt")

			require.NoError(st.SupersedePersonNameContext(t.Context(), personID, name.Envelope.ID, nil),
				"a profile edit must be able to retire and repair the malformed legacy name")
		})
	}
}

func TestMalformedCurrentInferredEmailCanBeRetired(t *testing.T) {
	for _, operation := range []string{"direct supersede", "profile patch"} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, personID, _ := newPersonFactProjectionStore(t)
			contact, err := st.AddPersonContactPointContext(t.Context(), personID, PersonContactPointInput{
				AddressKind: ContactAddressEmail, OriginalValue: "legacy@example.test",
				Envelope: ValueEnvelopeInput{Source: ProvenanceEnrichment},
			})
			require.NoError(err)
			profile, err := st.GetPersonProfileContext(t.Context(), personID)
			require.NoError(err)
			_, err = st.db.Exec(st.Rebind(`UPDATE persons SET display_name = NULL WHERE id = ?`), personID)
			require.NoError(err)
			_, err = st.db.Exec(st.Rebind(`UPDATE person_contact_points SET original_value = ? WHERE id = ?`),
				"legacy\r@example.test", contact.Envelope.ID)
			require.NoError(err)

			if operation == "direct supersede" {
				err = st.SupersedePersonContactPointContext(
					t.Context(), personID, contact.Envelope.ID, nil,
				)
			} else {
				_, err = st.ApplyPersonProfilePatchContext(
					t.Context(), personID, profile.Person.Revision,
					PersonProfilePatch{ContactPoints: &PersonContactPointPatch{
						Supersede: []int64{contact.Envelope.ID},
					}},
				)
			}
			require.NoError(err, "a malformed legacy email must remain repairable through profile edits")

			current, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
			require.NoError(err)
			assert.Empty(current)
		})
	}
}

type boundRetiredContactCase struct {
	name                                           string
	differentMapping, otherPerson, remote          bool
	declared, current, review, approved, published bool
}

// seedBoundRetiredContact binds a card whose email came from tc's contact and
// then retires that contact.
func seedBoundRetiredContact(t *testing.T, st *Store, book carddavrecord.AddressBook, generation, personID int64, tc boundRetiredContactCase) {
	t.Helper()
	require := require.New(t)
	source := ProvenanceEnrichment
	if tc.declared {
		source = ProvenanceUser
	}
	email := fmt.Sprintf("retired-%d@example.test", personID)
	contact, err := st.AddPersonContactPointContext(t.Context(), personID, PersonContactPointInput{AddressKind: ContactAddressEmail, OriginalValue: email, Envelope: ValueEnvelopeInput{Source: source}})
	require.NoError(err)
	envelope, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Example\r\nEMAIL:" + email + "\r\nEND:VCARD\r\n"))
	require.NoError(err)
	envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
	envelope.SourceResourceUID = fmt.Sprintf("%s%d.vcf", book.CanonicalURL, personID)
	for _, property := range envelope.PropertyTree {
		if property.Property.Name == "EMAIL" {
			envelope.NativeMappings = []vcard.NativeMapping{{Identity: property.Identity, Table: personmerge.PersonContactPointsTableName, RowID: contact.Envelope.ID, Field: "original_value", Kind: vcard.HandlingNative}}
		}
	}
	if tc.differentMapping {
		envelope.NativeMappings = nil
	}
	envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	_, err = st.PutVCardResourceEnvelopeContext(t.Context(), VCardResourceEnvelopeInput{PersonID: personID, Envelope: envelope})
	require.NoError(err)
	if !tc.current {
		require.NoError(st.SupersedePersonContactPointContext(t.Context(), personID, contact.Envelope.ID, nil))
	}
	before, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personID)
	require.NoError(err)
	if tc.approved {
		require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
			return st.approveCardDAVInferenceTx(t.Context(), tx, before.Inference, generation, book.ID, book.PublicationVersion(envelope.RenderMetadata.StoredVersion))
		}))
	}
	resourcePerson := personID
	if tc.otherPerson {
		require.NoError(st.db.QueryRow(`INSERT INTO persons(vcard_uid, display_name) VALUES ('other', 'Other') RETURNING id`).Scan(&resourcePerson))
	}
	governance := carddavrecord.GovernanceLocal
	if tc.remote {
		governance = carddavrecord.GovernanceRemote
	}
	insert := st.Rebind(`INSERT INTO carddav_resources(address_book_id, href, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id) VALUES (?, ?, '"etag"', ?, 'hash', 'local', ?, ?, ?)`)
	_, err = st.db.Exec(insert, book.ID, envelope.SourceResourceUID, envelope.StoredBody, carddavrecord.MappingMapped, governance, resourcePerson)
	require.NoError(err)
	if tc.otherPerson || tc.remote {
		var otherBookID int64
		otherBook := fmt.Sprintf("https://contacts.example.test/books/other-%d/", personID)
		require.NoError(st.db.QueryRow(st.Rebind(`INSERT INTO carddav_address_books(account_id, canonical_url, display_name, discovery_index, last_seen_revision) VALUES (?, ?, 'Other', ?, 1) RETURNING id`), book.AccountID, otherBook, personID).Scan(&otherBookID))
		_, err = st.db.Exec(insert, otherBookID, otherBook+"person.vcf", envelope.StoredBody, carddavrecord.MappingMapped, carddavrecord.GovernanceLocal, personID)
		require.NoError(err)
	}
	if tc.published {
		publishBoundRetiredContact(t, st, book, personID)
	}
}

func publishBoundRetiredContact(t *testing.T, st *Store, book carddavrecord.AddressBook, personID int64) {
	t.Helper()
	_, err := st.db.Exec(st.Rebind(`INSERT INTO carddav_publications(person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`),
		personID, book.ID, fmt.Sprintf("%s%d.vcf", book.CanonicalURL, personID))
	require.NoError(t, err)
}

func rerunInferenceMigration(t *testing.T, st *Store, name string) error {
	t.Helper()
	_, err := st.db.Exec(st.Rebind(`DELETE FROM applied_migrations WHERE name=?`), name)
	require.NoError(t, err)
	return st.InitSchema()
}

func newBoundRetiredContactStore(t *testing.T) (*Store, carddavrecord.AddressBook, int64) {
	t.Helper()
	st, _, _ := newPersonFactProjectionStore(t)
	book := inferenceMigrationBook(t, st)
	account, err := carddavrepo.New(st.Core()).GetAccountForBook(t.Context(), book.ID)
	require.NoError(t, err)
	return st, book, account.ConnectionGeneration
}

func TestCardDAVInferenceMigrationV3BoundRetiredContact(t *testing.T) {
	st, book, generation := newBoundRetiredContactStore(t)
	type migrated struct {
		boundRetiredContactCase

		person, before int64
	}
	var people []migrated
	for i, tc := range []boundRetiredContactCase{
		{name: "retired", review: true},
		{name: "approved without publication", review: true, approved: true},
		{name: "approved publication", approved: true, published: true, review: true},
		{name: "different mapping", differentMapping: true},
		{name: "other person", otherPerson: true},
		{name: "remote", remote: true},
		{name: "declared", declared: true},
		{name: "current", current: true},
	} {
		person := inferenceMigrationPerson(t, st, fmt.Sprintf("bound-%d", i))
		seedBoundRetiredContact(t, st, book, generation, person, tc)
		people = append(people, migrated{tc, person, inferenceRevision(t, st, person)})
	}
	require.NoError(t, rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV3))
	for _, person := range people {
		want := person.before
		if person.review {
			want++
		}
		assert.Equal(t, want, inferenceRevision(t, st, person.person), person.name)
	}
}

func TestCardDAVInferenceMigrationV3PublicationAfterV2(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, book, generation := newBoundRetiredContactStore(t)
	untracked := inferenceMigrationPerson(t, st, "untracked")
	seedBoundRetiredContact(t, st, book, generation, untracked, boundRetiredContactCase{})
	_, err := st.db.Exec(st.Rebind(`DELETE FROM person_carddav_inference_state WHERE person_id=?`), untracked)
	require.NoError(err)
	approved := inferenceMigrationPerson(t, st, "approved")
	seedBoundRetiredContact(t, st, book, generation, approved, boundRetiredContactCase{approved: true})
	people := []int64{untracked, approved}

	require.NoError(rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV2))
	before := map[int64]int64{}
	for _, person := range people {
		source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), person)
		require.NoError(err)
		assert.False(source.Inference.ReviewRequired(source.ConnectionGeneration, book.ID, source.PublicationVersion()))
		before[person] = source.Inference.InferenceRevision
		publishBoundRetiredContact(t, st, book, person)
	}

	require.NoError(rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV3))
	for _, person := range people {
		assert.Equal(before[person]+1, inferenceRevision(t, st, person))
	}
	state := func() (state carddavrecord.InferenceExportState) {
		require.NoError(st.withReadSnapshotContext(t.Context(), func(tx *loggedTx) (err error) {
			state, err = st.getCardDAVInferenceExportStateTx(t.Context(), tx, approved)
			return err
		}))
		return state
	}
	after := state()
	assert.True(after.ReviewRequired(generation, book.ID, vcard.Version30))
	require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
		return st.approveCardDAVInferenceTx(t.Context(), tx, after, generation, book.ID, vcard.Version30)
	}))
	require.NoError(st.InitSchema())
	assert.False(state().ReviewRequired(generation, book.ID, vcard.Version30), "a completed migration must keep a later approval")
}

func TestCardDAVInferenceMigrationV3RejectsUnsupportedMetadata(t *testing.T) {
	require := require.New(t)
	st, book, generation := newBoundRetiredContactStore(t)
	person := inferenceMigrationPerson(t, st, "unsupported")
	seedBoundRetiredContact(t, st, book, generation, person, boundRetiredContactCase{})
	before := inferenceRevision(t, st, person)
	href := book.CanonicalURL + "unsupported.vcf"
	_, err := st.db.Exec(st.Rebind(`INSERT INTO vcard_resource_envelopes (person_id, canonical_person_uid, source_ref, source_resource_uid, original_raw_bytes, stored_body, resource_metadata, content_hash, etag)
		SELECT person_id, canonical_person_uid, source_ref, ?, original_raw_bytes, stored_body, `+st.dialect.JSONBindExpr()+`, content_hash, etag FROM vcard_resource_envelopes WHERE person_id=?`), href, `{"format_version":999}`, person)
	require.NoError(err)
	_, err = st.db.Exec(st.Rebind(`INSERT INTO carddav_resources(address_book_id, href, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id)
		SELECT address_book_id, ?, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id FROM carddav_resources WHERE person_id=?`), href, person)
	require.NoError(err)

	err = rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV3)
	require.ErrorContains(err, "unsupported vCard resource metadata format 999")
	require.ErrorContains(err, "Use a msgvault version that supports this metadata format")
	require.ErrorContains(err, href)
	applied, err := st.IsMigrationAppliedContext(t.Context(), migrationCardDAVInferenceExportStateV3, 1)
	require.NoError(err)
	assert.False(t, applied)
	assert.Equal(t, before, inferenceRevision(t, st, person))
}

func TestCardDAVInferenceMigrationV4MarksInferredDatesCategoriesAndMediaForReview(t *testing.T) {
	st, book, generation := newBoundRetiredContactStore(t)
	type migrated struct {
		kind     string
		person   int64
		revision int64
	}
	var people []migrated
	for i, kind := range []string{
		"birthday", "category", "photo_uri", "photo_inline",
		"declared_birthday", "custom_date", "invalid_photo_uri", "retired_mapped_birthday",
	} {
		t.Run(kind, func(t *testing.T) {
			require := require.New(t)
			id := inferenceMigrationPerson(t, st, fmt.Sprintf("detail-v4-%d", i))
			inferenceNote(t, st, id, ProvenanceExtraction, "Approved note")
			source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), id)
			require.NoError(err)
			require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
				if err := st.approveCardDAVInferenceTx(t.Context(), tx, source.Inference, generation, book.ID, source.PublicationVersion()); err != nil {
					return err
				}
				env := ValueEnvelopeInput{Source: ProvenanceEnrichment}
				switch kind {
				case "birthday":
					_, err = st.addPersonDateTx(t.Context(), tx, id, PersonDateInput{
						DateKind: PersonDateBirthday, Date: PartialDate{Month: new(3), Day: new(15)}, Envelope: env,
					})
				case "category":
					_, err = st.addPersonCategoryTx(t.Context(), tx, id, PersonCategoryInput{
						OriginalValue: "Team", Envelope: env,
					})
				case "photo_uri":
					_, err = st.addPersonMediaTx(t.Context(), tx, id, PersonMediaInput{
						MediaKind: PersonMediaPhoto, URI: new("https://photos.example.test/p.jpg"), Envelope: env,
					})
				case "photo_inline":
					_, err = st.addPersonMediaTx(t.Context(), tx, id, PersonMediaInput{
						MediaKind: PersonMediaPhoto, MediaType: new("image/png"), Data: []byte("png"), Envelope: env,
					})
				case "declared_birthday":
					_, err = st.addPersonDateTx(t.Context(), tx, id, PersonDateInput{
						DateKind: PersonDateBirthday, Date: PartialDate{Month: new(7), Day: new(4)},
						Envelope: ValueEnvelopeInput{Source: ProvenanceUser},
					})
				case "custom_date":
					_, err = st.addPersonDateTx(t.Context(), tx, id, PersonDateInput{
						DateKind: PersonDateCustom, Date: PartialDate{Year: new(2026), Month: new(1), Day: new(1)}, Envelope: env,
					})
				case "invalid_photo_uri":
					_, err = st.addPersonMediaTx(t.Context(), tx, id, PersonMediaInput{
						MediaKind: PersonMediaPhoto, URI: new("not-a-uri"), Envelope: env,
					})
				case "retired_mapped_birthday":
					date, addErr := st.addPersonDateTx(t.Context(), tx, id, PersonDateInput{
						DateKind: PersonDateBirthday, Date: PartialDate{Month: new(8), Day: new(9)}, Envelope: env,
					})
					if addErr != nil {
						return addErr
					}
					if err := st.supersedePersonDateTx(t.Context(), tx, id, date.Envelope.ID, nil); err != nil {
						return err
					}
					uid, uidErr := vcardCanonicalUIDTx(t.Context(), tx, id)
					if uidErr != nil {
						return uidErr
					}
					envelope, parseErr := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:Example\r\nBDAY:--0809\r\nEND:VCARD\r\n"))
					if parseErr != nil {
						return parseErr
					}
					envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
					envelope.SourceResourceUID = fmt.Sprintf("%sdetail-%d.vcf", book.CanonicalURL, id)
					envelope.Href = envelope.SourceResourceUID
					envelope.CanonicalPersonUID = uid
					for _, property := range envelope.PropertyTree {
						if property.Property.Name == "BDAY" {
							envelope.NativeMappings = []vcard.NativeMapping{{
								Identity: property.Identity, Table: "person_dates", RowID: date.Envelope.ID,
								Field: "date", Kind: vcard.HandlingNative,
							}}
						}
					}
					envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
					if err := st.putCardDAVPreparedEnvelopeTx(t.Context(), tx, book.ID, id, envelope.SourceResourceUID, envelope); err != nil {
						return err
					}
					_, err = tx.ExecContext(t.Context(), `INSERT INTO carddav_resources(address_book_id, href, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id)
						VALUES (?, ?, '"etag"', ?, 'hash', 'local', ?, ?, ?)`,
						book.ID, envelope.SourceResourceUID, envelope.StoredBody, carddavrecord.MappingMapped, carddavrecord.GovernanceLocal, id)
				}
				return err
			}))
			people = append(people, migrated{kind, id, source.Inference.InferenceRevision})
		})
	}
	require.NoError(t, rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV4))
	for _, person := range people {
		after, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), person.person)
		require.NoError(t, err)
		wantReview := person.kind == "birthday" || person.kind == "category" ||
			person.kind == "photo_uri" || person.kind == "photo_inline" ||
			person.kind == "retired_mapped_birthday"
		assert.Equal(t, wantReview, after.Inference.ReviewRequired(after.ConnectionGeneration, book.ID, after.PublicationVersion()), person.kind)
	}
	require.NoError(t, st.InitSchema())
	for _, person := range people {
		after, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), person.person)
		require.NoError(t, err)
		wantReview := person.kind == "birthday" || person.kind == "category" ||
			person.kind == "photo_uri" || person.kind == "photo_inline" ||
			person.kind == "retired_mapped_birthday"
		wantRevision := person.revision
		if wantReview {
			wantRevision++
		}
		assert.Equal(t, wantRevision, after.Inference.InferenceRevision, person.kind)
	}
}

func TestCardDAVInferenceV4BackfillInvalidatesSplitPendingCreate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, err := Open(filepath.Join(t.TempDir(), "migration-v4-split.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())
	book := inferenceMigrationBook(t, st)

	partA, err := st.EnsureParticipantContext(t.Context(), "split-a@example.test", "Split A", "example.test")
	require.NoError(err)
	personA, _, err := st.CreatePersonFromParticipantContext(t.Context(), partA)
	require.NoError(err)
	partB, err := st.EnsureParticipantContext(t.Context(), "split-b@example.test", "Split B", "example.test")
	require.NoError(err)
	personB, _, err := st.CreatePersonFromParticipantContext(t.Context(), partB)
	require.NoError(err)

	cat, err := st.AddPersonCategoryContext(t.Context(), personB.ID, PersonCategoryInput{
		OriginalValue: "Advisors",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceEnrichment},
	})
	require.NoError(err)
	personB, err = st.GetPersonContext(t.Context(), personB.ID)
	require.NoError(err)

	merged, err := st.MergePersonsContext(t.Context(), PersonMergeRequest{
		SurvivorID: personA.ID, AbsorbedID: personB.ID,
		ExpectedSurvivorRevision: personA.Revision, ExpectedAbsorbedRevision: personB.Revision,
		IdempotencyKey: "v4-split-merge", Actor: "test",
	})
	require.NoError(err)

	uid := merged.Person.VCardUID
	href := fmt.Sprintf("%ssplit-%d.vcf", book.CanonicalURL, personA.ID)
	body := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:Split A\r\nCATEGORIES:Advisors\r\nEND:VCARD\r\n")
	envelope, err := vcard.ParseResourceEnvelope(body)
	require.NoError(err)
	envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
	envelope.SourceResourceUID = href
	envelope.Href = href
	envelope.CanonicalPersonUID = uid
	for _, prop := range envelope.PropertyTree {
		if prop.Property.Name == "CATEGORIES" {
			envelope.NativeMappings = []vcard.NativeMapping{{
				Identity: prop.Identity, Table: "person_categories", RowID: cat.Envelope.ID,
				Field: "category", Kind: vcard.HandlingNative,
			}}
		}
	}
	envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	metadata, err := vcard.MarshalResourceMetadata(envelope)
	require.NoError(err)

	// Simulate pre-V4 state: pending create approved at revision 0 before split.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_carddav_inference_state WHERE person_id = ?`), personA.ID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications (
		person_id, address_book_id, href, desired, pending_operation,
		outgoing_body, outgoing_envelope_metadata, outgoing_semantic_hash, local_hash,
		approved_body_sha256, approved_inference_revision, approved_mutation_revision,
		mutation_revision, connection_generation, book_sync_revision,
		mapping_revision, previous_mapping_revision
	) VALUES (?, ?, ?, TRUE, ?, ?, ?, 'sem', 'loc', ?, 0, 1, 1, 1, ?, 0, 0)`),
		personA.ID, book.ID, href, carddavrecord.MutationCreate,
		body, metadata, carddavrecord.BodySHA256(body), book.SyncRevision)
	require.NoError(err)

	// Split moves the inferred category back to the new person, leaving personA
	// with zero person_categories rows of its own.
	_, err = st.SplitPersonMergeContext(t.Context(), PersonSplitRequest{
		SourcePersonID: personA.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{partB},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "v4-split-undo", Actor: "test",
	})
	require.NoError(err)

	require.NoError(rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV4))

	pub, err := carddavrecord.GetPublication(t.Context(), st.Core(), personA.ID, "")
	require.NoError(err)
	assert.False(pub.HasExactBodyApproval(), "V4 migration must clear approval on frozen pending create carrying a split-away inferred category")
	source, err := st.LoadCardDAVPublicationReviewSourceContext(t.Context(), personA.ID)
	require.NoError(err)
	assert.Positive(source.Inference.InferenceRevision)
}

func TestCardDAVInferenceV4BackfillLeavesUnprovenV4ApprovalPendingAndHandlesDuplicateCards(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, book, generation := newBoundRetiredContactStore(t)
	ctx := t.Context()

	// 1. Unmapped person approved on a schema-90 archive whose book is now
	// vCard 4.0-only (e.g., approved v3 create failed 400, book rediscovered as
	// v4-only before upgrading). Without a proven local v4 resource, upgrade
	// must NOT backfill approved_vcard_version = '4.0'.
	unmapped := inferenceMigrationPerson(t, st, "legacy-v4-unproven")
	inferenceNote(t, st, unmapped, ProvenanceExtraction, "Approved note")
	_, err := st.db.ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = `+st.dialect.JSONBindExpr()+` WHERE id = ?`), `["4.0"]`, book.ID)
	require.NoError(err)
	_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE person_carddav_inference_state
		SET approved_revision = inference_revision, approved_connection_generation = ?,
		    approved_address_book_id = ?, approved_vcard_version = NULL
		WHERE person_id = ?`), generation, book.ID, unmapped)
	require.NoError(err)

	// 1b. A locally managed v4 resource with a legacy unversioned approval must
	// also stay pending review (e.g., a failed v3 create matched a remote v4
	// card, or the server converted a published v3 card to v4).
	localV4 := inferenceMigrationPerson(t, st, "legacy-v4-local-resource")
	inferenceNote(t, st, localV4, ProvenanceExtraction, "Approved note")
	_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE person_carddav_inference_state
		SET approved_revision = inference_revision, approved_connection_generation = ?,
		    approved_address_book_id = ?, approved_vcard_version = NULL
		WHERE person_id = ?`), generation, book.ID, localV4)
	require.NoError(err)
	v4Href := fmt.Sprintf("%slegacy-v4-%d.vcf", book.CanonicalURL, localV4)
	v4Body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:legacy-v4\r\nFN:Legacy V4\r\nEND:VCARD\r\n")
	v4Env, err := vcard.ParseResourceEnvelope(v4Body)
	require.NoError(err)
	v4Env.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
	v4Env.SourceResourceUID = v4Href
	_, err = st.PutVCardResourceEnvelopeContext(ctx, VCardResourceEnvelopeInput{
		PersonID: localV4,
		Envelope: v4Env,
	})
	require.NoError(err)
	_, err = st.db.ExecContext(ctx, st.Rebind(`INSERT INTO carddav_resources
		(address_book_id, href, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id)
		VALUES (?, ?, '"e"', ?, 'h', 'l', 'mapped', 'local', ?)`),
		book.ID, v4Href, v4Body, localV4)
	require.NoError(err)

	// 2. Duplicate cards mapped to one approved person must not fail upgrade,
	// and a duplicate-mapped person without inferred data must still report
	// publication state cleanly.
	dupApproved := inferenceMigrationPerson(t, st, "dup-approved")
	inferenceNote(t, st, dupApproved, ProvenanceExtraction, "Dup note")
	_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE person_carddav_inference_state
		SET approved_revision = inference_revision, approved_connection_generation = ?,
		    approved_address_book_id = ?, approved_vcard_version = NULL
		WHERE person_id = ?`), generation, book.ID, dupApproved)
	require.NoError(err)
	dupPlain := inferenceMigrationPerson(t, st, "dup-plain")
	for _, personID := range []int64{dupApproved, dupPlain} {
		for _, suffix := range []string{"a.vcf", "b.vcf"} {
			href := fmt.Sprintf("%sdup-%d-%s", book.CanonicalURL, personID, suffix)
			body := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:dup\r\nFN:Dup\r\nEND:VCARD\r\n")
			_, err = st.db.ExecContext(ctx, st.Rebind(`INSERT INTO carddav_resources
				(address_book_id, href, remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status, governance, person_id)
				VALUES (?, ?, '"e"', ?, 'h', 'l', 'mapped', 'local', ?)`),
				book.ID, href, body, personID)
			require.NoError(err)
		}
	}

	require.NoError(rerunInferenceMigration(t, st, migrationCardDAVInferenceExportStateV4))

	unmappedSource, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, unmapped)
	require.NoError(err)
	assert.Empty(unmappedSource.Inference.ApprovedVCardVersion, "unproven v4 approval must stay unversioned")
	assert.True(unmappedSource.Inference.ReviewRequired(generation, book.ID, unmappedSource.PublicationVersion()))

	localV4Source, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, localV4)
	require.NoError(err)
	assert.Empty(localV4Source.Inference.ApprovedVCardVersion, "locally managed v4 resource without recorded approved version must stay pending review")
	assert.True(localV4Source.Inference.ReviewRequired(generation, book.ID, localV4Source.PublicationVersion()))

	dupApprovedState, err := st.GetCardDAVPublicationStateSourceContext(ctx, dupApproved)
	require.NoError(err)
	assert.True(dupApprovedState.InferenceReviewRequired)

	dupPlainState, err := st.GetCardDAVPublicationStateSourceContext(ctx, dupPlain)
	require.NoError(err)
	assert.False(dupPlainState.InferenceReviewRequired)
}
