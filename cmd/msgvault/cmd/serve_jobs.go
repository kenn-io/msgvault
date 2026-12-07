package cmd

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/muesli"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/twilio"
	"go.uber.org/fx"
)

// serveJobs is what one kind of source or maintenance adds to the daemon's
// schedulers. Each kind is a constructor in the "serve_jobs" value group, so
// a new kind is one function and one line in serveJobKinds.
type serveJobs struct {
	// kind orders registration. fx does not order a value group, and jobs
	// register, and report themselves in the log, in kind order.
	kind string
	// register adds the kind's jobs. An error stops the daemon from starting;
	// a kind that can run without one of its jobs logs the failure instead.
	register func(sched, mediaSched *scheduler.Scheduler) error
}

// serveJobParams is what most job kinds are built from.
type serveJobParams struct {
	fx.In

	Launch      serveLaunch
	Store       *store.Store
	Attachments *attachmentMaintenance
}

var serveJobKinds = fx.Provide(
	jobKind(synctechSMSJobs),
	jobKind(whatsAppAppleJobs),
	jobKind(iMessageJobs),
	jobKind(gcalJobs),
	jobKind(maintenanceJobs),
	jobKind(mediaDeliveryJobs),
	jobKind(activityJobs),
	jobKind(peopleSweepJobs),
	jobKind(personEnrichmentJobs),
	jobKind(beeperJobs),
	jobKind(matrixJobs),
	jobKind(slackJobs),
	jobKind(inlineJobs),
	jobKind(facebookCommentsJobs),
	jobKind(instagramCommentsJobs),
	jobKind(metaInboxJobs),
	jobKind(feedJobs),
	jobKind(chatwootJobs),
	jobKind(pocketJobs),
	jobKind(omiJobs),
	jobKind(granolaJobs),
	jobKind(circlebackJobs),
	jobKind(plaudJobs),
	jobKind(notionMeetingsJobs),
	jobKind(twilioJobs),
	jobKind(blandJobs),
	jobKind(muesliJobs),
	jobKind(hexJobs),
	jobKind(twentyJobs),
)

