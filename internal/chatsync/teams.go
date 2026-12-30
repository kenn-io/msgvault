package chatsync

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/teams"
)

// TeamsOptions selects a Teams account and how much of it to sync.
type TeamsOptions struct {
	Email      string
	NoChannels bool
	Limit      int
	Full       bool
}

// SyncTeams syncs one account and reports the result.
func (r Runner) SyncTeams(ctx context.Context, options TeamsOptions) error {
	client, err := r.teamsClient(ctx, options.Email)
	if err != nil {
		return fmt.Errorf("load Teams token: %w (run 'add-teams' first)", err)
	}
	r.printf("Syncing Microsoft Teams for %s\n\n", options.Email)
	sum, err := r.importTeams(ctx, client, options)
	if ctx.Err() != nil {
		r.printf("\nInterrupted — re-run sync-teams to resume.\n")
		return interrupted(ctx)
	}
	if err != nil {
		return fmt.Errorf("teams sync failed: %w", err)
	}
	r.printf("\nTeams sync complete!\n")
	r.printf("  Duration:        %s\n", sum.Duration.Round(time.Second))
	r.printf("  Chats:           %d\n", sum.ChatsProcessed)
	r.printf("  Channels:        %d\n", sum.ChannelsProcessed)
	r.printf("  Messages added:  %d\n", sum.MessagesAdded)
	r.printf("  Reactions:       %d\n", sum.ReactionsAdded)
	r.printf("  Attachments:     %d\n", sum.AttachmentsFound)
	r.printf("  Inline images:   %d\n", sum.InlineImagesCopied)
	r.printf("  Inline skipped by policy: %d\n", sum.InlineImagesSkipped)
	if sum.Errors > 0 {
		r.printf("  Errors:          %d\n", sum.Errors)
	}
	return nil
}

// SyncScheduledTeams runs an incremental sync of one account.
func (r Runner) SyncScheduledTeams(ctx context.Context, email string) error {
	client, err := r.teamsClient(ctx, email)
	if err != nil {
		return err
	}
	_, err = r.importTeams(ctx, client, TeamsOptions{Email: email})
	return err
}

// BackfillTeamsMedia fetches missing inline images for archived messages.
func (r Runner) BackfillTeamsMedia(ctx context.Context, email string, onlyIncomplete bool) error {
	client, err := r.teamsClient(ctx, email)
	if err != nil {
		return fmt.Errorf("load Teams token: %w (run 'add-teams' first)", err)
	}
	r.printf("Backfilling Teams inline media for %s\n\n", email)
	opts := r.teamsImportOptions(TeamsOptions{Email: email})
	opts.OnlyIncomplete = onlyIncomplete
	sum, err := teams.NewImporter(r.Store, client).BackfillInlineMedia(ctx, opts)
	if ctx.Err() != nil {
		r.printf("\nInterrupted — re-run backfill-teams-media to resume (idempotent).\n")
		return errors.Join(interrupted(ctx), r.RefreshCache(ctx))
	}
	if err != nil {
		return fmt.Errorf("teams inline-media backfill failed: %w", err)
	}
	r.printf("\nTeams inline-media backfill complete!\n")
	r.printf("  Duration:             %s\n", sum.Duration.Round(time.Second))
	r.printf("  Messages processed:   %d\n", sum.MessagesProcessed)
	r.printf("  Inline images copied: %d\n", sum.InlineImagesCopied)
	r.printf("  Skipped by policy:    %d\n", sum.InlineImagesSkipped)
	r.printf("  Errors:               %d\n", sum.Errors)
	return r.RefreshCache(ctx)
}

func (r Runner) importTeams(ctx context.Context, client *teams.Client, options TeamsOptions) (*teams.ImportSummary, error) {
	return teams.NewImporter(r.Store, client).WithLocation(r.Config.DayLocation()).Import(ctx, r.teamsImportOptions(options))
}

func (r Runner) teamsImportOptions(options TeamsOptions) teams.ImportOptions {
	return teams.ImportOptions{
		Email:           options.Email,
		AttachmentsDir:  r.Config.AttachmentsDir(),
		MediaPolicy:     r.Config.Teams.MediaPolicy(options.Email),
		IncludeChannels: !options.NoChannels,
		Limit:           options.Limit,
		Full:            options.Full,
		Progress:        func(line string) { r.printf("%s\n", line) },
	}
}

// teamsClient builds a Graph client for email's persisted Teams token.
func (r Runner) teamsClient(ctx context.Context, email string) (*teams.Client, error) {
	app := r.Config.Microsoft
	mgr := microsoft.NewGraphManager(app.ClientID, app.EffectiveTenantID(),
		app.EffectiveRedirectURI(), r.Config.TokensDir(), r.Logger)
	tokenFn, err := mgr.TokenSource(ctx, email)
	if err != nil {
		return nil, err
	}
	qps := float64(r.Config.Sync.RateLimitQPS)
	if qps <= 0 {
		qps = 5
	}
	return teams.NewClient("https://graph.microsoft.com/v1.0", tokenFn, qps), nil
}
