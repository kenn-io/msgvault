package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/weechat"
)

// Weechat imports WeeChat IRC logs. It resolves opts.LogDir and sets opts.Logger.
func (a Archive) Weechat(ctx context.Context, opts weechat.ImportOptions) error {
	opts.LogDir = a.path(opts.LogDir)
	opts.Logger = a.Logger
	summary, importErr := weechat.Import(ctx, a.Store, opts)
	a.noteInterrupt(ctx, "Re-run to continue.")
	if summary.Networks == 0 {
		return importErr
	}
	// The importer confirms the owner's nicks itself; a network name is not an
	// address, so no default identity is added here. The import committed:
	// a stop request that lands now must not skip the migration that follows.
	migrationErr := a.Migrate(context.WithoutCancel(ctx))
	cacheErr := a.RefreshCache(ctx)
	a.printf("WeeChat IRC import: %d logs on %d networks\n  Messages: %d added, %d already archived\n  Skipped:  %d joins, parts and notices, %d malformed lines\n",
		summary.Files, summary.Networks, summary.MessagesAdded, summary.MessagesSkipped, summary.EventsSkipped, summary.MalformedLines)
	if summary.MessagesDeferred > 0 {
		a.printf("  Deferred: %d (re-run after logs settle, or pass --settled if WeeChat is not writing them)\n",
			summary.MessagesDeferred)
	}
	return errors.Join(importErr, migrationErr, cacheErr)
}
