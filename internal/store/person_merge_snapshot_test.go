package store

import (
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/personmerge"
)

func TestCapturePersonMergeSnapshotIncludesRootsBindingsAndReferencedRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "capture.db"))

	survivorParticipant, err := st.EnsureParticipant("survivor@example.com", "Survivor", "example.com")
	require.NoError(err)
	absorbedParticipant, err := st.EnsureParticipant("absorbed@example.com", "Absorbed", "example.com")
	require.NoError(err)
	survivor, created, err := st.CreatePersonFromParticipant(survivorParticipant)
	require.NoError(err)
	require.True(created)
	absorbed, created, err := st.CreatePersonFromParticipant(absorbedParticipant)
	require.NoError(err)
	require.True(created)

	_, err = st.AddPersonNameContext(t.Context(), survivor.ID, PersonNameInput{
		NameKind: PersonNameFormatted, Formatted: new("Survivor Name"),
		Envelope: ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(err)
	_, err = st.AddPersonNameContext(t.Context(), absorbed.ID, PersonNameInput{
		NameKind: PersonNameFormatted, Formatted: new("Absorbed Name"),
		Envelope: ValueEnvelopeInput{Source: ProvenanceVCardImport, SourceRef: new("card-2")},
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_uid_aliases
		(retired_uid, surviving_person_id, reason) VALUES (?, ?, ?)`), "retired-before-merge", survivor.ID, "test")
	require.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "snapshot@example.com")
	require.NoError(err)
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), IdentityMatchCandidateInput{
		LeftKind: IdentityMatchPerson, LeftID: survivor.ID,
		RightKind: IdentityMatchPerson, RightID: absorbed.ID,
		Basis: IdentityMatchDisplayName, State: IdentityMatchStateCandidate,
		Source: ProvenanceUser, SourceID: &source.ID,
	})
	require.NoError(err)
	evidence, err := st.AddIdentityMatchEvidenceContext(t.Context(), candidate.ID, IdentityMatchEvidenceInput{
		EvidenceKind: "shared_name", Source: ProvenanceUser, SourceID: &source.ID,
	})
	require.NoError(err)
	_, err = st.db.Exec(`INSERT INTO identity_match_candidate_redirects
		(retired_candidate_id, surviving_candidate_id, endpoints_collapsed)
		VALUES (?, ?, FALSE)`, candidate.ID+1000, candidate.ID)
	require.NoError(err)

	var snapshot personmerge.Snapshot
	require.NoError(st.withTxContext(t.Context(), func(tx *loggedTx) error {
		var captureErr error
		snapshot, captureErr = personmerge.Capture(
			t.Context(), tx, survivor.ID, absorbed.ID,
		)
		return captureErr
	}))

	require.Len(snapshot.Persons, 2)
	assert.Equal(survivor.ID, snapshot.Persons[0].ID)
	assert.Equal([]int64{survivorParticipant}, snapshot.Persons[0].ParticipantIDs)
	assert.Equal(absorbed.ID, snapshot.Persons[1].ID)
	assert.Equal([]int64{absorbedParticipant}, snapshot.Persons[1].ParticipantIDs)

	rowsByTable := make(map[string][]personmerge.Row)
	for _, row := range snapshot.Rows {
		rowsByTable[row.TableName] = append(rowsByTable[row.TableName], row)
	}
	assert.Len(rowsByTable["person_names"], 2)
	assert.Len(rowsByTable["person_uid_aliases"], 1)
	assert.Len(rowsByTable["identity_match_candidates"], 1)
	assert.Len(rowsByTable["identity_match_candidate_redirects"], 1)
	assert.Len(rowsByTable["identity_match_candidate_sources"], 1)
	require.Len(rowsByTable["identity_match_evidence"], 1)
	assert.Len(rowsByTable["identity_match_evidence_sources"], 1)
	assert.Equal(evidence.ID, rowsByTable["identity_match_evidence"][0].RowID)
	assert.Equal(personmerge.Survivor, rowsByTable["person_names"][0].OriginSide)
	assert.Equal(personmerge.Absorbed, rowsByTable["person_names"][1].OriginSide)
	assert.NotEmpty(rowsByTable["person_names"][0].RowKey,
		"numeric primary keys need a stable journal key")
	assert.NotEmpty(rowsByTable["person_uid_aliases"][0].RowKey,
		"text primary keys need a stable journal key")
	assert.NotEmpty(rowsByTable["identity_match_candidate_sources"][0].RowKey,
		"composite primary keys need a stable journal key")

	firstCompressed, firstHash, err := personmerge.Encode(snapshot)
	require.NoError(err)
	secondCompressed, secondHash, err := personmerge.Encode(snapshot)
	require.NoError(err)
	assert.Equal(firstHash, secondHash)
	assert.Equal(firstCompressed, secondCompressed)
}

func TestPersonMergeTableInventoryClassifiesEveryPersonReference(t *testing.T) {
	st := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "inventory.db"))
	assertPersonMergeTableInventory(t, st)
}

func TestPostgresPersonMergeTableInventoryClassifiesEveryPersonReference(t *testing.T) {
	skipUnlessPostgresInternal(t)
	assertPersonMergeTableInventory(t, newPGStoreInternal(t))
}

func assertPersonMergeTableInventory(t *testing.T, st *Store) {
	t.Helper()
	require := require.New(t)
	assert := assert.New(t)

	actual := make([]string, 0)
	query := `SELECT child.name, foreign_key."from"
		FROM sqlite_master child
		JOIN pragma_foreign_key_list(child.name) foreign_key
		WHERE child.type = 'table' AND child.name NOT LIKE 'sqlite_%'
		  AND foreign_key."table" = 'persons'
		ORDER BY child.name, foreign_key."from"`
	if st.IsPostgreSQL() {
		query = `SELECT child.relname, columns.attname
			FROM pg_catalog.pg_constraint constraints
			JOIN pg_catalog.pg_namespace namespace ON namespace.oid = constraints.connamespace
			JOIN pg_catalog.pg_class child ON child.oid = constraints.conrelid
			JOIN pg_catalog.pg_class target ON target.oid = constraints.confrelid
			CROSS JOIN LATERAL unnest(constraints.conkey) AS key(attnum)
			JOIN pg_catalog.pg_attribute columns
			  ON columns.attrelid = child.oid AND columns.attnum = key.attnum
			WHERE constraints.contype = 'f'
			  AND namespace.nspname = current_schema()
			  AND target.relnamespace = namespace.oid
			  AND target.relname = 'persons'
			ORDER BY child.relname, columns.attname`
	}
	rows, err := st.db.Query(query)
	require.NoError(err)
	for rows.Next() {
		var table, column string
		require.NoError(rows.Scan(&table, &column))
		actual = append(actual, table+"."+column)
	}
	require.NoError(rows.Err())
	require.NoError(rows.Close())
	sort.Strings(actual)

	classified := make([]string, 0)
	for table := range personmerge.Tables() {
		spec, _ := personmerge.Lookup(table)
		assert.Equal(table, spec.TableName)
		assert.NotEmpty(spec.KeyColumn, "key column for %s", table)
		for _, reference := range spec.PersonReferences {
			if reference.Kind == personmerge.Direct {
				classified = append(classified, table+"."+reference.IDColumn)
			}
		}
	}
	sort.Strings(classified)
	assert.Equal(actual, classified,
		"every live foreign key to persons must have an explicit merge policy")

	for _, want := range []struct {
		table, idColumn, kindColumn, kindValue string
	}{
		{table: "person_attribute_values", idColumn: "value_record_id", kindColumn: "value_record_type", kindValue: "person"},
		{table: "organization_attribute_values", idColumn: "value_record_id", kindColumn: "value_record_type", kindValue: "person"},
		{table: "identity_match_candidates", idColumn: "left_id", kindColumn: "left_kind", kindValue: "person"},
		{table: "identity_match_candidates", idColumn: "right_id", kindColumn: "right_kind", kindValue: "person"},
	} {
		spec, ok := personmerge.Lookup(want.table)
		require.True(ok, "polymorphic person table %s is classified", want.table)
		assert.Contains(spec.PersonReferences, personmerge.Reference{
			Kind: personmerge.Polymorphic, IDColumn: want.idColumn,
			KindColumn: want.kindColumn, KindValue: want.kindValue,
		}, "polymorphic reference %s.%s", want.table, want.idColumn)
	}
}
