package deletioncmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func TestBuildDeleteStagedPlanPinsPlannedBatches(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err, "NewManager")
	first, err := mgr.CreateManifest("first batch", []string{"gmail-1"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest first")
	second, err := mgr.CreateManifest("second batch", []string{"gmail-2"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest second")

	plan, err := BuildPlan(dataDir, PlanOptions{
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.NoError(err, "build initial plan")
	require.ElementsMatch([]string{first.ID, second.ID}, plan.PlannedBatchIDs, "planned ids")
	require.NotEmpty(plan.PlanFingerprint, "fingerprint")

	newBatch, err := mgr.CreateManifest("new batch", []string{"gmail-3"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest new")

	pinned, err := BuildPlan(dataDir, PlanOptions{
		PlannedBatchIDs:     plan.PlannedBatchIDs,
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.NoError(err, "build pinned plan")
	assert.Equal(plan.PlannedBatchIDs, pinned.PlannedBatchIDs, "pinned plan preserves confirmed batch order")
	assert.NotContains(pinned.PlannedBatchIDs, newBatch.ID, "pinned plan must not include newly staged batches")

	first.GmailIDs = append(first.GmailIDs, "gmail-4")
	require.NoError(mgr.SaveManifest(first), "SaveManifest changed first")
	changed, err := BuildPlan(dataDir, PlanOptions{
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

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("pending", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	require.NoError(mgr.SaveManifest(manifest))

	listPlan, err := BuildPlan(dataDir, PlanOptions{
		List: true,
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

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest := deletion.NewManifestForSource("pending", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	require.NoError(mgr.SaveManifest(manifest))

	blockedPlan, err := BuildPlan(dataDir, PlanOptions{
		Yes: true,
	})
	require.NoError(err)
	durable := "[deletion] remote_enabled = true"
	require.Contains(blockedPlan.BlockedError, durable)
	require.Contains(blockedPlan.BlockedError, "invoking CLI's config.toml for durable consent")
	require.Contains(blockedPlan.BlockedError, "one-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1")
	assert.Less(strings.Index(blockedPlan.BlockedError, durable), strings.Index(blockedPlan.BlockedError, RemoteDeleteEnvVar),
		"blocked error must present durable invoking-CLI config first")
}

func TestBuildDeleteStagedPlanFiltersVersionTwoBySourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()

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

	plan, err := BuildPlan(dataDir, PlanOptions{
		SourceID: 22, SourceIDSet: true, List: true,
		ResolvedSourceType: "gmail", ResolvedSourceIdentifier: "second@example.invalid",
	})
	require.NoError(err)
	assert.Equal([]string{second.ID}, plan.PlannedBatchIDs)
	assert.NotContains(plan.Stdout, first.Description)
	assert.Contains(plan.Stdout, second.Description)
}

func TestBuildDeleteStagedPlanDoesNotSelectVersionTwoByLegacyFilterAccount(t *testing.T) {
	dataDir := t.TempDir()

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(t, err)
	manifest := deletion.NewManifestForSource("durable source", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})
	manifest.Filters.Account = "other@example.invalid"
	require.NoError(t, mgr.SaveManifest(manifest))

	_, err = BuildPlan(dataDir, PlanOptions{
		BatchID: manifest.ID, Account: "other@example.invalid", List: true,
	})
	require.ErrorContains(t, err, "does not match the requested source")
}

func TestBuildDeleteStagedPlanAllowsExplicitSelectorForUnboundLegacyManifest(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	manifest, err := mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
	require.NoError(err)

	plan, err := BuildPlan(dataDir, PlanOptions{
		Account: "source@example.invalid", List: true,
	})
	require.NoError(err)
	assert.Equal([]string{manifest.ID}, plan.PlannedBatchIDs)
}

func TestBuildDeleteStagedPlanAllowsSourceIDForLegacyManifestWithMatchingAccount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()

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

	plan, err := BuildPlan(dataDir, PlanOptions{
		SourceID: 11, SourceIDSet: true, List: true,
		ResolvedSourceType: "gmail", ResolvedSourceIdentifier: "source@example.invalid",
	})
	require.NoError(err)
	assert.Equal([]string{manifest.ID}, plan.PlannedBatchIDs)
	assert.NotContains(plan.Stdout, other.Description)
}

func TestBuildDeleteStagedPlanInspectsUnboundLegacyManifestMixedWithVersionTwo(t *testing.T) {
	tests := []struct {
		name string
		opts PlanOptions
		want string
	}{
		{name: "list", opts: PlanOptions{List: true}, want: "Staged deletions: 2 batch(es)"},
		{name: "dry run", opts: PlanOptions{DryRun: true}, want: "Dry run - no messages will be deleted."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()

			mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
			require.NoError(err)
			legacy, err := mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
			require.NoError(err)
			bound := deletion.NewManifestForSource("bound", []string{"gm-2"}, deletion.SourceReference{
				ID: 11, Type: "gmail", Identifier: "source@example.invalid",
			})
			require.NoError(mgr.SaveManifest(bound))

			plan, err := BuildPlan(dataDir, tt.opts)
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

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	_, err = mgr.CreateManifest("legacy", []string{"gm-1"}, deletion.Filters{})
	require.NoError(err)
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("bound", []string{"gm-2"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "source@example.invalid",
	})))

	_, err = BuildPlan(dataDir, PlanOptions{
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

	target, err := ResolveTarget(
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

	_, err = ResolveTarget(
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

	_, err = ResolveTarget(t.Context(), st, []*deletion.Manifest{manifest}, "other@example.invalid", 0, false)
	require.ErrorContains(t, err, "does not match manifest source")
}

func TestBuildDeleteStagedPlanInspectsMultipleVersionTwoSources(t *testing.T) {
	tests := []struct {
		name string
		opts PlanOptions
		want string
	}{
		{name: "list", opts: PlanOptions{List: true}, want: "Staged deletions: 2 batch(es)"},
		{name: "dry run", opts: PlanOptions{DryRun: true}, want: "Dry run - no messages will be deleted."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()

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

			plan, err := BuildPlan(dataDir, tt.opts)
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

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err)
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("first", []string{"gm-1"}, deletion.SourceReference{
		ID: 11, Type: "gmail", Identifier: "first@example.invalid",
	})))
	require.NoError(mgr.SaveManifest(deletion.NewManifestForSource("second", []string{"gm-2"}, deletion.SourceReference{
		ID: 22, Type: "gmail", Identifier: "second@example.invalid",
	})))

	_, err = BuildPlan(dataDir, PlanOptions{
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

	mgr, err := deletion.NewManager(filepath.Join(dataDir, "deletions"))
	require.NoError(err, "NewManager")
	batch, err := mgr.CreateManifest("resumed batch", []string{"gmail-1"}, deletion.Filters{Account: "alice@example.com"})
	require.NoError(err, "CreateManifest")

	// A batch already claimed for permanent deletion.
	claimed, err := mgr.ClaimManifest(batch.ID, deletion.MethodDelete)
	require.NoError(err, "ClaimManifest")
	require.Equal(deletion.MethodDelete, claimed.Execution.Method)

	_, err = BuildPlan(dataDir, PlanOptions{
		RemoteDeleteEnabled: true,
		Yes:                 true,
	})
	require.Error(err, "trash-flag resume of a permanent batch must be refused")
	assert.Contains(err.Error(), "must be resumed with it")
	assert.Contains(err.Error(), "msgvault delete-staged "+batch.ID+" --permanent")

	// The same batch plans cleanly once the flag matches the stored method.
	plan, err := BuildPlan(dataDir, PlanOptions{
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

func TestDeleteStagedMixedFailedMethods(t *testing.T) {
	dir := t.TempDir()

	mgr, err := deletion.NewManager(filepath.Join(dir, "deletions"))
	require.NoError(t, err)
	opts := PlanOptions{RemoteDeleteEnabled: true}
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
			plan, err := BuildPlan(dir, opts)
			if assert.NoError(t, err, "permanent=%t dry-run=%t", opts.Permanent, opts.DryRun) {
				assert.Equal(t, []string{id}, plan.PlannedBatchIDs)
			}
		}
	}
	plan, err := BuildPlan(dir, PlanOptions{List: true})
	require.NoError(t, err)
	assert.ElementsMatch(t, ids, plan.PlannedBatchIDs)
}
