package cmd

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/metawebhook"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

// metaWebhookRuntime is the daemon's Meta webhook listener and worker. Its
// server is nil when the receiver is not configured.
type metaWebhookRuntime struct {
	server   *http.Server
	listener net.Listener
	worker   *metawebhook.Worker
	release  func() // ends the receiver's hold on idle shutdown
}

// newMetaWebhooks binds the receiver when [meta_webhooks] sets a listen
// address. The returned runtime does nothing when the receiver is not
// configured, or when an app's secret or verify token is missing from the
// daemon environment. Nothing is served until run.
func newMetaWebhooks(ctx context.Context, cfg *config.Config, st *store.Store, idle *api.IdleTracker, work scheduler.WorkTracker) (*metaWebhookRuntime, error) {
	if cfg.MetaWebhooks.ListenAddr == "" {
		return &metaWebhookRuntime{}, nil
	}
	apps := map[string]metawebhook.App{}
	for _, app := range cfg.MetaWebhooks.Apps {
		secret, verify := os.Getenv(app.AppSecretEnv), os.Getenv(app.VerifyTokenEnv)
		if secret == "" || verify == "" {
			slog.Warn("Meta webhook receiver not started: set the app secret and verify token in the daemon environment",
				"app", app.AppID, "app_secret_env", app.AppSecretEnv, "verify_token_env", app.VerifyTokenEnv)
			return &metaWebhookRuntime{}, nil
		}
		apps[app.AppID] = metawebhook.App{Secret: []byte(secret), VerifyToken: verify}
	}
	pending := filepath.Join(cfg.Data.DataDir, "meta-webhooks", "pending")
	worker := metawebhook.NewWorker(pending, map[metawebhook.Field]metawebhook.FieldHandler{
		{Object: "page", Name: "feed"}:               pageCommentsHandler(cfg, st, work, meta.ApplyFeed),
		{Object: "page", Name: "mention"}:            pageCommentsHandler(cfg, st, work, meta.ApplyPageMentions),
		{Object: "instagram", Name: "comments"}:      instagramCommentsHandler(cfg, st, work),
		{Object: "instagram", Name: "live_comments"}: instagramCommentsHandler(cfg, st, work),
		{Object: "instagram", Name: "mentions"}:      instagramMentionsHandler(cfg, st, work),
		{Object: "page", Name: "messages"}:           inboxMessagesHandler(cfg, st, work, facebookInbox),
		{Object: "instagram", Name: "messages"}:      inboxMessagesHandler(cfg, st, work, instagramInbox),
	})
	handler, err := metawebhook.NewHandler(apps, pending, worker.Wake)
	if err != nil {
		return nil, err
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", cfg.MetaWebhooks.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for Meta webhooks: %w", err)
	}
	// Meta cannot start a daemon, so a daemon that would idle out would lose
	// every delivery Meta gives up on. The listener holds the daemon up
	// instead of any request, so unsigned requests do not count as activity.
	release, ok := idle.BeginMaintenanceWorkContext(ctx)
	if !ok {
		_ = listener.Close()
		return nil, errors.New("meta webhook receiver: daemon is stopping")
	}
	if idle != nil {
		slog.Info("Meta webhook receiver keeps the daemon from idle shutdown while it listens")
	}
	return &metaWebhookRuntime{
		server:   &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second},
		listener: listener, worker: worker, release: release,
	}, nil
}

// run serves deliveries until ctx ends, then stops accepting them and stops
// the worker. Deliveries not yet applied stay on disk for the next start. It
// returns the failure of a listener or worker that stopped on its own.
func (r *metaWebhookRuntime) run(ctx context.Context) error {
	if r.server == nil {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := r.server.Serve(r.listener); !errors.Is(err, http.ErrServerClosed) {
			errs <- fmt.Errorf("meta webhook listener: %w", err)
		}
	})
	wg.Go(func() {
		if err := r.worker.Run(runCtx); runCtx.Err() == nil {
			errs <- fmt.Errorf("meta webhook worker: %w", err)
		}
	})
	slog.Info("Meta webhook receiver listening", "addr", r.listener.Addr().String())
	var failure error
	select {
	case failure = <-errs:
	case <-ctx.Done():
	}
	// A delivery in flight finishes: the server's read and write timeouts
	// bound it, and the caller's deadline bounds this worker.
	shutdownErr := r.server.Shutdown(context.WithoutCancel(ctx))
	cancel()
	wg.Wait()
	if failure != nil {
		return failure
	}
	if shutdownErr != nil {
		return fmt.Errorf("stop Meta webhook listener: %w", shutdownErr)
	}
	return nil
}

// close releases the listener and the receiver's hold on idle shutdown.
func (r *metaWebhookRuntime) close() {
	if r.server == nil {
		return
	}
	_ = r.listener.Close()
	r.release()
}

