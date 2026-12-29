package cmd

import (
	"context"
	"errors"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/gmail/inventory"
	"go.kenn.io/msgvault/internal/store"
)

type gmailInventoryDeps struct {
	openStore func(context.Context) (*store.Store, func(), error)
	newClient func(context.Context, *store.Source) (gmail.API, error)
}

func defaultGmailInventoryDeps() gmailInventoryDeps {
	return gmailInventoryDeps{
		openStore: func(ctx context.Context) (*store.Store, func(), error) {
			return openReadOnlyStoreForInvocation(ctx, invocationFromContext(ctx))
		},
		newClient: func(ctx context.Context, source *store.Source) (gmail.API, error) {
			return buildAPIClient(ctx, source, oauthManagerCache(invocationFromContext(ctx)), nil)
		},
	}
}

func newDiagnoseGmailInventoryCmd(deps gmailInventoryDeps) *cobra.Command {
	var opts inventory.Options
	var timeout time.Duration
	var jsonOut bool
	command := &cobra.Command{
		Use:          "diagnose-gmail-inventory --source-id <id>",
		SilenceUsage: true,
		Short:        "Compare Gmail message IDs with one archived source",
		Long: `Compare Gmail message IDs without syncing or repairing the archive.
Gmail is listed without search or label filters, including Spam and Trash.
The archive includes hidden messages and messages deleted from Gmail.
History retained only from merged accounts is excluded. Matching IDs do not
verify saved original emails, attachments, extracted data or stored files.

A complete result means all Gmail pages and archived IDs were read, and
Gmail's history IDs (mailbox change markers) were nonzero and unchanged.
The archive and Gmail are read at different times; differences may be temporary.
A changed or unavailable history ID makes the result inconclusive. Interrupted
listing never establishes that an archived ID is absent from Gmail.

--limit bounds each list of IDs, not collection. Counts and omitted totals
remain visible. Resource limits stop collection with a non-success result.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.SourceID <= 0 || opts.Limit < 0 || opts.MaxMessages < 1 || opts.MaxMessages > 10000000 || opts.MaxPages < 1 || opts.MaxPages > 1000000 || timeout <= 0 {
				return usageErr(cmd, errors.New("require a positive --source-id, --max-messages (1..10000000), --max-pages (1..1000000), --timeout, and nonnegative --limit"))
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			ctx, stop := withInterruptCancel(cmd, "")
			defer stop()
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			st, cleanup, err := deps.openStore(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			result, diagnoseErr := inventory.Collect(ctx, st, deps.newClient, opts)
			if err := inventory.Write(cmd.OutOrStdout(), result, jsonOut); err != nil {
				return err
			}
			return diagnoseErr
		},
	}
	command.Flags().Int64Var(&opts.SourceID, "source-id", 0, "one Gmail source ID (required)")
	command.Flags().IntVar(&opts.Limit, "limit", 100, "maximum IDs per difference; 0 prints counts only")
	command.Flags().IntVar(&opts.MaxMessages, "max-messages", 1000000, "maximum archived messages examined and Gmail ID observations per side")
	command.Flags().IntVar(&opts.MaxPages, "max-pages", 10000, "maximum Gmail pages collected")
	command.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "maximum diagnostic duration")
	command.Flags().BoolVar(&jsonOut, "json", false, "output one JSON object")
	return command
}

func init() { rootCmd.AddCommand(newDiagnoseGmailInventoryCmd(defaultGmailInventoryDeps())) }
