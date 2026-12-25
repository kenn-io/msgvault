package cmd

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/msmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

var listDeletionsJSON bool

var listDeletionsCmd = &cobra.Command{
	Use:   "list-deletions",
	Short: "List pending and recent deletion batches",
	Long: `List all deletion batches across all statuses.

Shows pending, in-progress, completed, and failed deletion batches
with their ID, status, message count, and creation date. Use --json for
full, untruncated batch IDs suitable for show-deletion and delete-staged.`,
	Args: cobra.NoArgs,
	RunE: runListDeletions,
}

func runListDeletions(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if !isDaemonCLISubprocess() {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	return runListDeletionsForManager(manager, cmd.OutOrStdout())
}

func runListDeletionsForManager(mgr *deletion.Manager, w io.Writer) error {
	pending, err := mgr.ListPending()
	if err != nil {
		return fmt.Errorf("list pending deletions: %w", err)
	}
	inProgress, err := mgr.ListInProgress()
	if err != nil {
		return fmt.Errorf("list in-progress deletions: %w", err)
	}
	completed, err := mgr.ListCompleted()
	if err != nil {
		return fmt.Errorf("list completed deletions: %w", err)
	}
	failed, err := mgr.ListFailed()
	if err != nil {
		return fmt.Errorf("list failed deletions: %w", err)
	}
	cancelled, err := mgr.ListCancelled()
	if err != nil {
		return fmt.Errorf("list cancelled deletions: %w", err)
	}

	if listDeletionsJSON {
		return writeDeletionsJSON(w, pending, inProgress, completed, failed, cancelled)
	}

	if len(pending) == 0 && len(inProgress) == 0 && len(completed) == 0 && len(failed) == 0 && len(cancelled) == 0 {
		_, _ = fmt.Fprintln(w, "No deletion batches found.")
		_, _ = fmt.Fprintln(w, "\nTo stage messages for deletion, use the TUI or create a manifest manually.")
		return nil
	}

	printManifestTable := func(status string, manifests []*deletion.Manifest) {
		if len(manifests) == 0 {
			return
		}
		_, _ = fmt.Fprintf(w, "\n%s:\n", status)
		// Batch IDs are the key users feed to show-deletion/delete-staged,
		// so never truncate them; tabwriter keeps the columns aligned even
		// when IDs vary in length.
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "  ID\tStatus\tMessages\tCreated")
		_, _ = fmt.Fprintln(tw, "  --\t------\t--------\t-------")
		for _, m := range manifests {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\n",
				m.ID,
				m.StatusLabel(),
				len(m.GmailIDs),
				m.CreatedAt.Format("2006-01-02 15:04"),
			)
		}
		_ = tw.Flush()
	}

	printManifestTable("Pending", pending)
	printManifestTable("In Progress", inProgress)
	printManifestTable("Completed (recent)", limitManifests(completed, 10))
	printManifestTable("Failed", failed)
	printManifestTable("Cancelled (recent)", limitManifests(cancelled, 10))

	return nil
}

// writeDeletionsJSON emits every deletion batch as a JSON array with full
// (untruncated) IDs so the output can be fed directly to show-deletion or
// delete-staged. Unlike the table view it is not limited to recent batches.
func writeDeletionsJSON(w io.Writer, groups ...[]*deletion.Manifest) error {
	out := make([]map[string]any, 0)
	for _, manifests := range groups {
		for _, m := range manifests {
			row := map[string]any{
				"id":            m.ID,
				statusValue:     m.Status,
				"message_count": len(m.GmailIDs),
				"description":   m.Description,
				"account":       m.Filters.Account,
				"created_at":    m.CreatedAt.Format(time.RFC3339),
			}
			if m.Retryable() {
				row["succeeded"] = m.Execution.Succeeded
				row["failed"] = m.Execution.Failed
			}
			out = append(out, row)
		}
	}
	enc := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))

	return json.MarshalEncode(enc, out, json.Deterministic(true))
}

var showDeletionCmd = &cobra.Command{
	Use:   "show-deletion <batch-id>",
	Short: "Show details of a deletion batch",
	Args:  cobra.ExactArgs(1),
	RunE:  runShowDeletion,
}

func runShowDeletion(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	batchID := strings.TrimSpace(args[0])
	if batchID == "" {
		return errors.New("batch ID is required")
	}
	if !isDaemonCLISubprocess() {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}

	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	manifest, _, err := manager.GetManifest(batchID)
	if err != nil {
		return fmt.Errorf("get manifest: %w", err)
	}

	fmt.Print(manifest.FormatSummary())
	return nil
}

var cancelAll bool

var cancelDeletionCmd = &cobra.Command{
	Use:   "cancel-deletion [batch-id]",
	Short: "Cancel pending, in-progress, or failed deletion batches",
	Long: `Cancel deletion batches by ID, or use --all to cancel all pending, in-progress, and failed batches.
Messages already deleted at the source stay deleted.

Examples:
  msgvault cancel-deletion 20260202-195132-Senders-wingide-user
  msgvault cancel-deletion --all`,
	Args: cobra.MaximumNArgs(1),
	RunE: runCancelDeletion,
}

func runCancelDeletion(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if cancelAll && len(args) > 0 {
		return usageErr(cmd, errors.New("cannot use --all with a batch ID argument"))
	}
	if !isDaemonCLISubprocess() {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}

	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}

	if cancelAll {
		count := 0
		var listErrors []error
		for _, listFn := range []func() ([]*deletion.Manifest, error){
			manager.ListPending, manager.ListInProgress, manager.ListFailed,
		} {
			manifests, err := listFn()
			if err != nil {
				listErrors = append(listErrors, err)
				continue
			}
			for _, m := range manifests {
				if err := manager.CancelManifest(m.ID); err != nil {
					fmt.Printf("  Failed to cancel %s: %v\n", m.ID, err)
				} else {
					fmt.Printf("  Cancelled: %s\n", m.ID)
					count++
				}
			}
		}
		if len(listErrors) > 0 {
			for _, e := range listErrors {
				fmt.Fprintf(os.Stderr, "Warning: failed to list batches: %v\n", e)
			}
		}
		if count == 0 {
			if len(listErrors) > 0 {
				return errors.New("could not list batches to cancel")
			}
			fmt.Println("No pending, in-progress, or failed batches to cancel.")
		} else {
			fmt.Printf("Cancelled %d batch(es).\n", count)
		}
		return nil
	}

	if len(args) == 0 {
		// List available batches to help the user
		fmt.Println("No batch ID specified. Available batches:")
		fmt.Println()
		found := false
		for _, item := range []struct {
			label  string
			listFn func() ([]*deletion.Manifest, error)
		}{
			{"Pending", manager.ListPending},
			{"In Progress", manager.ListInProgress},
			{"Failed", manager.ListFailed},
		} {
			manifests, err := item.listFn()
			if err != nil || len(manifests) == 0 {
				continue
			}
			for _, m := range manifests {
				fmt.Printf("  [%s] %s (%d messages)\n", item.label, m.ID, len(m.GmailIDs))
				found = true
			}
		}
		if !found {
			fmt.Println("  (none)")
		}
		fmt.Println()
		return usageErr(cmd, errors.New("provide a batch ID or use --all"))
	}

	batchID := args[0]
	if err := manager.CancelManifest(batchID); err != nil {
		return fmt.Errorf("cancel manifest: %w", err)
	}

	fmt.Printf("Cancelled deletion batch: %s\n", batchID)
	return nil
}

var (
	// deletePermanent opts in to permanent batch deletion. Default is
	// trash (30-day Gmail recovery), which is the safer choice for the
	// deletion progression: every other rung
	// (dedup-hide, local hard delete) is locally reversible, so the
	// remote rung should be too unless the user explicitly says
	// otherwise.
	deletePermanent bool
	deleteHeadless  bool
	deleteYes       bool
	deleteDryRun    bool
	deleteList      bool
	deleteAccount   string
	deleteSourceID  int64
	// deletePlannedBatchIDs is an internal daemon-runner guard. The
	// foreground CLI receives this exact set from the planning endpoint after
	// showing the summary and confirmation prompt, then passes it to the
	// daemon subprocess so execution cannot sweep in newly staged batches.
	deletePlannedBatchIDs []string
)

const (
	deleteStagedConfirmedFlag                = "confirmed"
	deleteStagedSkipPreludeFlag              = "skip-prelude"
	deleteStagedPlannedBatchFlag             = "planned-batch"
	deleteStagedPlanFingerprintFlag          = "plan-fingerprint"
	deleteStagedScopeEscalationConfirmedFlag = "scope-escalation-confirmed"
	deleteStagedConfirmModePermanent         = "permanent"
	deleteStagedConfirmModeTrash             = "trash"
	deleteStagedScopeEscalationHeadline      = "PERMISSION UPGRADE REQUIRED"
)

// remoteDeleteEnvVar enables staged deletion execution for one command.
// Durable consent comes from the invoking CLI's deletion.remote_enabled
// config. Staging, listing, and inspecting manifests stay available
// unconditionally; only the destructive source-server call is gated.
const remoteDeleteEnvVar = "MSGVAULT_ENABLE_REMOTE_DELETE"

