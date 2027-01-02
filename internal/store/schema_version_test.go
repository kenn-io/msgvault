package store_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestInitSchemaUnlessCurrentPostgreSQLRepairs(t *testing.T) {
	for _, repair := range []string{"default collection", "account identity keys", "system seeds"} {
		t.Run(repair, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			if !f.Store.IsPostgreSQL() {
				t.Skip("requires PostgreSQL")
			}
			ctx := t.Context()
			switch repair {
			case "default collection":
				_, err := f.Store.DB().ExecContext(ctx, `DELETE FROM collection_sources WHERE source_id = $1`, f.Source.ID)
				require.NoError(err)

				require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
				collection, err := f.Store.GetCollectionByNameContext(ctx, store.DefaultCollectionName)
				require.NoError(err)
				assert.Equal([]int64{f.Source.ID}, collection.SourceIDs)
			case "account identity keys":
				require.NoError(f.Store.AddAccountIdentityContext(ctx, f.Source.ID, "Alice@Example.com", "manual"))
				// A previous-release writer omits address_key, leaving its default ''.
				_, err := f.Store.DB().ExecContext(ctx,
					`INSERT INTO account_identities (source_id, address, source_signal) VALUES ($1, 'alice@example.com', 'header')`, f.Source.ID)
				require.NoError(err)

				require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
				identities, err := f.Store.ListAccountIdentitiesContext(ctx, f.Source.ID)
				require.NoError(err)
				assert.Len(identities, 1, "current archives repair case variants left by previous-release writers")
			case "system seeds":
				definition, err := f.Store.GetAttributeDefinitionBySlugContext(ctx, store.AttributeObjectPerson, store.AttributeSlugAskMeAbout)
				require.NoError(err)
				_, err = f.Store.DB().ExecContext(ctx,
					`UPDATE attribute_definitions SET options = '{"max_length":120}' WHERE universal_id = $1`, definition.UniversalID)
				require.NoError(err)
				_, err = f.Store.DB().ExecContext(ctx, `UPDATE relationship_types SET is_symmetric = FALSE WHERE slug = 'neighbor'`)
				require.NoError(err)

				require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
				definition, err = f.Store.GetAttributeDefinitionBySlugContext(ctx, store.AttributeObjectPerson, store.AttributeSlugAskMeAbout)
				require.NoError(err)
				require.NotNil(definition.Options)
				assert.Equal(280, definition.Options.MaxLength)
				repaired, err := f.Store.GetRelationshipTypeBySlugContext(ctx, "neighbor")
				require.NoError(err)
				assert.True(repaired.IsSymmetric)
			}
		})
	}
}

func TestInitSchemaUnlessCurrentPostgreSQLFallsThroughToFullInitializer(t *testing.T) {
	for _, version := range []int{store.SchemaVersion - 1, store.SchemaVersion + 1} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			require := require.New(t)
			f := storetest.New(t)
			if !f.Store.IsPostgreSQL() {
				t.Skip("requires PostgreSQL")
			}
			ctx := t.Context()
			if version < store.SchemaVersion {
				_, err := f.Store.DB().ExecContext(ctx, `DROP INDEX idx_identity_match_candidates_right`)
				require.NoError(err)
			}
			_, err := f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = $1 WHERE key = 'schema_version'`, strconv.Itoa(version))
			require.NoError(err)

			err = f.Store.InitSchemaUnlessCurrentContext(ctx)
			if version > store.SchemaVersion {
				require.ErrorContains(err, "newer")
				got, err := f.Store.SchemaVersionContext(ctx)
				require.NoError(err)
				assert.Equal(t, version, got)
				return
			}
			require.NoError(err)
			got, err := f.Store.SchemaVersionContext(ctx)
			require.NoError(err)
			assert.Equal(t, store.SchemaVersion, got)
			var indexes int
			require.NoError(f.Store.DB().QueryRowContext(ctx,
				`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_identity_match_candidates_right'`).Scan(&indexes))
			assert.Equal(t, 1, indexes, "upgrading an archive recreates missing schema objects")
		})
	}
}

func TestDeliveryPolicyScopeUpgrade(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	for _, stmt := range []string{
		"DROP TABLE delivery_source_policies",
		"DROP TABLE delivery_domain_policies",
		"UPDATE archive_metadata SET value='75' WHERE key='schema_version'",
	} {
		_, err := f.Store.DB().ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, f.Store.InitSchemaUnlessCurrentContext(ctx))
	for _, q := range []store.DeliveryPolicyQuery{{SourceID: f.Source.ID}, {Domain: "example.test"}} {
		state, err := f.Store.GetDeliveryPolicyContext(ctx, q)
		require.NoError(t, err)
		assert.Equal(t, store.DeliveryDraftOnly, state.EffectivePolicy)
		assert.Nil(t, state.StoredPolicy)
	}
}

func TestConversationScopeUpgrade(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite row IDs")
	ctx := t.Context()
	f := storetest.New(t)
	db := f.Store.DB()
	var ddl string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE name='conversations'").Scan(&ddl))
	_, err := db.ExecContext(ctx, "DROP TABLE conversations; "+strings.Replace(ddl, " AUTOINCREMENT", "", 1)+"; UPDATE archive_metadata SET value='75' WHERE key='schema_version'")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(42,?,'old','channel')`, f.Source.ID)
	require.NoError(t, err)
	finish, err := f.Store.PrepareSchemaForDaemonContext(ctx)
	require.NoError(t, err)
	if finish != nil {
		require.NoError(t, finish(ctx))
	}
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM conversations WHERE source_conversation_id='old'").Scan(&id))
	assert.Equal(t, int64(42), id)
	_, err = db.ExecContext(ctx, "DELETE FROM conversations WHERE id=42")
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO conversations(source_id,source_conversation_id,conversation_type) VALUES(?,'new','channel') RETURNING id`, f.Source.ID).Scan(&id))
	assert.Greater(t, id, int64(42))
}

func TestSchemaVersionIndexUpgrade(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	index := "idx_calendar_events_series_id"
	query := `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_calendar_events_series_id'`
	if f.Store.IsPostgreSQL() {
		index = "idx_identity_match_candidates_right"
		query = `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_identity_match_candidates_right'`
	}
	_, err := f.Store.DB().ExecContext(t.Context(), "DROP INDEX "+index)
	require.NoError(err)
	require.NoError(f.Store.InitSchemaContext(t.Context()))
	require.NoError(f.Store.ValidateSchemaContext(t.Context()))
	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), query).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestCardDAVInferenceV4ArchiveUpgrade(t *testing.T) {
	ctx := t.Context()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	allowed := true
	account, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example.test/dav", Username: "upgrade-user",
		PrincipalURL: "https://contacts.example.test/principal/",
		HomeURL:      "https://contacts.example.test/books/",
		Books: []store.CardDAVDiscoveredBook{
			{
				CanonicalURL: "https://contacts.example.test/books/v3/",
				DisplayName:  "V3 Book", CanCreate: &allowed,
				SupportedVCardVersions: []string{"3.0"},
			},
			{
				CanonicalURL: "https://contacts.example.test/books/v4/",
				DisplayName:  "V4 Book", CanCreate: &allowed,
				SupportedVCardVersions: []string{"4.0"},
			},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	v3Book, v4Book := books[0], books[1]

	makePerson := func(email, name string) int64 {
		t.Helper()
		pid, pErr := st.EnsureParticipantContext(ctx, email, name, "example.test")
		require.NoError(pErr)
		person, _, pErr := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(pErr)
		_, pErr = st.SetPersonTrackingContext(ctx, person.ID, true)
		require.NoError(pErr)
		return person.ID
	}

	// Person 1: pre-91 approved extraction note in a vCard 3.0-only book.
	legacyV3 := makePerson("legacy-v3@example.test", "Legacy V3")
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: legacyV3, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Approved note")},
		Source: store.ProvenanceExtraction,
	})
	require.NoError(err)

	// Person 2: pre-91 approved extraction note in a vCard 4.0-only book (unproven).
	legacyV4 := makePerson("legacy-v4@example.test", "Legacy V4")
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: legacyV4, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Approved note")},
		Source: store.ProvenanceExtraction,
	})
	require.NoError(err)

	// Person 3: inferred birthday added before v4 started tracking dates.
	inferredBday := makePerson("inferred-bday@example.test", "Inferred Bday")
	_, err = st.AddPersonDateContext(ctx, inferredBday, store.PersonDateInput{
		DateKind: store.PersonDateBirthday,
		Date:     store.PartialDate{Month: new(5), Day: new(12)},
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)

	// Simulate an existing schema-90 archive: drop the new column, remove the
	// v4 migration ledger entry, reset schema_version to 90, and leave legacy
	// unversioned approvals and a pre-v4 unbumped birthday row.
	_, err = st.DB().ExecContext(ctx, `ALTER TABLE person_carddav_inference_state DROP COLUMN approved_vcard_version`)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_carddav_inference_state
		SET approved_revision = inference_revision, approved_connection_generation = ?,
		    approved_address_book_id = ?
		WHERE person_id = ?`), account.ConnectionGeneration, v3Book.ID, legacyV3)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_carddav_inference_state
		SET approved_revision = inference_revision, approved_connection_generation = ?,
		    approved_address_book_id = ?
		WHERE person_id = ?`), account.ConnectionGeneration, v4Book.ID, legacyV4)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM person_carddav_inference_state WHERE person_id = ?`), inferredBday)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = 'carddav_inference_export_state_v4'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = '90' WHERE key = 'schema_version'`)
	require.NoError(err)

	// Run the real existing-archive upgrade path and verify idempotency.
	require.NoError(st.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(st.ValidateSchemaContext(ctx))
	version, err := st.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)

	v3Src, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, legacyV3)
	require.NoError(err)
	assert.Equal("3.0", string(v3Src.Inference.ApprovedVCardVersion))
	assert.False(v3Src.Inference.ReviewRequired(account.ConnectionGeneration, v3Book.ID, "3.0"))

	v4Src, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, legacyV4)
	require.NoError(err)
	assert.Empty(v4Src.Inference.ApprovedVCardVersion)
	assert.True(v4Src.Inference.ReviewRequired(account.ConnectionGeneration, v4Book.ID, "4.0"))

	bdaySrc, err := st.LoadCardDAVPublicationReviewSourceContext(ctx, inferredBday)
	require.NoError(err)
	assert.Positive(bdaySrc.Inference.InferenceRevision)
	assert.True(bdaySrc.Inference.ReviewRequired(account.ConnectionGeneration, v3Book.ID, "3.0"))

	require.NoError(st.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(st.ValidateSchemaContext(ctx))
}

