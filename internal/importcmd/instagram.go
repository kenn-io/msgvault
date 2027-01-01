package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/fbmessenger"
)

// InstagramOptions selects an extracted Meta export and its account.
type InstagramOptions struct {
	Dir, Account, SelfName string
	Limit                  int
	NoDefaultIdentity      bool
}

// Instagram imports the messages of a Meta JSON account download.
func (a Archive) Instagram(ctx context.Context, opts InstagramOptions) error {
	summary, importErr := runImport(ctx, a, func(ctx context.Context) (*fbmessenger.InstagramImportSummary, error) {
		return fbmessenger.ImportInstagram(ctx, a.Store, fbmessenger.InstagramImportOptions{
			RootDir:           a.path(opts.Dir),
			Account:           opts.Account,
			SelfName:          opts.SelfName,
			Limit:             opts.Limit,
			AttachmentsDir:    a.Config.AttachmentsDir(),
			Logger:            a.Logger,
			NoDefaultIdentity: opts.NoDefaultIdentity,
		})
	})
	a.noteInterrupt(ctx, "Re-run the export to continue.")
	var err error
	if summary.SourceID != 0 {
		err = a.RefreshCache(ctx)
	}

	a.printf("Instagram: %d threads processed (%d skipped); %d records supported, %d skipped; %d new messages; %d sent records.\n",
		summary.ThreadsProcessed, summary.ThreadsSkipped, summary.MessagesProcessed-summary.RecordsUnsupported, summary.RecordsUnsupported, summary.MessagesAdded, summary.FromMeCount)
	unsupportedFiles := max(summary.FilesSkipped-int64(len(summary.FailedFiles)), 0)
	a.printf("Media: %d stored, %d missing, %d rejected. Unsupported files skipped: %d. Failed message files: %d.\n",
		summary.AttachmentsStored, summary.MediaMissing, summary.MediaRejected, unsupportedFiles, len(summary.FailedFiles))
	for _, failed := range summary.FailedFiles {
		a.printf("  failed %s: %v\n", failed.Path, failed.Err)
	}
	if summary.LimitReached {
		a.printf("Import paused at --limit. Re-run to add more messages.\n")
	}
	if summary.Incomplete {
		a.printf("Incomplete coverage: some content could not be imported.\n")
	}
	return errors.Join(importErr, err)
}
