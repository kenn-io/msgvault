package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSyncFullCancellationAfterCompletion(t *testing.T) {
	resetSyncFullFlagsForTest(t)
	_, state := setupCommandOAuth(t)
	state.cfg.Analytics.AutoBuildCache = false
	const email = "user@example.com"
	putCommandToken(t, state, email, []string{oauth.ScopeGmailReadonly})
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		body := `{"emailAddress":"user@example.com","historyId":"100","labels":[],"messages":[]}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	ctx, cancel := context.WithCancel(withInvocation(t.Context(), state))
	defer cancel()
	state.logger = slog.New(slog.NewTextHandler(new(strings.Builder), &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			if attr.Key == slog.MessageKey && attr.Value.String() == "sync completed" {
				cancel()
			}
			return attr
		},
	}))
	command := &cobra.Command{Use: "sync-full", RunE: runSyncFullLocalForTest}
	command.SetArgs([]string{email})
	err := command.ExecuteContext(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.NoError(t, err)
}

func TestSyncFullCancellationRetainsEarlierSourceError(t *testing.T) {
	resetSyncFullFlagsForTest(t)
	dir := t.TempDir()
	cfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	_, err := s.GetOrCreateSource("imap", "bad@example.test")
	require.NoError(t, err)
	require.NoError(t, imaplib.SaveCredentials(cfg.TokensDir(), "bad@example.test", "test"))
	good, err := s.GetOrCreateSource("imap", "good@example.test")
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	port := addr.Port
	require.NoError(t, s.UpdateSourceSyncConfig(t.Context(), good.ID, fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"username":"good@example.test","tls":false}`, port)))
	require.NoError(t, imaplib.SaveCredentials(cfg.TokensDir(), "good@example.test", "test"))
	require.NoError(t, s.Close())
	ctx, cancel := context.WithTimeout(testInvocationContext(t.Context(), cfg, invocationOptions{}), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err == nil {
			cancel()
			_ = conn.Close()
		}
	}()
	command := &cobra.Command{Use: "sync-full", RunE: runSyncFullLocalForTest}
	command.SetContext(ctx)
	output := captureStdout(t)
	err = command.Execute()
	printed := output()
	_ = listener.Close()
	<-done
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrSyncInterrupted)
	require.ErrorContains(t, err, "bad@example.test")
	assert.Contains(t, printed, "bad@example.test")
}

// fakeClientSecrets is a minimal Google OAuth client_secret.json that
// oauth.NewManager can parse. No real credentials are exposed.
const fakeClientSecrets = `{
  "installed": {
    "client_id": "test.apps.googleusercontent.com",
    "client_secret": "test-secret",
    "auth_uri": "https://accounts.google.com/o/oauth2/auth",
    "token_uri": "https://oauth2.googleapis.com/token",
    "redirect_uris": ["http://localhost"]
  }
}`

func runSyncFullLocalForTest(cmd *cobra.Command, args []string) error {
	if err := validateSyncFullFlags(cmd); err != nil {
		return err
	}
	return runSyncFullLocal(cmd, args)
}

func TestSyncCommandsEmptySourceGuidanceMatchesCapabilities(t *testing.T) {
	tests := []struct {
		name     string
		run      func(*cobra.Command, []string) error
		sources  []string
		want     []string
		unwanted []string
	}{
		{
			name: "sync",
			run:  runSyncIncrementalLocal,
			want: []string{"add-o365", "file imports are not synced"},
		},
		{
			name:    "sync with only file imports",
			run:     runSyncIncrementalLocal,
			sources: []string{"mbox"},
			want:    []string{"no email accounts to sync", "file imports are not synced"},
		},
		{
			name:     "sync-full",
			run:      runSyncFullLocal,
			want:     []string{"add-account <gmail>", "add-imap", "msgvault sync", "file imports are not synced"},
			unwanted: []string{"add-o365"},
		},
		{
			name:    "sync-full with only file imports and Graph mail",
			run:     runSyncFullLocal,
			sources: []string{"mbox", sourceTypeMSMail},
			want:    []string{"no Gmail or IMAP accounts to sync", "msgvault sync"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			dir := t.TempDir()
			cfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
			if len(test.sources) > 0 {
				s := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
				for _, sourceType := range test.sources {
					_, err := s.GetOrCreateSource(sourceType, "archive@example.com")
					requirements.NoError(err)
				}
				requirements.NoError(s.Close())
			}
			command := &cobra.Command{Use: test.name}
			command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))

			err := test.run(command, nil)
			requirements.Error(err)
			for _, want := range test.want {
				requirements.ErrorContains(err, want)
			}
			for _, unwanted := range test.unwanted {
				assertions.NotContains(err.Error(), unwanted)
			}
		})
	}
}

