package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/textutil"
)

var (
	syncBeeperLimit    int
	syncBeeperFull     bool
	syncBeeperAccounts []string
	syncBeeperNoMedia  bool
)

func newSyncBeeperCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync-beeper",
		Short: "Sync chats from Beeper Desktop (all connected networks)",
		Long: `Sync chats from Beeper Desktop for every registered Beeper account.

The first run backfills each chat's full locally-available history; later
runs are incremental, fetching only new activity. Backfills are resumable:
re-run after an interruption and the sync continues where it stopped.

Requires Beeper Desktop to be running on this machine (run 'add-beeper'
first). Use --full to ignore stored cursors and re-fetch every message;
re-fetched messages are upserted in place, so this repairs existing rows
without creating duplicates.

Examples:
  msgvault sync-beeper
  msgvault sync-beeper --account signal --account telegram
  msgvault sync-beeper --limit 500
  msgvault sync-beeper --full`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}

			imp, s, accountIDs, dbPath, cleanup, err := openBeeperImporter(cmd.Context(), syncBeeperAccounts, state, false)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving checkpoint...")
			defer stop()

			syncErrors := runBeeperSyncAccounts(ctx, cmd.OutOrStdout(), s, accountIDs, len(syncBeeperAccounts) > 0,
				func(ctx context.Context, accountID string) (*beeper.ImportSummary, error) {
					opts := beeperImportOptions(accountID, cfg)
					opts.Limit = syncBeeperLimit
					opts.Full = syncBeeperFull
					opts.NoMedia = opts.NoMedia || syncBeeperNoMedia
					opts.Progress = func(s string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+s) }
					return imp.Import(ctx, opts)
				})

			// Successful accounts' messages must reach the analytics cache
			// regardless of interruptions or per-account failures.
			cacheErr := rebuildCacheAfterManualSync(dbPath, state)
			if ctx.Err() != nil {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nInterrupted — re-run sync-beeper to resume.")
				return cacheErr
			}
			if len(syncErrors) > 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nErrors:")
				for _, e := range syncErrors {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  %s\n", e)
				}
				return errors.Join(
					fmt.Errorf("%d account(s) failed to sync: %w", len(syncErrors), errors.Join(syncErrors...)),
					cacheErr,
				)
			}
			return cacheErr
		},
	}
	cmd.Flags().IntVar(&syncBeeperLimit, "limit", 0, "max messages per chat this run (0 = no limit; limited backfills resume on the next run)")
	cmd.Flags().BoolVar(&syncBeeperFull, "full", false, "ignore stored cursors and re-fetch every message (repairs/backfills existing rows in place)")
	cmd.Flags().StringArrayVar(&syncBeeperAccounts, "account", nil, "Beeper accountID to sync (repeatable; default: all registered accounts)")
	cmd.Flags().BoolVar(&syncBeeperNoMedia, "no-media", false, "skip attachment downloads for this run")
	cmd.AddCommand(newSyncBeeperReanchorCmd())
	cmd.AddCommand(newSyncBeeperRepairMergedCmd())
	return cmd
}

func runBeeperSyncAccounts(ctx context.Context, out io.Writer, s *store.Store, accountIDs []string, explicitSelection bool,
	importAccount func(context.Context, string) (*beeper.ImportSummary, error),
) []error {
	var syncErrors []error
	for _, accountID := range accountIDs {
		if ctx.Err() != nil {
			break
		}
		_, _ = fmt.Fprintf(out, "Syncing Beeper account %s\n", textutil.SanitizeTerminal(accountID))
		sum, err := importAccount(ctx, accountID)
		if ctx.Err() != nil {
			break
		}
		if _, ok := errors.AsType[*beeper.ReanchorPausedError](err); ok {
			safeAccount := textutil.SanitizeTerminal(accountID)
			_, _ = fmt.Fprintf(out, "  %s paused: re-anchor required; run 'msgvault sync-beeper reanchor --account %s' to preview candidate anchors without deleting archived history (keep any --local, --remote, --home, or --config flags used above)\n",
				safeAccount, safeAccount)
			if explicitSelection {
				syncErrors = append(syncErrors, fmt.Errorf("%s: %w", accountID, err))
			}
			continue
		}
		var partial *beeper.PartialSyncError
		if sum != nil && (err == nil || errors.As(err, &partial)) {
			printBeeperSummary(out, accountID, sum)
		}
		writeBeeperRunFailures(ctx, out, s, sum, accountID, "sync-beeper")
		if err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("%s: %w", accountID, err))
		}
	}
	return syncErrors
}

