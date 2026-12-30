package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.kenn.io/msgvault/internal/imazingcsv"
)

// IMazingCSVOptions selects an iMazing Messages export. Relative paths in Import
// resolve like Dir.
type IMazingCSVOptions struct {
	Dir    string
	Import imazingcsv.Options
}

// IMazingCSV imports Messages CSV exports created by iMazing.
func (a Archive) IMazingCSV(ctx context.Context, opts IMazingCSVOptions) error {
	dir := a.path(opts.Dir)
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("inspect iMazing export directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("iMazing export path is not a directory: %s", opts.Dir)
	}
	opts.Import.AttachmentsDir = a.Config.AttachmentsDir()
	opts.Import.ContactsPath = a.path(opts.Import.ContactsPath)
	opts.Import.Logger = a.Logger
	summary, err := imazingcsv.NewImporter(a.Store, opts.Import).ImportPath(ctx, dir)
	if err != nil {
		// Messages commit one by one; committed rows must still reach the
		// analytics cache even though the import as a whole failed.
		return errors.Join(fmt.Errorf("import iMazing CSV: %w", err), a.RefreshCache(ctx))
	}
	// The import committed. A stop request that lands now must not skip the
	// migration that follows.
	if err := a.Migrate(context.WithoutCancel(ctx)); err != nil {
		return errors.Join(fmt.Errorf("post-source-create migrations: %w", err), a.RefreshCache(ctx))
	}
	a.printf("Import complete\n")
	a.printf("  Files:               %d\n", summary.Files)
	a.printf("  Conversations:       %d\n", summary.Conversations)
	a.printf("  Messages:            %d\n", summary.Messages)
	a.printf("  Participants:        %d\n", summary.Participants)
	a.printf("  Attachments stored:  %d\n", summary.AttachmentsStored)
	a.printf("  Attachments missing: %d\n", summary.AttachmentsMissing)
	a.printf("  Attachments skipped: %d\n", summary.AttachmentsSkipped)
	a.printf("  Replies linked:      %d\n", summary.RepliesLinked)
	a.printf("  Replies unresolved:  %d\n", summary.RepliesUnresolved)
	if summary.ContactsTotal > 0 {
		a.printf("  Contacts matched:    %d of %d\n", summary.ContactsMatched, summary.ContactsTotal)
	}
	return a.RefreshCache(ctx)
}