// TestSyncCmd_DuplicateIdentifierRoutesCorrectly verifies that when
// Gmail and IMAP sources share the same identifier, the single-arg
// sync path resolves both and routes each to the correct backend.
//
// Regression test: before the fix, GetSourceByIdentifier returned
// an arbitrary single row, so one source type would be lost.
// The Gmail source is seeded with a SyncCursor and valid OAuth
// scaffolding so the test exercises runIncrementalSync, not just
// the OAuth manager setup.
func TestSyncCmd_DuplicateIdentifierRoutesCorrectly(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	// Insert IMAP *before* Gmail so that an ambiguous single-row
	// lookup (the old GetSourceByIdentifier bug) would return the
	// IMAP row, not the Gmail one. This ensures the test only
	// passes when the resolved Gmail source is actually used.
	_, err := s.GetOrCreateSource("imap", "shared@example.com")
	require.NoError(err, "create imap source")

	gmailSrc, err := s.GetOrCreateSource(
		"gmail", "shared@example.com",
	)
	require.NoError(err, "create gmail source")
	// Set a history cursor so runIncrementalSync proceeds past
	// the "no history ID" guard and into getTokenSourceWithReauth.
	require.NoError(s.UpdateSourceSyncCursor(gmailSrc.ID, "99999"), "set sync cursor")
	_ = s.Close()

	// Write a minimal client_secret.json so the OAuth manager
	// can be created without error.
	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(
		secretsPath, []byte(fakeClientSecrets), 0600,
	), "write client secrets")

	savedCfg := cfg
	savedLogger := logger
	defer func() {
		cfg = savedCfg
		logger = savedLogger
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		OAuth:   config.OAuthConfig{ClientSecrets: secretsPath},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	testCmd := &cobra.Command{
		Use:  "sync [email]",
		Args: cobra.MaximumNArgs(1),
		RunE: runSyncIncrementalLocal,
	}

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"sync", "shared@example.com"})

	// Capture stdout: the sync command prints per-source errors
	// to stdout while the returned error is just the count.
	getOutput := captureStdout(t)
	execErr := root.Execute()
	output := getOutput()

	require.Error(execErr, "expected error (no credentials/token)")

	errMsg := execErr.Error()

	// Should NOT hit the legacy Gmail-only fallback, which sets
	// source to nil and produces "no source found".
	assert.NotContains(output, "no source found", "should not hit legacy Gmail-only fallback path")

	// Both sources should be resolved and attempted, producing
	// 2 failures (IMAP: missing config, Gmail: missing token).
	assert.Contains(errMsg, "2 account(s) failed", "expected both sources resolved")

	// The Gmail error should come from inside runIncrementalSync
	// (reaching getTokenSourceWithReauth), not from OAuth manager
	// creation. "add-account" appears only in the token-missing
	// error produced by getTokenSourceWithReauth.
	assert.Contains(output, "add-account",
		"Gmail error should originate from runIncrementalSync; output:\n%s", output)
}

func TestResolveSyncSourcesSourceIDIsExact(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	gmail, err := f.Store.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	_, err = f.Store.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)

	sources, legacy, err := resolveSyncSources(f.Store, sourceops.Selector{
		SourceID: gmail.ID, SourceIDSet: true,
	})
	require.NoError(err)
	assert.False(legacy)
	require.Len(sources, 1)
	assert.Equal(gmail.ID, sources[0].ID)
}