func writeBeeperRunFailures(ctx context.Context, out io.Writer, s *store.Store, sum *beeper.ImportSummary, accountID, fetchCmd string) {
	const mediaCmd = "backfill-beeper-media"
	if sum == nil || (sum.Errors == 0 && len(sum.SkippedRetiredMatches) == 0) {
		return
	}
	if sum.Errors > 0 {
		ids := make([]string, 0, len(sum.FailedChats))
		var total, fetch, media int64
		for id, cf := range sum.FailedChats {
			ids = append(ids, id)
			fetch += cf.FetchErrors
			media += cf.MediaErrors
		}
		total = fetch + media
		slices.SortFunc(ids, func(a, b string) int {
			ac, bc := sum.FailedChats[a], sum.FailedChats[b]
			if diff := ac.FetchErrors + ac.MediaErrors - bc.FetchErrors - bc.MediaErrors; diff != 0 {
				if diff > 0 {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		titles, _ := s.ConversationTitlesBatchContext(ctx, sum.SourceID, ids[:min(len(ids), 20)])
		if len(ids) > 0 {
			_, _ = fmt.Fprintf(out, "  Failed chats (%d errors in %d chats):\n", total, len(ids))
		}
		for i, id := range ids {
			if i == 20 {
				_, _ = fmt.Fprintf(out, "    ...and %d more chats\n", len(ids)-i)
				break
			}
			cf := sum.FailedChats[id]
			label := textutil.SanitizeTerminal(id)
			if title := textutil.SanitizeTerminal(titles[id]); title != "" {
				label = fmt.Sprintf("%s (%s)", title, label)
			}
			var phases []string
			if cf.MediaErrors > 0 {
				phases = append(phases, fmt.Sprintf("%d attachment", cf.MediaErrors))
			}
			if cf.FetchErrors > 0 {
				phases = append(phases, fmt.Sprintf("%d fetch", cf.FetchErrors))
			}
			_, _ = fmt.Fprintf(out, "    %s: %s %s; last: %s\n", label, strings.Join(phases, ", "), plural(cf.MediaErrors+cf.FetchErrors, "error", "errors"), textutil.TruncateRunes(textutil.SanitizeTerminal(cf.LastError), 160))
		}
		if remaining := sum.Errors - total; remaining > 0 {
			_, _ = fmt.Fprintf(out, "  %d other %s listed by chat; re-run to retry.\n", remaining, plural(remaining, "error isn't", "errors aren't"))
		}
		if total > 0 {
			_, _ = fmt.Fprintln(out, "  Retry with the same global options (such as --local):")
			if fetch > 0 && media > 0 && fetchCmd == mediaCmd {
				_, _ = fmt.Fprintf(out, "    msgvault %s --account %s\n", fetchCmd, textutil.SanitizeTerminal(accountID))
			} else {
				if fetch > 0 {
					_, _ = fmt.Fprintf(out, "    fetch errors: msgvault %s --account %s\n", fetchCmd, textutil.SanitizeTerminal(accountID))
				}
				if media > 0 {
					_, _ = fmt.Fprintf(out, "    attachment errors: msgvault %s --account %s\n", mediaCmd, textutil.SanitizeTerminal(accountID))
				}
			}
		}
	}
	if len(sum.SkippedRetiredMatches) > 0 {
		writeBeeperSkippedRetiredMatches(ctx, out, s, sum, accountID)
	}
}

func writeBeeperSkippedRetiredMatches(ctx context.Context, out io.Writer, s *store.Store, sum *beeper.ImportSummary, accountID string) {
	chatSet := make(map[string]struct{}, len(sum.SkippedRetiredMatches))
	var chatIDs []string
	for _, sk := range sum.SkippedRetiredMatches {
		if _, ok := chatSet[sk.ChatID]; !ok {
			chatSet[sk.ChatID] = struct{}{}
			chatIDs = append(chatIDs, sk.ChatID)
		}
	}
	slices.Sort(chatIDs)
	titles, _ := s.ConversationTitlesBatchContext(ctx, sum.SourceID, chatIDs[:min(len(chatIDs), 20)])
	_, _ = fmt.Fprintf(out, "  Warning: skipped %d live %s matching retired archived history ambiguously across %d %s:\n",
		len(sum.SkippedRetiredMatches),
		plural(int64(len(sum.SkippedRetiredMatches)), "message", "messages"),
		len(chatIDs),
		plural(int64(len(chatIDs)), "chat", "chats"))
	for i, sk := range sum.SkippedRetiredMatches {
		if i == 20 {
			_, _ = fmt.Fprintf(out, "    ...and %d more skipped messages\n", len(sum.SkippedRetiredMatches)-i)
			break
		}
		label := textutil.SanitizeTerminal(sk.ChatID)
		if title := textutil.SanitizeTerminal(titles[sk.ChatID]); title != "" {
			label = fmt.Sprintf("%s (%s)", title, label)
		}
		var archIDs []string
		for _, id := range sk.ArchivedMessageIDs {
			archIDs = append(archIDs, fmt.Sprintf("#%d", id))
		}
		if len(archIDs) > 0 {
			_, _ = fmt.Fprintf(out, "    %s: live %s matched retired archived %s\n",
				label, textutil.SanitizeTerminal(sk.LiveMessageID), strings.Join(archIDs, ", "))
		} else {
			_, _ = fmt.Fprintf(out, "    %s: live %s (overlap neighborhood scan truncated)\n",
				label, textutil.SanitizeTerminal(sk.LiveMessageID))
		}
	}
	_, _ = fmt.Fprintf(out, "    To preview and import skipped live messages alongside archived originals for a chat, run: msgvault sync-beeper reanchor --account %s --anchor '<chatID>=backfill' (add --yes to apply; keep any --local, --remote, --home, or --config flags used above)\n",
		textutil.SanitizeTerminal(accountID))
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func printBeeperSummary(out io.Writer, accountID string, sum *beeper.ImportSummary) {
	_, _ = fmt.Fprintf(out, "  %s done in %s: %d chats, %d messages (%d added",
		textutil.SanitizeTerminal(accountID), sum.Duration.Round(time.Second), sum.ChatsProcessed, sum.MessagesProcessed, sum.MessagesAdded)
	if sum.MessagesUpdated > 0 {
		_, _ = fmt.Fprintf(out, ", %d updated", sum.MessagesUpdated)
	}
	_, _ = fmt.Fprint(out, ")")
	if sum.ReactionsRefreshed > 0 {
		_, _ = fmt.Fprintf(out, ", %d reactions refreshed", sum.ReactionsRefreshed)
	}
	if sum.ChatsReopened > 0 {
		_, _ = fmt.Fprintf(out, ", %d chats reopened for backfilled history", sum.ChatsReopened)
	}
	if sum.ObservationsRecorded > 0 {
		_, _ = fmt.Fprintf(out, ", %d address observations", sum.ObservationsRecorded)
	}
	if sum.IdentityAutoResolved > 0 {
		_, _ = fmt.Fprintf(out, ", %d identities resolved", sum.IdentityAutoResolved)
	}
	if sum.IdentityCandidates > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity suggestions", sum.IdentityCandidates)
	}
	if sum.IdentityConflicts > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity conflicts", sum.IdentityConflicts)
	}
	if sum.IdentityReplayErrors > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity replay pending", sum.IdentityReplayErrors)
	}
	if sum.RosterRepairErrors > 0 {
		_, _ = fmt.Fprintf(out, ", %d membership repairs failed", sum.RosterRepairErrors)
	}
	if sum.AttachmentsDownloaded > 0 {
		_, _ = fmt.Fprintf(out, ", %d attachments", sum.AttachmentsDownloaded)
	}
	if sum.AttachmentsPending > 0 {
		_, _ = fmt.Fprintf(out, ", %d media pending (see backfill-beeper-media)", sum.AttachmentsPending)
	}
	writeBeeperMediaSkipSummary(out, sum)
	if sum.Errors > 0 {
		_, _ = fmt.Fprintf(out, ", %d errors", sum.Errors)
	}
	_, _ = fmt.Fprintln(out)
}

func writeBeeperMediaSkipSummary(out io.Writer, sum *beeper.ImportSummary) {
	if sum.AttachmentsOverCap > 0 {
		qualifier := ""
		if sum.AttachmentsOverCapUnknownSize > 0 {
			qualifier = "at least "
		}
		_, _ = fmt.Fprintf(out, ", %d media over size cap (%s%s total)",
			sum.AttachmentsOverCap, qualifier, formatSize(sum.AttachmentsOverCapBytes))
	}
	otherSkipped := max(int64(0), sum.AttachmentsSkipped-sum.AttachmentsOverCap)
	if otherSkipped > 0 {
		_, _ = fmt.Fprintf(out, ", %d media skipped by policy", otherSkipped)
	}
	if sum.AttachmentsUnavailable > 0 {
		_, _ = fmt.Fprintf(out, ", %d media no longer available at source", sum.AttachmentsUnavailable)
	}
}

// resolveBeeperSyncAccounts returns the Beeper accountIDs to sync: the
// explicit flag values, or every registered beeper source that passes the
// config include/exclude filters.
func resolveBeeperSyncAccounts(ctx context.Context, s *store.Store, flagAccounts []string, cfg *config.Config) ([]string, error) {
	return resolveBeeperAccounts(ctx, s, flagAccounts, cfg, false)
}

func resolveBeeperAccounts(ctx context.Context, s *store.Store, flagAccounts []string, cfg *config.Config, allowHistoryOnly bool) ([]string, error) {
	sources, err := s.ListSourcesContext(ctx, sourceTypeBeeper)
	if err != nil {
		return nil, fmt.Errorf("list beeper sources: %w", err)
	}
	if len(flagAccounts) > 0 {
		registered := make(map[string]*store.Source, len(sources))
		aliases := make(map[string]*store.Source, len(sources))
		for _, src := range sources {
			registered[src.Identifier] = src
			if src.Alias != "" {
				aliases[strings.ToLower(src.Alias)] = src
			}
		}
		seen := make(map[string]struct{}, len(flagAccounts))
		out := make([]string, 0, len(flagAccounts))
		for _, accountID := range flagAccounts {
			src, ok := registered[accountID]
			if !ok {
				src, ok = aliases[strings.ToLower(accountID)]
			}
			if !ok {
				return nil, fmt.Errorf("beeper account %q is not registered (run 'add-beeper' first)", accountID)
			}
			if src.MergedIntoSourceID != 0 {
				return nil, fmt.Errorf("beeper source %d: %w", src.ID, store.ErrSourceRetired)
			}
			if src.HistoryOnly && !allowHistoryOnly {
				return nil, fmt.Errorf("beeper source %d is history-only; use update-account --source-id %d --history-only=false before syncing", src.ID, src.ID)
			}
			accountID = src.Identifier
			if _, duplicate := seen[accountID]; duplicate {
				continue
			}
			seen[accountID] = struct{}{}
			out = append(out, accountID)
		}
		return out, nil
	}
	var out []string
	if cfg == nil {
		return nil, errors.New("configuration is unavailable")
	}
	for _, src := range sources {
		if (src.HistoryOnly && !allowHistoryOnly) || src.MergedIntoSourceID != 0 {
			continue
		}
		if cfg.Beeper.AccountIncluded(src.Identifier) {
			out = append(out, src.Identifier)
		}
	}
	if len(sources) == 0 {
		return nil, errors.New("no Beeper accounts registered (run 'add-beeper' first)")
	}
	return out, nil
}

// filterBeeperReanchorMarkedAccounts leaves accounts that scheduled sync may
// safely import. A source marked by an anchor mismatch stays out of the
// rotation until the saved IDs match the current installation. Those checks
// end at stopAt.
func filterBeeperReanchorMarkedAccounts(
	ctx context.Context,
	s *store.Store,
	accountIDs []string,
	imp *beeper.Importer,
	stopAt time.Time,
) ([]string, error) {
	eligible := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		source, err := s.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, accountID)
		if err != nil {
			return nil, fmt.Errorf("resolve beeper source %q for anchor marker: %w", accountID, err)
		}
		if source.HistoryOnly || source.MergedIntoSourceID != 0 {
			continue
		}
		reason, marked, err := s.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(source.ID))
		if err != nil {
			return nil, err
		}
		if marked && !resumeMarkedBeeperAccount(ctx, imp, source.ID, accountID, reason, stopAt) {
			continue
		}
		eligible = append(eligible, accountID)
	}
	return eligible, nil
}

