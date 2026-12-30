package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/store"
)

const syncBeeperCommandName = "sync-beeper"

// newSyncBeeperCmd builds the command for the CLI, which forwards it to the
// daemon, or for the daemon, which supplies run.
func newSyncBeeperCmd(run func(*cobra.Command, chatsync.BeeperOptions) error) *cobra.Command {
	var opts chatsync.BeeperOptions
	cmd := &cobra.Command{
		Use:   syncBeeperCommandName,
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
			if run != nil {
				return run(cmd, opts)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		},
	}
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "max messages per chat this run, checked after each page of about 20 (0 = no limit; limited chats resume on the next run)")
	cmd.Flags().BoolVar(&opts.Full, "full", false, "ignore stored cursors and re-fetch every message (repairs/backfills existing rows in place)")
	cmd.Flags().StringArrayVar(&opts.Accounts, "account", nil, "Beeper accountID to sync (repeatable; default: all registered accounts)")
	cmd.Flags().BoolVar(&opts.NoMedia, "no-media", false, "skip attachment downloads for this run")
	if run == nil {
		cmd.AddCommand(newSyncBeeperReanchorCmd(nil))
		cmd.AddCommand(newSyncBeeperRepairMergedCmd(nil))
	}
	return addManualSyncCacheFlags(cmd)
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

// runConfiguredBeeperSync is the daemon scheduler entrypoint.
func runConfiguredBeeperSync(ctx context.Context, s *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if err := refreshConversationPolicyForSync(ctx, s, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	return newChatRunner(state, s, io.Discard).SyncScheduledBeeper(ctx, scheduledBeeperRotation, func() error {
		return rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), "beeper")
	})
}

// scheduledBeeperRotation remembers where the last scheduled run stopped and
// which accounts a yielding pass has already visited, so accounts late in store
// order are not starved and yield follow-ups resume the pass instead of
// restarting it.
var scheduledBeeperRotation = &syncattempt.Rotation{Record: recordSyncAttempt}

func init() {
	rootCmd.AddCommand(newSyncBeeperCmd(nil))
}
