package daemonanalytics

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/readonly"
	"go.kenn.io/msgvault/internal/store"
)

type QueryOptions struct {
	Fresh       bool
	ArchiveOnly bool
}

// RunSQL serves committed data while refresh work runs in
// the daemon's background job registry. The request never waits for a cache
// builder; a fresh request or unusable publication receives a job ID instead.
func RunSQL(
	ctx context.Context, c *config.Config, s *store.Store, engine query.Engine,
	sqlStr string, options QueryOptions, jobs *Jobs,
) (*query.QueryResult, *api.CacheBuildAccepted, error) {
	if jobs == nil || c == nil || s == nil {
		return nil, nil, errors.New("daemon cache refresh unavailable")
	}
	if err := readonly.EnsureReadOnly(sqlStr); err != nil {
		return nil, nil, err
	}
	if s.IsPostgreSQL() {
		if options.ArchiveOnly {
			return nil, nil, api.ErrSQLQueryEngineUnavailable
		}
		if querier, ok := engine.(query.SQLQuerier); ok {
			result, err := querier.QuerySQL(ctx, sqlStr)
			return result, nil, err
		}
		return nil, nil, api.ErrSQLQueryEngineUnavailable
	}
	staleness, err := cachebuild.NeedsBuildForServing(ctx, c.DatabaseDSN(), c.AnalyticsDir())
	if err != nil {
		return nil, nil, fmt.Errorf("inspect analytics cache: %w", err)
	}
	if options.Fresh {
		job, err := jobs.AcceptAfterWrite(RefreshAuto)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
		}
		return nil, &api.CacheBuildAccepted{
			Status: job.Status, JobID: job.JobID,
		}, nil
	}
	if staleness.NeedsBuild {
		if !c.Analytics.AutoBuildCache {
			if !staleness.HasUsablePublication {
				return nil, nil, api.ErrSQLQueryEngineUnavailable
			}
		} else if !staleness.HasUsablePublication {
			job, err := jobs.Accept(RefreshAuto)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
			}
			return nil, &api.CacheBuildAccepted{
				Status: job.Status, JobID: job.JobID, Cache: cacheFreshnessFromStaleness(staleness),
			}, nil
		}
		if c.Analytics.AutoBuildCache {
			if _, deferBuild := cachebuild.ScheduledCacheBuildDelay(staleness, c.Analytics.MinRebuildInterval, time.Now()); !deferBuild {
				if _, err := jobs.Accept(RefreshScheduled); err != nil {
					return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
				}
			}
		}
	} else if c.Analytics.AutoBuildCache && staleness.HasUsablePublication {
		if err := jobs.verifyWhenDue(staleness.PublishedAt, c.Analytics.MinRebuildInterval, time.Now()); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
		}
	}
	// Raw SQL over a SQLite archive must use the committed Parquet views,
	// even if the aggregate engine is a SQL-capable fallback.
	current, ok := engine.(*analytics.Engine)
	var querier query.SQLQuerier = current
	if options.ArchiveOnly {
		duckOptions, err := cachebuild.RequestDuckDBOptions(c)
		if err != nil {
			return nil, nil, err
		}
		duckOptions.PolicyStore = s
		duckOptions.ConversationPolicyRevision = s.ConversationPolicyRevision
		duckEngine, err := query.NewArchiveDuckDBEngine(ctx, c.AnalyticsDir(), duckOptions)
		if err != nil {
			if errors.Is(err, cachepub.ErrCacheUnavailable) {
				return acceptUnavailableCacheQuery(c, jobs, options.Fresh)
			}
			return nil, nil, fmt.Errorf("open archive SQL engine: %w", err)
		}
		defer func() { _ = duckEngine.Close() }()
		querier = duckEngine
	} else if !ok {
		duckEngine, err := cachebuild.OpenRequestDuckDBEngine(ctx, c, s)
		if err != nil {
			if errors.Is(err, cachepub.ErrCacheUnavailable) {
				return acceptUnavailableCacheQuery(c, jobs, options.Fresh)
			}
			return nil, nil, fmt.Errorf("open DuckDB query engine: %w", err)
		}
		defer func() { _ = duckEngine.Close() }()
		querier = duckEngine
	}
	result, err := queryCommittedSQL(ctx, querier, sqlStr, staleness)
	if err != nil {
		if errors.Is(err, cachepub.ErrCacheUnavailable) {
			return acceptUnavailableCacheQuery(c, jobs, options.Fresh)
		}
		return nil, nil, err
	}
	if result.Cache != nil {
		result.Cache.Building = jobs.Active()
	}
	return result, nil, nil
}

func acceptUnavailableCacheQuery(
	c *config.Config, jobs *Jobs, fresh bool,
) (*query.QueryResult, *api.CacheBuildAccepted, error) {
	if !fresh && !c.Analytics.AutoBuildCache {
		return nil, nil, api.ErrSQLQueryEngineUnavailable
	}
	job, err := jobs.Accept(RefreshAuto)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", api.ErrCacheBuildUnavailable, err)
	}
	return nil, &api.CacheBuildAccepted{Status: job.Status, JobID: job.JobID}, nil
}

func cacheFreshnessFromStaleness(staleness cachebuild.Staleness) *query.CacheFreshness {
	if !staleness.HasUsablePublication {
		return nil
	}
	return &query.CacheFreshness{
		Generation: staleness.Generation, PublishedAt: staleness.PublishedAt,
		StaleReason: staleness.Reason, PendingAdditions: staleness.PendingAdditions, Building: true,
	}
}

func queryCommittedSQL(
	ctx context.Context, querier query.SQLQuerier, sqlStr string, staleness cachebuild.Staleness,
) (*query.QueryResult, error) {
	result, err := querier.QuerySQL(ctx, sqlStr)
	if err != nil || result == nil || result.Cache == nil {
		return result, err
	}
	if result.Cache.Generation != staleness.Generation ||
		!result.Cache.PublishedAt.Equal(staleness.PublishedAt) {
		// A publication may have landed between the staleness probe and the
		// engine's read lock. Keep the engine's actual generation metadata.
		return result, nil
	}
	if staleness.NeedsBuild {
		result.Cache.StaleReason = staleness.Reason
		result.Cache.PendingAdditions = staleness.PendingAdditions
	}
	return result, nil
}