// resumeMarkedBeeperAccount reports whether a marked account's saved message
// IDs match again, and logs why the account stays skipped when they don't.
func resumeMarkedBeeperAccount(
	ctx context.Context,
	imp *beeper.Importer,
	sourceID int64,
	accountID, reason string,
	stopAt time.Time,
) bool {
	hint := syncalert.ReanchorHint(sourceID, accountID)
	if imp != nil {
		checkCtx, cancel := context.WithDeadline(ctx, stopAt)
		defer cancel()
		err := imp.ClearVerifiedReanchor(checkCtx, sourceID, accountID)
		if err == nil {
			return true
		}
		if !errors.Is(err, beeper.ErrNeedsReanchor) && !errors.Is(err, jobctx.ErrYieldedToWaiter) {
			reason, hint = err.Error(), recoveryHint(err)
		}
	}
	slog.Warn("skipping scheduled Beeper sync until saved message IDs can be verified",
		"source_id", sourceID,
		"account", accountID,
		"hint", hint,
		"reason", reason)
	return false
}

// beeperImportOptions builds the config-derived import options shared by the
// CLI and scheduler paths (flag overlays are applied by the CLI caller).
func beeperImportOptions(accountID string, cfg *config.Config) beeper.ImportOptions {
	policy := cfg.Beeper.MediaPolicy(accountID)
	return beeper.ImportOptions{
		AccountID:      accountID,
		AttachmentsDir: cfg.AttachmentsDir(),
		MaxMediaBytes:  policy.MaxBytes,
		MediaPolicy:    policy,
	}
}

