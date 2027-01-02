// Package query - PostgreSQL query engine construction.
//
// PostgreSQL support is provided by the dialect-parameterized SQLiteEngine
// (see sqlite.go). NewPostgreSQLEngine constructs an engine configured for
// PostgreSQL SQL (tsvector FTS, to_char time truncation, $N placeholders).
// The underlying engine implementation is the same struct used for SQLite.

package query

import (
	"context"
	"database/sql"
	"errors"

	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
)

// ErrNotImplemented is a sentinel returned by engine methods that the current
// backend cannot satisfy. Handlers wrap their engine-capability checks around
// it so the API can return a stable status code rather than 500.
var ErrNotImplemented = errors.New("query: method not implemented for this engine")

// pgEngine wraps a dialect-parameterized engine for PostgreSQL. It embeds
// the Engine interface — not *SQLiteEngine — so optional capabilities are
// promoted explicitly only once their SQL is PostgreSQL-safe.
type pgEngine struct {
	Engine
}

var _ TextEngine = (*pgEngine)(nil)
var _ TextSnapshotter = (*pgEngine)(nil)
var _ TextSnapshotReader = (*pgEngine)(nil)
var _ MessageBodySearcher = (*pgEngine)(nil)
var _ DeletionTargetSearchResolver = (*pgEngine)(nil)
var _ BoundedDeletionTargetSearchResolver = (*pgEngine)(nil)
var _ DeletionTargetAggregateSearchResolver = (*pgEngine)(nil)

func (e *pgEngine) ListConversations(ctx context.Context, filter TextFilter) ([]ConversationRow, error) {
	te, ok := e.Engine.(TextEngine)
	if !ok {
		return nil, ErrNotImplemented
	}
	return te.ListConversations(ctx, filter)
}

func (e *pgEngine) TextAggregate(ctx context.Context, viewType TextViewType, opts TextAggregateOptions) ([]AggregateRow, error) {
	te, ok := e.Engine.(TextEngine)
	if !ok {
		return nil, ErrNotImplemented
	}
	return te.TextAggregate(ctx, viewType, opts)
}

func (e *pgEngine) ListConversationMessages(ctx context.Context, convID int64, filter TextFilter) ([]MessageSummary, error) {
	te, ok := e.Engine.(TextEngine)
	if !ok {
		return nil, ErrNotImplemented
	}
	return te.ListConversationMessages(ctx, convID, filter)
}

func (e *pgEngine) TextSearch(ctx context.Context, query string, sourceID *int64, limit, offset int) ([]MessageSummary, error) {
	te, ok := e.Engine.(TextEngine)
	if !ok {
		return nil, ErrNotImplemented
	}
	return te.TextSearch(ctx, query, sourceID, limit, offset)
}

func (e *pgEngine) GetTextStats(ctx context.Context, opts TextStatsOptions) (*TotalStats, error) {
	te, ok := e.Engine.(TextEngine)
	if !ok {
		return nil, ErrNotImplemented
	}
	return te.GetTextStats(ctx, opts)
}

func (e *pgEngine) TextSnapshotRevision(ctx context.Context, scope TextSnapshotScope) (string, error) {
	ts, ok := e.Engine.(TextSnapshotter)
	if !ok {
		return "", ErrNotImplemented
	}
	return ts.TextSnapshotRevision(ctx, scope)
}

func (e *pgEngine) ListConversationsSnapshot(ctx context.Context, filter TextFilter) ([]ConversationRow, string, error) {
	reader, ok := e.Engine.(TextSnapshotReader)
	if !ok {
		return nil, "", ErrNotImplemented
	}
	return reader.ListConversationsSnapshot(ctx, filter)
}

func (e *pgEngine) ListConversationMessagesSnapshot(ctx context.Context, conversationID int64, filter TextFilter) ([]MessageSummary, string, error) {
	reader, ok := e.Engine.(TextSnapshotReader)
	if !ok {
		return nil, "", ErrNotImplemented
	}
	return reader.ListConversationMessagesSnapshot(ctx, conversationID, filter)
}

type deletionTargetsByMessageIDsResolver interface {
	GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error)
}

