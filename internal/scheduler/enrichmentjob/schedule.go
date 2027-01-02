// Package enrichmentjob schedules person enrichment and resumes unfinished runs.
package enrichmentjob

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
)

const Name = "person-enrichment"

type Worker interface {
	RunOnce(ctx context.Context, runID int64) (bool, error)
}

// schedule owns only wake-up ordering. Runs, attempts, retry
// times, provider jobs, and spend remain database-owned.
type schedule struct {
	Store                     *enrichment.Store
	Worker                    Worker
	CatchUpLimit              int
	ActiveProfileFingerprints []string
	runningPageSize           int
}

func (r *schedule) Wake(ctx context.Context, occurrence time.Time) error {
	if r == nil || r.Store == nil || r.Worker == nil || occurrence.IsZero() ||
		r.CatchUpLimit < 1 || r.CatchUpLimit > 200 {
		return errors.New("person enrichment schedule is invalid")
	}
	pageSize := cmp.Or(r.runningPageSize, 200)
	runs := make([]personenrichment.DurableRun, 0)
	var afterID int64
	var afterRequestedAt time.Time
	for {
		page, err := r.Store.ListRunningRuns(ctx, personenrichment.RunningRunFilter{
			AfterRequestedAt: afterRequestedAt, AfterID: afterID, Limit: pageSize,
		})
		if err != nil {
			return fmt.Errorf("list running person enrichment runs: %w", err)
		}
		runs = append(runs, page...)
		if len(page) < pageSize {
			break
		}
		afterID = page[len(page)-1].ID
		afterRequestedAt = page[len(page)-1].RequestedAt
	}
	for _, run := range runs {
		if err := r.drainRun(ctx, run.ID); err != nil {
			return err
		}
	}
	for {
		queued, err := r.Store.ListQueuedPersonEnrichmentRunsContext(ctx, 200)
		if err != nil {
			return fmt.Errorf("list queued person enrichment runs: %w", err)
		}
		if len(queued) == 0 {
			break
		}
		for _, queuedRun := range queued {
			claimed, ok, err := r.Store.ClaimQueuedPersonEnrichmentRunContext(ctx, queuedRun.ID)
			if err != nil {
				return fmt.Errorf("claim queued person enrichment run %d: %w", queuedRun.ID, err)
			}
			if !ok {
				continue
			}
			if err := r.drainRun(ctx, claimed.ID); err != nil {
				return err
			}
		}
	}

	requestedAt := occurrence.UTC().Truncate(time.Minute)
	run, _, err := r.Store.StartRun(ctx, personenrichment.RunStart{
		Kind: "scheduled", RequestedBy: canonicalOccurrence(requestedAt),
		RequestedAt: requestedAt,
	})
	if err != nil {
		return fmt.Errorf("start scheduled person enrichment run: %w", err)
	}
	if run.State != "running" {
		return nil
	}
	if err := r.catchUp(ctx, requestedAt); err != nil {
		return err
	}
	if err := r.drainRun(ctx, run.ID); err != nil {
		return err
	}
	// A rejected key drops the person's queue row; queue them again so status counts them.
	return r.catchUp(ctx, requestedAt)
}

func (r *schedule) catchUp(ctx context.Context, now time.Time) error {
	for {
		count, err := r.Store.EnqueueDuePersonEnrichmentContext(
			ctx, now, r.CatchUpLimit, r.ActiveProfileFingerprints)
		if err != nil {
			return fmt.Errorf("catch up person enrichment work: %w", err)
		}
		if count < r.CatchUpLimit {
			return nil
		}
	}
}

func (r *schedule) drainRun(ctx context.Context, runID int64) error {
	for {
		processed, err := r.Worker.RunOnce(ctx, runID)
		if err != nil {
			return fmt.Errorf("run person enrichment work for run %d: %w", runID, err)
		}
		if !processed {
			break
		}
	}
	err := r.Store.CompleteRun(ctx, runID, personenrichment.RunCompletion{
		State: "", CompletedAt: time.Now().UTC(),
	})
	if errors.Is(err, enrichment.ErrRunNotTerminal) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("complete person enrichment run %d: %w", runID, err)
	}
	return nil
}

func canonicalOccurrence(occurrence time.Time) string {
	return occurrence.UTC().Truncate(time.Minute).Format(time.RFC3339)
}

type Credentials struct {
	Suppression personenrichment.CredentialLookup
	Provider    personenrichment.ProviderCredentialLookup
}