// openBeeperImporter performs the shared beeper-command prologue: open the
// store, load the token, resolve the target accounts, and build the importer.
// The returned cleanup closes the store.
func openBeeperImporter(ctx context.Context, flagAccounts []string, state *invocation, allowHistoryOnly bool) (imp *beeper.Importer, s *store.Store, accountIDs []string, dbPath string, cleanup func(), err error) {
	return openBeeperImporterWithMode(ctx, flagAccounts, state, allowHistoryOnly, true)
}

func openBeeperImporterWithMode(ctx context.Context, flagAccounts []string, state *invocation, allowHistoryOnly, writable bool) (imp *beeper.Importer, s *store.Store, accountIDs []string, dbPath string, cleanup func(), err error) {
	if state == nil {
		return nil, nil, nil, "", nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if writable {
		s, cleanup, err = openWritableStoreAndInitForIngestInvocation(ctx, state)
	} else {
		s, cleanup, err = openInitializedStoreForInvocation(ctx, state)
	}
	if err != nil {
		return nil, nil, nil, "", nil, err
	}
	token, err := beeper.LoadToken(cfg.TokensDir())
	if err != nil {
		cleanup()
		return nil, nil, nil, "", nil, err
	}
	accountIDs, err = resolveBeeperAccounts(ctx, s, flagAccounts, cfg, allowHistoryOnly)
	if err != nil {
		cleanup()
		return nil, nil, nil, "", nil, err
	}
	if len(accountIDs) == 0 {
		cleanup()
		return nil, nil, nil, "", nil, errors.New("no active Beeper accounts to sync")
	}
	return beeper.NewImporter(s, beeperClient(cfg, token)), s, accountIDs, cfg.DatabaseDSN(), cleanup, nil
}

// withInterruptCancel derives a context canceled on SIGINT/SIGTERM, printing
// note to stderr on the first signal. The returned stop must be deferred.
func withInterruptCancel(cmd *cobra.Command, note string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(cmd.Context())
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigChan:
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() { signal.Stop(sigChan); cancel() }
}

// runConfiguredBeeperSync is the daemon scheduler entrypoint: an incremental
// sync of every registered Beeper account. Per-account failures are collected
// so one broken account does not starve the others, and the analytics cache is
// rebuilt after any attempt so partial writes become visible too.
func runConfiguredBeeperSync(ctx context.Context, s *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if err := refreshConversationPolicyForSync(ctx, s, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	accountIDs, err := resolveBeeperSyncAccounts(ctx, s, nil, cfg)
	if err != nil {
		return err
	}
	token, tokenErr := beeper.LoadToken(cfg.TokensDir())
	var imp *beeper.Importer
	if tokenErr == nil {
		imp = beeper.NewImporter(s, beeperClient(cfg, token))
	}
	deadline := time.Now().Add(scheduledBeeperBudget - 15*time.Second)
	accountIDs, err = filterBeeperReanchorMarkedAccounts(ctx, s, accountIDs, imp, deadline)
	if err != nil {
		return err
	}
	if len(accountIDs) == 0 {
		return nil
	}
	if err := tokenErr; err != nil {
		for _, id := range accountIDs {
			_ = recordSyncAttempt(ctx, sourceTypeBeeper, id, err)
		}
		return err
	}

	shouldStop := func() bool {
		return time.Now().After(deadline) || jobctx.PreemptionRequested(ctx)
	}
	return runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accountIDs, scheduledBeeperRotation, shouldStop,
		func(accountID string) (bool, error) {
			opts := beeperImportOptions(accountID, cfg)
			opts.Scheduled = true
			opts.ShouldStop = shouldStop
			opts.StopAt = deadline
			sum, err := imp.Import(ctx, opts)
			return sum != nil && sum.Stopped, err
		},
		func() error { return rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), "beeper") },
	)
}

