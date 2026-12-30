// Package dedupcmd plans and executes email and chat deduplication.
package dedupcmd

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliscope"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
)

// Options holds the flags for one deduplication command.
type Options struct {
	DryRun                 bool
	noBackup               bool
	Prefer                 string
	contentHash            bool
	undo                   []string
	account                string
	collection             string
	deleteFromSourceServer bool
	yes                    bool
	planConfirmed          bool
	planFingerprint        string
	sourcePlans            []string
	sourceID               int64
	AcrossConversations    bool
	chatPairs              []string
}

// BindFlags registers deduplication options and their mutual exclusions.
func (opts *Options) BindFlags(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&opts.AcrossConversations, "across-conversations", false, "Preview or hide reviewed exact Beeper chat duplicates across conversations")
	cmd.Flags().StringArrayVar(&opts.chatPairs, "pair", nil, "Reviewed archive:live:fingerprint token (repeatable)")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false,
		"Scan and report only; do not modify data")
	cmd.Flags().BoolVar(&opts.noBackup, "no-backup", false,
		"Skip database backup before merging (backup covers pre-dedup state for all sources, not per-batch)")
	cmd.Flags().StringVar(&opts.Prefer, "prefer", "",
		"Comma-separated source type preference order "+
			"(default: gmail,imap,msmail,mbox,emlx,hey)")
	cmd.Flags().BoolVar(&opts.contentHash, "content-hash", false,
		"Also detect duplicates by normalized raw MIME content")
	cmd.Flags().StringArrayVar(&opts.undo, "undo", nil,
		"Undo a previous dedup run by batch ID "+
			"(repeat for multiple batches; failures on one batch do not "+
			"skip later batches and errors are aggregated; cannot be "+
			"combined with --account or --collection)")
	cmd.Flags().StringVar(&opts.account, "account", "",
		"Scope dedup to one account; never crosses source boundaries")
	cmd.Flags().StringVar(&opts.collection, "collection", "",
		"Dedup across every member of a collection; opts into "+
			"cross-source comparison (use --dry-run to preview)")
	cmd.MarkFlagsMutuallyExclusive("account", "collection")
	// --undo executes a write; --dry-run promises no writes. Reject the
	// combination explicitly rather than silently letting --undo win.
	cmd.MarkFlagsMutuallyExclusive("dry-run", "undo")
	// --undo is keyed by batch ID; the batch already records its scope.
	// Combining --undo with --account/--collection is meaningless and
	// would force a stale-account lookup before reaching the undo path.
	cmd.MarkFlagsMutuallyExclusive("undo", "account")
	cmd.MarkFlagsMutuallyExclusive("undo", "collection")
	cmd.Flags().BoolVar(&opts.deleteFromSourceServer,
		"delete-dups-from-source-server", false,
		"DESTRUCTIVE: stage equivalent same-source duplicates for remote deletion "+
			"(execution requires durable [deletion] remote_enabled = true in the "+
			"invoking CLI config, or MSGVAULT_ENABLE_REMOTE_DELETE=1 for one command)")
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false,
		"Skip confirmation prompt")
	cmd.Flags().BoolVar(&opts.planConfirmed, "dedup-plan-confirmed", false,
		"Internal daemon confirmation marker")
	cmd.Flags().StringVar(&opts.planFingerprint, "dedup-plan-fingerprint", "",
		"Internal daemon dedup plan fingerprint")
	cmd.Flags().StringArrayVar(&opts.sourcePlans, "dedup-source-plan", nil,
		"Internal daemon per-source dedup plan")
	cmd.Flags().Int64Var(&opts.sourceID, "dedup-source-id", 0,
		"Internal daemon source scope")
	_ = cmd.Flags().MarkHidden("dedup-plan-confirmed")
	_ = cmd.Flags().MarkHidden("dedup-plan-fingerprint")
	_ = cmd.Flags().MarkHidden("dedup-source-plan")
	_ = cmd.Flags().MarkHidden("dedup-source-id")
	// --undo restores rows from a recorded batch; none of the
	// scan/merge/stage flags below apply. Reject the combinations
	// explicitly so a user invoking
	// `msgvault deduplicate --undo X --delete-dups-from-source-server`
	// gets an error instead of having the destructive flag silently
	// ignored.
	cmd.MarkFlagsMutuallyExclusive("undo", "delete-dups-from-source-server")
	cmd.MarkFlagsMutuallyExclusive("undo", "prefer")
	cmd.MarkFlagsMutuallyExclusive("undo", "content-hash")
	cmd.MarkFlagsMutuallyExclusive("undo", "no-backup")
	cmd.MarkFlagsMutuallyExclusive("undo", "yes")
	for _, flag := range []string{"collection", "content-hash", "prefer", "delete-dups-from-source-server", "undo"} {
		cmd.MarkFlagsMutuallyExclusive("across-conversations", flag)
	}
}

