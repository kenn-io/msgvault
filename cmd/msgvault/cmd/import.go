package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportWhatsAppCmd(run importRunner) *cobra.Command {
	var format string
	var keyFile string
	var opts importcmd.WhatsAppOptions
	var textOpts importcmd.WhatsAppTextOptions
	command := &cobra.Command{
		Use:     "import-whatsapp <file>",
		PreRunE: refuseBlankFlags("after", "before"),
		Short:   "Import WhatsApp messages from a database or per-chat text export",
		Long: `Import messages from an Android msgstore.db or an Apple
ChatStorage.sqlite database. Apple imports include text, URL, and captioned
media messages from direct and group chats and link replies to quoted messages
in the archive (without downloading native media files). Reading the native
macOS WhatsApp store may require Full Disk Access in
System Settings > Privacy & Security.

An encrypted Android msgstore.db.crypt15 backup needs --key-file. crypt12,
crypt14, password and passkey backups are not supported.

For an unpacked per-chat TXT export, select --format text and supply --chat-id,
--chat-type, --date-order and --timezone (plus optional --me for your sender
label). See the text messages guide for scope.

Examples:
  msgvault import-whatsapp --phone "+447700900000" /path/to/msgstore.db
  msgvault import-whatsapp --phone "+447700900000" --key-file key.txt /path/to/msgstore.db.crypt15
  msgvault import-whatsapp --phone "+447700900000" "$HOME/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"
  msgvault import-whatsapp --phone "+447700900000" --contacts ~/contacts.vcf /path/to/msgstore.db
  msgvault import-whatsapp --phone "+447700900000" --media-dir /path/to/Media /path/to/msgstore.db
  msgvault import-whatsapp --phone "+447700900000" --after 2026-01-01 "$HOME/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite"

--after and --before (YYYY-MM-DD, local time; after is inclusive, before is
exclusive) limit an Apple import to that window. A later unfiltered run
imports the rest. Android msgstore.db imports reject both flags.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "database" && format != "text" {
				return usageErr(cmd, errors.New("--format must be database or text"))
			}
			if format == "text" {
				for _, name := range []string{"key-file", "contacts", "limit", "full", "after", "before", "display-name"} {
					if cmd.Flags().Changed(name) {
						return usageErr(cmd, fmt.Errorf("--%s is not supported with --format text", name))
					}
				}
				textOpts.Path = args[0]
				textOpts.Import.Phone, textOpts.Import.MediaDir = opts.Phone, opts.MediaDir
				textOpts.NoDefaultIdentity, textOpts.NoBuildCache = opts.NoDefaultIdentity, opts.NoBuildCache
				return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.WhatsAppText(ctx, textOpts) })
			}
			for _, name := range []string{"chat-id", "chat-type", "chat-title", "me", "date-order", "timezone"} {
				if cmd.Flags().Changed(name) {
					return usageErr(cmd, fmt.Errorf("--%s requires --format text", name))
				}
			}
			if err := opts.Validate(); err != nil {
				return usageErr(cmd, err)
			}
			opts.Path = args[0]
			if cmd.Flags().Changed("key-file") {
				opts.KeyFile = &keyFile
			}
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.WhatsApp(ctx, opts) })
		},
	}

	command.Flags().StringVar(&opts.Phone, "phone", "", "your phone number in E.164 format (required)")
	command.Flags().StringVar(&opts.MediaDir, "media-dir", "", "Android Media directory or unpacked TXT export media directory (optional)")
	command.Flags().StringVar(&opts.Contacts, "contacts", "", "path to contacts .vcf file for name resolution (optional)")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "limit number of messages (for testing)")
	command.Flags().StringVar(&opts.DisplayName, "display-name", "", "display name for the phone owner")
	command.Flags().BoolVar(&opts.Full, "full", false, "Apple only: compare every message, including chats unchanged since the last import")
	command.Flags().StringVar(&keyFile, "key-file", "", "file containing the 64-digit key for an encrypted msgstore.db.crypt15 backup")
	command.Flags().StringVar(&opts.After, "after", "", "only Apple messages on or after this date (YYYY-MM-DD)")
	command.Flags().StringVar(&opts.Before, "before", "", "only Apple messages before this date (YYYY-MM-DD)")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	command.Flags().BoolVar(&opts.NoBuildCache, "no-build-cache", false, "skip analytics cache refresh after this import")
	command.Flags().StringVar(&format, "format", "database", "input format: database or text")
	command.Flags().StringVar(&textOpts.Import.ChatID, "chat-id", "", "stable caller-chosen chat key (text only)")
	command.Flags().StringVar(&textOpts.Import.ChatType, "chat-type", "", "direct or group (text only)")
	command.Flags().StringVar(&textOpts.Import.ChatTitle, "chat-title", "", "display title (text only)")
	command.Flags().StringVar(&textOpts.Import.Me, "me", "", "your sender display label in the export (text only)")
	command.Flags().StringVar(&textOpts.Import.DateOrder, "date-order", "", "dmy, mdy or ymd (text only)")
	command.Flags().StringVar(&textOpts.Import.Timezone, "timezone", "", "concrete IANA timezone assumption (text only)")
	_ = command.MarkFlagRequired("phone")
	return command
}

// importCmd groups the per-format import commands. configureImportGroup sets
// its help text and argument check.
var importCmd = &cobra.Command{
	Use: "import",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

func init() {
	rootCmd.AddCommand(newImportWhatsAppCmd(forwardImport))
	rootCmd.AddCommand(importCmd)
}
