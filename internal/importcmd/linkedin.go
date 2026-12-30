package importcmd

import (
	"context"

	"go.kenn.io/msgvault/internal/linkedin"
)

// LinkedIn imports a LinkedIn member data export. The caller prints the summary
// and refreshes analytics, so that JSON output stays free of cache progress.
//
// The importer confirms the owner's identity itself; the identifier is a
// nickname, not an address, so no default identity is added here.
func (a Archive) LinkedIn(ctx context.Context, path string, opts linkedin.Options) (*linkedin.Summary, error) {
	summary, err := runImport(ctx, a, func(ctx context.Context) (*linkedin.Summary, error) {
		return linkedin.Import(ctx, a.Store, a.path(path), opts)
	})
	a.noteInterrupt(ctx, "Re-run to continue.")
	return summary, err
}