func remoteDeleteEnabled(daemonSubprocess bool, state *invocation) bool {
	var currentCfg *config.Config
	if state != nil {
		currentCfg = state.cfg
	}
	return os.Getenv(remoteDeleteEnvVar) == "1" ||
		(!daemonSubprocess && currentCfg != nil && currentCfg.Deletion.RemoteEnabled)
}

type deleteStagedPlanOptions struct {
	Invocation               *invocation
	BatchID                  string
	PlannedBatchIDs          []string
	Permanent                bool
	Yes                      bool
	DryRun                   bool
	List                     bool
	Account                  string
	SourceID                 int64
	SourceIDSet              bool
	ResolvedSourceType       string
	ResolvedSourceIdentifier string
	RemoteDeleteEnabled      bool
}

type deleteStagedPlan struct {
	Manager                   *deletion.Manager
	Manifests                 []*deletion.Manifest
	PlannedBatchIDs           []string
	PlanFingerprint           string
	ManifestDigests           map[string]string
	Stdout                    string
	NeedsExecution            bool
	NeedsConfirmation         bool
	ConfirmationMode          string
	NeedsScopeEscalation      bool
	ScopeEscalationHeadline   string
	ScopeEscalationBodyLines  []string
	ScopeEscalationCancelHint string
	ScopeEscalationAccount    string
	ScopeEscalationSourceType string
	ScopeEscalationOAuthApp   string
	BlockedError              string
	RemoteDeleteEnvVar        string
}

func buildDeleteStagedPlan(opts deleteStagedPlanOptions) (deleteStagedPlan, error) {
	if opts.Invocation == nil || opts.Invocation.cfg == nil {
		return deleteStagedPlan{}, errors.New("configuration is unavailable")
	}
	cfg := opts.Invocation.cfg
	if opts.SourceIDSet && opts.SourceID <= 0 {
		return deleteStagedPlan{}, newDeleteStagedUsageError(errors.New("source ID must be positive"))
	}
	if opts.SourceIDSet && strings.TrimSpace(opts.Account) != "" {
		return deleteStagedPlan{}, newDeleteStagedUsageError(errors.New("cannot use --account with --source-id"))
	}
	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return deleteStagedPlan{}, fmt.Errorf("create manager: %w", err)
	}

	var manifests []*deletion.Manifest
	switch {
	case len(opts.PlannedBatchIDs) > 0:
		for _, batchID := range opts.PlannedBatchIDs {
			manifest, err := loadExecutableDeletionManifest(manager, batchID)
			if err != nil {
				return deleteStagedPlan{}, err
			}
			manifests = append(manifests, manifest)
		}
	case opts.BatchID != "":
		manifest, err := loadExecutableDeletionManifest(manager, opts.BatchID)
		if err != nil {
			return deleteStagedPlan{}, err
		}
		manifests = append(manifests, manifest)
	default:
		pending, err := manager.ListPending()
		if err != nil {
			return deleteStagedPlan{}, fmt.Errorf("list pending: %w", err)
		}
		inProgress, err := manager.ListInProgress()
		if err != nil {
			return deleteStagedPlan{}, fmt.Errorf("list in progress: %w", err)
		}
		// In-progress records are authoritative: a claim crash can leave a
		// stale pending copy of a manifest that also (correctly) sits in
		// in_progress/. Planning from the stale copy would lose the stored
		// execution method, so keep only the in_progress record.
		manifests = append(manifests, inProgress...)
		claimed := make(map[string]struct{}, len(inProgress))
		for _, m := range inProgress {
			claimed[m.ID] = struct{}{}
		}
		for _, m := range pending {
			if _, ok := claimed[m.ID]; !ok {
				manifests = append(manifests, m)
			}
		}
	}
	var filterErr error
	manifests, filterErr = filterDeleteStagedManifests(manifests, opts)
	if filterErr != nil {
		return deleteStagedPlan{}, filterErr
	}
	if len(manifests) == 0 && opts.BatchID == "" && len(opts.PlannedBatchIDs) == 0 {
		failed, err := manager.ListFailed()
		if err != nil {
			return deleteStagedPlan{}, fmt.Errorf("list failed: %w", err)
		}
		for _, m := range failed {
			if m.Retryable() && (m.Source != nil || strings.TrimSpace(m.Filters.Account) != "") {
				manifests = append(manifests, m)
			}
		}
		manifests, err = filterFailedDeletionRetries(manifests, opts)
		if err != nil {
			return deleteStagedPlan{}, err
		}
	}
	var out strings.Builder
	manifestDigests := make(map[string]string, len(manifests))
	for _, manifest := range manifests {
		digest, err := manifest.Digest()
		if err != nil {
			return deleteStagedPlan{}, fmt.Errorf("validate batch %s: %w", manifest.ID, err)
		}
		manifestDigests[manifest.ID] = digest
	}
	plan := deleteStagedPlan{
		Manager:            manager,
		Manifests:          manifests,
		PlannedBatchIDs:    deleteStagedManifestIDs(manifests),
		PlanFingerprint:    fingerprintDeleteStagedPlan(manifests),
		ManifestDigests:    manifestDigests,
		RemoteDeleteEnvVar: remoteDeleteEnvVar,
	}
	if len(manifests) == 0 {
		out.WriteString("No staged deletions.\n")
		plan.Stdout = out.String()
		return plan, nil
	}

	if opts.List {
		totalMessages := 0
		fmt.Fprintf(&out, "Staged deletions: %d batch(es)\n\n", len(manifests))
		fmt.Fprintf(&out, "  %-25s  %-40s  %10s  %s\n", "ID", "Status", "Messages", "Description")
		fmt.Fprintf(&out, "  %-25s  %-40s  %10s  %s\n", "---", "------", "--------", "-----------")
		for _, m := range manifests {
			fmt.Fprintf(&out, "  %-25s  %-40s  %10d  %s\n",
				truncate(m.ID, 25),
				m.StatusLabel(),
				len(m.GmailIDs),
				truncate(m.Description, 40),
			)
			totalMessages += len(m.GmailIDs)
		}
		fmt.Fprintf(&out, "\nTotal: %d messages across %d batch(es)\n", totalMessages, len(manifests))
		out.WriteString("\nUse 'msgvault show-deletion <id>' for details.\n")
		out.WriteString("To execute, set '[deletion] remote_enabled = true' in the invoking CLI's config.toml for durable consent, then run 'msgvault delete-staged'.\n")
		out.WriteString("One-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged.\n")
		plan.Stdout = out.String()
		return plan, nil
	}

	// Everything below — the summary, the confirmation prompt, and the OAuth
	// scopes requested by the caller — is derived from opts.Permanent, while
	// execution honors the method a resumed batch was started with. Refuse
	// rather than let those disagree: resuming a permanent-delete batch
	// without --permanent would print "trash (recoverable)" and take a
	// trash confirmation for what is actually an unrecoverable deletion.
	if err := assertDeleteStagedMethodMatchesFlag(manifests, opts.Permanent); err != nil {
		return deleteStagedPlan{}, err
	}

	totalMessages := 0
	for _, m := range manifests {
		totalMessages += deleteStagedMessageCount(m)
	}

	method := "trash (recoverable)"
	if opts.Permanent {
		method = "PERMANENT DELETE (fast, no recovery)"
	}
	out.WriteString("Deletion Summary:\n")
	fmt.Fprintf(&out, "  Batches:  %d\n", len(manifests))
	fmt.Fprintf(&out, "  Messages: %d\n", totalMessages)
	fmt.Fprintf(&out, "  Method:   %s\n", method)
	out.WriteString("\n")
	for _, m := range manifests {
		suffix := ""
		if m.Retryable() {
			suffix = " [" + m.StatusLabel() + "]"
		}
		fmt.Fprintf(&out, "  %s: %d messages - %s%s\n", m.ID, deleteStagedMessageCount(m), m.Description, suffix)
	}
	out.WriteString("\n")

	if opts.DryRun {
		out.WriteString("Dry run - no messages will be deleted.\n")
		plan.Stdout = out.String()
		return plan, nil
	}
	if err := requireSingleDeletionSourceTuple(
		manifests, opts.SourceIDSet || strings.TrimSpace(opts.Account) != "",
	); err != nil {
		return deleteStagedPlan{}, err
	}

	plan.NeedsExecution = true
	if !opts.RemoteDeleteEnabled {
		plan.BlockedError = fmt.Sprintf(
			"remote deletion is gated; set [deletion] remote_enabled = true in the invoking CLI's config.toml for durable consent; one-command alternative: %s=1",
			remoteDeleteEnvVar,
		)
		plan.Stdout = out.String()
		return plan, nil
	}

	if opts.Permanent {
		plan.NeedsConfirmation = true
		plan.ConfirmationMode = deleteStagedConfirmModePermanent
	} else if !opts.Yes {
		plan.NeedsConfirmation = true
		plan.ConfirmationMode = deleteStagedConfirmModeTrash
	}
	plan.Stdout = out.String()
	return plan, nil
}

