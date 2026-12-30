package chatsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const sourceTypeSlack = "slack"

// SlackOptions selects a Slack workspace and how much of it to sync. A nil
// conversation choice keeps the configured one.
type SlackOptions struct {
	Team            string // empty means every registered workspace
	Limit           int
	Full            bool
	NoThreads       bool
	NoMedia         bool
	Maintenance     bool
	PrivateChannels *bool
	DMs             *bool
	GroupDMs        *bool
}

// SyncSlack syncs the selected workspaces. One broken workspace does not
// block the others.
func (r Runner) SyncSlack(ctx context.Context, options SlackOptions) error {
	sources, err := r.slackSources(ctx, options.Team)
	if err != nil {
		return err
	}
	var syncErrors []string
	refusedChannels := map[int][]string{} // keyed by index in syncErrors
	for _, src := range sources {
		if ctx.Err() != nil {
			break
		}
		teamID, userID, ok := slack.SplitIdentifier(src.Identifier)
		if !ok {
			syncErrors = append(syncErrors, src.Identifier+": malformed slack identifier")
			continue
		}
		r.printf("Syncing Slack workspace %s\n", teamID)
		_, sum, err := r.importSlack(ctx, teamID, userID, options)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			if sum != nil {
				refusedChannels[len(syncErrors)] = sum.RefusedChannels
			}
			syncErrors = append(syncErrors, fmt.Sprintf("%s: %v", teamID, err))
			continue
		}
		r.writeSlackSummary(teamID, sum)
	}
	if ctx.Err() != nil {
		r.printf("\nInterrupted — re-run sync-slack to resume.\n")
		return interrupted(ctx)
	}
	if len(syncErrors) == 0 {
		return nil
	}
	r.printf("\nErrors:\n")
	for i, message := range syncErrors {
		r.printf("  %s\n", message)
		for _, detail := range refusedChannels[i] {
			r.printf("    %s\n", detail)
		}
	}
	return fmt.Errorf("%d workspace(s) failed to sync: %s", len(syncErrors), strings.Join(syncErrors, "; "))
}

// BackfillSlackMedia retries eligible file downloads for one team, or for
// every registered workspace when team is empty.
func (r Runner) BackfillSlackMedia(ctx context.Context, team string) error {
	sources, err := r.slackSources(ctx, team)
	if err != nil {
		return err
	}
	var runErrors []error
	for _, src := range sources {
		if ctx.Err() != nil {
			break
		}
		teamID, userID, ok := slack.SplitIdentifier(src.Identifier)
		if !ok {
			runErrors = append(runErrors, fmt.Errorf("%s: malformed slack identifier", src.Identifier))
			continue
		}
		importer, err := r.newSlackImporter(teamID, userID)
		if err != nil {
			runErrors = append(runErrors, fmt.Errorf("%s: %w", teamID, err))
			continue
		}
		sum, err := importer.BackfillMedia(ctx, r.slackImportOptions(teamID, userID, SlackOptions{}))
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			runErrors = append(runErrors, fmt.Errorf("%s: %w", teamID, err))
			continue
		}
		r.writeSlackBackfillSummary(teamID, sum)
	}
	cacheErr := r.RefreshCache(ctx)
	if ctx.Err() != nil {
		return errors.Join(interrupted(ctx), cacheErr)
	}
	if len(runErrors) > 0 {
		return errors.Join(fmt.Errorf("%d workspace(s) failed: %w", len(runErrors), errors.Join(runErrors...)), cacheErr)
	}
	return cacheErr
}

// SyncScheduledSlack runs an incremental sync of every registered workspace.
func (r Runner) SyncScheduledSlack(ctx context.Context, rotation *SlackRotation, rebuild func() error) error {
	sources, err := r.slackSources(ctx, "")
	if err != nil {
		return err
	}
	return r.runScheduledSlackAttempts(ctx, sources, rotation, func(src *store.Source) (bool, error) {
		teamID, userID, ok := slack.SplitIdentifier(src.Identifier)
		if !ok {
			return false, fmt.Errorf("slack %s: malformed identifier", src.Identifier)
		}
		started, _, err := r.importSlack(ctx, teamID, userID, SlackOptions{})
		if err != nil {
			return started, fmt.Errorf("slack %s: %w", teamID, err)
		}
		return started, nil
	}, rebuild)
}

// importSlack syncs one workspace. started reports whether the import could
// have written messages.
func (r Runner) importSlack(ctx context.Context, teamID, userID string, options SlackOptions) (started bool, sum *slack.ImportSummary, err error) {
	importer, err := r.newSlackImporter(teamID, userID)
	if err != nil {
		return false, nil, err
	}
	sum, err = importer.Import(ctx, r.slackImportOptions(teamID, userID, options))
	return true, sum, err
}

func (r Runner) newSlackImporter(teamID, userID string) (*slack.Importer, error) {
	client, err := slack.LoadClient("", r.Config.TokensDir(), teamID, userID)
	if err != nil {
		return nil, err
	}
	return slack.NewImporter(r.Store, client, teamID), nil
}

