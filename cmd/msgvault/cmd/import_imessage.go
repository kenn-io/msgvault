package cmd

import (
	"context"
	"errors"
	"math"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportImessageCmd(run importRunner) *cobra.Command {
	var opts importcmd.IMessageOptions
	command := &cobra.Command{
		Use:   "import-imessage",
		Short: "Import iMessages from local database",
		Long: `Import iMessages from macOS's local Messages database (chat.db).

Reads messages from ~/Library/Messages/chat.db and stores them in the
msgvault archive. This is a read-only operation that does not modify
the iMessage database.

Available local attachments are copied with their messages. Missing or
offloaded files remain unavailable; this command does not fetch iCloud media.
Use --messages-root to select a copied Messages folder; only its
Attachments and StickerCache folders are read.

Requires Full Disk Access permission in System Settings > Privacy & Security.

Date filters:
  --after 2024-01-01     Only messages on or after this date
  --before 2024-12-31    Only messages before this date

Contact names:
  chat.db only stores phone/email handles, not contact names. Pass
  --contacts /path/to/contacts.vcf to backfill display names from a
  vCard export (e.g. macOS Contacts.app → File → Export → Export vCard).

Examples:
  msgvault import-imessage
  msgvault import-imessage --after 2024-01-01
  msgvault import-imessage --limit 100
  msgvault import-imessage --db-path /path/to/chat.db
  msgvault import-imessage --contacts ~/contacts.vcf`,

		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := refuseBlankFlags("after", "before")(cmd, args); err != nil {
				return err
			}
			if opts.MaxMediaMB < 0 {
				return usageErr(cmd, errors.New("--max-media-mb must be non-negative"))
			}
			if opts.MaxMediaMB > math.MaxInt64>>20 {
				return usageErr(cmd, errors.New("--max-media-mb is too large"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.IMessage(ctx, opts) })
		},
	}
	command.Flags().StringVar(
		&opts.DBPath, "db-path", "",
		"path to chat.db (default: ~/Library/Messages/chat.db)",
	)
	command.Flags().StringVar(
		&opts.Before, "before", "",
		"only messages before this date (YYYY-MM-DD)",
	)
	command.Flags().StringVar(
		&opts.After, "after", "",
		"only messages after this date (YYYY-MM-DD)",
	)
	command.Flags().IntVar(
		&opts.Limit, "limit", 0,
		"limit number of messages (for testing)",
	)
	command.Flags().StringVar(
		&opts.Me, "me", "",
		"your phone/email for recipient tracking (default: source identifier 'local')",
	)
	command.Flags().StringVar(
		&opts.Contacts, "contacts", "",
		"path to .vcf file used to backfill participant display names by phone/email",
	)
	command.Flags().StringVar(
		&opts.MessagesRoot, "messages-root", "",
		"Messages folder to read attachments from (default ~/Library/Messages); rebase copied Mac paths here",
	)
	command.Flags().BoolVar(
		&opts.NoAttachments, "no-attachments", false,
		"Do not store attachments to disk (messages and attachment metadata are still imported)",
	)
	command.Flags().Int64Var(
		&opts.MaxMediaMB, "max-media-mb", 0,
		"maximum attachment size in MiB (0 = configured/default limit)",
	)
	command.Flags().BoolVar(
		&opts.NoBuildCache, "no-build-cache", false,
		"skip analytics cache refresh after this import",
	)
	return command
}

func init() { rootCmd.AddCommand(newImportImessageCmd(forwardImport)) }