// scheduledBeeperBudget bounds one scheduled Beeper job across all accounts.
// Imports stop at the next chat or backfill-page boundary once it is spent
// and resume from their cursors on the next run. Fifteen seconds are reserved
// for bounded checkpoint and terminal sync writes after imports stop.
const scheduledBeeperBudget = 3 * time.Minute

// scheduledBeeperRotation remembers where the last scheduled run stopped and
// which accounts a yielding pass has already visited, so accounts late in store
// order are not starved and yield follow-ups resume the pass instead of
// restarting it.
var scheduledBeeperRotation = &scheduledAccountRotation{}

// scheduledAccountRotation orders scheduled accounts starting from the
// account after the previous run's last attempt. While follow-ups resume runs
// that yielded to queued work, it also holds the accounts the current pass has
// visited. Like the rotation, this lives only in the daemon; a restart begins
// a new pass.
type scheduledAccountRotation struct {
	mu      sync.Mutex
	next    string
	visited map[string]bool
	// passOpen reports that a pass has started and not yet completed.
	passOpen bool
}

func (r *scheduledAccountRotation) order(accountIDs []string) []string {
	r.mu.Lock()
	next := r.next
	r.mu.Unlock()
	start := slices.Index(accountIDs, next)
	if start <= 0 {
		return slices.Clone(accountIDs)
	}
	return append(slices.Clone(accountIDs[start:]), accountIDs[:start]...)
}