func requireSingleDeletionSourceTuple(manifests []*deletion.Manifest, selectorSet bool) error {
	var sourceType, identifier string
	hasUnboundLegacy := false
	for _, manifest := range manifests {
		if manifest.Version != 2 || manifest.Source == nil {
			if manifest.Version == 1 && strings.TrimSpace(manifest.Filters.Account) == "" {
				hasUnboundLegacy = true
			}
			continue
		}
		if sourceType == "" {
			sourceType, identifier = manifest.Source.Type, manifest.Source.Identifier
			continue
		}
		if sourceType != manifest.Source.Type || identifier != manifest.Source.Identifier {
			return newDeleteStagedUsageError(errors.New(
				"batches target multiple sources; select one batch or use --source-id"))
		}
	}
	if hasUnboundLegacy && !selectorSet {
		return newDeleteStagedUsageError(errors.New(
			"legacy deletion manifest does not identify a source; use --account or --source-id"))
	}
	return nil
}

func filterFailedDeletionRetries(failed []*deletion.Manifest, opts deleteStagedPlanOptions) ([]*deletion.Manifest, error) {
	scoped, err := filterDeleteStagedManifests(failed, opts)
	if err != nil || opts.List {
		return scoped, err
	}
	method := deleteStagedMethod(opts.Permanent)
	var matches []*deletion.Manifest
	for _, m := range scoped {
		if m.Execution.Method == method {
			matches = append(matches, m)
		}
	}
	if len(matches) == 0 {
		// Keep the mismatch so the planner can print the correct retry command.
		return scoped, nil
	}
	return matches, nil
}

func filterDeleteStagedManifests(manifests []*deletion.Manifest, opts deleteStagedPlanOptions) ([]*deletion.Manifest, error) {
	if len(opts.PlannedBatchIDs) > 0 {
		// The daemon planner already selected these exact IDs against the
		// current source catalog. The subprocess still verifies the plan
		// fingerprint and resolves the selector again before any remote call.
		return manifests, nil
	}
	if !opts.SourceIDSet && strings.TrimSpace(opts.Account) == "" {
		return manifests, nil
	}
	explicit := opts.BatchID != "" || len(opts.PlannedBatchIDs) > 0
	filtered := make([]*deletion.Manifest, 0, len(manifests))
	for _, manifest := range manifests {
		var matches bool
		switch {
		case opts.SourceIDSet:
			matches = manifest.Version == 2 && manifest.Source != nil &&
				manifest.Source.Type == opts.ResolvedSourceType &&
				manifest.Source.Identifier == opts.ResolvedSourceIdentifier
			if manifest.Version == 1 {
				legacyAccount := strings.TrimSpace(manifest.Filters.Account)
				matches = legacyAccount == "" || legacyAccount == opts.ResolvedSourceIdentifier
			}
		case manifest.Version == 2 && manifest.Source != nil:
			matches = manifest.Source.Identifier == opts.Account
		default:
			matches = manifest.Filters.Account == "" || manifest.Filters.Account == opts.Account
		}
		if matches {
			filtered = append(filtered, manifest)
			continue
		}
		if explicit {
			return nil, newDeleteStagedUsageError(fmt.Errorf("batch %s does not match the requested source", manifest.ID))
		}
	}
	return filtered, nil
}

// deleteStagedMessageCount counts the messages the next run will try to delete.
func deleteStagedMessageCount(m *deletion.Manifest) int {
	if m.Retryable() {
		return len(m.Execution.FailedIDs)
	}
	return len(m.GmailIDs)
}

func deleteStagedFailureCommand(planned, claimed *deletion.Manifest) string {
	cmd := deleteStagedRetryCommand(claimed)
	if planned.Version == 1 && strings.TrimSpace(planned.Filters.Account) == "" {
		cmd += fmt.Sprintf(" --source-id %d", claimed.Source.ID)
	}
	return cmd
}

func deleteStagedRetryCommand(m *deletion.Manifest) string {
	cmd := "msgvault delete-staged " + m.ID
	if m.Execution.Method == deletion.MethodDelete {
		cmd += " --permanent"
	}
	return cmd
}

func deleteStagedMethod(permanent bool) deletion.Method {
	if permanent {
		return deletion.MethodDelete
	}
	return deletion.MethodTrash
}

// assertDeleteStagedMethodMatchesFlag rejects a run whose --permanent flag
// disagrees with the method a batch was already started with.
// A resumed batch is executed with its persisted method (and the executor
// refuses a mismatch outright), so continuing here would confirm one
// operation and perform another.
func assertDeleteStagedMethodMatchesFlag(manifests []*deletion.Manifest, permanent bool) error {
	wantMethod := deleteStagedMethod(permanent)
	for _, m := range manifests {
		if m.Execution == nil {
			continue
		}
		if m.Execution.Method == wantMethod {
			continue
		}
		rerun := deleteStagedRetryCommand(m)
		return fmt.Errorf(
			"batch %s was started with method %q and must be resumed with it; rerun with '%s'",
			m.ID, m.Execution.Method, rerun)
	}
	return nil
}

func loadExecutableDeletionManifest(manager *deletion.Manager, batchID string) (*deletion.Manifest, error) {
	manifest, _, err := manager.GetManifest(batchID)
	if err != nil {
		return nil, fmt.Errorf("get manifest: %w", err)
	}
	if manifest.Status != deletion.StatusPending && manifest.Status != deletion.StatusInProgress && !manifest.Retryable() {
		return nil, fmt.Errorf("batch %s is %s, cannot execute", batchID, manifest.Status)
	}
	return manifest, nil
}

func deleteStagedManifestIDs(manifests []*deletion.Manifest) []string {
	ids := make([]string, 0, len(manifests))
	for _, manifest := range manifests {
		ids = append(ids, manifest.ID)
	}
	return ids
}

func fingerprintDeleteStagedPlan(manifests []*deletion.Manifest) string {
	if len(manifests) == 0 {
		return ""
	}
	data, err := json.Marshal(manifests, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("marshal deletion plan fingerprint: %v", err))
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type deleteStagedTarget struct {
	Account string
	Source  *store.Source
}

type deleteStagedUsageError struct {
	err error
}

func (e deleteStagedUsageError) Error() string {
	return e.err.Error()
}

func (e deleteStagedUsageError) Unwrap() error {
	return e.err
}

func newDeleteStagedUsageError(err error) error {
	return deleteStagedUsageError{err: err}
}

func isDeleteStagedUsageError(err error) bool {
	var usageErr deleteStagedUsageError
	return errors.As(err, &usageErr)
}

func resolveDeleteStagedTarget(
	ctx context.Context,
	st *store.Store,
	manifests []*deletion.Manifest,
	requestedAccount string,
) (deleteStagedTarget, error) {
	return resolveDeleteStagedTargetWithSourceID(ctx, st, manifests, requestedAccount, 0, false)
}

func resolveDeleteStagedTargetWithSourceID(
	ctx context.Context,
	st *store.Store,
	manifests []*deletion.Manifest,
	requestedAccount string,
	requestedSourceID int64,
	requestedSourceIDSet bool,
) (deleteStagedTarget, error) {
	var durable *deletion.SourceReference
	for _, manifest := range manifests {
		if err := manifest.ValidateVersion(); err != nil {
			return deleteStagedTarget{}, fmt.Errorf("batch %s: %w", manifest.ID, err)
		}
		if manifest.Version != 2 {
			continue
		}
		if durable == nil {
			copyRef := *manifest.Source
			durable = &copyRef
			continue
		}
		if durable.Type != manifest.Source.Type || durable.Identifier != manifest.Source.Identifier {
			return deleteStagedTarget{}, newDeleteStagedUsageError(errors.New(
				"batches target multiple sources; select one batch or use --source-id"))
		}
	}

	if durable != nil {
		source, err := st.GetSourceByTypeAndIdentifier(ctx, durable.Type, durable.Identifier)
		if err != nil {
			return deleteStagedTarget{}, err
		}
		if !canDeleteAtSource(source.SourceType) {
			return deleteStagedTarget{}, fmt.Errorf("source %d is not a gmail, imap or msmail source", source.ID)
		}
		if requestedSourceIDSet {
			selected, selectErr := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{
				SourceID: requestedSourceID, SourceIDSet: true,
			})
			if selectErr != nil {
				return deleteStagedTarget{}, selectErr
			}
			if selected.SourceType != durable.Type || selected.Identifier != durable.Identifier {
				return deleteStagedTarget{}, newDeleteStagedUsageError(fmt.Errorf(
					"requested source ID resolves to %s/%s, which does not match manifest source %s/%s",
					selected.SourceType, selected.Identifier, durable.Type, durable.Identifier))
			}
		}
		if strings.TrimSpace(requestedAccount) != "" {
			selected, selectErr := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: requestedAccount})
			if selectErr != nil {
				return deleteStagedTarget{}, selectErr
			}
			if selected.SourceType != durable.Type || selected.Identifier != durable.Identifier {
				return deleteStagedTarget{}, newDeleteStagedUsageError(fmt.Errorf(
					"requested account resolves to %s/%s, which does not match manifest source %s/%s",
					selected.SourceType, selected.Identifier, durable.Type, durable.Identifier))
			}
		}
		for _, manifest := range manifests {
			if manifest.Version == 1 && manifest.Filters.Account != "" && manifest.Filters.Account != source.Identifier {
				return deleteStagedTarget{}, newDeleteStagedUsageError(fmt.Errorf(
					"batch %s is for account %s, not %s", manifest.ID, manifest.Filters.Account, source.Identifier))
			}
		}
		return deleteStagedTarget{Account: source.Identifier, Source: source}, nil
	}

	selector := sourceops.Selector{Account: requestedAccount, SourceID: requestedSourceID, SourceIDSet: requestedSourceIDSet}
	if !requestedSourceIDSet && strings.TrimSpace(requestedAccount) == "" {
		accountSet := make(map[string]struct{})
		for _, manifest := range manifests {
			if manifest.Filters.Account != "" {
				accountSet[manifest.Filters.Account] = struct{}{}
			}
		}
		if len(accountSet) != 1 {
			return deleteStagedTarget{}, newDeleteStagedUsageError(errors.New(
				"legacy deletion manifests do not identify one unambiguous account; use --account or --source-id"))
		}
		for account := range accountSet {
			selector.Account = account
		}
	}
	source, err := sourceops.ResolveExactOneContext(ctx, st, selector)
	if err != nil {
		return deleteStagedTarget{}, err
	}
	if !canDeleteAtSource(source.SourceType) {
		return deleteStagedTarget{}, fmt.Errorf("source %d is not a gmail, imap or msmail source", source.ID)
	}
	for _, manifest := range manifests {
		if manifest.Filters.Account != "" && manifest.Filters.Account != source.Identifier {
			return deleteStagedTarget{}, newDeleteStagedUsageError(fmt.Errorf(
				"batch %s is for account %s, not %s", manifest.ID, manifest.Filters.Account, source.Identifier))
		}
	}
	return deleteStagedTarget{Account: source.Identifier, Source: source}, nil
}

