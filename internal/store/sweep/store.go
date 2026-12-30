// Package sweep stores person sweep leases, cursors, run history and provider budgets.
package sweep

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Database adds single-attempt writes and timestamp binding to the shared Core.
// Only marking a reservation started retries the whole transaction.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
	TimestampParam(t time.Time) any
}

type Store struct {
	db    dbcore.Core
	owner Database
}

func New(owner Database) *Store { return &Store{db: owner.Core(), owner: owner} }

var _ peoplesweep.WorkStore = (*Store)(nil)
