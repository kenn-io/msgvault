package cmd

import (
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
)

func newRepairDerivedCmd(a *storeAPIAdapter) *cobra.Command {
	var opts repaircmd.DerivedOptions
	cmd := &cobra.Command{
		Use:   "repair-derived",
		Short: "Re-derive message text and metadata from stored payloads",
		Long: `Re-derive stored message columns from the payloads archived with them.

Message bodies, snippets, the search index, and attachment metadata are computed
from a provider's payload when a message is imported, so improving how they are
derived leaves already-archived rows stale. This command recomputes them from
the verbatim payload stored alongside every message. Sources with retained MIME,
including custom email labels, rebuild bodies, HTML, previews, and search.
Events from calendar files, CalDAV, and emailed invitations rebuild their text,
so search finds them by guest name.
For every source it also derives account attribution (the
address searched by account: and received:) for email and calendar rows still
waiting for it. It also derives explicit email linkage from archived MIME.

After an upgrade, the daemon rebuilds saved email text in the background.
Syncs and imports retry failed saves and derive pending account attribution.
Run this command to repair the archive immediately. It works entirely
against the local archive: no provider connection is needed, and messages the
provider no longer holds are repaired too. Only derived columns are rewritten;
raw payloads, downloaded media, and sync cursors are untouched, so it is
idempotent.

Empty attachments are omitted. Valid files and existing metadata are preserved.
Corrupt files, conflicting metadata or unusable archived originals cause an error
without changes.

Examples:
  msgvault repair-derived
  msgvault repair-derived --source-type imap
  msgvault repair-derived --source-type beeper
  msgvault repair-derived --source-type beeper --identifier instagramgo`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if cmd.Flags().Changed("attachment-message") && strings.TrimSpace(opts.AttachmentMessage) == "" {
				return usageErr(cmd, errors.New("--attachment-message requires a nonempty reference"))
			}
			if cmd.Flags().Changed("source-id") && (opts.SourceID <= 0 || opts.AttachmentMessage == "") {
				return errors.New("--source-id requires --attachment-message and a positive ID")
			}
			if opts.AttachmentMessage != "" && (len(opts.SourceTypes) > 0 || len(opts.Identifiers) > 0) {
				return errors.New("--attachment-message uses --source-id rather than source filters")
			}
			if a == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			finish, err := preparePolicyWrite(cmd.Context(), a.store)
			if err != nil {
				return err
			}
			defer finish()
			rt := repaircmd.Runtime{Store: a.store, Config: state.cfg, Refresh: refreshMaintenanceCache}
			run := func(ctx context.Context) (err error) {
				defer a.recoverMaintenance(&err)
				return rt.RepairDerived(ctx, cmd.OutOrStdout(), opts)
			}
			if opts.AttachmentMessage != "" {
				return attachmentjobs.WithMutation(cmd.Context(), a.attachmentMaintenance, run)
			}
			return run(cmd.Context())
		},
	}
	cmd.Flags().StringArrayVar(&opts.SourceTypes, "source-type", nil,
		"source type to repair (repeatable; default: every source)")
	cmd.Flags().StringArrayVar(&opts.Identifiers, "identifier", nil,
		"source identifier to repair (repeatable; default: all matching sources)")
	cmd.Flags().StringVar(&opts.AttachmentMessage, "attachment-message", "", "restore missing attachments from one saved Gmail message")
	cmd.Flags().Int64Var(&opts.SourceID, "source-id", 0, "scope --attachment-message to one positive source ID")
	return cmd
}

func init() {
	rootCmd.AddCommand(newRepairDerivedCmd(nil))
}