// canDeleteAtSource reports whether delete-staged has a client for a source type.
func canDeleteAtSource(sourceType string) bool {
	return slices.Contains(sourceops.ExecutableDeletionSourceTypes(), sourceType)
}

type deleteStagedScopeEscalation struct {
	Needed            bool
	Account           string
	BatchDelete       bool
	ClientSecretsPath config.OAuthApp
	Headline          string
	BodyLines         []string
	CancelHint        string
}

func deleteStagedScopeEscalationForSource(ctx context.Context,
	account string,
	src *store.Source,
	permanent bool,
	clientSecretsPath config.OAuthApp,
	state *invocation,
) (deleteStagedScopeEscalation, error) {
	if src == nil || src.SourceType != sourceTypeGmail {
		return deleteStagedScopeEscalation{}, nil
	}
	requiredScopes := oauth.Scopes
	if permanent {
		requiredScopes = oauth.ScopesDeletion
	}
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil || state.logger == nil {
		return deleteStagedScopeEscalation{}, errors.New("configuration is unavailable")
	}
	oauthMgr, err := oauth.NewManagerWithCredentials(ctx, clientSecretsPath, state.cfg.TokensDir(), state.cfg.OAuth.Tokens, state.logger, requiredScopes)
	if err != nil {
		return deleteStagedScopeEscalation{}, wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), state.cfg)
	}
	info, err := oauthMgr.InspectToken(ctx, account)
	if err != nil && oauthMgr.CommandTokens() {
		return deleteStagedScopeEscalation{}, err
	}
	if len(info.Scopes) == 0 {
		if permanent && info.Exists {
			return newDeleteStagedScopeEscalation(account, permanent, clientSecretsPath), nil
		}
		return deleteStagedScopeEscalation{}, nil
	}
	if grantCoversDeletion(info.Scopes, permanent) {
		return deleteStagedScopeEscalation{}, nil
	}
	return newDeleteStagedScopeEscalation(account, permanent, clientSecretsPath), nil
}

// msmailScopeEscalation reports whether a Graph mail token lacks
// Mail.ReadWrite. Trash and permanent delete need the same scope.
func msmailScopeEscalation(account string, src *store.Source, state *invocation) (deleteStagedScopeEscalation, error) {
	if state == nil || state.cfg == nil || state.logger == nil {
		return deleteStagedScopeEscalation{}, errors.New("configuration is unavailable")
	}
	mgr, err := newGraphMailWriteManager(state, src)
	if err != nil {
		return deleteStagedScopeEscalation{}, err
	}
	ok, err := mgr.HasScopes(account)
	if err != nil {
		return deleteStagedScopeEscalation{}, fmt.Errorf("read Microsoft Graph mail token for %s: %w", account, err)
	}
	if ok {
		return deleteStagedScopeEscalation{}, nil
	}
	return deleteStagedScopeEscalation{
		Needed:   true,
		Account:  account,
		Headline: deleteStagedScopeEscalationHeadline,
		BodyLines: []string{
			"Deletion requires the Microsoft Graph Mail.ReadWrite permission.",
			"",
			"Your current token can only read mail. Sign in to grant read and",
			"write access to this mailbox. Your existing token keeps working",
			"until the new grant succeeds.",
		},
		CancelHint: "Cancelled.",
	}, nil
}

// grantCoversDeletion reports whether an account's granted scopes already
// permit the requested deletion, so no re-consent prompt is needed.
//
// Trashing is a capability question, not a scope-list question: gmail.modify
// grants it, and the broader full-access scope grants it too, being a superset.
// Requiring every member of oauth.Scopes would prompt an account that holds
// full access but not modify to "upgrade" to permissions it already exceeds —
// reachable as soon as read-only accounts exist, since narrowing to read-only
// and later escalating for permanent deletion produces exactly that grant.
//
// Permanent deletion still requires the full-access scope; modify does not
// cover batchDelete.
func grantCoversDeletion(grantedScopes []string, permanent bool) bool {
	if slices.Contains(grantedScopes, oauth.ScopeGmailFull) {
		return true
	}
	if permanent {
		return false
	}
	return slices.Contains(grantedScopes, oauth.ScopeGmailModify)
}

func newDeleteStagedScopeEscalation(
	account string,
	permanent bool,
	clientSecretsPath config.OAuthApp,
) deleteStagedScopeEscalation {
	return deleteStagedScopeEscalation{
		Needed:            true,
		Account:           account,
		BatchDelete:       permanent,
		ClientSecretsPath: clientSecretsPath,
		Headline:          deleteStagedScopeEscalationHeadline,
		BodyLines:         deletionScopeEscalationPrompt(permanent),
		CancelHint:        "Cancelled.",
	}
}