func TestSyncFullSourceIDTreatsLegacyEmptyTypeAsGmail(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	legacy, err := st.GetOrCreateSource("", "legacy@example.test")
	require.NoError(err)
	require.NoError(st.Close())

	savedCfg := cfg
	savedLogger := logger
	t.Cleanup(func() {
		cfg = savedCfg
		logger = savedLogger
	})
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	command := &cobra.Command{}
	command.SetContext(testCtx)
	command.SetContext(testCtx)
	command.Flags().Int64("source-id", 0, "")
	require.NoError(command.Flags().Set("source-id", strconv.FormatInt(legacy.ID, 10)))
	err = runSyncFullLocal(command, nil)
	require.Error(err)
	require.ErrorContains(err, "1 account(s) failed")
	require.NotErrorIs(err, store.ErrSourceNotFound)

	st, err = store.Open(filepath.Join(tmpDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	preserved, err := st.GetSourceByID(legacy.ID)
	require.NoError(err)
	assert.Empty(preserved.SourceType)
}

func TestResolveSyncSourcesNumericTokenDoesNotBecomeSourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	numeric, err := f.Store.GetOrCreateSource("imap", "15551234567")
	require.NoError(err)

	sources, legacy, err := resolveSyncSources(f.Store, sourceops.Selector{Account: "15551234567"})
	require.NoError(err)
	assert.False(legacy)
	require.Len(sources, 1)
	assert.Equal(numeric.ID, sources[0].ID)
}

func TestSyncSelectionSkipsRetiredImplicitSourcesAndRejectsExplicitSelection(t *testing.T) {
	require := require.New(t)
	retired := &store.Source{ID: 3, SourceType: sourceTypeIMAP, Identifier: "history@example.test", MergedIntoSourceID: 8}
	active := &store.Source{ID: 8, SourceType: sourceTypeIMAP, Identifier: "current@example.test"}

	assert.Equal(t, []*store.Source{active}, activeSyncSources([]*store.Source{retired, active}))
	err := rejectExplicitlyRetiredSyncSources([]*store.Source{retired}, sourceops.Selector{SourceID: retired.ID, SourceIDSet: true}, isIncrementalSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired)
	assert.Contains(t, err.Error(), "source ID 3")

	activeImport := &store.Source{ID: 9, SourceType: "meeting_import", Identifier: "history@example.test"}
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retired, activeImport}, sourceops.Selector{Account: retired.Identifier}, isIncrementalSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired,
		"an active non-syncable source must not mask a retired syncable match")

	retiredGraph := &store.Source{ID: 10, SourceType: sourceTypeMSMail, Identifier: "history@example.test", MergedIntoSourceID: 11}
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retiredGraph}, sourceops.Selector{Account: retiredGraph.Identifier}, isFullSyncableSource)
	require.ErrorIs(err, store.ErrSourceRetired,
		"sync-full must continue to reject a retired source that only sync can service")
	err = rejectExplicitlyRetiredSyncSources([]*store.Source{retiredGraph, active}, sourceops.Selector{Account: retiredGraph.Identifier}, isFullSyncableSource)
	require.NoError(err,
		"an active full-syncable match must permit sync-full to skip a retired provider match")
}

func TestSyncExplicitAccountSkipsRetiredProviderWhenActiveMatchExists(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	active, err := st.GetOrCreateSource(sourceTypeGmail, "shared@example.test")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(active.ID, "1"))
	retired, err := st.GetOrCreateSource(sourceTypeMSMail, "shared@example.test")
	require.NoError(err)
	destination, err := st.GetOrCreateSource(sourceTypeMSMail, "live@example.test")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID, IntoSourceID: destination.ID,
	})
	require.NoError(err)
	require.NoError(st.Close())

	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(fakeClientSecrets), 0600))
	savedCfg := cfg
	savedLogger := logger
	t.Cleanup(func() {
		cfg = savedCfg
		logger = savedLogger
	})
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		OAuth:   config.OAuthConfig{ClientSecrets: secretsPath},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	testCmd := &cobra.Command{
		Use:  "sync [email]",
		Args: cobra.MaximumNArgs(1),
		RunE: runSyncIncrementalLocal,
	}
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"sync", "shared@example.test"})

	getOutput := captureStdout(t)
	execErr := root.Execute()
	output := getOutput()
	require.Error(execErr, "the active Gmail source should be attempted without a token")
	require.NotErrorIs(execErr, store.ErrSourceRetired)
	assert.Contains(execErr.Error(), "1 account(s) failed")
	assert.Contains(output, "add-account", "the live Gmail source must be routed to sync")
	assert.NotContains(output, "retired", "the merged Microsoft source must be skipped")
}

