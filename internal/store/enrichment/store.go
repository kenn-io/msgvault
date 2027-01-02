// Package enrichment owns the person enrichment queue, runs, budgets and provider policies.
package enrichment

import (
	"context"

	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

// Database preserves single-attempt transactions and the additional conflict
// retries used by claims and revocations.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
	RetryContended(ctx context.Context, operation string, attempt func() error) error
	IsBusyError(err error) bool
	EnrichmentRuntime() ledger.Runtime
}

type Store struct {
	db      dbcore.Core
	owner   Database
	runtime ledger.Runtime
}

func New(owner Database) *Store {
	return &Store{db: owner.Core(), owner: owner, runtime: owner.EnrichmentRuntime()}
}