// RunLocal runs after the daemon subprocess has acquired the appropriate archive access.
func (opts *Options) RunLocal(cmd *cobra.Command, st *store.Store, cfg *config.Config, logger *slog.Logger) error {
	var err error
	// dbPath is the on-disk filesystem path used by VACUUM INTO
	// backup; resolving it now also rejects non-file DSNs (e.g.
	// postgres://) up-front rather than at the first backup attempt.
	var dbPath string
	if len(opts.undo) == 0 && (!opts.AcrossConversations || (!opts.DryRun && !opts.noBackup)) {
		dbPath, err = cfg.DatabasePath()
		if err != nil {
			return fmt.Errorf("resolve database path: %w", err)
		}
	}

	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")

	// --undo operates on a recorded batch ID; scope is captured in the
	// batch itself. Cobra rejects --undo combined with --account or
	// --collection, so by the time we reach this branch undo can run
	// without resolving scope flags (a stale or renamed account would
	// otherwise block a valid undo).
	if len(opts.undo) > 0 {
		undoConfig := dedup.Config{DeletionsDir: deletionsDir}
		engine := dedup.NewEngine(st, undoConfig, logger)
		var allStillRunning []string
		var undoErrs []error
		for _, batchID := range opts.undo {
			restored, stillRunning, err := engine.Undo(cmd.Context(), batchID)
			// Undo is best-effort: database rows may have been restored
			// even if cancelling deletion manifests failed. Always report
			// the restored count and any still-running manifests before
			// continuing so the user isn't left thinking the undo did
			// nothing. Errors aggregate across batches so a failure on
			// one batch ID doesn't skip the rest.
			fmt.Fprintf(cmd.OutOrStdout(), "Restored %d messages from batch %q.\n",
				restored, batchID)
			allStillRunning = append(allStillRunning, stillRunning...)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(),
					"\nError cancelling one or more deletion manifests "+
						"for batch %q:\n  %v\n", batchID, err)
				undoErrs = append(undoErrs, fmt.Errorf("undo dedup %q: %w", batchID, err))
			}
		}
		printStillRunningWarning(cmd.OutOrStdout(), allStillRunning)
		return errors.Join(undoErrs...)
	}

	if opts.AcrossConversations {
		sourceID, err := cliscope.ResolveBeeperSourceID(cmd.Context(), st, opts.account)
		if err != nil {
			return err
		}
		return opts.runChat(cmd, st, dbPath, sourceID)
	}

	var preferenceWarnings io.Writer = cmd.ErrOrStderr()
	if opts.planConfirmed {
		preferenceWarnings = nil
	}
	preference := SourcePreference(opts.Prefer, preferenceWarnings)
	scope, err := resolveDeduplicateScope(cmd.Context(), st, deduplicateScopeRequest{
		Account:    opts.account,
		Collection: opts.collection,
		SourceID:   opts.sourceID,
	})
	if err != nil {
		return err
	}

	config := dedup.Config{
		SourcePreference:           preference,
		ContentHashFallback:        opts.contentHash,
		DryRun:                     opts.DryRun,
		AccountSourceIDs:           scope.SourceIDs,
		Account:                    scope.DisplayName,
		ScopeIsCollection:          scope.IsCollection,
		DeleteDupsFromSourceServer: opts.deleteFromSourceServer,
		DeletionsDir:               deletionsDir,
	}

	if len(scope.SourceIDs) > 0 {
		bySource, err := loadPerSourceIdentities(cmd.Context(), st, scope.SourceIDs)
		if err != nil {
			return fmt.Errorf("load per-source identities: %w", err)
		}
		config.IdentityAddressesBySource = bySource
		if len(bySource) > 0 {
			logger.Info("dedup per-source identities loaded",
				"sources", len(bySource))
		}
	}

	if scope.IntroStdout != "" && !opts.planConfirmed {
		fmt.Fprint(cmd.OutOrStdout(), scope.IntroStdout)
	}

	if len(scope.SourceIDs) == 0 {
		// Per-source path constructs its own scoped engines per
		// source, so no top-level engine is needed here.
		return opts.runPerSource(cmd, cmd.OutOrStdout(), st, dbPath, config, logger)
	}

	// Single-account/single-collection path uses one engine shared
	// across the whole scope.
	engine := dedup.NewEngine(st, config, logger)
	return opts.runOnce(cmd, cmd.OutOrStdout(), st, dbPath, config, engine)
}

// CanUseDaemonRunner reports whether execution needs no interactive plan.
func (opts *Options) CanUseDaemonRunner() bool {
	return opts.DryRun || opts.yes || len(opts.undo) > 0
}