// TestSyncCmd_SingleSourceNoAmbiguity verifies that a single
// source for an identifier works without the legacy fallback.
func TestSyncCmd_SingleSourceNoAmbiguity(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	_, err := s.GetOrCreateSource("imap", "solo@example.com")
	require.NoError(err, "create imap source")
	_ = s.Close()

	savedCfg := cfg
	savedLogger := logger
	defer func() {
		cfg = savedCfg
		logger = savedLogger
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	testCmd := &cobra.Command{
		Use:  "sync [email]",
		Args: cobra.MaximumNArgs(1),
		RunE: runSyncIncrementalLocal,
	}

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"sync", "solo@example.com"})

	getOutput := captureStdout(t)
	err = root.Execute()
	output := getOutput()
	require.Error(err, "expected error (no IMAP config)")

	errMsg := err.Error()

	// Exactly 1 source should fail (IMAP with missing config).
	assert.Contains(errMsg, "1 account(s) failed", "expected 1 failed account")

	// Should NOT hit legacy fallback (source exists in DB).
	assert.NotContains(errMsg, "no source found", "should not hit legacy fallback path")
	assert.Contains(output, "uses folder-based sync",
		"IMAP note should describe folder-based high water marks; output:\n%s", output)
	assert.Contains(output, "high water marks",
		"IMAP note should use the high water mark term; output:\n%s", output)
	assert.NotContains(output, "watermarks",
		"IMAP note should say high water marks, not watermarks; output:\n%s", output)
	assert.NotContains(output, "does not support incremental sync",
		"IMAP note should not imply every sync is a full rescan; output:\n%s", output)
}

// TestSyncCmd_MboxIdentifierDoesNotFallback verifies that an
// identifier that exists only as a non-syncable source type (mbox)
// returns a clear error instead of falling back to the legacy
// Gmail path.
func TestSyncCmd_MboxIdentifierDoesNotFallback(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	_, err := s.GetOrCreateSource("mbox", "imported@example.com")
	require.NoError(t, err, "create mbox source")
	_ = s.Close()

	savedCfg := cfg
	savedLogger := logger
	defer func() {
		cfg = savedCfg
		logger = savedLogger
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	// Test both sync and sync-full commands.
	for _, tc := range []struct {
		name string
		runE func(*cobra.Command, []string) error
	}{
		{"sync", runSyncIncrementalLocal},
		{"sync-full", runSyncFullLocalForTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCmd := &cobra.Command{
				Use:  tc.name + " [email]",
				Args: cobra.MaximumNArgs(1),
				RunE: tc.runE,
			}

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(testCmd)
			root.SetArgs([]string{
				tc.name, "imported@example.com",
			})

			err := root.Execute()
			require.Error(t, err, "expected error for non-syncable source")
			assert.ErrorContains(t, err, "cannot be synced", "expected unsupported-source error")
		})
	}
}

// TestSyncFullCmd_OAuthSkipDoesNotBlockIMAP verifies that in a
// mixed Gmail+IMAP setup without OAuth configured, sync-full skips
// the Gmail source and still syncs the IMAP source.
func TestSyncFullCmd_OAuthSkipDoesNotBlockIMAP(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	_, err := s.GetOrCreateSource("gmail", "g@example.com")
	require.NoError(err, "create gmail source")
	_, err = s.GetOrCreateSource("imap", "i@example.com")
	require.NoError(err, "create imap source")
	_ = s.Close()

	savedCfg := cfg
	savedLogger := logger
	defer func() {
		cfg = savedCfg
		logger = savedLogger
	}()

	// No OAuth configured — ClientSecrets is empty.
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	testCmd := &cobra.Command{
		Use:  "sync-full [email]",
		Args: cobra.MaximumNArgs(1),
		RunE: runSyncFullLocalForTest,
	}

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"sync-full"})

	// Capture stdout to check skip messages.
	getOutput := captureStdout(t)
	execErr := root.Execute()
	output := getOutput()

	// IMAP source should be attempted (and fail due to missing
	// config), but the command should NOT abort entirely because
	// of the Gmail OAuth failure.
	require.Error(execErr, "expected error (IMAP has no config)")

	// Gmail should be skipped, not cause an abort.
	assert.Contains(output, "Skipping g@example.com",
		"Gmail source should be skipped; output:\n%s", output)

	// IMAP source should have been attempted.
	assert.Contains(output, "i@example.com",
		"IMAP source should be attempted; output:\n%s", output)
}

