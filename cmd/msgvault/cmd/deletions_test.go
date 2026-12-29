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
			t.Setenv(remoteDeleteEnvVar, tt.envValue)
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
		t.Setenv(remoteDeleteEnvVar, "")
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
	t.Setenv(remoteDeleteEnvVar, "1")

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

func TestBuildDeleteStagedPlanPinsPlannedBatches(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err, "NewManager")
	first, err := mgr.CreateManifest("first batch", []string{"gmail-1"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest first")
	second, err := mgr.CreateManifest("second batch", []string{"gmail-2"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest second")

	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.NoError(err, "build initial plan")
	require.ElementsMatch([]string{first.ID, second.ID}, plan.PlannedBatchIDs, "planned ids")
	require.NotEmpty(plan.PlanFingerprint, "fingerprint")

	newBatch, err := mgr.CreateManifest("new batch", []string{"gmail-3"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest new")

	pinned, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		PlannedBatchIDs:     plan.PlannedBatchIDs,
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.NoError(err, "build pinned plan")
	assert.Equal(plan.PlannedBatchIDs, pinned.PlannedBatchIDs, "pinned plan preserves confirmed batch order")
	assert.NotContains(pinned.PlannedBatchIDs, newBatch.ID, "pinned plan must not include newly staged batches")

	first.GmailIDs = append(first.GmailIDs, "gmail-4")
	require.NoError(mgr.SaveManifest(first), "SaveManifest changed first")
	changed, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		PlannedBatchIDs:     plan.PlannedBatchIDs,
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.NoError(err, "build changed plan")
	assert.NotEqual(plan.PlanFingerprint, changed.PlanFingerprint, "fingerprint should change when confirmed manifest content changes")
}

func TestBuildDeleteStagedPlanListGuidanceNamesBothConsentPaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("pending", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	require.NoError(mgr.SaveManifest(manifest))

	listPlan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		List:       true,
	})
	require.NoError(err)
	durable := "[deletion] remote_enabled = true"
	oneCommand := "One-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1"
	require.Contains(listPlan.Stdout, durable)
	require.Contains(listPlan.Stdout, oneCommand)
	assert.Less(strings.Index(listPlan.Stdout, durable), strings.Index(listPlan.Stdout, oneCommand),
		"list guidance must present durable invoking-CLI config first")
}

func TestBuildDeleteStagedPlanBlockedErrorNamesBothConsentPaths(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("pending", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	require.NoError(mgr.SaveManifest(manifest))

	blockedPlan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		Yes:        true,
	})
	require.NoError(err)
	durable := "[deletion] remote_enabled = true"
	require.Contains(blockedPlan.BlockedError, durable)
	require.Contains(blockedPlan.BlockedError, "invoking CLI's config.toml for durable consent")
	require.Contains(blockedPlan.BlockedError, "one-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1")
	assert.Less(strings.Index(blockedPlan.BlockedError, durable), strings.Index(blockedPlan.BlockedError, remoteDeleteEnvVar),
		"blocked error must present durable invoking-CLI config first")
}

func TestBuildDeleteStagedPlanFiltersVersionTwoBySourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	first := deletion.NewManifestForSource("first", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "first@example.invalid",
	})
	second := deletion.NewManifestForSource("second", []string{"gm-2"}, deletion.SourceReference{
		ID: 22, Type: "gmail", Identifier: "second@example.invalid",
	})
	require.NoError(mgr.SaveManifest(first))
	require.NoError(mgr.SaveManifest(second))

	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		SourceID:   22, SourceIDSet: true, List: true,
		ResolvedSourceType: "gmail", ResolvedSourceIdentifier: "second@example.invalid",
	})
	require.NoError(err)
	assert.Equal([]string{second.ID}, plan.PlannedBatchIDs)
	assert.NotContains(plan.Stdout, first.Description)
	assert.Contains(plan.Stdout, second.Description)
}

