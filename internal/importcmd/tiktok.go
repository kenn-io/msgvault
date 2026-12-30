package importcmd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/tiktokexport"
)

// TikTokOptions selects a TikTok ZIP or folder and the account name it is archived under.
type TikTokOptions struct {
	Identifier, Path string
	JSON             bool
}

// TikTok imports a TikTok data export. The caller refreshes analytics, so that
// JSON output stays free of cache progress.
func (a Archive) TikTok(ctx context.Context, opts TikTokOptions) error {
	summary, importErr := tiktokexport.Import(ctx, a.Store, opts.Identifier, a.path(opts.Path))
	a.noteInterrupt(ctx, "Re-run to continue.")
	if summary == nil || summary.SourceID == 0 {
		return importErr
	}
	// The importer confirms the profile identity from the export itself.
	if err := errors.Join(importErr, a.Migrate(context.WithoutCancel(ctx))); err != nil {
		return err
	}
	if summary.UnknownSections > 0 {
		_, _ = fmt.Fprintf(a.Err, "Warning: skipped %d unknown export sections or files.\n", summary.UnknownSections)
	}
	if opts.JSON {
		return clioutput.WriteIndentedJSON(a.Out, summary)
	}
	a.printf("Messages: %d added, %d processed\nConversations: %d\nFrom you: %d\n",
		summary.MessagesAdded, summary.MessagesProcessed, summary.Conversations, summary.FromMe)
	return nil
}
