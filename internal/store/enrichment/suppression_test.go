package enrichment_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func enrichmentSuppressionInput() ledger.SuppressionInput {
	return ledger.SuppressionInput{
		ProviderNamespace:    "exa:" + string(bytes.Repeat([]byte{'a'}, sha256.Size*2)),
		IdentifierClass:      personenrichment.SuppressionEmail,
		NormalizationVersion: personenrichment.EmailNormalizationV1,
		KeyID:                string(bytes.Repeat([]byte{'b'}, sha256.Size*2)),
		Digest:               bytes.Repeat([]byte{0x42}, sha256.Size),
		Reason:               ledger.SuppressionDeletion,
		Actor:                "privacy-admin",
	}
}

func suppressionLookup(input ledger.SuppressionInput) personenrichment.SuppressionLookup {
	return personenrichment.SuppressionLookup{
		ProviderNamespace:    input.ProviderNamespace,
		IdentifierClass:      input.IdentifierClass,
		NormalizationVersion: input.NormalizationVersion,
		KeyID:                input.KeyID,
		Digest:               append([]byte(nil), input.Digest...),
	}
}

func TestPersonEnrichmentSuppressionSurvivesProductionPersonDeletion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	participantID, err := st.EnsureParticipantContext(
		t.Context(), "person@example.com", "Test Person", "example.com")
	require.NoError(err)
	person, created, err := st.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	assert.True(created)

	input := enrichmentSuppressionInput()
	repo := enrichment.New(st)
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}))
	require.NoError(st.DeletePersonContext(t.Context(), person.ID, person.Revision))

	found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), suppressionLookup(input))
	require.NoError(err)
	assert.True(found)

	var people, suppressions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM persons WHERE id = ?`), person.ID).Scan(&people))
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_suppressions`).Scan(&suppressions))
	assert.Zero(people)
	assert.Equal(1, suppressions)
}

func TestPersonEnrichmentSuppressionRejectsStalePersonSnapshot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, person := storetest.TrackingPerson(t)
	input := enrichmentSuppressionInput()

	name := "Changed Person"
	_, err := st.AddPersonNameContext(t.Context(), person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: &name, OriginalValue: name,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	repo := enrichment.New(st)
	err = repo.InsertPersonEnrichmentSuppressionsForPersonRevisionContext(
		t.Context(), person.ID, person.Revision, input.KeyID,
		[]ledger.SuppressionInput{input})
	require.ErrorIs(err, store.ErrPersonRevisionConflict)

	found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), suppressionLookup(input))
	require.NoError(err)
	assert.False(found)
}

