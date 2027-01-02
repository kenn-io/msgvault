package cmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/scheduler/pushsync"
	"go.kenn.io/msgvault/internal/store"
)

// runEmailPushSource reuses the existing IMAP/Gmail ingestion machinery with an
// exact source row, recording outcomes to source health like a scheduled sync.
func runEmailPushSource(ctx context.Context, src *store.Source, st *store.Store, state *invocation, getOAuthMgr func(context.Context, string) (*oauth.Manager, error)) (*gmail.SyncSummary, error) {
	ctx = withInvocation(ctx, state)
	var (
		summary *gmail.SyncSummary
		err     error
	)
	switch src.SourceType {
	case sourceTypeIMAP:
		summary, err = runScheduledIMAPSync(ctx, src, st, state)
	case sourceTypeGmail:
		summary, err = runScheduledGmailSyncWithOptions(ctx, src.Identifier, src, st, getOAuthMgr, state, true)
	default:
		return nil, pushsync.ErrBinding
	}
	if scheduledSyncYielded(ctx) {
		if err != nil {
			err = pushsync.ProviderFailure(src.ID, err)
		}
		return nil, scheduledSyncYieldResult(ctx, err)
	}
	if err != nil {
		err = pushsync.ProviderFailure(src.ID, err)
	}
	state.recordSyncOutcome(ctx, src.SourceType, src.Identifier, err)
	return summary, err
}

func newEmailPushIMAPWatcher(ctx context.Context, src *store.Source, state *invocation) (pushsync.InboxWatcher, error) {
	if src.SourceType != sourceTypeIMAP {
		return nil, pushsync.ErrBinding
	}
	apiClient, err := buildAPIClient(withInvocation(ctx, state), src, nil, nil)
	if err != nil {
		return nil, imaplib.ErrIdleAuthentication
	}
	watcher, ok := apiClient.(pushsync.InboxWatcher)
	if !ok {
		_ = apiClient.Close()
		return nil, imaplib.ErrIdleAuthentication
	}
	return watcher, nil
}

func prepareEmailPush(ctx context.Context, cfg *config.Config, st *store.Store, sched *scheduler.Scheduler, state *invocation, maintenance *attachmentjobs.Maintenance, getOAuthMgr func(context.Context, string) (*oauth.Manager, error)) (func() *pushsync.Runtime, error) {
	bindings, err := pushsync.Bind(ctx, cfg, st, sched, state.logger)
	if err != nil {
		return nil, err
	}
	run := func(ctx context.Context, src *store.Source) (*gmail.SyncSummary, error) {
		defer queueActivityProjection(sched, state.logger)
		ctx = withInvocation(ctx, state)
		var summary *gmail.SyncSummary
		err := attachmentjobs.RunScheduledSource(ctx, maintenance, true, func(ctx context.Context) error {
			var err error
			summary, err = runEmailPushSource(ctx, src, st, state, getOAuthMgr)
			return err
		})
		if !jobctx.StopRequested(ctx) {
			err = errors.Join(err, rebuildCacheAfterScheduledSourceRun(context.WithoutCancel(ctx), src.Identifier))
		}
		return summary, err
	}
	clients := pushsync.Clients{
		OpenIMAP: func(ctx context.Context, src *store.Source) (pushsync.InboxWatcher, error) {
			return newEmailPushIMAPWatcher(ctx, src, state)
		},
	}
	if getOAuthMgr != nil && state.cfg != nil {
		clients.ResolveCredentialPath = state.cfg.ResolveCredentialPath
		clients.OpenGmail = func(ctx context.Context, src *store.Source) (gmail.API, bool, error) {
			return newDaemonGmailClient(ctx, src.Identifier, src, getOAuthMgr, state, oauth.Scopes)
		}
	}
	return func() *pushsync.Runtime {
		return bindings.Start(ctx, cfg.EmailPush.Gmail, st, sched, state.logger, clients, run)
	}, nil
}
