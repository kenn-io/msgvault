// Package carddavrepo owns CardDAV reads and the transactions that touch only
// CardDAV tables. Transactions that also change people, identity matches or
// vCard projections stay on the Store, which must not import this package.
package carddavrepo

import "go.kenn.io/msgvault/internal/store/dbcore"

// Repository is stateless, so callers may create one wherever they hold a Core.
type Repository struct {
	core dbcore.Core
	// prepareTombstoneHook lets tests change a conflict between its unlocked
	// identity read and the transaction that locks it.
	prepareTombstoneHook func()
}

func New(core dbcore.Core) *Repository { return &Repository{core: core} }