func TestSchemaVersionSyncRunIndexUpgrade(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	_, err := f.Store.DB().ExecContext(ctx, `CREATE INDEX idx_sync_runs_completed ON sync_runs(source_id, completed_at DESC, id DESC) WHERE status = 'completed'`)
	require.NoError(t, err)
	require.NoError(t, f.Store.InitSchemaContext(ctx))
	query := `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`
	if f.Store.IsPostgreSQL() {
		query = `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?`
	}
	for name, want := range map[string]int{"idx_sync_runs_completed": 0, "idx_sync_runs_completed_order": 1} {
		var count int
		require.NoError(t, f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(query), name).Scan(&count))
		assert.Equal(t, want, count, name)
	}
}

func TestSchemaVersionAttachmentRepairIndexUpgrade(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	_, err := f.Store.DB().ExecContext(ctx, `DROP INDEX idx_sync_run_items_phase_message`)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = '69' WHERE key = 'schema_version'`)
	require.NoError(t, err)
	require.NoError(t, f.Store.InitSchemaContext(ctx))
	require.NoError(t, f.Store.ValidateSchemaContext(ctx))
	query := `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sync_run_items_phase_message'`
	if f.Store.IsPostgreSQL() {
		query = `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_sync_run_items_phase_message'`
	}
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, query).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestSchemaVersionMeetingDecisionsPreviousUpgrade(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	ctx := t.Context()
	_, err := f.Store.DB().ExecContext(ctx, `DROP TABLE meeting_copy_survivors`)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(ctx, `DROP TABLE meeting_link_decisions`)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = '46' WHERE key = 'schema_version'`)
	require.NoError(err)
	require.Error(f.Store.ValidateSchemaContext(ctx))
	require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	var count int
	require.NoError(f.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM meeting_link_decisions`).Scan(&count))
	require.Zero(count)
	require.NoError(f.Store.DB().QueryRowContext(ctx, `SELECT count(*) FROM meeting_copy_survivors`).Scan(&count))
	require.Zero(count)
	version, err := f.Store.SchemaVersionContext(ctx)
	require.NoError(err)
	require.Equal(store.SchemaVersion, version)
	require.NoError(f.Store.ValidateSchemaContext(ctx))
}

func TestSchemaVersionDocbankUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	_, err := f.Store.DB().ExecContext(t.Context(), "DROP TABLE docbank_attachment_deliveries")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), "UPDATE archive_metadata SET value='9' WHERE key='schema_version'")
	require.NoError(err)
	require.Error(f.Store.ValidateSchemaContext(t.Context()))
	require.NoError(f.Store.InitSchemaContext(t.Context()))
	version, err := f.Store.SchemaVersionContext(t.Context())
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM docbank_attachment_deliveries").Scan(&count))
	assert.Zero(count)
}

