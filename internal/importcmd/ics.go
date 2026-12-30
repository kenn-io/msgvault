package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/importer"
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
	a.printf("Events: %d updated, %d not updated\n", summary.Changed, summary.Unchanged)
	return a.RefreshCache(ctx)
}