// Confirm previews the daemon plan and binds the approved fingerprints to cmd.
func (opts *Options) Confirm(cmd *cobra.Command, st *daemonclient.Client) (bool, error) {
	plan, err := st.PlanCLIDeduplicate(cmd.Context(), daemonclient.CLIDeduplicatePlanRequest{
		Account:                    opts.account,
		Collection:                 opts.collection,
		Prefer:                     opts.Prefer,
		ContentHash:                opts.contentHash,
		DeleteDupsFromSourceServer: opts.deleteFromSourceServer,
	})
	if err != nil {
		return false, fmt.Errorf("plan deduplicate: %w", err)
	}
	if plan == nil {
		return false, errors.New("deduplicate plan response was empty")
	}
	out := cmd.OutOrStdout()
	if plan.PrefixStdout != "" {
		_, _ = fmt.Fprint(out, plan.PrefixStdout)
	}

	promptReader := newDedupPromptReader(cmd)
	approved := make([]daemonclient.CLIDeduplicatePlanItem, 0, len(plan.Items))
	for _, item := range plan.Items {
		if item.Stdout != "" {
			_, _ = fmt.Fprint(out, item.Stdout)
		}
		if !item.NeedsConfirmation {
			continue
		}
		if item.PlanFingerprint == "" {
			return false, errors.New("deduplicate plan response did not include a fingerprint; upgrade the daemon and retry")
		}
		printDeduplicateBackfillPromptNote(cmd, item)
		printDeduplicatePrompt(cmd, item)
		ok, err := readDedupYesNo(promptReader)
		if err != nil {
			return false, err
		}
		if !ok {
			if item.SourceID > 0 {
				_, _ = fmt.Fprintln(out, "Skipped.")
				continue
			}
			_, _ = fmt.Fprintln(out, "Aborted.")
			return false, nil
		}
		approved = append(approved, item)
	}
	if plan.FooterStdout != "" {
		_, _ = fmt.Fprint(out, plan.FooterStdout)
	}
	if len(approved) == 0 {
		return false, nil
	}

	if err := cmd.Flags().Set("yes", "true"); err != nil {
		return false, fmt.Errorf("set --yes after dedup confirmation: %w", err)
	}
	if err := cmd.Flags().Set("dedup-plan-confirmed", "true"); err != nil {
		return false, fmt.Errorf("set --dedup-plan-confirmed after dedup confirmation: %w", err)
	}
	if len(approved) == 1 && approved[0].SourceID == 0 {
		if err := cmd.Flags().Set("dedup-plan-fingerprint", approved[0].PlanFingerprint); err != nil {
			return false, fmt.Errorf("set --dedup-plan-fingerprint after dedup planning: %w", err)
		}
		return true, nil
	}
	for _, item := range approved {
		if item.SourceID <= 0 {
			return false, errors.New("deduplicate per-source plan response did not include source IDs; upgrade the daemon and retry")
		}
		value := fmt.Sprintf("%d:%s", item.SourceID, item.PlanFingerprint)
		if err := cmd.Flags().Set("dedup-source-plan", value); err != nil {
			return false, fmt.Errorf("set --dedup-source-plan after dedup planning: %w", err)
		}
	}
	return true, nil
}

func printDeduplicateBackfillPromptNote(cmd *cobra.Command, item daemonclient.CLIDeduplicatePlanItem) {
	printDeduplicateBackfillPromptNoteTo(cmd.OutOrStdout(), item.PendingBackfillCount)
}

func printDeduplicateBackfillPromptNoteTo(out io.Writer, pending int64) {
	if pending == 0 {
		return
	}
	_, _ = fmt.Fprintf(
		out,
		"\nThis will derive %d RFC822 Message-ID value(s) from stored MIME after confirmation. "+
			"If that reveals a different duplicate plan, no messages will be hidden; "+
			"rerun deduplicate to review it.\n",
		pending,
	)
}

func printDeduplicatePrompt(cmd *cobra.Command, item daemonclient.CLIDeduplicatePlanItem) {
	scopeLabel := ""
	if item.SourceID > 0 {
		scopeLabel = item.ScopeLabel
	}
	printDeduplicateConfirmationPrompt(cmd.OutOrStdout(), scopeLabel, item.DuplicateMessages)
}

func printDeduplicateConfirmationPrompt(out io.Writer, scopeLabel string, duplicateMessages int) {
	if duplicateMessages == 0 {
		if scopeLabel != "" {
			_, _ = fmt.Fprintf(
				out,
				"\nProceed with RFC822 Message-ID derivation for %s? [y/N]: ",
				scopeLabel,
			)
			return
		}
		_, _ = fmt.Fprint(out, "\nProceed with RFC822 Message-ID derivation? [y/N]: ")
		return
	}
	if scopeLabel != "" {
		_, _ = fmt.Fprintf(
			out,
			"\nProceed with deduplication for %s? This will hide %d duplicates "+
				"(reversible with --undo). [y/N]: ",
			scopeLabel,
			duplicateMessages,
		)
		return
	}
	_, _ = fmt.Fprintf(
		out,
		"\nProceed with deduplication? This will hide %d duplicates "+
			"(reversible with --undo). [y/N]: ",
		duplicateMessages,
	)
}

type deduplicateScopeRequest struct {
	Account    string
	Collection string
	SourceID   int64
}

type deduplicateScope struct {
	SourceIDs    []int64
	DisplayName  string
	IsCollection bool
	IntroStdout  string
}

// SourcePreference parses --prefer and optionally reports unknown source types.
func SourcePreference(prefer string, warnings io.Writer) []string {
	if prefer == "" {
		return dedup.DefaultSourcePreference
	}
	preference := strings.Split(prefer, ",")
	known := make(map[string]bool, len(dedup.DefaultSourcePreference))
	for _, t := range dedup.DefaultSourcePreference {
		known[t] = true
	}
	for i := range preference {
		preference[i] = strings.TrimSpace(preference[i])
		if !known[preference[i]] && warnings != nil {
			_, _ = fmt.Fprintf(warnings, "Warning: unknown source type in --prefer: %q\n", preference[i])
		}
	}
	return preference
}

