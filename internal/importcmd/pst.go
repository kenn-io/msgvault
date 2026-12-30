package importcmd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/kit/fsname"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

// PstOptions selects an Outlook PST file.
type PstOptions struct {
	MailOptions

	Path        string
	SkipFolders []string
}

// Pst imports an Outlook PST archive. The caller refreshes analytics. A canceled
// import that failed in no other way returns only context.Canceled.
func (a Archive) Pst(ctx context.Context, opts PstOptions) (err error) {
	summarized := false
	defer func() { err = a.mailInterrupt(ctx, summarized, err) }()
	shownPath := config.ExpandTilde(fsname.UnquoteWindowsPath(opts.Path))
	pstPath := a.path(shownPath)

	summary, err := importer.ImportPst(ctx, a.Store, pstPath, importer.PstImportOptions{
		SourceType:         opts.SourceType,
		Identifier:         opts.Identifier,
		SkipFolders:        opts.SkipFolders,
		NoResume:           opts.NoResume,
		CheckpointInterval: opts.CheckpointInterval,
		AttachmentsDir:     a.attachmentsDirUnless(opts.NoAttachments),
		RemoteImages:       a.RemoteImages,
		RelayedSenders:     a.Config.RelayedSenders,
		Logger:             a.Logger,
	})
	if err != nil {
		// The summary lists what wasn't imported, which Sources may not have recorded.
		if summary != nil {
			a.printPstSummary(ctx.Err() != nil, shownPath, summary, true)
		}
		return InputNotFoundError(pstPath, err)
	}
	// This runs for interrupted imports too, so a cancel must not stop it
	// before the summary prints.
	migrationErr := a.finishMailSource(ctx, summary.SourceID, opts.MailOptions, false)
	interrupted := ctx.Err() != nil
	a.printPstSummary(interrupted, shownPath, summary, false)
	switch {
	case migrationErr != nil:
		return migrationErr
	case summary.HardErrors:
		return fmt.Errorf("import completed with %d errors", summary.Errors)
	case interrupted:
		summarized = true
		return context.Canceled
	case pstImportHasErrors(summary):
		return errors.New("import completed with errors")
	}
	return nil
}

// finishMailSource confirms the owner of an email source and then runs the
// migration, which would otherwise add legacy identities first and suppress it.
// Both run for partial and interrupted imports, or a later resume would find
// only the legacy identities.
func (a Archive) finishMailSource(ctx context.Context, sourceID int64, opts MailOptions, noDefaultIdentity bool) error {
	if sourceID == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if !noDefaultIdentity && store.SourceTypeUsesEmailIdentity(opts.SourceType) {
		identityops.ConfirmDefaultIdentity(ctx, a.Out, a.Store, sourceID, opts.Identifier, opts.Identifier, "account-identifier", a.Logger)
	}
	if err := a.Migrate(ctx); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}

func pstImportHasErrors(summary *importer.PstImportSummary) bool {
	return summary.Errors > 0 || summary.HardErrors || len(summary.NotImported) > 0
}

func (a Archive) printPstSummary(interrupted bool, pstPath string, summary *importer.PstImportSummary, failed bool) {
	withErrors := pstImportHasErrors(summary)
	switch {
	case failed:
		a.printf("Import failed.\n")
	case interrupted:
		a.printf("%s\n", MailInterrupted)
	case withErrors:
		a.printf("Import complete (with errors).\n")
	default:
		a.printf("Import complete.\n")
	}
	a.printImportResult(pstPath, summary.MessagesAdded, withErrors)

	if summary.WasResumed {
		a.printf("  Resumed from checkpoint.\n")
	}
	a.printf("  File:           %s\n", pstPath)
	a.printf("  Folders:        %d / %d\n", summary.FoldersImported, summary.FoldersTotal)
	a.printf("  Processed:      %d messages\n", summary.MessagesProcessed)
	a.printf("  Added:          %d messages\n", summary.MessagesAdded)
	a.printf("  Updated:        %d messages\n", summary.MessagesUpdated)
	a.printf("  Skipped:        %d messages\n", summary.MessagesSkipped)
	a.printf("  Errors:         %d\n", summary.Errors)
	if len(summary.NotImported) > 0 {
		a.printf("  Not imported:\n")
		for _, line := range summary.NotImported {
			a.printf("    %s\n", line)
		}
		// A resumed or partial run never clears these, so say how to retry them,
		// with the settings their missing content needs.
		if !interrupted {
			a.printf("  To retry these, fix the cause and import the PST again with --no-resume and no --skip-folder.\n")
			if summary.NeedsAttachments || summary.NeedsImages {
				a.printf("  Leave out --no-attachments so missing attachments and images are saved.\n")
			}
			if summary.NeedsImages {
				a.printf("  Turn on [sync] archive_remote_images so missing remote images are saved.\n")
			}
		}
	}
	a.printf("  Duration:       %s\n", summary.Duration.Round(1e9))
}