var deleteStagedCmd = &cobra.Command{
	Use:     "delete-staged [batch-id]",
	PreRunE: refuseBlankSelector("batch ID", "account"),
	Short:   "Execute staged deletions",
	Long: `Execute staged deletion batches.

Without a batch ID, runs pending and in-progress batches. If there are none,
retries batches with failed messages. Pass a batch ID to retry that batch at
any time. A retry covers only the failed messages and must use the same mode,
so add --permanent if the first run used it. The command exits non-zero if any
message could not be deleted.

By default, messages are moved to the trash: Gmail Trash (recoverable for
30 days), or Deleted Items for Microsoft Graph mail.
Use --permanent for permanent deletion (no recovery).
The default is trash because every other rung of the deletion progression
in msgvault is locally reversible; the remote rung is too unless the user
explicitly opts out of recoverability.

Starting in v0.20.0, remote deletion remains permanently opt-in. In the
invoking CLI's config.toml, enable it durably with:

  [deletion]
  remote_enabled = true

Or enable one command with MSGVAULT_ENABLE_REMOTE_DELETE=1. Both mechanisms
are permanent; there is no planned automatic removal of the guardrail. A
remote daemon's deletion section is not policy for a command invoked
elsewhere. Staging and read-only modes (--list, --dry-run) work without the
gate.

Examples:
  msgvault delete-staged --list         # Show staged batches (always allowed)
  msgvault delete-staged --dry-run      # Preview without executing (always allowed)
  msgvault delete-staged                 # With durable config consent
  msgvault delete-staged batch-123       # Execute one batch, or retry its failed messages
  msgvault delete-staged --permanent     # With durable config consent
  MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged --yes  # One command`,
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		logger := state.logger
		daemonSubprocess := isDaemonCLISubprocess()
		if !daemonSubprocess {
			return runDeleteStagedHTTP(cmd, args)
		}

		confirmed, err := cmd.Flags().GetBool(deleteStagedConfirmedFlag)
		if err != nil {
			return fmt.Errorf("read --%s flag: %w", deleteStagedConfirmedFlag, err)
		}
		skipPrelude, err := cmd.Flags().GetBool(deleteStagedSkipPreludeFlag)
		if err != nil {
			return fmt.Errorf("read --%s flag: %w", deleteStagedSkipPreludeFlag, err)
		}
		planFingerprint, err := cmd.Flags().GetString(deleteStagedPlanFingerprintFlag)
		if err != nil {
			return fmt.Errorf("read --%s flag: %w", deleteStagedPlanFingerprintFlag, err)
		}
		scopeEscalationConfirmed, err := cmd.Flags().GetBool(deleteStagedScopeEscalationConfirmedFlag)
		if err != nil {
			return fmt.Errorf("read --%s flag: %w", deleteStagedScopeEscalationConfirmedFlag, err)
		}
		batchID := ""
		if len(args) > 0 {
			batchID = args[0]
		}
		plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
			Invocation:          state,
			BatchID:             batchID,
			PlannedBatchIDs:     deletePlannedBatchIDs,
			Permanent:           deletePermanent,
			Yes:                 deleteYes,
			DryRun:              deleteDryRun,
			List:                deleteList,
			Account:             deleteAccount,
			SourceID:            deleteSourceID,
			SourceIDSet:         cmd.Flags().Changed("source-id"),
			RemoteDeleteEnabled: remoteDeleteEnabled(daemonSubprocess, invocationFromCommand(cmd)),
		})
		if err != nil {
			return err
		}
		if planFingerprint != "" && plan.PlanFingerprint != planFingerprint {
			return errors.New("staged deletion plan changed since confirmation; run msgvault delete-staged again")
		}
		if !skipPrelude {
			_, _ = fmt.Fprint(cmd.OutOrStdout(), plan.Stdout)
		}
		if !plan.NeedsExecution {
			return nil
		}
		if plan.BlockedError != "" {
			return errors.New(plan.BlockedError)
		}
		if plan.NeedsConfirmation && !confirmed {
			ok, err := confirmDeleteStaged(cmd.InOrStdin(), cmd.OutOrStdout(), plan.ConfirmationMode)
			if err != nil || !ok {
				return err
			}
		}
		manager := plan.Manager
		manifests := plan.Manifests

		release, err := acquireDirectSQLiteWriteLock(cmd.Context(), cfg, state)
		if err != nil {
			return err
		}
		defer release()

		// Open database early so we can resolve account identifiers.
		dbPath := cfg.DatabaseDSN()
		s, err := store.Open(dbPath)
		if err != nil {
			return fmt.Errorf("open database: %w", err)
		}
		defer func() { _ = s.Close() }()

		if err := s.InitSchema(); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
		if err := runStartupMigrationsContext(cmd.Context(), s, state); err != nil {
			return fmt.Errorf("startup migrations: %w", err)
		}
		// Resolve the target before any durable claim. The digest-checked claim
		// below rejects a manifest replacement between this preflight and the
		// remote call, while the direct write lock keeps the source catalog
		// stable for the duration of the command.
		target, err := resolveDeleteStagedTargetWithSourceID(
			cmd.Context(),
			s, manifests, deleteAccount, deleteSourceID, cmd.Flags().Changed("source-id"),
		)
		if err != nil {
			if isDeleteStagedUsageError(err) {
				return usageErr(cmd, err)
			}
			return err
		}
		account := target.Account
		src := target.Source

		// Set up context with cancellation
		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()

		// Handle Ctrl+C gracefully
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigChan
			fmt.Println("\nInterrupted. Saving checkpoint...")
			cancel()
		}()

		// For Gmail, handle scope escalation before building the client.
		// buildAPIClient uses standard scopes; deletion may need elevated ones.
		// Service-account flows get scopes via the JWT assertion (no stored
		// token), so the scope-escalation prompt only applies to browser OAuth.
		var clientSecretsPath config.OAuthApp
		if src.SourceType == sourceTypeGmail {
			if !cfg.OAuth.HasAnyConfig() {
				return errOAuthNotConfigured(cfg)
			}
			appName := sourceOAuthApp(src)
			isServiceAccount := cfg.OAuth.ServiceAccountKeyFor(appName) != ""

			if !isServiceAccount {
				clientSecretsPath, err = cfg.OAuth.CredentialsFor(appName)
				if err != nil {
					return err
				}

				escalation, err := deleteStagedScopeEscalationForSource(ctx, account, src, deletePermanent, clientSecretsPath, state)
				if err != nil {
					return err
				}
				if escalation.Needed {
					if scopeEscalationConfirmed {
						if err := authorizeDeletionScopeEscalation(ctx, escalation.Account, escalation.BatchDelete, escalation.ClientSecretsPath); err != nil {
							return err
						}
					} else {
						if err := promptDeletionScopeEscalation(ctx, escalation.Account, escalation.BatchDelete, escalation.ClientSecretsPath); err != nil {
							if errors.Is(err, errUserCanceled) {
								return nil
							}
							return err
						}
					}
				}
			}
		}

		if src.SourceType == sourceTypeMSMail {
			escalation, err := msmailScopeEscalation(account, src, state)
			if err != nil {
				return err
			}
			if escalation.Needed {
				if !scopeEscalationConfirmed {
					ok, err := promptScopeEscalationConfirmation(os.Stdin, os.Stdout,
						escalation.Headline, escalation.BodyLines, escalation.CancelHint)
					if err != nil || !ok {
						return err
					}
				}
				if err := authorizeGraphMailWrite(ctx, account, sourceOAuthApp(src), state); err != nil {
					return err
				}
			}
		}

		// Build API client — reuses the same factory as sync.
		getOAuthMgr := func(ctx context.Context, appName string) (*oauth.Manager, error) {
			secretsPath := clientSecretsPath
			if secretsPath.ClientSecrets == "" && secretsPath.ClientSecretsCommand == nil {
				var err error
				secretsPath, err = cfg.OAuth.CredentialsFor(appName)
				if err != nil {
					return nil, err
				}
			}
			scopes := oauth.Scopes
			if deletePermanent {
				scopes = oauth.ScopesDeletion
			}
			return oauth.NewManagerWithCredentials(ctx, secretsPath, cfg.TokensDir(), cfg.OAuth.Tokens, logger, scopes)
		}
		// For permanent deletion (not trash), service-account flows need the
		// elevated mail.google.com scope; trash-only uses the standard set.
		saScopes := oauth.Scopes
		if deletePermanent {
			saScopes = oauth.ScopesDeletion
		}
		var client gmail.MessageDeleter
		if src.SourceType == sourceTypeMSMail {
			mgr, err := newGraphMailWriteManager(state, src)
			if err != nil {
				return err
			}
			tokenFn, err := mgr.TokenSource(ctx, account)
			if err != nil {
				return err
			}
			client = msmail.NewClient(msmail.GraphBaseURL, tokenFn, msmailQPS)
		} else {
			apiClient, err := buildAPIClient(ctx, src, getOAuthMgr, saScopes)
			if err != nil {
				return err
			}
			defer func() { _ = apiClient.Close() }()
			client = apiClient
		}

		progress := &CLIDeletionProgress{}
		executor := deletion.NewExecutor(manager, s, client).
			WithSourceID(src.ID).
			WithLogger(logger).
			WithProgress(progress)
		method := deletion.MethodTrash
		if deletePermanent {
			method = deletion.MethodDelete
		}

		return runDeleteStagedExecution(func(markCacheDirty func()) (retErr error) {
			var retries []string
			defer func() {
				if progress.failed > 0 {
					retErr = errors.Join(retErr, fmt.Errorf("%d messages could not be deleted; retry with:\n%s", progress.failed, strings.Join(retries, "\n")))
				}
			}()
			// Claim each manifest immediately before its executor call. All
			// credential, scope, and client setup has completed by this point,
			// and a later batch is never left claimed if an earlier/later claim
			// fails.
			for i, plannedManifest := range manifests {
				m, claimErr := manager.ClaimManifestWithDigest(
					plannedManifest.ID, method, plan.ManifestDigests[plannedManifest.ID], &deletion.SourceReference{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier},
				)
				if claimErr != nil {
					return fmt.Errorf("claim batch %s: %w", plannedManifest.ID, claimErr)
				}
				if i > 0 {
					fmt.Println()
				}
				fmt.Printf("  [%d/%d] %s (%d messages)\n", i+1, len(manifests), m.Description, deleteStagedMessageCount(plannedManifest))

				before := progress.failed
				var execErr error
				// The confirmed method wins: the summary, the confirmation, and
				// the OAuth scopes above all describe this flag. Planning already
				// refused a batch whose stored method disagrees, and the executor
				// refuses again before touching a message, so a batch resumed
				// through the wrong path fails loudly instead of silently
				// switching between trash and permanent deletion.
				useTrash := !deletePermanent
				markCacheDirty()

				if useTrash {
					// Use individual trash calls (slower but recoverable)
					opts := deletion.DefaultExecuteOptions()
					opts.Method = deletion.MethodTrash
					execErr = executor.Execute(ctx, m.ID, opts)
				} else {
					// Use batch delete for permanent deletion (fast - 1 API call per 1000 messages)
					execErr = executor.ExecuteBatch(ctx, m.ID)
				}

				if progress.failed > before {
					retries = append(retries, deleteStagedFailureCommand(plannedManifest, m))
				}
				if execErr != nil {
					if ctx.Err() != nil {
						fmt.Println("\nInterrupted. Run again to resume.")
						return nil
					}

					// A concurrent cancel (e.g. from the web UI/daemon) moved this
					// batch out of in_progress. Report it plainly and move on to the
					// next batch rather than surfacing it as a failure.
					if errors.Is(execErr, deletion.ErrManifestCancelled) {
						fmt.Printf("  Cancelled: %s\n", m.ID)
						continue
					}

					if src.SourceType == sourceTypeMSMail && isInsufficientScopeError(execErr) {
						return fmt.Errorf(
							"graph mail delete for %s was denied: add the delegated Mail.ReadWrite "+
								"permission to the app registration, grant consent, then run delete-staged again: %w",
							account, execErr,
						)
					}

					// Check if this is a scope error - offer to re-authorize (Gmail only)
					if src.SourceType == sourceTypeGmail && isInsufficientScopeError(execErr) {
						if cfg.OAuth.ServiceAccountKeyFor(sourceOAuthApp(src)) != "" {
							return fmt.Errorf(
								"service account lacks required Gmail deletion scope for %s: "+
									"authorize https://mail.google.com/ for the service account client "+
									"in Google Admin Console, then run delete-staged again",
								account,
							)
						}
						if err := promptDeletionScopeEscalation(ctx, account, !useTrash, clientSecretsPath); err != nil {
							if errors.Is(err, errUserCanceled) {
								return nil
							}
							return err
						}
						fmt.Println("Run delete-staged again to continue.")
						return nil
					}

					logger.Warn("deletion failed", "batch", m.ID, "error", execErr)
					return fmt.Errorf("delete batch %s: %w", m.ID, execErr)
				}
			}

			if progress.failed == 0 {
				fmt.Println("\nDeletion complete!")
			}
			return nil
		}, func() error {
			return rebuildCacheAfterWrite(ctx, dbPath, state)
		})
	},
}

