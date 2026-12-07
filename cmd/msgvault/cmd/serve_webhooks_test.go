package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested test scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested test scopes.
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestWebhookJobOnlyForUsableEntries(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)

	st := testutil.NewTestStore(t)
	sched := scheduler.New(nil)
	secret := "whsec_" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32)))
	t.Setenv("MSGVAULT_TEST_WEBHOOK_KEY", secret)
	dir := t.TempDir()
	require.NoError(fileutil.SecureWriteFile(filepath.Join(dir, "secret"), []byte(secret), 0600))
	path := filepath.Join(dir, "config.toml")
	require.NoError(os.WriteFile(path, []byte("[[webhooks]]\nname='bad'\nurl='https://example.com/'\nsecret_env='MISSING_WEBHOOK_TEST'\n[[webhooks]]\nname='good'\nurl='https://example.com/'\nsecret_env='MSGVAULT_TEST_WEBHOOK_KEY'\n[[webhooks]]\nname='file'\nurl='https://example.com/'\nsecret_file='secret'\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(err)
	entries := cfg.Webhooks
	t.Setenv("MISSING_WEBHOOK_TEST", "")
	for _, name := range []string{"bad", "removed"} {
		ok, err := st.AdvanceWebhookState(t.Context(), name, nil, store.WebhookState{At: time.Now().UTC()})
		require.NoError(err)
		require.True(ok)
	}
	require.NoError(configureWebhookJob(t.Context(), sched, nil, st, &config.Config{Webhooks: entries[:1]}, nil))
	assert.False(sched.IsJobScheduled("webhooks"))
	_, raw, err := st.LoadWebhookState(t.Context(), "bad")
	require.NoError(err)
	assert.NotNil(raw)
	_, raw, err = st.LoadWebhookState(t.Context(), "removed")
	require.NoError(err)
	assert.Nil(raw)
	require.NoError(configureWebhookJob(t.Context(), sched, nil, st, cfg, nil))
	assert.True(sched.IsJobScheduled("webhooks"))
	_, raw, err = st.LoadWebhookState(t.Context(), "good")
	require.NoError(err)
	assert.NotNil(raw)
	_, raw, err = st.LoadWebhookState(t.Context(), "file")
	require.NoError(err)
	assert.NotNil(raw)
}

// webhookSetupGate refuses setup once, then admits the scheduled retry.
type webhookSetupGate struct {
	*api.SerialOperationGate

	refuse bool
}

func (g *webhookSetupGate) BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool) {
	if g.refuse {
		return nil, false
	}
	return g.SerialOperationGate.BeginLabeledWorkContext(ctx, label)
}

func TestWebhookJobRecoversAfterSetupGateFailure(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	t.Setenv("MSGVAULT_TEST_WEBHOOK_KEY", "whsec_"+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", 32))))
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte("[[webhooks]]\nname='good'\nurl='https://example.com/'\nsecret_env='MSGVAULT_TEST_WEBHOOK_KEY'\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(err)
	st := testutil.NewTestStore(t)
	gate := &webhookSetupGate{SerialOperationGate: api.NewSerialOperationGate(), refuse: true}
	sched := scheduler.New(nil)
	require.NoError(configureWebhookJob(t.Context(), sched, gate, st, cfg, nil))
	assert.True(sched.IsJobScheduled("webhooks"))
	_, raw, err := st.LoadWebhookState(t.Context(), "good")
	require.NoError(err)
	assert.Nil(raw)
	gate.refuse = false
	defer func() { <-sched.Stop().Done() }()
	require.NoError(sched.TriggerJob("webhooks"))
	_, raw, err = st.LoadWebhookState(t.Context(), "good")
	require.NoError(err)
	assert.NotNil(raw)
}

func TestWebhookSetupSafeDiagnostics(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	t.Setenv("WEBHOOK_BAD_SECRET", "short")
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte("[[webhooks]]\nname='missing'\nurl='https://example.com/'\nsecret_env='WEBHOOK_MISSING_SECRET'\n[[webhooks]]\nname='bad'\nurl='https://example.com/'\nsecret_env='WEBHOOK_BAD_SECRET'\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(err)
	t.Setenv("WEBHOOK_MISSING_SECRET", "")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	sched := scheduler.New(nil)
	require.NoError(configureWebhookJob(t.Context(), sched, nil, testutil.NewTestStore(t), cfg, logger))
	text := logs.String()
	assert.Contains(text, "category=secret_unavailable")
	assert.Contains(text, "category=invalid_secret")
	assert.NotContains(text, "short")
}