func (e *pgEngine) GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error) {
	resolver, ok := e.Engine.(deletionTargetsByMessageIDsResolver)
	if !ok {
		return nil, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsByMessageIDs(ctx, ids)
}

func (e *pgEngine) GetDeletionTargetsBySearch(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
) ([]DeletionTarget, error) {
	resolver, ok := e.Engine.(DeletionTargetSearchResolver)
	if !ok {
		return nil, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsBySearch(ctx, searchQuery, filter, mode)
}

func (e *pgEngine) GetDeletionTargetsBySearchBounded(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
	maxResults int,
) ([]DeletionTarget, int, error) {
	resolver, ok := e.Engine.(BoundedDeletionTargetSearchResolver)
	if !ok {
		return nil, 0, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsBySearchBounded(ctx, searchQuery, filter, mode, maxResults)
}

func (e *pgEngine) GetDeletionTargetsByAggregateSearch(
	ctx context.Context,
	searchQuery string,
	filter MessageFilter,
	groupBy ViewType,
	key string,
) ([]DeletionTarget, error) {
	resolver, ok := e.Engine.(DeletionTargetAggregateSearchResolver)
	if !ok {
		return nil, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsByAggregateSearch(ctx, searchQuery, filter, groupBy, key)
}

func (e *pgEngine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	grouped, ok := e.Engine.(ConversationSearcher)
	if !ok {
		return nil, ErrConversationSearchUnavailable
	}
	return grouped.SearchBodyConversations(ctx, q, limit, offset)
}

func (e *pgEngine) SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	grouped, ok := e.Engine.(ConversationSearcher)
	if !ok {
		return nil, ErrConversationSearchUnavailable
	}
	return grouped.SearchFastConversations(ctx, q, filter, limit, offset)
}

func (e *pgEngine) SearchConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	grouped, ok := e.Engine.(CompositeConversationSearcher)
	if !ok {
		return nil, ErrConversationSearchUnavailable
	}
	return grouped.SearchConversations(ctx, q, limit, offset)
}

// SearchMessageBodies forwards exact body-only search through the PostgreSQL
// wrapper. pgEngine hides optional SQLite-only capabilities by default, so
// capabilities implemented with PostgreSQL-safe SQL must be promoted
// explicitly.
func (e *pgEngine) SearchMessageBodies(
	ctx context.Context, q *search.Query, limit, offset int,
) (*SearchFastResult, error) {
	bodySearcher, ok := e.Engine.(MessageBodySearcher)
	if !ok {
		return nil, ErrMessageBodySearchUnavailable
	}
	return bodySearcher.SearchMessageBodies(ctx, q, limit, offset)
}

// NewPostgreSQLEngine creates a query engine backed by PostgreSQL. The engine
// uses querydialect.PostgreSQL for all SQL generation: $N placeholders via
// Rebind, to_char() time truncation, tsvector @@ for full-text search.
func NewPostgreSQLEngine(db *sql.DB) Engine {
	return &pgEngine{Engine: NewEngineWithDialect(db, querydialect.PostgreSQL{})}
}

// NewEngine picks the appropriate engine for the given database. isPostgres
// selects between querydialect.PostgreSQL (true) and querydialect.SQLite (false).
// This is the preferred entry point for callers that have a Store with an
// unknown backend — pass store.IsPostgres() as the flag.
func NewEngine(db *sql.DB, isPostgres bool) Engine {
	if isPostgres {
		return NewPostgreSQLEngine(db)
	}
	return NewSQLiteEngine(db)
}

var _ OriginalMessageReader = (*pgEngine)(nil)

// ReadOriginalMessage forwards to the dialect-parameterized engine; its SQL
// is portable across SQLite and PostgreSQL.
func (e *pgEngine) ReadOriginalMessage(ctx context.Context, ref MessageRef, maxBytes int64) (*OriginalMessage, error) {
	reader, ok := e.Engine.(OriginalMessageReader)
	if !ok {
		return nil, ErrOriginalExportUnsupported
	}
	return reader.ReadOriginalMessage(ctx, ref, maxBytes)
}

// ResolveMessageID forwards to the dialect-parameterized engine.
func (e *pgEngine) ResolveMessageID(ctx context.Context, ref string) (int64, string, error) {
	resolver, ok := e.Engine.(MessageIDResolver)
	if !ok {
		return 0, "", ErrOriginalExportUnsupported
	}
	return resolver.ResolveMessageID(ctx, ref)
}

// ListThread forwards to the dialect-parameterized engine.
func (e *pgEngine) ListThread(ctx context.Context, q ThreadQuery) (*ThreadPage, error) {
	reader, ok := e.Engine.(OriginalMessageReader)
	if !ok {
		return nil, ErrOriginalExportUnsupported
	}
	return reader.ListThread(ctx, q)
}
