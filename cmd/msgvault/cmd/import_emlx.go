package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/applemail"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

var (
	importEmlxSourceType         string
	importEmlxNoResume           bool
	importEmlxFullReconcile      bool
	importEmlxCheckpointInterval int
	importEmlxMaxMessageBytes    int64
	importEmlxNoAttachments      bool
	importEmlxAccountsDB         string
	importEmlxAccounts           []string
	importEmlxIdentifier         string
	noDefaultIdentityImportEmlx  bool
	importEmlxNoBuildCache       bool
)

// refuseBlankImportEmlx also checks the legacy <identifier> <mail-dir> form. A
// blank identifier there would import every account.
func refuseBlankImportEmlx(cmd *cobra.Command, args []string) error {
	if len(args) == 2 {
		return refuseBlankSelector("identifier", "account", "identifier")(cmd, args)
	}
	return refuseBlankFlags("account", "identifier")(cmd, args)
}

var importEmlxCmd = &cobra.Command{
	Use:     "import-emlx [mail-dir]",
	PreRunE: refuseBlankImportEmlx,
	Short:   "Import Apple Mail .emlx files into msgvault",
	Long: `Import Apple Mail .emlx files into msgvault.

By default, auto-discovers accounts from Apple Mail's V10 directory layout
by reading ~/Library/Accounts/Accounts4.sqlite to map account GUIDs to
email addresses.

If mail-dir is omitted, defaults to ~/Library/Mail.

Labels are derived from directory names. Messages that appear in
multiple mailboxes are deduplicated and given labels from each.

Examples:
  # Auto-discover accounts from default Apple Mail location
  msgvault import-emlx

  # Auto-discover accounts from explicit mail directory
  msgvault import-emlx ~/Library/Mail

  # Import only specific account(s)
  msgvault import-emlx --account me@gmail.com
  msgvault import-emlx --account me@gmail.com --account work@company.com

  # Manual fallback: import a single directory with explicit identifier
  msgvault import-emlx ~/Library/Mail/V10/SOME-GUID --identifier me@gmail.com
  msgvault import-emlx ~/Mail/INBOX.mbox/ --identifier me@gmail.com

  # Legacy two-arg form (deprecated, still works)
  msgvault import-emlx me@gmail.com ~/Library/Mail/V10/SOME-GUID
  `,
	Args: cobra.MaximumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("max-message-bytes") &&
			(importEmlxMaxMessageBytes <= 0 || importEmlxMaxMessageBytes == math.MaxInt64) {
			return usageErr(cmd, fmt.Errorf("--max-message-bytes must be positive and at most %d bytes",
				int64(math.MaxInt64-1)))
		}
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
		}

		// Use a local copy so we don't mutate the package-global
		// flag variable (which persists across Execute() calls).
		identifier := importEmlxIdentifier

		// Legacy two-arg form: import-emlx <identifier> <mail-dir>
		if len(args) == 2 {
			if identifier != "" {
				return errors.New("cannot use --identifier with two positional arguments")
			}
			identifier = args[0]
			args = args[1:]
		}

		// --identifier requires an explicit mail-dir to avoid
		// accidentally importing the entire ~/Library/Mail tree
		// under one identifier.
		if identifier != "" && len(args) == 0 {
			return errors.New("--identifier requires a positional mail-dir argument")
		}

		// Determine mail directory.
		var mailDir string
		if len(args) > 0 {
			mailDir = args[0]
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("determine home directory: %w", err)
			}
			mailDir = filepath.Join(home, "Library", "Mail")
		}

		// Expand ~ if present.
		if strings.HasPrefix(mailDir, "~/") {
			home, _ := os.UserHomeDir()
			mailDir = filepath.Join(home, mailDir[2:])
		}

		ctx, cancel := context.WithCancel(cmd.Context())
		defer cancel()
		sigChan := make(chan os.Signal, 2)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		done := make(chan struct{})
		defer func() {
			close(done)
			signal.Stop(sigChan)
			for {
				select {
				case <-sigChan:
				default:
					return
				}
			}
		}()
		go func() {
			signals := 0
			for {
				select {
				case <-done:
					return
				case <-sigChan:
					select {
					case <-done:
						return
					default:
					}
					signals++
					if signals == 1 {
						_, _ = fmt.Fprintln(
							cmd.ErrOrStderr(),
							"\nInterrupted. Saving checkpoint...",
						)
						cancel()
						continue
					}
					_, _ = fmt.Fprintln(
						cmd.ErrOrStderr(),
						"Interrupted again. Exiting immediately.",
					)
					os.Exit(130)
				}
			}
		}()

		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(ctx, state)
		if err != nil {
			return err
		}
		defer cleanup()
		dbPath := cfg.DatabaseDSN()

		attachmentsDir := cfg.AttachmentsDir()
		if importEmlxNoAttachments {
			attachmentsDir = ""
		}

		var importErr error
		if identifier != "" {
			// Manual fallback: single import with explicit identifier.
			importErr = importSingleAccount(ctx, cmd, st, mailDir, identifier, attachmentsDir)
		} else {
			// Auto mode: discover accounts from V10 layout + Accounts4.sqlite.
			importErr = importAutoAccounts(ctx, cmd, st, mailDir, attachmentsDir)
		}

		var cacheErr error
		if !importEmlxNoBuildCache {
			cacheErr = rebuildCacheAfterWrite(ctx, dbPath, state)
		}
		if importErr == nil && cacheErr != nil {
			return fmt.Errorf("import completed successfully; %w", cacheErr)
		}
		return errors.Join(importErr, cacheErr)
	},
}