func (r *scheduledAccountRotation) resumeAt(accountID string) {
	r.mu.Lock()
	r.next = accountID
	r.mu.Unlock()
}

// remaining returns the accounts in rotation order that the current pass has
// not visited. A fresh trigger starts a new pass unless preserveOpen is set
// and a pass is unfinished. A continuation after a completed pass has no work.
func (r *scheduledAccountRotation) remaining(accountIDs []string, continuation, preserveOpen bool) []string {
	ordered := r.order(accountIDs)
	r.mu.Lock()
	defer r.mu.Unlock()
	if continuation && !r.passOpen {
		return nil
	}
	if !continuation && (!preserveOpen || !r.passOpen) {
		r.visited = nil
	}
	r.passOpen = true
	left := slices.DeleteFunc(slices.Clone(ordered), func(id string) bool { return r.visited[id] })
	if len(left) == 0 {
		r.visited = nil
		return ordered
	}
	return left
}

func (r *scheduledAccountRotation) visit(accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.visited == nil {
		r.visited = make(map[string]bool)
	}
	r.visited[accountID] = true
}

// completePass reports whether every account has had its turn in the current
// pass, and if so clears the progress so the next run starts a new pass.
func (r *scheduledAccountRotation) completePass(accountIDs []string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.ContainsFunc(accountIDs, func(id string) bool { return !r.visited[id] }) {
		return false
	}
	r.visited = nil
	r.passOpen = false
	return true
}