func jobKind(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"serve_jobs"`))
}

// registerServeJobs adds every kind's jobs in kind order.
func registerServeJobs(kinds []serveJobs, sched, mediaSched *scheduler.Scheduler) error {
	for _, jobs := range slices.SortedFunc(slices.Values(kinds), func(a, b serveJobs) int {
		return cmp.Compare(a.kind, b.kind)
	}) {
		if err := jobs.register(sched, mediaSched); err != nil {
			return err
		}
	}
	return nil
}

func synctechSMSJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "synctech-sms", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.ScheduledSynctechSMSSources() {
			source := src
			// The job name must match the store identity (OwnerPhone) that
			// synctechsms.Importer uses for GetOrCreateSource, so
			// api.SchedulerJobNameForSource can find this job from a source
			// row. See internal/api/scheduler_jobs.go.
			jobName, ok := api.SchedulerJobNameForSource(synctechsms.SourceType, source.OwnerPhone)
			if !ok {
				logger.Error("no scheduler job mapping for synctech-sms source", "source", source.Name)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runScheduledSynctechSMSSource(ctx, s, source)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule synctech-sms source", "source", source.Name, "error", err)
			} else {
				logger.Info("scheduled synctech-sms source", "source", source.Name, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func whatsAppAppleJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "whatsapp-apple", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, source := range cfg.WhatsAppApple {
			if source.Enabled && source.Schedule == "" {
				logger.Warn("whatsapp apple source is enabled without a schedule", "source", source.Name)
			}
		}
		for _, source := range cfg.ScheduledWhatsAppAppleSources() {
			jobName, _ := api.SchedulerJobNameForSource("whatsapp", source.Phone)
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, false, func(ctx context.Context) error {
						return runScheduledWhatsAppApple(ctx, s, source)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule whatsapp apple source", "source", source.Name, "error", err)
			}
		}
		return nil
	}}
}

func iMessageJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "imessage", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.IMessage.Enabled {
			if cfg.IMessage.Schedule == "" {
				logger.Warn("imessage is enabled without a schedule")
			} else {
				jobName, _ := api.SchedulerJobNameForSource(sourceTypeAppleMessages, localValue)
				if err := sched.AddJob(scheduler.Job{
					Name:     jobName,
					Schedule: cfg.IMessage.Schedule,
					Run: invocationBoundJobRun(state, func(ctx context.Context) error {
						return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
							return runScheduledIMessage(ctx, s, cfg.IMessage)
						})
					}),
				}); err != nil {
					logger.Error("failed to schedule imessage", "error", err)
				}
			}
		}
		return nil
	}}
}

func gcalJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "gcal", register: func(sched, mediaSched *scheduler.Scheduler) error {
		// Warn about enabled calendar sources with no schedule: they are never
		// daemon-synced, so once a manual sync seeds the source row its freshness
		// drifts stale and the freshness monitor eventually alarms RED.
		for _, src := range cfg.GCal {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("gcal source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Name, "email", src.Email,
					"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[gcal]] entry`)
			}
		}

		for _, src := range cfg.ScheduledGCalSources() {
			source := src
			// The job name is keyed on the normalized account email so it
			// matches every per-calendar store source's identity
			// ("<accountEmail>/<calendarID>", see internal/calsync/calsync.go
			// sourceIdentifier) via api.SchedulerJobNameForSource, even when
			// the config [[gcal]] entry's Name differs from its Email.
			jobName := api.GCalJobNameForAccountEmail(normalizeCalendarAccountEmail(source.Email))
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, false, func(ctx context.Context) error {
						return runConfiguredGCalSync(ctx, s, source)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule gcal source", "source", source.Name, "error", err)
			} else {
				logger.Info("scheduled gcal source", "source", source.Name, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func maintenanceJobs(p serveJobParams) serveJobs {
	s, attachmentMaint := p.Store, p.Attachments
	return serveJobs{kind: "maintenance", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if err := registerAttachmentMaintenanceJob(sched, attachmentMaint); err != nil {
			return fmt.Errorf("schedule attachment maintenance: %w", err)
		}
		if err := registerAttachmentPackJob(sched, attachmentMaint); err != nil {
			return fmt.Errorf("schedule attachment packing: %w", err)
		}
		if err := registerSQLiteMaintenanceJob(sched, s); err != nil {
			return fmt.Errorf("schedule SQLite maintenance: %w", err)
		}
		if err := registerFilenameDiscoveryJob(sched, s); err != nil {
			return fmt.Errorf("schedule filename discovery: %w", err)
		}
		return nil
	}}
}

func mediaDeliveryJobs(p serveJobParams, life *serveLifetime, operationGate *api.SerialOperationGate) serveJobs {
	cfg, logger, s, ctx, blobStore := p.Launch.cfg, p.Launch.logger, p.Store, life.ctx, p.Attachments.blob
	return serveJobs{kind: "media-delivery", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if err := configureBeeperMediaJob(ctx, mediaSched, operationGate, s, blobStore,
			filepath.Join(cfg.Data.DataDir, "tmp", "beeper-media"), cfg.AttachmentsDir(), cfg.Integrations.Docbank, logger); err != nil {
			logger.Warn("Beeper media submission unavailable", "error", err)
		}
		if err := configureRecordingReferenceJob(ctx, mediaSched, operationGate, s, cfg.Integrations.Docbank, logger); err != nil {
			logger.Warn("Recording reference submission unavailable", "error", err)
		}
		return nil
	}}
}

func activityJobs(p serveJobParams) serveJobs {
	cfg, logger, s := p.Launch.cfg, p.Launch.logger, p.Store
	return serveJobs{kind: "activity", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if err := registerActivityProjectionJob(
			sched, s, cfg.Activity, logger); err != nil {
			return fmt.Errorf("schedule activity projection: %w", err)
		}
		return nil
	}}
}

func peopleSweepJobs(p serveJobParams) serveJobs {
	cfg, s := p.Launch.cfg, p.Store
	return serveJobs{kind: "people-sweep", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.People.Sweep.Enabled {
			if err := cfg.People.Sweep.Validate(); err != nil {
				return fmt.Errorf("validate people sweep: %w", err)
			}
		}
		if err := addPeopleSweepJob(
			sched, cfg.People.Sweep, newPeopleSweepScheduledRun(cfg, s),
		); err != nil {
			return fmt.Errorf("schedule people sweep: %w", err)
		}
		return nil
	}}
}