func TestPersonEnrichmentSuppressionIsProviderScopedAndMetadataImmutable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	input := enrichmentSuppressionInput()

	repo := enrichment.New(st)
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}))
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}))

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_suppressions`).Scan(&count))
	assert.Equal(1, count, "the exact unique tuple must be idempotent")

	differentProvider := suppressionLookup(input)
	differentProvider.ProviderNamespace = "sixtyfour:" + string(bytes.Repeat([]byte{'a'}, sha256.Size*2))
	found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), differentProvider)
	require.NoError(err)
	assert.False(found)

	otherNamespace := input
	otherNamespace.ProviderNamespace = differentProvider.ProviderNamespace
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		t.Context(), otherNamespace.KeyID, []ledger.SuppressionInput{otherNamespace}))
	found, err = repo.HasPersonEnrichmentSuppressionContext(t.Context(), differentProvider)
	require.NoError(err)
	assert.True(found)

	// A later request for the same tuple keeps the first request's audit data.
	repeated := input
	repeated.Reason, repeated.Actor = ledger.SuppressionOptOut, "other-admin"
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		t.Context(), input.KeyID, []ledger.SuppressionInput{repeated}))
	rows, err := repo.ListPersonEnrichmentSuppressionsContext(t.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{ProviderNamespace: input.ProviderNamespace, Limit: 10})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(input.Reason, rows[0].Reason)
	assert.Equal(input.Actor, rows[0].Actor)
}

func TestPersonEnrichmentSuppressionListRedactsAndBoundsPages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	input := enrichmentSuppressionInput()
	repo := enrichment.New(st)
	require.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), input.KeyID, []ledger.SuppressionInput{input}))

	rows, err := repo.ListPersonEnrichmentSuppressionsContext(t.Context(), enrichment.PersonEnrichmentSuppressionFilter{
		ProviderNamespace: input.ProviderNamespace,
		IdentifierClass:   input.IdentifierClass,
		KeyID:             input.KeyID,
		Limit:             1,
	})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(input.ProviderNamespace, rows[0].ProviderNamespace)
	assert.Equal(input.IdentifierClass, rows[0].IdentifierClass)
	assert.Equal(input.NormalizationVersion, rows[0].NormalizationVersion)
	assert.Equal(input.KeyID, rows[0].KeyID)
	assert.Equal(hex.EncodeToString(input.Digest[:6]), rows[0].DigestPrefix)
	assert.Equal(input.Reason, rows[0].Reason)
	assert.Equal(input.Actor, rows[0].Actor)
	assert.False(rows[0].CreatedAt.IsZero())

	encoded, err := json.Marshal(rows[0])
	require.NoError(err)
	assert.NotContains(string(encoded), hex.EncodeToString(input.Digest))
	assert.NotContains(string(encoded), "person@example.com")

	for _, limit := range []int{0, 201, -1} {
		_, err = repo.ListPersonEnrichmentSuppressionsContext(
			t.Context(), enrichment.PersonEnrichmentSuppressionFilter{Limit: limit})
		require.ErrorContains(err, "limit")
	}
	for _, limit := range []int{1, 200} {
		_, err = repo.ListPersonEnrichmentSuppressionsContext(
			t.Context(), enrichment.PersonEnrichmentSuppressionFilter{Limit: limit})
		require.NoError(err)
	}
}

func TestPersonEnrichmentSuppressionRejectsUnsafeInputs(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	valid := enrichmentSuppressionInput()

	for name, mutate := range map[string]func(*ledger.SuppressionInput){
		"namespace": func(input *ledger.SuppressionInput) { input.ProviderNamespace = "" },
		"class": func(input *ledger.SuppressionInput) {
			input.IdentifierClass = personenrichment.SuppressionIdentifierClass("name")
		},
		"normalization": func(input *ledger.SuppressionInput) { input.NormalizationVersion = "" },
		"key ID":        func(input *ledger.SuppressionInput) { input.KeyID = "secret-key" },
		"digest":        func(input *ledger.SuppressionInput) { input.Digest = []byte{0x42} },
		"reason":        func(input *ledger.SuppressionInput) { input.Reason = "unknown" },
		"actor":         func(input *ledger.SuppressionInput) { input.Actor = " " },
	} {
		t.Run(name, func(t *testing.T) {
			input := valid
			mutate(&input)
			err := enrichment.New(st).InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
				t.Context(), input.KeyID, []ledger.SuppressionInput{input})
			require.Error(err)
		})
	}
}

var _ personenrichment.SuppressionChecker = (*enrichment.Store)(nil)

func TestPersonEnrichmentSuppressionKeyIDsIncludeAttemptIdentifierKeys(t *testing.T) {
	requirements := require.New(t)
	f := newEnrichmentWorkFixture(t)
	run := f.startRun(t, "gate-union-key-state")
	f.enqueue(t)
	lease := f.claim(t, run.ID, "gate-union-worker")
	hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{0x33}, 32))
	requirements.NoError(err)
	digest := hasher.Digest(f.profile.ProviderNamespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "gate-union@example.test")
	start := testAttemptStart(&f, run.ID, "e")
	start.CheckedIdentifiers = []personenrichment.SuppressionDigest{digest}
	_, _, err = f.repo.BeginAttempt(t.Context(), lease.Token, start)
	requirements.NoError(err)

	// No suppression rows exist; the durable attempt identifiers under the
	// disclosed key are the whole durable key state and must be visible to
	// the pre-egress fail-closed check.
	keyIDs, err := f.repo.ListPersonEnrichmentSuppressionKeyIDsContext(t.Context())
	requirements.NoError(err)
	keyID, err := hasher.KeyID()
	requirements.NoError(err)
	assert.Equal(t, []string{keyID}, keyIDs)
}

func TestPersonEnrichmentGlobalOptOutArchiveUpgrade(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	ctx := t.Context()
	f := storetest.New(t)
	repo := enrichment.New(f.Store)

	// Seed a pre-upgrade provider-scoped suppression row and roll the schema
	// version marker back to the preceding version to simulate an existing archive.
	legacy := enrichmentSuppressionInput()
	requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		ctx, legacy.KeyID, []ledger.SuppressionInput{legacy}))
	_, err := f.Store.DB().ExecContext(ctx,
		f.Store.Rebind(`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`),
		strconv.Itoa(store.SchemaVersion-1))
	requirements.NoError(err)

	requirements.Error(f.Store.ValidateSchemaContext(ctx),
		"read-only validation must reject a pre-upgrade archive")
	requirements.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	requirements.NoError(f.Store.ValidateSchemaContext(ctx))
	version, err := f.Store.SchemaVersionContext(ctx)
	requirements.NoError(err)
	checks.Equal(store.SchemaVersion, version)

	// Pre-upgrade provider-scoped suppression survives the upgrade.
	foundLegacy, err := repo.HasPersonEnrichmentSuppressionContext(ctx, suppressionLookup(legacy))
	requirements.NoError(err)
	checks.True(foundLegacy)

	// Upgraded archive stores cross-provider ("all") opt-outs and rejects future versions.
	global := legacy
	global.ProviderNamespace = personenrichment.GlobalSuppressionNamespace
	global.Reason = ledger.SuppressionOptOut
	global.Digest = bytes.Repeat([]byte{0x43}, sha256.Size)
	requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		ctx, global.KeyID, []ledger.SuppressionInput{global}))

	foundGlobal, err := repo.HasPersonEnrichmentSuppressionContext(ctx, suppressionLookup(global))
	requirements.NoError(err)
	checks.True(foundGlobal)

	// Re-running InitSchemaUnlessCurrentContext is idempotent.
	requirements.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	requirements.NoError(f.Store.ValidateSchemaContext(ctx))
}

func TestPersonEnrichmentGlobalSuppressionRefusedBeforeSchema93(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	ctx := t.Context()
	f := storetest.New(t)
	repo := enrichment.New(f.Store)

	participantID, err := f.Store.EnsureParticipantContext(
		ctx, "preupgrade@example.com", "Pre Upgrade", "example.com")
	requirements.NoError(err)
	person, created, err := f.Store.CreatePersonFromParticipantContext(ctx, participantID)
	requirements.NoError(err)
	checks.True(created)
	_, err = f.Store.DB().ExecContext(ctx,
		f.Store.Rebind(`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`),
		strconv.Itoa(store.SchemaVersion-1))
	requirements.NoError(err)

	global := enrichmentSuppressionInput()
	global.ProviderNamespace = personenrichment.GlobalSuppressionNamespace
	global.Reason = ledger.SuppressionDeletion
	global.Digest = bytes.Repeat([]byte{0x44}, sha256.Size)

	err = f.Store.DeletePersonWithEnrichmentSuppressionsContext(ctx, store.DeletePersonEnrichmentInput{
		PersonID: person.ID, ExpectedRevision: person.Revision,
		Actor: "api", Reason: ledger.SuppressionDeletion,
		ConfiguredKeyID: global.KeyID, CurrentIdentifiers: []ledger.SuppressionInput{global},
	})
	requirements.ErrorContains(err, "schema version 93")

	// The failed deletion must roll back completely without deleting the person
	// or writing a global suppression row that an older build would ignore.
	stillThere, err := f.Store.GetPersonContext(ctx, person.ID)
	requirements.NoError(err)
	checks.Equal(person.ID, stillThere.ID)
	found, err := repo.HasPersonEnrichmentSuppressionContext(ctx, suppressionLookup(global))
	requirements.NoError(err)
	checks.False(found)

	// Once schema 93 is committed, the same deletion succeeds and persists the
	// global suppression row.
	requirements.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	requirements.NoError(f.Store.DeletePersonWithEnrichmentSuppressionsContext(ctx, store.DeletePersonEnrichmentInput{
		PersonID: person.ID, ExpectedRevision: person.Revision,
		Actor: "api", Reason: ledger.SuppressionDeletion,
		ConfiguredKeyID: global.KeyID, CurrentIdentifiers: []ledger.SuppressionInput{global},
	}))
	found, err = repo.HasPersonEnrichmentSuppressionContext(ctx, suppressionLookup(global))
	requirements.NoError(err)
	checks.True(found)
}
