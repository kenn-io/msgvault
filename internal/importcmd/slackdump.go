package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/textutil"
)

// SlackdumpOptions selects a Slackdump export directory or ZIP. A zero Limit
// imports everything, and a zero MaxMediaMB uses the configured limit.
type SlackdumpOptions struct {
	Path, Me          string
	Limit             int
	MaxMediaMB        int64
	NoDefaultIdentity bool
}

// Slackdump imports a Slackdump export.
func (a Archive) Slackdump(ctx context.Context, opts SlackdumpOptions) error {
	path := a.path(opts.Path)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("source path not found: %w", err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("source path is neither a directory nor a ZIP file: %s", opts.Path)
	}

	a.printf("Importing Slackdump export from %s\n", opts.Path)
	a.printf("Me: %s\n\n", opts.Me)
	summary, importErr := slack.ImportSlackdump(ctx, a.Store, path, slack.SlackdumpImportOptions{
		Me:             opts.Me,
		Limit:          opts.Limit,
		AttachmentsDir: a.Config.AttachmentsDir(),
		MediaPolicyForTeam: func(teamID string) attachmentpolicy.Policy {
			return slackdumpMediaPolicy(teamID, opts.MaxMediaMB, a.Config)
		},
		Progress: func(line string) { a.printf("  %s\n", textutil.SanitizeTerminal(line)) },
	})
	a.noteInterrupt(ctx, "Stopping Slackdump import...")
	var postImportErr error
	if summary != nil {
		postImportErr = a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity)
	}
	// Default identity selection may have just confirmed a self participant.
	// Settle the policy before publishing the refreshed archive cache when
	// that, or anything else, left it due.
	postImportErr = errors.Join(postImportErr, a.SettlePolicy(context.WithoutCancel(ctx)))
	if importErr != nil {
		if ctx.Err() != nil {
			a.printf("\nImport interrupted. Re-run the command to import the export again.\n")
		}
		return errors.Join(fmt.Errorf("import Slackdump: %w", importErr), postImportErr, a.RefreshCache(ctx))
	}
	if postImportErr != nil {
		return errors.Join(postImportErr, a.RefreshCache(ctx))
	}

	a.printf("\nImport complete!\n")
	a.printf("  Duration:      %s\n", summary.Duration.Round(time.Millisecond))
	a.printf("  Conversations: %d\n", summary.ConversationsProcessed)
	a.printf("  Messages:      %d processed, %d added, %d updated\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesUpdated)
	a.printf("  Attachments:   %d stored, %d missing, %d skipped\n",
		summary.AttachmentsDownloaded, summary.AttachmentsMissing, summary.AttachmentsSkipped)
	for _, title := range summary.ConversationsWithoutFolder {
		a.printf("  No folder:     %s (empty, or missing from the export)\n", textutil.SanitizeTerminal(title))
	}
	if summary.Errors > 0 {
		a.printf("  Errors:        %d\n", summary.Errors)
	}
	return a.RefreshCache(ctx)
}

func slackdumpMediaPolicy(teamID string, overrideMB int64, cfg *config.Config) attachmentpolicy.Policy {
	policy := cfg.Slack.MediaPolicy(teamID)
	if overrideMB > 0 {
		policy.MaxBytes = overrideMB << 20
	}
	return policy
}