func runDeleteStagedExecution(work func(markCacheDirty func()) error, refreshCache func() error) error {
	cacheDirty := false
	workErr := work(func() { cacheDirty = true })
	if !cacheDirty {
		return workErr
	}
	return errors.Join(workErr, refreshCache())
}

func runDeleteStagedHTTP(cmd *cobra.Command, args []string) error {
	batchID := ""
	if len(args) > 0 {
		batchID = args[0]
	}
	remoteDeleteAllowed := remoteDeleteEnabled(false, invocationFromCommand(cmd))
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	plan, err := st.PlanCLIDeleteStaged(cmd.Context(), daemonclient.CLIDeleteStagedPlanRequest{
		BatchID:             batchID,
		Permanent:           deletePermanent,
		Yes:                 deleteYes,
		DryRun:              deleteDryRun,
		List:                deleteList,
		Account:             deleteAccount,
		SourceID:            deleteStagedSourceIDPtr(cmd),
		RemoteDeleteEnabled: remoteDeleteAllowed,
	})
	if err != nil {
		return err
	}
	if plan != nil && plan.Stdout != "" {
		_, _ = fmt.Fprint(cmd.OutOrStdout(), plan.Stdout)
	}
	if plan == nil || !plan.NeedsExecution {
		return nil
	}
	if plan.BlockedError != "" {
		return errors.New(plan.BlockedError)
	}
	promptInput := bufio.NewReader(cmd.InOrStdin())
	if plan.NeedsConfirmation {
		ok, err := confirmDeleteStaged(promptInput, cmd.OutOrStdout(), plan.ConfirmationMode)
		if err != nil || !ok {
			return err
		}
	}
	if plan.NeedsScopeEscalation {
		ok, err := promptScopeEscalationConfirmation(
			promptInput,
			cmd.OutOrStdout(),
			plan.ScopeEscalationHeadline,
			plan.ScopeEscalationBodyLines,
			plan.ScopeEscalationCancelHint,
		)
		if err != nil || !ok {
			return err
		}
		if err := preflightDeleteStagedScopeEscalation(cmd.Context(), plan); err != nil {
			return err
		}
		if err := cmd.Flags().Set(deleteStagedScopeEscalationConfirmedFlag, "true"); err != nil {
			return fmt.Errorf("set --%s after scope confirmation: %w", deleteStagedScopeEscalationConfirmedFlag, err)
		}
	}
	if len(plan.PlannedBatchIDs) == 0 || plan.PlanFingerprint == "" {
		return errors.New("delete-staged plan response did not include pinned batch IDs; upgrade the daemon and retry")
	}
	if err := cmd.Flags().Set(deleteStagedConfirmedFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after confirmation: %w", deleteStagedConfirmedFlag, err)
	}
	if err := cmd.Flags().Set(deleteStagedSkipPreludeFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after planning: %w", deleteStagedSkipPreludeFlag, err)
	}
	if plan.PlanFingerprint != "" {
		if err := cmd.Flags().Set(deleteStagedPlanFingerprintFlag, plan.PlanFingerprint); err != nil {
			return fmt.Errorf("set --%s after planning: %w", deleteStagedPlanFingerprintFlag, err)
		}
	}
	if plan.ResolvedSourceID != nil {
		deleteAccount = ""
		if accountFlag := cmd.Flags().Lookup("account"); accountFlag != nil {
			accountFlag.Changed = false
		}
		if err := cmd.Flags().Set("source-id", strconv.FormatInt(*plan.ResolvedSourceID, 10)); err != nil {
			return fmt.Errorf("set resolved deletion source ID: %w", err)
		}
	}
	for _, batchID := range plan.PlannedBatchIDs {
		if err := cmd.Flags().Set(deleteStagedPlannedBatchFlag, batchID); err != nil {
			return fmt.Errorf("set --%s after planning: %w", deleteStagedPlannedBatchFlag, err)
		}
	}
	var env map[string]string
	if remoteDeleteAllowed {
		env = map[string]string{remoteDeleteEnvVar: "1"}
	}
	return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, nil, env)
}

func deleteStagedSourceIDPtr(cmd *cobra.Command) *int64 {
	if !cmd.Flags().Changed("source-id") {
		return nil
	}
	value := deleteSourceID
	return &value
}

// preflightDeleteStagedScopeEscalation performs the confirmed Gmail or Graph scope
// upgrade in this process for local daemons, so the browser consent never
// runs in the daemon subprocess while it holds the operation gate. After a
// successful preflight the subprocess re-checks the token, finds the scopes
// present, and skips its own authorization. Remote daemons keep the
// subprocess-side flow because tokens live on that host, as do older daemons
// whose plan response does not name the escalation account.
func preflightDeleteStagedScopeEscalation(ctx context.Context, plan *daemonclient.CLIDeleteStagedPlan) error {
	state := invocationFromContext(ctx)
	if IsRemoteMode(state) || plan.ScopeEscalationAccount == "" {
		return nil
	}
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if plan.ScopeEscalationSourceType == sourceTypeMSMail {
		return authorizeGraphMailWrite(ctx, plan.ScopeEscalationAccount, plan.ScopeEscalationOAuthApp, state)
	}
	clientSecretsPath, err := state.cfg.OAuth.CredentialsFor(plan.ScopeEscalationOAuthApp)
	if err != nil {
		return err
	}
	return authorizeDeletionScopeEscalation(ctx, plan.ScopeEscalationAccount, deletePermanent, clientSecretsPath)
}

func authorizeGraphMailWrite(ctx context.Context, account, appName string, state *invocation) error {
	src := &store.Source{OAuthApp: sql.NullString{String: appName, Valid: appName != ""}}
	mgr, err := newGraphMailWriteManager(state, src)
	if err != nil {
		return err
	}
	if deleteHeadless {
		mgr.UseDeviceCode()
	}
	if err := mgr.Authorize(ctx, account); err != nil {
		return fmt.Errorf("authorize Microsoft Graph mail: %w", err)
	}
	return nil
}

