// Package operationlog reads the run history of background work, records
// embedding runs, and stores the keys that sign history page tokens. Source
// syncs, CardDAV syncs, sweeps and enrichment write their own runs elsewhere.
package operationlog

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Database is the archive that holds the history.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
	TimestampParam(t time.Time) any
}

type Log struct {
	db    dbcore.Core
	owner Database
	// Tests change the archive between two reads of one snapshot.
	afterAdapterReadHook func(kind string)
	afterActiveReadHook  func(kind string)
}

func New(owner Database) *Log { return &Log{db: owner.Core(), owner: owner} }

var (
	_ operations.HistoryReader = (*Log)(nil)
	_ operations.Recorder      = (*Log)(nil)
)
