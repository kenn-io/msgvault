// Package analytics executes Explore, file, people and relationship queries.
package analytics

import (
	"context"
	"database/sql"
	"sync/atomic"

	"go.kenn.io/msgvault/internal/query"
)

// Engine adds the archive's analytical views to the DuckDB message engine.
type Engine struct {
	*query.DuckDBEngine

	firstPage atomic.Pointer[explorePage]

	// exploreFastPathDisabled forces Explore and SearchFiles onto the
	// single-pass legacy listing queries. Test hook only: the fast-path
	// equivalence tests compare both shapes on the same engine.
	exploreFastPathDisabled bool
	// sourceRollupFastPathDisabled is a test-only equivalence hook.
	sourceRollupFastPathDisabled bool
	// identityCandidateFastPathDisabled is a test-only equivalence hook.
	identityCandidateFastPathDisabled bool
	// maxExploreCandidateMessageIDs overrides MaxExploreCandidateMessageIDs in tests when > 0.
	maxExploreCandidateMessageIDs int
}

// Open creates the analytical engine on the same session as message search.
func Open(ctx context.Context, analyticsDir, dbPath string, sqliteDB *sql.DB, opts ...query.DuckDBOptions) (*Engine, error) {
	db, err := query.NewDuckDBEngine(ctx, analyticsDir, dbPath, sqliteDB, opts...)
	if err != nil {
		return nil, err
	}
	return &Engine{DuckDBEngine: db}, nil
}
