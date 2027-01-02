package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/reddit"
)

// RedditOptions selects an extracted Reddit export. Me is needed only when
// statistics.csv has no account name.
type RedditOptions struct {
	Dir, Me           string
	NoDefaultIdentity bool
}

// Reddit imports a Reddit account-data export.
func (a Archive) Reddit(ctx context.Context, opts RedditOptions) error {
	summary, err := runImport(ctx, a, func(ctx context.Context) (*reddit.ImportSummary, error) {
		return reddit.Import(ctx, a.Store, reddit.ImportOptions{RootDir: a.path(opts.Dir), Me: opts.Me})
	})
	a.noteInterrupt(ctx, "Re-run the export directory to finish.")
	for _, f := range summary.Files {
		a.printf("%s: %d rows, %d added, %d already archived (original retained), %d malformed, %d missing IDs; %d unknown dates, %d unknown senders; %d missing media references\n", f.Filename, f.Rows, f.Added, f.Unchanged, f.Malformed, f.MissingIDs, f.UnknownDates, f.UnknownSenders, f.MissingMedia)
	}
	for _, name := range summary.Unsupported {
		a.printf("Unsupported: %s\n", name)
	}
	if len(summary.Files) > 1 {
		a.printf("Total: %d added, %d already archived; %d malformed, %d missing IDs\n", summary.Added, summary.Unchanged, summary.Malformed, summary.MissingIDs)
	}
	if summary.SourceID != 0 {
		err = errors.Join(err, a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity), a.RefreshCache(ctx))
	}
	return err
}
