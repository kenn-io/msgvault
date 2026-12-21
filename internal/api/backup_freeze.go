package api

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/pack"
)

// backupFreezeWatchdogTimeout bounds how long a backup freeze may hold the
// operation gate without a matching End call. A crashed or hung backup
// subprocess would otherwise wedge the daemon's gate forever; the watchdog
// auto-releases the gate and logs at error level so the daemon self-heals.
// Allow Kit's 51 five-second checkpoint busy waits plus retry backoff and cleanup.
const backupFreezeWatchdogTimeout = 5 * time.Minute

// backupFreezeQuiesceTimeout bounds how long Begin waits for daemon-owned
// readers outside the operation gate, such as analytics cache builds and
// in-flight API reads, to stop. Stopping is a context cancellation and a lock
// or drain wait, so a reader still running after this long is reported to the
// backup instead of waited for.
const backupFreezeQuiesceTimeout = 30 * time.Second

// backupFreezeReadGraceTimeout bounds how long Begin lets in-flight API reads
// finish on their own before canceling their contexts. Short interactive reads
// complete undisturbed while slow queries are interrupted promptly instead of
// blocking the WAL checkpoint.
const backupFreezeReadGraceTimeout = 5 * time.Second

// maxReportedBlockingReaders bounds how many blocking API reads are listed in
// one backup_readers_busy error message.
const maxReportedBlockingReaders = 5

// errBackupFreezeCanceled is the cancellation cause supplied when a backup
// freeze interrupts an in-flight API read or background snapshot refresh so it
// releases its SQLite read mark before the WAL checkpoint starts.
var errBackupFreezeCanceled = errors.New("canceled by backup freeze")

const (
	backupFreezeBeginPath = "/api/v1/backup/freeze/begin"
	backupFreezeEndPath   = "/api/v1/backup/freeze/end"
)

// backupFreezeState tracks the single active backup freeze window, if any.
// The backup subprocess calls Begin, checkpoints and pins its own SQLite
// session, then calls End; the daemon's operation gate stays held across that
// window. Attachment capture runs after the gate is released and may overlap
// daemon-owned attachment maintenance.
type backupFreezeState struct {
	mu sync.Mutex
	// active is set as soon as Begin reserves the window, before the
	// (possibly blocking) gate acquisition completes, so a concurrent second
	// Begin is rejected immediately instead of racing to acquire the gate.
	active   bool
	token    string
	release  func()
	watchdog *time.Timer
}

// backupFreezeLocalAddrs enumerates this machine's interface addresses.
// Package var so tests can stub the interface list.
var backupFreezeLocalAddrs = net.InterfaceAddrs

// isSameHostRequest reports whether r originated on this machine: from a
// loopback address, or from an address assigned to one of this host's own
// interfaces. The second case matters because backup create's freeze
// subprocess dials the daemon's configured bind address — a daemon bound to
// a specific non-loopback address (a NAS bound to its LAN IP) sees
// same-host connections arrive with that address as the source, not
// loopback. Uses r.RemoteAddr, never forwarded-for headers, so a remote
// client cannot spoof it; freeze handlers additionally require API auth.
func isSameHostRequest(r *http.Request) bool {
	if isLoopbackRequest(r) {
		return true
	}
	ip := net.ParseIP(clientIP(r))
	if ip == nil {
		return false
	}
	addrs, err := backupFreezeLocalAddrs()
	if err != nil {
		return false
	}
	for _, addr := range addrs {
		var ifIP net.IP
		switch a := addr.(type) {
		case *net.IPNet:
			ifIP = a.IP
		case *net.IPAddr:
			ifIP = a.IP
		}
		if ifIP != nil && ifIP.Equal(ip) {
			return true
		}
	}
	return false
}

type backupFreezeBeginResponse struct {
	Token string `json:"token"`
}

type backupFreezeEndRequest struct {
	Token string `json:"token"`
}

type backupFreezeEndResponse struct{}