func confirmDeleteStaged(in io.Reader, out io.Writer, mode string) (bool, error) {
	reader := stagedDeletePromptReader(in)
	switch mode {
	case deleteStagedConfirmModePermanent:
		_, _ = fmt.Fprint(out, `Type "delete" to confirm permanent deletion (no recovery): `)
		answer, ok, err := readStagedDeletePromptLine(reader)
		if err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		if !ok || strings.TrimSpace(answer) != "delete" {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		return true, nil
	case deleteStagedConfirmModeTrash:
		_, _ = fmt.Fprint(out, "Proceed with deletion? Messages move to the trash, where you can restore them. [y/N]: ")
		answer, ok, err := readStagedDeletePromptLine(reader)
		if err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		if !isYesAnswer(strings.TrimSpace(strings.ToLower(answer))) {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown delete-staged confirmation mode %q", mode)
	}
}

func stagedDeletePromptReader(in io.Reader) *bufio.Reader {
	if reader, ok := in.(*bufio.Reader); ok {
		return reader
	}
	return bufio.NewReader(in)
}

func readStagedDeletePromptLine(reader *bufio.Reader) (string, bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		if !errors.Is(err, io.EOF) {
			return "", false, fmt.Errorf("read prompt line: %w", err)
		}
		if line == "" {
			return "", false, nil
		}
	}
	return strings.TrimSpace(line), true, nil
}

func planCLIDeleteStaged(
	ctx context.Context,
	st *store.Store,
	req api.CLIDeleteStagedPlanRequest,
) (api.CLIDeleteStagedPlanResponse, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return api.CLIDeleteStagedPlanResponse{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	var resolvedSource *store.Source
	if req.SourceID != nil {
		resolved, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{
			Account: req.Account, SourceID: *req.SourceID, SourceIDSet: true,
		})
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		resolvedSource = resolved
	} else if strings.TrimSpace(req.Account) != "" {
		resolved, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: req.Account})
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		resolvedSource = resolved
	}
	resolvedSourceID := int64(0)
	resolvedSourceType := ""
	resolvedSourceIdentifier := ""
	if resolvedSource != nil {
		resolvedSourceID = resolvedSource.ID
		resolvedSourceType = resolvedSource.SourceType
		resolvedSourceIdentifier = resolvedSource.Identifier
	}
	plan, err := buildDeleteStagedPlan(deleteStagedPlanOptions{
		Invocation:               state,
		BatchID:                  req.BatchID,
		Permanent:                req.Permanent,
		Yes:                      req.Yes,
		DryRun:                   req.DryRun,
		List:                     req.List,
		SourceID:                 resolvedSourceID,
		SourceIDSet:              resolvedSource != nil,
		ResolvedSourceType:       resolvedSourceType,
		ResolvedSourceIdentifier: resolvedSourceIdentifier,
		RemoteDeleteEnabled:      req.RemoteDeleteEnabled,
	})
	if err != nil {
		return api.CLIDeleteStagedPlanResponse{}, err
	}
	if plan.NeedsExecution && req.RemoteDeleteEnabled {
		target, err := resolveDeleteStagedTargetWithSourceID(
			ctx,
			st, plan.Manifests, "", resolvedSourceID, resolvedSource != nil,
		)
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		if target.Source.SourceType == sourceTypeMSMail {
			escalation, err := msmailScopeEscalation(target.Account, target.Source, state)
			if err != nil {
				return api.CLIDeleteStagedPlanResponse{}, err
			}
			if escalation.Needed {
				plan.NeedsScopeEscalation = true
				plan.ScopeEscalationHeadline = escalation.Headline
				plan.ScopeEscalationBodyLines = escalation.BodyLines
				plan.ScopeEscalationCancelHint = escalation.CancelHint
				plan.ScopeEscalationAccount = escalation.Account
				plan.ScopeEscalationSourceType = target.Source.SourceType
				plan.ScopeEscalationOAuthApp = sourceOAuthApp(target.Source)
			}
		}
		if target.Source.SourceType == sourceTypeGmail {
			if !cfg.OAuth.HasAnyConfig() {
				return api.CLIDeleteStagedPlanResponse{}, errOAuthNotConfigured(cfg)
			}
			appName := sourceOAuthApp(target.Source)
			if cfg.OAuth.ServiceAccountKeyFor(appName) == "" {
				clientSecretsPath, err := cfg.OAuth.CredentialsFor(appName)
				if err != nil {
					return api.CLIDeleteStagedPlanResponse{}, err
				}
				escalation, err := deleteStagedScopeEscalationForSource(ctx, target.Account, target.Source, req.Permanent, clientSecretsPath, state)
				if err != nil {
					return api.CLIDeleteStagedPlanResponse{}, err
				}
				if escalation.Needed {
					plan.NeedsScopeEscalation = true
					plan.ScopeEscalationHeadline = escalation.Headline
					plan.ScopeEscalationBodyLines = escalation.BodyLines
					plan.ScopeEscalationCancelHint = escalation.CancelHint
					plan.ScopeEscalationAccount = escalation.Account
					plan.ScopeEscalationSourceType = target.Source.SourceType
					plan.ScopeEscalationOAuthApp = appName
				}
			}
		}
	}
	var resolvedSourceIDPtr *int64
	if resolvedSource != nil {
		resolvedSourceIDPtr = &resolvedSourceID
	}
	return api.CLIDeleteStagedPlanResponse{
		Stdout:                    plan.Stdout,
		NeedsExecution:            plan.NeedsExecution,
		NeedsConfirmation:         plan.NeedsConfirmation,
		ConfirmationMode:          plan.ConfirmationMode,
		PlannedBatchIDs:           plan.PlannedBatchIDs,
		PlanFingerprint:           plan.PlanFingerprint,
		ResolvedSourceID:          resolvedSourceIDPtr,
		NeedsScopeEscalation:      plan.NeedsScopeEscalation,
		ScopeEscalationHeadline:   plan.ScopeEscalationHeadline,
		ScopeEscalationBodyLines:  plan.ScopeEscalationBodyLines,
		ScopeEscalationCancelHint: plan.ScopeEscalationCancelHint,
		ScopeEscalationAccount:    plan.ScopeEscalationAccount,
		ScopeEscalationSourceType: plan.ScopeEscalationSourceType,
		ScopeEscalationOAuthApp:   plan.ScopeEscalationOAuthApp,
		BlockedError:              plan.BlockedError,
		RemoteDeleteEnvVar:        plan.RemoteDeleteEnvVar,
	}, nil
}

// isTTY reports whether stdout is connected to a terminal.
func isTTY() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// CLIDeletionProgress reports deletion progress to the terminal.
type CLIDeletionProgress struct {
	failed       int
	total        int
	resumeOffset int // messages already processed before this run
	startTime    time.Time
	lastPrint    time.Time
	tty          bool
}

func (p *CLIDeletionProgress) OnStart(total, alreadyProcessed int) {
	p.total = total
	p.resumeOffset = alreadyProcessed
	p.startTime = time.Now()
	p.lastPrint = time.Time{} // Force first print
	p.tty = isTTY()
	// Show initial progress immediately so it doesn't look like it's hanging
	p.OnProgress(alreadyProcessed, 0, 0)
}

func (p *CLIDeletionProgress) OnProgress(processed, succeeded, failed int) {
	if p.total <= 0 {
		return
	}
	if time.Since(p.lastPrint) < 500*time.Millisecond {
		return
	}
	p.lastPrint = time.Now()

	pct := float64(processed) / float64(p.total) * 100
	elapsed := time.Since(p.startTime)

	bar := p.progressBar(pct, 30)

	var eta string
	processedThisRun := processed - p.resumeOffset
	if processedThisRun > 0 && processed < p.total {
		remaining := time.Duration(float64(elapsed) / float64(processedThisRun) * float64(p.total-processed))
		eta = cliprogress.FormatDuration(remaining, cliprogress.DurationCompactMinutes) + " remaining"
	} else if processed >= p.total {
		eta = cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes) + " elapsed"
	} else {
		eta = "calculating..."
	}

	status := fmt.Sprintf("  %s %.1f%%  %d/%d", bar, pct, processed, p.total)
	if failed > 0 {
		status += fmt.Sprintf("  (%d failed)", failed)
	}
	status += "  " + eta
	if p.tty {
		fmt.Printf("\r\033[K%s", status)
	} else {
		fmt.Println(status)
	}
}

func (p *CLIDeletionProgress) progressBar(pct float64, width int) string {
	style := cliprogress.DeletionStyle
	style.Width = width
	return cliprogress.FormatBar(pct, style)
}

func (p *CLIDeletionProgress) OnComplete(succeeded, failed int) {
	p.failed += failed
	elapsed := time.Since(p.startTime)
	// Clear the progress line
	if p.tty {
		fmt.Print("\r\033[K")
	}
	if failed == 0 {
		fmt.Printf("  Done: %d deleted in %s\n",
			succeeded, cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes))
	} else {
		fmt.Printf("  Done: %d deleted, %d failed in %s\n",
			succeeded, failed, cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes))
	}
}

// Helper functions.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return textutil.PrefixBytes(s, maxLen-3) + "..."
}

func limitManifests(manifests []*deletion.Manifest, maxN int) []*deletion.Manifest {
	if len(manifests) <= maxN {
		return manifests
	}
	return manifests[:maxN]
}

// errUserCanceled is returned when the user declines scope escalation.
var errUserCanceled = errors.New("user canceled scope escalation")

func promptScopeEscalationConfirmation(
	in io.Reader,
	out io.Writer,
	headline string,
	bodyLines []string,
	cancelHint string,
) (bool, error) {
	if _, err := fmt.Fprintln(out, "\n"+strings.Repeat("=", 70)); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out, headline); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out, strings.Repeat("=", 70)); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	for _, line := range bodyLines {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return false, fmt.Errorf("write scope escalation prompt: %w", err)
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprint(out, "Upgrade permissions now? [y/N]: "); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	answer, ok, err := readStagedDeletePromptLine(stagedDeletePromptReader(in))
	if err != nil {
		return false, fmt.Errorf("read scope escalation confirmation: %w", err)
	}
	if !ok {
		return false, errors.New("no confirmation input (stdin closed)")
	}
	if !isYesAnswer(strings.TrimSpace(strings.ToLower(answer))) {
		if cancelHint != "" {
			if _, err := fmt.Fprintln(out, cancelHint); err != nil {
				return false, fmt.Errorf("write scope escalation cancellation: %w", err)
			}
		} else {
			if _, err := fmt.Fprintln(out, "Cancelled."); err != nil {
				return false, fmt.Errorf("write scope escalation cancellation: %w", err)
			}
		}
		return false, nil
	}
	return true, nil
}

