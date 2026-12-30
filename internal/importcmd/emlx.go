package importcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/applemail"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
)

// EmlxOptions selects Apple Mail files. An empty MailDir means ~/Library/Mail.
// Without an Identifier, the import finds the accounts itself and Accounts
// narrows them.
type EmlxOptions struct {
	MailOptions

	MailDir           string
	FullReconcile     bool
	MaxMessageBytes   int64
	AccountsDB        string
	Accounts          []string
	NoDefaultIdentity bool
	NoBuildCache      bool
}

// Emlx imports Apple Mail .emlx files.
func (a Archive) Emlx(ctx context.Context, opts EmlxOptions) error {
	if opts.MailDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("determine home directory: %w", err)
		}
		opts.MailDir = filepath.Join(home, "Library", "Mail")
	}
	mailDir := a.path(config.ExpandTilde(opts.MailDir))

	var importErr error
	if opts.Identifier != "" {
		importErr = a.emlxAccount(ctx, mailDir, opts)
	} else {
		importErr = a.emlxAccounts(ctx, mailDir, opts)
	}
	a.noteInterrupt(ctx, "Saving checkpoint...")
	cacheErr := a.refreshUnless(ctx, opts.NoBuildCache)
	if importErr == nil && cacheErr != nil {
		return fmt.Errorf("import completed successfully; %w", cacheErr)
	}
	return errors.Join(importErr, cacheErr)
}

func (a Archive) importEmlxDir(ctx context.Context, dir, identifier string, opts EmlxOptions) (*importer.EmlxImportSummary, error) {
	return importer.ImportEmlxDir(ctx, a.Store, dir, importer.EmlxImportOptions{
		SourceType:         opts.SourceType,
		Identifier:         identifier,
		NoResume:           opts.NoResume,
		FullReconcile:      opts.FullReconcile,
		CheckpointInterval: opts.CheckpointInterval,
		MaxMessageBytes:    opts.MaxMessageBytes,
		AttachmentsDir:     a.attachmentsDirUnless(opts.NoAttachments),
		RemoteImages:       a.RemoteImages,
		RelayedSenders:     a.Config.RelayedSenders,
		Logger:             a.Logger,
	})
}

// finishEmlxSource confirms the account and then runs the migration, which would
// otherwise add legacy identities first and suppress it. The import itself
// succeeded, so a cancel that arrives now must skip neither.
func (a Archive) finishEmlxSource(ctx context.Context, summary *importer.EmlxImportSummary, account, identifier string, opts EmlxOptions) error {
	ctx = context.WithoutCancel(ctx)
	if !summary.HardErrors && !opts.NoDefaultIdentity {
		if summary.SourceID != 0 {
			identityops.ConfirmDefaultIdentity(ctx, a.Out, a.Store, summary.SourceID, account, identifier, "account-identifier", a.Logger)
		} else {
			a.Logger.Warn("auto-default-identity: missing source id", "identifier", identifier)
		}
	}
	if summary.SourceID == 0 {
		return nil
	}
	if err := a.Migrate(ctx); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}

// emlxAccount imports one directory under an explicit identifier.
func (a Archive) emlxAccount(ctx context.Context, mailDir string, opts EmlxOptions) error {
	summary, err := a.importEmlxDir(ctx, mailDir, opts.Identifier, opts)
	if err != nil {
		return err
	}
	if err := a.finishEmlxSource(ctx, summary, opts.Identifier, opts.Identifier, opts); err != nil {
		return err
	}
	a.printEmlxSummary(ctx, *summary)
	return emlxResultError(ctx, *summary)
}