func personEnrichmentJobs(p serveJobParams, life *serveLifetime) serveJobs {
	cfg, s, ctx := p.Launch.cfg, p.Store, life.ctx
	return serveJobs{kind: "person-enrichment", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if err := registerServePersonEnrichmentJob(
			ctx, sched, s, cfg.People.Enrichment, personEnrichmentRuntimeCredentials{
				Suppression: personEnrichmentEnvironmentLookup(cfg),
				Provider:    personEnrichmentProviderCredentialLookup(cfg),
			}); err != nil {
			return fmt.Errorf("schedule person enrichment: %w", err)
		}
		return nil
	}}
}

func beeperJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "beeper", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.Beeper.Enabled && cfg.Beeper.Schedule == "" {
			logger.Warn("beeper is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [beeper] entry`)
		}
		if cfg.Beeper.Enabled && cfg.Beeper.Schedule != "" {
			if err := registerScheduledBeeperJob(sched, cfg.Beeper.Schedule, attachmentMaint, invocationBoundJobRun(state, func(ctx context.Context) error {
				return runConfiguredBeeperSync(ctx, s)
			})); err != nil {
				logger.Error("failed to schedule beeper sync", "error", err)
			} else {
				logger.Info("scheduled beeper sync", "schedule", cfg.Beeper.Schedule)
			}
		}
		return nil
	}}
}

func matrixJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "matrix", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.Matrix.Enabled && cfg.Matrix.Schedule == "" {
			logger.Warn("matrix is enabled but has no schedule — the daemon will not sync it",
				"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [matrix] entry`)
		}
		if cfg.Matrix.Enabled && cfg.Matrix.Schedule != "" {
			if err := sched.AddJob(scheduler.Job{
				Name: api.MatrixJobName, Schedule: cfg.Matrix.Schedule, Preemptible: true,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredMatrixSync(ctx, s, matrixMediaMutation(attachmentMaint))
				}),
			}); err != nil {
				logger.Error("failed to schedule matrix sync", "error", err)
			} else {
				logger.Info("scheduled matrix sync", "schedule", cfg.Matrix.Schedule)
			}
		}
		return nil
	}}
}

func slackJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "slack", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.Slack.Enabled && cfg.Slack.Schedule == "" {
			logger.Warn("slack is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
				"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [slack] entry`)
		}
		if cfg.Slack.Enabled && cfg.Slack.Schedule != "" {
			if err := sched.AddJob(scheduler.Job{
				Name:        api.SlackJobName,
				Schedule:    cfg.Slack.Schedule,
				Preemptible: true,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runConfiguredSlackSync(ctx, s)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule slack sync", "error", err)
			} else {
				logger.Info("scheduled slack sync", "schedule", cfg.Slack.Schedule)
			}
		}
		return nil
	}}
}

func inlineJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "inline", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.Inline.Enabled && cfg.Inline.Schedule == "" {
			logger.Warn("inline is enabled but has no schedule; set [inline].schedule to sync automatically")
		}
		if cfg.Inline.Enabled && cfg.Inline.Schedule != "" {
			if err := sched.AddJob(scheduler.Job{
				Name: api.InlineJobName, Schedule: cfg.Inline.Schedule, Preemptible: true,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runConfiguredInlineSync(ctx, s)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule inline sync", "error", err)
			}
		}
		return nil
	}}
}

func facebookCommentsJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "facebook-comments", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, source := range cfg.FacebookComments {
			if source.Enabled && source.Schedule == "" {
				logger.Warn("Facebook comments profile is enabled but has no schedule", "profile", source.Identifier)
			}
		}
		for _, source := range cfg.ScheduledFacebookCommentsSources() {
			if err := registerScheduledFacebookCommentsJob(sched, source, attachmentMaint, invocationBoundJobRun(state, func(ctx context.Context) error {
				return runConfiguredFacebookCommentsSync(ctx, s, source)
			})); err != nil {
				logger.Error("failed to schedule Facebook comments", "profile", source.Identifier, "error", err)
			}
		}
		return nil
	}}
}

func instagramCommentsJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "instagram-comments", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, source := range cfg.InstagramComments {
			if source.Enabled && source.Schedule == "" {
				logger.Warn("Instagram comments profile is enabled but has no schedule", "profile", source.Identifier)
			}
		}
		for _, source := range cfg.ScheduledInstagramCommentsSources() {
			if err := registerScheduledInstagramCommentsJob(sched, source, attachmentMaint, invocationBoundJobRun(state, func(ctx context.Context) error {
				return runConfiguredInstagramCommentsSync(ctx, s, source)
			})); err != nil {
				logger.Error("failed to schedule Instagram comments", "profile", source.Identifier, "error", err)
			}
			if !source.Mentions {
				continue
			}
			if err := registerScheduledInstagramMentionsJob(sched, source, attachmentMaint, invocationBoundJobRun(state, func(ctx context.Context) error {
				return runConfiguredInstagramMentionsSync(ctx, s, source)
			})); err != nil {
				logger.Error("failed to schedule Instagram mentions", "profile", source.Identifier, "error", err)
			}
		}
		return nil
	}}
}

func metaInboxJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "meta-inbox", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, provider := range []inboxProvider{facebookInbox, instagramInbox} {
			for _, err := range provider.scheduleJobs(sched, cfg, s, attachmentMaint, state) {
				logger.Error("failed to schedule Meta inbox sync", "error", err)
			}
		}
		return nil
	}}
}

func feedJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "feeds", register: func(sched, mediaSched *scheduler.Scheduler) error {
		if cfg.Feeds.Enabled && cfg.Feeds.Schedule == "" {
			logger.Warn("feeds are enabled but have no schedule; set [feeds].schedule to fetch them automatically")
		}
		if cfg.Feeds.Enabled && cfg.Feeds.Schedule != "" {
			if err := sched.AddJob(scheduler.Job{
				Name: api.FeedsJobName, Schedule: cfg.Feeds.Schedule, Preemptible: true,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredFeedSync(ctx, s)
				}),
			}); err != nil {
				logger.Error("failed to schedule feed sync", "error", err)
			} else {
				logger.Info("scheduled feed sync", "schedule", cfg.Feeds.Schedule)
			}
		}
		return nil
	}}
}

func chatwootJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "chatwoot", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, source := range cfg.Chatwoot {
			if source.Enabled && source.Schedule == "" {
				logger.Warn("chatwoot profile is enabled but has no schedule", "profile", source.Identifier,
					"hint", `set a cron schedule on the [[chatwoot]] profile`)
			}
		}
		for _, source := range cfg.ScheduledChatwootSources() {
			if err := registerScheduledChatwootJob(sched, source, attachmentMaint, invocationBoundJobRun(state, func(ctx context.Context) error {
				return runConfiguredChatwootSync(ctx, s, source)
			})); err != nil {
				logger.Error("failed to schedule Chatwoot", "profile", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled Chatwoot", "profile", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func pocketJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "pocket", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Pocket {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("pocket source is enabled but has no schedule; the daemon will not sync it", "source", src.Identifier)
			}
		}
		for _, src := range cfg.ScheduledPocketSources() {
			source := src
			jobName, _ := api.SchedulerJobNameForSource(pocket.SourceType, source.Identifier)
			if err := sched.AddJob(scheduler.Job{
				Name: jobName, Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredPocketSync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule pocket source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled pocket source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func omiJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "omi", register: func(sched, mediaSched *scheduler.Scheduler) error {
		// Meeting sources mirror the gcal treatment: warn
		// when enabled but unscheduled, then register the scheduled ones.
		for _, src := range cfg.Omi {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("omi source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[omi]] entry`)
			}
		}
		for _, src := range cfg.ScheduledOmiSources() {
			source := src
			if err := registerScheduledOmiJob(sched, state, s, source); err != nil {
				logger.Error("failed to schedule omi source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled omi source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func granolaJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "granola", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Granola {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("granola source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "0 */6 * * *") on the [[granola]] entry`)
			}
		}
		for _, src := range cfg.ScheduledGranolaSources() {
			source := src
			// Already matches the store identity (config Identifier ==
			// GetOrCreateSource identifier); routed through the shared helper
			// so registration and api.sourceStatus can never drift.
			jobName, ok := api.SchedulerJobNameForSource(granola.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for granola source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredGranolaSync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule granola source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled granola source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func circlebackJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "circleback", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Circleback {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("circleback source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "30 */6 * * *") on the [[circleback]] entry`)
			}
		}
		for _, src := range cfg.ScheduledCirclebackSources() {
			source := src
			// Already matches the store identity (config Identifier ==
			// GetOrCreateSource identifier); routed through the shared helper
			// so registration and api.sourceStatus can never drift.
			jobName, ok := api.SchedulerJobNameForSource(circleback.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for circleback source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredCirclebackSync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule circleback source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled circleback source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func plaudJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "plaud", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Plaud {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("plaud source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "30 */6 * * *") on the [[plaud]] entry`)
			}
		}
		for _, src := range cfg.ScheduledPlaudSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(plaud.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for plaud source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredPlaudSync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule plaud source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled plaud source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func notionMeetingsJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "notion-meetings", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.NotionMeetings {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("notion meeting source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[notion_meetings]] entry`)
			}
		}
		for _, src := range cfg.ScheduledNotionMeetingsSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(notionmeetings.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for notion meeting source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredNotionMeetingsSync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule notion meeting source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled notion meeting source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func twilioJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "twilio", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Twilio {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("twilio source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[twilio]] entry`)
			}
		}
		for _, src := range cfg.ScheduledTwilioSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(twilio.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for twilio source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runConfiguredTwilioSync(ctx, s, source)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule twilio source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled twilio source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func blandJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s, attachmentMaint := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store, p.Attachments
	return serveJobs{kind: "bland", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Bland {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("bland source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "15 */6 * * *") on the [[bland]] entry`)
			}
		}
		for _, src := range cfg.ScheduledBlandSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(bland.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for bland source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runScheduledSource(ctx, attachmentMaint, true, func(ctx context.Context) error {
						return runConfiguredBlandSync(ctx, s, source)
					})
				}),
			}); err != nil {
				logger.Error("failed to schedule bland source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled bland source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func muesliJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "muesli", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Muesli {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("muesli source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [[muesli]] entry`)
			}
		}
		for _, src := range cfg.ScheduledMuesliSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(muesli.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for muesli source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredMuesliSync(ctx, s, source, cfg.AttachmentsDir())
				}),
			}); err != nil {
				logger.Error("failed to schedule muesli source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled muesli source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func hexJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "hex", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Hex {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("hex source is enabled but has no schedule — the daemon will not sync it; its freshness will eventually go stale",
					"source", src.Identifier,
					"hint", `set a cron schedule (e.g. "*/30 * * * *") on the [[hex]] entry`)
			}
		}
		for _, src := range cfg.ScheduledHexSources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(hex.SourceType, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for hex source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name:     jobName,
				Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredHexSync(ctx, s, source, cfg.AttachmentsDir())
				}),
			}); err != nil {
				logger.Error("failed to schedule hex source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled hex source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}

func twentyJobs(p serveJobParams) serveJobs {
	cfg, logger, state, s := p.Launch.cfg, p.Launch.logger, p.Launch.state, p.Store
	return serveJobs{kind: "twenty", register: func(sched, mediaSched *scheduler.Scheduler) error {
		for _, src := range cfg.Twenty {
			if src.Enabled && src.Schedule == "" {
				logger.Warn("Twenty source is enabled but has no schedule; the daemon will not sync it",
					"source", src.Identifier, "hint", `set schedule on the [[twenty]] entry`)
			}
		}
		for _, src := range cfg.ScheduledTwentySources() {
			source := src
			jobName, ok := api.SchedulerJobNameForSource(sourceTypeTwenty, source.Identifier)
			if !ok {
				logger.Error("no scheduler job mapping for Twenty source", "source", source.Identifier)
				continue
			}
			if err := sched.AddJob(scheduler.Job{
				Name: jobName, Schedule: source.Schedule,
				Run: invocationBoundJobRun(state, func(ctx context.Context) error {
					return runConfiguredTwentySync(ctx, s, source)
				}),
			}); err != nil {
				logger.Error("failed to schedule Twenty source", "source", source.Identifier, "error", err)
			} else {
				logger.Info("scheduled Twenty source", "source", source.Identifier, "schedule", source.Schedule)
			}
		}
		return nil
	}}
}
