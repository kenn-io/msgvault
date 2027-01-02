package store_test

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonEnrichmentSchemaSQLiteForeignKeysAndIndexes(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)

	columns := pragmaTextColumn(t, st.DB(), `PRAGMA table_info(person_enrichment_suppressions)`, 1)
	assert.ElementsMatch([]string{
		"id", "provider_namespace", "identifier_class", "normalization_version",
		"key_id", "digest", "reason", "actor", "created_at",
	}, columns)
	assert.NotContains(columns, "person_id")
	assert.NotContains(columns, "raw_value")
	assert.NotContains(columns, "normalized_value")
	assert.NotContains(columns, "credential")

	suppressionFKs := pragmaTextColumn(
		t, st.DB(), `PRAGMA foreign_key_list(person_enrichment_suppressions)`, 2)
	assert.Empty(suppressionFKs, "suppressions must survive person deletion")

	indexes := pragmaIndexes(t, st.DB(), "person_enrichment_suppressions")
	wantUniqueColumns := []string{
		"provider_namespace", "identifier_class", "normalization_version", "key_id", "digest",
	}
	foundUniqueTuple := false
	for name, index := range indexes {
		if index.unique && slices.Equal(
			wantUniqueColumns, pragmaIndexColumns(t, st.DB(), name)) {
			foundUniqueTuple = true
		}
	}
	assert.True(foundUniqueTuple, "suppression exact tuple needs a unique index")
}

func TestPersonEnrichmentSchemaWorkAttemptPointerAndIndexes(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite PRAGMA shape is covered here; portable behavior runs on both backends")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)

	workColumns := pragmaTextColumn(t, st.DB(), `PRAGMA table_info(person_enrichment_work)`, 1)
	assert.Contains(workColumns, "active_attempt_id")
	assert.Contains(workColumns, "run_id")
	assert.Contains(workColumns, "has_fresh_trigger")
	attemptColumns := pragmaTextColumn(t, st.DB(), `PRAGMA table_info(person_enrichment_attempts)`, 1)
	assert.Contains(attemptColumns, "run_id")
	assert.Contains(attemptColumns, "provider_job_id")
	assert.Contains(attemptColumns, "program_fingerprint")
	assert.Contains(attemptColumns, "targets_json")
	assert.Contains(attemptColumns, "provider_started_at")
	assert.Contains(attemptColumns, "dispatch_authorized_at")

	workIndexes := pragmaIndexes(t, st.DB(), "person_enrichment_work")
	foundUniquePointer := false
	for name, index := range workIndexes {
		if index.unique && slices.Equal([]string{"active_attempt_id"}, pragmaIndexColumns(t, st.DB(), name)) {
			foundUniquePointer = true
		}
	}
	assert.True(foundUniquePointer, "active attempt pointer must be unique and nullable")

	attemptIndexes := pragmaIndexes(t, st.DB(), "person_enrichment_attempts")
	job, ok := attemptIndexes["person_enrichment_attempts_provider_job"]
	require.True(ok)
	assert.True(job.unique)
	assert.True(job.partial)
}

func TestPersonEnrichmentSchemaManualRunTargetBinding(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite PRAGMA shape is covered here; portable behavior runs on both backends")
	st := testutil.NewSQLiteTestStore(t)
	columns := pragmaTextColumn(t, st.DB(),
		`PRAGMA table_info(person_enrichment_manual_run_targets)`, 1)
	assert.ElementsMatch(t, []string{
		"run_id", "person_id", "profile_fingerprint", "created_at",
	}, columns)
	assert.ElementsMatch(t, []string{
		"person_enrichment_runs", "person_enrichment_profiles",
	}, pragmaTextColumn(t, st.DB(),
		`PRAGMA foreign_key_list(person_enrichment_manual_run_targets)`, 2))
}

func TestPersonEnrichmentAttemptDispatchAuthorizationLegacyMigrationParity(t *testing.T) {
	for name, migrations := range map[string][]store.ColumnMigration{
		"sqlite":   (&store.SQLiteDialect{}).LegacyColumnMigrations(),
		"postgres": (&store.PostgreSQLDialect{}).LegacyColumnMigrations(),
	} {
		t.Run(name, func(t *testing.T) {
			matches := 0
			for _, migration := range migrations {
				if migration.Desc == "person_enrichment_attempts.dispatch_authorized_at" {
					matches++
					assert.Contains(t, migration.SQL, "ADD COLUMN")
					assert.Contains(t, migration.SQL, "dispatch_authorized_at")
				}
			}
			assert.Equal(t, 1, matches)
		})
	}
}

func TestInitSchemaAddsDurableAttemptTargetsToLegacySchema(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	drop := `ALTER TABLE person_enrichment_attempts DROP COLUMN targets_json`
	if st.IsPostgreSQL() {
		drop += ` CASCADE`
	}
	_, err := st.DB().ExecContext(t.Context(), drop)
	requirements.NoError(err)

	requirements.NoError(st.InitSchema())
	var columnCount int
	query := `SELECT COUNT(*) FROM pragma_table_info('person_enrichment_attempts') WHERE name = 'targets_json'`
	if st.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM information_schema.columns
		         WHERE table_schema = current_schema()
		           AND table_name = 'person_enrichment_attempts' AND column_name = 'targets_json'`
	}
	requirements.NoError(st.DB().QueryRowContext(t.Context(), query).Scan(&columnCount))
	assert.Equal(t, 1, columnCount)
}

func TestInitSchemaAddsProviderStartedAtToLegacySchema(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	drop := `ALTER TABLE person_enrichment_attempts DROP COLUMN provider_started_at`
	if st.IsPostgreSQL() {
		drop += ` CASCADE`
	}
	_, err := st.DB().ExecContext(t.Context(), drop)
	requirements.NoError(err)

	requirements.NoError(st.InitSchema())
	var columnCount int
	query := `SELECT COUNT(*) FROM pragma_table_info('person_enrichment_attempts') WHERE name = 'provider_started_at'`
	if st.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM information_schema.columns
		         WHERE table_schema = current_schema()
		           AND table_name = 'person_enrichment_attempts' AND column_name = 'provider_started_at'`
	}
	requirements.NoError(st.DB().QueryRowContext(t.Context(), query).Scan(&columnCount))
	assert.Equal(t, 1, columnCount)
}