func TestBuildDeleteStagedPlanDoesNotSelectVersionTwoByLegacyFilterAccount(t *testing.T) {
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(t, err)
	manifest := deletion.NewManifestForSource("durable source", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	manifest.Filters.Account = "other@example.invalid"
	require.NoError(t, mgr.SaveManifest(manifest))

	_, err = buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		BatchID:    manifest.ID, Account: "other@example.invalid", List: true,
	})
	require.ErrorContains(t, err, "does not match the requested source")
}

func TestBuildDeleteStagedPlanAllowsExplicitSelectorForUnboundLegacyManifest(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest, err := mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
	require.NoError(err)

	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		Account:    "source@example.invalid", List: true,
	})
	require.NoError(err)
	assert.Equal([]string{manifest.ID}, plan.PlannedBatchIDs)
}

func TestBuildDeleteStagedPlanAllowsSourceIDForLegacyManifestWithMatchingAccount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest, err := mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{
		Account: "source@example.invalid",
	})
	require.NoError(err)
	other, err := mgr.CreateManifest("other legacy", []string{"gm-2"}, deletion.Filters{
		Account: "other@example.invalid",
	})
	require.NoError(err)

	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation: invocationFromContext(testCtx),
		SourceID:   11, SourceIDSet: true, List: true,
		ResolvedSourceType: "gmail", ResolvedSourceIdentifier: "source@example.invalid",
	})
	require.NoError(err)
	assert.Equal([]string{manifest.ID}, plan.PlannedBatchIDs)
	assert.NotContains(plan.Stdout, other.Description)
}

func TestBuildDeleteStagedPlanInspectsUnboundLegacyManifestMixedWithVersionTwo(t *testing.T) {
	tests := []struct {
		name string
		opts deleteStagedPlanOptions
		want string
	}{
		{name: "list", opts: deleteStagedPlanOptions{List: true}, want: "Staged deletions: 2 batch(es)"},
		{name: "dry run", opts: deleteStagedPlanOptions{DryRun: true}, want: "Dry run - no messages will be deleted."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
			mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
			require.NoError(err)
			legacy, err := mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
			require.NoError(err)
			bound := deletion.NewManifestForSource("bound", []string{"gm-2"}, deletion.SourceReference{
				ID: 11, Type: "gmail", Identifier: "source@example.invalid",
			})
			require.NoError(mgr.SaveManifest(bound))

			tt.opts.Invocation = invocationFromContext(testCtx)
			plan, err := buildDeleteStagedPlan(tt.opts)
			require.NoError(err)
			assert.ElementsMatch([]string{legacy.ID, bound.ID}, plan.PlannedBatchIDs)
			assert.Contains(plan.Stdout, tt.want)
			assert.False(plan.NeedsExecution)
		})
	}
}

func TestBuildDeleteStagedPlanRejectsUnboundLegacyManifestMixedWithVersionTwoDuringExecution(t *testing.T) {
	require := require.New(t)
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	_, err = mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
	require.NoError(err)
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("bound", []string{"gm-2"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})))

	_, err = buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.ErrorContains(err, "legacy deletion manifest")
}

func TestResolveDeleteStagedTargetUsesStableTupleAfterSourceIDChanges(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "source@example.invalid")
	require.NoError(t, err)
	manifest := deletion.NewManifestForSource("stale snapshot", []string{"gm-1"}, deletion.SourceReference{
		ID: source.ID + 1000, Type: source.SourceType, Identifier: source.Identifier,
	})

	target, err := resolveDeleteStagedTargetWithSourceID(
		t.Context(),
		st, []*deletion.Manifest{manifest}, "", source.ID, true,
	)
	require.NoError(t, err)
	assert.Equal(t, source.ID, target.Source.ID)
}

func TestResolveDeleteStagedTargetRejectsSnapshotIDThatNowNamesAnotherSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	intended, err := st.GetOrCreateSource("gmail", "intended@example.invalid")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("imap", "other@example.invalid")
	require.NoError(t, err)
	manifest := deletion.NewManifestForSource("mismatched snapshot", []string{"gm-1"}, deletion.SourceReference{
		ID: other.ID, Type: intended.SourceType, Identifier: intended.Identifier,
	})

	_, err = resolveDeleteStagedTargetWithSourceID(
		t.Context(),
		st, []*deletion.Manifest{manifest}, "", other.ID, true,
	)
	require.ErrorContains(t, err, "does not match manifest source")
}