// TestSyncCmd_BrokenOAuthDoesNotBlockIMAP verifies that a malformed
// client_secrets file does not prevent IMAP sources from syncing in
// the no-args discovery path. The OAuth error should be reported
// after IMAP work completes.
func TestSyncCmd_BrokenOAuthDoesNotBlockIMAP(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	for _, tc := range []struct {
		name string
		runE func(*cobra.Command, []string) error
	}{
		{"sync", runSyncIncrementalLocal},
		{"sync-full", runSyncFullLocalForTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			tmpDir := t.TempDir()
			dbPath := tmpDir + "/msgvault.db"

			s := testutil.NewSQLiteTestStoreAt(t, dbPath)

			gmailSrc, err := s.GetOrCreateSource(
				"gmail", "g@example.com",
			)
			require.NoError(err, "create gmail source")
			// Give Gmail source a cursor so it passes
			// the sync command's discovery checks.
			require.NoError(s.UpdateSourceSyncCursor(gmailSrc.ID, "1"), "set cursor")

			_, err = s.GetOrCreateSource(
				"imap", "i@example.com",
			)
			require.NoError(err, "create imap source")
			_ = s.Close()

			// Write a malformed client_secret.json.
			secretsPath := filepath.Join(
				tmpDir, "client_secret.json",
			)
			require.NoError(os.WriteFile(
				secretsPath, []byte("not json"), 0600,
			), "write secrets")

			savedCfg := cfg
			savedLogger := logger
			defer func() {
				cfg = savedCfg
				logger = savedLogger
			}()

			cfg = &config.Config{
				HomeDir: tmpDir,
				Data:    config.DataConfig{DataDir: tmpDir},
				OAuth: config.OAuthConfig{
					ClientSecrets: secretsPath,
				},
			}
			logger = slog.New(
				slog.NewTextHandler(os.Stderr, nil),
			)
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			invocationFromContext(testCtx).logger = logger

			testCmd := &cobra.Command{
				Use:  tc.name + " [email]",
				Args: cobra.MaximumNArgs(1),
				RunE: tc.runE,
			}

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(testCmd)
			root.SetArgs([]string{tc.name})

			getOutput := captureStdout(t)
			execErr := root.Execute()
			output := getOutput()

			require.Error(execErr, "expected error")

			errMsg := execErr.Error()

			// IMAP source should be attempted (appears in
			// output), not blocked by the OAuth failure.
			assert.Contains(output, "i@example.com",
				"IMAP source should be attempted; output:\n%s", output)

			// The OAuth error should be surfaced, not
			// masked as "no accounts are ready to sync".
			assert.NotContains(errMsg, "no accounts are ready",
				"should surface OAuth error, not generic message")

			// The actual OAuth parse error must appear in
			// the returned error, not just a count.
			assert.Contains(errMsg, "parse client secrets",
				"returned error should contain OAuth parse error")
		})
	}
}