func TestSchemaVersionFactOutcomeUpgradeFrom45(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	_, err := f.Store.DB().ExecContext(ctx, "ALTER TABLE person_fact_decisions DROP COLUMN outcome")
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(ctx, "UPDATE archive_metadata SET value='45' WHERE key='schema_version'")
	require.NoError(t, err)
	require.Error(t, f.Store.ValidateSchemaContext(ctx))
	require.NoError(t, f.Store.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(t, f.Store.ValidateSchemaContext(ctx))
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT COUNT(outcome) FROM person_fact_decisions").Scan(&count))
	assert.Zero(t, count)
}

func TestSchemaVersionAddsDisplayNameOwnerOnUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.DB().ExecContext(t.Context(), s.Rebind("UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'"),
		strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)
	var ownerColumns int
	require.NoError(s.DB().QueryRowContext(t.Context(), displayNameOwnerColumnCountQuery()).Scan(&ownerColumns))
	if ownerColumns > 0 {
		_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE persons DROP COLUMN display_name_source_name_id`)
		require.NoError(err)
	}
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name)
		VALUES ('legacy-name-owner-upgrade', 'Legacy Example')`)
	require.NoError(err)

	require.NoError(s.InitSchemaContext(t.Context()))
	ownerColumns = 0
	require.NoError(s.DB().QueryRowContext(t.Context(), displayNameOwnerColumnCountQuery()).Scan(&ownerColumns))
	assert.Equal(1, ownerColumns)
	var displayName string
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT display_name FROM persons
		WHERE vcard_uid = 'legacy-name-owner-upgrade'`).Scan(&displayName))
	assert.Equal("Legacy Example", displayName,
		"schema upgrade keeps the existing curated display name")
}

func displayNameOwnerColumnCountQuery() string {
	return personColumnCountQuery("display_name_source_name_id")
}

func personColumnCountQuery(column string) string {
	if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		return fmt.Sprintf(`SELECT COUNT(*) FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'persons'
			AND column_name = '%s'`, column)
	}
	return fmt.Sprintf(`SELECT COUNT(*) FROM pragma_table_info('persons')
		WHERE name = '%s'`, column)
}

func TestSchemaVersionAddsDisplayNameSourceOnUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	_, err := s.DB().ExecContext(t.Context(), s.Rebind("UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'"),
		strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)
	var columns int
	require.NoError(s.DB().QueryRowContext(t.Context(), personColumnCountQuery("display_name_source")).Scan(&columns))
	if columns > 0 {
		_, err = s.DB().ExecContext(t.Context(), `ALTER TABLE persons DROP COLUMN display_name_source`)
		require.NoError(err)
	}
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name)
		VALUES ('legacy-name-source-upgrade', 'Legacy Source Example')`)
	require.NoError(err)

	require.NoError(s.InitSchemaContext(t.Context()))
	columns = 0
	require.NoError(s.DB().QueryRowContext(t.Context(), personColumnCountQuery("display_name_source")).Scan(&columns))
	assert.Equal(1, columns)
	var displayName string
	var displayNameSource sql.NullString
	require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT display_name, display_name_source FROM persons
		WHERE vcard_uid = 'legacy-name-source-upgrade'`).Scan(&displayName, &displayNameSource))
	assert.Equal("Legacy Source Example", displayName)
	assert.False(displayNameSource.Valid)
}

func TestSchemaVersionSQLiteFailedUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(s.Close()) })
	_, err = s.DB().ExecContext(t.Context(), "CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL); CREATE TABLE messages (wrong_column TEXT)")
	require.NoError(err)
	require.Error(s.InitSchemaContext(t.Context()))
	var markers int
	require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM archive_metadata WHERE key='schema_version'").Scan(&markers))
	assert.Zero(markers, "failed upgrade must not certify completion")
}

func TestSchemaVersionSQLiteFutureArchive(t *testing.T) {
	for _, version := range []int64{store.SchemaVersion + 1, math.MaxInt32} {
		t.Run(strconv.FormatInt(version, 10), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "future.db"))
			require.NoError(err)
			t.Cleanup(func() { require.NoError(s.Close()) })
			_, err = s.DB().ExecContext(t.Context(), "CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL)")
			require.NoError(err)
			_, err = s.DB().ExecContext(t.Context(), "INSERT INTO archive_metadata (key, value) VALUES ('schema_version', ?)", version)
			require.NoError(err)
			_, err = s.DB().ExecContext(t.Context(), "CREATE TABLE sentinel (value TEXT); INSERT INTO sentinel VALUES ('keep')")
			require.NoError(err)
			require.ErrorContains(s.InitSchemaContext(t.Context()), "newer")
			var got int64
			require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT value FROM archive_metadata WHERE key='schema_version'").Scan(&got))
			assert.Equal(version, got)
			var value string
			require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT value FROM sentinel").Scan(&value))
			assert.Equal("keep", value)
			var tables int
			require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='messages'").Scan(&tables))
			assert.Zero(tables, "future archive must be refused before schema DDL")
		})
	}
}

func TestSchemaVersionLegacyMarker(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	ctx := t.Context()
	version, err := s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
	require.NoError(s.InitSchemaContext(ctx))
	version, err = s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
	_, err = s.DB().ExecContext(t.Context(), "DELETE FROM archive_metadata WHERE key='schema_version'")
	require.NoError(err)
	version, err = s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Zero(version)
	require.NoError(s.InitSchemaContext(ctx))
	version, err = s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
}

func TestSchemaVersionInlineServiceUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		version              int
		missingInline        bool
		missingRouteFailures bool
	}{
		{name: "legacy6", version: 6, missingInline: true, missingRouteFailures: true},
		{name: "upstream11", version: 11, missingInline: true},
		{name: "inline7", version: 7, missingRouteFailures: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			s := testutil.NewTestStore(t)
			ctx := t.Context()
			uid, err := s.ArchiveUIDContext(ctx)
			require.NoError(err)

			// Archives missing the Inline seed or the route-failure table
			// need setup before runtime readers can open them.
			if tc.missingInline {
				_, err = s.DB().ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = 'communication_services_inline_v1'`)
				require.NoError(err)
				_, err = s.DB().ExecContext(ctx, `DELETE FROM communication_services WHERE slug = 'inline'`)
				require.NoError(err)
			}
			if tc.missingRouteFailures {
				_, err = s.DB().ExecContext(ctx, `DROP TABLE source_messaging_route_failures`)
				require.NoError(err)
			}
			_, err = s.DB().ExecContext(ctx, s.Rebind(`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`), strconv.Itoa(tc.version))
			require.NoError(err)

			require.ErrorContains(s.ValidateSchemaContext(ctx), "run setup")
			version, err := s.SchemaVersionContext(ctx)
			require.NoError(err)
			assert.Equal(tc.version, version, "read-only validation must leave the old completion marker alone")
			if tc.missingInline {
				_, err = s.ResolveCommunicationServiceContext(ctx, "inline")
				require.ErrorIs(err, store.ErrServiceNotFound, "read-only validation must not seed the missing service")
			}
			if tc.missingRouteFailures {
				var rows int
				err = s.DB().QueryRowContext(ctx, `SELECT count(*) FROM source_messaging_route_failures`).Scan(&rows)
				require.Error(err, "read-only validation must not create the missing route-failure table")
			}

			require.NoError(s.InitSchemaContext(ctx))
			require.NoError(s.ValidateSchemaContext(ctx))
			version, err = s.SchemaVersionContext(ctx)
			require.NoError(err)
			assert.Equal(store.SchemaVersion, version)
			service, err := s.ResolveCommunicationServiceContext(ctx, "inline")
			require.NoError(err)
			assert.True(service.IsSystem)
			assert.Equal(store.ScopePolicyRequired, service.ScopePolicy)
			var applied int
			require.NoError(s.DB().QueryRowContext(ctx,
				`SELECT count(*) FROM applied_migrations WHERE name = 'communication_services_inline_v1'`,
			).Scan(&applied))
			assert.Equal(1, applied)
			var failures int
			require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM source_messaging_route_failures`).Scan(&failures))
			assert.Zero(failures)
			again, err := s.ArchiveUIDContext(ctx)
			require.NoError(err)
			assert.Equal(uid, again, "setup must preserve the archive identity")
		})
	}
}

func TestSchemaVersionMalformedAndFuture(t *testing.T) {
	req := require.New(t)
	check := assert.New(t)
	s := testutil.NewTestStore(t)
	for _, value := range []string{"bad", "0", "-1", "999999999999999999999999999999999", strconv.Itoa(store.SchemaVersion + 1)} {
		t.Run(value, func(t *testing.T) {
			req := require.New(t)
			check := assert.New(t)
			_, err := s.DB().ExecContext(t.Context(), s.Rebind("UPDATE archive_metadata SET value = ? WHERE key='schema_version'"), value)
			req.NoError(err)
			req.Error(s.InitSchemaContext(t.Context()))
			var got string
			req.NoError(s.DB().QueryRowContext(t.Context(), "SELECT value FROM archive_metadata WHERE key='schema_version'").Scan(&got))
			check.Equal(value, got)
		})
	}
	_, err := s.DB().ExecContext(t.Context(), "DROP TABLE archive_metadata")
	req.NoError(err)
	version, err := s.SchemaVersionContext(t.Context())
	req.NoError(err)
	check.Zero(version, "missing legacy metadata must not be created by probe")
}

// schemaContractDigests and schemaContractPostgresDigests record, per
// SchemaVersion, the digest of what that version builds on each backend.
// Append only.
var (
	schemaContractDigests = []string{
		1:  "08c288dc75ccc5c75f4513cf92a10f34a75b5e918f7ceea83bf870040e252358",
		2:  "ad86bbf0db74619be9eaefae6f34bcaad37f3520a9a302810c0fc867735cd4c1",
		3:  "bde397bba4bf884c55327b3956af11cd69400f7fdfdf60b34a05eaeeb5534b84",
		4:  "ed0092e4f507e327350bb9bbf2f0cfcd3cb8e53c9ca57f509c514e7e3f68579e",
		5:  "ed0092e4f507e327350bb9bbf2f0cfcd3cb8e53c9ca57f509c514e7e3f68579e",
		6:  "c4e06b60819045ffe63afda9caeb916e2b5f9d3b77f7ffc7c06b037625a8a2b7",
		7:  "4556a30227e7e696a688d1e96d71c565304c6119e6964d8933085c47a42dad34",
		8:  "9580fe5b37f693d1711c74b31f6651268c99a6016039fcf023821502853793fd",
		9:  "c07287fd6b88c73e3e34d8a2b23ed064916d4ea290bbe416561860e992f4ec53",
		10: "da0cc2d980a72019a4b62685f0938c23248237b5dad6e98e6e58756cf0a445aa",
		11: "d3b5779bbd283bb4a6ccc932233bdbf7b4ea4d6c2453d43cf011a052a13c1064",
		12: "77b6d3434f3091970112c2a27f20f8b9e940c0a71b5a16b280d552b3857412b5",
		13: "c5ccb9e5b3659b94a2d66acfd0cf8ea323e70abb3000f3c5792c10ecf79f85b8",
		14: "1092127cfc654d884f52634204dee6d04d5c4c9d966fe997263d064c871a21ee",
		15: "571660ef3e1c045c57ada148b252d90acd7ef291458a7a46a1327b1034dde653",
		16: "62de77a40a4f77177c2bab8d38ee3df0c1c269ca2818c11ae95ad3f0a7e23656",
		17: "b8cd27ce189a5c7be16d8bef6208a46e622cf796362eb40ba19043fd5fa08bdf",
		18: "aa3901c4c46a3dbf2575830f2ff6fc16f2f9f66ce8e2c395c8657663db56b8f0",
		19: "5cf89cccb1daee63eb6ed983101263511b6f06990c4c4677e0ecc186166bf209",
		24: "743ff4c80a91bd368adb9c140b5f099cef3b604e97a32a4d1a7a7356f77efb48",
		25: "b47d58c3e09db075a9e66df4c1544e406781e5944e6ec8426e7eb5f95549e51f",
		27: "0fa85360e177bed150718440d3aea27b8d0eb71b70859608239ddafa26526abd",
		28: "fa82fa81b7c53e7043ceb4d98855155372ae81d7dbb916c6e4e13957543e6f23",
		29: "d99ea22b46701498162c909cb7a0f2404f6487e42e0ba0bcf8769c58d0814194",
		30: "41d1794a318cda45f41e498843ee7f7bff6d96ab206b4ed9dfc4d52dc52ea270",
		31: "cad2b896394a3b1df1cb8b71cc2db52e893623272d87e1ede64ad757e6aba500",
		32: "67195ce591cb53fde19ccf89d46f57a8d1cba7fcb96efd0b1d120dcde4c0dceb",
		33: "7158a0bdc0768658194eacd650486e790f43ce0ab26f9aeffcd01843e3958ecb",
		34: "46790542c505c944c29e50066f1875ac7cfe3ea42cccf0b0ec098ff23ca5d1eb",
		35: "20e21e50260dd31c150213d13e0600661424e54885c9938e6895314dde23a2aa",
		36: "ad076c4da9652ccf15eb7cb0a55cf57d6ec49f8c5db885db0bc44cac836c79ce",
		37: "f6d6ae3d753476a4261d54df5d413994ec987dc34137fccf421f215bf0a11b7e",
		38: "ac18227f57322ed8e822c5406000375e7e3aa2b47c73246ba36e9b0628c9bb66",
		39: "3b4a4d69ac0ae321fddcd1836b788118f5a7f25cda49d89ef8c327bd7338288d",
		40: "a26d72acc985ec3ca25ab69f8173b6fc2fb050f26298e162a0cc1358abeda0f9",
		41: "87805b27cac30a9b23f779a8bec0c9d5bf5d5cc463b286fb63f645e60567aa56",
		42: "d59c2905aca47c18220182ebf5ada7a8e781f5bda3d2cb65d6bdd6d66fd2d936",
		43: "81541e5c85e1846374020de19a42c4a481af1554161331bb68890c3d0975057b",
		44: "053a17f434e83a1e31845b1fe434b0f4a46eaf43c2ef9accd915b34323410c7d",
		45: "976143b6a16bea27c9ddbf2e2c23e3909e3c0fd48b3a3ec65f877afd88c278dd",
		46: "b461fc6b400cfef51c90d20946d31003ec68190467c137e3eb6adf29af2a881f",
		47: "446ac2e639d0c49992e416072be4c2d80544325b30d1e90d6e5cee0db2ea7896",
		48: "07dd36cdfff6c46735a6db924e0f9e3701dd68d8fec798f196c894ba7cdc948d",
		49: "aba299e2311d826c1db938c2461c3bc9a8d844065695c4f6548af4e0d9a32df8",
		50: "347d939adf66868ab2e3e0428fb71339805a692ef2d96da15f831d51ac2f91ee",
		51: "be6aeefda5719ca9d57a36685681616c98dcf69b88532f64a48edafb87b32542",
		52: "3c63d99a3e32b40e22fc4a247bd230991b69cafb8915715979808079fc1d7e2b",
		53: "c485d329120714c22ffb5d776959e79c4e532b1e692f4e595175864a8641ec18",
		54: "38d996c20f84a709ef4767ca61122ac2da4082639134c7bfd04dce9532ae18ed",
		55: "b083b22e40f0df982448a724e273fbe00051560d023afb80d0f928fce1d86a03",
		56: "0cdb5a3252457cad8382cf6012f01a6ba5dd25b912dcf06d2322d64d6060033d",
		57: "c04e56628dbe6bbf7358c9127091464444d8451f02b47c741d0e2f37f7c50e6c",
		58: "2b55e4b0eab4ce62cd8c512d0f811f09d7d528802aab60674e6a95e5d57c21c9",
		59: "2b55e4b0eab4ce62cd8c512d0f811f09d7d528802aab60674e6a95e5d57c21c9",
		60: "3968016b63778e461bf2a41a1984c33e0fcc7625beaec5da9679c5462554e9d0",
		61: "65a209571eed875bdfa9d7091968ae331fad07dcd19aa86de91fd39aef8ad5f9",
		62: "7cccbfb3295f022af58461c4e5a2858d1bdfaa6bd2d95efffe47efe4a64ef6d0",
		63: "a14a70cc895306bc01f59ccf548068f22428a0ff63fe4dfc551996ec30c73a69",
		64: "48f5b98789087105b9a1941abaa7ee036e019424f5fe4cf001d0eb981b559b4e",
		65: "b61f0397b229e6861f42d17ab38cee1a6622d4124be1173ef0060d7f527f2862",
		66: "36381a771307cf228f945bcdd08b2c8bcd1da92f8d01f906b5f44c0a9ccda986",
		67: "bfa947d947e2ec3726954184ccfeccc1b748469b38f3dfc8d7b1f2b7b6f5ada8",
		68: "dd47401fa2ed019529b66fb85cca2cc4e7a3e3b54ebd05a7f5010b1e4a142a0b",
		69: "46c6003138b2c113a8adf2fea6a46b9dcf82ebf9aa41fae783e67e65d31dc222",
		70: "106553e11ee971c278f86b252ae206fce2e9d7975035c22d085440e1e0f9909f",
		71: "242e5d4e81c28817dc8c9f0c28c7ee0027e1e2c0570e0eac6f9001e5c4f882b7",
		72: "9b397505ea26ce913d31453517483f503c889256d6e044577a6138cfb6a73818",
		73: "1e55bbe4b7be2b8174be62f438533f7fe30e336a4d819e780bf5c397f329b47d",
		74: "20f258d46063cafa6e738585ac67f0113cf62030b46ca6299c76a1f555baddda",
		75: "80458b8967c9a9e7ae77ed71708e24c7b3711b6308f2c1313bf9815de7fecaa4",
		76: "7a337b04ea35b132f1d8bcb8aec0ce096bfa2633687b719baeb5d96a2f725109",
		77: "7b2505ae6b33261e913381684f0559cd6017c817d022fc09f5db129aa997e50e",
		78: "0622501cbf1a84f880d285007bf344ff9f5e19df41fd00eb78ef0d6240fe3e46",
		79: "17e14896086a4194e0fd63a59b1a07716ad85e85625adf49ecfd3279ca765c0d",
		80: "fe54d83857d4d42acdc696ca09ef84d7b34bda38ae178490847d34aa17de4fc2",
		81: "efb375fa4374aa3a11c4c156a8993c4a09c412ca961d7402cd4f1b6cb1e9f41e",
		82: "1842162f6f624a536d2239cde1942202aef4d01a63e44e9efa9e5f6a7a831a29",
		83: "3991e120f81fe79b5a2df450804f29589115e4ae8d6f0d3b847d06c773fe3386",
		84: "bbf5cb6766b15212afba14dba31dec3637c539ed52578ef9d8efdf4e9a46e6b0",
		85: "3137db55f409c3e141a90f82d1e17e61c855a5da957ee3ca2c7366b5ea503c1b",
		86: "d6d68e5185cffd0bb154dcc6c0c333fca12d6bbd0963bd7dd7064e6062eacd3a",
		87: "e295186bd0138aca1206017ce54543cde6d4ee4d9f8b2701b7c3e3a2949e2540",
		88: "472c63760df55c0cf8999c4642ae8f4f0160a28ab96eb3f0c83cca404c5ac295",
		89: "91e5447b8834648eba5f7033d34f771c83e9c2c9aac95095414f18037485fb8b",
		90: "b98fbcbcf02ec039ac99cb2090a330de40d13cd3b5533b0106c6cd0d6f99dcdf",
		91: "320c7e122cce06e60ecc4e10c917017c67a9dd14b8b931a1c6246cfac248300f",
		92: "53f9a1a6340782d283d9d7ae6100a89219dd2cd782a49f3a33a5835478d52143",
		93: "b77ec312045b971ddd32ee23da13d6c78f3f3d6d8e27e231b4202977d2e4465d",
	}
	schemaContractPostgresDigests = []string{
		1:  "7c554ff06468af9bf30950e6e4f2954b52f84d7dd0e6708f4fdd932fda007ed3",
		2:  "7f207ef54527a376aebc79ee9c2217e3af0bfb1171ed98af2ef5504ea7dec7ca",
		3:  "a60a2d5f70be37cbfd6ea4bf8c264be5d70f1dec16dd87d611ead7c0b01ec823",
		4:  "68f409716bd517ddda67402e966ff5d8fb2d00326ffef42fedccb77a0f11584c",
		5:  "68f409716bd517ddda67402e966ff5d8fb2d00326ffef42fedccb77a0f11584c",
		6:  "9a63d5ae5ad40ebca9500de9b3de10cdbce185d7ca8f0039e49db3b22e2f2fc0",
		7:  "dd594306d490f5788e087fc49fb223370d2d5cf6d0d457666770d45adf59b7d5",
		8:  "eeda778f8f171d2f2eb0b1d9dd00d725a40a7c05832738f1fb295f57bb892f1d",
		9:  "3291ad98ccf60a283854288956d5784dc2c1ce122f521aa8123b200ae16791c6",
		10: "abe822a2b3ba31bca556d4da218fd6542b3e4ba95acf4731231f47fc6a2a44f8",
		11: "0a64c9d206531b241d1066d3426dd21f6334d1e2c99468d838b8dac4a794cf70",
		12: "21a6d84fac2dd2c3c1d04d23e56e6fc977dfb4431a11beed75678274fbdf11b3",
		13: "da8aa0a2023db284656a471e2640b80ec2be2a5d110136cb8e62f81739a384ac",
		14: "00ca50153fc0f90dc588225b0ce9b9097caf71dc42a47e73e7d03f2bfc460a93",
		15: "47f70765d8793d9fdbbe65b259829caffb39d737d386216820f3067d4771c244",
		16: "ccfde395fe0b24f87e1a32375c67eab640f768083de3e3e5ef965ab918b08903",
		17: "08e0d79f0aced4f968ff10240fbd16b8af90bab114e8ac15e2dde7500c8eed86",
		18: "0b50a4dde53b4c696b678b26f07bf34d09809231d76c264603a00fc1865b9f07",
		19: "bc49846bd633ccbd5930a60cd90fdc50ce392b354b1789936df543306efa36a1",
		24: "ba816feeaa25dde2fdc93221f47c84bf283e2798c4b92cec1534cd087b3df552",
		25: "b8d1c951733d7fd80dcac39ed8bb38fccd11e622712c8f7b108b2f16dc2f3d3f",
		27: "21dcda6fd8282b00a610c195484955ad74cf5d82745e3cfd70ebae94c1882c31",
		28: "8635b895db8e63c0047919852ebd9d06969867b5ee9dbe0d5864775ee39b1357",
		29: "9b5dde3f88bebb178ad918e86607113f312fdda56bd859b72450286e1a1f6182",
		30: "9b5dde3f88bebb178ad918e86607113f312fdda56bd859b72450286e1a1f6182",
		31: "f4b83986f7def2d4f1f49dce1074b828bb0bb2a3ff042ced1a512b8443407c90",
		32: "d1947235dc5ffd4d0c8f611722e887faa3464bfaa8565e8713af1701e128b947",
		33: "d1947235dc5ffd4d0c8f611722e887faa3464bfaa8565e8713af1701e128b947",
		34: "7a1753c30acf49ee4b97ec23e42228cd94f70b0f3dca308bffd0f038d5461f59",
		35: "7a1753c30acf49ee4b97ec23e42228cd94f70b0f3dca308bffd0f038d5461f59",
		36: "9bd56e75e273ac9afb7f9acdd76732b2494d011b57f88951951d9be1649824d1",
		37: "7620e8c5b65db28a3b5bd6a0f709e53df28c5d7ee2fae42454e372508d9bc10e",
		38: "5244b660c5b79ef46144ba5a9fa9470f84a15fe6b2cb1a3ffd11d2a39157ec32",
		39: "77f763ebf58ff6f1df95dac4e187489afb6cc3521177cac60e7eef0894a8306a",
		40: "fd168ca80dd687aba404bf05be9a932eb5530303b9ac0cd73f91cc7ee01c14f2",
		41: "f5438190c64d99d1f9d8f85e6a2d0508a8296aae5dfc5b389c5a1dc3e16c59d6",
		42: "f3cc0baedce3bb1638cc4a4ecf5443039c176fd069c25975397bb35c41c26167",
		43: "663fab118e92dbefaf81cd6b9fe01b91643048581f26a756ed3607993c9d1de6",
		44: "90c8894dd03273a01e067bb094b20f58c97d009d003aa0953d456a1ced6443aa",
		45: "944577f5687a62a6defc5df8a5e39abd24a3ca1ad42791f9bda550cdbd1dc36d",
		46: "b66d14fe605ee1d2b7500ed949a5bc40dc60c068a45dafd41099df66312e223b",
		47: "7f0413f60ff0523e71e0a7c2fbd6e52ff87148c1807e6b7d792bafeecb61bc5a",
		48: "88e0cabb45d64a8274c254a16a8c5990205c16f8eeca807a579cb38d336bcf04",
		49: "26e862477d035b98f3c45c39dc90d03383e5adc4bd148790c0efd0b27900ce8c",
		50: "504e4433a0f6934a24e064cd5605296ec98e2baced32c20584932552130b2f67",
		51: "a65d923d424b937fa2e2c8a9fc4f1c4ad520e2a529bd3133757c69583008e673",
		52: "5e8fb6be0c8d3d43ac51d8944eb6ff54dddb40305690ac6ddfb6526c7b495f20",
		53: "c855654fa827bae1481e147fb34676bf914a72419e57980592b0b4ea427142e8",
		54: "30e7184196e70d2d3d9de5745c7ca5fdd295db46d350b702f9bba185cc7f3b57",
		55: "92dba0105ebf19b1405cf6398edbe46dbbd755de89a9d877e96610e4d0a9c9e2",
		56: "cc39849ff3ca30ca855f283580614a89a8f4a311ab362418fedbbc926afcf556",
		57: "cc39849ff3ca30ca855f283580614a89a8f4a311ab362418fedbbc926afcf556",
		58: "02bc7b6ba5adb96d796869cda3dc6c035eea61d24ef38aa4ebc78a460db9c9c1",
		59: "652d7e38714e9de61c8af73a8b9cdf4e061ed0f088b8752788d86a54254da962",
		60: "8acf22c84be0c36927982e7122bbd0ad59280cd1ff00ebae2588d918e0bf56ba",
		61: "50977c3ec451d0c20fd81333bc7cabb639ca16265901798b6982d564b353da48",
		62: "c8dfd4a27b5ee00d643b3a66e9817877a9a45e6baa5c7c8488918a8641664973",
		63: "c8dfd4a27b5ee00d643b3a66e9817877a9a45e6baa5c7c8488918a8641664973",
		64: "f313e1eb7bbe4564f00c54df304a5a8e4976af63b96480d07fe70657a934559e",
		65: "8f306a1a35648a600b1b84279e3205776f947eb32e76aa1c94af18a851193d6b",
		66: "8f306a1a35648a600b1b84279e3205776f947eb32e76aa1c94af18a851193d6b",
		67: "f12792f5d173604d80a8d5023291d4aa0064a575e7c9bd19165fa31dbb4fed13",
		68: "d1bbf8ba945db801c617826ec4a8e6e6faad32dc68edb2489e5780a2675e0633",
		69: "8f040b4463fad8577a7cc9c2896e644de6df6342c86cf4c3e5a498200e3e53c5",
		70: "d9275e421295fba8fb4f42b456ce211701676f9371e0fa3decd75d41a6d4b48b",
		71: "5a4958373bb801d36a26dc922316520f2f29499765c37103bd55ecc5e082eedc",
		72: "5a4958373bb801d36a26dc922316520f2f29499765c37103bd55ecc5e082eedc",
		73: "612ccc9f1ccb6c031dd8e988825ff6204d19463ca6c56f1a314dc561e8bf60fa",
		74: "492a025387314bdf12e366b20c104c7d0d1e47ad93ce53a3c339f30af63f75a5",
		75: "492a025387314bdf12e366b20c104c7d0d1e47ad93ce53a3c339f30af63f75a5",
		76: "09213652bb7e2a96ff16783063fc394639065fbdbcd08802bed54d6e25bfb6e4",
		77: "09213652bb7e2a96ff16783063fc394639065fbdbcd08802bed54d6e25bfb6e4",
		78: "a973af1a716c35c4a8ab0396981d8b51e345ae73c3250d6287784e217d2e217b",
		79: "a973af1a716c35c4a8ab0396981d8b51e345ae73c3250d6287784e217d2e217b",
		80: "539743614049cee4d8d7d3bdf599ce24948f98df62c84c5f2c5251b5113a22aa",
		81: "3ff3c357042837bbc274e811fd13a2fd3d9b69e201f2d98561961a9526ae5203",
		82: "8c0573bea91dd2c96d9d5ecae698f9fa84704ebca5f6ca013cadbc98e72c33b8",
		83: "3b1b21399d12ed7c184923f7d40af2322b74655ea3f475c7c794ff8eaceb3cb5",
		84: "43556eba02b3b67b643b609f4f463ce21ae077a2e6676bd931f63686f39e0d83",
		85: "9210b881905f512ad0a8b810e1cbe7520ee10f2e57d12b4227d9516f893dcbb4",
		86: "bbd6f5ed7f9353acc12b543543e13058a49a26da47786b50d136670331bbb633",
		87: "c04c1c866e98ed3c7400923d691ff18e8151834759459d1fa236add222af8ed6",
		88: "2501592b5fc2a1b5255334289181fe484dd88a480f3d89b12e4c581a26ee05d1",
		89: "6b9f6d9b97e05d13e96e90cfeff574cf00b55400b40fa75b2fe521d1eed24256",
		90: "ac25ef5c468ffd899994184b67403319370bdbe9f816924c92264b04f3291eb8",
		91: "76f4505bda599cfc650df03508e7fb23b6e8713df1170025a840246a3ac0a11a",
		92: "1325c703df05ccee7c6bd46d0ad715aa0c2ceed2e9d01edeea82c32b389c2cab",
		93: "7c609bb1577722b3cd739b0ae86a4de53daf2912becae65cc76207f9e50f1e97",
	}
)

func TestSchemaVersionContract(t *testing.T) {
	checkSchemaContract(t, "schemaContractDigests", schemaContractDigests, schemaContractDigest(t))
	if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		s := testutil.NewTestStore(t)
		checkSchemaContract(t, "schemaContractPostgresDigests", schemaContractPostgresDigests, schemaContractPostgresDigest(t, s))
	} else if len(schemaContractPostgresDigests) != len(schemaContractDigests) {
		assert.Failf(t, "missing PostgreSQL schema digest", "append the PostgreSQL digest for SchemaVersion %d to schemaContractPostgresDigests; "+
			"this test prints it when run with MSGVAULT_TEST_DB set to a PostgreSQL URL", store.SchemaVersion)
	}
}

func checkSchemaContract(t *testing.T, list string, digests []string, digest string) {
	t.Helper()
	last := len(digests) - 1
	if last != store.SchemaVersion || digests[last] != digest {
		assert.Failf(t, "SchemaVersion not bumped", "schema or migration list changed without a SchemaVersion bump: "+
			"set store.SchemaVersion to %d and append %q to %s", max(last+1, store.SchemaVersion), digest, list)
	}
}

// schemaContractPostgresDigest hashes the tables, columns, constraints,
// indexes, views, triggers and functions a fresh PostgreSQL archive gets, plus
// its migration ledger. Schema names are stripped because each test runs in
// its own database or schema; extension-owned objects are skipped.
func schemaContractPostgresDigest(t *testing.T, s *store.Store) string {
	t.Helper()
	parts := queryStrings(t, s, `
