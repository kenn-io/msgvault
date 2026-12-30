package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beepercmd"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/store"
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

			syncErrors := beepercmd.RunAccounts(ctx, cmd.OutOrStdout(), s, accountIDs, len(syncBeeperAccounts) > 0,
				func(ctx context.Context, accountID string) (*beeper.ImportSummary, error) {
					opts := beepercmd.ImportOptions(accountID, cfg)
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
	cmd.Flags().IntVar(&syncBeeperLimit, "limit", 0, "max messages per chat this run, checked after each page of about 20 (0 = no limit; limited chats resume on the next run)")
	cmd.Flags().BoolVar(&syncBeeperFull, "full", false, "ignore stored cursors and re-fetch every message (repairs/backfills existing rows in place)")
	cmd.Flags().StringArrayVar(&syncBeeperAccounts, "account", nil, "Beeper accountID to sync (repeatable; default: all registered accounts)")
	cmd.Flags().BoolVar(&syncBeeperNoMedia, "no-media", false, "skip attachment downloads for this run")
	cmd.AddCommand(newSyncBeeperReanchorCmd())
	cmd.AddCommand(newSyncBeeperRepairMergedCmd(nil))
	return cmd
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
	token, err := desktop.LoadToken(cfg.TokensDir())
	if err != nil {
		cleanup()
		return nil, nil, nil, "", nil, err
	}
	accountIDs, err = beepercmd.ResolveAccounts(ctx, s, flagAccounts, cfg, allowHistoryOnly)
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
	accountIDs, err := beepercmd.ResolveAccounts(ctx, s, nil, cfg, false)
	if err != nil {
		return err
	}
	accountIDs, err = beepercmd.FilterScheduledAccounts(ctx, s, accountIDs)
	if err != nil {
		return err
	}
	if len(accountIDs) == 0 {
		return nil
	}
	token, err := desktop.LoadToken(cfg.TokensDir())
	if err != nil {
		for _, id := range accountIDs {
			_ = recordSyncAttempt(ctx, sourceTypeBeeper, id, err)
		}
		return err
	}
	imp := beeper.NewImporter(s, beeperClient(cfg, token))
	deadline := time.Now().Add(scheduledBeeperBudget - 15*time.Second)
	shouldStop := func() bool {
		return time.Now().After(deadline) || jobctx.PreemptionRequested(ctx)
	}
	return scheduledBeeperRotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accountIDs, shouldStop,
		func(accountID string) (bool, error) {
			opts := beepercmd.ImportOptions(accountID, cfg)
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
var scheduledBeeperRotation = &syncattempt.Rotation{Record: recordSyncAttempt}

func init() {
	rootCmd.AddCommand(addManualSyncCacheFlags(newSyncBeeperCmd()))
}
