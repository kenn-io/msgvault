package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/xarchive"
)

// XOptions selects an extracted X archive. Me is needed only without account.js.
type XOptions struct {
	Dir, Me           string
	NoDefaultIdentity bool
}

// X imports the direct messages of an X account archive.
func (a Archive) X(ctx context.Context, opts XOptions) error {
	summary, importErr := runImport(ctx, a, func(ctx context.Context) (*xarchive.ImportSummary, error) {
		return xarchive.Import(ctx, a.Store, xarchive.ImportOptions{RootDir: a.path(opts.Dir), Me: opts.Me, AttachmentsDir: a.Config.AttachmentsDir()})
	})
	a.noteInterrupt(ctx, "Re-run to continue.")
	identityErr := a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity)
	var cacheErr error
	if summary.SourceID != 0 {
		cacheErr = a.RefreshCache(ctx)
		a.printf("X DM import: %d direct and %d group conversation entries\n  Messages: %d added, %d duplicates\n  Skipped: %d events, %d invalid records\n  Media: %d stored, %d missing, unsafe or oversized\nRe-run to safely retry unfinished work and missing media.\n", summary.DirectConversations, summary.GroupConversations, summary.MessagesAdded, summary.MessagesSkipped, summary.EventsSkipped, summary.InvalidRecords, summary.AttachmentsStored, summary.AttachmentsMissing)
	}
	return errors.Join(importErr, identityErr, cacheErr)
}