func resolveDeduplicateScope(ctx context.Context, st *store.Store, req deduplicateScopeRequest) (deduplicateScope, error) {
	switch {
	case req.SourceID > 0:
		src, err := st.GetSourceByIDContext(ctx, req.SourceID)
		if err != nil {
			return deduplicateScope{}, fmt.Errorf("load source %d: %w", req.SourceID, err)
		}
		if !cliscope.EmailAccountSource(src) {
			return deduplicateScope{}, opserr.Invalid(fmt.Errorf("source %d is not an email account", req.SourceID))
		}
		return deduplicateScope{
			SourceIDs:   []int64{src.ID},
			DisplayName: src.Identifier,
		}, nil
	case req.Account != "":
		scope, err := cliscope.ResolveEmailAccountFlag(ctx, st, req.Account)
		if err != nil {
			return deduplicateScope{}, err
		}
		sourceIDs := scope.SourceIDs()
		if len(sourceIDs) == 0 {
			return deduplicateScope{}, opserr.Invalid(fmt.Errorf("--account %q resolved to zero sources", req.Account))
		}
		return deduplicateScope{
			SourceIDs:   sourceIDs,
			DisplayName: scope.DisplayName(),
		}, nil
	case req.Collection != "":
		scope, err := cliscope.ResolveCollectionFlag(st, req.Collection)
		if err != nil {
			return deduplicateScope{}, err
		}
		sourceIDs, err := dedupEligibleSourceIDs(ctx, st, scope.SourceIDs())
		if err != nil {
			return deduplicateScope{}, err
		}
		if len(sourceIDs) == 0 {
			return deduplicateScope{}, opserr.Invalid(fmt.Errorf("--collection %q has no member accounts", req.Collection))
		}
		intro, err := deduplicateCollectionIntro(ctx, st, scope.DisplayName(), sourceIDs)
		if err != nil {
			return deduplicateScope{}, err
		}
		return deduplicateScope{
			SourceIDs:    sourceIDs,
			DisplayName:  scope.DisplayName(),
			IsCollection: true,
			IntroStdout:  intro,
		}, nil
	default:
		return deduplicateScope{}, nil
	}
}

