package cmd

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/callsync"
)

type callSyncFlags struct {
	limit       int
	after       string
	full, probe bool
}

func (a *storeAPIAdapter) syncCalls(cmd *cobra.Command, flags callSyncFlags, args []string) error {
	ctx := cmd.Context()
	cfg := invocationFromCommand(cmd).cfg
	out := cmd.OutOrStdout()
	var err error
	var after time.Time
	if flags.after != "" {
		after, err = time.Parse(time.DateOnly, flags.after)
		if err != nil {
			return usageErr(cmd, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD): %w", flags.after, err))
		}
	}
	var sources []callsync.Source
	if cmd.Name() == "sync-bland" {
		entries := blandSources(cfg)
		if flags.probe {
			src, err := entries.one(args)
			if err != nil {
				return err
			}
			client, err := newBlandSourceClient(*src)
			if err != nil {
				return err
			}
			return runBlandProbe(ctx, out, client)
		}
		selected, err := entries.selected(args)
		if err != nil {
			return err
		}
		for _, src := range selected {
			sources = append(sources, blandCallSource(src))
		}
	} else {
		entries := twilioSources(cfg)
		if flags.probe {
			src, err := entries.one(args)
			if err != nil {
				return err
			}
			client, err := newTwilioSourceClient(*src)
			if err != nil {
				return err
			}
			return runTwilioProbe(ctx, out, client)
		}
		selected, err := entries.selected(args)
		if err != nil {
			return err
		}
		for _, src := range selected {
			sources = append(sources, twilioCallSource(src))
		}
	}

	var errs []error
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := src.Options.Identifier
		src.Options.AttachmentsDir = a.config.AttachmentsDir()
		src.Options.Limit = flags.limit
		src.Options.Full = flags.full || !after.IsZero()
		src.Options.CreatedAfter = after
		summary, err := src.Sync(ctx, a.store, len(args) > 0, func() error {
			return writeMeetingSyncStart(cmd, src.Label+" calls", id)
		})
		if summary != nil {
			writeCallSyncSummary(out, src.Label, cmd.Name(), id, summary, err != nil, callResumeFlags(flags.limit, flags.after, flags.full))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s sync %s failed: %w", src.Type, id, err))
		}
	}
	return errors.Join(errs...)
}
