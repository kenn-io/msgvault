package importcmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/linkedin"
)

// LinkedInOptions selects a LinkedIn ZIP or folder and how to read it.
type LinkedInOptions struct {
	Path   string
	Import linkedin.Options
	JSON   bool
}

// LinkedIn imports a LinkedIn member data export. The caller refreshes
// analytics, so that JSON output stays free of cache progress.
func (a Archive) LinkedIn(ctx context.Context, opts LinkedInOptions) error {
	summary, importErr := linkedin.Import(ctx, a.Store, a.path(opts.Path), opts.Import)
	a.noteInterrupt(ctx, "Re-run to continue.")
	if summary == nil || summary.SourceID == 0 {
		return importErr
	}
	// The importer confirms the owner's identity itself; the identifier is a
	// nickname, not an address, so no default identity is added here.
	if err := errors.Join(importErr, a.Migrate(context.WithoutCancel(ctx))); err != nil {
		return err
	}
	if opts.JSON {
		return clioutput.WriteIndentedJSON(a.Out, summary)
	}
	a.printf("Messages: %d added, %d updated\nDrafts skipped: %d\nConnections: %d\n",
		summary.MessagesAdded, summary.MessagesUpdated, summary.DraftsSkipped, summary.ConnectionsProcessed)
	for _, name := range summary.UnusedCSVs {
		a.printf("Unused CSV: %q\n", name)
	}
	return nil
}