// TestSyncFullCmd_MalformedDateRejectsBeforeSync verifies that a
// malformed --after flag is rejected before any source is synced,
// even in a mixed Gmail+IMAP setup where Gmail would otherwise
// succeed first.
func TestSyncFullCmd_MalformedDateRejectsBeforeSync(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	// Create both Gmail and IMAP sources. The Gmail source is
	// made fully syncable (OAuth config + token) so that without
	// the early validation it would be selected and synced before
	// the IMAP source rejects the malformed date.
	_, err := s.GetOrCreateSource("gmail", "g@example.com")
	require.NoError(err, "create gmail source")
	_, err = s.GetOrCreateSource("imap", "i@example.com")
	require.NoError(err, "create imap source")
	_ = s.Close()

	// Write OAuth client secrets and a fake token so the Gmail
	// source passes discovery checks (HasAnyConfig + HasToken).
	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(fakeClientSecrets), 0600), "write client secrets")
	tokensDir := filepath.Join(tmpDir, "tokens")
	require.NoError(os.MkdirAll(tokensDir, 0700), "create tokens dir")
	fakeToken := `{"access_token":"fake","token_type":"Bearer"}`
	require.NoError(os.WriteFile(filepath.Join(tokensDir, "g@example.com.json"), []byte(fakeToken), 0600), "write fake token")

	savedCfg := cfg
	savedLogger := logger
	savedAfter := syncAfter
	defer func() {
		cfg = savedCfg
		logger = savedLogger
		syncAfter = savedAfter
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		OAuth:   config.OAuthConfig{ClientSecrets: secretsPath},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	syncAfter = "not-a-date"

	testCmd := &cobra.Command{
		Use:  "sync-full [email]",
		Args: cobra.MaximumNArgs(1),
		RunE: runSyncFullLocalForTest,
	}

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"sync-full"})

	getOutput := captureStdout(t)
	err = root.Execute()
	output := getOutput()

	require.Error(err, "expected error for malformed date")
	require.ErrorContains(err, "--after")
	// No source should have been attempted — the date error
	// must fire before source discovery, not after Gmail syncs.
	assert.NotContains(output, "Starting full sync", "no sync should start when date flag is invalid")
}

// TestSyncFullCmd_MalformedIMAPDateFlagErrors verifies that malformed
// --after/--before flags produce a clear error for IMAP sources
// instead of silently syncing the entire mailbox.
func TestSyncFullCmd_MalformedIMAPDateFlagErrors(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	src, err := s.GetOrCreateSource("imap", "i@example.com")
	require.NoError(err, "create imap source")
	// Store a minimal IMAP config so buildAPIClient reaches
	// the date-parsing code instead of failing on missing config.
	require.NoError(s.UpdateSourceSyncConfig(t.Context(), src.ID, `{"host":"localhost","port":993,"username":"i@example.com","tls":true}`), "set sync config")
	_ = s.Close()

	savedCfg := cfg
	savedLogger := logger
	savedAfter := syncAfter
	savedBefore := syncBefore
	defer func() {
		cfg = savedCfg
		logger = savedLogger
		syncAfter = savedAfter
		syncBefore = savedBefore
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	for _, tc := range []struct {
		name   string
		after  string
		before string
		errStr string
	}{
		{"bad after", "not-a-date", "", "--after"},
		{"bad before", "", "2024/01/01", "--before"},
		{"bad both", "Jan 1", "tomorrow", "--after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			syncAfter = tc.after
			syncBefore = tc.before

			testCmd := &cobra.Command{
				Use:  "sync-full [email]",
				Args: cobra.MaximumNArgs(1),
				RunE: runSyncFullLocalForTest,
			}

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(testCmd)
			root.SetArgs([]string{
				"sync-full", "i@example.com",
			})

			err := root.Execute()
			require.Error(err, "expected error for malformed date")
			require.ErrorContains(err, tc.errStr, "error should mention %q", tc.errStr)
			assert.ErrorContains(t, err, "YYYY-MM-DD", "error should mention expected format")
		})
	}
}

