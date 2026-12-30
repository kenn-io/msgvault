// Package sweep stores person sweep leases, cursors, run history and provider budgets.
package sweep

import (
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

type Store struct {
	db dbcore.DB
}

func New(db dbcore.DB) *Store { return &Store{db: db} }

var _ peoplesweep.WorkStore = (*Store)(nil)
