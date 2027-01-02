package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/textutil"
)

// ICSOptions selects a local calendar export and the stable name it is archived under.
type ICSOptions struct{ Path, Identifier string }

// ICS imports a local calendar export.
func (a Archive) ICS(ctx context.Context, opts ICSOptions) error {
	summary, err := importer.ImportICS(ctx, a.Logger, a.Store, a.path(opts.Path), opts.Identifier)
	a.noteInterrupt(ctx, "Stopping...")
	if err != nil {
		return errors.Join(err, a.RefreshCache(ctx))
	}
	if len(summary.Skipped) == 0 {
		a.printf("Events: %d updated, %d not updated\n", summary.Changed, summary.Unchanged)
	} else {
		a.printf("Events: %d updated, %d not updated, %d skipped\n", summary.Changed, summary.Unchanged, len(summary.Skipped))
		for _, s := range summary.Skipped {
			a.printf("  skipped %s: %s\n", textutil.SanitizeTerminal(s.Label()), textutil.SanitizeTerminal(s.Reason))
		}
	}
	return a.RefreshCache(ctx)
}
