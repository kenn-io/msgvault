// Package docbank stores attachment deliveries, media operations and document search results.
package docbank

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/store/attachmentjournal"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Database supplies single-attempt writes and the archive's existing journal and marker operations.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
	TimestampParam(t time.Time) any
	SetArchiveMarker(ctx context.Context, key, value string) error
	GetAttachmentChangeConsumer(ctx context.Context, key string) (attachmentjournal.Consumer, error)
	RegisterAttachmentChangeConsumer(ctx context.Context, key string) (attachmentjournal.Consumer, bool, error)
	CompleteAttachmentChangeReconciliation(ctx context.Context, key string, baseline int64) error
}

type Store struct {
	db                                dbcore.Core
	owner                             Database
	docbankAttachmentPageSizeOverride int
}

func New(owner Database) *Store { return &Store{db: owner.Core(), owner: owner} }
