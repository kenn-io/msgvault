//go:build !windows && !pgvector

package cachebuild

import (
	"context"
	"errors"
	"testing"

	"go.kenn.io/go2tla"
	"go.kenn.io/msgvault/internal/testutil/lockcheck"
)

// Two callers share the mutex type behind BuildMu.
//
// Assumptions:
//   - Any look at ctx.Err may find the context ended, also right after the
//     caller got the mutex. A context that ends while the caller waits in the
//     select is not covered.
//   - Two callers, one turn each. BuildMu itself is a package variable that
//     go2tla cannot follow, so its callers are not covered here.
type mutexUse struct {
	mu            *contextMutex
	first, second bool
	canceled      bool
}

func TestGo2tlaContextMutex(t *testing.T) {
	lockcheck.Prepare(t)
	first := func(m *mutexUse) {
		if m.mu.LockContext(context.Background()) != nil {
			m.canceled = true
			return
		}
		m.first = true
		m.mu.Unlock()
		m.first = false
	}
	second := func(m *mutexUse) {
		if m.mu.LockContext(context.Background()) != nil {
			return
		}
		m.second = true
		m.mu.Unlock()
		m.second = false
	}
	oneHolder := map[string]func(*mutexUse) bool{
		"OneHolder": func(m *mutexUse) bool { return !(m.first && m.second) },
	}
	check := go2tla.Scenario[*mutexUse]{
		Setup:  func() *mutexUse { return &mutexUse{mu: newContextMutex()} },
		Actors: map[string]func(*mutexUse){"First": first, "Second": second},
		Rules:  oneHolder,
		Stubs: map[string]any{"context.Context.Err": func(context.Context) error {
			if lockCheckEither() {
				return errors.New("canceled")
			}
			return nil
		}},
	}
	// This also shows that nobody waits for good.
	check.Verify(t, "")

	// Reached: one caller gives up while the other holds the mutex.
	check.Rules = map[string]func(*mutexUse) bool{
		"NeverCanceled": func(m *mutexUse) bool { return !(m.canceled && m.second) },
	}
	check.ExpectViolation(t, "", "NeverCanceled")

	// Control: a caller that does not take the mutex.
	check.Rules = oneHolder
	check.Actors = map[string]func(*mutexUse){
		"First": first,
		"Second": func(m *mutexUse) {
			m.second = true
			go2tlaYield(m)
			m.second = false
		},
	}
	check.ExpectViolation(t, "", "OneHolder")

	// Control: a mutex that is kept when the context ends just after it was taken.
	check.Actors = map[string]func(*mutexUse){
		"First":  func(m *mutexUse) { lockKeepingLateCancel(m.mu) },
		"Second": second,
	}
	check.ExpectViolation(t, "", "")
}

// go2tlaYield lets another caller run: go2tla switches only at a sync operation.
func go2tlaYield(m *mutexUse) {
	select {
	case m.mu.locked <- struct{}{}:
		<-m.mu.locked
	default:
	}
}

// lockKeepingLateCancel is LockContext without the receive that gives the
// mutex back.
func lockKeepingLateCancel(mu *contextMutex) {
	ctx := context.Background()
	select {
	case mu.locked <- struct{}{}:
		if ctx.Err() != nil {
			return
		}
	case <-ctx.Done():
		return
	}
	mu.Unlock()
}
