package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

func TestRemoteDeleteEnabledUsesConfigOrEnvironment(t *testing.T) {
	cfg := testConfigValue()

	t.Setenv(daemonCLISubprocessEnv, "")
	tests := []struct {
		name          string
		configEnabled bool
		envValue      string
		want          bool
	}{
		{name: "both false"},
		{name: "config only", configEnabled: true, want: true},
		{name: "environment one only", envValue: "1", want: true},
		{name: "both true", configEnabled: true, envValue: "1", want: true},
		{name: "environment zero preserves config", configEnabled: true, envValue: "0", want: true},
		{name: "environment zero does not enable", envValue: "0"},
		{name: "environment true does not enable", envValue: "true"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(deletioncmd.RemoteDeleteEnvVar, tt.envValue)
			savedCfg := cfg
			cfg = config.NewDefaultConfig()
			cfg.Deletion.RemoteEnabled = tt.configEnabled
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			t.Cleanup(func() { cfg = savedCfg })

			assert.Equal(t, tt.want, remoteDeleteEnabled(
				false,
				invocationFromContext(testCtx),
			))
		})
	}

	t.Run("captured daemon subprocess ignores config after parent marker changes", func(t *testing.T) {
		t.Setenv(deletioncmd.RemoteDeleteEnvVar, "")
		t.Setenv(daemonCLISubprocessEnv, "")
		savedCfg := cfg
		cfg = config.NewDefaultConfig()
		cfg.Deletion.RemoteEnabled = true
		testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		t.Cleanup(func() { cfg = savedCfg })

		assert.False(t, remoteDeleteEnabled(true, invocationFromContext(testCtx)))
	})
}

func TestListDeletions_ShowsCancelled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	mgr, err := deletion.NewManager(tmpDir)
	require.NoError(err, "NewManager")

	manifest := deletion.NewManifest("test cancel", []string{"abc123"})
	require.NoError(manifest.Save(filepath.Join(tmpDir, "pending", manifest.ID+".json")), "save manifest")
	require.NoError(mgr.CancelManifest(manifest.ID), "CancelManifest")

	var buf bytes.Buffer
	require.NoError(runListDeletionsForManager(mgr, &buf), "runListDeletionsForManager")

	assert.Contains(buf.String(), "Cancelled", "output missing 'Cancelled' header")
	// The full batch ID must appear untruncated so it can be fed to
	// show-deletion / delete-staged (F6).
	assert.Contains(buf.String(), manifest.ID, "output missing full manifest ID %q", manifest.ID)
}

func TestListDeletions_JSONEmitsFullIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	mgr, err := deletion.NewManager(tmpDir)
	require.NoError(err, "NewManager")

	manifest := deletion.NewManifest("a very long description that would otherwise be truncated in the table", []string{"abc123", "def456"})
	require.NoError(manifest.Save(filepath.Join(tmpDir, "pending", manifest.ID+".json")), "save manifest")

	oldJSON := listDeletionsJSON
	listDeletionsJSON = true
	t.Cleanup(func() { listDeletionsJSON = oldJSON })

	var buf bytes.Buffer
	require.NoError(runListDeletionsForManager(mgr, &buf), "runListDeletionsForManager")

	var out []map[string]any
	require.NoError(json.Unmarshal(buf.Bytes(), &out), "decode JSON output")
	require.Len(out, 1, "one batch")
	assert.Equal(manifest.ID, out[0]["id"], "full id")
	assert.Equal("pending", out[0]["status"], "status")
	count, ok := out[0]["message_count"].(float64)
	require.True(ok, "message_count is a JSON number")
	assert.Equal(2, int(count), "message_count")
}