func importSingleAccount(
	ctx context.Context,
	cmd *cobra.Command,
	st *store.Store,
	mailDir, identifier, attachmentsDir string,
) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	summary, err := importer.ImportEmlxDir(
		ctx, st, mailDir, importer.EmlxImportOptions{
			SourceType:         importEmlxSourceType,
			Identifier:         identifier,
			NoResume:           importEmlxNoResume,
			FullReconcile:      importEmlxFullReconcile,
			CheckpointInterval: importEmlxCheckpointInterval,
			MaxMessageBytes:    importEmlxMaxMessageBytes,
			AttachmentsDir:     attachmentsDir,
			RemoteImages:       configuredRemoteImageFetcher(cfg),
			RelayedSenders:     cfg.RelayedSenders,
			Logger:             logger,
		},
	)
	if err != nil {
		return err
	}

	// The import itself succeeded, so a cancel that arrives now must not
	// skip either post-import step: identity confirmation and the migration
	// both run on an uncancelled context.
	postImportCtx := context.WithoutCancel(ctx)

	// Auto-default-identity must run BEFORE the legacy migration
	// retry — see comment in account_identity.go.
	if !summary.HardErrors && !noDefaultIdentityImportEmlx {
		if summary.SourceID != 0 {
			identityops.ConfirmDefaultIdentity(postImportCtx, cmd.OutOrStdout(), st, summary.SourceID, identifier, identifier, "account-identifier", state.logger)
		} else {
			logger.Warn("auto-default-identity: missing source id", "identifier", identifier)
		}
	}

	if summary.SourceID != 0 {
		// Migration error returns before printImportSummary on
		// purpose: this is the minimal in-scope shape for the deferred
		// legacy [identity] migration retry that #304 introduces. The
		// alternative (capture error, print summary, return after)
		// would restructure pre-existing summary-print code that this
		// PR otherwise leaves alone. The migration is idempotent — the
		// next invocation retries and prints the summary then. UX
		// polish tracked separately in
		// private/drafts/2026-05-02-issue-import-migration-error-ux.md.
		if err := runPostSourceCreateMigrationsForInvocation(postImportCtx, st, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
	}

	printImportSummary(ctx, cmd, *summary)
	return importResultError(ctx, *summary)
}

