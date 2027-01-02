package importcmd

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/tiktokexport"
)

// TikTok imports a TikTok data export. The caller prints the summary and
// refreshes analytics, so that JSON output stays free of cache progress. The
// importer confirms the profile identity from the export itself.
func (a Archive) TikTok(ctx context.Context, identifier, path string) (*tiktokexport.Summary, error) {
	summary, err := runImport(ctx, a, func(ctx context.Context) (*tiktokexport.Summary, error) {
		return tiktokexport.Import(ctx, a.Store, identifier, a.path(path))
	})
	a.noteInterrupt(ctx, "Re-run to continue.")
	if err == nil && summary.UnknownSections > 0 {
		_, _ = fmt.Fprintf(a.Err, "Warning: skipped %d unknown export sections or files.\n", summary.UnknownSections)
	}
	return summary, err
}