func TestDeleteStagedFailsFastWhenArchiveOwned(t *testing.T) {
	assert := assert.
		New(t)
	require :=
		require.
			New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	t.Setenv(deletioncmd.RemoteDeleteEnvVar, "1")

	savedPermanent := deletePermanent
	savedYes := deleteYes
	savedDryRun := deleteDryRun
	savedList := deleteList
	savedAccount := deleteAccount
	deletePermanent = false
	deleteYes = true
	deleteDryRun = false
	deleteList = false
	deleteAccount = ""
	t.Cleanup(func() {
		deletePermanent = savedPermanent
		deleteYes = savedYes
		deleteDryRun = savedDryRun
		deleteList = savedList
		deleteAccount = savedAccount
	})

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(
		err, "NewManager")

	_, err = mgr.CreateManifest("owned archive", []string{"gmail-1"}, deletion.Filters{})
	require.NoError(
		err, "CreateManifest")

	owner, err := cliarchive.TryAcquireWriteOwnerLock(dataDir)
	require.NoError(
		err, "acquire owner lock")

	t.Cleanup(func() { require.NoError(owner.Close(), "close owner lock") })

	cmd := &cobra.Command{Use: "delete-staged"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	err = deleteStagedCmd.RunE(cmd, nil)
	require.Error(err, "delete-staged should fail while the archive is owned")
	assert.Contains(err.Error(), "write operation is in progress")
	assert.Contains(err.Error(), "cannot start")
}

func TestDeleteStagedRejectsUnsupportedSourceBeforeClaim(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, cfg)
	t.Setenv(deletioncmd.RemoteDeleteEnvVar, "1")
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	resetDeleteStagedRoutingGlobals(t)

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("slack", "workspace.example.invalid")
	require.NoError(err)
	require.NoError(st.Close())

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("unsupported source", []string{"remote-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})
	require.NoError(mgr.SaveManifest(manifest))

	cmd := newDeleteStagedRoutingTestCommand()
	cmd.SetContext(testCtx)
	cmd.SetOut(new(bytes.Buffer))
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetArgs([]string{"--yes", manifest.ID})
	err = cmd.Execute()
	require.ErrorContains(err, "not a gmail, imap or msmail source")
	assert.FileExists(filepath.Join(mgr.PendingDir(), manifest.ID+".json"))
	assert.NoFileExists(filepath.Join(mgr.InProgressDir(), manifest.ID+".json"))
}

func TestDeleteStagedOAuthSetupFailureLeavesManifestPending(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, cfg)
	t.Setenv(deletioncmd.RemoteDeleteEnvVar, "1")
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	resetDeleteStagedRoutingGlobals(t)

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "account@example.invalid")
	require.NoError(err)
	require.NoError(st.Close())

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("missing OAuth setup", []string{"remote-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})
	require.NoError(mgr.SaveManifest(manifest))

	cmd := newDeleteStagedRoutingTestCommand()
	cmd.SetContext(testCtx)
	cmd.SetOut(new(bytes.Buffer))
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetArgs([]string{"--yes", manifest.ID})
	err = cmd.Execute()
	require.ErrorContains(err, "OAuth client secrets not configured")
	assert.FileExists(filepath.Join(mgr.PendingDir(), manifest.ID+".json"))
	assert.NoFileExists(filepath.Join(mgr.InProgressDir(), manifest.ID+".json"))
}

func TestRunDeleteStagedExecutionRefreshesAfterPartialRunFailure(t *testing.T) {
	claimErr := errors.New("claim second batch")
	refreshCalls := 0

	err := runDeleteStagedExecution(func(markCacheDirty func()) error {
		markCacheDirty()
		return claimErr
	}, func() error {
		refreshCalls++
		return nil
	})

	require.ErrorIs(t, err, claimErr)
	assert.Equal(t, 1, refreshCalls)
}

func TestRunDeleteStagedExecutionSkipsRefreshBeforeExecution(t *testing.T) {
	claimErr := errors.New("claim first batch")
	refreshCalls := 0

	err := runDeleteStagedExecution(func(func()) error {
		return claimErr
	}, func() error {
		refreshCalls++
		return nil
	})

	require.ErrorIs(t, err, claimErr)
	assert.Zero(t, refreshCalls)
}

func TestPlanCLIDeleteStagedReportsDeletionScopeEscalation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	tokenPath, restore := seedTokenEnv(t, gmailOnlyTokenJSON)
	defer restore()
	cfg := testConfigValue()
	cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(sourceTypeGmail, scopeEscalationAccount)
	require.NoError(err, "GetOrCreateSource")

	mgr, err := deletion.NewManager(filepath.Join(cfg.Data.DataDir, "deletions"))
	require.NoError(err, "NewManager")
	manifest, err := mgr.CreateManifest("permanent batch", []string{"gmail-1"}, deletion.Filters{Account: scopeEscalationAccount})
	require.NoError(err, "CreateManifest")

	got, err := planCLIDeleteStaged(testCtx, st, api.CLIDeleteStagedPlanRequest{
		Permanent:           true,
		Yes:                 true,
		RemoteDeleteEnabled: true,
	})

	require.NoError(err, "planCLIDeleteStaged")
	assert.True(got.NeedsExecution, "needs execution")
	assert.True(got.NeedsConfirmation, "permanent deletion always needs destructive confirmation")
	assert.Equal([]string{manifest.ID}, got.PlannedBatchIDs, "planned batch ids")
	assert.NotEmpty(got.PlanFingerprint, "plan fingerprint")
	assert.True(got.NeedsScopeEscalation, "gmail-only token should require deletion scope escalation")
	assert.Equal("PERMISSION UPGRADE REQUIRED", got.ScopeEscalationHeadline, "scope headline")
	assert.Contains(got.ScopeEscalationBodyLines, "Batch deletion requires elevated Gmail permissions.", "scope body")
	assert.Equal(scopeEscalationAccount, got.ScopeEscalationAccount,
		"plan names the account so the frontend can authorize client-side")
	assert.Empty(got.ScopeEscalationOAuthApp, "default app binding")
}

// An msmail batch passes the source check. A read-only Graph token needs the
// scope upgrade, and a token with Mail.ReadWrite does not. The plan names the
// account so the frontend can authorize before starting the daemon subprocess.
func TestPlanCLIDeleteStagedMSMailScopeEscalation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, cfg)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeMSMail, "user@company.example")
	require.NoError(err)
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("graph mail", []string{"AAMk-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})))
	tokenPath := microsoft.NewGraphMailManager("", "", "", cfg.TokensDir(), nil).TokenPath(source.Identifier)
	require.NoError(os.MkdirAll(filepath.Dir(tokenPath), 0o700))
	saveScopes := func(scopes []string) {
		data, err := json.Marshal(map[string]any{"access_token": "a", "token_type": "Bearer", "scopes": scopes})
		require.NoError(err)
		require.NoError(os.WriteFile(tokenPath, data, 0o600))
	}
	req := api.CLIDeleteStagedPlanRequest{Yes: true, RemoteDeleteEnabled: true}

	saveScopes(microsoft.GraphMailScopes())
	got, err := planCLIDeleteStaged(testCtx, st, req)
	require.NoError(err)
	assert.True(got.NeedsScopeEscalation)
	assert.Contains(got.ScopeEscalationBodyLines, "Deletion requires the Microsoft Graph Mail.ReadWrite permission.")
	assert.Equal(source.Identifier, got.ScopeEscalationAccount)
	assert.Equal(sourceTypeMSMail, got.ScopeEscalationSourceType)

	saveScopes(microsoft.GraphMailWriteScopes())
	got, err = planCLIDeleteStaged(testCtx, st, req)
	require.NoError(err)
	assert.True(got.NeedsExecution)
	assert.False(got.NeedsScopeEscalation)
}

func TestPreflightDeleteStagedGraphHeadless(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	resetDeleteStagedRoutingGlobals(t)
	deleteHeadless = true
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Microsoft.ClientID = "test-client"
	testCtx := withStoreResolverConfig(t, cfg)
	account := "user@example.com"
	mgr, err := newGraphMailManager(invocationFromContext(testCtx), nil)
	require.NoError(err)
	tokenPath := mgr.TokenPath(account)
	require.NoError(os.MkdirAll(filepath.Dir(tokenPath), 0o700))
	original := []byte(`{"access_token":"existing-read-token"}`)
	require.NoError(os.WriteFile(tokenPath, original, 0o600))

	// Intercept only the OAuth HTTP boundary. Reaching the device endpoint
	// proves the frontend selected Graph and headless authorization; failure
	// must propagate to the caller without replacing the existing token.
	requestErr := errors.New("device endpoint unavailable")
	requests := 0
	httpClient := &http.Client{Transport: testTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		assert.Equal(http.MethodPost, req.Method)
		assert.Equal("https://login.microsoftonline.com/common/oauth2/v2.0/devicecode", req.URL.String())
		require.NoError(req.ParseForm())
		assert.Equal("test-client", req.Form.Get("client_id"))
		assert.Contains(strings.Fields(req.Form.Get("scope")), "https://graph.microsoft.com/Mail.ReadWrite")
		return nil, requestErr
	})}
	testCtx = context.WithValue(testCtx, oauth2.HTTPClient, httpClient)
	err = preflightDeleteStagedScopeEscalation(testCtx, &daemonclient.CLIDeleteStagedPlan{
		ScopeEscalationAccount: account, ScopeEscalationSourceType: sourceTypeMSMail,
	})
	require.ErrorIs(err, requestErr)
	assert.Equal(1, requests)
	after, err := os.ReadFile(tokenPath)
	require.NoError(err)
	assert.Equal(original, after)
}