func TestResolveDeleteStagedTargetRejectsRequestedAccountOutsideDurableTuple(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "source@example.invalid")
	require.NoError(t, err)
	_, err = st.GetOrCreateSource("gmail", "other@example.invalid")
	require.NoError(t, err)
	manifest := deletion.NewManifestForSource("bound", []string{"gm-1"}, deletion.SourceReference{
		ID: source.ID, Type: source.SourceType, Identifier: source.Identifier,
	})

	_, err = resolveDeleteStagedTarget(t.Context(), st, []*deletion.Manifest{manifest}, "other@example.invalid")
	require.ErrorContains(t, err, "does not match manifest source")
}

func TestDeleteStagedRejectsUnsupportedSourceBeforeClaim(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, cfg)
	t.Setenv(remoteDeleteEnvVar, "1")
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
	t.Setenv(remoteDeleteEnvVar, "1")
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

func TestBuildDeleteStagedPlanInspectsMultipleVersionTwoSources(t *testing.T) {
	tests := []struct {
		name string
		opts deleteStagedPlanOptions
		want string
	}{
		{name: "list", opts: deleteStagedPlanOptions{List: true}, want: "Staged deletions: 2 batch(es)"},
		{name: "dry run", opts: deleteStagedPlanOptions{DryRun: true}, want: "Dry run - no messages will be deleted."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
			mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
			require.NoError(err)
			first := deletion.NewManifestForSource("first", []string{"gm-1"}, deletion.SourceReference{
				ID: 11, Type: "gmail", Identifier: "first@example.invalid",
			})
			second := deletion.NewManifestForSource("second", []string{"gm-2"}, deletion.SourceReference{
				ID: 22, Type: "gmail", Identifier: "second@example.invalid",
			})
			require.NoError(mgr.SaveManifest(first))
			require.NoError(mgr.SaveManifest(second))

			tt.opts.Invocation = invocationFromContext(testCtx)
			plan, err := buildDeleteStagedPlan(tt.opts)
			require.NoError(err)
			assert.ElementsMatch([]string{first.ID, second.ID}, plan.PlannedBatchIDs)
			assert.Contains(plan.Stdout, tt.want)
			assert.False(plan.NeedsExecution)
		})
	}
}

func TestBuildDeleteStagedPlanRejectsMultipleVersionTwoSourcesDuringExecution(t *testing.T) {
	require := require.New(t)
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx
	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("first", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "first@example.invalid",
	})))
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("second", []string{"gm-2"}, deletion.SourceReference{
		ID: 22, Type: "gmail", Identifier: "second@example.invalid",
	})))

	_, err = buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.ErrorContains(err, "multiple sources")
}

func TestDeleteStagedFingerprintIncludesSourceReference(t *testing.T) {
	manifest := deletion.NewManifestForSource("confirmed", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "first@example.invalid",
	})
	before := fingerprintDeleteStagedPlan([]*deletion.Manifest{manifest})
	manifest.Source.Identifier = "changed@example.invalid"
	after := fingerprintDeleteStagedPlan([]*deletion.Manifest{manifest})
	assert.NotEqual(t, before, after)
}