WITH ns AS (SELECT oid, nspname FROM pg_namespace WHERE nspname = current_schema()),
own AS (SELECT c.oid, c.relname, c.relkind FROM pg_class c JOIN ns ON c.relnamespace = ns.oid
	WHERE NOT EXISTS (SELECT 1 FROM pg_depend d
		WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'))
SELECT replace(def, (SELECT nspname FROM ns) || '.', '') FROM (
	SELECT 'column ' || o.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) ||
		CASE WHEN a.attnotnull THEN ' not null' ELSE '' END ||
		CASE WHEN a.attidentity <> '' THEN ' identity ' || a.attidentity::text ELSE '' END ||
		coalesce(' collate ' || coll.collname, '') ||
		coalesce(' default ' || pg_get_expr(ad.adbin, ad.adrelid), '') ||
		CASE WHEN a.attgenerated <> '' THEN ' generated' ELSE '' END AS def
	FROM own o JOIN pg_attribute a ON a.attrelid = o.oid
	LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
	LEFT JOIN pg_type ty ON ty.oid = a.atttypid
	LEFT JOIN pg_collation coll ON coll.oid = a.attcollation AND a.attcollation <> ty.typcollation
	WHERE o.relkind IN ('r', 'p', 'v', 'm') AND a.attnum > 0 AND NOT a.attisdropped
	UNION ALL
	SELECT 'constraint ' || o.relname || '.' || con.conname || ' ' || pg_get_constraintdef(con.oid)
	FROM own o JOIN pg_constraint con ON con.conrelid = o.oid
	-- PostgreSQL 18 lists NOT NULL as constraints; attnotnull already covers it.
	WHERE con.contype <> 'n'
	UNION ALL
	SELECT 'index ' || pg_get_indexdef(o.oid) FROM own o WHERE o.relkind = 'i'
	UNION ALL
	SELECT 'sequence ' || o.relname || ' ' || format_type(sq.seqtypid, NULL) || ' ' || sq.seqstart || ' ' ||
		sq.seqincrement || ' ' || sq.seqmin || ' ' || sq.seqmax || ' ' || sq.seqcache || ' ' || sq.seqcycle
	FROM own o JOIN pg_sequence sq ON sq.seqrelid = o.oid
	UNION ALL
	SELECT 'view ' || o.relname || ' ' || pg_get_viewdef(o.oid) FROM own o WHERE o.relkind IN ('v', 'm')
	UNION ALL
	SELECT 'trigger ' || pg_get_triggerdef(tg.oid) FROM own o JOIN pg_trigger tg ON tg.tgrelid = o.oid
	WHERE NOT tg.tgisinternal
	UNION ALL
	SELECT 'function ' || pg_get_functiondef(p.oid) FROM pg_proc p JOIN ns ON p.pronamespace = ns.oid
	WHERE p.prokind IN ('f', 'p')
		AND NOT EXISTS (SELECT 1 FROM pg_depend d
			WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
) defs ORDER BY 1`)
	for i, part := range parts {
		parts[i] = normalizeSQL(part)
	}
	parts = append(parts, queryStrings(t, s, `SELECT name || ' ' || version FROM applied_migrations ORDER BY name`)...)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

// schemaContractDigest hashes what InitSchemaContext builds on a fresh SQLite
// archive (schema objects and migration ledger rows) plus both dialects'
// legacy column statements and the FTS and PostgreSQL schema files. FTS
// objects exist only under the fts5 build tag, so they come from
// schema_sqlite.sql instead.
func schemaContractDigest(t *testing.T) string {
	t.Helper()
	s, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "contract.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.InitSchemaContext(t.Context()))
	var parts []string
	for _, object := range queryStrings(t, s, `SELECT type || ' ' || name || ' ' || sql FROM sqlite_master
		WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite!_%' ESCAPE '!' AND name NOT LIKE '%!_fts%' ESCAPE '!'
		ORDER BY type, name`) {
		parts = append(parts, normalizeSQL(object))
	}
	parts = append(parts, queryStrings(t, s, `SELECT name || ' ' || version FROM applied_migrations ORDER BY name`)...)
	// Legacy ADD COLUMN statements only run on old archives, so a fresh one
	// never shows them.
	for _, d := range []store.Dialect{&store.SQLiteDialect{}, &store.PostgreSQLDialect{}} {
		for _, m := range d.LegacyColumnMigrations() {
			parts = append(parts, normalizeSQL(m.SQL))
		}
	}
	for _, name := range []string{"schema_sqlite.sql", "schema_pg.sql"} {
		data, err := os.ReadFile(name)
		require.NoError(t, err)
		parts = append(parts, normalizeSQL(string(data)))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

func queryStrings(t *testing.T, s *store.Store, query string) []string {
	t.Helper()
	rows, err := s.DB().QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		out = append(out, value)
	}
	require.NoError(t, rows.Err())
	return out
}

// normalizeSQL drops comments and collapses whitespace outside quoted text, so
// comment edits and CRLF checkouts keep the digest while literals stay exact.
func normalizeSQL(sql string) string {
	var out strings.Builder
	var quote byte
	space := false
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			space = true
			continue
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			space = true
			continue
		}
		if space && out.Len() > 0 {
			out.WriteByte(' ')
		}
		space = false
		out.WriteByte(c)
	}
	return out.String()
}

func TestNormalizeSQL(t *testing.T) {
	assert.Equal(t, "CREATE TABLE t ( a TEXT DEFAULT ' -- x  ' );", normalizeSQL("-- note\r\nCREATE  TABLE t (\r\n  a TEXT DEFAULT ' -- x  ' -- trailing\r\n);\r\n"))
	assert.NotEqual(t, normalizeSQL("SELECT ' '"), normalizeSQL("SELECT '  '"))
}

func TestInitSchemaUnlessCurrentSQLiteFastPath(t *testing.T) {
	for _, repair := range []string{"default collection", "account identity keys", "system seeds", "skips schema DDL"} {
		t.Run(repair, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			s := testutil.NewTestStore(t)
			if s.IsPostgreSQL() {
				t.Skip("SQLite-specific fast path test")
			}
			ctx := t.Context()
			src, err := s.GetOrCreateSource("gmail", "sqlite-fast@example.com")
			require.NoError(err)
			switch repair {
			case "default collection":
				_, err = s.DB().ExecContext(ctx, `DELETE FROM collection_sources WHERE source_id = ?`, src.ID)
				require.NoError(err)

				require.NoError(s.InitSchemaUnlessCurrentContext(ctx))
				collection, err := s.GetCollectionByNameContext(ctx, store.DefaultCollectionName)
				require.NoError(err)
				assert.Equal([]int64{src.ID}, collection.SourceIDs)
			case "account identity keys":
				require.NoError(s.AddAccountIdentityContext(ctx, src.ID, "Alice@Example.com", "manual"))
				_, err = s.DB().ExecContext(ctx,
					`INSERT INTO account_identities (source_id, address, source_signal) VALUES (?, 'alice@example.com', 'header')`, src.ID)
				require.NoError(err)

				require.NoError(s.InitSchemaUnlessCurrentContext(ctx))
				identities, err := s.ListAccountIdentitiesContext(ctx, src.ID)
				require.NoError(err)
				assert.Len(identities, 1)
			case "system seeds":
				definition, err := s.GetAttributeDefinitionBySlugContext(ctx, store.AttributeObjectPerson, store.AttributeSlugAskMeAbout)
				require.NoError(err)
				_, err = s.DB().ExecContext(ctx,
					`UPDATE attribute_definitions SET options = '{"max_length":120}' WHERE universal_id = ?`, definition.UniversalID)
				require.NoError(err)
				_, err = s.DB().ExecContext(ctx, `UPDATE relationship_types SET is_symmetric = FALSE WHERE slug = 'neighbor'`)
				require.NoError(err)

				require.NoError(s.InitSchemaUnlessCurrentContext(ctx))
				definition, err = s.GetAttributeDefinitionBySlugContext(ctx, store.AttributeObjectPerson, store.AttributeSlugAskMeAbout)
				require.NoError(err)
				require.NotNil(definition.Options)
				assert.Equal(280, definition.Options.MaxLength)
				repaired, err := s.GetRelationshipTypeBySlugContext(ctx, "neighbor")
				require.NoError(err)
				assert.True(repaired.IsSymmetric)
			case "skips schema DDL":
				_, err = s.DB().ExecContext(ctx, `DROP INDEX idx_messages_source_sent_at`)
				require.NoError(err)

				finish, err := s.PrepareSchemaForDaemonContext(ctx)
				require.NoError(err)
				assert.Nil(finish, "current SQLite archive returns no deferred work")
				var count int
				require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_source_sent_at'`).Scan(&count))
				assert.Zero(count, "steady-state SQLite fast path must skip full schema DDL")

				// Lowering schema_version triggers the full upgrade path again.
				_, err = s.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`, strconv.Itoa(store.SchemaVersion-1))
				require.NoError(err)
				require.NoError(s.InitSchemaUnlessCurrentContext(ctx))
				require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_source_sent_at'`).Scan(&count))
				assert.Equal(1, count)
			}
		})
	}
}