// TestSyncCmd_GmailOnlyBrokenOAuthSurfacesError verifies that when
// only Gmail sources exist and OAuth is broken, the actual error is
// returned, not "no accounts are ready to sync".
func TestSyncCmd_GmailOnlyBrokenOAuthSurfacesError(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	for _, tc := range []struct {
		name string
		runE func(*cobra.Command, []string) error
	}{
		{"sync", runSyncIncrementalLocal},
		{"sync-full", runSyncFullLocalForTest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			tmpDir := t.TempDir()
			dbPath := tmpDir + "/msgvault.db"

			s := testutil.NewSQLiteTestStoreAt(t, dbPath)

			gmailSrc, err := s.GetOrCreateSource(
				"gmail", "g@example.com",
			)
			require.NoError(err, "create source")
			require.NoError(s.UpdateSourceSyncCursor(gmailSrc.ID, "1"), "set cursor")
			_ = s.Close()

			secretsPath := filepath.Join(
				tmpDir, "client_secret.json",
			)
			require.NoError(os.WriteFile(
				secretsPath, []byte("not json"), 0600,
			), "write secrets")

			savedCfg := cfg
			savedLogger := logger
			defer func() {
				cfg = savedCfg
				logger = savedLogger
			}()

			cfg = &config.Config{
				HomeDir: tmpDir,
				Data:    config.DataConfig{DataDir: tmpDir},
				OAuth: config.OAuthConfig{
					ClientSecrets: secretsPath,
				},
			}
			logger = slog.New(
				slog.NewTextHandler(os.Stderr, nil),
			)
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			invocationFromContext(testCtx).logger = logger

			testCmd := &cobra.Command{
				Use:  tc.name + " [email]",
				Args: cobra.MaximumNArgs(1),
				RunE: tc.runE,
			}

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(testCmd)
			root.SetArgs([]string{tc.name})

			err = root.Execute()
			require.Error(err, "expected error")

			errMsg := err.Error()

			// Should surface the real OAuth parse error.
			assert.Contains(t, errMsg, "client secrets", "expected OAuth parse error")
		})
	}
}

func TestTrimFolderFilter(t *testing.T) {
	cases := []struct {
		name  string
		input []string
		want  []string
	}{
		{
			name:  "nil returns nil",
			input: nil,
			want:  nil,
		},
		{
			name:  "empty slice returns nil",
			input: []string{},
			want:  nil,
		},
		{
			name:  "single folder",
			input: []string{"Inbox"},
			want:  []string{"Inbox"},
		},
		{
			name:  "trims whitespace",
			input: []string{"  inbox  ", "  Sent  ", "  trash  "},
			want:  []string{"inbox", "Sent", "trash"},
		},
		{
			name:  "skips blank entries",
			input: []string{"Inbox", "", "Sent"},
			want:  []string{"Inbox", "Sent"},
		},
		{
			name:  "skips whitespace-only entries",
			input: []string{"Inbox", "   ", "Sent"},
			want:  []string{"Inbox", "Sent"},
		},
		{
			name:  "all whitespace returns empty slice",
			input: []string{"  ", "   "},
			want:  []string{},
		},
		{
			name:  "nested folder names preserved",
			input: []string{"Projects/Alpha", "Projects/Beta", "Inbox"},
			want:  []string{"Projects/Alpha", "Projects/Beta", "Inbox"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseFolderFilter(tc.input)
			assert.Equal(t, tc.want, got, "parseFolderFilter(%q)", tc.input)
		})
	}
}

// Full e2e integration with an in-memory IMAP server is tested in
// internal/imap/client_folderstate_test.go via WithFolderFilter().

func TestSyncFullGraphAccountPointsToSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	src, err := st.GetOrCreateSource(sourceTypeMSMail, "mail@example.com")
	require.NoError(err)
	require.NoError(st.Close())
	cfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
	cmd := &cobra.Command{}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.Flags().Int64("source-id", 0, "")
	require.NoError(cmd.Flags().Set("source-id", strconv.FormatInt(src.ID, 10)))
	err = runSyncFullLocal(cmd, nil)
	require.Error(err)
	assert.Contains(err.Error(), "msgvault sync --source-id "+strconv.FormatInt(src.ID, 10))
}

func TestSyncRecoveryRejectsNonGmailSource(t *testing.T) {
	resetSyncFullFlagsForTest(t)
	syncRecoverExpiredHistory = true
	dir := t.TempDir()
	cfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
	s := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := s.GetOrCreateSource(sourceTypeIMAP, "user@example.com")
	require.NoError(t, err)
	require.NoError(t, s.Close())
	cmd := &cobra.Command{Use: "sync", RunE: runSyncIncrementalLocal}
	cmd.Flags().Int64("source-id", 0, "Source ID")
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.SetArgs([]string{"--source-id", strconv.FormatInt(source.ID, 10)})
	require.ErrorContains(t, cmd.Execute(), "requires one Gmail source")
}