func TestPlanCLIDeleteStagedResolvesDisplayNameBeforeFiltering(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	st := testutil.NewTestStore(t)
	gmailSource, err := st.GetOrCreateSource(sourceTypeGmail, "source@example.invalid")
	require.NoError(err)
	source, err := st.GetOrCreateSource(sourceTypeIMAP, "source@example.invalid")
	require.NoError(err)
	require.NoError(st.UpdateSourceDisplayName(source.ID, "Work"))

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("display name target", []string{"remote-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})
	require.NoError(mgr.SaveManifest(manifest))
	gmailManifest := deletion.NewManifestForSource("other source type", []string{"remote-2"}, deletion.SourceReference{
		ID: gmailSource.ID, Type: gmailSource.SourceType, Identifier: gmailSource.Identifier,
	})
	require.NoError(mgr.SaveManifest(gmailManifest))

	got, err := planCLIDeleteStaged(testCtx, st, api.CLIDeleteStagedPlanRequest{
		Account: "Work", Yes: true, RemoteDeleteEnabled: true,
	})
	require.NoError(err)
	assert.Equal([]string{manifest.ID}, got.PlannedBatchIDs)
	require.NotNil(got.ResolvedSourceID)
	assert.Equal(source.ID, *got.ResolvedSourceID)
}

func TestPlanCLIDeleteStagedEscalatesLegacyGmailTokenForPermanentDelete(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	tokenPath, restore := seedTokenEnv(t, legacyTokenJSON)
	defer restore()
	cfg := testConfigValue()
	cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(sourceTypeGmail, scopeEscalationAccount)
	require.NoError(err, "GetOrCreateSource")

	mgr, err := deletion.NewManager(filepath.Join(cfg.Data.DataDir, "deletions"))
	require.NoError(err, "NewManager")
	_, err = mgr.CreateManifest("legacy token batch", []string{"gmail-1"}, deletion.Filters{Account: scopeEscalationAccount})
	require.NoError(err, "CreateManifest")

	got, err := planCLIDeleteStaged(testCtx, st, api.CLIDeleteStagedPlanRequest{
		Permanent:           true,
		Yes:                 true,
		RemoteDeleteEnabled: true,
	})

	require.NoError(err, "planCLIDeleteStaged")
	assert.True(got.NeedsScopeEscalation, "legacy token must require foreground deletion scope escalation")
	assert.Equal("PERMISSION UPGRADE REQUIRED", got.ScopeEscalationHeadline, "scope headline")
}

func TestDeleteStagedRetryFailures(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run("interrupt-"+strconv.FormatBool(interrupt), func(t *testing.T) {
			token, restore := seedTokenEnv(t, gmailOnlyTokenJSON)
			defer restore()
			dir := filepath.Dir(filepath.Dir(token))
			cfg := lifecycleTestConfig(dir)
			cfg.OAuth.ClientSecrets = filepath.Join(dir, "client_secret.json")
			ctx, cancel := context.WithCancel(withStoreResolverConfig(t, cfg))
			defer cancel()
			t.Setenv(deletioncmd.RemoteDeleteEnvVar, "1")
			t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
			resetDeleteStagedRoutingGlobals(t)
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			src, err := st.GetOrCreateSource("gmail", scopeEscalationAccount)
			require.NoError(t, err)
			require.NoError(t, st.Close())
			mgr, err := deletion.NewManager(filepath.Join(dir, "deletions"))
			require.NoError(t, err)
			stage := func(ids ...string) {
				m := deletion.NewManifestForSource("retry", ids, deletion.SourceReference{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier})
				if !interrupt {
					m = deletion.NewManifest("retry", ids)
				}
				require.NoError(t, mgr.SaveManifest(m))
			}
			stage("a", "b")
			if interrupt {
				stage("c", "d")
			}
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			var calls []string
			http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.URL.Path)
				code, body := http.StatusOK, `{}`
				if len(calls) == 1 {
					code, body = http.StatusBadRequest, `{"error":{"code":400,"message":"injected"}}`
				}
				if interrupt && len(calls) == 3 {
					cancel()
					return nil, context.Canceled
				}
				return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
			run := func(args ...string) (string, error) {
				cmd := newDeleteStagedRoutingTestCommand()
				cmd.SetContext(ctx)
				var output bytes.Buffer
				cmd.SetOut(&output)
				cmd.SetErr(io.Discard)
				cmd.SetArgs(args)
				stop := captureStdout(t)
				err := cmd.Execute()
				if err != nil {
					err = fmt.Errorf("execute delete-staged: %w", err)
				}
				return output.String() + stop(), err
			}
			out, err := run("--yes", "--account", src.Identifier)
			deleteAccount = ""
			require.ErrorContains(t, err, "retry with:\nmsgvault delete-staged ")
			assert.NotContains(t, out, "Deletion complete!")
			if interrupt {
				assert.Contains(t, out, "Interrupted")
				return
			}
			assert.Contains(t, err.Error(), "--source-id "+strconv.FormatInt(src.ID, 10))
			failed, err := mgr.ListFailed()
			require.NoError(t, err)
			require.Len(t, failed, 1)
			assert.Equal(t, &deletion.SourceReference{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}, failed[0].Source)
			var list bytes.Buffer
			require.NoError(t, runListDeletionsForManager(mgr, &list))
			assert.Contains(t, list.String(), "Failed:")
			assert.NotContains(t, list.String(), "In Progress:")
			assert.Contains(t, list.String(), "partly failed (1 deleted, 1 failed)")
			out, err = run("--dry-run")
			require.NoError(t, err)
			assert.Contains(t, out, "Messages: 1")
			assert.Contains(t, out, ": 1 messages - retry")
			out, err = run("--yes")
			require.NoError(t, err)
			assert.Contains(t, out, "[1/1] retry (1 messages)")
			assert.Contains(t, out, "Deletion complete!")
			require.Len(t, calls, 3)
			assert.Equal(t, calls[0], calls[2])
		})
	}
}