func TestPrepareSchemaForDaemonDefersHeavyBackfillsAndIndexes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	if s.IsPostgreSQL() {
		t.Skip("SQLite-specific deferred upgrade test")
	}
	ctx := t.Context()
	src, err := s.GetOrCreateSource("gmail", "upgrade-defer@example.com")
	require.NoError(err)
	convID, err := s.EnsureConversation(ctx, src.ID, "thread-1", "Subject")
	require.NoError(err)
	msgID, err := s.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "msg-1",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Deferred upgrade test", Valid: true},
	})
	require.NoError(err)

	// Simulate an older archive missing heavy indexes (both schema.sql and Go
	// indexes) and unapplied full-table backfills.
	deferredIndexes := []string{
		"idx_attachments_storage_path",
		"idx_message_recipients_email_from",
		"idx_message_recipients_normalized_email",
		"idx_messages_rfc822_message_id_canonical",
		"idx_messages_source_content_changed",
		"idx_messages_source_owner",
	}
	for _, idx := range deferredIndexes {
		_, err = s.DB().ExecContext(ctx, `DROP INDEX IF EXISTS `+idx)
		require.NoError(err)
	}
	_, err = s.DB().ExecContext(ctx, `
		DELETE FROM applied_migrations WHERE name IN (
			'messages_content_changed_at_backfill',
			'messages_last_modified_backfill',
			'messages_last_modified_null_repair',
			'source_message_counts_v1',
			'directory_projection_v1',
			'meeting_projection_v1',
			'calendar_event_projection_v1',
			'attachment_bytes_hash_v1',
			'matrix_encrypted_events_v1'
		);
		DROP TABLE source_message_counts;
		DROP TABLE chat_members;
		UPDATE messages SET content_changed_at = NULL, last_modified = NULL WHERE id = ?;
		UPDATE archive_metadata SET value = ? WHERE key = 'schema_version';
	`, msgID, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)

	finish, err := s.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish)
	assert.False(s.SchemaWriteReady(), "legacy archive must mark schema writes unready until deferred uniqueness migrations complete")

	// Synchronous phase installs runtime tables without running heavy indexes or backfills.
	counts, err := s.SourceMessageCountsContext(ctx)
	require.NoError(err, "source_message_counts table must exist for runtime reads before finish runs")
	assert.Empty(counts, "source_message_counts recount must be deferred")

	var chatMembersTable int
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='chat_members'`).Scan(&chatMembersTable))
	assert.Equal(1, chatMembersTable, "chat_members table must exist before finish runs")

	for _, idx := range deferredIndexes {
		var count int
		require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&count))
		assert.Zero(count, "index %s must not be built synchronously before HTTP starts", idx)
	}

	var contentChangedAt, lastModified *string
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT content_changed_at, last_modified FROM messages WHERE id = ?`, msgID).Scan(&contentChangedAt, &lastModified))
	assert.Nil(contentChangedAt, "content_changed_at backfill must be deferred")
	assert.Nil(lastModified, "last_modified backfill must be deferred")

	version, err := s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion-1, version)
	matrixAppliedBefore, err := s.IsMigrationAppliedContext(ctx, "matrix_encrypted_events_v1", 1)
	require.NoError(err)
	assert.False(matrixAppliedBefore, "Matrix placeholder migration must be deferred")

	// Running finish completes all deferred indexes, backfills, and stamps SchemaVersion.
	require.NoError(finish(ctx))
	assert.True(s.SchemaWriteReady(), "schema writes must become ready once deferred uniqueness migrations complete")
	matrixAppliedAfter, err := s.IsMigrationAppliedContext(ctx, "matrix_encrypted_events_v1", 1)
	require.NoError(err)
	assert.True(matrixAppliedAfter, "Matrix placeholder migration must run during finish")
	for _, idx := range deferredIndexes {
		var count int
		require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&count))
		assert.Equal(1, count, "index %s must exist after finish completes", idx)
	}
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT content_changed_at, last_modified FROM messages WHERE id = ?`, msgID).Scan(&contentChangedAt, &lastModified))
	assert.NotNil(contentChangedAt, "content_changed_at must be backfilled after finish")
	assert.NotNil(lastModified, "last_modified must be backfilled after finish")

	counts, err = s.SourceMessageCountsContext(ctx)
	require.NoError(err)
	assert.Equal(int64(1), counts[src.ID].Live)

	version, err = s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
}

func TestPrepareSchemaForDaemonPostgreSQLDefersWork(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	deferredIndexes := []string{
		"idx_messages_source_sent_at",
		"idx_attachments_thumbnail_hash",
		"idx_attachments_storage_path",
		"messages_search_fts_idx",
	}
	for _, idx := range deferredIndexes {
		var preCount int
		require.NoError(f.Store.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1`, idx).Scan(&preCount))
		require.Equal(1, preCount, "precondition: PostgreSQL index %s must exist before drop", idx)
		_, err := f.Store.DB().ExecContext(ctx, `DROP INDEX IF EXISTS `+idx)
		require.NoError(err)
	}
	_, err := f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = $1 WHERE key = 'schema_version'`, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)

	finish, err := f.Store.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish, "PostgreSQL upgrade must return deferred background work")

	for _, idx := range deferredIndexes {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1`, idx).Scan(&count))
		assert.Zero(count, "PostgreSQL index %s must be deferred", idx)
	}
	version, err := f.Store.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion-1, version)

	require.NoError(finish(ctx))
	for _, idx := range deferredIndexes {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1`, idx).Scan(&count))
		assert.Equal(1, count, "PostgreSQL index %s must exist after finish", idx)
	}
	version, err = f.Store.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
}

func TestPrepareSchemaForDaemonWritesSucceedAfterPartialFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	if s.IsPostgreSQL() {
		t.Skip("SQLite-specific deferred upgrade retry test")
	}
	ctx := t.Context()
	src, err := s.GetOrCreateSource("gmail", "retry-writers@example.com")
	require.NoError(err)
	convID, err := s.EnsureConversation(ctx, src.ID, "thread-retry", "Retry")
	require.NoError(err)
	msgID, err := s.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "msg-retry",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Retry writers", Valid: true},
	})
	require.NoError(err)

	// Simulate an upgrade missing ON CONFLICT unique indexes plus a failing
	// deferred schema-file index (a conflicting table blocks CREATE INDEX IF
	// NOT EXISTS idx_attachments_storage_path). If deferred schema indexes ran
	// before the unique-index migrations, finish would fail before installing
	// the ON CONFLICT targets and writers below would fail.
	_, err = s.DB().ExecContext(ctx, `
		DROP INDEX IF EXISTS idx_attachments_msg_source_part;
		DROP INDEX IF EXISTS idx_attachments_msg_content_hash;
		DROP INDEX IF EXISTS idx_participants_phone;
		DROP INDEX IF EXISTS idx_attachments_storage_path;
		CREATE TABLE idx_attachments_storage_path (id INTEGER PRIMARY KEY);
		DELETE FROM applied_migrations WHERE name IN (
			'attachments_content_hash_unique_index',
			'attachment_occurrence_unique_indexes_v1',
			'participants_phone_unique_index'
		);
		UPDATE archive_metadata SET value = ? WHERE key = 'schema_version';
	`, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)

	finish, err := s.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish)
	assert.False(s.SchemaWriteReady(), "legacy archive must mark schema writes unready until deferred uniqueness migrations complete")

	// First pass fails inside the deferred schema-file index step, after
	// structural ON CONFLICT unique indexes have already run.
	require.ErrorContains(finish(ctx), "idx_attachments_storage_path")

	// Writers running between retry attempts must succeed without ON CONFLICT errors.
	require.NoError(s.UpsertAttachment(ctx, msgID, "doc.txt", "text/plain", "aa/hash1", "hash1", 5))
	_, err = s.EnsureParticipantByPhone(ctx, "+15550100001", "Synthetic Phone", "phone")
	require.NoError(err)

	// Clearing the conflicting table lets the retry finish and certify SchemaVersion.
	_, err = s.DB().ExecContext(ctx, `DROP TABLE idx_attachments_storage_path`)
	require.NoError(err)
	require.NoError(finish(ctx))
	version, err := s.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
}

func TestSQLiteCurrentVersionFTSCapabilityReconciliation(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite-specific FTS5 capability switch test")

	prepareNonFTSArchive := func(t *testing.T) string {
		t.Helper()
		require := require.New(t)
		ctx := t.Context()
		dbPath := filepath.Join(t.TempDir(), "capability-switch.db")
		seed := testutil.NewSQLiteTestStoreAt(t, dbPath)
		src, err := seed.GetOrCreateSource("gmail", "fts-capability@example.com")
		require.NoError(err)
		convID, err := seed.EnsureConversation(ctx, src.ID, "thread-fts-cap", "FTS Capability")
		require.NoError(err)
		msgID, err := seed.UpsertMessage(&store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "msg-fts-cap",
			MessageType:     "email",
			Subject:         sql.NullString{String: "Capability Restore Subject", Valid: true},
		})
		require.NoError(err)
		require.NoError(seed.UpsertMessageBody(msgID, sql.NullString{String: "CapabilityBodyOnlyNeedle appears only in the body", Valid: true}, sql.NullString{}))

		partialMsgID, err := seed.UpsertMessage(&store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "msg-fts-cap-partial",
			MessageType:     "email",
			Subject:         sql.NullString{String: "Partial Backfill Subject", Valid: true},
		})
		require.NoError(err)
		require.NoError(seed.UpsertMessageBody(partialMsgID, sql.NullString{String: "StalePartialBackfillNeedle before live edit", Valid: true}, sql.NullString{}))

		// Simulate a current-version archive created by a build without FTS5:
		// messages_fts and metadata FTS objects are absent while schema_version
		// is already at SchemaVersion.
		_, err = seed.DB().ExecContext(ctx, `
			DROP TABLE IF EXISTS messages_fts;
			DROP TRIGGER IF EXISTS messages_metadata_fts_insert;
			DROP TRIGGER IF EXISTS messages_metadata_fts_update;
			DROP TRIGGER IF EXISTS messages_metadata_fts_delete;
			DROP TRIGGER IF EXISTS participants_metadata_fts_insert;
			DROP TRIGGER IF EXISTS participants_metadata_fts_update;
			DROP TRIGGER IF EXISTS participants_metadata_fts_delete;
			DROP TRIGGER IF EXISTS recipients_metadata_fts_insert;
			DROP TRIGGER IF EXISTS recipients_metadata_fts_update;
			DROP TRIGGER IF EXISTS recipients_metadata_fts_delete;
			DROP TABLE IF EXISTS messages_metadata_fts;
			DROP TABLE IF EXISTS participants_metadata_fts;
			DROP TABLE IF EXISTS recipients_metadata_fts;
			DELETE FROM archive_metadata WHERE key = 'metadata_fts_version';
		`)
		require.NoError(err)
		require.NoError(seed.Close())
		return dbPath
	}

	t.Run("InitSchemaUnlessCurrentContext restores and backfills messages_fts and metadata FTS", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()
		dbPath := prepareNonFTSArchive(t)

		reopened, err := store.OpenForTest(ctx, dbPath)
		require.NoError(err)
		defer func() { _ = reopened.Close() }()
		require.False(reopened.FTS5Available(), "precondition: messages_fts missing before reconciliation")

		require.NoError(reopened.InitSchemaUnlessCurrentContext(ctx))
		assert.True(reopened.FTS5Available(), "messages_fts must be restored and populated on an FTS5-capable build")

		var ftsTable int
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='messages_fts'`).Scan(&ftsTable))
		assert.Equal(1, ftsTable)

		// Body-only search must find the pre-existing message with no manual CLI backfill.
		matches, _, err := reopened.SearchMessagesContext(ctx, "CapabilityBodyOnlyNeedle", 0, 10)
		require.NoError(err)
		assert.Len(matches, 1, "body-only term must be searchable immediately after direct reconciliation")

		var metaVersion string
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&metaVersion))
		assert.Equal(strconv.Itoa(store.TextFoldVersion), metaVersion)
	})

	t.Run("PrepareSchemaForDaemonContext keeps fallback until finish backfills messages_fts", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()
		dbPath := prepareNonFTSArchive(t)

		reopened, err := store.OpenForTest(ctx, dbPath)
		require.NoError(err)
		defer func() { _ = reopened.Close() }()
		require.False(reopened.FTS5Available(), "precondition: messages_fts missing before reconciliation")

		finish, err := reopened.PrepareSchemaForDaemonContext(ctx)
		require.NoError(err)
		require.NotNil(finish, "FTS backfill and metadata FTS rebuild must be deferred into background upgrade work")
		assert.True(reopened.FTS5Available(), "FTS5 write maintenance must turn on as soon as messages_fts exists")
		assert.False(reopened.FTSSearchReady(), "FTS5 search reads must stay on subject/snippet fallback until finish backfills messages_fts")

		// Subject search still finds existing messages via the fallback before finish runs.
		fallbackMatches, _, err := reopened.SearchMessagesContext(ctx, "Capability Restore Subject", 0, 10)
		require.NoError(err)
		assert.Len(fallbackMatches, 1, "subject fallback search must find existing messages while FTS backfill is deferred")

		// Simulate one row already backfilled by an interrupted earlier pass,
		// then edit its body while backfill is still pending. FTS write
		// maintenance must update messages_fts so the final backfill pass
		// backfills missing rows without leaving stale text behind.
		var partialMsgID int64
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'msg-fts-cap-partial'`).Scan(&partialMsgID))
		_, err = reopened.DB().ExecContext(ctx, `INSERT INTO messages_fts (rowid, subject, body, from_addr, to_addr, cc_addr) VALUES (?, 'Partial Backfill Subject', 'StalePartialBackfillNeedle before live edit', '', '', '')`, partialMsgID)
		require.NoError(err)
		require.NoError(reopened.UpsertMessageBody(partialMsgID, sql.NullString{String: "UpdatedPartialBackfillNeedle after live edit", Valid: true}, sql.NullString{}))

		var metaVersionCount int
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT count(*) FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&metaVersionCount))
		assert.Zero(metaVersionCount, "3-table metadata FTS rebuild must stay deferred until finish runs")

		require.NoError(finish(ctx))
		assert.True(reopened.FTS5Available())
		assert.True(reopened.FTSSearchReady(), "FTS5 search must become ready once finish backfills messages_fts")

		// Body-only search must find both the deferred backfilled row and the live-edited row, never the stale text.
		bodyMatches, _, err := reopened.SearchMessagesContext(ctx, "CapabilityBodyOnlyNeedle", 0, 10)
		require.NoError(err)
		assert.Len(bodyMatches, 1, "body-only term must be searchable after deferred finish completes")

		updatedMatches, _, err := reopened.SearchMessagesContext(ctx, "UpdatedPartialBackfillNeedle", 0, 10)
		require.NoError(err)
		assert.Len(updatedMatches, 1, "live-edited row must be updated in messages_fts while backfill is pending")

		staleMatches, _, err := reopened.SearchMessagesContext(ctx, "StalePartialBackfillNeedle", 0, 10)
		require.NoError(err)
		assert.Empty(staleMatches, "overwritten body text must not remain stale in messages_fts")

		var metaVersion string
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&metaVersion))
		assert.Equal(strconv.Itoa(store.TextFoldVersion), metaVersion)

		// Steady-state restart once reconciled returns no deferred work.
		finishAgain, err := reopened.PrepareSchemaForDaemonContext(ctx)
		require.NoError(err)
		assert.Nil(finishAgain, "reconciled steady-state SQLite archive must return no deferred work")
		assert.True(reopened.FTSSearchReady())
	})

	t.Run("PrepareSchemaForDaemonContext rebuilds stale messages_fts when fts_rebuild_required is set", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()

		dbPath := filepath.Join(t.TempDir(), "capability-rebuild.db")
		seed := testutil.NewSQLiteTestStoreAt(t, dbPath)
		src, err := seed.GetOrCreateSource("gmail", "fts-rebuild@example.com")
		require.NoError(err)
		convID, err := seed.EnsureConversation(ctx, src.ID, "thread-fts-rebuild", "FTS Rebuild")
		require.NoError(err)
		msgID, err := seed.UpsertMessage(&store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "msg-fts-rebuild",
			MessageType:     "email",
			Subject:         sql.NullString{String: "Stale NonFTS Subject", Valid: true},
		})
		require.NoError(err)
		require.NoError(seed.UpsertMessageBody(msgID, sql.NullString{String: "ObsoleteNonFTSBodyNeedle", Valid: true}, sql.NullString{}))
		require.NoError(seed.IndexStoredMessageContext(ctx, msgID))

		// Confirm messages_fts actually holds the original body term before the
		// simulated non-FTS5 edit so missing-row backfill alone could not pass.
		beforeMatches, _, err := seed.SearchMessagesContext(ctx, "ObsoleteNonFTSBodyNeedle", 0, 10)
		require.NoError(err)
		require.Len(beforeMatches, 1, "precondition: messages_fts must index the original body before the non-FTS5 edit")

		// Simulate a non-FTS5 build editing message_bodies without updating
		// messages_fts and recording fts_rebuild_required = '1'.
		_, err = seed.DB().ExecContext(ctx, `
			UPDATE message_bodies SET body_text = 'CurrentAfterNonFTSBodyNeedle' WHERE message_id = ?;
			INSERT INTO archive_metadata (key, value) VALUES ('fts_rebuild_required', '1')
				ON CONFLICT (key) DO UPDATE SET value = excluded.value;
		`, msgID)
		require.NoError(err)
		require.NoError(seed.Close())

		reopened, err := store.OpenForTest(ctx, dbPath)
		require.NoError(err)
		defer func() { _ = reopened.Close() }()

		finish, err := reopened.PrepareSchemaForDaemonContext(ctx)
		require.NoError(err)
		require.NotNil(finish, "fts_rebuild_required must defer a full messages_fts rebuild")
		assert.True(reopened.FTS5Available())
		assert.False(reopened.FTSSearchReady(), "search must use fallback until stale messages_fts is rebuilt")

		// While the deferred rebuild is pending, fallback search must match the
		// current subject and must not return obsolete terms from stale messages_fts.
		subjectFallback, _, err := reopened.SearchMessagesContext(ctx, "Stale NonFTS Subject", 0, 10)
		require.NoError(err)
		assert.Len(subjectFallback, 1, "subject fallback search must work before deferred FTS rebuild completes")
		obsoleteBeforeRebuild, _, err := reopened.SearchMessagesContext(ctx, "ObsoleteNonFTSBodyNeedle", 0, 10)
		require.NoError(err)
		assert.Empty(obsoleteBeforeRebuild, "fallback search must not match obsolete body text from stale messages_fts")

		require.NoError(finish(ctx))
		assert.True(reopened.FTSSearchReady())

		currentMatches, _, err := reopened.SearchMessagesContext(ctx, "CurrentAfterNonFTSBodyNeedle", 0, 10)
		require.NoError(err)
		assert.Len(currentMatches, 1, "rebuilt messages_fts must match updated body text")

		obsoleteMatches, _, err := reopened.SearchMessagesContext(ctx, "ObsoleteNonFTSBodyNeedle", 0, 10)
		require.NoError(err)
		assert.Empty(obsoleteMatches, "rebuilt messages_fts must not retain obsolete body text")

		var markerCount int
		require.NoError(reopened.DB().QueryRowContext(ctx, `SELECT count(*) FROM archive_metadata WHERE key = 'fts_rebuild_required'`).Scan(&markerCount))
		assert.Zero(markerCount, "fts_rebuild_required marker must be cleared after rebuild")

		finishAgain, err := reopened.PrepareSchemaForDaemonContext(ctx)
		require.NoError(err)
		assert.Nil(finishAgain, "healthy steady-state restart after rebuild must return no deferred work")
	})
}

func TestPrepareSchemaForDaemonDefersActivityProjectionRequeue(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewTestStore(t)
	if s.IsPostgreSQL() {
		t.Skip("SQLite-specific activity trigger deferral test")
	}
	ctx := t.Context()

	src, err := s.GetOrCreateSource("gmail", "activity-defer@example.com")
	require.NoError(err)
	convID, err := s.EnsureConversation(ctx, src.ID, "thread-activity-defer", "Activity Defer")
	require.NoError(err)
	msgID, err := s.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "msg-activity-defer",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Draft message", Valid: true},
	})
	require.NoError(err)

	// Mark message as unsent with an existing activity_events row so the
	// activity_projection_triggers_v6 migration's requeue scan has a real row
	// to enqueue, then clear the queue and install a stale blanket trigger.
	_, err = s.DB().ExecContext(ctx, `
		UPDATE messages SET is_sent = 0 WHERE id = ?;
		INSERT INTO activity_events (
			message_id, ref_kind, source_id, conversation_id, channel,
			occurred_at, date_origin, date_precision, timezone, utc_offset_minutes,
			local_date, direction, owner_source_id, owner_address,
			projected_last_modified, projected_identity_revision, projected_account_identity_revision
		) VALUES (
			?, 'message', ?, ?, 'email',
			'2026-01-01 00:00:00', 'sent_at', 'timestamp', 'UTC', 0,
			'2026-01-01', 'outbound', ?, 'activity-defer@example.com',
			'2026-01-01 00:00:00', 0, 0
		);
		DELETE FROM activity_projection_queue;
		DROP TRIGGER IF EXISTS trg_activity_queue_messages_update;
		CREATE TRIGGER trg_activity_queue_messages_update
		AFTER UPDATE ON messages FOR EACH ROW
		BEGIN
			INSERT INTO activity_projection_queue (message_id, revision, queued_at)
			VALUES (NEW.id, 1, CURRENT_TIMESTAMP)
			ON CONFLICT(message_id) DO UPDATE SET revision = activity_projection_queue.revision + 1;
		END;
		DELETE FROM applied_migrations WHERE name = 'activity_projection_triggers_v6';
		UPDATE archive_metadata SET value = ? WHERE key = 'schema_version';
	`, msgID, msgID, src.ID, convID, src.ID, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)

	finish, err := s.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish)

	// Trigger DDL must already be repaired synchronously (scoped UPDATE OF),
	// while the activity_events JOIN messages requeue scan stays deferred.
	var triggerSQL string
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='trigger' AND name='trg_activity_queue_messages_update'`).Scan(&triggerSQL))
	assert.Contains(triggerSQL, "UPDATE OF", "activity trigger DDL must be installed synchronously")

	var queuedBefore int
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM activity_projection_queue WHERE message_id = ?`, msgID).Scan(&queuedBefore))
	assert.Zero(queuedBefore, "activity projection requeue scan must stay deferred until finish runs")

	appliedBefore, err := s.IsMigrationAppliedContext(ctx, "activity_projection_triggers_v6", 1)
	require.NoError(err)
	assert.False(appliedBefore)

	require.NoError(finish(ctx))

	var queuedAfter int
	require.NoError(s.DB().QueryRowContext(ctx, `SELECT count(*) FROM activity_projection_queue WHERE message_id = ?`, msgID).Scan(&queuedAfter))
	assert.Equal(1, queuedAfter, "finish must execute the deferred activity projection requeue scan")

	appliedAfter, err := s.IsMigrationAppliedContext(ctx, "activity_projection_triggers_v6", 1)
	require.NoError(err)
	assert.True(appliedAfter)
}