// handleBackupFreezeBegin opens a backup freeze window: it acquires the
// daemon's operation gate itself (the gate middleware exempts this path; see
// operationGateExemptPaths), stops daemon readers that bypass the gate
// through backupQuiesce, and returns a token identifying the window. If those
// readers do not stop in time, Begin releases the gate and fails with
// backup_readers_busy naming them, so the backup never starts a checkpoint
// they would block. The caller must present the token to End. A second Begin
// while a freeze is already active is rejected without touching the gate.
func (s *Server) handleBackupFreezeBegin(w http.ResponseWriter, r *http.Request) {
	if s.requestAuthentication(r).Mode != AuthModeCaller && (!isSameHostRequest(r) || !s.apiRequestAuthorized(r)) {
		writeError(w, http.StatusNotFound, "not_found", "No route matches "+r.Method+" "+r.URL.Path)
		return
	}

	state := &s.backupFreeze
	state.mu.Lock()
	if state.active {
		state.mu.Unlock()
		writeError(w, http.StatusConflict, "backup_freeze_active", "a backup freeze is already active")
		return
	}
	state.active = true
	state.mu.Unlock()

	// Bound the gate wait the same way the generic gate middleware does
	// (beginGateWorkBounded): without this, a raw, unbounded request context
	// would let this call queue indefinitely behind a long-running holder
	// instead of failing fast with the gate-busy response.
	gateCtx, cancel := context.WithTimeout(r.Context(), operationGateWaitLimit)
	defer cancel()
	done, ok := s.beginLabeledOperationGateWork(gateCtx, "backup freeze")
	if !ok {
		state.mu.Lock()
		state.active = false
		state.mu.Unlock()
		writeOperationGateBusy(w, r, s.operationGate)
		return
	}

	quiesceCtx, cancelQuiesce := context.WithTimeout(r.Context(), backupFreezeQuiesceTimeout)
	var cleanups []func()
	runCleanups := func() {
		for _, cleanup := range slices.Backward(cleanups) {
			cleanup()
		}
	}
	failQuiesce := func(err error) {
		cancelQuiesce()
		runCleanups()
		done()
		state.mu.Lock()
		state.active = false
		state.mu.Unlock()
		s.logger.Warn("backup freeze could not stop daemon archive readers", "error", err)
		writeError(w, http.StatusServiceUnavailable, "backup_readers_busy", err.Error())
	}

	resumeIdentity, err := s.identityRefresh.pause(quiesceCtx, s)
	if err != nil {
		failQuiesce(err)
		return
	}
	cleanups = append(cleanups, resumeIdentity)

	if s.backupQuiesce != nil {
		resume, err := s.backupQuiesce(quiesceCtx)
		if err != nil {
			failQuiesce(err)
			return
		}
		cleanups = append(cleanups, resume)
	}

	resumeAPIReads, err := s.backupReads.pause(quiesceCtx, backupFreezeReadGraceTimeout, s.clockNow, s.logger)
	if err != nil {
		failQuiesce(err)
		return
	}
	cleanups = append(cleanups, resumeAPIReads)

	resumeStats, err := s.statsSnapshots.pause(quiesceCtx, "stats refresh")
	if err != nil {
		failQuiesce(err)
		return
	}
	cleanups = append(cleanups, resumeStats)

	resumeVirtualAccounts, err := s.virtualAccountSnapshots.pause(quiesceCtx, "virtual account catalog refresh")
	if err != nil {
		failQuiesce(err)
		return
	}
	cleanups = append(cleanups, resumeVirtualAccounts)
	cancelQuiesce()

	release := func() {
		runCleanups()
		done()
	}

	token := pack.NewPackID()
	state.mu.Lock()
	state.token = token
	state.release = release
	state.watchdog = time.AfterFunc(backupFreezeWatchdogTimeout, func() {
		s.releaseBackupFreezeOnWatchdog(token)
	})
	state.mu.Unlock()

	writeJSON(w, http.StatusOK, backupFreezeBeginResponse{Token: token})
}

// handleBackupFreezeEnd closes a backup freeze window opened by Begin,
// releasing the operation gate. An unknown or expired token (e.g. one whose
// window the watchdog already auto-released) is rejected: the caller's
// backup must fail rather than silently proceed unfrozen.
func (s *Server) handleBackupFreezeEnd(w http.ResponseWriter, r *http.Request) {
	if s.requestAuthentication(r).Mode != AuthModeCaller && (!isSameHostRequest(r) || !s.apiRequestAuthorized(r)) {
		writeError(w, http.StatusNotFound, "not_found", "No route matches "+r.Method+" "+r.URL.Path)
		return
	}

	var req backupFreezeEndRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !requireSingleJSONValue(w, dec, "invalid_request") {
		return
	}

	release, ok := s.clearBackupFreeze(req.Token)
	if !ok {
		writeError(w, http.StatusBadRequest, "backup_freeze_not_active",
			"no active backup freeze with that token")
		return
	}
	if release != nil {
		release()
	}
	writeJSON(w, http.StatusOK, backupFreezeEndResponse{})
}

