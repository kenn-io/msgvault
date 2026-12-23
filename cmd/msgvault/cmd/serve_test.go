package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/discord"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestStoreAPIAdapterDeletePersonSuppressesCurrentIdentifiers(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("Delete.Person@Example.test", "Delete Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	_, profile, _ := scheduleWorkerProfile(t, f, "deletion-provider", "TEST_DELETE_PROVIDER_KEY")
	key := strings.Repeat("d", 32)
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(err)
	_, _, err = f.Store.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE participants SET display_name = NULL WHERE id = ?`), participantID)
	require.NoError(err)
	displayName := "Delete Profile"
	person, err = f.Store.UpdatePersonDisplayNameContext(
		t.Context(), person.ID, person.Revision, &displayName)
	require.NoError(err)
	organization, err := f.Store.CreateOrganizationContext(t.Context(), store.OrganizationInput{
		Name: "Example Labs", Kind: store.OrganizationKindCompany,
	})
	require.NoError(err)
	_, err = f.Store.AddEmploymentContext(t.Context(), store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID,
		IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
	})
	require.NoError(err)
	person, err = f.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	run, _, err := f.Store.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "manual", RequestedBy: "disabled-deletion-history", RequestedAt: now,
	})
	require.NoError(err)
	require.NoError(f.Store.PutPersonEnrichmentWorkContext(t.Context(), store.PersonEnrichmentWorkInput{
		PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "manual:disabled-delete"},
		DueAt:   now,
	}))
	lease, err := f.Store.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: run.ID, Owner: "disabled-deletion-worker", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
		Now: now, LeaseDuration: time.Minute,
	})
	require.NoError(err)
	require.NotNil(lease)
	hasher, err := personenrichment.NewSuppressionHasher([]byte(key))
	require.NoError(err)
	oldDigest := hasher.Digest(profile.ProviderNamespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "old-delete@example.test")
	_, _, err = f.Store.BeginAttempt(t.Context(), lease.Token, personenrichment.AttemptStart{
		RunID: run.ID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64),
		PersonRevision: person.Revision, Trigger: lease.Trigger,
		CheckedIdentifiers: []personenrichment.SuppressionDigest{oldDigest},
	})
	require.NoError(err)
	adapter := &storeAPIAdapter{
		store: f.Store,
		personEnrichmentConfig: personenrichment.Config{
			Enabled: false, SuppressionKeyEnv: "TEST_DELETE_SUPPRESSION_KEY",
		},
		lookupEnv: func(name string) (string, bool) {
			assert.Equal(t, "TEST_DELETE_SUPPRESSION_KEY", name)
			return key, true
		},
	}

	require.NoError(adapter.DeletePersonContext(t.Context(), person.ID, person.Revision))
	digest := hasher.Digest(profile.ProviderNamespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "delete.person@example.test")
	found, err := f.Store.HasPersonEnrichmentSuppressionContext(t.Context(), digest)
	require.NoError(err)
	assert.True(t, found)
	nameCompany, err := personenrichment.NormalizeSuppressionIdentifier(
		personenrichment.SuppressionNameCompany, []string{"Delete Profile", "Example Labs"})
	require.NoError(err)
	digest = hasher.Digest(profile.ProviderNamespace, nameCompany.Class,
		nameCompany.NormalizationVersion, nameCompany.Value)
	found, err = f.Store.HasPersonEnrichmentSuppressionContext(t.Context(), digest)
	require.NoError(err)
	assert.True(t, found)
}

func TestStoreAPIAdapterDeletePersonWithoutEnrichmentHistoryNeedsNoSuppressionKey(t *testing.T) {
	f := storetest.New(t)
	participantID := f.EnsureParticipant("unenriched-delete@example.test", "Unenriched Delete", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(t, err)
	adapter := &storeAPIAdapter{
		store: f.Store,
		personEnrichmentConfig: personenrichment.Config{
			Enabled: false, SuppressionKeyEnv: "TEST_UNUSED_SUPPRESSION_KEY",
		},
		lookupEnv: func(string) (string, bool) {
			require.FailNow(t, "deleting a person without enrichment history must not load a suppression key")
			return "", false
		},
	}

	require.NoError(t, adapter.DeletePersonContext(t.Context(), person.ID, person.Revision))
	_, err = f.Store.GetPersonContext(t.Context(), person.ID)
	require.ErrorIs(t, err, store.ErrPersonNotFound)
}

func TestStoreAPIAdapterDeletePersonFailsClosedWithoutMatchingSuppressionKey(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, *storetest.Fixture, personenrichment.ProviderProfile)
		key   func(string) (string, bool)
	}{
		{
			name: "missing key",
			key:  func(string) (string, bool) { return "", false },
		},
		{
			name: "mismatched durable key",
			setup: func(t *testing.T, f *storetest.Fixture, profile personenrichment.ProviderProfile) {
				t.Helper()
				hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'o'}, 32))
				require.NoError(t, err)
				digest := hasher.Digest(profile.ProviderNamespace, personenrichment.SuppressionEmail,
					personenrichment.EmailNormalizationV1, "other@example.test")
				require.NoError(t, f.Store.InsertPersonEnrichmentSuppressionsContext(t.Context(),
					[]store.PersonEnrichmentSuppressionInput{{
						ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
						NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID,
						Digest: digest.Digest, Reason: store.PersonEnrichmentSuppressionOptOut, Actor: "test",
					}}))
			},
			key: func(string) (string, bool) { return strings.Repeat("n", 32), true },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := storetest.New(t)
			participantID := f.EnsureParticipant("closed@example.test", "Closed Person", "example.test")
			person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
			require.NoError(t, err)
			_, profile, _ := scheduleWorkerProfile(t, f, "closed-provider", "TEST_CLOSED_PROVIDER_KEY")
			if test.setup != nil {
				test.setup(t, f, profile)
			}
			adapter := &storeAPIAdapter{
				store: f.Store,
				personEnrichmentConfig: personenrichment.Config{
					Enabled: true, SuppressionKeyEnv: "TEST_CLOSED_SUPPRESSION_KEY",
				},
				lookupEnv: test.key,
			}
			err = adapter.DeletePersonContext(t.Context(), person.ID, person.Revision)
			require.Error(t, err)
			_, getErr := f.Store.GetPersonContext(t.Context(), person.ID)
			require.NoError(t, getErr)
		})
	}
}

func TestStoreAPIAdapterDeletePersonRejectsRecordedAttemptKeyMismatch(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("attempt-key@example.test", "Attempt Key", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(err)
	_, profile, _ := scheduleWorkerProfile(t, f, "attempt-key-provider", "TEST_ATTEMPT_PROVIDER_KEY")
	now := time.Date(2026, 8, 23, 22, 0, 0, 0, time.UTC)
	_, _, err = f.Store.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	run, _, err := f.Store.StartRun(t.Context(), personenrichment.RunStart{
		Kind: "manual", RequestedBy: "attempt-key-run", RequestedAt: now,
	})
	require.NoError(err)
	require.NoError(f.Store.PutPersonEnrichmentWorkContext(t.Context(), store.PersonEnrichmentWorkInput{
		PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "manual:attempt-key"},
		DueAt:   now,
	}))
	lease, err := f.Store.ClaimWork(t.Context(), personenrichment.ClaimOptions{
		RunID: run.ID, Owner: "attempt-key-worker", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
		Now: now, LeaseDuration: time.Minute,
	})
	require.NoError(err)
	require.NotNil(lease)
	oldHasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'o'}, 32))
	require.NoError(err)
	oldDigest := oldHasher.Digest(profile.ProviderNamespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "attempt-key@example.test")
	_, _, err = f.Store.BeginAttempt(t.Context(), lease.Token, personenrichment.AttemptStart{
		RunID: run.ID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64),
		PersonRevision: person.Revision, Trigger: lease.Trigger,
		CheckedIdentifiers: []personenrichment.SuppressionDigest{oldDigest},
	})
	require.NoError(err)
	adapter := &storeAPIAdapter{
		store: f.Store,
		personEnrichmentConfig: personenrichment.Config{
			Enabled: true, SuppressionKeyEnv: "TEST_DELETE_SUPPRESSION_KEY",
		},
		lookupEnv: func(string) (string, bool) { return strings.Repeat("n", 32), true },
	}
	err = adapter.DeletePersonContext(t.Context(), person.ID, person.Revision)
	require.ErrorIs(err, personenrichment.ErrSuppressionKeyMismatch)
	_, err = f.Store.GetPersonContext(t.Context(), person.ID)
	require.NoError(err)
	attempts, err := f.Store.ListPersonEnrichmentAttemptsContext(t.Context(),
		store.PersonEnrichmentAttemptFilter{PersonID: person.ID, Limit: 10})
	require.NoError(err)
	assert.NotEmpty(t, attempts)
}

// serveLifecycleTestTimeout bounds waits for daemon lifecycle milestones (API
// seam entered, analytics build started, health ready, runServe returning
// after cancellation). Every use is a positive wait, so the value only
// stretches the failure path — passing runs are unaffected. It must absorb a
// full InitSchema on the slowest CI environment: the sharded Windows runner
// has been observed taking over two minutes to execute schema.sql under
// filesystem load, and stalling for over five seconds between two
// non-blocking steps of shutdown.
const serveLifecycleTestTimeout = 180 * time.Second

func TestServeOAuthValidationAllowsMicrosoftOnly(t *testing.T) {
	assert.True(t, hasServeOAuthConfig(&config.Config{
		Microsoft: config.MicrosoftConfig{ClientID: "azure-client-id"},
	}))
}

func TestServeOAuthValidationAllowsNamedMicrosoftApp(t *testing.T) {
	assert.True(t, hasServeOAuthConfig(&config.Config{Microsoft: config.MicrosoftConfig{
		Apps: map[string]config.MicrosoftApp{"work": {ClientID: "work-client"}},
	}}))
	assert.False(t, hasServeOAuthConfig(&config.Config{Microsoft: config.MicrosoftConfig{
		Apps: map[string]config.MicrosoftApp{"work": {}},
	}}))
}

func TestServeOAuthValidationReportsNoProviders(t *testing.T) {
	assert.False(t, hasServeOAuthConfig(&config.Config{}))
}

func TestRunServeStartsReadOnlyWithoutOAuthConfig(t *testing.T) {
	cfg := testConfigValue()

	oldCfg := cfg
	dataDir := t.TempDir()
	cfg = lifecycleTestConfig(dataDir)
	cfg.Server.APIPort = freeTCPPort(t)
	t.Cleanup(func() { cfg = oldCfg })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(cmd, nil)
	}()

	waitForServeHealth(t, cfg.Server.APIPort, errCh)
	cancel()

	select {
	case err := <-errCh:
		require.NoError(t, err, "runServe")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "runServe did not stop after context cancellation")
	}
}

func TestRunServeFailsPendingImportFromPreviousDaemon(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	c.Vector.Enabled = false
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	st := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "orphaned-import@example.com")
	require.NoError(err)
	_, err = st.CreateSyncOperation(source.ID, "orphaned-operation")
	require.NoError(err)
	require.NoError(st.Close())

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()
	waitForServeHealth(t, c.Server.APIPort, errCh)

	observer, err := store.Open(c.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(observer.Close()) })
	op, err := observer.GetSyncOperation("orphaned-operation")
	require.NoError(err)
	assert.Equal("failed", op.Status)
	assert.True(op.FinishedAt.Valid)

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestRunServeImmediateCancellationWaitsForAPIStart(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Vector.Enabled = false
	c.Analytics.Engine = config.AnalyticsEngineSQL
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	started := make(chan struct{})
	release := make(chan struct{})
	oldStart := startServeAPIServer
	startServeAPIServer = func(server *api.Server, listener net.Listener) error {
		close(started)
		<-release
		return server.StartOnListener(listener)
	}
	t.Cleanup(func() {
		startServeAPIServer = oldStart
		select {
		case <-release:
		default:
			close(release)
		}
	})

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()

	select {
	case <-started:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("API startup seam was not entered")
	}
	cancel()
	select {
	case err := <-errCh:
		require.FailNow("runServe returned before listener-start barrier", "error: %v", err)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the listener-start barrier keeps runServe from returning
	}

	close(release)
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after listener startup was released")
	}
}

func TestRunServeAutoSelectsAPIPortWhenUnconfigured(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)

	oldCfg := cfg
	dataDir := t.TempDir()
	cfg = lifecycleTestConfig(dataDir)
	cfg.Server.APIPort = 0 // auto-select an open port
	t.Cleanup(func() { cfg = oldCfg })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		errCh <- runServe(cmd, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveDone:
		case <-time.After(30 * time.Second):
			require.Fail("runServe did not stop during test cleanup")
		}
	})

	// Discover the auto-selected port the same way clients do: through the
	// daemon runtime record, not the configured port (which is 0).
	// A fresh Windows runner can need more than 15 seconds to initialize the
	// full schema while the CLI package shards compete for CPU and disk I/O.
	// This test checks port discovery, not startup performance.
	rt, ready, err := waitForDaemonRuntime(ctx, dataDir, 45*time.Second, daemonRuntimeReady, errCh)
	require.NoError(err, "wait for daemon runtime record")
	require.True(ready, "daemon runtime record did not become ready")
	assert.NotZero(rt.Port, "runtime record must record the bound ephemeral port")

	url := fmt.Sprintf("http://%s/health", net.JoinHostPort(rt.Host, strconv.Itoa(rt.Port)))
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(err, "build GET /health on discovered address")
	resp, err := http.DefaultClient.Do(request)
	require.NoError(err, "GET /health on discovered address")
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(http.StatusOK, resp.StatusCode, "/health status")

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestRunServeServesHealthWhileAnalyticsBuildBlocked(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Vector.Enabled = false
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	buildStarted := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, _ bool) error {
		close(buildStarted)
		<-ctx.Done()
		return ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(cmd, nil)
	}()

	select {
	case <-buildStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before analytics build was blocked")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not start")
	}
	waitForServeHealthBounded(t, c.Server.APIPort, errCh)

	healthClient := &http.Client{Timeout: serveLifecycleTestTimeout}
	healthRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", c.Server.APIPort), nil)
	require.NoError(err, "build GET /health")
	resp, err := healthClient.Do(healthRequest)
	require.NoError(err, "GET /health")
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(http.StatusOK, resp.StatusCode)
	var health api.HealthResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&health))
	assert.Equal(api.AnalyticsModeSQLFallback, health.AnalyticsEngine,
		"auto mode must report live-SQL fallback while cache initialization is blocked")

	aggregateRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"http://127.0.0.1:%d/api/v1/aggregates?view_type=senders",
		c.Server.APIPort,
	), nil)
	require.NoError(err, "build GET aggregate")
	aggregateResp, err := healthClient.Do(aggregateRequest)
	require.NoError(err, "GET aggregate through SQL fallback")
	defer func() { _ = aggregateResp.Body.Close() }()
	assert.Equal(http.StatusOK, aggregateResp.StatusCode,
		"read-only aggregate must bypass the cache-build mutation gate")
	var aggregates api.AggregateResponse
	require.NoError(json.NewDecoder(aggregateResp.Body).Decode(&aggregates))

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestRunServeDuckDBReportsInitializingWithoutSQLFallback(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	c.Vector.Enabled = false
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })

	buildStarted := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, _ bool) error {
		close(buildStarted)
		<-ctx.Done()
		return ctx.Err()
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	serveStopped := make(chan struct{})
	go func() {
		defer close(serveStopped)
		errCh <- runServe(cmd, nil)
	}()
	// A failed assertion must not leave the daemon holding daemon.lock while
	// TempDir cleanup runs, or running after the build stub is restored.
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveStopped:
		case <-time.After(serveLifecycleTestTimeout):
			assert.Fail("runServe did not stop during cleanup")
		}
	})

	select {
	case <-buildStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before analytics build was blocked")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not start")
	}
	waitForServeHealthBounded(t, c.Server.APIPort, errCh)

	// The runner's throughput is not under test; the stubbed build keeps the
	// daemon initializing for as long as these requests take.
	healthClient := &http.Client{Timeout: serveLifecycleTestTimeout}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", c.Server.APIPort), nil)
	require.NoError(err, "build GET /health")
	resp, err := healthClient.Do(request)
	require.NoError(err, "GET /health")
	var health api.HealthResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&health))
	_ = resp.Body.Close()
	assert.Equal(api.AnalyticsModeInitializing, health.AnalyticsEngine)

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"http://127.0.0.1:%d/api/v1/messages/filter?limit=1",
		c.Server.APIPort,
	), nil)
	require.NoError(err, "build GET general archive route")
	resp, err = healthClient.Do(request)
	require.NoError(err, "GET general archive route")
	assert.Equal(http.StatusOK, resp.StatusCode,
		"SQLite-backed detail routes must remain available while DuckDB initializes")
	_ = resp.Body.Close()

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"http://127.0.0.1:%d/api/v1/text/conversations",
		c.Server.APIPort,
	), nil)
	require.NoError(err, "build GET text conversations")
	resp, err = healthClient.Do(request)
	require.NoError(err, "GET text conversations")
	assert.Equal(http.StatusOK, resp.StatusCode,
		"SQLite-backed text routes must remain available while DuckDB initializes")
	_ = resp.Body.Close()

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/v1/aggregates?view_type=senders", c.Server.APIPort), nil)
	require.NoError(err, "build GET analytics route")
	resp, err = healthClient.Do(request)
	require.NoError(err, "GET analytics route")
	assert.Equal(http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()

	request, err = http.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("http://127.0.0.1:%d/api/v1/query", c.Server.APIPort),
		strings.NewReader(`{"sql":"SELECT 1"}`),
	)
	require.NoError(err, "build POST query")
	request.Header.Set("Content-Type", "application/json")
	resp, err = healthClient.Do(request)
	require.NoError(err, "POST SQL query")
	assert.Equal(http.StatusServiceUnavailable, resp.StatusCode,
		"startup already owns cache recovery")
	_ = resp.Body.Close()

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestRunServeAutoSwitchesToDuckDBAfterBackgroundBuild(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	oldCfg := cfg
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.APIPort = freeTCPPort(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Vector.Enabled = false
	cfg = c
	t.Cleanup(func() { cfg = oldCfg })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	t.Cleanup(cancel)

	buildStarted := make(chan struct{})
	releaseBuild := make(chan struct{})
	stubBuildCacheSubprocess(t, func(ctx context.Context, fullRebuild bool) error {
		close(buildStarted)
		select {
		case <-releaseBuild:
		case <-ctx.Done():
			return ctx.Err()
		}
		_, err := buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), fullRebuild)
		return err
	})

	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	errCh := make(chan error, 1)
	go func() { errCh <- runServe(cmd, nil) }()

	select {
	case <-buildStarted:
	case err := <-errCh:
		require.NoError(err, "runServe exited before analytics build was blocked")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not start")
	}
	waitForServeHealthBounded(t, c.Server.APIPort, errCh)

	healthClient := &http.Client{Timeout: serveLifecycleTestTimeout}
	readAnalyticsMode := func() string {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", c.Server.APIPort), nil)
		if err != nil {
			return ""
		}
		resp, err := healthClient.Do(request)
		if err != nil {
			return ""
		}
		defer func() { _ = resp.Body.Close() }()
		var health api.HealthResponse
		if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&health) != nil {
			return ""
		}
		return health.AnalyticsEngine
	}
	assert.Equal(api.AnalyticsModeSQLFallback, readAnalyticsMode())

	close(releaseBuild)
	// This wait includes the real cache build and opening DuckDB on busy CI runners.
	assert.Eventually(func() bool {
		return readAnalyticsMode() == api.AnalyticsModeDuckDB
	}, serveLifecycleTestTimeout, 25*time.Millisecond, "auto mode should switch to DuckDB after cache build")

	cancel()
	select {
	case err := <-errCh:
		require.NoError(err, "runServe")
	case <-time.After(10 * time.Second):
		require.FailNow("runServe did not stop after context cancellation")
	}
}

func TestListenServeAPIHonorsAvailableExplicitPort(t *testing.T) {
	require := require.New(t)
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(defaultDaemonBindAddr, "0"))
	require.NoError(err)
	explicitPort, err := listenerPort(probe)
	require.NoError(err)
	require.NoError(probe.Close())

	ln, err := listenServeAPI(t.Context(), defaultDaemonBindAddr, explicitPort)
	require.NoError(err)
	t.Cleanup(func() { _ = ln.Close() })
	actualPort, err := listenerPort(ln)
	require.NoError(err)
	assert.Equal(t, explicitPort, actualPort)
}

func TestRunServeFailsBeforeArchiveWorkWhenAPIPortInUse(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(defaultDaemonBindAddr, "0"))
	require.NoError(err, "reserve API port")
	t.Cleanup(func() { _ = ln.Close() })
	addr, ok := ln.Addr().(*net.TCPAddr)
	require.True(ok, "listener address must be TCP")

	oldCfg := cfg
	dataDir := t.TempDir()
	cfg = lifecycleTestConfig(dataDir)
	cfg.Server.APIPort = addr.Port
	t.Cleanup(func() { cfg = oldCfg })

	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	err = runServe(cmd, nil)

	require.Error(err, "runServe")
	assert.Contains(err.Error(), "API server address unavailable")
	assert.Contains(err.Error(), net.JoinHostPort(defaultDaemonBindAddr, strconv.Itoa(addr.Port)))
	assert.NoFileExists(filepath.Join(dataDir, "msgvault.db"), "serve must not touch the archive when the API port is unavailable")
}

type recordingServeAPIServer struct {
	events *[]string
}

func (s recordingServeAPIServer) Shutdown(context.Context) error {
	*s.events = append(*s.events, "api-shutdown")
	return nil
}

type recordingServeScheduler struct {
	events *[]string
	ctx    context.Context
}

func (s recordingServeScheduler) Stop() context.Context {
	*s.events = append(*s.events, "scheduler-stop")
	return s.ctx
}

type recordingServeGate struct {
	events *[]string
}

func (g recordingServeGate) Holder() (string, time.Time, bool) { return "", time.Time{}, false }

func (g recordingServeGate) StartDrain() {
	*g.events = append(*g.events, "gate-start-drain")
}

func (g recordingServeGate) Wait(context.Context) error {
	*g.events = append(*g.events, "gate-wait")
	return nil
}

func TestShutdownServeRuntimeDrainsGateAroundHTTPAndScheduler(t *testing.T) {
	doneCtx, done := context.WithCancel(t.Context())
	done()
	events := []string{}

	err := shutdownServeRuntime(
		t.Context(),
		io.Discard,
		recordingServeAPIServer{events: &events},
		recordingServeScheduler{events: &events, ctx: doneCtx},
		recordingServeGate{events: &events},
		false,
	)

	require.NoError(t, err, "shutdownServeRuntime")
	assert.Equal(t, []string{
		"gate-start-drain",
		"scheduler-stop",
		"api-shutdown",
		"gate-wait",
	}, events, "shutdown order")
}

type funcServeAPIServer func(context.Context) error

func (f funcServeAPIServer) Shutdown(ctx context.Context) error { return f(ctx) }

type activeServeGate struct{ recordingServeGate }

func (activeServeGate) Holder() (string, time.Time, bool) { return "sync", time.Time{}, true }

func TestShutdownServeRuntimeKeepsHTTPShutdownErrors(t *testing.T) {
	failure := errors.New("close listener")
	t.Run("time limit passes during scheduler cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			done, cancel := context.WithTimeout(t.Context(), serveAPIShutdownTimeout+2*time.Second)
			defer cancel()
			events := []string{}
			server := funcServeAPIServer(func(context.Context) error { return failure })
			err := shutdownServeRuntime(t.Context(), io.Discard, server,
				recordingServeScheduler{events: &events, ctx: done}, nil, false)
			require.ErrorIs(t, err, failure)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
		})
	})
	t.Run("joined with a cut off request", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			events := []string{}
			server := funcServeAPIServer(func(ctx context.Context) error {
				<-ctx.Done()
				return errors.Join(failure, ctx.Err())
			})
			err := shutdownServeRuntime(t.Context(), io.Discard, server, nil,
				activeServeGate{recordingServeGate{events: &events}}, false)
			require.ErrorIs(t, err, failure)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})
}

type inProcessListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *inProcessListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inProcessListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *inProcessListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

type stoppingJob struct {
	cancel context.CancelFunc
	done   context.Context
}

func (j stoppingJob) Stop() context.Context {
	j.cancel()
	return j.done
}

func TestShutdownSlowHTTPRequest(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		restarting, archiveWork, scheduled bool
	}{
		{"stop during archive work", false, true, false},
		{"stop during scheduled work", false, false, true},
		{"stop", false, false, false},
		{"restart", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := api.NewSerialOperationGate()
				started := make(chan struct{})
				release := make(chan struct{})
				listener := &inProcessListener{connections: make(chan net.Conn), closed: make(chan struct{})}
				server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.archiveWork {
						releaseWork, ok := gate.BeginWork()
						if assert.True(t, ok) {
							defer releaseWork()
						}
					}
					close(started)
					<-release
					w.WriteHeader(http.StatusNoContent)
				})}
				serveDone := make(chan error, 1)
				go func() { serveDone <- server.Serve(listener) }()
				transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					client, server := net.Pipe()
					select {
					case listener.connections <- server:
						return client, nil
					case <-ctx.Done():
						_ = client.Close()
						_ = server.Close()
						return nil, ctx.Err()
					}
				}}
				defer transport.CloseIdleConnections()
				requestDone := make(chan error, 1)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.test/", nil)
				require.NoError(t, err)
				go func() {
					resp, err := (&http.Client{Transport: transport}).Do(req)
					if err == nil {
						err = resp.Body.Close()
					}
					requestDone <- err
				}()
				<-started
				var sched serveRuntimeScheduler
				if tc.scheduled {
					unlock, ok := gate.BeginWork()
					require.True(t, ok)
					job, cancel := context.WithCancel(t.Context())
					done, finish := context.WithCancel(t.Context())
					sched = stoppingJob{cancel, done}
					go func() {
						<-job.Done()
						time.Sleep(3 * time.Second)
						unlock()
						finish()
					}()
				}
				shutdownDone := make(chan error, 1)
				go func() {
					shutdownDone <- shutdownServeRuntime(t.Context(), io.Discard, server, sched, gate, tc.restarting)
				}()
				time.Sleep(serveAPIShutdownTimeout + time.Second)
				synctest.Wait()
				returned := false
				wait := tc.restarting || tc.archiveWork
				if wait {
					select {
					case err := <-shutdownDone:
						returned = true
						assert.Fail(t, "shutdown returned while request was active", "%v", err)
					default:
					}
				} else {
					select {
					case err := <-shutdownDone:
						require.ErrorIs(t, err, context.DeadlineExceeded)
					default:
						assert.Fail(t, "stop did not time out")
					}
				}
				close(release)
				require.NoError(t, <-requestDone)
				if wait && !returned {
					require.NoError(t, <-shutdownDone)
				}
				require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
			})
		})
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen on free port")
	defer func() { require.NoError(t, ln.Close(), "close listener") }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	require.True(t, ok, "listener address must be TCP")
	return addr.Port
}

func waitForServeHealth(t *testing.T, port int, errCh <-chan error) {
	t.Helper()
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	deadline := time.Now().Add(serveLifecycleTestTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			require.NoError(t, err, "runServe exited before health was ready")
			require.FailNow(t, "runServe exited before health was ready")
		default:
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err, "build health request")
		resp, err := http.DefaultClient.Do(request)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond) //nolint:kennlint // sleeptest: polls runServe's real TCP listener
	}
	require.FailNow(t, "serve health endpoint did not become ready")
}

func waitForServeHealthBounded(t *testing.T, port int, errCh <-chan error) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	deadline := time.Now().Add(serveLifecycleTestTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			require.NoError(t, err, "runServe exited before health was ready")
			require.FailNow(t, "runServe exited before health was ready")
		default:
		}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err, "build health request")
		resp, err := client.Do(request)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond) //nolint:kennlint // sleeptest: polls runServe's real TCP listener
	}
	require.FailNow(t, "serve health endpoint did not become ready")
}

func TestRebuildCacheAfterManualSyncDefersUsableStaleCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.AutoBuildCache = true
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	state := &invocation{cfg: c}
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	require.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	require.NoError(err)
	require.True(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
	buildCacheBeforeMessagesExportHook = func() error { return errors.New("unexpected cache build") }
	t.Cleanup(func() { buildCacheBeforeMessagesExportHook = nil })
	builderLock, err := cacheBuilderFileLock(c.AnalyticsDir())
	require.NoError(err)
	locked, err := builderLock.TryLock()
	require.NoError(err)
	require.True(locked)
	t.Cleanup(func() { require.NoError(builderLock.Unlock()) })
	done := make(chan error, 1)
	go func() { done <- rebuildCacheAfterManualSync(c.DatabaseDSN(), state) }()
	select {
	case err := <-done:
		require.NoError(err, "manual sync must finish while the builder lock is held")
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("manual sync waited for the active cache builder")
	}
	staleness, err := cacheNeedsBuildForQuery(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	assert.True(staleness.NeedsBuild)
}

func TestRunDaemonSQLQueryWithJobsServesStaleAndCoalescesFresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.MinRebuildInterval = 0
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	require.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := openDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	require.NoError(err)
	ctx, cancel := context.WithTimeout(t.Context(), serveLifecycleTestTimeout)
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseBuild := func() { releaseOnce.Do(func() { close(release) }) }
	firstBuild := true
	buildCacheBeforeMessagesExportHook = func() error {
		if !firstBuild {
			return nil
		}
		firstBuild = false
		// The first export has already pinned its SQLite snapshot here.
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	jobs := newCacheBuildJobs(ctx, nil, func(context.Context, buildCacheMode) error {
		_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return err
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		releaseBuild()
		cancel()
		drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(t.Context()), serveLifecycleTestTimeout)
		defer drainCancel()
		require.True(jobs.waitContext(drainCtx))
		buildCacheBeforeMessagesExportHook = nil
	})
	active, err := jobs.accept(buildCacheModeAuto)
	require.NoError(err)
	select {
	case <-started:
	case <-ctx.Done():
		require.FailNow("cache job did not reach its export snapshot")
	}
	result, accepted, err := runDaemonSQLQueryWithJobs(ctx, c, s, engine, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{}, jobs)
	require.NoError(err, "published rows must remain readable while the builder is held")
	assert.Nil(accepted)
	require.NotNil(result.Cache)
	assert.True(result.Cache.Building)
	assert.EqualValues(1, result.Rows[0][0])
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (3, 1, 'message-3', 1, 'email', '2024-01-03 00:00:00')
	`)
	require.NoError(err)
	_, first, err := runDaemonSQLQueryWithJobs(ctx, c, s, engine, "SELECT 1", daemonSQLQueryOptions{fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(first)
	assert.NotEqual(active.JobID, first.JobID)
	assert.Equal(api.CacheBuildQueued, first.Status)
	_, second, err := runDaemonSQLQueryWithJobs(ctx, c, s, engine, "SELECT 1", daemonSQLQueryOptions{fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(second)
	assert.Equal(first.JobID, second.JobID)
	releaseBuild()
	require.Eventually(func() bool {
		job, ok := jobs.status(first.JobID)
		return ok && (job.Status == api.CacheBuildPublished || job.Status == api.CacheBuildFailed)
	}, serveLifecycleTestTimeout, 10*time.Millisecond)
	job, ok := jobs.status(first.JobID)
	require.True(ok)
	require.Equal(api.CacheBuildPublished, job.Status, job.Error)
	result, accepted, err = runDaemonSQLQueryWithJobs(ctx, c, s, engine, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(accepted)
	assert.EqualValues(3, result.Rows[0][0], "fresh must include the write after the first builder's snapshot")
}

func TestQueryWithAutomaticCacheBuildsDisabledServesStaleWithoutStartingJob(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.AutoBuildCache = false
	c.Analytics.MinRebuildInterval = 0
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	require.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := openDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	require.NoError(err)
	started := make(chan struct{}, 1)
	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error {
		started <- struct{}{}
		return nil
	})
	result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(accepted)
	require.NotNil(result.Cache)
	assert.NotEmpty(result.Cache.StaleReason)
	assert.False(jobs.active())
	select {
	case <-started:
		assert.Fail("automatic cache build started despite auto_build_cache=false")
	default:
	}
	_, forced, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine, "SELECT 1", daemonSQLQueryOptions{fresh: true}, jobs)
	require.NoError(err)
	require.NotNil(forced)
	assert.NotEmpty(forced.JobID)
}

func TestFreshQueryVerifiesCleanPublicationInBackground(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	require.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := openDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	started := make(chan buildCacheMode, 1)
	jobs := newCacheBuildJobs(t.Context(), nil, func(_ context.Context, mode buildCacheMode) error {
		started <- mode
		return nil
	})
	result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine, "SELECT 1", daemonSQLQueryOptions{fresh: true}, jobs)
	require.NoError(err)
	assert.Nil(result)
	require.NotNil(accepted)
	assert.NotEmpty(accepted.JobID)
	select {
	case mode := <-started:
		assert.Equal(buildCacheModeAuto, mode)
	case <-time.After(time.Second):
		require.FailNow("fresh query did not start cache verification")
	}
}

func TestSQLAnalyticsModeQueryQueuesMissingCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	engine := query.NewEngine(s.DB(), false)
	t.Cleanup(func() { _ = engine.Close() })
	started := make(chan buildCacheMode, 1)
	jobs := newCacheBuildJobs(t.Context(), nil, func(_ context.Context, mode buildCacheMode) error {
		started <- mode
		return nil
	})
	result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine, "SELECT 1", daemonSQLQueryOptions{}, jobs)
	require.NoError(err)
	assert.Nil(result)
	require.NotNil(accepted)
	assert.NotEmpty(accepted.JobID)
	select {
	case mode := <-started:
		assert.Equal(buildCacheModeAuto, mode)
	case <-time.After(time.Second):
		require.FailNow("missing cache did not queue recovery")
	}
}