func (r Runner) slackImportOptions(teamID, userID string, options SlackOptions) slack.ImportOptions {
	cfg := r.Config
	policy := cfg.Slack.MediaPolicy(teamID)
	include := func(choice *bool, configured bool) bool {
		if choice != nil {
			return *choice
		}
		return configured
	}
	return slack.ImportOptions{
		TeamID:                 teamID,
		UserID:                 userID,
		Limit:                  options.Limit,
		Full:                   options.Full,
		NoThreads:              options.NoThreads,
		NoMedia:                options.NoMedia,
		Maintenance:            options.Maintenance,
		AttachmentsDir:         cfg.AttachmentsDir(),
		MaxMediaBytes:          policy.MaxBytes,
		MediaPolicy:            policy,
		IncludeChannels:        cfg.Slack.Channels,
		ExcludeChannels:        cfg.Slack.ExcludeChannels,
		ExcludePrivateChannels: !include(options.PrivateChannels, cfg.Slack.PrivateChannelsEnabled()),
		ExcludeDMs:             !include(options.DMs, cfg.Slack.DMsEnabled()),
		ExcludeGroupDMs:        !include(options.GroupDMs, cfg.Slack.GroupDMsEnabled()),
		Progress:               r.progress,
	}
}

// slackSources returns the workspaces to sync: the one for team, or every
// registered workspace when team is empty.
func (r Runner) slackSources(ctx context.Context, team string) ([]*store.Source, error) {
	sources, err := r.Store.ListSourcesContext(ctx, sourceTypeSlack)
	if err != nil {
		return nil, fmt.Errorf("list slack sources: %w", err)
	}
	if team == "" {
		if len(sources) == 0 {
			return nil, errors.New("no Slack workspaces registered (run 'add-slack' first)")
		}
		active := activeSources(sources)
		if len(active) == 0 {
			return nil, fmt.Errorf("no active Slack workspaces registered: %w", store.ErrSourceRetired)
		}
		return active, nil
	}
	matched := slices.DeleteFunc(sources, func(src *store.Source) bool {
		teamID, _, ok := slack.SplitIdentifier(src.Identifier)
		return !ok || teamID != team
	})
	if active := activeSources(matched); len(active) > 0 {
		return active, nil
	}
	if len(matched) > 0 {
		return nil, fmt.Errorf("slack workspace %q is retired: %w", team, store.ErrSourceRetired)
	}
	return nil, fmt.Errorf("slack workspace %q is not registered (run 'add-slack' first)", team)
}

func (r Runner) writeSlackSummary(teamID string, sum *slack.ImportSummary) {
	r.printf("  %s done in %s: %d conversations, %d messages",
		teamID, sum.Duration.Round(time.Second), sum.ConversationsProcessed, sum.MessagesProcessed)
	if sum.RepliesFetched > 0 {
		r.printf(", %d thread replies", sum.RepliesFetched)
	}
	if sum.AttachmentsDownloaded > 0 {
		r.printf(", %d files", sum.AttachmentsDownloaded)
	}
	if sum.AttachmentsPending > 0 {
		r.printf(", %d media pending (see backfill-slack-media)", sum.AttachmentsPending)
	}
	if sum.AttachmentsSkipped > 0 {
		r.printf(", %d media skipped by policy", sum.AttachmentsSkipped)
	}
	r.writeSlackErrors(sum)
}

func (r Runner) writeSlackBackfillSummary(teamID string, sum *slack.ImportSummary) {
	r.printf("%s done in %s: %d messages, %d downloaded, %d still pending, %d skipped by policy",
		teamID, sum.Duration.Round(time.Second), sum.MessagesProcessed, sum.AttachmentsDownloaded,
		sum.AttachmentsPending, sum.AttachmentsSkipped)
	r.writeSlackErrors(sum)
}

func (r Runner) writeSlackErrors(sum *slack.ImportSummary) {
	if sum.Errors > 0 {
		r.printf(", %d errors", sum.Errors)
	}
	if sum.FirstMediaError != "" {
		r.printf(", first media error: %s", textutil.SanitizeTerminal(sum.FirstMediaError))
	}
	r.printf("\n")
}

// SlackRotation remembers where a preempted scheduled sync stopped, so one
// long-running workspace cannot starve workspaces later in store order. The
// daemon keeps one for its lifetime; manual syncs do not use it.
type SlackRotation struct {
	mu   sync.Mutex
	next string
}

func (r *SlackRotation) order(sources []*store.Source) []*store.Source {
	r.mu.Lock()
	next := r.next
	r.mu.Unlock()
	start := slices.IndexFunc(sources, func(src *store.Source) bool { return src.Identifier == next })
	if start <= 0 {
		return slices.Clone(sources)
	}
	return append(slices.Clone(sources[start:]), sources[:start]...)
}

func (r *SlackRotation) resumeAt(identifier string) {
	r.mu.Lock()
	r.next = identifier
	r.mu.Unlock()
}

// runScheduledSlackAttempts isolates workspace failures, rebuilds analytics
// after import attempts, and resumes after the workspace interrupted by a
// scheduler yield. A cooperative preemption request also ends the current run
// after the current workspace has had a chance to checkpoint.
func (r Runner) runScheduledSlackAttempts(
	ctx context.Context,
	sources []*store.Source,
	rotation *SlackRotation,
	attempt func(*store.Source) (bool, error),
	rebuild func() error,
) error {
	var errs []error
	attempted := false
	resumeAt := ""
	ordered := rotation.order(sources)
	for idx, src := range ordered {
		if ctx.Err() != nil || jobctx.PreemptionRequested(ctx) {
			resumeAt = src.Identifier
			break
		}
		started, err := attempt(src)
		_ = r.RecordAttempt(ctx, sourceTypeSlack, src.Identifier, err)
		attempted = attempted || started
		if err != nil {
			errs = append(errs, err)
		}
		if ctx.Err() != nil || jobctx.PreemptionRequested(ctx) {
			resumeAt = ordered[(idx+1)%len(ordered)].Identifier
			break
		}
	}
	rotation.resumeAt(resumeAt)
	if attempted {
		if err := rebuild(); err != nil {
			errs = append(errs, err)
		}
	}
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}
