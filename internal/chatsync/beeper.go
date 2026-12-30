package chatsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beepercmd"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
)

const sourceTypeBeeper = "beeper"

// scheduledBeeperBudget bounds one scheduled Beeper job across all accounts.
// Imports stop at the next chat or backfill-page boundary once it is spent
// and resume from their cursors on the next run. Fifteen seconds are reserved
// for bounded checkpoint and terminal sync writes after imports stop.
const scheduledBeeperBudget = 3 * time.Minute

// BeeperOptions selects Beeper accounts and how much of them to sync.
type BeeperOptions struct {
	Accounts []string // IDs or aliases; empty means every configured account
	Limit    int
	Full     bool
	NoMedia  bool
}

// SyncBeeper syncs the selected accounts and reports each one's result.
func (r Runner) SyncBeeper(ctx context.Context, options BeeperOptions) error {
	importer, accountIDs, err := r.openBeeper(ctx, options.Accounts, false)
	if err != nil {
		return err
	}
	syncErrors := beepercmd.RunAccounts(ctx, r.Out, r.Store, accountIDs, len(options.Accounts) > 0,
		func(ctx context.Context, accountID string) (*beeper.ImportSummary, error) {
			opts := r.beeperImportOptions(accountID)
			opts.Limit = options.Limit
			opts.Full = options.Full
			opts.NoMedia = opts.NoMedia || options.NoMedia
			return importer.Import(ctx, opts)
		})
	if ctx.Err() != nil {
		r.printf("\nInterrupted — re-run sync-beeper to resume.\n")
		return interrupted(ctx)
	}
	if len(syncErrors) > 0 {
		r.printf("\nErrors:\n")
		for _, err := range syncErrors {
			r.printf("  %s\n", err)
		}
		return fmt.Errorf("%d account(s) failed to sync: %w", len(syncErrors), errors.Join(syncErrors...))
	}
	return nil
}

// BackfillBeeperMedia retries eligible attachment downloads.
func (r Runner) BackfillBeeperMedia(ctx context.Context, accounts []string) error {
	importer, accountIDs, err := r.openBeeper(ctx, accounts, true)
	if err != nil {
		return err
	}
	for _, accountID := range accountIDs {
		sum, err := importer.BackfillMedia(ctx, r.beeperImportOptions(accountID))
		if ctx.Err() != nil {
			r.printf("\nInterrupted — re-run backfill-beeper-media to resume (idempotent).\n")
			return errors.Join(interrupted(ctx), r.RefreshCache(ctx))
		}
		if err != nil {
			return errors.Join(
				fmt.Errorf("beeper media backfill failed for %s: %w", accountID, err),
				r.RefreshCache(ctx),
			)
		}
		beepercmd.WriteBackfillSummary(r.Out, accountID, sum)
		beepercmd.WriteRunFailures(ctx, r.Out, r.Store, sum, accountID, "backfill-beeper-media")
	}
	return r.RefreshCache(ctx)
}

// SyncScheduledBeeper runs one bounded incremental turn. Per-account failures
// are collected so one broken account does not starve the others, and rebuild
// runs after any attempt so partial writes become visible too.
func (r Runner) SyncScheduledBeeper(ctx context.Context, rotation *syncattempt.Rotation, rebuild func() error) error {
	accountIDs, err := beepercmd.ResolveAccounts(ctx, r.Store, nil, r.Config, false)
	if err != nil {
		return err
	}
	accountIDs, err = beepercmd.FilterScheduledAccounts(ctx, r.Store, accountIDs)
	if err != nil {
		return err
	}
	if len(accountIDs) == 0 {
		return nil
	}
	token, err := desktop.LoadToken(r.Config.TokensDir())
	if err != nil {
		for _, id := range accountIDs {
			_ = r.RecordAttempt(ctx, sourceTypeBeeper, id, err)
		}
		return err
	}
	importer := beeper.NewImporter(r.Store, r.NewBeeperClient(token))
	deadline := time.Now().Add(scheduledBeeperBudget - 15*time.Second)
	shouldStop := func() bool {
		return time.Now().After(deadline) || jobctx.PreemptionRequested(ctx)
	}
	return rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accountIDs, shouldStop,
		func(accountID string) (bool, error) {
			opts := r.beeperImportOptions(accountID)
			opts.Scheduled = true
			opts.ShouldStop = shouldStop
			opts.StopAt = deadline
			sum, err := importer.Import(ctx, opts)
			return sum != nil && sum.Stopped, err
		}, rebuild)
}

func (r Runner) openBeeper(ctx context.Context, accounts []string, allowHistoryOnly bool) (*beeper.Importer, []string, error) {
	token, err := desktop.LoadToken(r.Config.TokensDir())
	if err != nil {
		return nil, nil, err
	}
	accountIDs, err := beepercmd.ResolveAccounts(ctx, r.Store, accounts, r.Config, allowHistoryOnly)
	if err != nil {
		return nil, nil, err
	}
	if len(accountIDs) == 0 {
		return nil, nil, errors.New("no active Beeper accounts to sync")
	}
	return beeper.NewImporter(r.Store, r.NewBeeperClient(token)), accountIDs, nil
}

func (r Runner) beeperImportOptions(accountID string) beeper.ImportOptions {
	opts := beepercmd.ImportOptions(accountID, r.Config)
	opts.Progress = func(line string) { r.printf("  %s\n", line) }
	return opts
}

// BeeperReanchorOptions selects the account whose message anchors to repair.
type BeeperReanchorOptions struct {
	Account     string // ID or alias; may be history-only
	Apply       bool
	Resolutions map[string]beeper.AnchorResolution
}

// ReanchorBeeper previews or applies a re-anchor plan.
func (r Runner) ReanchorBeeper(ctx context.Context, options BeeperReanchorOptions) (*beeper.ReanchorReport, error) {
	importer, accountIDs, err := r.openBeeper(ctx, []string{options.Account}, true)
	if err != nil {
		return nil, err
	}
	return importer.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID: accountIDs[0], Apply: options.Apply, Resolutions: options.Resolutions,
	})
}