func TestQueryUsesPublishedParquetWhenDaemonEngineIsSQLite(t *testing.T) {
	c, s := openPublishedQueryTestStore(t)
	sqliteEngine := query.NewEngine(s.DB(), false)
	t.Cleanup(func() { _ = sqliteEngine.Close() })
	// Model a SQL-capable fallback without changing the real SQLite engine.
	// Cache queries must still go to DuckDB when a publication exists.
	engine := &sqlCapableSQLiteFallback{Engine: sqliteEngine}
	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { return nil })

	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineSQL} {
		t.Run(mode, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			c.Analytics.Engine = mode
			result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine,
				"SELECT COUNT(*) FROM v_senders", daemonSQLQueryOptions{}, jobs)
			requirements.NoError(err)
			assertions.Nil(accepted)
			requirements.NotNil(result)
			requirements.NotNil(result.Cache)
			assertions.EqualValues(0, result.Rows[0][0])
		})
	}
}

type sqlCapableSQLiteFallback struct{ query.Engine }

func (*sqlCapableSQLiteFallback) QuerySQL(context.Context, string) (*query.QueryResult, error) {
	return nil, errors.New("cache query reached SQLite fallback")
}

func TestQueryQueuesRepairWhenPublishedShardDisappears(t *testing.T) {
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh-%t", fresh), func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			c, s := openPublishedQueryTestStore(t)
			c.Analytics.AutoBuildCache = true
			engine, err := openDaemonDuckDBEngine(t.Context(), c, s)
			requirements.NoError(err)
			t.Cleanup(func() { _ = engine.Close() })
			shards, err := filepath.Glob(filepath.Join(c.AnalyticsDir(), "messages", "*", "*.parquet"))
			requirements.NoError(err)
			requirements.NotEmpty(shards)
			requirements.NoError(os.Remove(shards[0]))
			started := make(chan buildCacheMode, 1)
			jobs := newCacheBuildJobs(t.Context(), nil, func(_ context.Context, mode buildCacheMode) error {
				started <- mode
				return nil
			})

			result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, engine,
				"SELECT COUNT(*) FROM v_senders", daemonSQLQueryOptions{fresh: fresh}, jobs)
			requirements.NoError(err)
			assertions.Nil(result)
			requirements.NotNil(accepted)
			assertions.NotEmpty(accepted.JobID)
			assertions.Nil(accepted.Cache, "damaged publication must not be advertised as queryable")
			select {
			case mode := <-started:
				assertions.Equal(buildCacheModeAuto, mode)
			case <-time.After(time.Second):
				requirements.FailNow("cache repair did not start")
			}
		})
	}
}

func openPublishedQueryTestStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	return c, s
}

func TestManualSyncRefreshQueuesVerificationInsideInterval(t *testing.T) {
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.AutoBuildCache = true
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')
	`)
	requirements.NoError(err)
	for _, test := range []struct {
		name        string
		args        []string
		interval    time.Duration
		shutdown    bool
		disableAuto bool
		childError  error
		wantQueued  bool
		wantMode    buildCacheMode
	}{
		{name: "default inside interval", args: []string{"sync-slack"}, interval: 6 * time.Hour, wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "inline default inside interval", args: []string{"sync-inline"}, interval: 6 * time.Hour, wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "inline media backfill", args: []string{"backfill-inline-media"}, interval: 6 * time.Hour, wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "inline media partial failure", args: []string{"backfill-inline-media"}, childError: errors.New("partial backfill"), wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "inline force with auto disabled", args: []string{"sync-inline", "--build-cache"}, disableAuto: true, wantQueued: true, wantMode: buildCacheModeAuto},
		{name: "inline media force with auto disabled", args: []string{"backfill-inline-media", "--build-cache"}, disableAuto: true, wantQueued: true, wantMode: buildCacheModeAuto},
		{name: "inline skip", args: []string{"sync-inline", "--no-build-cache"}},
		{name: "inline media skip", args: []string{"backfill-inline-media", "--no-build-cache"}},
		{name: "inline partial failure", args: []string{"sync-inline"}, childError: errors.New("partial sync"), wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "inline probe", args: []string{"sync-inline", "--probe"}},
		{name: "inline explicit probe", args: []string{"sync-inline", "--probe=true"}},
		{name: "inline false probe", args: []string{"sync-inline", "--probe=false"}, wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "forced inside interval", args: []string{"sync-teams", "--build-cache"}, interval: 6 * time.Hour, wantQueued: true, wantMode: buildCacheModeAuto},
		{name: "default when due", args: []string{"sync-calendar"}, wantQueued: true, wantMode: buildCacheModeScheduledAuto},
		{name: "skip when due", args: []string{"sync-slack", "--no-build-cache"}},
		{name: "shutdown skips forced refresh", args: []string{"sync-teams", "--build-cache=true"}, interval: 6 * time.Hour, shutdown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			c.Analytics.MinRebuildInterval = test.interval
			c.Analytics.AutoBuildCache = !test.disableAuto
			daemonCtx, cancel := context.WithCancel(t.Context())
			started := make(chan buildCacheMode, 1)
			jobs := newCacheBuildJobs(daemonCtx, nil, func(ctx context.Context, mode buildCacheMode) error {
				started <- mode
				<-ctx.Done()
				return ctx.Err()
			})
			// Cleanup runs after t.Context() is canceled.
			t.Cleanup(func() {
				cancel()
				cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
				defer stop()
				require.True(jobs.waitContext(cleanupCtx), "cache worker stopped")
			})
			adapter := &storeAPIAdapter{store: s, config: c, cacheJobs: jobs}
			runnerCalled := false
			err := adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{Args: test.args}, nil,
				func(_ context.Context, args []string, _ map[string]string, _ string, _ func(string, string) error) error {
					runnerCalled = true
					assert.Equal(test.args, args)
					assert.False(jobs.active(), "cache work starts after the sync child returns")
					if test.shutdown {
						cancel()
					}
					return test.childError
				})
			require.ErrorIs(err, test.childError)
			assert.True(runnerCalled)
			assert.Equal(test.wantQueued, jobs.active())
			if test.wantQueued {
				select {
				case mode := <-started:
					assert.Equal(test.wantMode, mode)
				case <-time.After(10 * time.Second):
					require.FailNow("cache job did not start")
				}
			}
		})
	}
}

func TestRunDaemonSQLQueryReturnsCancellationWhenCachePublicationIsLocked(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	engine := query.NewEngine(s.DB(), false)
	defer func() { _ = engine.Close() }()

	publicationLock, err := cacheBuildFileLock(c.AnalyticsDir())
	require.NoError(err)
	require.NoError(publicationLock.Lock())
	t.Cleanup(func() { _ = publicationLock.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error {
		return errors.New("canceled query must not start a rebuild")
	})
	_, accepted, err := runDaemonSQLQueryWithJobs(ctx, c, s, engine, "select 1", daemonSQLQueryOptions{}, jobs)

	require.ErrorIs(err, context.Canceled)
	assert.Nil(accepted)
	assert.False(jobs.active(), "a canceled query must stop before starting a cache rebuild")
}

func TestOpenDaemonAnalyticsEngineForceSQLSkipsCacheBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	c.Analytics.AutoBuildCache = true
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		require.FailNow("engine=sql must not build analytics cache")
		return nil
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQL, mode, "engine=sql is a deliberate live-SQL choice")
	assert.Equal(startupCacheBuildOutcomeNone, outcome, "no explicit intent has no outcome")
}

func TestOpenDaemonAnalyticsEngineSkipsCacheBuildWhenDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		require.FailNow("auto_build_cache=false must not build analytics cache")
		return nil
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode, "auto mode without a cache is a fallback")
	assert.Equal(startupCacheBuildOutcomeNone, outcome, "no explicit intent has no outcome")
}

func TestOpenDaemonAnalyticsEngineReturnsCancellationWhenCacheBuilderIsLocked(t *testing.T) {
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false

	buildLock, err := cacheBuilderFileLock(c.AnalyticsDir())
	require.NoError(err)
	require.NoError(buildLock.Lock())
	t.Cleanup(func() { _ = buildLock.Unlock() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	engine, _, _, err := openDaemonAnalyticsEngine(
		ctx, c, s, startupCacheBuildIntentNone,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.ErrorIs(err, context.Canceled)
	require.Nil(engine, "canceled startup must not open an analytics engine")
}

func TestOpenDaemonAnalyticsEngineWarnsWhenDuckDBRefreshDisabled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err, "build ready analytics cache")
	staleness := cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
	require.False(staleness.NeedsBuild, "test cache must be ready: %+v", staleness)
	var logs bytes.Buffer
	analyticsCtx := testInvocationContext(t.Context(), c, invocationOptions{})
	inv := invocationFromContext(analyticsCtx)
	oldLogger := inv.logger
	inv.logger = slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() { inv.logger = oldLogger })

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		analyticsCtx, c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.DuckDBEngine{}, engine,
		"auto mode must keep using a usable cache")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"usable cache selects DuckDB even when automatic refresh is disabled")
	assert.Equal(startupCacheBuildOutcomeNone, outcome, "no explicit intent has no outcome")
	assert.Contains(logs.String(),
		"automatic analytics cache refresh disabled",
		"startup warning explains the live-SQL opt-out")
	assert.Contains(logs.String(),
		"auto_build_cache=false",
		"startup warning records the disabled setting")
}

func TestDaemonCacheRefreshErrorReportsDaemonCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	subprocessErr := errors.New("signal: killed")

	require.ErrorIs(t, daemonCacheRefreshError(ctx, subprocessErr), context.Canceled)
	assert.Same(t, subprocessErr, daemonCacheRefreshError(t.Context(), subprocessErr))
	assert.NoError(t, daemonCacheRefreshError(ctx, nil))
}

func TestOpenDaemonAnalyticsEngineAutoBuildsCacheAtStartup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (1, 1, 'thread1', 'email_thread', 'Hello');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (1, 1, 1, 'msg1', 'email', '2024-01-15 10:00:00', 'Hello', 'Preview');
	`)
	require.NoError(err, "insert test data")

	builds := 0
	stubBuildCacheSubprocess(t, func(_ context.Context, fullRebuild bool) error {
		builds++
		_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), fullRebuild)
		return err
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "openDaemonAnalyticsEngine")
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds, "a stale cache must be built synchronously at startup")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"the daemon must serve DuckDB over the fresh cache, not live-SQL fallback")
	assert.Equal(startupCacheBuildOutcomeNone, outcome, "automatic builds have no explicit outcome")
}