// TestBuildDeleteStagedPlanRejectsMethodFlagMismatch verifies that resuming an
// in-progress batch with a --permanent flag that disagrees with the method it
// was started with is refused during planning. The summary, confirmation
// prompt, and OAuth scopes are all derived from the flag, so continuing would
// take a trash confirmation for an unrecoverable deletion (or the reverse).
func TestBuildDeleteStagedPlanRejectsMethodFlagMismatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	_ = testCtx

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err, "NewManager")
	batch, err := mgr.CreateManifest("resumed batch", []string{"gmail-1"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest")

	// A batch already claimed for permanent deletion.
	claimed, err := mgr.ClaimManifest(batch.ID, deletion.MethodDelete)
	require.NoError(err, "ClaimManifest")
	require.Equal(deletion.MethodDelete, claimed.Execution.Method)

	_, err = buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.Error(err, "trash-flag resume of a permanent batch must be refused")
	assert.Contains(err.Error(), "must be resumed with it")
	assert.Contains(err.Error(), "msgvault delete-staged "+batch.ID+" --permanent")

	// The same batch plans cleanly once the flag matches the stored method.
	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:          invocationFromContext(testCtx),
		RemoteDeleteEnabled: true, Yes: true, Permanent: true,
	})
	require.NoError(err, "matching flag plans cleanly")
	assert.Contains(plan.Stdout, "PERMANENT DELETE", "summary describes the confirmed method")
	assert.Contains(plan.Stdout, batch.ID+": 1 messages - resumed batch\n")

	claimed.Execution.Method = deletion.MethodTrash
	err = assertDeleteStagedMethodMatchesFlag([]*deletion.Manifest{claimed}, true)
	require.Error(err)
	assert.Contains(err.Error(), "'msgvault delete-staged "+batch.ID+"'")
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
			t.Setenv(remoteDeleteEnvVar, "1")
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

func TestDeleteStagedMixedFailedMethods(t *testing.T) {
	dir := t.TempDir()
	ctx := withStoreResolverConfig(t, lifecycleTestConfig(dir))
	mgr, err := deletion.NewManager(filepath.Join(dir, "deletions"))
	require.NoError(t, err)
	opts := deleteStagedPlanOptions{Invocation: invocationFromContext(ctx), RemoteDeleteEnabled: true}
	var ids []string
	for _, method := range []deletion.Method{deletion.MethodTrash, deletion.MethodDelete} {
		msg := string(method)
		m := deletion.NewManifest(msg, []string{msg})
		m.Filters.Account = "first@example.com"
		m.Status = deletion.StatusFailed
		m.Execution = &deletion.Execution{Method: method, Failed: 1, FailedIDs: m.GmailIDs, LastProcessedIndex: 1}
		require.NoError(t, mgr.SaveManifest(m))
		ids = append(ids, m.ID)
	}
	for i, id := range ids {
		opts.Permanent = i == 1
		for _, opts.DryRun = range []bool{false, true} {
			plan, err := buildDeleteStagedPlan(opts)
			if assert.NoError(t, err, "permanent=%t dry-run=%t", opts.Permanent, opts.DryRun) {
				assert.Equal(t, []string{id}, plan.PlannedBatchIDs)
			}
		}
	}
	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{Invocation: opts.Invocation, List: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, ids, plan.PlannedBatchIDs)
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
	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{Invocation: invocationFromContext(ctx), SourceIDSet: true, SourceID: 2, ResolvedSourceIdentifier: "other@example.com", ResolvedSourceType: "gmail", Yes: true, RemoteDeleteEnabled: true})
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
	opts := deleteStagedPlanOptions{Invocation: invocationFromContext(ctx), RemoteDeleteEnabled: true}
	plan, err = buildDeleteStagedPlan(opts)
	require.NoError(t, err)
	assert.Equal(t, []string{fresh.ID}, plan.PlannedBatchIDs)
	opts.Account = retry.Filters.Account
	_, err = buildDeleteStagedPlan(opts)
	require.ErrorContains(t, err, "msgvault delete-staged "+retry.ID+" --permanent")
	opts.Permanent = true
	plan, err = buildDeleteStagedPlan(opts)
	require.NoError(t, err)
	assert.Equal(t, []string{retry.ID}, plan.PlannedBatchIDs)
	assert.Contains(t, plan.Stdout, "Messages: 1")
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cmd := newDeleteStagedRoutingTestCommand()
	cmd.SetContext(ctx)
	require.NoError(t, runCancelDeletion(cmd, []string{retry.ID}))
	assert.True(t, mgr.ManifestCancelled(retry.ID))
}