// releaseBackupFreezeOnWatchdog fires when a backup freeze outlives
// backupFreezeWatchdogTimeout without a matching End call — e.g. because the
// backup subprocess crashed. It releases the operation gate so the daemon
// does not stay wedged, and logs at error level for operator visibility.
func (s *Server) releaseBackupFreezeOnWatchdog(token string) {
	release, ok := s.clearBackupFreeze(token)
	if !ok {
		// End already ran (or a prior watchdog fire already handled this
		// token); nothing to release.
		return
	}
	if release != nil {
		release()
	}
	s.logger.Error("backup freeze watchdog fired; releasing operation gate", "token", token)
}

// clearBackupFreeze clears freeze state for token, if it is the active
// freeze's token, stopping the watchdog and returning the gate release
// function to invoke. Both End and the watchdog call this, so whichever
// runs first wins the race and the other observes no active freeze.
func (s *Server) clearBackupFreeze(token string) (func(), bool) {
	state := &s.backupFreeze
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.active || token == "" || token != state.token {
		return nil, false
	}
	if state.watchdog != nil {
		state.watchdog.Stop()
	}
	release := state.release
	state.active = false
	state.token = ""
	state.release = nil
	state.watchdog = nil
	return release, true
}

// backupReadGate tracks in-flight HTTP API reads that bypass the serial
// operation gate and holds new ones while a backup freeze is active.
// Its zero value is ready for use.
type backupReadGate struct {
	mu          sync.Mutex
	frozen      bool
	frozenSince time.Time
	unfrozen    chan struct{}
	drained     chan struct{}
	nextID      uint64
	active      map[uint64]*activeAPIRead
}

type activeAPIRead struct {
	id        uint64
	method    string
	path      string
	startedAt time.Time
	cancel    context.CancelCauseFunc
}

// enter admits one API read, waiting up to waitLimit while a backup freeze is
// active. On admission it returns a cancellable child context and a finish
// function that must be deferred so the reader is untracked on return or panic.
func (g *backupReadGate) enter(
	ctx context.Context,
	method string,
	path string,
	waitLimit time.Duration,
	now func() time.Time,
) (readCtx context.Context, finish func(), busy bool, ctxErr error) {
	var waitTimer *time.Timer
	var waitCh <-chan time.Time
	defer func() {
		if waitTimer != nil {
			waitTimer.Stop()
		}
	}()

	for {
		g.mu.Lock()
		if !g.frozen {
			g.nextID++
			id := g.nextID
			readCtx, cancel := context.WithCancelCause(ctx)
			if g.active == nil {
				g.active = make(map[uint64]*activeAPIRead)
			}
			g.active[id] = &activeAPIRead{
				id:        id,
				method:    method,
				path:      path,
				startedAt: now(),
				cancel:    cancel,
			}
			g.mu.Unlock()
			var once sync.Once
			finish := func() {
				once.Do(func() {
					cancel(nil)
					g.mu.Lock()
					delete(g.active, id)
					if g.frozen && len(g.active) == 0 && g.drained != nil {
						close(g.drained)
						g.drained = nil
					}
					g.mu.Unlock()
				})
			}
			return readCtx, finish, false, nil
		}
		unfrozen := g.unfrozen
		g.mu.Unlock()

		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if waitTimer == nil {
			if waitLimit <= 0 {
				return nil, nil, true, nil
			}
			waitTimer = time.NewTimer(waitLimit)
			waitCh = waitTimer.C
		}
		select {
		case <-unfrozen:
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
		case <-waitCh:
			return nil, nil, true, nil
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		}
	}
}