func TestDaemonDuckDBEnginesUseIsolatedSpillDirectories(t *testing.T) {
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	longLived, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	defer func() { _ = longLived.Close() }()
	temporary, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)

	spillParent := filepath.Join(c.HomeDir, "tmp",
		fmt.Sprintf("duckdb-query-%d", os.Getpid()))
	entries, err := os.ReadDir(spillParent)
	requirements.NoError(err)
	requirements.Len(entries, 2, "each engine owns its own spill subdirectory")

	requirements.NoError(temporary.Close())
	_, err = longLived.QuerySQL(t.Context(), "SELECT 1")
	requirements.NoError(err,
		"closing a temporary engine must not disturb the live engine")
	entries, err = os.ReadDir(spillParent)
	requirements.NoError(err)
	assert.Len(t, entries, 1,
		"a closing engine removes only its own spill subdirectory")
	requirements.NoError(longLived.Close())
}

func TestOpenDaemonAnalyticsEngineAutoFallsBackWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	var logs bytes.Buffer
	analyticsCtx := testInvocationContext(t.Context(), c, invocationOptions{})
	inv := invocationFromContext(analyticsCtx)
	oldLogger := inv.logger
	inv.logger = slog.New(slog.NewTextHandler(&logs, nil))
	t.Cleanup(func() { inv.logger = oldLogger })
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		return errors.New("simulated build failure")
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		analyticsCtx, c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "a failed auto-mode build must not fail daemon startup")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode,
		"a failed build falls back to live SQL for engine=auto")
	assert.Equal(startupCacheBuildOutcomeNone, outcome, "automatic failures have no explicit outcome")
	assert.Contains(logs.String(), `msg="daemon startup step failed"`)
	assert.Contains(logs.String(), "step=build_analytics_cache")
}

// publishStaleTestCache builds a cache for the fixture archive, then adds a
// message so the publication is usable but stale.
func publishStaleTestCache(t *testing.T, c *config.Config, s *store.Store) {
	t.Helper()
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (1, 1, 'thread1', 'email_thread', 'Hello');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (1, 1, 1, 'msg1', 'email', '2024-01-15 10:00:00', 'Hello', 'Preview');
	`)
	require.NoError(t, err, "insert published data")
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err, "publish cache")
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (2, 1, 1, 'msg2', 'email', '2024-01-16 10:00:00', 'Later', 'Arrived after publication');
	`)
	require.NoError(t, err, "insert unpublished message")
}

func TestOpenDaemonAnalyticsEngineServesThrottledCacheWhileBuilderLocked(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	c.Analytics.MinRebuildInterval = 6 * time.Hour
	publishStaleTestCache(t, c, s)
	lock, err := acquireCacheBuildLock(t.Context(), c.AnalyticsDir())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(lock.Unlock()) })
	var logs bytes.Buffer
	state := testInvocationWithConfig(c)
	state.logger = slog.New(slog.NewTextHandler(&logs, nil))
	testCtx, cancel := context.WithTimeout(withInvocation(t.Context(), state), 10*time.Second)
	defer cancel()
	builds := 0
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		builds++
		return errors.New("startup must not build within the rebuild interval")
	})

	engine, mode, _, err := openDaemonAnalyticsEngine(
		testCtx, c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Zero(builds, "a recent usable publication defers the startup build")
	assert.Equal(api.AnalyticsModeDuckDB, mode, "the existing publication is served")
	assert.Contains(logs.String(), "rebuild deferred by min_rebuild_interval")
}

func TestOpenDaemonAnalyticsEngineServesPartialPublication(t *testing.T) {
	for _, mode := range []string{config.AnalyticsEngineAuto, config.AnalyticsEngineDuckDB} {
		for _, interval := range []time.Duration{0, 6 * time.Hour} {
			t.Run(fmt.Sprintf("%s/%s", mode, interval), func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				c, s := openTestDaemonAnalyticsStore(t)
				c.Analytics.Engine = mode
				c.Analytics.AutoBuildCache = true
				c.Analytics.MinRebuildInterval = interval
				publishStaleTestCache(t, c, s)
				state, err := query.ReadCacheSyncState(c.AnalyticsDir())
				require.NoError(err)
				state.FullRebuildRequired = true
				stateData, err := json.Marshal(state)
				require.NoError(err)
				require.NoError(os.WriteFile(query.CacheStatePath(c.AnalyticsDir()), stateData, 0o600))

				builds := 0
				stubBuildCacheSubprocess(t, func(_ context.Context, full bool) error {
					builds++
					assert.True(full, "the next build repairs the partial snapshot in full")
					return errors.New("simulated repair failure")
				})
				engine, gotMode, _, err := openDaemonAnalyticsEngine(
					t.Context(), c, s, startupCacheBuildIntentNone,
				)
				require.NoError(err, "a usable partial publication keeps startup available")
				defer func() { _ = engine.Close() }()
				assert.Equal(api.AnalyticsModeDuckDB, gotMode)
				stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{})
				require.NoError(err)
				assert.Equal(int64(1), stats.MessageCount, "analytics still query the published snapshot")
				if interval > 0 {
					assert.Zero(builds, "a recent partial publication honors the rebuild interval")
				} else {
					assert.Equal(1, builds, "a due publication still attempts its full repair")
				}
			})
		}
	}
}

func TestOpenDaemonAnalyticsEngineServesUsablePublicationWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = true
	publishStaleTestCache(t, c, s)
	builds := 0
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		builds++
		return errors.New("simulated build failure")
	})

	engine, mode, _, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds, "without a rebuild interval the startup build runs")
	assert.Equal(api.AnalyticsModeDuckDB, mode,
		"a failed build keeps serving the last usable publication, not live SQL")
}

func TestOpenDaemonAnalyticsEngineDuckDBServesUsablePublicationWhenStartupBuildFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	publishStaleTestCache(t, c, s)
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		return errors.New("simulated build failure")
	})

	engine, mode, _, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "a usable publication keeps engine=duckdb startable after a failed build")
	defer func() { _ = engine.Close() }()
	assert.Equal(api.AnalyticsModeDuckDB, mode)
}

func TestOpenDaemonAnalyticsEngineDuckDBServesStalePublicationWithoutAutoBuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = false
	publishStaleTestCache(t, c, s)

	engine, mode, _, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	require.NoError(err, "engine=duckdb serves a usable publication even when stale")
	defer func() { _ = engine.Close() }()
	assert.Equal(api.AnalyticsModeDuckDB, mode)
}

func TestOpenDaemonAnalyticsEngineDuckDBRequiresCacheBuild(t *testing.T) {
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	c.Analytics.AutoBuildCache = true
	sentinel := errors.New("build failed")
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		return sentinel
	})

	engine, _, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentNone,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.Error(err, "duckdb mode should fail when the required cache build fails")
	require.ErrorIs(err, sentinel, "error")
	require.Equal(startupCacheBuildOutcomeNone, outcome, "automatic failure has no explicit outcome")
}