func TestDeleteStagedPrioritizesNewWorkAndCancelsRetry(t *testing.T) {
	dir := t.TempDir()
	ctx := withStoreResolverConfig(t, lifecycleTestConfig(dir))
	mgr, err := deletion.NewManager(filepath.Join(dir, "deletions"))
	require.NoError(t, err)
	m := deletion.NewManifest("legacy", []string{"a"})
	m.Status = deletion.StatusFailed
	m.Execution = &deletion.Execution{Method: deletion.MethodTrash, Failed: 1, FailedIDs: []string{"a"}, LastProcessedIndex: 1}
	require.NoError(t, mgr.SaveManifest(m))
	plan, err := deletioncmd.BuildPlan(dir, deletioncmd.PlanOptions{SourceIDSet: true, SourceID: 2, ResolvedSourceIdentifier: "other@example.com", ResolvedSourceType: "gmail", Yes: true, RemoteDeleteEnabled: true})
	require.NoError(t, err)
	assert.Empty(t, plan.PlannedBatchIDs)

	retry := deletion.NewManifestForSource("retry", []string{"a", "b"}, deletion.SourceReference{
		ID: 1, Type: "gmail", Identifier: "first@example.com",
	})
	retry.Filters.Account = "first@example.com"
	retry.Status = deletion.StatusFailed
	retry.Execution = &deletion.Execution{Method: deletion.MethodDelete, Succeeded: 1, Failed: 1, FailedIDs: []string{"b"}, LastProcessedIndex: 2}
	require.NoError(t, mgr.SaveManifest(retry))
	fresh, err := mgr.CreateManifest("fresh", []string{"c"}, deletion.Filters{Account: "second@example.com"})
	require.NoError(t, err)
	opts := deletioncmd.PlanOptions{RemoteDeleteEnabled: true}
	plan, err = deletioncmd.BuildPlan(dir, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{fresh.ID}, plan.PlannedBatchIDs)
	opts.Account = retry.Filters.Account
	_, err = deletioncmd.BuildPlan(dir, opts)
	require.ErrorContains(t, err, "msgvault delete-staged "+retry.ID+" --permanent")
	opts.Permanent = true
	plan, err = deletioncmd.BuildPlan(dir, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{retry.ID}, plan.PlannedBatchIDs)
	assert.Contains(t, plan.Stdout, "Messages: 1")
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cmd := newDeleteStagedRoutingTestCommand()
	cmd.SetContext(ctx)
	require.NoError(t, runCancelDeletion(cmd, []string{retry.ID}))
	assert.True(t, mgr.ManifestCancelled(retry.ID))
}
