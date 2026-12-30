package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/fsname"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/importer/mboxzip"
)

// MailOptions are the settings that every mail import shares.
type MailOptions struct {
	Identifier, SourceType string
	NoResume               bool
	CheckpointInterval     int
	NoAttachments          bool
}

// MboxOptions selects an MBOX file or a ZIP of them.
type MboxOptions struct {
	MailOptions

	Path              string
	Labels            []string
	NoDefaultIdentity bool
}

// Mbox imports an MBOX export. A canceled import that failed in no other way
// returns only context.Canceled.
func (a Archive) Mbox(ctx context.Context, opts MboxOptions) (err error) {
	summarized := false
	defer func() { err = a.mailInterrupt(ctx, summarized, err) }()
	shownPath := config.ExpandTilde(fsname.UnquoteWindowsPath(opts.Path))
	exportPath := a.path(shownPath)

	mboxFiles, err := mboxzip.ResolveMboxExport(ctx, exportPath, a.Config.Data.DataDir, a.Logger)
	if err != nil {
		return InputNotFoundError(exportPath, err)
	}
	// Sources names a ZIP's failures by the member's path inside it.
	var members map[string]string
	if strings.EqualFold(filepath.Ext(exportPath), ".zip") {
		if members, err = mboxzip.MboxMembers(exportPath); err != nil {
			return err
		}
	}

	var (
		totalProcessed     int64
		totalAdded         int64
		totalUpdated       int64
		totalSkipped       int64
		totalDeleted       int64
		totalLabelsUpdated int64
		totalErrors        int64
		totalBytes         int64
		hadHardErrors      bool
		sourceID           int64
	)
	type processedFile struct {
		Path    string
		Partial bool
	}
	processedFiles := make([]processedFile, 0, len(mboxFiles))

	for i, mboxPath := range mboxFiles {
		summary, err := importer.ImportMbox(ctx, a.Store, mboxPath, importer.MboxImportOptions{
			Export:             exportPath,
			Member:             members[filepath.Base(mboxPath)],
			SourceType:         opts.SourceType,
			Identifier:         opts.Identifier,
			Labels:             opts.Labels,
			NoResume:           opts.NoResume,
			MoreFiles:          i+1 < len(mboxFiles),
			CheckpointInterval: opts.CheckpointInterval,
			AttachmentsDir:     a.attachmentsDirUnless(opts.NoAttachments),
			RemoteImages:       a.RemoteImages,
			RelayedSenders:     a.Config.RelayedSenders,
			Logger:             a.Logger,
		})
		if err != nil {
			return err
		}

		totalProcessed += summary.MessagesProcessed
		totalAdded += summary.MessagesAdded
		totalUpdated += summary.MessagesUpdated
		totalSkipped += summary.MessagesSkipped
		totalDeleted += summary.MessagesDeleted
		totalLabelsUpdated += summary.LabelsUpdated
		totalErrors += summary.Errors
		totalBytes += summary.BytesProcessed
		if sourceID == 0 && summary.SourceID != 0 {
			sourceID = summary.SourceID
		}
		if summary.HardErrors {
			hadHardErrors = true
		}

		var partial bool
		if fi, err := os.Stat(mboxPath); err == nil && summary.FinalOffset < fi.Size() {
			partial = true
		}
		if mboxPath == exportPath {
			mboxPath = shownPath
		}
		processedFiles = append(processedFiles, processedFile{Path: mboxPath, Partial: partial})

		if ctx.Err() != nil {
			break
		}

		// A later completed run would hide this file's failed checkpoint.
		if summary.HardErrors {
			break
		}
	}

	// An interrupted import has already created the source and committed
	// messages, so both post-import steps run on an uncancelled context.
	postImportCtx := context.WithoutCancel(ctx)

	// The owner must be confirmed before the migration, which would otherwise
	// add legacy identities first and suppress it. That applies to interrupted
	// imports too, because the migration below also runs for them.
	// A Google Groups identifier names a shared archive, not its owner.
	if !hadHardErrors && !opts.NoDefaultIdentity && opts.SourceType != "google-groups" {
		if sourceID != 0 {
			identityops.ConfirmDefaultIdentity(postImportCtx, a.Out, a.Store, sourceID, opts.Identifier, opts.Identifier, "account-identifier", a.Logger)
		}
	}

	// The deferred legacy identity migration needs a source, which this import
	// may have just created. It does nothing once it has run.
	if sourceID != 0 {
		if err := a.Migrate(postImportCtx); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
	}

	interrupted := ctx.Err() != nil
	if interrupted {
		a.printf("%s\n", MailInterrupted)
	} else if totalErrors > 0 {
		a.printf("Import complete (with errors).\n")
	} else {
		a.printf("Import complete.\n")
	}
	a.printImportResult(exportPath, totalAdded, totalErrors > 0)
	for _, p := range processedFiles {
		if p.Partial {
			a.printf("  Imported (partial): %s\n", p.Path)
		} else {
			a.printf("  Imported:           %s\n", p.Path)
		}
	}
	a.printf("  Processed:      %d messages\n", totalProcessed)
	a.printf("  Added:          %d messages\n", totalAdded)
	a.printf("  Updated:        %d messages\n", totalUpdated)
	a.printf("  Skipped:        %d messages\n", totalSkipped)
	if totalDeleted > 0 {
		a.printf("  Deleted or moved in Thunderbird: %d messages (not imported)\n", totalDeleted)
	}
	a.printf("  Labels updated: %d messages\n", totalLabelsUpdated)
	a.printf("  Errors:         %d\n", totalErrors)
	a.printf("  Bytes:          %s\n", export.FormatBytesLong(totalBytes))

	cacheErr := a.RefreshCache(ctx)
	if hadHardErrors || totalErrors > 0 && !interrupted {
		return errors.Join(fmt.Errorf("import completed with %d %s", totalErrors, clioutput.Plural(totalErrors, "error", "errors")), cacheErr)
	}
	if cacheErr == nil && interrupted {
		summarized = true
		return context.Canceled
	}
	return cacheErr
}