// emlxAccounts imports the accounts of Apple Mail's V10 directory layout.
func (a Archive) emlxAccounts(ctx context.Context, mailDir string, opts EmlxOptions) error {
	accountsDB := a.path(config.ExpandTilde(opts.AccountsDB))
	accounts, err := applemail.DiscoverV10Accounts(ctx, mailDir, accountsDB, a.Logger)
	if err != nil {
		return fmt.Errorf("discover accounts: %w", err)
	}

	if len(accounts) == 0 {
		return fmt.Errorf(
			"no V10 accounts found in %s\n\n"+
				"If this is not an Apple Mail V10 directory, use --identifier to specify\n"+
				"the account email manually:\n\n"+
				"  msgvault import-emlx %s --identifier you@gmail.com",
			opts.MailDir, opts.MailDir,
		)
	}

	// Filter by --account flags if set.
	if len(opts.Accounts) > 0 {
		filter := make(map[string]bool)
		for _, name := range opts.Accounts {
			filter[strings.ToLower(name)] = true
		}

		var filtered []applemail.AccountInfo
		for _, account := range accounts {
			if filter[strings.ToLower(account.Email)] || filter[strings.ToLower(account.Identifier())] {
				filtered = append(filtered, account)
			}
		}

		if len(filtered) == 0 {
			var available []string
			for _, account := range accounts {
				available = append(available, account.Identifier())
			}
			return fmt.Errorf(
				"no matching accounts found for --account filter\n"+
					"Available accounts: %s",
				strings.Join(available, ", "),
			)
		}
		accounts = filtered
	}

	a.printf("Discovered %d account(s):\n", len(accounts))
	for _, account := range accounts {
		if account.Email != "" {
			a.printf("  - %s (%s)\n", account.Email, account.Description)
		} else {
			a.printf("  - %s\n", account.Description)
		}
	}
	a.printf("\n")

	var grandTotal importer.EmlxImportSummary
	var importErrors []error

	for _, account := range accounts {
		if ctx.Err() != nil {
			a.printf("Import interrupted between accounts.\n")
			break
		}

		identifier := account.Identifier()
		accountDir, err := applemail.V10AccountDir(mailDir, account.GUID)
		if err != nil {
			importErrors = append(importErrors, fmt.Errorf("%s: %w", identifier, err))
			a.printf("Skipping %s: %v\n", identifier, err)
			continue
		}

		if account.Email != "" {
			a.printf("Importing %s (%s)...\n", account.Email, account.Description)
		} else {
			a.printf("Importing %s...\n", account.Description)
		}

		summary, err := a.importEmlxDir(ctx, accountDir, identifier, opts)
		if err != nil {
			importErrors = append(importErrors, fmt.Errorf("%s: %w", identifier, err))
			continue
		}
		if summary.MailboxesTotal == 0 && !summary.HardErrors {
			a.printf("Skipping %s: no mailboxes found\n", identifier)
			continue
		}
		if err := a.finishEmlxSource(ctx, summary, cmp.Or(account.Email, identifier), identifier, opts); err != nil {
			importErrors = append(importErrors, fmt.Errorf("%s: %w", identifier, err))
			continue
		}
		a.printEmlxSummary(ctx, *summary)
		a.printf("\n")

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
	}

	if len(accounts) > 1 {
		a.printf("=== Grand Total ===\n")
		a.printEmlxStats(grandTotal)
	}

	if len(importErrors) > 0 {
		for _, e := range importErrors {
			a.warnf("Error: %v\n", e)
		}
		return fmt.Errorf("import completed with %d account %s", len(importErrors), clioutput.Plural(int64(len(importErrors)), "error", "errors"))
	}

	return emlxResultError(ctx, grandTotal)
}

func emlxResultError(ctx context.Context, summary importer.EmlxImportSummary) error {
	if ctx.Err() != nil {
		return context.Canceled
	}
	if summary.Errors > 0 {
		return fmt.Errorf("import completed with %d %s", summary.Errors, clioutput.Plural(summary.Errors, "error", "errors"))
	}
	return nil
}

func (a Archive) printEmlxSummary(ctx context.Context, summary importer.EmlxImportSummary) {
	switch {
	case ctx.Err() != nil:
		a.printf("%s\n", MailInterrupted)
	case summary.Errors > 0:
		a.printf("Import complete (with errors).\n")
	default:
		a.printf("Import complete.\n")
	}
	a.printEmlxStats(summary)
}

func (a Archive) printEmlxStats(summary importer.EmlxImportSummary) {
	a.printf("  Mailboxes:      %d discovered, %d imported\n",
		summary.MailboxesTotal, summary.MailboxesImported,
	)
	a.printf("  Processed:      %d messages\n",
		summary.MessagesProcessed,
	)
	a.printf("  Added:          %d messages\n",
		summary.MessagesAdded,
	)
	a.printf("  Updated:        %d messages\n",
		summary.MessagesUpdated,
	)
	a.printf("  Skipped (dup):  %d messages\n",
		summary.MessagesSkipped,
	)
	if summary.FilesUnchanged > 0 {
		a.printf("  Unchanged:      %d files (content reads avoided)\n", summary.FilesUnchanged)
	}
	if summary.AttachmentsUnresolved > 0 {
		a.printf("  Unresolved attachment placeholders (files read this run): %d\n", summary.AttachmentsUnresolved)
	}
	if summary.PartialFiles > 0 {
		a.printf("  Partial files:  %d (%d attachments restored from Apple Mail's Attachments/ directory)\n",
			summary.PartialFiles,
			summary.AttachmentsRestored,
		)
	}
	a.printf("  Errors:         %d\n",
		summary.Errors,
	)
}