func importAutoAccounts(
	ctx context.Context,
	cmd *cobra.Command,
	st *store.Store,
	mailDir, attachmentsDir string,
) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	accountsDBPath := importEmlxAccountsDB
	if strings.HasPrefix(accountsDBPath, "~/") {
		home, _ := os.UserHomeDir()
		accountsDBPath = filepath.Join(home, accountsDBPath[2:])
	}

	out := cmd.OutOrStdout()

	accounts, err := applemail.DiscoverV10Accounts(ctx, mailDir, accountsDBPath, logger)
	if err != nil {
		return fmt.Errorf("discover accounts: %w", err)
	}

	if len(accounts) == 0 {
		return fmt.Errorf(
			"no V10 accounts found in %s\n\n"+
				"If this is not an Apple Mail V10 directory, use --identifier to specify\n"+
				"the account email manually:\n\n"+
				"  msgvault import-emlx %s --identifier you@gmail.com",
			mailDir, mailDir,
		)
	}

	// Filter by --account flags if set.
	if len(importEmlxAccounts) > 0 {
		filter := make(map[string]bool)
		for _, a := range importEmlxAccounts {
			filter[strings.ToLower(a)] = true
		}

		var filtered []applemail.AccountInfo
		for _, a := range accounts {
			if filter[strings.ToLower(a.Email)] || filter[strings.ToLower(a.Identifier())] {
				filtered = append(filtered, a)
			}
		}

		if len(filtered) == 0 {
			var available []string
			for _, a := range accounts {
				available = append(available, a.Identifier())
			}
			return fmt.Errorf(
				"no matching accounts found for --account filter\n"+
					"Available accounts: %s",
				strings.Join(available, ", "),
			)
		}
		accounts = filtered
	}

	_, _ = fmt.Fprintf(out, "Discovered %d account(s):\n", len(accounts))
	for _, a := range accounts {
		if a.Email != "" {
			_, _ = fmt.Fprintf(out, "  - %s (%s)\n", a.Email, a.Description)
		} else {
			_, _ = fmt.Fprintf(out, "  - %s\n", a.Description)
		}
	}
	_, _ = fmt.Fprintln(out)

	var grandTotal importer.EmlxImportSummary
	var importErrors []error

	for _, account := range accounts {
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(out, "Import interrupted between accounts.")
			break
		}

		identifier := account.Identifier()
		accountDir, err := applemail.V10AccountDir(mailDir, account.GUID)
		if err != nil {
			importErrors = append(importErrors, fmt.Errorf("%s: %w", identifier, err))
			_, _ = fmt.Fprintf(out, "Skipping %s: %v\n", identifier, err)
			continue
		}

		if account.Email != "" {
			_, _ = fmt.Fprintf(out, "Importing %s (%s)...\n", account.Email, account.Description)
		} else {
			_, _ = fmt.Fprintf(out, "Importing %s...\n", account.Description)
		}

		summary, err := importer.ImportEmlxDir(
			ctx, st, accountDir, importer.EmlxImportOptions{
				SourceType:         importEmlxSourceType,
				Identifier:         identifier,
				NoResume:           importEmlxNoResume,
				FullReconcile:      importEmlxFullReconcile,
				CheckpointInterval: importEmlxCheckpointInterval,
				MaxMessageBytes:    importEmlxMaxMessageBytes,
				AttachmentsDir:     attachmentsDir,
				RemoteImages:       configuredRemoteImageFetcher(cfg),
				RelayedSenders:     cfg.RelayedSenders,
				Logger:             logger,
			},
		)
		if err != nil {
			importErrors = append(importErrors, fmt.Errorf("%s: %w", identifier, err))
			continue
		}

		if summary.MailboxesTotal == 0 && !summary.HardErrors {
			_, _ = fmt.Fprintf(out, "Skipping %s: no mailboxes found\n", identifier)
			continue
		}

		// See importSingleAccount: after a successful import, a cancel must
		// skip neither identity confirmation nor the migration.
		postImportCtx := context.WithoutCancel(ctx)

		// Auto-default-identity must run BEFORE the legacy migration
		// retry — see comment in account_identity.go.
		if !summary.HardErrors && !noDefaultIdentityImportEmlx {
			accountDisplay := account.Identifier()
			if account.Email != "" {
				accountDisplay = account.Email
			}
			if summary.SourceID != 0 {
				identityops.ConfirmDefaultIdentity(postImportCtx, cmd.OutOrStdout(), st, summary.SourceID, accountDisplay, identifier, "account-identifier", state.logger)
			} else {
				logger.Warn("auto-default-identity: missing source id", "identifier", identifier)
			}
		}

		if summary.SourceID != 0 {
			// `continue` skips the per-account summary print on
			// purpose — same scope rationale as importSingleAccount
			// above. UX polish tracked in
			// private/drafts/2026-05-02-issue-import-migration-error-ux.md
			// for a follow-up PR.
			if err := runPostSourceCreateMigrationsForInvocation(postImportCtx, st, state); err != nil {
				importErrors = append(importErrors, fmt.Errorf("%s: post-source-create migrations: %w", identifier, err))
				continue
			}
		}

		printImportSummary(ctx, cmd, *summary)
		_, _ = fmt.Fprintln(out)

		// Accumulate totals.
		grandTotal.MailboxesTotal += summary.MailboxesTotal
		grandTotal.MailboxesImported += summary.MailboxesImported
		grandTotal.MessagesProcessed += summary.MessagesProcessed
		grandTotal.MessagesAdded += summary.MessagesAdded
		grandTotal.MessagesUpdated += summary.MessagesUpdated
		grandTotal.MessagesSkipped += summary.MessagesSkipped
		grandTotal.FilesUnchanged += summary.FilesUnchanged
		grandTotal.PartialFiles += summary.PartialFiles
		grandTotal.AttachmentsRestored += summary.AttachmentsRestored
		grandTotal.AttachmentsUnresolved += summary.AttachmentsUnresolved
		grandTotal.Errors += summary.Errors
		if summary.HardErrors {
			grandTotal.HardErrors = true
		}
	}

	if len(accounts) > 1 {
		_, _ = fmt.Fprintln(out, "=== Grand Total ===")
		printImportStats(out, grandTotal)
	}

	if len(importErrors) > 0 {
		for _, e := range importErrors {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Error: %v\n", e)
		}
		return fmt.Errorf("import completed with %d account error(s)", len(importErrors))
	}

	if ctx.Err() != nil {
		return context.Canceled
	}

	if grandTotal.HardErrors {
		return fmt.Errorf("import completed with %d errors", grandTotal.Errors)
	}

	return nil
}