func TestOpenDaemonAnalyticsEngineExplicitIntentOverridesDisabledAutoBuild(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	c.Analytics.AutoBuildCache = false
	builds := 0
	stubStartupCacheBuild(t, func(_ context.Context, intent startupCacheBuildIntent) error {
		builds++
		assert.Equal(startupCacheBuildIntentDefault, intent)
		_, err := buildCacheAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
		return err
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds)
	assert.Equal(api.AnalyticsModeDuckDB, mode)
	assert.Equal(startupCacheBuildOutcomeFulfilled, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitFullBuildRunsWhenCacheIsFresh(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	builds := 0
	stubStartupCacheBuild(t, func(_ context.Context, intent startupCacheBuildIntent) error {
		builds++
		assert.Equal(startupCacheBuildIntentFull, intent)
		_, buildErr := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return buildErr
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentFull,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(1, builds)
	assert.Equal(api.AnalyticsModeDuckDB, mode)
	assert.Equal(startupCacheBuildOutcomeFulfilled, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitFailureKeepsAutoFallback(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		return errors.New("simulated explicit build failure")
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(startupCacheBuildOutcomeFailed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitSuccessWithoutUsableCacheIsFailed(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		return nil
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	require.NoError(t, err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(startupCacheBuildOutcomeFailed, outcome,
		"a successful child exit does not fulfill intent without a usable cache")
}

func TestOpenDaemonAnalyticsEngineExplicitFullFailureDoesNotReuseOldCache(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		return errors.New("simulated full rebuild failure")
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentFull,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode,
		"explicit auto-mode failure must preserve the documented live-SQL fallback")
	assert.Equal(startupCacheBuildOutcomeFailed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitDuckDBOpenFailureMarksIntentFailed(t *testing.T) {
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineAuto
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		return err
	})
	sentinel := errors.New("simulated DuckDB open failure")
	oldOpen := openDaemonDuckDBEngineForRun
	openDaemonDuckDBEngineForRun = func(context.Context, *config.Config, *store.Store) (*query.DuckDBEngine, error) {
		return nil, sentinel
	}
	t.Cleanup(func() { openDaemonDuckDBEngineForRun = oldOpen })

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	require.NoError(t, err, "auto mode must preserve live-SQL fallback")
	defer func() { _ = engine.Close() }()

	assert.IsType(&query.SQLiteEngine{}, engine)
	assert.Equal(api.AnalyticsModeSQLFallback, mode)
	assert.Equal(startupCacheBuildOutcomeFailed, outcome,
		"the CLI must not claim the daemon is using a cache it could not open")
}

func TestOpenDaemonAnalyticsEngineSQLLeavesExplicitIntentUnconsumed(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineSQL
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		require.FailNow("SQL engine must leave cache intent for the HTTP path")
		return nil
	})

	engine, mode, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	assert.Equal(api.AnalyticsModeSQL, mode)
	assert.Equal(startupCacheBuildOutcomeUnconsumed, outcome)
}

func TestOpenDaemonAnalyticsEngineExplicitDuckDBFailureIsFatal(t *testing.T) {
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.Engine = config.AnalyticsEngineDuckDB
	sentinel := errors.New("explicit build failed")
	stubStartupCacheBuild(t, func(context.Context, startupCacheBuildIntent) error {
		return sentinel
	})

	engine, _, outcome, err := openDaemonAnalyticsEngine(
		t.Context(), c, s, startupCacheBuildIntentDefault,
	)
	if engine != nil {
		_ = engine.Close()
	}

	require.ErrorIs(t, err, sentinel)
	assert.Equal(t, startupCacheBuildOutcomeFatal, outcome)
}

func openTestDaemonAnalyticsStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c := lifecycleTestConfig(t.TempDir())
	s := testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
	return c, s
}

func stubBuildCacheSubprocess(
	t *testing.T,
	fn func(context.Context, bool) error,
) {
	t.Helper()
	old := buildCacheSubprocessForRun
	buildCacheSubprocessForRun = fn
	t.Cleanup(func() { buildCacheSubprocessForRun = old })
}

func stubStartupCacheBuild(
	t *testing.T,
	fn func(context.Context, startupCacheBuildIntent) error,
) {
	t.Helper()
	old := buildStartupCacheSubprocessForRun
	buildStartupCacheSubprocessForRun = fn
	t.Cleanup(func() { buildStartupCacheSubprocessForRun = old })
}

func TestStoreAPIAdapterServesSourceStatus(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	source, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")
	require.NoError(s.UpdateSourceDisplayName(source.ID, "Alice"), "set display name")
	require.NoError(s.UpdateSourceSyncCursor(source.ID, "history-1"), "set sync cursor")

	completedID, err := s.StartSync(source.ID, "full")
	require.NoError(err, "start sync")
	require.NoError(s.UpdateSyncCheckpoint(completedID, &store.Checkpoint{
		MessagesProcessed: 3,
		MessagesAdded:     2,
		MessagesUpdated:   1,
	}), "update checkpoint")
	require.NoError(s.CompleteSync(completedID, "history-2"), "complete sync")

	adapter := &storeAPIAdapter{store: s}
	srv := api.NewServer(
		&config.Config{Server: config.ServerConfig{APIPort: 8080}},
		adapter,
		nil,
		slog.New(slog.DiscardHandler),
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=gmail", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())

	var resp api.SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 1, "sources")

	got := resp.Sources[0]
	assert.Equal(source.ID, got.ID, "ID")
	assert.Equal("gmail", got.SourceType, "SourceType")
	assert.Equal("alice@example.com", got.Identifier, "Identifier")
	require.NotNil(got.DisplayName, "DisplayName")
	assert.Equal("Alice", *got.DisplayName, "DisplayName")
	assert.Nil(got.ActiveSync, "ActiveSync")
	require.NotNil(got.LatestSync, "LatestSync")
	assert.Equal(completedID, got.LatestSync.ID, "LatestSync.ID")
	require.NotNil(got.LastSuccessfulSync, "LastSuccessfulSync")
	assert.Equal(completedID, got.LastSuccessfulSync.ID, "LastSuccessfulSync.ID")
	assert.Equal(store.SyncStatusCompleted, got.LastSuccessfulSync.Status, "LastSuccessfulSync.Status")
}

func TestStoreAPIAdapterRunCLISyncDefersPacking(t *testing.T) {
	tests := []struct {
		name           string
		predecessorErr error
	}{
		{name: "success"},
		{name: "failure", predecessorErr: errors.New("sync subprocess failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newAttachmentMaintenanceFixture(t)
			hash := f.addLoose([]byte("CLI sync attachment payload"))
			adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
			var events []api.CLISyncEvent
			runnerCalls := 0

			err := adapter.runCLISyncWithRunner(
				t.Context(),
				api.CLISyncRequest{Email: "alice@example.com"},
				func(event api.CLISyncEvent) error {
					events = append(events, event)
					return nil
				},
				func(_ context.Context, args []string, _ func(string, string) error) error {
					runnerCalls++
					assert.Equal([]string{"sync", "--", "alice@example.com"}, args)
					assert.Nil(f.packedEntry(hash), "packing must follow subprocess success")
					return tt.predecessorErr
				},
			)

			if tt.predecessorErr != nil {
				require.ErrorIs(err, tt.predecessorErr)
			} else {
				require.NoError(err)
			}
			assert.Equal(1, runnerCalls)
			assert.Nil(f.packedEntry(hash))
			assert.NotContains(f.logs.String(), "automatic attachment maintenance complete")
			assert.Empty(events)
			assert.True(f.maintenance.packPending.Load())
		})
	}
}

func TestCLISyncSubprocessArgs(t *testing.T) {
	assert.Equal(t, []string{"sync", "--recover-expired-history", "--source-id", "42"}, cliSyncSubprocessArgs(api.CLISyncRequest{RecoverExpiredHistory: true, SourceID: 42, SourceIDSet: true}))
	assert := assert.New(t)
	assert.Equal(
		[]string{"sync", "--folder", "INBOX", "--folder", "Archive", "--skip-folder", "Trash", "--", "alice@example.com"},
		cliSyncSubprocessArgs(api.CLISyncRequest{
			Email:       "alice@example.com",
			Folders:     []string{"INBOX", "Archive"},
			SkipFolders: []string{"Trash"},
		}),
	)
	assert.Equal(
		[]string{"sync", "--folder", "Folder,With,Comma", "--", "alice@example.com"},
		cliSyncSubprocessArgs(api.CLISyncRequest{
			Email:   "alice@example.com",
			Folders: []string{"Folder,With,Comma"},
		}),
	)
	assert.Equal(
		[]string{"sync", "--folder", "Path\\To\\File", "--skip-folder", "Fold,er", "--", "alice@example.com"},
		cliSyncSubprocessArgs(api.CLISyncRequest{
			Email:       "alice@example.com",
			Folders:     []string{"Path\\To\\File"},
			SkipFolders: []string{"Fold,er"},
		}),
	)
	assert.Equal([]string{"sync-full", "--", "-reader@example.org"},
		cliSyncSubprocessArgs(api.CLISyncRequest{Full: true, Email: "-reader@example.org"}))
	assert.Equal(
		[]string{"sync-full", "--query", "label:example", "--noresume", "--before", "2024-03-01", "--after", "2024-01-01", "--limit", "2"},
		cliSyncSubprocessArgs(api.CLISyncRequest{
			Full: true, Query: "label:example", NoResume: true, Before: "2024-03-01", After: "2024-01-01", Limit: 2,
		}),
	)
}

func TestCLISyncSubprocessArgsIncludesExactSourceID(t *testing.T) {
	assert.Equal(t,
		[]string{"sync", "--source-id", "42"},
		cliSyncSubprocessArgs(api.CLISyncRequest{SourceID: 42, SourceIDSet: true}),
	)
	assert.Equal(t,
		[]string{"sync-full", "--source-id", "42", "--sync-operation-id", "operation-1"},
		cliSyncSubprocessArgs(api.CLISyncRequest{
			Full: true, SourceID: 42, SourceIDSet: true, OperationID: "operation-1",
		}),
	)
}

func testDaemonCLIRunCannotUseServerRemoteDeleteConfigOrEnvironment(t *testing.T, binaryPath string) {
	t.Helper()
	cfg := testConfigValue()
	cfgFile := ""
	homeDir := ""
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)

	savedResolver := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return binaryPath, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = savedResolver })

	dataDir := t.TempDir()
	configPath := filepath.Join(dataDir, "config.toml")
	configContents := fmt.Sprintf(`[data]
data_dir = %q

[server]
api_key = %q

[deletion]
remote_enabled = true
`, dataDir, "boundary-secret")
	require.NoError(os.WriteFile(configPath, []byte(configContents), 0o600))
	serverCfg, err := config.Load(configPath, "")
	require.NoError(err)

	savedCfg, savedCfgFile, savedHomeDir, savedUseLocal := cfg, cfgFile, homeDir, useLocal
	cfg, cfgFile, homeDir, useLocal = serverCfg, configPath, "", false
	t.Cleanup(func() {
		cfg, cfgFile, homeDir, useLocal = savedCfg, savedCfgFile, savedHomeDir, savedUseLocal
	})
	t.Setenv(remoteDeleteEnvVar, "1")

	st := testutil.NewSQLiteTestStoreAt(t, serverCfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "boundary@example.invalid")
	require.NoError(err)

	manager, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("daemon consent boundary", []string{"remote-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})
	require.NoError(manager.SaveManifest(manifest))

	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: serverCfg,
		Store:  &storeAPIAdapter{store: st, config: serverCfg, options: invocationOptions{cfgFile: configPath}},
		Logger: slog.New(slog.DiscardHandler),
	})
	body, err := json.Marshal(api.CLIRunRequest{
		Args: []string{"delete-staged", "--yes", manifest.ID},
	})
	require.NoError(err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "boundary-secret")
	response := httptest.NewRecorder()

	daemon.Router().ServeHTTP(response, request)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var events []api.CLIRunEvent
	decoder := json.NewDecoder(response.Body)
	for decoder.More() {
		var event api.CLIRunEvent
		require.NoError(decoder.Decode(&event))
		events = append(events, event)
	}
	require.Len(events, 3, response.Body.String())
	blocked := "remote deletion is gated; set [deletion] remote_enabled = true in the invoking CLI's config.toml for durable consent; one-command alternative: " +
		remoteDeleteEnvVar + "=1"
	var stdout, stderr, subprocessError string
	for _, event := range events {
		switch event.Type {
		case "stdout":
			stdout += event.Data
		case "stderr":
			stderr += event.Data
		case "error":
			subprocessError = event.Error
		}
	}
	assert.Contains(stdout, "Deletion Summary:\n")
	assert.Equal("Error: "+blocked+"\n", stderr)
	assert.Equal(cliSubprocessExitSentinel, subprocessError)
	assert.FileExists(filepath.Join(manager.PendingDir(), manifest.ID+".json"))
	assert.NoFileExists(filepath.Join(manager.InProgressDir(), manifest.ID+".json"))
}

func TestStoreAPIAdapterCanceledSyncOperationIsFailed(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	_, err := f.Store.CreateSyncOperation(f.Source.ID, "operation-1")
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	adapter := &storeAPIAdapter{store: f.Store}

	err = adapter.runCLISyncOperationWithRunner(
		ctx,
		api.CLISyncRequest{Full: true, OperationID: "operation-1"},
		nil,
		func(context.Context, []string, func(string, string) error) error { return nil },
	)

	require.ErrorIs(err, context.Canceled)
	op, err := f.Store.GetSyncOperation("operation-1")
	require.NoError(err)
	assert.Equal("failed", op.Status)
	assert.False(op.StartedAt.Valid)
	assert.True(op.FinishedAt.Valid)
	assert.Empty(op.Runs)
}

func TestStoreAPIAdapterInterruptedSyncOperationIsFailed(t *testing.T) {
	f := storetest.New(t)
	_, err := f.Store.CreateSyncOperation(f.Source.ID, "operation-1")
	require.NoError(t, err)
	adapter := &storeAPIAdapter{store: f.Store}
	var events []api.CLISyncEvent
	err = adapter.runCLISyncOperationWithRunner(t.Context(), api.CLISyncRequest{Full: true, OperationID: "operation-1"}, func(event api.CLISyncEvent) error {
		events = append(events, event)
		return nil
	}, func(_ context.Context, _ []string, emit func(string, string) error) error {
		require.NoError(t, emit("outcome", "interrupted"))
		return errors.New(cliSubprocessExitSentinel)
	})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Equal(t, []api.CLISyncEvent{{Type: "outcome", Data: "interrupted"}}, events)
	op, err := f.Store.GetSyncOperation("operation-1")
	require.NoError(t, err)
	assert.Equal(t, "failed", op.Status)
}

type interruptedSyncAdapter struct{ *storeAPIAdapter }

func (a interruptedSyncAdapter) RunCLISync(ctx context.Context, req api.CLISyncRequest, emit func(api.CLISyncEvent) error) error {
	return a.runCLISyncOperationWithRunner(ctx, req, emit, func(ctx context.Context, args []string, emit func(string, string) error) error {
		return classifyDaemonCLIWaitErr(helperProcessCommand(ctx, "interrupted").Run(), args, emit)
	})
}

func TestInterruptedSyncStreamFailsWithoutOutcomeHandling(t *testing.T) {
	f := storetest.New(t)
	adapter := interruptedSyncAdapter{&storeAPIAdapter{store: f.Store}}
	srv := api.NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, adapter, nil, slog.New(slog.DiscardHandler))
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: httpServer.URL, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	err = client.RunCLISync(t.Context(), daemonclient.CLISyncRequest{Full: true}, func(string, string) error { return nil })
	require.ErrorContains(t, err, cliSubprocessExitSentinel)
}

func TestStoreAPIAdapterFinalizesSyncOperationAfterRunnerReturns(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	_, err := f.Store.CreateSyncOperation(f.Source.ID, "operation-1")
	require.NoError(err)
	adapter := &storeAPIAdapter{store: f.Store}

	err = adapter.runCLISyncOperationWithRunner(
		t.Context(),
		api.CLISyncRequest{Full: true, OperationID: "operation-1"},
		nil,
		func(context.Context, []string, func(string, string) error) error {
			runID, err := f.Store.StartSyncOperation(t.Context(), f.Source.ID, "operation-1")
			require.NoError(err)
			require.NoError(f.Store.CompleteSyncContext(t.Context(), runID, "cursor"))
			op, err := f.Store.GetSyncOperation("operation-1")
			require.NoError(err)
			assert.Equal("running", op.Status)
			return nil
		},
	)

	require.NoError(err)
	op, err := f.Store.GetSyncOperation("operation-1")
	require.NoError(err)
	assert.Equal("done", op.Status)
}

func TestStoreAPIAdapterRunCLICommandDefersPackingForAllowlistedCommands(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		predecessorErr error
		wantPending    bool
	}{
		{
			name:        "allowlisted success",
			args:        []string{importMboxCommand, "archive.mbox"},
			wantPending: true,
		},
		{
			name: "unrelated success",
			args: []string{"remove-account", "alice@example.com"},
		},
		{
			name:           "allowlisted failure",
			args:           []string{"sync-teams", "alice@example.com"},
			predecessorErr: errors.New("command subprocess failed"),
			wantPending:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newAttachmentMaintenanceFixture(t)
			hash := f.addLoose([]byte("generic CLI attachment payload"))
			adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
			var events []api.CLIRunEvent
			runnerCalls := 0

			err := adapter.runCLICommandWithRunner(
				t.Context(),
				api.CLIRunRequest{Args: tt.args, Env: map[string]string{"TEST": "value"}, Cwd: "/tmp"},
				func(event api.CLIRunEvent) error {
					events = append(events, event)
					return nil
				},
				func(
					_ context.Context,
					args []string,
					env map[string]string,
					cwd string,
					_ func(string, string) error,
				) error {
					runnerCalls++
					assert.Equal(tt.args, args)
					assert.Equal(map[string]string{"TEST": "value"}, env)
					assert.Equal("/tmp", cwd)
					assert.Nil(f.packedEntry(hash), "packing must follow subprocess success")
					return tt.predecessorErr
				},
			)

			if tt.predecessorErr != nil {
				require.ErrorIs(err, tt.predecessorErr)
			} else {
				require.NoError(err)
			}
			assert.Equal(1, runnerCalls)
			assert.Nil(f.packedEntry(hash))
			assert.Empty(events)
			assert.Equal(tt.wantPending, f.maintenance.packPending.Load())
		})
	}
}

func TestStoreAPIAdapterRunCLIRepairMessageUsesDedicatedLocalArgv(t *testing.T) {
	tests := []struct {
		name string
		req  api.CLIRepairMessageRequest
		want []string
	}{
		{
			name: "repair",
			req:  api.CLIRepairMessageRequest{Reference: "gmail-42", SourceID: 7},
			want: []string{"repair-message", "--local", "--source-id", "7", "--", "gmail-42"},
		},
		{
			name: "hyphen-prefixed reference stays positional",
			req:  api.CLIRepairMessageRequest{Reference: "--audit"},
			want: []string{"repair-message", "--local", "--", "--audit"},
		},
		{
			name: "whole archive audit json",
			req:  api.CLIRepairMessageRequest{Audit: true, JSON: true},
			want: []string{"repair-message", "--local", "--audit", "--json"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var gotArgs []string
			var events []api.CLIRepairMessageEvent
			adapter := &storeAPIAdapter{}
			err := adapter.runCLIRepairMessageWithRunner(t.Context(), test.req, func(event api.CLIRepairMessageEvent) error {
				events = append(events, event)
				return nil
			}, func(_ context.Context, args []string, emit func(string, string) error) error {
				gotArgs = append([]string(nil), args...)
				return emit("stdout", "line\n")
			})

			require.NoError(t, err)
			assert.Equal(t, test.want, gotArgs)
			assert.Equal(t, []api.CLIRepairMessageEvent{{Type: "stdout", Data: "line\n"}}, events)
		})
	}
}

func TestStoreAPIAdapterRunCLIRepairMessageDefersPacking(t *testing.T) {
	for _, audit := range []bool{false, true} {
		t.Run(fmt.Sprintf("audit=%v", audit), func(t *testing.T) {
			f := newAttachmentMaintenanceFixture(t)
			hash := f.addLoose([]byte("repair attachment"))
			adapter := &storeAPIAdapter{attachmentMaintenance: f.maintenance}
			err := adapter.runCLIRepairMessageWithRunner(t.Context(), api.CLIRepairMessageRequest{Audit: audit}, nil,
				func(context.Context, []string, func(string, string) error) error { return nil })
			require.NoError(t, err)
			assert.Nil(t, f.packedEntry(hash))
			assert.Equal(t, !audit, f.maintenance.packPending.Load())
		})
	}
}

func TestStoreAPIAdapterRunCLIRepairMessagePropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	adapter := &storeAPIAdapter{}
	err := adapter.runCLIRepairMessageWithRunner(ctx, api.CLIRepairMessageRequest{Audit: true}, nil,
		func(ctx context.Context, _ []string, _ func(string, string) error) error {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		})
	require.ErrorIs(t, err, context.Canceled)
}

func TestStoreAPIAdapterAppendsServerOwnedGrantDecision(t *testing.T) {
	adapter := &storeAPIAdapter{}
	req := api.CLIRunRequest{
		Args:         []string{"add-account", "--readonly", "--", "-reader@example.org"},
		GrantDecided: true,
	}
	var gotArgs []string

	err := adapter.runCLICommandWithRunner(
		t.Context(), req, nil,
		func(
			_ context.Context,
			args []string,
			_ map[string]string,
			_ string,
			_ func(string, string) error,
		) error {
			gotArgs = args
			return nil
		},
	)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"add-account", "--grant-decided=true", "--readonly", "--", "-reader@example.org",
	}, gotArgs)
	assert.Equal(t, []string{"add-account", "--readonly", "--", "-reader@example.org"}, req.Args,
		"server injection must not mutate caller-owned args")
}

