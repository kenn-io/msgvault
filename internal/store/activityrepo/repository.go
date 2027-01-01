// Package activityrepo owns the transactions that project messages into activity
// events and contact state. Store must not import it, so that an edit here
// rebuilds only the projector and its callers. Person merges and splits run the
// shared statements in activityrecord inside their own transaction.
package activityrepo

import (
	"context"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Database is the archive Store. Projection retries whole batches itself, so its
// writes need the single-attempt form.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
	WriteWithSharedIdentity(ctx context.Context, fn func(dbcore.BoundTx) error) error
	ActivityRules() activityrecord.Rules
}

type Repository struct {
	db               dbcore.Core
	owner            Database
	rules            activityrecord.Rules
	contactLockChunk int
}

func New(owner Database) *Repository {
	return &Repository{
		db: owner.Core(), owner: owner, rules: owner.ActivityRules(),
		contactLockChunk: activityrecord.ContactLockChunk,
	}
}