func Prepare(ctx context.Context, st *store.Store, cfg personenrichment.Config, lookup personenrichment.CredentialLookup) (*personenrichment.SuppressionHasher, map[string]personenrichment.ProviderProfile, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}
	if !cfg.Enabled {
		return nil, nil, nil
	}
	repo := enrichment.New(st)
	hasher, err := LoadSuppressionHasher(ctx, repo, cfg, lookup)
	if err != nil {
		return nil, nil, err
	}
	catalog, err := st.BuildPersonFactCatalogContext(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	profiles, err := repo.ResolveEnabledEnrichmentProfiles(ctx, cfg.Providers, catalog, nil)
	return hasher, profiles, err
}

func Register(
	ctx context.Context,
	sched *scheduler.Scheduler,
	st *store.Store,
	enrichmentConfig personenrichment.Config,
	credentials Credentials,
) error {
	if enrichmentConfig.Enabled && (sched == nil || st == nil) {
		return errors.New("person enrichment schedule requires scheduler and store")
	}
	if enrichmentConfig.Enabled && (credentials.Suppression == nil || credentials.Provider == nil) {
		return errors.New("person enrichment schedule requires suppression and provider credential lookups")
	}
	hasher, profiles, err := Prepare(ctx, st, enrichmentConfig, credentials.Suppression)
	if err != nil {
		return err
	}
	if !enrichmentConfig.Enabled {
		if st == nil {
			return nil
		}
		if err := enrichment.New(st).CancelPersonEnrichmentWorkOutsideProfilesContext(ctx, nil); err != nil {
			return fmt.Errorf("cancel disabled person enrichment work: %w", err)
		}
		return nil
	}
	repo := enrichment.New(st)
	factories := make(map[string]personenrichment.ProviderFactory)
	providerConfigs := make(map[string]personenrichment.ProviderConfig)
	providerFingerprints := make(map[string]string)
	activeFingerprints := make([]string, 0, len(enrichmentConfig.Providers))
	orderedProfiles := make([]personenrichment.ProviderProfile, 0, len(enrichmentConfig.Providers))
	for _, configured := range enrichmentConfig.Providers {
		if profile, ok := profiles[configured.Name]; ok {
			orderedProfiles = append(orderedProfiles, profile)
		}
	}
	if err := repo.EnsurePersonEnrichmentProfiles(ctx, orderedProfiles); err != nil {
		return fmt.Errorf("ensure person enrichment profiles: %w", err)
	}
	for _, configured := range enrichmentConfig.Providers {
		provider := configured
		profile, ok := profiles[provider.Name]
		if !ok {
			continue
		}
		activeFingerprints = append(activeFingerprints, profile.Fingerprint)
		providerConfigs[provider.Name] = provider
		providerFingerprints[provider.Name] = profile.Fingerprint
		switch provider.Kind {
		case personenrichment.ProviderExa:
			factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
				return personenrichment.NewExaProvider(config, credential, http.DefaultClient)
			}
		case personenrichment.ProviderSixtyfour:
			factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
				return personenrichment.NewSixtyfourProvider(config, credential, http.DefaultClient)
			}
		default:
			return fmt.Errorf("unsupported person enrichment provider kind %q", provider.Kind)
		}
	}
	if len(factories) == 0 {
		return errors.New("person enrichment has no structurally valid enabled provider")
	}
	if err := repo.CancelPersonEnrichmentWorkOutsideProfilesContext(ctx, activeFingerprints); err != nil {
		return fmt.Errorf("cancel unavailable person enrichment work: %w", err)
	}
	gate, err := personenrichment.NewProviderBoundEgressGate(repo, repo, hasher, credentials.Provider)
	if err != nil {
		return fmt.Errorf("configure person enrichment egress: %w", err)
	}
	worker, err := personenrichment.NewWorker(repo, st, *gate, factories, personenrichment.WorkerOptions{
		Owner: "daemon-person-enrichment", LeaseDuration: enrichmentConfig.LeaseDuration,
		RenewEvery: enrichmentConfig.LeaseDuration / 4, Clock: time.Now,
		Jitter:               func(delay time.Duration) time.Duration { return delay },
		ProviderConfigs:      providerConfigs,
		ProviderFingerprints: providerFingerprints,
	})
	if err != nil {
		return fmt.Errorf("configure person enrichment worker: %w", err)
	}
	runner := &schedule{
		Store: repo, Worker: worker, CatchUpLimit: min(enrichmentConfig.BatchSize, 200),
		ActiveProfileFingerprints: activeFingerprints,
	}
	return sched.AddJob(scheduler.Job{
		Name: Name, Schedule: enrichmentConfig.Schedule,
		Run: func(ctx context.Context) error {
			return runner.Wake(ctx, time.Now())
		},
	})
}