func TestStoreAPIAdapterInterceptsExplicitRepackInDaemonParent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newAttachmentMaintenanceFixture(t)
	oldPackID := f.makeZeroLivePack([]byte("explicit parent repack dead bytes"))
	adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
	var events []api.CLIRunEvent

	err := adapter.runCLICommandWithRunner(
		t.Context(), api.CLIRunRequest{Args: []string{"repack-attachments"}},
		func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		},
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			require.FailNow("explicit repack must never spawn a child process")
			return nil
		},
	)

	require.NoError(err)
	has, err := f.store.HasPackRecordContext(t.Context(), oldPackID)
	require.NoError(err)
	assert.False(has)
	require.Len(events, 1)
	assert.Equal("stdout", events[0].Type)
	assert.Contains(events[0].Data, "removed 1 old pack(s)")
}

func TestStoreAPIAdapterRejectsExplicitRepackInLooseAttachmentMode(t *testing.T) {
	f := newAttachmentMaintenanceFixture(t)
	f.maintenance.packCreationEnabled = false
	adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}

	err := adapter.runCLICommandWithRunner(
		t.Context(), api.CLIRunRequest{Args: []string{"repack-attachments"}},
		nil,
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			require.FailNow(t, "disabled repack must never spawn a child process")
			return nil
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "[data].loose_attachments")
}

func TestStoreAPIAdapterExplicitRepackAcceptsLoggingPassthroughFlags(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newAttachmentMaintenanceFixture(t)
	oldPackID := f.makeZeroLivePack([]byte("explicit repack with root logging flags"))
	adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}

	err := adapter.runCLICommandWithRunner(
		t.Context(), api.CLIRunRequest{Args: []string{
			"repack-attachments", "--log-level=debug", "--log-sql",
			"--log-sql-slow-ms=250", "--verbose",
		}}, nil,
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			require.FailNow("explicit repack with root flags must still run in the daemon parent")
			return nil
		},
	)

	require.NoError(err)
	has, err := f.store.HasPackRecordContext(t.Context(), oldPackID)
	require.NoError(err)
	assert.False(has)
}

func TestRepackAttachmentsParentArgsAllowed(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{name: "none", want: true},
		{name: "forwarded logging", args: []string{
			"--log-level=debug", "--log-sql", "--log-sql-slow-ms=250", "--verbose",
		}, want: true},
		{name: "non-integer slow query threshold", args: []string{"--log-sql-slow-ms=soon"}},
		{name: "non-forwarded root flag", args: []string{"--config=/tmp/config.toml"}},
		{name: "command-specific flag", args: []string{"--target-size=1024"}},
		{name: "positional argument", args: []string{"unexpected"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, repackAttachmentsParentArgsAllowed(tt.args))
		})
	}
}

func TestStoreAPIAdapterRepackAfterSuccessfulRemovalOnly(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		predecessorErr error
		wantRemoved    bool
	}{
		{name: "successful account removal", args: []string{"remove-account", "alice@example.com", "--yes"}, wantRemoved: true},
		{name: "failed account removal", args: []string{"remove-account", "alice@example.com", "--yes"}, predecessorErr: errors.New("remove failed")},
		{name: "successful excluded media purge", args: []string{"purge-excluded-media", "--yes"}, wantRemoved: true},
		{name: "successful garbage collection", args: []string{"gc", "--yes"}, wantRemoved: true},
		{name: "dry run is not a removal", args: []string{"purge-excluded-media", "--dry-run"}},
		{name: "unconfirmed purge is not a removal", args: []string{"purge-excluded-media"}},
		{name: "failed excluded media purge", args: []string{"purge-excluded-media", "--yes"}, predecessorErr: errors.New("purge failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newAttachmentMaintenanceFixture(t)
			oldPackID := f.makeZeroLivePack([]byte("post removal dead bytes"))
			adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
			runnerCalls := 0

			err := adapter.runCLICommandWithRunner(
				t.Context(),
				api.CLIRunRequest{Args: tt.args},
				nil,
				func(context.Context, []string, map[string]string, string, func(string, string) error) error {
					runnerCalls++
					return tt.predecessorErr
				},
			)
			if tt.predecessorErr != nil {
				require.ErrorIs(err, tt.predecessorErr)
			} else {
				require.NoError(err)
			}
			assert.Equal(1, runnerCalls)
			has, hasErr := f.store.HasPackRecordContext(t.Context(), oldPackID)
			require.NoError(hasErr)
			assert.Equal(!tt.wantRemoved, has)
		})
	}
}

func TestStoreAPIAdapterPostRemovalRepackWarningPreservesSuccess(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	maintenance, _ := newFailingAttachmentMaintenance(t)
	adapter := &storeAPIAdapter{store: maintenance.store, attachmentMaintenance: maintenance}
	var events []api.CLIRunEvent

	err := adapter.runCLICommandWithRunner(
		t.Context(), api.CLIRunRequest{Args: []string{"remove-account", "alice@example.com", "--yes"}},
		func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		},
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			return nil
		},
	)

	require.NoError(err)
	require.Len(events, 1)
	assert.Equal("stderr", events[0].Type)
	assert.Contains(events[0].Data, "repack-attachments")
}

func TestStoreAPIAdapterPostRemovalRepackCancellationPreservesSuccess(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newAttachmentMaintenanceFixture(t)
	oldPackID := f.makeZeroLivePack([]byte("canceled post-removal repack remains retryable"))
	adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
	ctx, cancel := context.WithCancel(t.Context())
	var events []api.CLIRunEvent

	err := adapter.runCLICommandWithRunner(
		ctx, api.CLIRunRequest{Args: []string{"remove-account", "alice@example.com", "--yes"}},
		func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		},
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			cancel()
			return nil
		},
	)

	require.NoError(err, "maintenance cancellation cannot erase committed removal success")
	assert.Empty(events, "cancellation is informational, not a streamed warning")
	has, err := f.store.HasPackRecordContext(t.Context(), oldPackID)
	require.NoError(err)
	assert.True(has, "canceled cleanup remains inventoried for retry")
	assert.Contains(f.logs.String(), "automatic attachment repack canceled")
}

func TestStoreAPIAdapterExplicitRepackCancellationFailsFast(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newAttachmentMaintenanceFixture(t)
	oldPackID := f.makeZeroLivePack([]byte("explicit canceled repack is fail-fast"))
	adapter := &storeAPIAdapter{store: f.store, attachmentMaintenance: f.maintenance}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := adapter.runCLICommandWithRunner(
		ctx, api.CLIRunRequest{Args: []string{"repack-attachments"}}, nil,
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			require.FailNow("explicit repack must never spawn a child process")
			return nil
		},
	)

	require.ErrorIs(err, context.Canceled)
	has, getErr := f.store.HasPackRecordContext(t.Context(), oldPackID)
	require.NoError(getErr)
	assert.True(has, "fail-fast cancellation leaves physical inventory untouched")
}

func TestStoreAPIAdapterServesCLIInitDB(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	adapter := &storeAPIAdapter{store: s}
	srv := api.NewServer(
		&config.Config{
			Identity: config.IdentityConfig{Addresses: []string{"alice@example.com"}},
			Server:   config.ServerConfig{APIPort: 8080},
		},
		adapter,
		nil,
		slog.New(slog.DiscardHandler),
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/init-db", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())

	var resp struct {
		Notice string `json:"notice"`
		Stats  struct {
			TotalMessages int64 `json:"total_messages"`
			TotalAccounts int64 `json:"total_accounts"`
		} `json:"stats"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Contains(resp.Notice, "legacy [identity] config", "migration notice")
	assert.Equal(int64(0), resp.Stats.TotalMessages, "messages")
	assert.Equal(int64(0), resp.Stats.TotalAccounts, "accounts")
}

func TestStoreAPIAdapterServesCLIDeleteDeduped(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	keepID := f.CreateMessage("keep")
	dropID := f.CreateMessage("drop")
	_, err := f.Store.MergeDuplicates(t.Context(), keepID, []int64{dropID}, "batch-a")
	require.NoError(err, "merge duplicate")

	adapter := &storeAPIAdapter{store: f.Store}
	srv := api.NewServer(
		&config.Config{Server: config.ServerConfig{APIPort: 8080}},
		adapter,
		nil,
		slog.New(slog.DiscardHandler),
	)

	planReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped/plan",
		strings.NewReader(`{"batch_ids":["batch-a"]}`),
	)
	planReq.Header.Set("Content-Type", "application/json")
	planResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(planResp, planReq)

	require.Equal(http.StatusOK, planResp.Code, "plan body: %s", planResp.Body.String())
	var plan struct {
		Total      int64 `json:"total"`
		BatchCount int64 `json:"batch_count"`
		Batches    []struct {
			ID    string `json:"id"`
			Count int64  `json:"count"`
		} `json:"batches"`
	}
	require.NoError(json.NewDecoder(planResp.Body).Decode(&plan), "decode plan")
	assert.Equal(int64(1), plan.Total, "plan total")
	assert.Equal(int64(1), plan.BatchCount, "plan batch count")
	require.Len(plan.Batches, 1, "plan batches")

	executeReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped",
		strings.NewReader(`{
			"batch_ids":["batch-a"],
			"no_backup": true,
			"expected_total": 1,
			"expected_batch_count": 1,
			"expected_batches": [{"id":"batch-a", "count":1}]
		}`),
	)
	executeReq.Header.Set("Content-Type", "application/json")
	executeResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(executeResp, executeReq)

	require.Equal(http.StatusOK, executeResp.Code, "execute body: %s", executeResp.Body.String())
	var executed struct {
		Deleted    int64 `json:"deleted"`
		BatchCount int64 `json:"batch_count"`
	}
	require.NoError(json.NewDecoder(executeResp.Body).Decode(&executed), "decode execute")
	assert.Equal(int64(1), executed.Deleted, "deleted")
	assert.Equal(int64(1), executed.BatchCount, "execute batch count")
}

// TestSetupVectorFeatures_Disabled verifies that when
// cfg.Vector.Enabled is false, setupVectorFeatures returns (nil, nil)
// regardless of build tag. Runs under both tagged and untagged builds.
func TestSetupVectorFeatures_Disabled(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Vector.Enabled = false

	vf, err := setupVectorFeatures(testCtx, nil, "", false)
	require.NoError(t, err, "setupVectorFeatures")
	assert.Nil(t, vf, "setupVectorFeatures should be nil when disabled")
}

func TestRunScheduledGmailSync_ReauthGuidance(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	for _, tc := range []struct {
		name, scope, flags string
	}{
		{"default", oauth.ScopeGmailModify, ""},
		{"readonly", oauth.ScopeGmailReadonly, " --readonly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			// An expired token without a refresh token fails locally, without
			// contacting Google or opening an authorization flow.
			tokenPath, restore := seedTokenEnv(t, fmt.Sprintf(`{"access_token":"expired","expiry":"2000-01-01T00:00:00Z","scopes":[%q]}`, tc.scope))
			defer restore()
			cfg = testConfigValue()
			cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
			mgr, err := oauth.NewManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: cfg.OAuth.ClientSecrets}, cfg.TokensDir(), config.OAuthTokenCommands{}, logger, oauth.Scopes)
			require.NoError(err)
			scheduledCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			_, err = runScheduledGmailSync(scheduledCtx, scopeEscalationAccount, nil, nil,
				func(ctx context.Context, _ string) (*oauth.Manager, error) { return mgr, nil }, invocationFromContext(scheduledCtx))
			require.Error(err)
			assert.Contains(err.Error(), "msgvault add-account user@example.com"+tc.flags+" --force")
			assert.Contains(err.Error(), "msgvault add-account user@example.com"+tc.flags+" --headless")
		})
	}
}

func TestDaemonGmailClientUsesSourceCredentialsWithoutScopeUpgrade(t *testing.T) {
	// Credential fixtures set process environment; keep these cases sequential.
	t.Run("named OAuth app", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tokenPath, restore := seedTokenEnv(t, fmt.Sprintf(`{"access_token":"synthetic-access","expiry":"2099-01-01T00:00:00Z","scopes":[%q]}`, oauth.ScopeGmailReadonly))
		defer restore()
		cfg := testConfigValue()
		logger := testLoggerValue()
		cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		before, err := os.ReadFile(tokenPath)
		require.NoError(err)
		cfg.OAuth.Apps = map[string]config.OAuthApp{"archive": {ClientSecrets: cfg.OAuth.ClientSecrets}}
		source := &store.Source{SourceType: "gmail", Identifier: scopeEscalationAccount, OAuthApp: sql.NullString{String: "archive", Valid: true}}
		var selected string
		client, _, err := newDaemonGmailClient(ctx, source.Identifier, source, func(ctx context.Context, app string) (*oauth.Manager, error) {
			selected = app
			return oauth.NewManagerWithCredentials(t.Context(), config.OAuthApp{ClientSecrets: cfg.OAuth.Apps[app].ClientSecrets}, cfg.TokensDir(), config.OAuthTokenCommands{}, logger, oauth.Scopes)
		}, invocationFromContext(ctx), oauth.Scopes)
		require.NoError(err)
		t.Cleanup(func() { _ = client.Close() })
		assert.Equal("archive", selected)
		after, err := os.ReadFile(tokenPath)
		require.NoError(err)
		assert.Equal(before, after, "reading a profile must not upgrade the stored grant")
	})
	t.Run("named service account", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		cfg := testConfigValue()
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		// A missing source-bound key fails locally. It must never fall back to
		// the otherwise configured interactive OAuth app or open authorization.
		cfg.OAuth.Apps = map[string]config.OAuthApp{"delegated": {ServiceAccountKey: filepath.Join(t.TempDir(), "missing-key.json")}}
		source := &store.Source{SourceType: "gmail", Identifier: scopeEscalationAccount, OAuthApp: sql.NullString{String: "delegated", Valid: true}}
		called := false
		client, _, err := newDaemonGmailClient(ctx, source.Identifier, source, func(ctx context.Context, _ string) (*oauth.Manager, error) {
			called = true
			return nil, errors.New("unexpected OAuth fallback")
		}, invocationFromContext(ctx), oauth.Scopes)
		require.ErrorContains(err, "service account")
		credentialErr, ok := errors.AsType[*provideridentity.GmailCredentialError](err)
		require.True(ok)
		assert.Contains(credentialErr.Remediation(), "service_account_key")
		assert.Nil(client)
		assert.False(called)
	})
}

// sourceNeedsSignInAfter records a sync that failed with syncErr and reports
// whether the API then says the Gmail source needs a sign-in.
func sourceNeedsSignInAfter(t *testing.T, cfg *config.Config, tokenPath string, syncErr error) bool {
	t.Helper()
	hourAgo := time.Now().Add(-time.Hour)
	if err := os.Chtimes(tokenPath, hourAgo, hourAgo); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", scopeEscalationAccount)
	require.NoError(t, err)
	require.NoError(t, st.RecordNotStartedSync(t.Context(), source.ID, syncErr.Error()))
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var status api.SourceStatusResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &status))
	require.Len(t, status.Sources, 1)
	return status.Sources[0].NeedsSignIn
}

func TestDaemonGmailClientCredentialFailures(t *testing.T) {
	// Token fixtures set process environment; keep these cases sequential.
	for _, tc := range []struct {
		name, providerCode, remediation, tokenJSON string
		removeToken                                bool
	}{
		{"missing token", "", "msgvault add-account", "", true},
		{"revoked token", "invalid_grant", "expired or been revoked", "", false},
		{"expired without refresh token", "", "expired or been revoked", `{"access_token":"expired","expiry":"2000-01-01T00:00:00Z"}`, false},
		{"malformed file token", "", "expired or been revoked", "{", false},
		{"unexpected provider error", "server_error", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			tokenJSON := tc.tokenJSON
			if tokenJSON == "" {
				tokenJSON = `{"access_token":"expired","refresh_token":"synthetic-refresh","expiry":"2000-01-01T00:00:00Z"}`
			}
			tokenPath, restore := seedTokenEnv(t, tokenJSON)
			defer restore()
			cfg := testConfigValue()
			cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"error":%q,"error_description":"synthetic-secret-token"}`, tc.providerCode)
			}))
			t.Cleanup(provider.Close)
			var secrets map[string]map[string]any
			require.NoError(json.Unmarshal([]byte(fakeClientSecrets), &secrets))
			secrets["installed"]["token_uri"] = provider.URL
			encoded, err := json.Marshal(secrets)
			require.NoError(err)
			require.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, encoded, 0600))
			if tc.removeToken {
				require.NoError(os.Remove(tokenPath))
			}
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			source := &store.Source{SourceType: "gmail", Identifier: scopeEscalationAccount}
			client, _, err := newDaemonGmailClient(ctx, source.Identifier, source, oauthManagerCache(invocationFromContext(ctx)), invocationFromContext(ctx), oauth.Scopes)
			require.Error(err)
			assert.Nil(client)
			assert.Equal(tc.remediation != "", sourceNeedsSignInAfter(t, cfg, tokenPath, err))
			credentialErr, ok := errors.AsType[*provideridentity.GmailCredentialError](err)
			if tc.remediation == "" {
				assert.False(ok, "unexpected provider errors must remain internal")
				return
			}
			require.True(ok)
			assert.Contains(credentialErr.Remediation(), tc.remediation)
			assert.NotContains(credentialErr.Remediation(), "synthetic-secret-token")
		})
	}
	t.Run("missing OAuth configuration", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		cfg := &config.Config{}
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		source := &store.Source{SourceType: "gmail", Identifier: "owner@example.test"}
		client, _, err := newDaemonGmailClient(ctx, source.Identifier, source, oauthManagerCache(invocationFromContext(ctx)), invocationFromContext(ctx), oauth.Scopes)
		require.Error(err)
		assert.Nil(client)
		credentialErr, ok := errors.AsType[*provideridentity.GmailCredentialError](err)
		require.True(ok)
		assert.Contains(credentialErr.Remediation(), "OAuth app and client-secrets file")
	})
}

