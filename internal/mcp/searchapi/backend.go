// Package searchapi defines the search operations supplied by MCP backends.
package searchapi

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type VisualSearcher interface {
	SearchVisualAttachments(ctx context.Context, request VisualSearchRequest) (*visual.SearchResponse, error)
}

type VisualSearchRequest struct {
	Text           string
	Image          []byte
	Limit          int
	Cursor         string
	SenderPersonID int64
	PersonID       int64
	ParticipantID  int64
	Directions     []personscope.Direction
	SourceID       int64
	MessageID      int64
	Filename       string
	MIMEPrefix     string
	After, Before  *time.Time
}

type PersonFileSearcher interface {
	SearchPersonFiles(ctx context.Context, request PersonFileSearchRequest) (generated.PersonFileSearchHTTPResponse, error)
}

type PersonFileSearchRequest struct {
	PersonID     int64
	Directions   []personscope.Direction
	After        *time.Time
	Before       *time.Time
	Filename     string
	MIMEFamilies []query.FileMIMEFamily
	Limit        int
	Cursor       string
}

// HybridSearcher runs vector/hybrid searches outside the MCP process. The
// daemon-backed CLI uses this so MCP does not open local vector stores.
type HybridSearcher interface {
	SearchHybrid(ctx context.Context, req HybridSearchRequest) (*HybridSearchResult, error)
}

type HybridSearchRequest struct {
	SourceID       *int64
	Query          string
	Mode           string
	Account        string
	AccountScopes  []search.AccountScope
	Collection     string
	Limit          int
	Offset         int
	IncludeMatches bool
	MinScore       float64
	Rerank         *bool
}

type HybridSearchMatch struct {
	CharOffset *int
	Snippet    string
	Line       *int
	Score      float64
}

type HybridSearchHit struct {
	ID               int64
	Summary          *query.MessageSummary
	RRFScore         *float64
	BM25Score        *float64
	VectorScore      *float64
	RerankScore      *float64
	SubjectBoosted   bool
	Matches          []HybridSearchMatch
	MatchesTruncated bool
}

type HybridSearchResult struct {
	Hits          []HybridSearchHit
	PoolSaturated bool
	Accelerator   string
	Generation    HybridGeneration
	HasMore       bool
	TookMS        int64
	Timings       HybridSearchTimings
	Rerank        *HybridRerank
}

type HybridSearchTimings struct {
	QueryEmbeddingMS   int64 `json:"query_embedding_ms"`
	RetrievalMS        int64 `json:"retrieval_ms"`
	HydrationMS        int64 `json:"hydration_ms"`
	RerankMS           int64 `json:"rerank_ms,omitzero"`
	DaemonForwardingMS int64 `json:"daemon_forwarding_ms,omitzero"`
}

// HybridRerank reports the rerank stage of one search.
type HybridRerank struct {
	Applied    bool   `json:"applied"`
	Model      string `json:"model"`
	Candidates int    `json:"candidates"`
	Fallback   string `json:"fallback,omitempty"`
}

type SimilarSearchTimings struct {
	SeedLookupMS       int64 `json:"seed_lookup_ms"`
	RetrievalMS        int64 `json:"retrieval_ms"`
	HydrationMS        int64 `json:"hydration_ms"`
	DaemonForwardingMS int64 `json:"daemon_forwarding_ms,omitzero"`
}

type SimilarSearcher interface {
	FindSimilar(ctx context.Context, req SimilarSearchRequest) (*SimilarSearchResult, error)
}

type SimilarSearchRequest struct {
	SourceID      *int64
	AccountScopes []search.AccountScope
	MessageID     int64
	Limit         int
	Account       string
	MessageType   string
	After         *time.Time
	Before        *time.Time
	HasAttachment *bool
}

type SimilarSearchResult struct {
	SeedMessageID int64
	Accelerator   string
	Generation    HybridGeneration
	TookMS        int64
	Timings       SimilarSearchTimings
	Messages      []query.MessageSummary
}

// HybridGeneration describes the active vector-index generation used to answer
// a hybrid/vector query.
type HybridGeneration struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Dimension   int    `json:"dimension"`
	Fingerprint string `json:"fingerprint"`
	State       string `json:"state"`
}
