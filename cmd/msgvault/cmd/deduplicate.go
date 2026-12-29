package cmd

import (
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/dedupcmd"
	"go.kenn.io/msgvault/internal/store"
)

const deduplicateCommandName = "deduplicate"

var deduplicateCmd = &cobra.Command{
	Use:     deduplicateCommandName,
	PreRunE: refuseBlankFlags("account", "collection", "prefer"),
	Aliases: []string{"dedup", "dedupe"},
	Short:   "Find and merge duplicate messages within an account",
	Args: func(cmd *cobra.Command, args []string) error {
		err := usageErr(cmd, cobra.NoArgs(cmd, args))
		if err == nil {
			return nil
		}
		if cmd.Flags().Changed("undo") {
			return withHint(err, "to undo several runs, repeat --undo <batch-id>")
		}
		if cmd.Flags().Changed("account") || cmd.Flags().Changed("collection") {
			return err
		}
		return withHint(err, "to deduplicate one account, use --account <name>")
	},
	Long: `Find and merge duplicate messages within a single account
(for example, the same mbox imported twice, or stored MIME that
generates two copies of the same RFC822 Message-ID inside one ingest
source). Cross-source comparison requires --collection.

Duplicates are grouped by the RFC822 Message-ID header. For each group the
engine selects a survivor, unions the labels from every copy onto the
survivor, and hides the pruned copies in the msgvault database.

By default, deduplicate ONLY modifies the msgvault database. Your original
source files and remote servers are never modified. Hidden rows can be
restored with --undo, so a dedup run is fully reversible.

Terminology:
  "account"     One ingest source/archive (a single Gmail OAuth
                connection, one mbox import, one IMAP source, etc.).
  "collection"  A named, user-defined grouping of accounts.

Scope:
  --account <name>      Scope dedup to one account. Never crosses
                        source boundaries.
  --collection <name>   Dedup across every member account of a collection.
                        This is the only way to compare messages across
                        sources, and it is an explicit user opt-in:
                        a duplicate Message-ID or matching content hash
                        across two accounts in the collection will hide
                        the loser locally. Use --dry-run first to
                        review what would be merged. Cross-source pruning
                        is local-only and reversible with --undo;
                        --delete-dups-from-source-server only stages
                        remote deletion when the loser and the survivor
                        share a source and matching normalized raw MIME.
  (no flag)             Dedup runs per-account independently for every
                        account. Source boundaries are never crossed.

For Beeper chat backfills, use --account <name> --across-conversations --dry-run
to review matching conversation pairs. Apply with --yes and one or more
--pair tokens from that preview. Only archive-only copies are hidden.

Use --dry-run to scan and report without writing anything.
Use --content-hash to also group messages by normalized raw MIME when
Message-ID matching is insufficient.
Use --undo <batch-id> to reverse a previous dedup run. Pass --undo
multiple times to reverse several batches in one invocation; failures
on one batch do not skip later batches, and any errors are aggregated
and reported at the end.`,
	RunE: runDeduplicate,
}

var dedupOptions dedupcmd.Options

func runDeduplicate(cmd *cobra.Command, _ []string) error {
	if err := dedupOptions.ValidateChatFlags(); err != nil {
		return err
	}
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	if !isDaemonCLISubprocess() {
		if dedupOptions.CanUseDaemonRunner() {
			return runDaemonCLICommandHTTPFromCobra(cmd, nil)
		}
		return runDeduplicateInteractiveHTTP(cmd)
	}

	var st *store.Store
	var cleanup func()
	var err error
	if dedupOptions.AcrossConversations && dedupOptions.DryRun {
		st, cleanup, err = openReadOnlyStoreForInvocation(cmd.Context(), state)
	} else if dedupOptions.AcrossConversations {
		st, cleanup, err = openInitializedStoreForInvocation(cmd.Context(), state)
	} else {
		st, cleanup, err = openWritableStoreAndInitForInvocation(cmd.Context(), state)
	}
	if err != nil {
		return err
	}
	defer cleanup()

	return dedupOptions.RunLocal(cmd, st, cfg, logger)
}

func runDeduplicateInteractiveHTTP(cmd *cobra.Command) error {
	_ = dedupcmd.SourcePreference(dedupOptions.Prefer, cmd.ErrOrStderr())
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	approved, err := dedupOptions.Confirm(cmd, st)
	if err != nil || !approved {
		return err
	}
	return runDaemonCLICommandHTTPFromCobra(cmd, nil)
}

func init() {
	rootCmd.AddCommand(deduplicateCmd)
	dedupOptions.BindFlags(deduplicateCmd)
}