func importResultError(ctx context.Context, summary importer.EmlxImportSummary) error {
	if ctx.Err() != nil {
		return context.Canceled
	}
	if summary.HardErrors {
		return fmt.Errorf("import completed with %d errors", summary.Errors)
	}
	return nil
}

func printImportSummary(ctx context.Context, cmd *cobra.Command, summary importer.EmlxImportSummary) {
	out := cmd.OutOrStdout()

	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(out, "Import interrupted. Run again to resume.")
	} else if summary.Errors > 0 {
		_, _ = fmt.Fprintln(out, "Import complete (with errors).")
	} else {
		_, _ = fmt.Fprintln(out, "Import complete.")
	}

	printImportStats(out, summary)
}

func printImportStats(out io.Writer, summary importer.EmlxImportSummary) {
	_, _ = fmt.Fprintf(out,
		"  Mailboxes:      %d discovered, %d imported\n",
		summary.MailboxesTotal, summary.MailboxesImported,
	)
	_, _ = fmt.Fprintf(out,
		"  Processed:      %d messages\n",
		summary.MessagesProcessed,
	)
	_, _ = fmt.Fprintf(out,
		"  Added:          %d messages\n",
		summary.MessagesAdded,
	)
	_, _ = fmt.Fprintf(out,
		"  Updated:        %d messages\n",
		summary.MessagesUpdated,
	)
	_, _ = fmt.Fprintf(out,
		"  Skipped (dup):  %d messages\n",
		summary.MessagesSkipped,
	)
	if summary.FilesUnchanged > 0 {
		_, _ = fmt.Fprintf(out, "  Unchanged:      %d files (content reads avoided)\n", summary.FilesUnchanged)
	}
	if summary.AttachmentsUnresolved > 0 {
		_, _ = fmt.Fprintf(out, "  Unresolved attachment placeholders (files read this run): %d\n", summary.AttachmentsUnresolved)
	}
	if summary.PartialFiles > 0 {
		_, _ = fmt.Fprintf(out,
			"  Partial files:  %d (%d attachments restored from Apple Mail's Attachments/ directory)\n",
			summary.PartialFiles,
			summary.AttachmentsRestored,
		)
	}
	_, _ = fmt.Fprintf(out,
		"  Errors:         %d\n",
		summary.Errors,
	)
}

func init() {
	rootCmd.AddCommand(importEmlxCmd)

	importEmlxCmd.Flags().StringVar(
		&importEmlxSourceType, "source-type", "apple-mail",
		"Source type to record in the database",
	)
	importEmlxCmd.Flags().BoolVar(
		&importEmlxNoResume, "no-resume", false,
		"Ignore interrupted progress; completed file receipts remain usable (use --full-reconcile to revisit every file)",
	)
	importEmlxCmd.Flags().BoolVar(&importEmlxFullReconcile, "full-reconcile", false,
		"Revisit every file and reconcile archived content, attachments, and search")
	importEmlxCmd.Flags().IntVar(
		&importEmlxCheckpointInterval, "checkpoint-interval", 200,
		"Save progress every N messages",
	)
	importEmlxCmd.Flags().Int64Var(&importEmlxMaxMessageBytes, "max-message-bytes", 0,
		"Maximum EMLX file and merged MIME bytes, including encoding (1..9223372036854775806; default 128 MiB)")
	importEmlxCmd.Flags().BoolVar(
		&importEmlxNoAttachments, "no-attachments", false,
		"Do not store attachments on disk",
	)
	importEmlxCmd.Flags().StringVar(
		&importEmlxAccountsDB, "accounts-db", applemail.DefaultAccountsDBPath(),
		"Path to Apple's Accounts4.sqlite database",
	)
	importEmlxCmd.Flags().StringSliceVar(
		&importEmlxAccounts, "account", nil,
		"Filter to specific account email(s) (repeatable)",
	)
	keepBlankItems(importEmlxCmd.Flags(), "account")
	importEmlxCmd.Flags().StringVar(
		&importEmlxIdentifier, "identifier", "",
		"Explicit email/identifier for single-directory import (manual fallback)",
	)
	importEmlxCmd.Flags().BoolVar(
		&noDefaultIdentityImportEmlx, "no-default-identity", false,
		noDefaultIdentityHelp,
	)
	importEmlxCmd.Flags().BoolVar(
		&importEmlxNoBuildCache, "no-build-cache", false,
		"Skip analytics cache refresh after this import",
	)
}