// pause blocks new API reads, waits up to grace for in-flight reads to finish
// cleanly, then cancels any remaining in-flight reads and waits for them to
// exit within ctx. If any reader is still active when ctx ends, pause unblocks
// waiting reads and returns an error naming the blocking request path(s) and age.
func (g *backupReadGate) pause(
	ctx context.Context,
	grace time.Duration,
	now func() time.Time,
	logger *slog.Logger,
) (func(), error) {
	g.mu.Lock()
	g.frozen = true
	g.frozenSince = now()
	g.unfrozen = make(chan struct{})
	var drained chan struct{}
	if len(g.active) > 0 {
		drained = make(chan struct{})
		g.drained = drained
	}
	g.mu.Unlock()

	var once sync.Once
	unfreeze := func() {
		once.Do(func() {
			g.mu.Lock()
			if g.frozen {
				g.frozen = false
				g.frozenSince = time.Time{}
				if g.unfrozen != nil {
					close(g.unfrozen)
					g.unfrozen = nil
				}
				g.drained = nil
			}
			g.mu.Unlock()
		})
	}

	if drained == nil {
		return unfreeze, nil
	}

	if deadline, ok := ctx.Deadline(); ok && grace > 0 {
		if remaining := time.Until(deadline); remaining <= 0 {
			err := g.blockingReadersError(now(), ctx.Err())
			unfreeze()
			return nil, err
		} else if half := remaining / 2; half < grace {
			grace = half
		}
	}

	if grace > 0 {
		graceTimer := time.NewTimer(grace)
		select {
		case <-drained:
			graceTimer.Stop()
			return unfreeze, nil
		case <-ctx.Done():
			graceTimer.Stop()
			if g.isDrained() {
				return unfreeze, nil
			}
			err := g.blockingReadersError(now(), ctx.Err())
			unfreeze()
			return nil, err
		case <-graceTimer.C:
		}
	}

	if g.cancelActive(now(), logger) {
		return unfreeze, nil
	}

	select {
	case <-drained:
		return unfreeze, nil
	default:
	}

	select {
	case <-drained:
		return unfreeze, nil
	case <-ctx.Done():
		if g.isDrained() {
			return unfreeze, nil
		}
		err := g.blockingReadersError(now(), ctx.Err())
		unfreeze()
		return nil, err
	}
}

func (g *backupReadGate) isDrained() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.active) == 0
}

// cancelActive cancels every currently active API read and reports whether no
// active reads remain.
func (g *backupReadGate) cancelActive(now time.Time, logger *slog.Logger) bool {
	g.mu.Lock()
	if len(g.active) == 0 {
		g.mu.Unlock()
		return true
	}
	readers := make([]*activeAPIRead, 0, len(g.active))
	for _, r := range g.active {
		readers = append(readers, r)
	}
	g.mu.Unlock()

	for _, r := range readers {
		if logger != nil {
			logger.Warn("canceling in-flight API read for backup freeze",
				"method", r.method,
				pathKey, r.path,
				"age", formatReaderAge(now.Sub(r.startedAt)),
			)
		}
		r.cancel(errBackupFreezeCanceled)
	}
	return false
}

func (g *backupReadGate) blockingReadersError(now time.Time, cause error) error {
	g.mu.Lock()
	readers := make([]*activeAPIRead, 0, len(g.active))
	for _, r := range g.active {
		readers = append(readers, r)
	}
	g.mu.Unlock()

	if len(readers) == 0 {
		return fmt.Errorf("in-flight API reads did not stop: %w", cause)
	}
	slices.SortFunc(readers, func(a, b *activeAPIRead) int {
		if c := a.startedAt.Compare(b.startedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	shown := min(len(readers), maxReportedBlockingReaders)
	parts := make([]string, 0, shown)
	for _, r := range readers[:shown] {
		parts = append(parts, fmt.Sprintf("%s %s (running for %s)",
			r.method, r.path, formatReaderAge(now.Sub(r.startedAt))))
	}
	extra := ""
	if len(readers) > shown {
		extra = fmt.Sprintf(" (+%d more)", len(readers)-shown)
	}
	noun := "read"
	if len(readers) > 1 {
		noun = "reads"
	}
	return fmt.Errorf("in-flight API %s did not stop: %s%s: %w",
		noun, strings.Join(parts, ", "), extra, cause)
}

func (g *backupReadGate) frozenSinceTime() (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.frozen {
		return time.Time{}, false
	}
	return g.frozenSince, true
}

func formatReaderAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d >= time.Second {
		return d.Round(time.Second).String()
	}
	return d.Round(time.Millisecond).String()
}