type accountPreemptionPolicy bool

const (
	cooperativeAccountPreemption accountPreemptionPolicy = false
	cancelingAccountPreemption   accountPreemptionPolicy = true
)

// runScheduledAccountAttempts keeps per-account failures isolated while
// rebuilding analytics after any import attempt, since even a failed or
// canceled attempt may have committed messages from healthy chats. An
// attempt that reports it stopped early, or a spent budget (shouldStop)
// before the next account, ends the job; the rotation starts the next run
// with the next account.
//
// A pass gives every account one turn, whether the account finishes, fails, or
// stops at a boundary; stopped accounts resume from their own cursors on their
// next turn. A run asked to yield gets a follow-up from the scheduler, which
// visits only the accounts the pass has not reached. Inline also retains that
// progress when a tick or request merges into an unfinished pass. Beeper starts
// a new pass for any fresh trigger. A yielded run that completes a pass defers
// until the next trigger.
func runScheduledAccountAttempts(
	ctx context.Context,
	sourceType string,
	preemption accountPreemptionPolicy,
	accountIDs []string,
	rotation *scheduledAccountRotation,
	shouldStop func() bool,
	attempt func(string) (bool, error),
	rebuild func() error,
) error {
	var errs []error
	attempted := 0
	resumeAt := ""
	canceling := preemption == cancelingAccountPreemption
	continuation := jobctx.Continuation(ctx)
	preserveOpen := canceling
	ordered := rotation.remaining(accountIDs, continuation, preserveOpen)
	if len(ordered) == 0 {
		return scheduler.ErrDeferUntilNextTrigger
	}
	for idx, accountID := range ordered {
		if ctx.Err() != nil {
			// Cancelled between accounts (a yield or shutdown): start here next.
			resumeAt = accountID
			break
		}
		if attempted > 0 && shouldStop != nil && shouldStop() {
			resumeAt = accountID
			break
		}
		attempted++
		stopped, err := attempt(accountID)
		if err != nil || !stopped {
			_ = recordSyncAttempt(ctx, sourceType, accountID, err)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", sourceType, accountID, err))
		}
		if ctx.Err() == nil || (canceling && err == nil) {
			rotation.visit(accountID)
		}
		if stopped || ctx.Err() != nil {
			// A large account must not consume every tick. Its own cursors
			// preserve progress while the next account gets a turn.
			resumeAt = ordered[(idx+1)%len(ordered)]
			break
		}
	}
	rotation.resumeAt(resumeAt)
	if attempted > 0 {
		if err := rebuild(); err != nil {
			errs = append(errs, err)
		}
	}
	if ctx.Err() != nil && (!canceling || !jobctx.YieldedToWaiter(ctx)) {
		errs = append(errs, ctx.Err())
		return errors.Join(errs...)
	}
	if rotation.completePass(accountIDs) && jobctx.PreemptionRequested(ctx) {
		return errors.Join(append([]error{scheduler.ErrDeferUntilNextTrigger}, errs...)...)
	}
	if canceling && ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}

func init() {
	rootCmd.AddCommand(addManualSyncCacheFlags(newSyncBeeperCmd()))
}
