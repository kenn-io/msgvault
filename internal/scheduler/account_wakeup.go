package scheduler

import (
	"errors"
	"time"
)

// Registration and pass pointers are immutable identities. String-keyed status
// maps remain the public view, but an old cron closure or gated run cannot
// mutate a replacement registration's state.
type accountRegistration struct {
	active  *accountPass
	pending *accountPass
}

type accountPass struct {
	wake bool
}

// WithAccountWakeSyncFunc sets the source-bound reconciliation used by passes
// admitting provider hints. Cron/manual passes without hints retain SyncFunc.
// Configure this before starting listeners.
func (s *Scheduler) WithAccountWakeSyncFunc(run SyncFunc) *Scheduler {
	s.mu.Lock()
	s.accountWakeSync = run
	s.mu.Unlock()
	return s
}

// WakeAccount asynchronously admits a provider hint. A queued wake pass covers
// the hint; an ordinary queued pass or an executing pass retains at most one
// pending follow-up. No manual completion notification is requested. The
// account key must match exactly.
func (s *Scheduler) WakeAccount(identifier string) (JobDisposition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return "", errors.New("scheduler is stopped")
	}
	registration := s.accounts[identifier]
	if registration == nil {
		return "", errors.New("wake account is not scheduled")
	}
	wantWake := s.accountWakeSync != nil
	if !s.running[identifier] {
		s.startAccountPassLocked(identifier, registration, &accountPass{wake: wantWake})
		return JobStarted, nil
	}
	if _, queued := s.queuedAt[identifier]; queued && (registration.active.wake || !wantWake) {
		return JobCoalesced, nil
	}
	if registration.pending != nil {
		return JobCoalesced, nil
	}
	registration.pending = &accountPass{wake: wantWake}
	s.pending[identifier] = true
	return JobPending, nil
}

func (s *Scheduler) startAccountPassLocked(identifier string, registration *accountRegistration, pass *accountPass) {
	registration.active = pass
	s.running[identifier] = true
	s.queuedAt[identifier] = time.Now()
	s.wg.Add(1)
	go s.runAccountPass(identifier, registration, pass)
}

func (s *Scheduler) retireAccountLocked(identifier string) {
	delete(s.accounts, identifier)
	delete(s.running, identifier)
	delete(s.queuedAt, identifier)
	delete(s.startedAt, identifier)
	delete(s.pending, identifier)
	delete(s.manual, identifier)
}

func (s *Scheduler) onAccountRegistrationTick(identifier string, registration *accountRegistration) {
	s.mu.Lock()
	if s.stopped || registration == nil || s.accounts[identifier] != registration {
		s.mu.Unlock()
		return
	}
	if s.running[identifier] {
		_, queued := s.queuedAt[identifier]
		if queued && (!registration.active.wake || s.accountWakeSync == nil) {
			s.coalesceTickLocked("email", identifier, s.queuedAt, s.pending)
		} else if registration.pending == nil {
			registration.pending = &accountPass{}
			s.pending[identifier] = true
			s.logger.Info("scheduled sync skipped: previous run still active; queued one follow-up run", "email", identifier)
		}
		s.mu.Unlock()
		return
	}
	pass := &accountPass{}
	registration.active = pass
	s.running[identifier] = true
	s.queuedAt[identifier] = time.Now()
	s.wg.Add(1)
	s.mu.Unlock()
	s.runAccountPass(identifier, registration, pass)
}

func (s *Scheduler) finishAccountPass(identifier string, registration *accountRegistration, pass *accountPass) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accounts[identifier] != registration || registration.active != pass {
		return
	}
	delete(s.queuedAt, identifier)
	delete(s.startedAt, identifier)
	if registration.pending != nil && !s.stopped {
		next := registration.pending
		registration.pending = nil
		delete(s.pending, identifier)
		if next.wake {
			delete(s.manual, identifier)
		}
		s.startAccountPassLocked(identifier, registration, next)
		return
	}
	registration.active, registration.pending = nil, nil
	delete(s.pending, identifier)
	delete(s.manual, identifier)
	s.running[identifier] = false
}
