// Package ledger shares enrichment operations that run on an existing
// transaction, including archive changes that fence work and apply facts.
package ledger

import "time"

// Runtime keeps workers and archive mutations on the same clock and
// preserves the archive's person errors without importing the parent store.
type Runtime struct {
	Now                       func() time.Time
	ErrPersonNotFound         error
	ErrPersonRevisionConflict error
	Hooks                     *Hooks
}

// Hooks coordinate lock interleavings in integration tests.
type Hooks struct {
	Budget func()
	Run    func(phase string)
	Tx     func(phase string)
}
