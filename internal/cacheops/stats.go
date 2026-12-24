package cacheops

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/query/cachepub"
)

const (
	StatusReady        = "ready"
	StatusNoCacheFiles = "no_cache_files"
	StatusNoCacheData  = "no_cache_data"
	StatusInterrupted  = "interrupted"
	StatusStaleSchema  = "stale_schema"
	StatusDrifted      = "drifted"

	tableMessages = "messages"
)

type CacheStats struct {
	Status              string     `json:"status"`
	TotalMessages       int64      `json:"total_messages,omitzero"`
	Sources             int64      `json:"sources,omitzero"`
	UniqueSenders       int64      `json:"unique_senders,omitzero"`
	UniqueDomains       int64      `json:"unique_domains,omitzero"`
	MinYear             *int64     `json:"min_year,omitzero" nullable:"false"`
	MaxYear             *int64     `json:"max_year,omitzero" nullable:"false"`
	TotalSizeBytes      int64      `json:"total_size_bytes,omitzero"`
	AttachmentSizeBytes int64      `json:"attachment_size_bytes,omitzero"`
	LastSyncAt          *time.Time `json:"last_sync_at,omitempty"`
	LastMessageID       *int64     `json:"last_message_id,omitzero" nullable:"false"`
	Warnings            []string   `json:"warnings,omitempty"`
}

func CollectStats(ctx context.Context, analyticsDir string) (*CacheStats, error) {
	// Hold the shared cache lock across file discovery, DuckDB queries, and
	// the sync-state read so a concurrent rebuild cannot remove files
	// mid-collection.
	release, err := cachepub.AcquireCacheReadLock(ctx, analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("lock analytics cache for stats: %w", err)
	}
	defer release()

	readiness, err := cachepub.InspectCacheReadiness(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("inspect analytics cache readiness: %w", err)
	}
	switch readiness {
	case cachepub.CacheAbsent:
		return &CacheStats{Status: StatusNoCacheFiles}, nil
	case cachepub.CacheInterrupted:
		return &CacheStats{Status: StatusInterrupted}, nil
	case cachepub.CacheStaleSchema:
		return &CacheStats{Status: StatusStaleSchema}, nil
	case cachepub.CacheDrifted:
		return &CacheStats{Status: StatusDrifted}, nil
	case cachepub.CacheReady:
		// Continue while holding the same shared lock through all Parquet reads.
	default:
		return nil, fmt.Errorf("unknown analytics cache readiness %q", readiness)
	}

	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read analytics cache state: %w", err)
	}

	result := &CacheStats{
		Status:              StatusReady,
		TotalMessages:       state.Stats.TotalMessages,
		Sources:             state.Stats.Sources,
		UniqueSenders:       state.Stats.UniqueSenders,
		UniqueDomains:       state.Stats.UniqueDomains,
		MinYear:             state.Stats.MinYear,
		MaxYear:             state.Stats.MaxYear,
		TotalSizeBytes:      state.Stats.TotalSizeBytes,
		AttachmentSizeBytes: state.Stats.AttachmentSizeBytes,
	}
	result.LastSyncAt = &state.LastSyncAt
	result.LastMessageID = &state.LastMessageID

	return result, nil
}
