package store_test

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestInvalidatePersonInferenceCheckRemovesExactCheck(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	profile := inferenceTestProfile(t)
	_, err := st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
		ModelVersion: profile.Model,
	}))
	changed, err := st.InvalidatePersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.True(changed)
	verified, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(verified)
	changed, err = st.InvalidatePersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(changed)
}

func TestPersonInferenceCheckRevisionAcrossStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test-check-revision.db")
	first, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, first.Close()) })
	require.NoError(t, first.InitSchema())
	second, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, second.Close()) })
	profile := inferenceTestProfile(t)
	_, err = first.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	revision, err := first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	_, err = second.InvalidatePersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	check := store.PersonInferenceCheck{ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model, Revision: &revision}
	require.ErrorIs(t, first.RecordPersonInferenceCheck(t.Context(), check), store.ErrPersonInferenceCheckSuperseded)
	valid, err := first.HasSuccessfulPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, valid)
	revision, err = first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	require.NoError(t, first.RecordPersonInferenceCheck(t.Context(), check))
}

func TestPersonInferenceCheckRevisionAfterInvalidation(t *testing.T) {
	st := testutil.NewTestStore(t)
	profile := inferenceTestProfile(t)
	_, err := st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	revision, err := st.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	_, err = st.InvalidatePersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	check := store.PersonInferenceCheck{ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model, Revision: &revision}
	require.ErrorIs(t, st.RecordPersonInferenceCheck(t.Context(), check), store.ErrPersonInferenceCheckSuperseded)
	revision, err = st.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), check))
}

func TestPersonInferenceCheckRevisionSchemaUpgrade(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), "DROP TABLE person_inference_check_revisions")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'"), "71")
	require.NoError(t, err)
	require.NoError(t, st.InitSchema())
	profile := inferenceTestProfile(t)
	revision, err := st.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	assert.Zero(t, revision)
	require.NoError(t, st.InitSchema())
}

func TestPersonInferenceCheckRevisionAcrossPostgresStores(t *testing.T) {
	raw := os.Getenv("MSGVAULT_TEST_DB")
	if !store.IsPostgresURL(raw) {
		t.Skip("PostgreSQL only")
	}
	first := testutil.NewTestStore(t)
	var database, schema string
	require.NoError(t, first.DB().QueryRowContext(t.Context(), "SELECT current_database(), current_schema()").Scan(&database, &schema))
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	parsed.Path = "/" + database
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	second, err := store.Open(parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, second.Close()) })
	profile := inferenceTestProfile(t)
	_, err = first.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	revision, err := first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	_, err = second.InvalidatePersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	err = first.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model, Revision: &revision})
	require.ErrorIs(t, err, store.ErrPersonInferenceCheckSuperseded)
}

func TestSharedConsentWithdrawalAcrossStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test-shared-consent.db")
	first, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, first.Close()) })
	require.NoError(t, first.InitSchema())
	second, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, second.Close()) })
	profile := inferenceTestProfile(t)
	_, err = first.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	revision, err := first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	check := store.PersonInferenceCheck{ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model, Revision: &revision}
	require.NoError(t, first.RecordPersonInferenceCheck(t.Context(), check))
	require.NoError(t, second.WithdrawSharedPersonInferenceOffer(t.Context(), profile.Fingerprint))
	_, _, err = first.GrantCheckedPersonInferenceConsent(t.Context(), profile.Fingerprint, "web", revision)
	require.ErrorIs(t, err, store.ErrPersonInferenceCheckSuperseded)
	active, err := first.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	revision, err = first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	require.NoError(t, first.RecordPersonInferenceCheck(t.Context(), check))
	_, _, err = first.GrantCheckedPersonInferenceConsent(t.Context(), profile.Fingerprint, "web", revision)
	require.NoError(t, err)
	require.NoError(t, second.WithdrawSharedPersonInferenceOffer(t.Context(), profile.Fingerprint))
	active, err = first.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
}

func TestSharedConsentWithdrawalAcrossPostgresStores(t *testing.T) {
	raw := os.Getenv("MSGVAULT_TEST_DB")
	if !store.IsPostgresURL(raw) {
		t.Skip("PostgreSQL only")
	}
	first := testutil.NewTestStore(t)
	var database, schema string
	require.NoError(t, first.DB().QueryRowContext(t.Context(), "SELECT current_database(), current_schema()").Scan(&database, &schema))
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	parsed.Path = "/" + database
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	second, err := store.Open(parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, second.Close()) })
	profile := inferenceTestProfile(t)
	_, err = first.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(t, err)
	revision, err := first.PersonInferenceCheckRevision(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	require.NoError(t, first.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: profile.Model, Revision: &revision}))
	require.NoError(t, second.WithdrawSharedPersonInferenceOffer(t.Context(), profile.Fingerprint))
	_, _, err = first.GrantCheckedPersonInferenceConsent(t.Context(), profile.Fingerprint, "web", revision)
	require.ErrorIs(t, err, store.ErrPersonInferenceCheckSuperseded)
	active, err := first.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
}
