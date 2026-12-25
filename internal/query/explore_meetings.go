package query

import (
	"context"
)

// ExploreMeetingResolver is the optional cache-backed capability used by
// meeting endpoints that need the exact logical Explore selection rather than
// one rendered page.
type ExploreMeetingResolver interface {
	ResolveExploreMeetings(
		ctx context.Context, selection ExploreSelectionRequest, limit int,
	) (*ExploreMeetingSelection, error)
}

// ExploreMeetingSelection reports both the complete logical selection and its
// meeting-only subset. MessageIDs is bounded by limit and LimitExceeded tells
// callers to reject the selection rather than consume a partial population.
type ExploreMeetingSelection struct {
	SelectedCount    int64            `json:"selected_count"`
	MeetingCount     int64            `json:"meeting_count"`
	MessageIDs       []int64          `json:"message_ids"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
	LimitExceeded    bool             `json:"limit_exceeded"`
}
