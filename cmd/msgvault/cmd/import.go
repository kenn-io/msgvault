package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/whatsapp"
)

var (
	importPhone                     string
	importMediaDir                  string
	importContacts                  string
	importLimit                     int
	importDisplayName               string
	importFull                      bool
	importWhatsAppAfter             string
	importWhatsAppBefore            string
	noDefaultIdentityImportWhatsApp bool
)

var importWhatsappCmd = newImportWhatsAppCmd()

func newImportWhatsAppCmd() *cobra.Command {
	var format string
	var textOpts whatsapp.TextOptions
	command := &cobra.Command{
		Use:     "import-whatsapp <file>",
		PreRunE: refuseBlankFlags("after", "before"),
		Short:   "Import WhatsApp messages from a database or per-chat text export",
		Long: `Import messages from an Android msgstore.db or an Apple
ChatStorage.sqlite database. Apple imports include text and URL messages
from direct and group chats and link replies to quoted messages in the archive.
Reading the native macOS WhatsApp store may require Full Disk Access in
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
				textOpts.Phone = importPhone
				textOpts.MediaDir = importMediaDir
				return runWhatsAppTextImport(cmd, args, textOpts)
			}
			for _, name := range []string{"chat-id", "chat-type", "chat-title", "me", "date-order", "timezone"} {
				if cmd.Flags().Changed(name) {
					return usageErr(cmd, fmt.Errorf("--%s requires --format text", name))
				}
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			return runWhatsAppImport(cmd, args[0])
		},
	}

	command.Flags().StringVar(&importPhone, "phone", "", "your phone number in E.164 format (required)")
	command.Flags().StringVar(&importMediaDir, "media-dir", "", "Android Media directory or unpacked TXT export media directory (optional)")
	command.Flags().StringVar(&importContacts, "contacts", "", "path to contacts .vcf file for name resolution (optional)")
	command.Flags().IntVar(&importLimit, "limit", 0, "limit number of messages (for testing)")
	command.Flags().StringVar(&importDisplayName, "display-name", "", "display name for the phone owner")
	command.Flags().BoolVar(&importFull, "full", false, "Apple only: compare every message, including chats unchanged since the last import")
	command.Flags().String("key-file", "", "file containing the 64-digit key for an encrypted msgstore.db.crypt15 backup")
	command.Flags().StringVar(&importWhatsAppAfter, "after", "", "only Apple messages on or after this date (YYYY-MM-DD)")
	command.Flags().StringVar(&importWhatsAppBefore, "before", "", "only Apple messages before this date (YYYY-MM-DD)")
	command.Flags().BoolVar(&noDefaultIdentityImportWhatsApp, "no-default-identity", false, noDefaultIdentityHelp)
	command.Flags().Bool("no-build-cache", false, "skip analytics cache refresh after this import")
	command.Flags().StringVar(&format, "format", "database", "input format: database or text")
	command.Flags().StringVar(&textOpts.ChatID, "chat-id", "", "stable caller-chosen chat key (text only)")
	command.Flags().StringVar(&textOpts.ChatType, "chat-type", "", "direct or group (text only)")
	command.Flags().StringVar(&textOpts.ChatTitle, "chat-title", "", "display title (text only)")
	command.Flags().StringVar(&textOpts.Me, "me", "", "your sender display label in the export (text only)")
	command.Flags().StringVar(&textOpts.DateOrder, "date-order", "", "dmy, mdy or ymd (text only)")
	command.Flags().StringVar(&textOpts.Timezone, "timezone", "", "concrete IANA timezone assumption (text only)")
	_ = command.MarkFlagRequired("phone")
	return command
}

func importNoBuildCacheFlag(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Flags().Lookup("no-build-cache") == nil {
		return false
	}
	skip, err := cmd.Flags().GetBool("no-build-cache")
	return err == nil && skip
}

func runWhatsAppImport(cmd *cobra.Command, sourcePath string) error {
	noBuildCache := importNoBuildCacheFlag(cmd)
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	// Validate source file exists.
	if _, err := os.Stat(sourcePath); err != nil {
		return fmt.Errorf("source file not found: %w", err)
	}

	// Validate phone number.
	if importPhone == "" {
		return usageErr(cmd, errors.New("--phone is required for WhatsApp import (E.164 format, e.g., +447700900000)"))
	}
	if !strings.HasPrefix(importPhone, "+") {
		return usageErr(cmd, fmt.Errorf("phone number must be in E.164 format (starting with +), got %q", importPhone))
	}

	after, before, err := parseWhatsAppDateWindow(importWhatsAppAfter, importWhatsAppBefore)
	if err != nil {
		return usageErr(cmd, err)
	}

	// Validate media dir if provided.
	if importMediaDir != "" {
		if info, err := os.Stat(importMediaDir); err != nil || !info.IsDir() {
			return fmt.Errorf("media directory not found or not a directory: %s", importMediaDir)
		}
	}

	inputPath := sourcePath
	if cmd.Flags().Changed("key-file") {
		keyFile, err := cmd.Flags().GetString("key-file")
		if err != nil {
			return err //nolint:wrapcheck // pflag already identifies the flag and the error.
		}
		file, err := os.Open(keyFile)
		var key string
		if err == nil {
			key, err = providercredentials.ReadSecret(file)
			_ = file.Close()
		}
		if err != nil {
			// Leave the path out: it may be the key itself, passed by mistake.
			if pathErr, ok := errors.AsType[*os.PathError](err); ok {
				err = pathErr.Err
			}
			return fmt.Errorf("cannot read the key file: %w; set --key-file to the path of a text file that contains the 64-digit key", err)
		}
		dir, err := config.MkTempDir("msgvault-whatsapp-", cfg.Data.DataDir)
		if err != nil {
			return fmt.Errorf("cannot make a temporary directory for the decrypted backup: %w; check its free space and permissions, then try again", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		inputPath = filepath.Join(dir, "msgstore.db")
		if err := whatsapp.DecryptCrypt15(cmd.Context(), sourcePath, key, inputPath); err != nil {
			return err
		}
	}

	s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	dbPath := cfg.DatabaseDSN()

	// Set up context with cancellation.
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	// Handle Ctrl+C gracefully.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\nInterrupted. Saving progress...")
		cancel()
	}()

	// Build import options.
	opts := whatsapp.DefaultOptions()
	opts.Phone = importPhone
	opts.DisplayName = importDisplayName
	opts.MediaDir = importMediaDir
	opts.AttachmentsDir = cfg.AttachmentsDir()
	opts.Limit = importLimit
	opts.Full = importFull
	opts.After = after
	opts.Before = before

	// Create importer with CLI progress.
	progress := &ImportCLIProgress{}
	importer := whatsapp.NewImporter(s, progress)

	fmt.Printf("Importing WhatsApp messages from %s\n", sourcePath)
	fmt.Printf("Phone: %s\n", importPhone)
	if importMediaDir != "" {
		fmt.Printf("Media: %s\n", importMediaDir)
	}
	if importLimit > 0 {
		fmt.Printf("Limit: %d messages\n", importLimit)
	}
	if importWhatsAppAfter != "" {
		fmt.Printf("After: %s\n", importWhatsAppAfter)
	}
	if importWhatsAppBefore != "" {
		fmt.Printf("Before: %s\n", importWhatsAppBefore)
	}
	fmt.Println()

	summary, err := importer.Import(ctx, inputPath, opts)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Println("\nImport interrupted. Run again to continue.")
			if noBuildCache {
				return nil
			}
			return rebuildCacheAfterWrite(ctx, dbPath, state)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	// The import committed. A stop request that lands now must not skip
	// recording the owner or the migration that follows.
	post := context.WithoutCancel(ctx)
	// Auto-default-identity must run BEFORE the legacy migration
	// retry — see comment in account_identity.go.
	if !noDefaultIdentityImportWhatsApp && summary.SourceID != 0 {
		identityops.ConfirmDefaultIdentity(post, cmd.OutOrStdout(), s, summary.SourceID, importPhone, importPhone, "phone-e164", state.logger)
	}

	if summary.SourceID != 0 {
		if err := runPostSourceCreateMigrationsForInvocation(post, s, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
	}

	// Import contacts if provided.
	if importContacts != "" {
		fmt.Printf("\nImporting contacts from %s...\n", importContacts)
		matched, total, err := whatsapp.ImportContacts(ctx, s, importContacts)
		if err != nil {
			return fmt.Errorf("contact import: %w", err)
		}
		fmt.Printf("  Contacts: %d in file, %d phone numbers matched to participants\n", total, matched)
	}

	// Print summary.
	fmt.Println()
	fmt.Println("Import complete!")
	fmt.Printf("  Duration:       %s\n", summary.Duration.Round(time.Second))
	fmt.Printf("  Chats:          %d\n", summary.ChatsProcessed)
	fmt.Printf("  Messages:       %d processed, %d added, %d updated, %d skipped\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	fmt.Printf("  Participants:   %d\n", summary.Participants)
	fmt.Printf("  Reactions:      %d\n", summary.ReactionsAdded)
	fmt.Printf("  Attachments:    %d found", summary.AttachmentsFound)
	if summary.MediaCopied > 0 {
		fmt.Printf(", %d copied", summary.MediaCopied)
	}
	if summary.MediaMissing > 0 {
		fmt.Printf(", %d missing", summary.MediaMissing)
	}
	if summary.MediaOversized > 0 {
		fmt.Printf(", %d skipped (over %d MiB)", summary.MediaOversized, opts.MaxMediaFileSize>>20)
	}
	fmt.Println()
	if summary.Errors > 0 {
		fmt.Printf("  Errors:         %d\n", summary.Errors)
	}

	if summary.MessagesAdded > 0 {
		rate := float64(summary.MessagesAdded) / summary.Duration.Seconds()
		fmt.Printf("  Rate:           %.0f messages/sec\n", rate)
	}

	if noBuildCache {
		return nil
	}
	return rebuildCacheAfterWrite(ctx, dbPath, state)
}

// parseWhatsAppDateWindow resolves each date flag to the start of its local day.
func parseWhatsAppDateWindow(afterFlag, beforeFlag string) (after, before time.Time, err error) {
	if afterFlag != "" {
		after, err = parseChatImportDate(afterFlag)
		if err != nil {
			return after, before, fmt.Errorf("invalid --after date: %w", err)
		}
	}
	if beforeFlag != "" {
		before, err = parseChatImportDate(beforeFlag)
		if err != nil {
			return after, before, fmt.Errorf("invalid --before date: %w", err)
		}
	}
	if !after.IsZero() && !before.IsZero() && !after.Before(before) {
		return after, before, fmt.Errorf("--after %s must be earlier than --before %s", afterFlag, beforeFlag)
	}
	return after, before, nil
}

// ImportCLIProgress implements whatsapp.ImportProgress for terminal output.
type ImportCLIProgress struct {
	startTime   time.Time
	lastPrint   time.Time
	currentChat string
}

func (p *ImportCLIProgress) OnStart() {
	p.startTime = time.Now()
	p.lastPrint = time.Now()
}

func (p *ImportCLIProgress) OnChatStart(chatJID, chatTitle string, messageCount int) {
	p.currentChat = chatTitle
	// Don't print every chat start — too noisy for 13k+ chats.
}

func (p *ImportCLIProgress) OnProgress(processed, added, skipped int64) {
	// Throttle output to every 2 seconds.
	if time.Since(p.lastPrint) < 2*time.Second {
		return
	}
	p.lastPrint = time.Now()

	elapsed := time.Since(p.startTime)
	rate := 0.0
	if elapsed.Seconds() >= 1 {
		rate = float64(added) / elapsed.Seconds()
	}

	elapsedStr := cliprogress.FormatDuration(elapsed, cliprogress.DurationSpaced)

	chatStr := ""
	if p.currentChat != "" {
		// Truncate long chat names and sanitize to prevent terminal injection.
		name := textutil.SanitizeTerminal(p.currentChat)
		if len(name) > 30 {
			name = textcut.PrefixBytes(name, 27) + "..."
		}
		chatStr = " | Chat: " + name
	}

	fmt.Printf("\r  Processed: %d | Added: %d | Skipped: %d | Rate: %.0f/s | Elapsed: %s%s    ",
		processed, added, skipped, rate, elapsedStr, chatStr)
}

func (p *ImportCLIProgress) OnChatComplete(chatJID string, messagesAdded int64) {
	// Quiet — progress line shows the aggregate.
}

func (p *ImportCLIProgress) OnComplete(summary *whatsapp.ImportSummary) {
	fmt.Println() // Clear the progress line.
}

func (p *ImportCLIProgress) OnError(err error) {
	fmt.Printf("\nWarning: %s\n", textutil.SanitizeTerminal(err.Error()))
}

// Deprecated: "import --type whatsapp" forwards to "import-whatsapp".
// Remove after one release cycle.
var importType string

var importCmd = &cobra.Command{
	Use:        "import [path]",
	Short:      "Import messages (deprecated: use import-whatsapp)",
	Deprecated: "use import-whatsapp instead",
	Hidden:     true,
	Args:       cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
		}
		if strings.ToLower(importType) != "whatsapp" {
			return fmt.Errorf(
				"unsupported import type %q; use import-whatsapp",
				importType,
			)
		}
		fmt.Fprintln(os.Stderr,
			"Warning: 'import --type whatsapp' is deprecated."+
				" Use 'import-whatsapp' instead.")
		return runWhatsAppImport(cmd, args[0])
	},
}

func init() {
	// import-whatsapp (canonical)
	rootCmd.AddCommand(importWhatsappCmd)

	// Deprecated "import --type whatsapp" alias
	importCmd.Flags().StringVar(&importType, "type", "", "import source type")
	importCmd.Flags().StringVar(&importPhone, "phone", "", "your phone number in E.164 format")
	importCmd.Flags().StringVar(&importMediaDir, "media-dir", "", "path to decrypted Media folder")
	importCmd.Flags().StringVar(&importContacts, "contacts", "", "path to contacts .vcf file")
	importCmd.Flags().IntVar(&importLimit, "limit", 0, "limit number of messages")
	importCmd.Flags().StringVar(&importDisplayName, "display-name", "", "display name for the phone owner")
	rootCmd.AddCommand(importCmd)
}