func TestInitSchemaAddsFreshTriggerMarkerToLegacySchema(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	drop := `ALTER TABLE person_enrichment_work DROP COLUMN has_fresh_trigger`
	if st.IsPostgreSQL() {
		drop += ` CASCADE`
	}
	_, err := st.DB().ExecContext(t.Context(), drop)
	require.NoError(err)

	require.NoError(st.InitSchema())
	var columnCount int
	query := `SELECT COUNT(*) FROM pragma_table_info('person_enrichment_work') WHERE name = 'has_fresh_trigger'`
	if st.IsPostgreSQL() {
		query = `SELECT COUNT(*) FROM information_schema.columns
		         WHERE table_schema = current_schema()
		           AND table_name = 'person_enrichment_work' AND column_name = 'has_fresh_trigger'`
	}
	require.NoError(st.DB().QueryRowContext(t.Context(), query).Scan(&columnCount))
	assert.Equal(1, columnCount)
}

func TestPersonEnrichmentSchemaResultMetadataPrivacyIdentityAndCitationIndexes(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite PRAGMA shape is covered here; portable behavior runs on both backends")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)

	identifierColumns := pragmaTextColumn(t, st.DB(),
		`PRAGMA table_info(person_enrichment_attempt_identifiers)`, 1)
	assert.ElementsMatch([]string{
		"attempt_id", "provider_namespace", "identifier_class",
		"normalization_version", "key_id", "digest",
	}, identifierColumns)
	for _, forbidden := range []string{"person_id", "raw_value", "normalized_value", "credential", "key"} {
		assert.NotContains(identifierColumns, forbidden)
	}
	assert.Equal([]string{"person_enrichment_attempts"}, pragmaTextColumn(t, st.DB(),
		`PRAGMA foreign_key_list(person_enrichment_attempt_identifiers)`, 2))

	identityColumns := pragmaTextColumn(t, st.DB(),
		`PRAGMA table_info(person_enrichment_provider_identities)`, 1)
	assert.ElementsMatch([]string{
		"person_id", "provider_namespace", "provider_person_id", "confidence", "verified_at",
	}, identityColumns)
	indexes := pragmaIndexes(t, st.DB(), "person_enrichment_provider_identities")
	identityIndex, ok := indexes["person_enrichment_provider_identity_unique"]
	require.True(ok)
	assert.True(identityIndex.unique)
	assert.Equal([]string{"provider_namespace", "provider_person_id"}, pragmaIndexColumns(
		t, st.DB(), "person_enrichment_provider_identity_unique"))

	citationColumns := pragmaTextColumn(t, st.DB(), `PRAGMA table_info(person_enrichment_citations)`, 1)
	assert.ElementsMatch([]string{
		"id", "person_id", "citation_key", "canonical_url", "title", "publisher",
		"excerpt", "published_at", "retrieved_at", "created_at",
	}, citationColumns)
	assert.Equal([]string{"persons"}, pragmaTextColumn(t, st.DB(),
		`PRAGMA foreign_key_list(person_enrichment_citations)`, 2))
	assert.ElementsMatch([]string{"person_enrichment_citations", "person_enrichment_attempts"},
		pragmaTextColumn(t, st.DB(), `PRAGMA foreign_key_list(person_enrichment_attempt_citations)`, 2))
	assert.Equal([]string{"person_enrichment_attempts"}, pragmaTextColumn(t, st.DB(),
		`PRAGMA foreign_key_list(person_enrichment_attempt_sources)`, 2))
}

type sqliteIndexShape struct {
	unique  bool
	partial bool
}

func pragmaIndexes(t *testing.T, db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, table string) map[string]sqliteIndexShape {
	t.Helper()
	rows, err := db.Query(`PRAGMA index_list(` + table + `)`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	result := make(map[string]sqliteIndexShape)
	for rows.Next() {
		var sequence, unique, partial int
		var name, origin string
		require.NoError(t, rows.Scan(&sequence, &name, &unique, &origin, &partial))
		result[name] = sqliteIndexShape{unique: unique == 1, partial: partial == 1}
		_ = sequence
		_ = origin
	}
	require.NoError(t, rows.Err())
	return result
}

func pragmaIndexColumns(t *testing.T, db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, index string) []string {
	t.Helper()
	return pragmaTextColumn(t, db, `PRAGMA index_info(`+index+`)`, 2)
}

func pragmaTextColumn(t *testing.T, db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, query string, target int) []string {
	t.Helper()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	columnTypes, err := rows.ColumnTypes()
	require.NoError(t, err)
	values := make([]string, 0)
	for rows.Next() {
		dest := make([]any, len(columnTypes))
		holders := make([]any, len(columnTypes))
		for i := range dest {
			dest[i] = &holders[i]
		}
		require.NoError(t, rows.Scan(dest...))
		value, ok := holders[target].(string)
		if !ok {
			if bytes, bytesOK := holders[target].([]byte); bytesOK {
				value, ok = string(bytes), true
			}
		}
		require.True(t, ok)
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	return values
}