func deduplicateCollectionIntro(ctx context.Context, st *store.Store, displayName string, sourceIDs []int64) (string, error) {
	allSources, err := st.ListSourcesContext(ctx, "")
	if err != nil {
		return "", fmt.Errorf("list sources: %w", err)
	}
	idSet := make(map[int64]struct{}, len(sourceIDs))
	for _, id := range sourceIDs {
		idSet[id] = struct{}{}
	}
	var memberNames []string
	for _, src := range allSources {
		if _, ok := idSet[src.ID]; ok {
			memberNames = append(memberNames, src.Identifier)
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Deduping across collection %q (%d accounts: %s)\n",
		displayName, len(memberNames), strings.Join(memberNames, ", "))
	if len(memberNames) > 1 {
		out.WriteString(
			"  Note: cross-source dedup is reversible (--undo); " +
				"remote deletion requires equivalent same-source raw MIME. " +
				"Re-run with --dry-run to preview.\n",
		)
	}
	return out.String(), nil
}

// Plan previews deduplication for the daemon without applying changes.
func Plan(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	logger *slog.Logger,
	req api.CLIDeduplicatePlanRequest,
) (api.CLIDeduplicatePlanResponse, error) {
	if cfg == nil || logger == nil {
		return api.CLIDeduplicatePlanResponse{}, errors.New("configuration is unavailable")
	}
	preference := SourcePreference(req.Prefer, nil)
	deletionsDir := filepath.Join(cfg.Data.DataDir, "deletions")
	scope, err := resolveDeduplicateScope(ctx, st, deduplicateScopeRequest{
		Account:    req.Account,
		Collection: req.Collection,
	})
	if err != nil {
		return api.CLIDeduplicatePlanResponse{}, err
	}
	base := dedup.Config{
		SourcePreference:           preference,
		ContentHashFallback:        req.ContentHash,
		DeleteDupsFromSourceServer: req.DeleteDupsFromSourceServer,
		DeletionsDir:               deletionsDir,
	}
	if len(scope.SourceIDs) == 0 {
		return planCLIDeduplicatePerSource(ctx, st, base, logger)
	}
	base.AccountSourceIDs = scope.SourceIDs
	base.Account = scope.DisplayName
	base.ScopeIsCollection = scope.IsCollection
	bySource, err := loadPerSourceIdentities(ctx, st, scope.SourceIDs)
	if err != nil {
		return api.CLIDeduplicatePlanResponse{}, fmt.Errorf("load per-source identities: %w", err)
	}
	base.IdentityAddressesBySource = bySource
	engine := dedup.NewEngine(st, base, logger)
	item, err := planCLIDeduplicateItem(ctx, engine, base, 0, scope.DisplayName, scope.IsCollection)
	if err != nil {
		return api.CLIDeduplicatePlanResponse{}, err
	}
	return api.CLIDeduplicatePlanResponse{
		PrefixStdout: scope.IntroStdout,
		Items:        []api.CLIDeduplicatePlanItem{item},
	}, nil
}

func planCLIDeduplicatePerSource(
	ctx context.Context,
	st *store.Store,
	base dedup.Config,
	logger *slog.Logger,
) (api.CLIDeduplicatePlanResponse, error) {
	sources, err := st.ListSourcesContext(ctx, "")
	if err != nil {
		return api.CLIDeduplicatePlanResponse{}, fmt.Errorf("list sources: %w", err)
	}
	if len(sources) == 0 {
		return api.CLIDeduplicatePlanResponse{PrefixStdout: "No sources found.\n"}, nil
	}

	resp := api.CLIDeduplicatePlanResponse{
		PrefixStdout: "No --account specified; deduping each source independently.\n\n",
	}
	anyRan := false
	for _, src := range sources {
		if !cliscope.EmailAccountSource(src) {
			continue
		}
		cfgScoped := base
		cfgScoped.AccountSourceIDs = []int64{src.ID}
		cfgScoped.Account = src.Identifier
		bySource, err := loadPerSourceIdentities(ctx, st, []int64{src.ID})
		if err != nil {
			return api.CLIDeduplicatePlanResponse{}, fmt.Errorf("load identities for %s: %w", src.Identifier, err)
		}
		cfgScoped.IdentityAddressesBySource = bySource
		engineScoped := dedup.NewEngine(st, cfgScoped, logger)
		item, err := planCLIDeduplicateItem(ctx, engineScoped, cfgScoped, src.ID, src.Identifier, false)
		if err != nil {
			return api.CLIDeduplicatePlanResponse{}, fmt.Errorf("scan %s: %w", src.Identifier, err)
		}
		item.Stdout = fmt.Sprintf("--- %s (%s) ---\n", src.Identifier, src.SourceType) + item.Stdout
		if !item.NeedsConfirmation {
			item.Stdout += "  No duplicates.\n\n"
		} else {
			anyRan = true
		}
		resp.Items = append(resp.Items, item)
	}
	if !anyRan {
		resp.FooterStdout = "No duplicates found in any source.\n"
	}
	return resp, nil
}

func planCLIDeduplicateItem(
	ctx context.Context,
	engine *dedup.Engine,
	cfgScoped dedup.Config,
	sourceID int64,
	scopeLabel string,
	scopeIsCollection bool,
) (api.CLIDeduplicatePlanItem, error) {
	report, err := engine.Scan(ctx)
	if err != nil {
		return api.CLIDeduplicatePlanItem{}, err
	}
	var out strings.Builder
	if sourceID == 0 {
		out.WriteString("Scanning for duplicate messages...\n")
		out.WriteString(engine.FormatMethodology())
	}
	if sourceID == 0 || report.DuplicateGroups > 0 || report.BackfillCandidates > 0 {
		out.WriteString(engine.FormatReport(report))
	}
	if sourceID == 0 && report.DuplicateGroups == 0 {
		out.WriteString("\nNo duplicates found.\n")
	}
	fingerprint, err := deduplicatePlanFingerprint(ctx, cfgScoped, report)
	if err != nil {
		return api.CLIDeduplicatePlanItem{}, err
	}
	return api.CLIDeduplicatePlanItem{
		SourceID:             sourceID,
		ScopeLabel:           scopeLabel,
		ScopeIsCollection:    scopeIsCollection,
		Stdout:               out.String(),
		DuplicateMessages:    report.DuplicateMessages,
		PendingBackfillCount: report.PendingRFC822IDBackfill(),
		PlanFingerprint:      fingerprint,
		NeedsConfirmation:    report.DuplicateGroups > 0 || report.PendingRFC822IDBackfill() > 0,
	}, nil
}

func deduplicatePlanFingerprint(
	ctx context.Context, cfgScoped dedup.Config, report *dedup.Report,
) (string, error) {
	type fingerprintGroup struct {
		Key          string  `json:"key"`
		KeyType      string  `json:"key_type"`
		SurvivorID   int64   `json:"survivor_id"`
		DuplicateIDs []int64 `json:"duplicate_ids"`
	}
	type fingerprintPayload struct {
		SourceIDs             []int64                      `json:"source_ids"`
		Account               string                       `json:"account"`
		ScopeIsCollection     bool                         `json:"scope_is_collection"`
		ContentHashFallback   bool                         `json:"content_hash_fallback"`
		DeleteFromSource      bool                         `json:"delete_from_source"`
		SourcePreference      []string                     `json:"source_preference"`
		BackfillPlanDigest    string                       `json:"backfill_plan_digest"`
		Groups                []fingerprintGroup           `json:"groups"`
		RemoteDeletionTargets []dedup.RemoteDeletionTarget `json:"remote_deletion_targets,omitempty"`
	}
	payload := fingerprintPayload{
		SourceIDs:           append([]int64(nil), cfgScoped.AccountSourceIDs...),
		Account:             cfgScoped.Account,
		ScopeIsCollection:   cfgScoped.ScopeIsCollection,
		ContentHashFallback: cfgScoped.ContentHashFallback,
		DeleteFromSource:    cfgScoped.DeleteDupsFromSourceServer,
		SourcePreference:    append([]string(nil), cfgScoped.SourcePreference...),
		BackfillPlanDigest:  report.BackfillPlanDigest,
	}
	slices.Sort(payload.SourceIDs)
	if cfgScoped.DeleteDupsFromSourceServer {
		var err error
		payload.RemoteDeletionTargets, err = dedup.PlannedRemoteDeletionTargets(ctx, report)
		if err != nil {
			return "", fmt.Errorf("plan remote deletion targets: %w", err)
		}
	}
	for _, group := range report.Groups {
		if len(group.Messages) == 0 || group.Survivor < 0 || group.Survivor >= len(group.Messages) {
			continue
		}
		fpGroup := fingerprintGroup{
			Key:        group.Key,
			KeyType:    group.KeyType,
			SurvivorID: group.Messages[group.Survivor].ID,
		}
		for i, msg := range group.Messages {
			if i == group.Survivor {
				continue
			}
			fpGroup.DuplicateIDs = append(fpGroup.DuplicateIDs, msg.ID)
		}
		slices.Sort(fpGroup.DuplicateIDs)
		payload.Groups = append(payload.Groups, fpGroup)
	}
	sort.Slice(payload.Groups, func(i, j int) bool {
		if payload.Groups[i].Key != payload.Groups[j].Key {
			return payload.Groups[i].Key < payload.Groups[j].Key
		}
		if payload.Groups[i].KeyType != payload.Groups[j].KeyType {
			return payload.Groups[i].KeyType < payload.Groups[j].KeyType
		}
		return payload.Groups[i].SurvivorID < payload.Groups[j].SurvivorID
	})
	data, err := json.Marshal(payload, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("marshal dedup plan fingerprint: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func parseDedupSourcePlans(values []string) (map[int64]string, error) {
	out := make(map[int64]string, len(values))
	for _, value := range values {
		idText, fp, ok := strings.Cut(value, ":")
		if !ok || strings.TrimSpace(idText) == "" || strings.TrimSpace(fp) == "" {
			return nil, fmt.Errorf("invalid dedup source plan %q", value)
		}
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid dedup source plan source id %q", idText)
		}
		out[id] = fp
	}
	return out, nil
}

func validateDeduplicatePlanFingerprint(
	ctx context.Context, cfgScoped dedup.Config, report *dedup.Report, expected string,
) error {
	if expected == "" {
		return errors.New("dedup confirmed plan did not include a fingerprint")
	}
	got, err := deduplicatePlanFingerprint(ctx, cfgScoped, report)
	if err != nil {
		return err
	}
	if got != expected {
		return errors.New("deduplication plan changed; rerun deduplicate")
	}
	return nil
}

func (opts *Options) runPerSource(
	cmd *cobra.Command,
	out io.Writer,
	st *store.Store,
	dbPath string,
	cfgBase dedup.Config,
	logger *slog.Logger,
) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	sources, err := st.ListSources("")
	if err != nil {
		return fmt.Errorf("list sources: %w", err)
	}
	if len(sources) == 0 {
		_, _ = fmt.Fprintln(out, "No sources found.")
		return nil
	}

	if !opts.planConfirmed {
		_, _ = fmt.Fprintln(out,
			"No --account specified; deduping each source independently.",
		)
		_, _ = fmt.Fprintln(out)
	}

	backedUp := false
	anyRan := false
	var executedBatches []string
	promptReader := newDedupPromptReader(cmd)
	expectedSourcePlans := map[int64]string(nil)
	if opts.planConfirmed {
		expectedSourcePlans, err = parseDedupSourcePlans(opts.sourcePlans)
		if err != nil {
			return err
		}
		if len(expectedSourcePlans) == 0 {
			return errors.New("dedup confirmed plan did not include approved source plans")
		}
	}
	for _, src := range sources {
		if !cliscope.EmailAccountSource(src) {
			continue
		}
		expectedFingerprint := ""
		if opts.planConfirmed {
			var ok bool
			expectedFingerprint, ok = expectedSourcePlans[src.ID]
			if !ok {
				continue
			}
		}
		cfgScoped := cfgBase
		cfgScoped.AccountSourceIDs = []int64{src.ID}
		cfgScoped.Account = src.Identifier
		bySource, err := loadPerSourceIdentities(cmd.Context(), st, []int64{src.ID})
		if err != nil {
			return fmt.Errorf("load identities for %s: %w", src.Identifier, err)
		}
		cfgScoped.IdentityAddressesBySource = bySource
		engineScoped := dedup.NewEngine(st, cfgScoped, logger)

		if !opts.planConfirmed {
			_, _ = fmt.Fprintf(out, "--- %s (%s) ---\n", src.Identifier, src.SourceType)
		}
		report, err := engineScoped.Scan(cmd.Context())
		if err != nil {
			return fmt.Errorf("scan %s: %w", src.Identifier, err)
		}
		if opts.planConfirmed {
			if err := validateDeduplicatePlanFingerprint(cmd.Context(), cfgScoped, report, expectedFingerprint); err != nil {
				return err
			}
		}
		hasExecutableWork := report.DuplicateGroups > 0 || report.PendingRFC822IDBackfill() > 0
		if !hasExecutableWork {
			if opts.planConfirmed {
				return errors.New("deduplication plan changed; rerun deduplicate")
			}
			if report.BackfillCandidates > 0 {
				_, _ = fmt.Fprint(out, engineScoped.FormatReport(report))
			} else {
				_, _ = fmt.Fprintln(out, "  No duplicates.")
			}
			_, _ = fmt.Fprintln(out)
			continue
		}

		anyRan = true
		if !opts.planConfirmed {
			_, _ = fmt.Fprint(out, engineScoped.FormatReport(report))
		}
		if cfgScoped.DryRun {
			_, _ = fmt.Fprintln(out)
			continue
		}

		if !opts.yes && !opts.planConfirmed {
			printDeduplicateBackfillPromptNoteTo(out, report.PendingRFC822IDBackfill())
			printDeduplicateConfirmationPrompt(out, src.Identifier, report.DuplicateMessages)
			ok, err := readDedupYesNo(promptReader)
			if err != nil {
				return err
			}
			if !ok {
				_, _ = fmt.Fprintln(out, "Skipped.")
				continue
			}
		}

		if !backedUp && !opts.noBackup {
			backedUp = true
			backupPath := fmt.Sprintf(
				"%s.dedup-backup-%s", dbPath,
				time.Now().Format("20060102-150405"),
			)
			_, _ = fmt.Fprintf(out, "Backing up database to %s...\n",
				filepath.Base(backupPath))
			if err := backupDatabase(st, backupPath); err != nil {
				return fmt.Errorf("backup database: %w", err)
			}
		}

		batchID := fmt.Sprintf(
			"dedup-%s-%d-%s-%s",
			time.Now().Format("20060102-150405"),
			src.ID,
			dedup.SanitizeFilenameComponent(src.Identifier),
			randomBatchToken(),
		)
		printDedupExecutionPrelude(out, report)
		summary, err := engineScoped.Execute(
			cmd.Context(), report, batchID,
		)
		if err != nil {
			if summary != nil && summary.GroupsMerged > 0 {
				printDedupSummary(out, summary)
				_, _ = fmt.Fprintln(out)
			}
			// Surface the undo hint for any prior sources that DID
			// succeed in this run before returning the error. Without
			// this, a user who hit an error on source N has no
			// visibility into how to undo sources 1..N-1's changes
			// without grepping the slog output.
			printAccumulatedUndoHint(out, executedBatches)
			return fmt.Errorf("execute %s: %w", src.Identifier, err)
		}
		if summary.GroupsMerged > 0 {
			executedBatches = append(executedBatches, summary.BatchID)
		}
		printDedupSummary(out, summary)
		_, _ = fmt.Fprintln(out)
	}

	if opts.planConfirmed {
		if len(executedBatches) > 1 {
			printAccumulatedUndoHint(out, executedBatches)
		}
	} else if cfgBase.DryRun {
		_, _ = fmt.Fprintln(out, "\nDry run complete. No changes made.")
	} else if !anyRan {
		_, _ = fmt.Fprintln(out, "No duplicates found in any source.")
	} else if len(executedBatches) > 1 {
		printAccumulatedUndoHint(out, executedBatches)
	}
	return nil
}

func dedupEligibleSourceIDs(ctx context.Context, st *store.Store, sourceIDs []int64) ([]int64, error) {
	ids := make([]int64, 0, len(sourceIDs))
	for _, id := range sourceIDs {
		src, err := st.GetSourceByIDContext(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("load source %d: %w", id, err)
		}
		if !cliscope.EmailAccountSource(src) {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// printAccumulatedUndoHint prints the multi-batch undo recipe for an
// in-progress per-source dedup run. Called from both the happy path
// (after all sources complete) and the Execute-error path (so a user
// who hit an error mid-loop still sees how to undo what already ran).
// No-op for fewer than 2 batches.
func printAccumulatedUndoHint(out io.Writer, executedBatches []string) {
	if len(executedBatches) < 2 {
		return
	}
	var b strings.Builder
	b.WriteString("\nTo undo all of the above:\n  msgvault deduplicate")
	for _, id := range executedBatches {
		fmt.Fprintf(&b, " --undo %s", id)
	}
	b.WriteString("\n")
	_, _ = fmt.Fprint(out, b.String())
}

func (opts *Options) runOnce(
	cmd *cobra.Command,
	out io.Writer,
	st *store.Store,
	dbPath string,
	cfgScoped dedup.Config,
	engine *dedup.Engine,
) error {
	if !opts.planConfirmed {
		_, _ = fmt.Fprintln(out, "Scanning for duplicate messages...")
	}
	report, err := engine.Scan(cmd.Context())
	if err != nil {
		return fmt.Errorf("scan: %w", err)
	}
	if opts.planConfirmed {
		if err := validateDeduplicatePlanFingerprint(cmd.Context(), cfgScoped, report, opts.planFingerprint); err != nil {
			return err
		}
	}

	if !opts.planConfirmed {
		_, _ = fmt.Fprint(out, engine.FormatMethodology())
		_, _ = fmt.Fprint(out, engine.FormatReport(report))
	}

	if cfgScoped.DryRun {
		_, _ = fmt.Fprintln(out, "\nDry run complete. No changes made.")
		return nil
	}
	hasExecutableWork := report.DuplicateGroups > 0 || report.PendingRFC822IDBackfill() > 0
	if !hasExecutableWork {
		if opts.planConfirmed {
			return errors.New("deduplication plan changed; rerun deduplicate")
		}
		_, _ = fmt.Fprintln(out, "\nNo duplicates found.")
		return nil
	}

	if !opts.yes && !opts.planConfirmed {
		printDeduplicateBackfillPromptNoteTo(out, report.PendingRFC822IDBackfill())
		printDeduplicateConfirmationPrompt(out, "", report.DuplicateMessages)
		ok, err := readDedupYesNo(newDedupPromptReader(cmd))
		if err != nil {
			return err
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "Aborted.")
			return nil
		}
	}

	if !opts.noBackup {
		backupPath := fmt.Sprintf(
			"%s.dedup-backup-%s", dbPath,
			time.Now().Format("20060102-150405"),
		)
		_, _ = fmt.Fprintf(out, "Backing up database to %s...\n",
			filepath.Base(backupPath))
		if err := backupDatabase(st, backupPath); err != nil {
			return fmt.Errorf("backup database: %w", err)
		}
	}

	batchID := fmt.Sprintf(
		"dedup-%s-run-%s",
		time.Now().Format("20060102-150405"),
		randomBatchToken(),
	)
	printDedupExecutionPrelude(out, report)
	summary, err := engine.Execute(cmd.Context(), report, batchID)
	if err != nil {
		if summary != nil && summary.GroupsMerged > 0 {
			printDedupSummary(out, summary)
			_, _ = fmt.Fprintln(out)
		}
		return fmt.Errorf("execute: %w", err)
	}

	printDedupSummary(out, summary)
	// The analytics cache picks up dedup hides on the next TUI launch
	// (cacheNeedsBuild detects deleted_at after LastSyncAt and forces a
	// full rebuild). No manual rebuild required.
	return nil
}

func printDedupExecutionPrelude(out io.Writer, report *dedup.Report) {
	if report.DuplicateGroups > 0 {
		_, _ = fmt.Fprintln(out, "Merging duplicates...")
		return
	}
	_, _ = fmt.Fprintln(out, "Deriving RFC822 Message-IDs...")
}

func printDedupSummary(out io.Writer, summary *dedup.ExecutionSummary) {
	_, _ = fmt.Fprintf(out, "\n=== Deduplication Complete ===\n")
	if summary.GroupsMerged > 0 {
		_, _ = fmt.Fprintf(out, "Batch ID:            %s\n", summary.BatchID)
	}
	_, _ = fmt.Fprintf(out, "Groups merged:       %d\n", summary.GroupsMerged)
	_, _ = fmt.Fprintf(out, "Messages pruned:     %d\n", summary.MessagesRemoved)
	_, _ = fmt.Fprintf(out, "Labels transferred:  %d\n", summary.LabelsTransferred)
	_, _ = fmt.Fprintf(out, "RFC822 Message-IDs derived: %d\n", summary.RFC822IDsBackfilled)
	_, _ = fmt.Fprintf(out, "Raw MIME backfilled: %d\n", summary.RawMIMEBackfilled)

	if len(summary.StagedManifests) > 0 {
		_, _ = fmt.Fprintln(out, "\nStaged deletion manifests (pending):")
		for _, m := range summary.StagedManifests {
			_, _ = fmt.Fprintf(out, "  %s  [%s]  %d messages  (%s)\n",
				m.ManifestID, m.SourceType, m.MessageCount, m.Account)
		}
		_, _ = fmt.Fprintln(out,
			"\nRun 'msgvault delete-staged --list' to inspect, or "+
				"enable '[deletion] remote_enabled = true' in the invoking CLI's "+
				"config.toml and run 'msgvault delete-staged' to remove the "+
				"duplicates from the remote server. For one command instead, run "+
				"'MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged'.",
		)
	}
	if summary.GroupsMerged > 0 {
		_, _ = fmt.Fprintf(out, "\nTo undo: msgvault deduplicate --undo %s\n",
			summary.BatchID)
	}
}

func newDedupPromptReader(cmd *cobra.Command) *bufio.Reader {
	return bufio.NewReader(cmd.InOrStdin())
}

func readDedupYesNo(reader *bufio.Reader) (bool, error) {
	response, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read confirmation: %w", err)
	}
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes", nil
}

// randomBatchToken returns a short random hex token used to disambiguate
// single-run dedup batch IDs from per-source batch IDs that may have been
// generated in the same second.
func randomBatchToken() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b[:])
}

