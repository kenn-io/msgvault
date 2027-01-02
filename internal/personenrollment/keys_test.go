package personenrollment

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func enrolledKey(t *testing.T) (*config.Config, *store.Store, Selection, string) {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	require.NoError(t, cfg.Save())
	st := testutil.NewTestStore(t)
	service := NewService(cfg, st, "web")
	before, err := config.ReadConfigFile(cfg.ConfigFilePath())
	require.NoError(t, err)
	provider := leftoverKeyTestProvider(t)
	created, err := service.CreateProfile(before.ETag, "remote", provider)
	require.NoError(t, err)
	grantLeftoverKeyTestAuthority(t, st, cfg.ConfigFilePath(), "remote")
	keys := peoplesweep.NewStoredCredentials(cfg.TokensDir())
	saveTestCredential(t, keys, leftoverKeyTestEndpoint, "original")
	revision, _, err := keys.Revision("remote", leftoverKeyTestEndpoint)
	require.NoError(t, err)

	return cfg, st, created, revision
}

func TestServiceReplaceKeyRevisionConflicts(t *testing.T) {
	ctx := t.Context()
	cfg, st, created, revision := enrolledKey(t)
	service := NewService(cfg, st, "web")
	keys := peoplesweep.NewStoredCredentials(cfg.TokensDir())
	fp := created.Fingerprint
	_, _, err := st.GrantPersonCommitmentConsent(ctx, fp, "test")
	require.NoError(t, err)

	// A stale request must not even consume the secret.
	read := false
	err = service.ReplaceKey(ctx, "remote", "stale", func() (string, error) {
		read = true
		return "unused", nil
	})
	require.ErrorIs(t, err, peoplesweep.ErrCredentialRevisionConflict)
	assert.False(t, read)
	err = service.ReplaceKey(ctx, "remote", revision, func() (string, error) { return "", nil })
	require.ErrorIs(t, err, ErrEmptyKey)
	active, err := st.HasActivePersonInferenceConsent(ctx, fp)
	require.NoError(t, err)
	assert.True(t, active)
	checked, err := st.HasSuccessfulPersonInferenceCheck(ctx, fp)
	require.NoError(t, err)
	assert.True(t, checked)

	// A competing writer wins after preflight. Its key cannot inherit the
	// old grant or check, even though our own conditional write failed.
	err = service.ReplaceKey(ctx, "remote", revision, func() (string, error) {
		saveTestCredential(t, keys, leftoverKeyTestEndpoint, "concurrent")
		return "replacement", nil
	})
	require.ErrorIs(t, err, peoplesweep.ErrCredentialRevisionConflict)
	value, err := keys.Load("remote", leftoverKeyTestEndpoint)
	require.NoError(t, err)
	assert.Equal(t, "concurrent", value)
	status, err := st.GetPersonInferenceConsentStatus(ctx, fp)
	require.NoError(t, err)
	assert.False(t, status.Active)
	require.NotNil(t, status.LastRevoked)
	require.NotNil(t, status.LastRevoked.RevokedBy)
	assert.Equal(t, "web", *status.LastRevoked.RevokedBy)
	checked, err = st.HasSuccessfulPersonInferenceCheck(ctx, fp)
	require.NoError(t, err)
	assert.False(t, checked)
	active, err = st.HasActivePersonCommitmentConsent(ctx, fp)
	require.NoError(t, err)
	assert.False(t, active, "a new key must not inherit consent to read promises")
}

type failedCheckDeletion struct{ *store.Store }

func (failedCheckDeletion) InvalidatePersonInferenceCheck(context.Context, string) (bool, error) {
	return false, errors.New("check deletion failed")
}

func TestServiceDeleteKeyRetriesAfterFailedInvalidation(t *testing.T) {
	ctx := t.Context()
	cfg, st, created, revision := enrolledKey(t)
	service := NewService(cfg, st, "web")
	keys := peoplesweep.NewStoredCredentials(cfg.TokensDir())

	failing := NewService(cfg, failedCheckDeletion{st}, "web")
	require.ErrorIs(t, failing.DeleteKey(ctx, "remote", revision), ErrRevocation)
	value, err := keys.Load("remote", leftoverKeyTestEndpoint)
	require.NoError(t, err)
	assert.Equal(t, "original", value)
	_, err = service.SelectProfile(ctx, created.ETag, "remote")
	require.ErrorIs(t, err, ErrConsentRequired)

	// The first attempt already revoked consent. A retry must still
	// invalidate the check before clearing the key.
	require.NoError(t, service.DeleteKey(ctx, "remote", revision))
	_, err = service.SelectProfile(ctx, created.ETag, "remote")
	require.ErrorIs(t, err, ErrCheckRequired)
	_, err = keys.Load("remote", leftoverKeyTestEndpoint)
	require.ErrorIs(t, err, peoplesweep.ErrCredentialNotFound)
	status, err := st.GetPersonInferenceConsentStatus(ctx, created.Fingerprint)
	require.NoError(t, err)
	require.NotNil(t, status.LastRevoked)
	require.NotNil(t, status.LastRevoked.RevokedBy)
	assert.Equal(t, "web", *status.LastRevoked.RevokedBy)
}

func TestServiceDisableKeepsCheckUntilKeyChanges(t *testing.T) {
	ctx := t.Context()
	cfg, st, created, revision := enrolledKey(t)
	service := NewService(cfg, st, "web")
	selected, err := service.SelectProfile(ctx, created.ETag, "remote")
	require.NoError(t, err)
	disabled, err := service.Disable(ctx, selected.ETag)
	require.NoError(t, err)

	// Disabling revokes consent alone. A new credential must also discard
	// the successful check, even though the grant is already gone.
	_, err = service.SelectProfile(ctx, disabled.ETag, "remote")
	require.ErrorIs(t, err, ErrConsentRequired)
	require.NoError(t, service.ReplaceKey(ctx, "remote", revision, func() (string, error) {
		return "replacement", nil
	}))
	_, err = service.SelectProfile(ctx, disabled.ETag, "remote")
	require.ErrorIs(t, err, ErrCheckRequired)
	keys := peoplesweep.NewStoredCredentials(cfg.TokensDir())
	value, err := keys.Load("remote", leftoverKeyTestEndpoint)
	require.NoError(t, err)
	assert.Equal(t, "replacement", value)
}
