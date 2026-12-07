package cmd

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/webhooks"
)

func configureWebhookJob(ctx context.Context, sched *scheduler.Scheduler, gate api.LabeledOperationGate, st *store.Store, cfg *config.Config, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	names := make([]string, 0, len(cfg.Webhooks))
	subs := make([]webhooks.Subscription, 0, len(cfg.Webhooks))
	for _, entry := range cfg.Webhooks {
		names = append(names, entry.Name)
		secret, err := cfg.ResolveWebhookSecret(entry)
		if err != nil {
			logger.Warn("webhook unavailable", "name", entry.Name, "category", "secret_unavailable")
			continue
		}
		key, err := webhooks.DecodeSecret(secret)
		if err != nil {
			logger.Warn("webhook unavailable", "name", entry.Name, "category", "invalid_secret")
			continue
		}
		origin, addresses, err := entry.TrustedDestination()
		if err != nil {
			logger.Warn("webhook unavailable", "name", entry.Name, "category", "invalid_callback")
			continue
		}
		filter := webhooks.FilterFromConfig(entry)
		subs = append(subs, webhooks.NewSubscription(entry.Name, entry.URL, key, filter, entry.MaxMessageAge, entry.Timeout, origin, addresses))
	}
	slices.SortFunc(subs, func(a, b webhooks.Subscription) int { return strings.Compare(a.Name, b.Name) })
	engine := &webhooks.Engine{Store: st, Subscriptions: subs, Gate: beeperMediaGate(gate, "Webhook state"), Logger: logger}
	if err := engine.GatedSetup(ctx, func() error {
		pruned, err := st.PruneWebhookStates(ctx, names)
		if err != nil {
			return err
		}
		if pruned > 0 {
			logger.Info("webhook states pruned", "count", pruned)
		}
		return engine.InitializeMissing(ctx)
	}); err != nil {
		if category := webhooks.StoreErrorCategory(err); category != "" {
			logger.Warn("webhook setup unavailable", "category", category)
		}
	}
	if len(subs) == 0 {
		return nil
	}
	return sched.AddJob(scheduler.Job{Name: "webhooks", Interval: 15 * time.Second, Background: true, Run: engine.RunPass})
}
