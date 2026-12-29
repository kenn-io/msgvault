// Package deletioncmd plans staged deletion commands for the CLI and daemon.
package deletioncmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

const (
	ConfirmPermanent = "permanent"
	ConfirmTrash     = "trash"
)

// RemoteDeleteEnvVar enables staged deletion execution for one command.
// Durable consent comes from the invoking CLI's deletion.remote_enabled
// config. Staging, listing, and inspecting manifests stay available
// unconditionally; only the destructive source-server call is gated.
const RemoteDeleteEnvVar = "MSGVAULT_ENABLE_REMOTE_DELETE"

type PlanOptions struct {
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

type Plan struct {
	Manager           *deletion.Manager
	Manifests         []*deletion.Manifest
	PlannedBatchIDs   []string
	PlanFingerprint   string
	ManifestDigests   map[string]string
	Stdout            string
	NeedsExecution    bool
	NeedsConfirmation bool
	ConfirmationMode  string
	BlockedError      string
}

// BuildPlan selects batches and describes the confirmation needed before execution.
func BuildPlan(dataDir string, opts PlanOptions) (Plan, error) {
	if opts.SourceIDSet && opts.SourceID <= 0 {
		return Plan{}, newDeleteStagedUsageError(errors.New("source ID must be positive"))
	}
	if opts.SourceIDSet && strings.TrimSpace(opts.Account) != "" {
		return Plan{}, newDeleteStagedUsageError(errors.New("cannot use --account with --source-id"))
	}
	deletionsDir := filepath.Join(dataDir, "deletions")
	manager, err := deletion.NewManager(deletionsDir)
	if err != nil {
		return Plan{}, fmt.Errorf("create manager: %w", err)
	}

	var manifests []*deletion.Manifest
	switch {
	case len(opts.PlannedBatchIDs) > 0:
		for _, batchID := range opts.PlannedBatchIDs {
			manifest, err := loadExecutableDeletionManifest(manager, batchID)
			if err != nil {
				return Plan{}, err
			}
			manifests = append(manifests, manifest)
		}
	case opts.BatchID != "":
		manifest, err := loadExecutableDeletionManifest(manager, opts.BatchID)
		if err != nil {
			return Plan{}, err
		}
		manifests = append(manifests, manifest)
	default:
		pending, err := manager.ListPending()
		if err != nil {
			return Plan{}, fmt.Errorf("list pending: %w", err)
		}
		inProgress, err := manager.ListInProgress()
		if err != nil {
			return Plan{}, fmt.Errorf("list in progress: %w", err)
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
		return Plan{}, filterErr
	}
	if len(manifests) == 0 && opts.BatchID == "" && len(opts.PlannedBatchIDs) == 0 {
		failed, err := manager.ListFailed()
		if err != nil {
			return Plan{}, fmt.Errorf("list failed: %w", err)
		}
		for _, m := range failed {
			if m.Retryable() && (m.Source != nil || strings.TrimSpace(m.Filters.Account) != "") {
				manifests = append(manifests, m)
			}
		}
		manifests, err = filterFailedDeletionRetries(manifests, opts)
		if err != nil {
			return Plan{}, err
		}
	}
	var out strings.Builder
	manifestDigests := make(map[string]string, len(manifests))
	for _, manifest := range manifests {
		digest, err := manifest.Digest()
		if err != nil {
			return Plan{}, fmt.Errorf("validate batch %s: %w", manifest.ID, err)
		}
		manifestDigests[manifest.ID] = digest
	}
	plan := Plan{
		Manager:         manager,
		Manifests:       manifests,
		PlannedBatchIDs: deleteStagedManifestIDs(manifests),
		PlanFingerprint: fingerprintDeleteStagedPlan(manifests),
		ManifestDigests: manifestDigests,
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
				clioutput.Truncate(m.ID, 25),
				m.StatusLabel(),
				len(m.GmailIDs),
				clioutput.Truncate(m.Description, 40),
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
		return Plan{}, err
	}

	totalMessages := 0
	for _, m := range manifests {
		totalMessages += MessageCount(m)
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
		fmt.Fprintf(&out, "  %s: %d messages - %s%s\n", m.ID, MessageCount(m), m.Description, suffix)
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
		return Plan{}, err
	}

	plan.NeedsExecution = true
	if !opts.RemoteDeleteEnabled {
		plan.BlockedError = fmt.Sprintf(
			"remote deletion is gated; set [deletion] remote_enabled = true in the invoking CLI's config.toml for durable consent; one-command alternative: %s=1",
			RemoteDeleteEnvVar,
		)
		plan.Stdout = out.String()
		return plan, nil
	}

	if opts.Permanent {
		plan.NeedsConfirmation = true
		plan.ConfirmationMode = ConfirmPermanent
	} else if !opts.Yes {
		plan.NeedsConfirmation = true
		plan.ConfirmationMode = ConfirmTrash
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

func filterFailedDeletionRetries(failed []*deletion.Manifest, opts PlanOptions) ([]*deletion.Manifest, error) {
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

func filterDeleteStagedManifests(manifests []*deletion.Manifest, opts PlanOptions) ([]*deletion.Manifest, error) {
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

// MessageCount counts the messages the next run will try to delete.
func MessageCount(m *deletion.Manifest) int {
	if m.Retryable() {
		return len(m.Execution.FailedIDs)
	}
	return len(m.GmailIDs)
}

func FailureCommand(planned, claimed *deletion.Manifest) string {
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

type Target struct {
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

func IsUsageError(err error) bool {
	var usageErr deleteStagedUsageError
	return errors.As(err, &usageErr)
}

func ResolveTarget(
	ctx context.Context,
	st *store.Store,
	manifests []*deletion.Manifest,
	requestedAccount string,
	requestedSourceID int64,
	requestedSourceIDSet bool,
) (Target, error) {
	var durable *deletion.SourceReference
	for _, manifest := range manifests {
		if err := manifest.ValidateVersion(); err != nil {
			return Target{}, fmt.Errorf("batch %s: %w", manifest.ID, err)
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
			return Target{}, newDeleteStagedUsageError(errors.New(
				"batches target multiple sources; select one batch or use --source-id"))
		}
	}

	if durable != nil {
		source, err := st.GetSourceByTypeAndIdentifier(ctx, durable.Type, durable.Identifier)
		if err != nil {
			return Target{}, err
		}
		if !canDeleteAtSource(source.SourceType) {
			return Target{}, fmt.Errorf("source %d is not a gmail, imap or msmail source", source.ID)
		}
		if requestedSourceIDSet {
			selected, selectErr := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{
				SourceID: requestedSourceID, SourceIDSet: true,
			})
			if selectErr != nil {
				return Target{}, selectErr
			}
			if selected.SourceType != durable.Type || selected.Identifier != durable.Identifier {
				return Target{}, newDeleteStagedUsageError(fmt.Errorf(
					"requested source ID resolves to %s/%s, which does not match manifest source %s/%s",
					selected.SourceType, selected.Identifier, durable.Type, durable.Identifier))
			}
		}
		if strings.TrimSpace(requestedAccount) != "" {
			selected, selectErr := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: requestedAccount})
			if selectErr != nil {
				return Target{}, selectErr
			}
			if selected.SourceType != durable.Type || selected.Identifier != durable.Identifier {
				return Target{}, newDeleteStagedUsageError(fmt.Errorf(
					"requested account resolves to %s/%s, which does not match manifest source %s/%s",
					selected.SourceType, selected.Identifier, durable.Type, durable.Identifier))
			}
		}
		for _, manifest := range manifests {
			if manifest.Version == 1 && manifest.Filters.Account != "" && manifest.Filters.Account != source.Identifier {
				return Target{}, newDeleteStagedUsageError(fmt.Errorf(
					"batch %s is for account %s, not %s", manifest.ID, manifest.Filters.Account, source.Identifier))
			}
		}
		return Target{Account: source.Identifier, Source: source}, nil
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
			return Target{}, newDeleteStagedUsageError(errors.New(
				"legacy deletion manifests do not identify one unambiguous account; use --account or --source-id"))
		}
		for account := range accountSet {
			selector.Account = account
		}
	}
	source, err := sourceops.ResolveExactOneContext(ctx, st, selector)
	if err != nil {
		return Target{}, err
	}
	if !canDeleteAtSource(source.SourceType) {
		return Target{}, fmt.Errorf("source %d is not a gmail, imap or msmail source", source.ID)
	}
	for _, manifest := range manifests {
		if manifest.Filters.Account != "" && manifest.Filters.Account != source.Identifier {
			return Target{}, newDeleteStagedUsageError(fmt.Errorf(
				"batch %s is for account %s, not %s", manifest.ID, manifest.Filters.Account, source.Identifier))
		}
	}
	return Target{Account: source.Identifier, Source: source}, nil
}

// canDeleteAtSource reports whether delete-staged has a client for a source type.
func canDeleteAtSource(sourceType string) bool {
	return slices.Contains(sourceops.ExecutableDeletionSourceTypes(), sourceType)
}