// TestRunScheduledIMAPSync_NoCredentials verifies that the IMAP path
// in runScheduledSync is reachable — i.e. an IMAP source row makes the
// dispatcher build an IMAP client and surface a credentials error,
// rather than the misleading "oauth2: token expired and refresh token
// is not set" message reported in #329.
func TestRunScheduledIMAPSync_NoCredentials(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(cfg.Data.DataDir, "msgvault.db"))

	const imapID = "imaps://user@example.com@imap.example.com:993"
	_, err := s.GetOrCreateSource("imap", imapID)
	require.NoError(err, "create imap source")

	// getOAuthMgr is only invoked on the Gmail path; fail loudly so
	// any wrong-path dispatch is obvious.
	getOAuthMgr := func(ctx context.Context, app string) (*oauth.Manager, error) {
		assert.Fail("Gmail OAuth manager unexpectedly requested for IMAP source", "app=%q", app)
		// Unreachable: the assert.Fail above already failed the test; the
		// return only satisfies the signature.
		return nil, nil //nolint:nilnil // unreachable guard, see comment above
	}

	err = runScheduledSync(testCtx, imapID, s, getOAuthMgr, invocationFromContext(testCtx))
	require.Error(err, "runScheduledSync(imap, no creds) want credentials error")
	msg := err.Error()
	assert.False(strings.Contains(msg, "refresh token") || strings.Contains(msg, "token may be expired"),
		"IMAP path produced Gmail-flavoured error %q — dispatch is still Gmail-only", msg)
	assert.True(strings.Contains(msg, "no credentials") || strings.Contains(msg, "IMAP"),
		"error %q does not mention IMAP credentials", msg)
}

// TestRunScheduledIMAPSync_DispatchByDisplayName verifies the daemon
// resolves IMAP sources when config.toml lists the account as a plain
// email — i.e. the lookup key matches the source's display_name rather
// than its imaps:// identifier. Regression: a previous version only
// matched against identifier, so config-driven scheduled syncs fell
// through to the Gmail OAuth path (#329).
func TestRunScheduledIMAPSync_DispatchByDisplayName(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(cfg.Data.DataDir, "msgvault.db"))

	const (
		imapID    = "imaps://user@example.com@imap.example.com:993"
		imapEmail = "user@example.com"
	)
	src, err := s.GetOrCreateSource("imap", imapID)
	require.NoError(err, "create imap source")
	require.NoError(s.UpdateSourceDisplayName(src.ID, imapEmail), "set display_name")

	getOAuthMgr := func(ctx context.Context, app string) (*oauth.Manager, error) {
		assert.Fail("Gmail OAuth manager unexpectedly requested for IMAP source", "app=%q", app)
		// Unreachable: the assert.Fail above already failed the test; the
		// return only satisfies the signature.
		return nil, nil //nolint:nilnil // unreachable guard, see comment above
	}

	// Pass the email (as config.toml `email = "..."` would supply it),
	// not the imaps:// identifier. Dispatch must still land on the
	// IMAP path; absence of credentials produces an IMAP-shaped error.
	err = runScheduledSync(testCtx, imapEmail, s, getOAuthMgr, invocationFromContext(testCtx))
	require.Error(err, "runScheduledSync(email, no creds) want IMAP credentials error")
	msg := err.Error()
	assert.False(strings.Contains(msg, "refresh token") || strings.Contains(msg, "token may be expired"),
		"dispatch fell through to Gmail path: %q", msg)
	assert.Contains(msg, "IMAP", "error %q does not mention IMAP — dispatch likely missed the source", msg)
}

// TestRunScheduledIMAPSync_DefaultIdentityIsDisplayName verifies the
// IMAP dispatch path writes the source's display_name (the email) as
// the default account identity — never the raw imaps:// identifier
// URL. Regression: a previous version passed src.Identifier, which
// would inject e.g. "imaps://user@host:993" into account_identities
// when the user had cleared their identities.
func TestRunScheduledIMAPSync_DefaultIdentityIsDisplayName(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(cfg.Data.DataDir, "msgvault.db"))

	// The server rejects the saved password, so buildAPIClient succeeds (the
	// client doesn't dial in its constructor) and ConfirmDefaultIdentity fires
	// before syncer.Full fails. An unreachable server would be retried for a minute.
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	host, port, err := net.SplitHostPort(addr)
	require.NoError(err, "split IMAP server address")
	const (
		imapID    = "imaps://user@example.com@127.0.0.1:1"
		imapEmail = "user@example.com"
	)
	src, err := s.GetOrCreateSource("imap", imapID)
	require.NoError(err, "create imap source")
	require.NoError(s.UpdateSourceDisplayName(src.ID, imapEmail), "set display_name")
	require.NoError(s.UpdateSourceSyncConfig(t.Context(), src.ID,
		fmt.Sprintf(`{"host":%q,"port":%s,"username":"user@example.com"}`, host, port),
	), "set sync_config")
	require.NoError(imaplib.SaveCredentials(cfg.TokensDir(), imapID, "wrong-password"), "save credentials")

	getOAuthMgr := func(ctx context.Context, app string) (*oauth.Manager, error) {
		assert.Fail("Gmail OAuth manager unexpectedly requested", "app=%q", app)
		// Unreachable: the assert.Fail above already failed the test; the
		// return only satisfies the signature.
		return nil, nil //nolint:nilnil // unreachable guard, see comment above
	}

	// What matters is that ConfirmDefaultIdentity ran with the display_name
	// before the login failed.
	err = runScheduledSync(testCtx, imapID, s, getOAuthMgr, invocationFromContext(testCtx))
	require.ErrorContains(err, "IMAP login")

	identities, err := s.ListAccountIdentities(src.ID)
	require.NoError(err, "ListAccountIdentities")
	require.NotEmpty(identities, "no identities written — ConfirmDefaultIdentity did not fire on the IMAP path")
	for _, id := range identities {
		if strings.HasPrefix(id.Address, "imaps://") ||
			strings.HasPrefix(id.Address, "imap://") ||
			strings.HasPrefix(id.Address, "imap+starttls://") {
			assert.Fail("identity is an IMAP URL — daemon polluted account_identities",
				"address=%q", id.Address)
		}
	}
	var foundEmail bool
	for _, id := range identities {
		if id.Address == imapEmail {
			foundEmail = true
			break
		}
	}
	assert.True(foundEmail, "identities = %+v, want one with Address=%q", identities, imapEmail)
}

// TestFindScheduledSyncSources verifies that the plural resolver returns
// ALL syncable source types for an identifier (imap + teams together),
// only the matching type for single-type identifiers, and an empty slice
// for unknown identifiers.
func TestFindScheduledSyncSources(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	// Unknown identifier returns empty slice (not nil), enabling the
	// Gmail token-first fallback in runScheduledSync.
	got, _, err := findScheduledSyncSources(t.Context(), s, "missing@example.com")
	require.NoError(err, "findScheduledSyncSources(missing)")
	assert.Empty(got, "findScheduledSyncSources(missing) should be empty")

	// An address that has BOTH an IMAP source (display_name lookup) and
	// a Teams source must return both, in stable order imap then teams.
	const (
		imapID      = "imaps://nat@host@imap.example.com:993"
		sharedEmail = "nat@x.com"
	)
	imapSrc, err := s.GetOrCreateSource("imap", imapID)
	require.NoError(err, "create imap source")
	require.NoError(s.UpdateSourceDisplayName(imapSrc.ID, sharedEmail), "set imap display_name")

	teamsSrc, err := s.GetOrCreateSource("teams", sharedEmail)
	require.NoError(err, "create teams source")

	got, _, err = findScheduledSyncSources(t.Context(), s, sharedEmail)
	require.NoError(err, "findScheduledSyncSources(imap+teams)")
	require.Len(got, 2, "findScheduledSyncSources(imap+teams) should return 2 sources")
	assert.Equal("imap", got[0].SourceType, "first source should be imap")
	assert.Equal(imapSrc.ID, got[0].ID, "first source ID")
	assert.Equal("teams", got[1].SourceType, "second source should be teams")
	assert.Equal(teamsSrc.ID, got[1].ID, "second source ID")

	// A gmail-only identifier returns exactly one gmail source.
	const gmailAddr = "g@x.com"
	gmailSrc, err := s.GetOrCreateSource("gmail", gmailAddr)
	require.NoError(err, "create gmail source")

	got, _, err = findScheduledSyncSources(t.Context(), s, gmailAddr)
	require.NoError(err, "findScheduledSyncSources(gmail)")
	require.Len(got, 1, "findScheduledSyncSources(gmail) should return 1 source")
	assert.Equal("gmail", got[0].SourceType, "source should be gmail")
	assert.Equal(gmailSrc.ID, got[0].ID, "gmail source ID")

	// Non-syncable types (mbox) are ignored; returns empty.
	const mboxAddr = "mbox-only@example.com"
	_, err = s.GetOrCreateSource("mbox", mboxAddr)
	require.NoError(err, "create mbox source")

	got, _, err = findScheduledSyncSources(t.Context(), s, mboxAddr)
	require.NoError(err, "findScheduledSyncSources(mbox-only)")
	assert.Empty(got, "findScheduledSyncSources(mbox-only) should be empty")

	// Discord schedules are keyed by exact guild ID. Display names are not
	// accepted because separate guilds may legitimately have the same name.
	discordA, err := s.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err, "create first Discord source")
	require.NoError(s.UpdateSourceDisplayName(discordA.ID, "Shared Guild"), "name first Discord source")
	discordB, err := s.GetOrCreateSource(sourceTypeDiscord, "223456789012345678")
	require.NoError(err, "create second Discord source")
	require.NoError(s.UpdateSourceDisplayName(discordB.ID, "Shared Guild"), "name second Discord source")

	got, _, err = findScheduledSyncSources(t.Context(), s, discordB.Identifier)
	require.NoError(err, "find Discord source by guild ID")
	require.Len(got, 1, "exact guild ID selects one Discord source")
	assert.Equal(discordB.ID, got[0].ID)

	got, _, err = findScheduledSyncSources(t.Context(), s, "Shared Guild")
	require.NoError(err, "do not resolve Discord source by display name")
	assert.Empty(got, "duplicate guild display names must not select an arbitrary source")
}

func TestScheduledSyncSkipsRetiredSourcesWithoutGmailFallback(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	retired, err := f.Store.GetOrCreateSource(sourceTypeGmail, "history@example.test")
	require.NoError(err)
	destination, err := f.Store.GetOrCreateSource(sourceTypeGmail, "current@example.test")
	require.NoError(err)
	_, err = f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID, IntoSourceID: destination.ID,
	})
	require.NoError(err)

	sources, retiredMatch, err := findScheduledSyncSources(t.Context(), f.Store, retired.Identifier)
	require.NoError(err)
	assert.Empty(sources)
	assert.True(retiredMatch)

	state := &invocation{cfg: &config.Config{}, logger: slog.New(slog.DiscardHandler)}
	ctx := withInvocation(t.Context(), state)
	err = runScheduledSync(ctx, retired.Identifier, f.Store, func(context.Context, string) (*oauth.Manager, error) {
		return nil, errors.New("retired source incorrectly reached Gmail fallback")
	}, state)
	assert.Same(scheduler.ErrDeferUntilNextTrigger, err, "retired source defers without entering the Gmail fallback")
}