// backupDatabase writes a point-in-time consistent copy of the SQLite
// database to dst using VACUUM INTO. Unlike a file-system copy of the
// main/-wal/-shm triple, this is atomic and handles uncheckpointed WAL
// pages without any external coordination.
//
// PostgreSQL has no in-engine VACUUM INTO equivalent — backups go
// through pg_dump / pg_basebackup / replication, all of which require
// server-side access and credentials this CLI does not own. Refuse
// with a pointer to --no-backup so the user can make an informed
// choice (run pg_dump out-of-band, or skip the safety net).
func backupDatabase(st *store.Store, dst string) error {
	return st.BackupDatabase(dst)
}

// loadPerSourceIdentities builds a per-source identity map for the given
// source IDs by calling GetIdentitiesForScope once per source. Addresses
// are normalized via store.NormalizeIdentifierForCompare so the dedup
// engine's lookup uses the same case-aware rule as the store layer:
// email-shaped identities lowercase, synthetic identifiers (Matrix
// MXIDs, chat handles, phone E.164) preserve case. Without this,
// blanket-lowercasing would misclassify case-sensitive synthetic
// identifiers as sent copies.
func loadPerSourceIdentities(ctx context.Context, st *store.Store, sourceIDs []int64) (map[int64]map[string]struct{}, error) {
	out := make(map[int64]map[string]struct{}, len(sourceIDs))
	for _, id := range sourceIDs {
		addrs, err := st.GetIdentitiesForScope(ctx, []int64{id})
		if err != nil {
			return nil, fmt.Errorf("get identities for source %d: %w", id, err)
		}
		if len(addrs) == 0 {
			continue
		}
		normalized := make(map[string]struct{}, len(addrs))
		for addr := range addrs {
			normalized[store.NormalizeIdentifierForCompare(addr)] = struct{}{}
		}
		out[id] = normalized
	}
	return out, nil
}

func printStillRunningWarning(out io.Writer, ids []string) {
	if len(ids) == 0 {
		return
	}
	// "Currently executing" specifically — these manifests have already
	// been promoted from pending to in-progress, so they can't be
	// cancelled (the executor will run them to completion). This is a
	// different class of message from a pending-cancel *failure*
	// (which surfaces as a returned error from Undo, not via this
	// warning).
	fmt.Fprintf(out,
		"\nWarning: the following deletion manifests are currently "+
			"executing\nand cannot be cancelled (the executor will run "+
			"them to completion):\n",
	)
	for _, id := range ids {
		fmt.Fprintf(out, "  - %s\n", id)
	}
}