// promptScopeEscalation is the generic re-consent flow. It explains why a
// permission upgrade is needed (headline + bodyLines), asks the user, and on
// "yes" re-authorizes with requiredScopes, returning nil on success. The caller
// should re-create its OAuth manager afterward.
//
// The existing token is NOT deleted up front. Authorize runs a fresh consent and
// only overwrites the token file (atomically) AFTER the new grant is validated
// for the right account; on any cancellation or failure it returns an error
// without touching the existing file. Deleting first — as this flow used to —
// would, on a headless host with no reachable browser, leave the account with no
// token at all and break its scheduled syncs. So on success the new token
// replaces the old in place, and on failure the old token is left intact.
//
// requiredScopes MUST list EVERY scope the account still needs, not just the new
// one: browserFlow uses ApprovalForce with no include_granted_scopes, so
// re-consent REPLACES the granted scope set. Omitting a previously-granted scope
// silently drops it (e.g. dropping Gmail when adding Calendar).
func promptScopeEscalation(
	ctx context.Context,
	account string,
	requiredScopes []string,
	headline string,
	bodyLines []string,
	cancelHint string,
	mgr *oauth.Manager,
) error {
	ok, err := promptScopeEscalationConfirmation(os.Stdin, os.Stdout, headline, bodyLines, cancelHint)
	if err != nil {
		return err
	}
	if !ok {
		return errUserCanceled
	}

	return authorizeScopeEscalation(ctx, account, requiredScopes, mgr)
}

func authorizeScopeEscalation(
	ctx context.Context,
	account string,
	requiredScopes []string,
	mgr *oauth.Manager,
) error {
	// Re-authorize with the upgraded scope set. We deliberately do NOT delete
	// the existing token first: Authorize overwrites it atomically only after a
	// successful, validated grant, so the old token survives a cancelled or
	// failed flow (e.g. on a headless host).
	fmt.Println("\nStarting OAuth flow...")
	fmt.Println()

	if err := mgr.WithScopes(requiredScopes).Authorize(ctx, account); err != nil {
		return fmt.Errorf("authorize: %w", err)
	}

	fmt.Println("\nAuthorization successful!")
	return nil
}

// promptDeletionScopeEscalation is the deletion-specific wrapper that maps the
// batchDelete bool to the right scopes/copy and delegates to the generic helper.
func promptDeletionScopeEscalation(ctx context.Context, account string, batchDelete bool, clientSecretsPath config.OAuthApp) error {
	requiredScopes, mgr, err := deletionEscalationSelection(ctx, account, batchDelete, clientSecretsPath)
	if err != nil {
		return err
	}
	return promptScopeEscalation(ctx, account, requiredScopes,
		deleteStagedScopeEscalationHeadline, deletionScopeEscalationPrompt(batchDelete), "Cancelled.", mgr)
}

func authorizeDeletionScopeEscalation(ctx context.Context, account string, batchDelete bool, clientSecretsPath config.OAuthApp) error {
	requiredScopes, mgr, err := deletionEscalationSelection(ctx, account, batchDelete, clientSecretsPath)
	if err != nil {
		return err
	}
	return authorizeScopeEscalation(ctx, account, requiredScopes, mgr)
}

func deletionScopeEscalationPrompt(batchDelete bool) []string {
	if !batchDelete {
		return []string{
			"Trash deletion requires Gmail modify permissions.",
			"",
			"Your current OAuth token doesn't include the gmail.modify scope.",
			"To proceed, msgvault needs to re-authorize with modify access.",
		}
	}
	return []string{
		"Batch deletion requires elevated Gmail permissions.",
		"",
		"Your current OAuth token was granted with limited permissions that",
		"don't include batch delete. To proceed, msgvault will re-authorize",
		"this account with full Gmail access (mail.google.com scope). Your",
		"existing token keeps working until the new grant succeeds.",
		"",
		"This elevated permission allows msgvault to permanently delete",
		"messages in bulk. You can revoke access anytime at:",
		"  https://myaccount.google.com/permissions",
	}
}

func deletionEscalationScopesForAccountWithState(ctx context.Context, account string, batchDelete bool, credentials config.OAuthApp) ([]string, error) {
	scopes, _, err := deletionEscalationSelection(ctx, account, batchDelete, credentials)
	return scopes, err
}

func deletionEscalationSelection(ctx context.Context, account string, batchDelete bool, credentials config.OAuthApp) ([]string, *oauth.Manager, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, nil, errors.New("configuration is unavailable")
	}
	mgr, err := oauth.NewManagerWithCredentials(ctx, credentials, state.cfg.TokensDir(), state.cfg.OAuth.Tokens, state.logger, oauth.ScopesGmailCalendar)
	if err != nil {
		return nil, nil, fmt.Errorf("create oauth manager: %w", err)
	}
	info, err := mgr.InspectToken(ctx, account)
	if err != nil && mgr.CommandTokens() {
		return nil, nil, err
	}
	return deletionEscalationScopes(batchDelete, info.Scopes), mgr.WithTokenInfo(account, info), nil
}

func deletionEscalationScopes(batchDelete bool, existingScopes []string) []string {
	required := oauth.Scopes
	if batchDelete {
		required = oauth.ScopesDeletion
	}
	scopes := append([]string(nil), existingScopes...)
	for _, scope := range required {
		scopes = appendScopeIfMissing(scopes, scope)
	}
	return scopes
}

func appendScopeIfMissing(scopes []string, scope string) []string {
	if slices.Contains(scopes, scope) {
		return scopes
	}
	return append(scopes, scope)
}

// isInsufficientScopeError checks if an error is due to missing OAuth scopes.
func isInsufficientScopeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
		strings.Contains(msg, "insufficient authentication scopes") ||
		strings.Contains(msg, "Insufficient Permission") ||
		errors.Is(err, msgraph.ErrForbidden) // Graph mail without Mail.ReadWrite
}

func init() {
	deleteStagedCmd.Flags().BoolVar(&deleteHeadless, "headless", false, "Use device-code sign-in for Microsoft Graph permission upgrades")
	deleteStagedCmd.Flags().BoolVar(&deletePermanent, "permanent", false, "DESTRUCTIVE: permanently delete via batch API instead of moving to trash (fast, no recovery)")
	deleteStagedCmd.Flags().BoolVarP(&deleteYes, "yes", "y", false, "Skip confirmation")
	deleteStagedCmd.Flags().BoolVar(&deleteDryRun, "dry-run", false, "Show what would be deleted")
	deleteStagedCmd.Flags().BoolVarP(&deleteList, "list", "l", false, "List staged batches without executing")
	deleteStagedCmd.Flags().StringVar(&deleteAccount, "account", "", "Account to use (Gmail, IMAP or Microsoft Graph mail)")
	deleteStagedCmd.Flags().Int64Var(&deleteSourceID, "source-id", 0, "Exact source ID to use")
	deleteStagedCmd.Flags().Bool(deleteStagedConfirmedFlag, false, "Internal confirmation marker")
	deleteStagedCmd.Flags().Bool(deleteStagedSkipPreludeFlag, false, "Internal planning marker")
	deleteStagedCmd.Flags().StringArrayVar(&deletePlannedBatchIDs, deleteStagedPlannedBatchFlag, nil, "Internal planned batch marker")
	deleteStagedCmd.Flags().String(deleteStagedPlanFingerprintFlag, "", "Internal plan fingerprint marker")
	deleteStagedCmd.Flags().Bool(deleteStagedScopeEscalationConfirmedFlag, false, "Internal scope escalation marker")
	_ = deleteStagedCmd.Flags().MarkHidden(deleteStagedConfirmedFlag)
	_ = deleteStagedCmd.Flags().MarkHidden(deleteStagedSkipPreludeFlag)
	_ = deleteStagedCmd.Flags().MarkHidden(deleteStagedPlannedBatchFlag)
	_ = deleteStagedCmd.Flags().MarkHidden(deleteStagedPlanFingerprintFlag)
	_ = deleteStagedCmd.Flags().MarkHidden(deleteStagedScopeEscalationConfirmedFlag)

	deleteStagedCmd.MarkFlagsMutuallyExclusive("permanent", "yes")
	deleteStagedCmd.MarkFlagsMutuallyExclusive("account", "source-id")
	listDeletionsCmd.Flags().BoolVar(&listDeletionsJSON, flagJSON, false, "Output as JSON with full batch IDs")
	rootCmd.AddCommand(listDeletionsCmd)
	rootCmd.AddCommand(showDeletionCmd)
	cancelDeletionCmd.Flags().BoolVar(&cancelAll, "all", false, "Cancel all pending, in-progress, and failed batches")
	rootCmd.AddCommand(cancelDeletionCmd)
	rootCmd.AddCommand(deleteStagedCmd)
}