func TestScheduledSyncSkipsRetiredLegacyGmailSourceWithoutFallback(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	retired, err := f.Store.GetOrCreateSource(sourceTypeGmail, "legacy-history@example.test")
	require.NoError(err)
	destination, err := f.Store.GetOrCreateSource(sourceTypeGmail, "legacy-current@example.test")
	require.NoError(err)
	_, err = f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID, IntoSourceID: destination.ID,
	})
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(
		t.Context(),
		f.Store.Rebind(`UPDATE sources SET source_type = '' WHERE id = ?`), retired.ID,
	)
	require.NoError(err)

	sources, retiredMatch, err := findScheduledSyncSources(t.Context(), f.Store, retired.Identifier)
	require.NoError(err)
	assert.Empty(sources)
	assert.True(retiredMatch, "legacy source type still marks the account as retired")

	state := &invocation{cfg: &config.Config{}, logger: slog.New(slog.DiscardHandler)}
	ctx := withInvocation(t.Context(), state)
	err = runScheduledSync(ctx, retired.Identifier, f.Store, func(context.Context, string) (*oauth.Manager, error) {
		return nil, errors.New("retired legacy source incorrectly reached Gmail fallback")
	}, state)
	assert.Same(scheduler.ErrDeferUntilNextTrigger, err, "retired legacy source defers without entering the Gmail fallback")
}

func TestScheduledTeamsImportOptionsApplyMediaPolicy(t *testing.T) {
	cfg := testConfigValue()

	oldConfig := cfg
	t.Cleanup(func() { cfg = oldConfig })
	enabled := true
	cfg = &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
		Teams: config.TeamsConfig{
			MediaScope: "direct",
			AccountsConfig: map[string]config.MediaAccountConfig{
				"user@example.com": {Media: &enabled, MaxMediaMB: 7},
			},
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	opts := scheduledTeamsImportOptions("user@example.com", cfg)
	assert.Equal(t, cfg.Teams.MediaPolicy("user@example.com"), opts.MediaPolicy)
	assert.Equal(t, cfg.AttachmentsDir(), opts.AttachmentsDir)
	assert.True(t, opts.IncludeChannels)
}

func TestRunScheduledSyncUsesSharedDiscordImporterAndRebuildsOnce(t *testing.T) {
	importErr := errors.New("synthetic Discord import failure")
	cacheErr := errors.New("synthetic cache failure")
	for _, tc := range []struct {
		name       string
		importErr  error
		rebuildErr error
		wantErr    error
	}{
		{"import failure", importErr, nil, importErr},
		{"cache failure", nil, cacheErr, cacheErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cfg := config.NewDefaultConfig()
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			state := invocationFromContext(testCtx)
			events := 0
			state.syncFailures = &telemetry.SyncFailures{Capture: func(string, map[string]any) error { events++; return nil }}
			st := storetest.New(t)
			source, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
			require.NoError(err)

			originalImport := importDiscordSourceForScheduledRun
			originalRebuild := rebuildCacheAfterScheduledSourceRun
			t.Cleanup(func() {
				importDiscordSourceForScheduledRun = originalImport
				rebuildCacheAfterScheduledSourceRun = originalRebuild
			})

			var imported []int64
			importDiscordSourceForScheduledRun = func(
				_ context.Context, gotStore *store.Store, gotSource *store.Source,
				deps discordCommandDeps, full bool, after time.Time, progress func(string),
			) (*discord.ImportSummary, error) {
				assert.Same(st.Store, gotStore)
				assert.False(full)
				assert.True(after.IsZero())
				assert.Nil(progress)
				assert.NotNil(deps.tokenManager)
				imported = append(imported, gotSource.ID)
				return &discord.ImportSummary{}, tc.importErr
			}
			rebuilds := 0
			rebuildCacheAfterScheduledSourceRun = func(context.Context, string) error {
				rebuilds++
				return tc.rebuildErr
			}

			err = runScheduledSync(testCtx, source.Identifier, st.Store, func(ctx context.Context, _ string) (*oauth.Manager, error) {
				require.FailNow("Discord scheduled sync must not resolve Gmail OAuth")
				return nil, errors.New("unreachable Gmail OAuth resolution")
			}, state)
			require.ErrorIs(err, tc.wantErr)
			assert.Equal([]int64{source.ID}, imported)
			assert.Equal(1, rebuilds)
			if tc.importErr == nil {
				assert.Zero(events)
			} else {
				assert.Equal(1, events)
			}
		})
	}
}

func TestRunScheduledSyncStopsAfterYield(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t)
	source, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)

	originalImport := importDiscordSourceForScheduledRun
	originalRebuild := rebuildCacheAfterScheduledSourceRun
	t.Cleanup(func() {
		importDiscordSourceForScheduledRun = originalImport
		rebuildCacheAfterScheduledSourceRun = originalRebuild
	})

	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(scheduler.ErrYieldedToWaiter)
	imports, rebuilds := 0, 0
	importDiscordSourceForScheduledRun = func(ctx context.Context, _ *store.Store, _ *store.Source,
		_ discordCommandDeps, _ bool, _ time.Time, _ func(string),
	) (*discord.ImportSummary, error) {
		imports++
		return nil, ctx.Err()
	}
	rebuildCacheAfterScheduledSourceRun = func(context.Context, string) error {
		rebuilds++
		return nil
	}

	err = runScheduledSync(ctx, source.Identifier, st.Store, func(ctx context.Context, _ string) (*oauth.Manager, error) {
		return nil, errors.New("unexpected Gmail OAuth resolution")
	}, testInvocationWithConfig(testConfigValue()))
	require.ErrorIs(err, scheduler.ErrYieldedToWaiter)
	assert.Equal(1, imports)
	assert.Zero(rebuilds, "a yielded run releases the gate before cache rebuilding")
}

func TestScheduledSyncYieldResultPreservesCollectedErrors(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(scheduler.ErrYieldedToWaiter)

	sourceErr := errors.New("synthetic earlier source failure")
	err := scheduledSyncYieldResult(ctx, sourceErr)

	require.ErrorIs(t, err, sourceErr)
	require.ErrorIs(t, err, scheduler.ErrYieldedToWaiter)
}

func TestRunScheduledSyncCooperativePreemptionPreservesSourceResult(t *testing.T) {
	for _, tt := range []struct {
		name      string
		sourceErr error
	}{
		{name: "successful source"},
		{name: "source error", sourceErr: errors.New("synthetic Discord import failure")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := storetest.New(t)
			source, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
			require.NoError(err)

			originalImport := importDiscordSourceForScheduledRun
			originalRebuild := rebuildCacheAfterScheduledSourceRun
			t.Cleanup(func() {
				importDiscordSourceForScheduledRun = originalImport
				rebuildCacheAfterScheduledSourceRun = originalRebuild
			})
			importDiscordSourceForScheduledRun = func(
				context.Context, *store.Store, *store.Source,
				discordCommandDeps, bool, time.Time, func(string),
			) (*discord.ImportSummary, error) {
				return &discord.ImportSummary{}, tt.sourceErr
			}
			rebuilds := 0
			rebuildCacheAfterScheduledSourceRun = func(context.Context, string) error {
				rebuilds++
				return nil
			}

			ctx, requestPreemption := jobctx.WithPreemption(t.Context())
			requestPreemption()
			err = runScheduledSync(ctx, source.Identifier, st.Store, func(ctx context.Context, _ string) (*oauth.Manager, error) {
				require.FailNow("Discord scheduled sync must not resolve Gmail OAuth")
				return nil, errors.New("unreachable Gmail OAuth resolution")
			}, testInvocationWithConfig(testConfigValue()))

			if tt.sourceErr == nil {
				require.NoError(err, "successful cooperative yield is not a callback error")
			} else {
				require.ErrorIs(err, tt.sourceErr, "cooperative yield preserves the source error")
			}
			assert.Zero(rebuilds, "a cooperative yield releases the gate before cache rebuilding")
		})
	}
}

func TestScheduledSyncYieldedForCooperativePreemption(t *testing.T) {
	ctx, requestPreemption := jobctx.WithPreemption(t.Context())
	requestPreemption()
	require.True(t, scheduledSyncYielded(ctx))
}

func TestRunScheduledSyncLogsDiscordImportIssues(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	inv := invocationFromContext(testCtx)
	st := storetest.New(t)
	source, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)

	originalImport := importDiscordSourceForScheduledRun
	originalRebuild := rebuildCacheAfterScheduledSourceRun
	originalLogger := inv.logger
	t.Cleanup(func() {
		importDiscordSourceForScheduledRun = originalImport
		rebuildCacheAfterScheduledSourceRun = originalRebuild
		inv.logger = originalLogger
	})
	importDiscordSourceForScheduledRun = func(
		context.Context, *store.Store, *store.Source,
		discordCommandDeps, bool, time.Time, func(string),
	) (*discord.ImportSummary, error) {
		return &discord.ImportSummary{
			CatalogIssues: []discord.CatalogIssue{{
				Scope: discord.CatalogScopePrivateArchive, Kind: discord.CatalogIssueForbidden,
				GuildID: source.Identifier, ParentID: "300000000000000001",
				StatusCode: http.StatusForbidden, DiscordCode: 50013,
				Err: errors.New("private-response-secret"),
			}},
			ContainerIssues: []discord.ContainerIssue{{
				ContainerID: "400000000000000001", Kind: discord.ContainerIssueUnknownChannel,
				StatusCode: http.StatusNotFound, DiscordCode: 10003,
			}},
		}, nil
	}
	rebuildCacheAfterScheduledSourceRun = func(context.Context, string) error { return nil }
	var logs bytes.Buffer
	inv.logger = slog.New(slog.NewTextHandler(&logs, nil))

	require.NoError(runScheduledSync(
		testCtx, source.Identifier, st.Store,
		func(ctx context.Context, _ string) (*oauth.Manager, error) {
			require.FailNow("Discord scheduled sync must not resolve Gmail OAuth")
			return nil, errors.New("unreachable")
		},
		inv,
	))
	output := logs.String()
	assert.Contains(output, "discord catalog issue")
	assert.Contains(output, "scope=private_archive")
	assert.Contains(output, "parent_id=300000000000000001")
	assert.Contains(output, "status_code=403")
	assert.Contains(output, "discord_code=50013")
	assert.Contains(output, "discord container issue")
	assert.Contains(output, "container_id=400000000000000001")
	assert.Contains(output, "kind=unknown_channel")
	assert.Contains(output, "status_code=404")
	assert.NotContains(output, "private-response-secret")
}

func TestScheduledSyncPreemptibleRequiresResumableSources(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t)
	gmail, err := st.Store.GetOrCreateSource(sourceTypeGmail, "reader@example.test")
	require.NoError(err)
	imap, err := st.Store.GetOrCreateSource(sourceTypeIMAP, "imaps://reader@example.test:993")
	require.NoError(err)
	teams, err := st.Store.GetOrCreateSource(sourceTypeTeams, "teams-reader@example.test")
	require.NoError(err)

	assert.False(scheduledSyncPreemptible(t.Context(), st.Store, gmail.Identifier, testDiscardLogger()), "archive repair restarts from row zero and must finish before yielding")
	_, _, err = rederive.RunIfStale(t.Context(), st.Store, gmail.SourceType, gmail.Identifier, gmail.ID, nil)
	require.NoError(err)
	assert.True(scheduledSyncPreemptible(t.Context(), st.Store, gmail.Identifier, testDiscardLogger()), "Gmail history sync is resumable after repair")
	assert.False(scheduledSyncPreemptible(t.Context(), st.Store, imap.Identifier, testDiscardLogger()), "IMAP uses a full pass with non-resumable offsets")
	assert.True(scheduledSyncPreemptible(t.Context(), st.Store, teams.Identifier, testDiscardLogger()), "Teams sync does not run archive repair")
	assert.True(scheduledSyncPreemptible(t.Context(), st.Store, "new-reader@example.test", testDiscardLogger()), "missing source rows use the resumable Gmail fallback")
}

func TestScheduledDiscordGuildFailureDoesNotBlockLaterGuild(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	st := storetest.New(t)
	first, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)
	second, err := st.Store.GetOrCreateSource(sourceTypeDiscord, "223456789012345678")
	require.NoError(err)
	require.Less(first.ID, second.ID)

	originalImport := importDiscordSourceForScheduledRun
	originalRebuild := rebuildCacheAfterScheduledSourceRun
	t.Cleanup(func() {
		importDiscordSourceForScheduledRun = originalImport
		rebuildCacheAfterScheduledSourceRun = originalRebuild
	})
	var imported []int64
	importDiscordSourceForScheduledRun = func(
		_ context.Context, _ *store.Store, source *store.Source,
		_ discordCommandDeps, _ bool, _ time.Time, _ func(string),
	) (*discord.ImportSummary, error) {
		imported = append(imported, source.ID)
		if source.ID == first.ID {
			return nil, errors.New("synthetic first guild failure")
		}
		return &discord.ImportSummary{}, nil
	}
	var rebuilt []string
	rebuildCacheAfterScheduledSourceRun = func(_ context.Context, identifier string) error {
		rebuilt = append(rebuilt, identifier)
		return nil
	}

	completed := make(chan string, 2)
	sched := scheduler.New(func(ctx context.Context, identifier string) error {
		scheduledCtx := testInvocationContext(ctx, cfg, invocationOptions{})
		err := runScheduledSync(scheduledCtx, identifier, st.Store, func(ctx context.Context, _ string) (*oauth.Manager, error) {
			return nil, errors.New("unreachable Gmail OAuth resolution")
		}, invocationFromContext(scheduledCtx))
		completed <- identifier
		return err
	})
	for _, source := range []*store.Source{first, second} {
		require.NoError(sched.AddAccount(source.Identifier, "0 0 1 1 *"))
	}
	sched.Start()
	t.Cleanup(func() { <-sched.Stop().Done() })
	awaitCompletion := func() string {
		select {
		case identifier := <-completed:
			return identifier
		case <-time.After(5 * time.Second):
			require.FailNow("timed out waiting for scheduled Discord guild")
			return ""
		}
	}

	require.NoError(sched.TriggerSync(first.Identifier, false))
	assert.Equal(first.Identifier, awaitCompletion())
	require.NoError(sched.TriggerSync(second.Identifier, false))
	assert.Equal(second.Identifier, awaitCompletion())

	assert.Equal([]int64{first.ID, second.ID}, imported)
	assert.Equal([]string{first.Identifier, second.Identifier}, rebuilt,
		"each scheduled guild invocation rebuilds its cache exactly once")
}