// pageCommentsHandler applies Page changes with apply to the comment source
// of the enabled [[facebook_comments]] profile for the app and Page.
func pageCommentsHandler(cfg *config.Config, st *store.Store, work scheduler.WorkTracker,
	apply func(context.Context, *store.Store, meta.ObjectReader, string, string, []jsontext.Value) error,
) metawebhook.FieldHandler {
	return func(ctx context.Context, change metawebhook.Change) error {
		i := slices.IndexFunc(cfg.FacebookComments, func(p config.FacebookCommentsSource) bool {
			return p.Enabled && p.AppID == change.App && p.PageID == change.EntryID
		})
		if i < 0 {
			return fmt.Errorf("%w: no enabled [[facebook_comments]] profile for app %s and Page %s", metawebhook.ErrUnrecoverable, change.App, change.EntryID)
		}
		client, err := configuredFacebookCommentsClient(cfg.FacebookComments[i])
		if err != nil {
			return err
		}
		return applyMetaWebhook(ctx, work, func() error {
			return apply(ctx, st, client, change.App, change.EntryID, change.Values)
		})
	}
}

// instagramCommentsHandler applies Instagram comment and live comment changes
// to the comment source of the enabled [[instagram_comments]] profile for the
// app and account.
func instagramCommentsHandler(cfg *config.Config, st *store.Store, work scheduler.WorkTracker) metawebhook.FieldHandler {
	return func(ctx context.Context, change metawebhook.Change) error {
		i := slices.IndexFunc(cfg.InstagramComments, func(p config.InstagramCommentsSource) bool {
			return p.Enabled && p.AppID == change.App && p.InstagramAccountID == change.EntryID
		})
		if i < 0 {
			return fmt.Errorf("%w: no enabled [[instagram_comments]] profile for app %s and account %s", metawebhook.ErrUnrecoverable, change.App, change.EntryID)
		}
		profile := cfg.InstagramComments[i]
		client, err := configuredInstagramCommentsClient(profile)
		if err != nil {
			return err
		}
		return applyMetaWebhook(ctx, work, func() error {
			return meta.ApplyInstagramComments(ctx, st, client, profile.AppID, profile.PageID, profile.InstagramAccountID, change.Values)
		})
	}
}

// instagramMentionsHandler applies Instagram mention changes to the mentions
// source of the enabled [[instagram_comments]] profile that sets
// mentions = true for the app and account.
func instagramMentionsHandler(cfg *config.Config, st *store.Store, work scheduler.WorkTracker) metawebhook.FieldHandler {
	return func(ctx context.Context, change metawebhook.Change) error {
		i := slices.IndexFunc(cfg.InstagramComments, func(p config.InstagramCommentsSource) bool {
			return p.Enabled && p.Mentions && p.AppID == change.App && p.InstagramAccountID == change.EntryID
		})
		if i < 0 {
			return fmt.Errorf("%w: no enabled [[instagram_comments]] profile with mentions = true for app %s and account %s", metawebhook.ErrUnrecoverable, change.App, change.EntryID)
		}
		profile := cfg.InstagramComments[i]
		client, err := configuredInstagramCommentsClient(profile)
		if err != nil {
			return err
		}
		return applyMetaWebhook(ctx, work, func() error {
			return meta.ApplyMentions(ctx, st, client, profile.AppID, profile.PageID, profile.InstagramAccountID, change.Values)
		})
	}
}

// inboxMessagesHandler applies messaging events to the inbox of the enabled
// profile in provider's section whose Page or Instagram account received them.
func inboxMessagesHandler(cfg *config.Config, st *store.Store, work scheduler.WorkTracker, provider inboxProvider) metawebhook.FieldHandler {
	return func(ctx context.Context, change metawebhook.Change) error {
		profiles := provider.profiles(cfg)
		i := slices.IndexFunc(profiles, func(p inboxProfile) bool {
			return p.enabled && p.inbox.App == change.App && p.inbox.Owner() == change.EntryID
		})
		if i < 0 {
			return fmt.Errorf("%w: no enabled [[%s]] profile for app %s and inbox %s", metawebhook.ErrUnrecoverable, provider.section, change.App, change.EntryID)
		}
		return applyMetaWebhook(ctx, work, func() error {
			return meta.ApplyInboxMessages(ctx, st, profiles[i].inbox, change.Values)
		})
	}
}

// applyMetaWebhook runs apply as daemon work, asks for an analytics cache
// refresh, and marks errors that retrying cannot fix.
func applyMetaWebhook(ctx context.Context, work scheduler.WorkTracker, apply func() error) error {
	done, ok := work.BeginWorkContext(ctx)
	if !ok {
		return errors.New("daemon is stopping")
	}
	defer done()
	err := apply()
	// A failed change may follow writes that committed, such as its post.
	if refresher := daemonCacheRefresher; refresher != nil {
		refresher.RequestAfter(30*time.Second, "meta-webhooks")
	}
	return metaWebhookError(err)
}

// metaWebhookError marks a change that cannot be decoded or names an invalid
// object as one retrying cannot apply. Every other error is retried until the
// delivery's deadline.
func metaWebhookError(err error) error {
	if errors.Is(err, meta.ErrInvalidChange) {
		return fmt.Errorf("%w: %w", metawebhook.ErrUnrecoverable, err)
	}
	return err
}
