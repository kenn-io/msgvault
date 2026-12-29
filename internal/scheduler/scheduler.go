// Package scheduler provides cron-based scheduling for automated email sync.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/netresearch/go-cron"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/cronexpr"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/syncerr"
)

// SyncFunc is the callback invoked when a scheduled sync should run.
// It receives the account email and should perform incremental sync + cache build.
type SyncFunc func(ctx context.Context, email string) error

type WorkTracker interface {
	BeginWork() (func(), bool)
	BeginWorkContext(ctx context.Context) (func(), bool)
}

// LabeledWorkTracker lets the scheduler identify the job holding the gate.
type LabeledWorkTracker interface {
	BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool)
}

// YieldChecker is optionally implemented by work trackers that can report a
// waiter the running job should yield to. Scheduled jobs are resumable, so
// they step aside rather than block an interactive command for their whole
// runtime.
type YieldChecker interface {
	ShouldYield() bool
}

// ErrYieldedToWaiter is the cancellation cause set when a scheduled job is
// interrupted to let a waiting operation acquire the work gate.
var ErrYieldedToWaiter = jobctx.ErrYieldedToWaiter

// ErrReschedule asks the scheduler to run another bounded pass after queued
// work. It does not record a job failure or wait for the next cron tick.
var ErrReschedule = errors.New("scheduled job has more work")

// RescheduleError asks for another bounded pass like ErrReschedule and also
// records Err as the run's failure.
type RescheduleError struct{ Err error }

func (e *RescheduleError) Error() string { return e.Err.Error() }

func (e *RescheduleError) Unwrap() []error { return []error{ErrReschedule, e.Err} }

// ErrDeferUntilNextTrigger finishes this attempt without requesting a continuation,
// even when the run was asked to yield. Failures joined with it are recorded.
// An already accepted trigger still runs its pending follow-up.
var ErrDeferUntilNextTrigger = errors.New("scheduled job deferred until next trigger")

// yieldPollInterval is how often a running scheduled job checks for waiters.
const yieldPollInterval = 5 * time.Second

// AccountStatus represents the sync status of a scheduled account.
type AccountStatus struct {
	Email     string    `json:"email"`
	Running   bool      `json:"running"`
	LastRun   time.Time `json:"last_run,omitzero"`
	NextRun   time.Time `json:"next_run"`
	Schedule  string    `json:"schedule"`
	LastError string    `json:"last_error,omitempty"`
	// Queued reports a run waiting for the daemon operation gate since QueuedAt.
	Queued   bool      `json:"queued,omitempty"`
	QueuedAt time.Time `json:"queued_at,omitzero"`
	// Pending reports a follow-up run requested while the current run was
	// executing or yielded; it queues when the current run finishes.
	Pending bool `json:"pending,omitempty"`
	// StartedAt is when the current run began executing (after the gate).
	StartedAt time.Time `json:"started_at,omitzero"`
}

type Job struct {
	Name     string
	Schedule string
	Run      func(context.Context) error
	// MaxStartDelay skips a scheduled run whose callback starts more than this
	// long after its slot, for example after the computer wakes from sleep. The
	// next slot runs as usual. Time spent waiting for the work gate does not
	// count, and manual runs are unaffected. Zero allows any delay.
	MaxStartDelay time.Duration
	// Preemptible permits cancellation for another scheduled job. Enable only
	// when the job can resume from persisted progress after cancellation.
	Preemptible bool
	// CooperativePreemption leaves the context live after a waiter requests a
	// yield, so the job can finish its current bounded request. MaxRuntime still applies.
	CooperativePreemption bool
	// MaxRuntime bounds a pass after it acquires the gate. On expiry the
	// scheduler queues a follow-up only if the pass committed progress or
	// newly retained output for an unfinished unit (see jobctx). Otherwise
	// expiry reports an error and waits for the next trigger. An already
	// accepted trigger still runs its pending follow-up.
	// Enable only for jobs that can resume committed progress. Zero disables it.
	MaxRuntime time.Duration
	// Interval runs the job every whole number of seconds instead of on a cron
	// Schedule. It is for internal maintenance; set exactly one of the two.
	Interval time.Duration
	// Background runs wait for the work gate without counting as queued work,
	// so they never ask a preemptible holder to yield. Use it for frequent
	// maintenance that can wait behind a long run.
	Background bool
}

type JobStatus struct {
	Name      string    `json:"name"`
	Running   bool      `json:"running"`
	LastRun   time.Time `json:"last_run,omitzero"`
	NextRun   time.Time `json:"next_run"`
	Schedule  string    `json:"schedule"`
	LastError string    `json:"last_error,omitempty"`
	Queued    bool      `json:"queued,omitempty"`
	QueuedAt  time.Time `json:"queued_at,omitzero"`
	Pending   bool      `json:"pending,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// Scheduler manages cron-based email sync scheduling.
type Scheduler struct {
	onCompletion            func()
	cron                    *cron.Cron
	syncFunc                SyncFunc
	logger                  *slog.Logger
	work                    WorkTracker
	accountPreemptionPolicy func(string) bool
	runWrapper              func(func(context.Context) error) func(context.Context) error
	accountWakeSync         SyncFunc
	accounts                map[string]*accountRegistration
	yieldPollInterval       time.Duration
	preemptAfter            time.Duration

	mu        sync.RWMutex
	jobs      map[string]cron.EntryID // email -> cron entry ID
	schedules map[string]string       // email -> cron expression
	running   map[string]bool         // email -> currently syncing
	lastRun   map[string]time.Time    // email -> last successful run
	lastErr   map[string]error        // email -> last error
	queuedAt  map[string]time.Time    // email -> when a run began waiting for the gate
	pending   map[string]bool         // email -> follow-up requested by a tick or yield
	manual    map[string]bool         // accepted manual run
	startedAt map[string]time.Time    // email -> current run began executing

	genericJobs        map[string]cron.EntryID
	genericSchedules   map[string]string
	genericRunning     map[string]bool
	genericLastRun     map[string]time.Time
	genericLastErr     map[string]error
	genericFuncs       map[string]func(context.Context) error
	genericPreemptible map[string]bool
	genericCooperative map[string]bool
	genericMaxRuntime  map[string]time.Duration
	genericBackground  map[string]bool
	genericAfterSync   map[string]bool
	genericQueuedAt    map[string]time.Time
	genericPending     map[string]bool
	genericStartedAt   map[string]time.Time
	genericManual      map[string]bool
	genericNextManual  map[string]bool
	// genericContinue marks a queued follow-up that only resumes a yield or
	// reschedule; a tick or request merged into it clears the mark.
	genericContinue map[string]bool

	// queuedRuns counts runs blocked waiting for the work gate.
	queuedRuns int

	visualPostSync    func(context.Context) error
	visualPostRunning bool
	visualPostPending bool

	embedCtx    context.Context
	cancelEmbed context.CancelCauseFunc
	ctx         context.Context    // cancelled on Stop
	cancel      context.CancelFunc // cancels ctx
	wg          sync.WaitGroup     // tracks running sync goroutines
	started     bool               // true after Start(), false after Stop()
	stopped     bool               // true after Stop()
}

// SetVisualPostSyncJob installs the independently consented visual lane's
// bounded post-sync pass. Nil disables the hook.
func (s *Scheduler) SetVisualPostSyncJob(run func(context.Context) error) {
	s.mu.Lock()
	s.visualPostSync = run
	s.mu.Unlock()
}

// WithCompletion sets the callback for successful manually requested runs.
func (s *Scheduler) WithCompletion(completion func()) *Scheduler {
	s.onCompletion = completion
	return s
}

// New creates a new Scheduler with the given sync callback.
func New(syncFunc SyncFunc) *Scheduler {
	ctx, cancel := context.WithCancel(context.Background())
	embedCtx, cancelEmbed := context.WithCancelCause(ctx)
	return &Scheduler{
		embedCtx:           embedCtx,
		cancelEmbed:        cancelEmbed,
		cron:               cron.New(cron.WithParser(cronexpr.Parser)),
		accounts:           make(map[string]*accountRegistration),
		syncFunc:           syncFunc,
		logger:             slog.Default(),
		yieldPollInterval:  yieldPollInterval,
		preemptAfter:       preemptAfter,
		jobs:               make(map[string]cron.EntryID),
		schedules:          make(map[string]string),
		running:            make(map[string]bool),
		lastRun:            make(map[string]time.Time),
		lastErr:            make(map[string]error),
		queuedAt:           make(map[string]time.Time),
		pending:            make(map[string]bool),
		startedAt:          make(map[string]time.Time),
		manual:             make(map[string]bool),
		genericJobs:        make(map[string]cron.EntryID),
		genericSchedules:   make(map[string]string),
		genericRunning:     make(map[string]bool),
		genericLastRun:     make(map[string]time.Time),
		genericLastErr:     make(map[string]error),
		genericFuncs:       make(map[string]func(context.Context) error),
		genericPreemptible: make(map[string]bool),
		genericCooperative: make(map[string]bool),
		genericMaxRuntime:  make(map[string]time.Duration),
		genericBackground:  make(map[string]bool),
		genericAfterSync:   make(map[string]bool),
		genericQueuedAt:    make(map[string]time.Time),
		genericPending:     make(map[string]bool),
		genericStartedAt:   make(map[string]time.Time),
		genericManual:      make(map[string]bool),
		genericNextManual:  make(map[string]bool),
		genericContinue:    make(map[string]bool),
		ctx:                ctx,
		cancel:             cancel,
	}
}

// WithRunWrapper wraps every account sync and job run as it starts. Set it
// before Start.
func (s *Scheduler) WithRunWrapper(wrap func(func(context.Context) error) func(context.Context) error) *Scheduler {
	s.runWrapper = wrap
	return s
}

// wrapRun applies the run wrapper, if any.
func (s *Scheduler) wrapRun(run func(context.Context) error) func(context.Context) error {
	if s.runWrapper == nil {
		return run
	}
	return s.runWrapper(run)
}

// WithLogger sets the logger for the scheduler.
func (s *Scheduler) WithLogger(logger *slog.Logger) *Scheduler {
	s.logger = logger
	return s
}

func (s *Scheduler) WithWorkTracker(tracker WorkTracker) *Scheduler {
	s.work = tracker
	return s
}

// WithYieldPollInterval sets how often a running job checks for waiters.
// Tests outside this package use it to avoid the real five-second wait.
func (s *Scheduler) WithYieldPollInterval(interval time.Duration) *Scheduler {
	s.yieldPollInterval = interval
	return s
}

// WithAccountPreemptionPolicy reports whether an account sync can safely
// yield to other scheduled work. When unset, account syncs remain preemptible.
func (s *Scheduler) WithAccountPreemptionPolicy(policy func(string) bool) *Scheduler {
	s.mu.Lock()
	s.accountPreemptionPolicy = policy
	s.mu.Unlock()
	return s
}

// AddAccount schedules sync for an account using the given cron expression.
// Returns an error if the cron expression is invalid.
func (s *Scheduler) AddAccount(email, cronExpr string) error {
	if err := ValidateCronExpr(cronExpr); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Remove existing schedule if present
	if entryID, exists := s.jobs[email]; exists {
		s.cron.Remove(entryID)
		delete(s.jobs, email)
		delete(s.schedules, email)
	}

	// Capture registration identity, fencing callbacks from old schedules.
	registration := &accountRegistration{}
	entryID, err := s.cron.AddFunc(cronExpr, func() {
		s.onAccountRegistrationTick(email, registration)
	})
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", cronExpr, err)
	}

	s.retireAccountLocked(email)
	s.accounts[email] = registration
	s.jobs[email] = entryID
	s.schedules[email] = cronExpr
	s.logger.Info("scheduled sync",
		"email", email,
		"schedule", cronExpr,
		"next_run", s.nextRun(entryID))

	return nil
}

// onAccountTick handles one cron firing for an account. A tick that finds
// the ordinary run still waiting for the gate is redundant. A tick during
// provider work or a strict wake pass retains one ordinary follow-up.
func (s *Scheduler) onAccountTick(email string) {
	s.mu.RLock()
	registration := s.accounts[email]
	s.mu.RUnlock()
	s.onAccountRegistrationTick(email, registration)
}

// coalesceTickLocked records a tick that arrived while its job was active.
// A queued run keeps its original queue time. The caller holds s.mu.
// It reports whether a new follow-up run was recorded; false means an
// existing run or follow-up already covers the request.
func (s *Scheduler) coalesceTickLocked(kind, name string, queuedAt map[string]time.Time, pending map[string]bool) bool {
	if _, queued := queuedAt[name]; queued {
		s.logger.Debug("scheduled tick dropped: previous run is still waiting to start", kind, name)
		return false
	}
	if pending[name] {
		return false
	}
	pending[name] = true
	s.logger.Info("scheduled sync skipped: previous run still active; queued one follow-up run", kind, name)
	return true
}

// AddAccountsFromConfig adds all enabled accounts from the config.
// Returns the number of accounts scheduled and any errors encountered.
func (s *Scheduler) AddAccountsFromConfig(cfg *config.Config) (int, []error) {
	var errors []error
	scheduled := 0

	for _, acc := range cfg.ScheduledAccounts() {
		if err := s.AddAccount(acc.Email, acc.Schedule); err != nil {
			errors = append(errors, fmt.Errorf("%s: %w", acc.Email, err))
		} else {
			scheduled++
		}
	}

	return scheduled, errors
}

func (s *Scheduler) AddJob(job Job) error {
	if job.Interval == 0 && job.Schedule != "" {
		if err := ValidateCronExpr(job.Schedule); err != nil {
			return err
		}
	}
	return s.addJob(job, false)
}

// addJob registers job. An indexing job may have no schedule and also says
// whether it runs after each successful sync.
func (s *Scheduler) addJob(job Job, afterSync bool) error {
	if job.MaxStartDelay < 0 {
		return errors.New("job start delay limit must be non-negative")
	}
	if job.MaxRuntime < 0 {
		return errors.New("job runtime budget must be non-negative")
	}
	if job.Name == "" || job.Run == nil {
		return errors.New("job name and run function are required")
	}
	callback := cron.FuncJobWithContext(func(ctx context.Context) {
		if info, ok := cron.RunInfoFromContext(ctx); ok && job.MaxStartDelay > 0 {
			// Round(0) drops the slot's monotonic reading, which can exclude
			// time the computer spent asleep.
			if delay := time.Since(info.ScheduledTime.Round(0)); delay > job.MaxStartDelay {
				s.logger.Info("scheduled job skipped: started too long after its slot",
					"job", job.Name, "slot", info.ScheduledTime,
					"delay", delay, "max_start_delay", job.MaxStartDelay)
				return
			}
		}
		s.onJobTick(job.Name)
	})
	var entryID cron.EntryID
	schedule := job.Schedule
	if job.Interval != 0 {
		// Interval is a typed field so configured schedule strings can never
		// select it; they always pass the five-field cron validator below.
		if job.Schedule != "" {
			return errors.New("job must set either a schedule or an interval, not both")
		}
		if job.Interval < time.Second || job.Interval%time.Second != 0 {
			return fmt.Errorf("invalid job interval %s: use positive whole seconds", job.Interval)
		}
		var err error
		entryID, err = s.cron.ScheduleJob(cron.Every(job.Interval), callback)
		if err != nil {
			return fmt.Errorf("schedule job every %s: %w", job.Interval, err)
		}
		schedule = "@every " + job.Interval.String()
	} else if job.Schedule != "" {
		var err error
		entryID, err = s.cron.AddJob(job.Schedule, callback)
		if err != nil {
			return fmt.Errorf("invalid cron expression %q: %w", job.Schedule, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, exists := s.genericJobs[job.Name]; exists {
		s.cron.Remove(old)
		delete(s.genericJobs, job.Name)
	}
	if schedule != "" {
		s.genericJobs[job.Name] = entryID
	}
	s.genericSchedules[job.Name] = schedule
	s.genericFuncs[job.Name] = job.Run
	s.genericPreemptible[job.Name] = job.Preemptible
	s.genericCooperative[job.Name] = job.CooperativePreemption
	s.genericMaxRuntime[job.Name] = job.MaxRuntime
	s.genericBackground[job.Name] = job.Background
	s.genericAfterSync[job.Name] = afterSync
	if schedule != "" {
		s.logger.Info("scheduled job", "job", job.Name, "schedule", schedule, "next_run", s.nextRun(entryID))
	}
	return nil
}

// RemoveJob removes a generic job's cron entry and callable registration.
// An invocation already running is allowed to finish under the normal work
// gate; no future cron or manual invocation can start after removal returns.
func (s *Scheduler) RemoveJob(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entryID, exists := s.genericJobs[name]; exists {
		s.cron.Remove(entryID)
	}
	delete(s.genericJobs, name)
	delete(s.genericSchedules, name)
	delete(s.genericFuncs, name)
	delete(s.genericManual, name)
	delete(s.genericNextManual, name)
	delete(s.genericPreemptible, name)
	delete(s.genericCooperative, name)
	delete(s.genericMaxRuntime, name)
	delete(s.genericBackground, name)
	delete(s.genericAfterSync, name)
	delete(s.genericLastRun, name)
	delete(s.genericLastErr, name)
	if s.genericPending[name] {
		s.logger.Warn("scheduled job follow-up dropped without running",
			"job", name, "reason", "job removed")
		delete(s.genericPending, name)
	}
	s.logger.Info("removed scheduled job", "job", name)
}

// RemoveAccount removes the schedule for an account.
func (s *Scheduler) RemoveAccount(email string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retireAccountLocked(email)
	delete(s.manual, email)

	if entryID, exists := s.jobs[email]; exists {
		s.cron.Remove(entryID)
		delete(s.jobs, email)
		delete(s.schedules, email)
		s.logger.Info("removed schedule", "email", email)
	}
	delete(s.pending, email)
}

// Indexing job names, shared by registration, status reporting, and the
// operation gate's holder label.
const embedJobName = jobctx.ScheduledEmbeddingLabel

// indexingPassRuntime bounds each automatic indexing pass. A pass that saved
// progress, or newly kept provider output for an unfinished unit, queues one
// continuation behind any waiting work.
const indexingPassRuntime = 5 * time.Minute

var errEmbeddingOff = errors.New("search by meaning is off; choose Turn on in Settings to build its index")

// EmbeddingContext stops a manual build even if it is still waiting for the archive.
func (s *Scheduler) EmbeddingContext(ctx context.Context) (context.Context, func()) {
	s.mu.RLock()
	lifetime := s.embedCtx
	s.mu.RUnlock()
	return embeddingContext(ctx, lifetime)
}

func embeddingContext(ctx, lifetime context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(lifetime, func() { cancel(context.Cause(lifetime)) })
	if lifetime.Err() != nil {
		cancel(context.Cause(lifetime))
	}
	return ctx, func() { stop(); cancel(nil) }
}

// SetEmbedJob registers the embed job on a cron schedule. If schedule
// is empty, no cron entry is created (the job can still run after each
// successful sync when runAfterSync is true). Replacing a previously-set
// job removes the old cron entry. Passing nil clears any existing job.
// A schedule rejected by ValidateCronExpr leaves the previous job in place.
func (s *Scheduler) SetEmbedJob(job *EmbedJob, schedule string, runAfterSync bool) error {
	s.mu.Lock()
	if job == nil {
		s.cancelEmbed(errEmbeddingOff)
	} else if s.embedCtx.Err() != nil {
		s.embedCtx, s.cancelEmbed = context.WithCancelCause(s.ctx)
	}
	lifetime := s.embedCtx
	s.mu.Unlock()

	var run func(context.Context) error
	maxRuntime := indexingPassRuntime
	if job != nil {
		run = func(ctx context.Context) error {
			ctx, finish := embeddingContext(ctx, lifetime)
			defer finish()
			err := job.Run(ctx)
			if errors.Is(context.Cause(ctx), errEmbeddingOff) {
				return ErrDeferUntilNextTrigger
			}
			return err
		}
		// Keep the usual pass limit for the default remote configuration.
		// Other configurations need room for every request in a split batch.
		if job.RequestTimeout > 0 && (job.RequestTimeout != 30*time.Second || job.BatchSize != 32) {
			const maxDuration = time.Duration(1<<63 - 1)
			batchSize := int64(max(1, job.BatchSize))
			if batchSize > int64(maxDuration)/2+1 {
				maxRuntime = maxDuration
			} else {
				requests := (batchSize-1)*2 + 1
				if job.RequestTimeout > maxDuration/time.Duration(requests) {
					maxRuntime = maxDuration
				} else {
					maxRuntime = max(maxRuntime, time.Duration(requests*int64(job.RequestTimeout)))
				}
			}
		}
	}
	return s.setIndexingJob(embedJobName, "embed", run, schedule, runAfterSync, maxRuntime)
}

// setIndexingJob registers an indexing job as a preemptible background job
// with a bounded pass. It waits for the gate without asking another holder
// to yield, and yields to waiting syncs after the usual grace period.
func (s *Scheduler) setIndexingJob(name, label string, run func(context.Context) error, schedule string, runAfterSync bool, maxRuntime time.Duration) error {
	if run == nil {
		s.mu.RLock()
		registered := s.genericFuncs[name] != nil
		s.mu.RUnlock()
		if registered {
			s.RemoveJob(name)
		}
		return nil
	}
	if schedule != "" {
		if err := ValidateCronExpr(schedule); err != nil {
			return fmt.Errorf("invalid %s cron expression %q: %w", label, schedule, err)
		}
	}
	return s.addJob(Job{
		Name: name, Schedule: schedule, Run: run,
		Preemptible: true, CooperativePreemption: true, Background: true, MaxRuntime: maxRuntime,
	}, runAfterSync)
}

// Start begins executing scheduled jobs.
func (s *Scheduler) Start() {
	s.mu.Lock()
	s.started = true
	s.stopped = false
	jobCount := len(s.jobs)
	s.mu.Unlock()

	s.cron.Start()
	s.logger.Info("scheduler started", "jobs", jobCount)
}

// IsRunning returns true if the scheduler has been started and not yet stopped.
func (s *Scheduler) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.started && !s.stopped
}

// Stop gracefully stops the scheduler, cancels running sync jobs, and waits
// for them to finish. Returns a context that is done when all work completes.
// Stop also waits for any post-sync embed passes that are in flight. Those
// passes receive the cancelled s.ctx and are expected to bail quickly.
func (s *Scheduler) Stop() context.Context {
	s.logger.Info("scheduler stopping")

	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()

	cronCtx := s.cron.Stop()
	s.cancel() // signal running syncs to stop

	done := make(chan struct{})
	go func() {
		<-cronCtx.Done()
		s.wg.Wait()
		close(done)
	}()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-done
		cancel()
	}()
	return ctx
}

// runAccountPass executes an already reserved account pass.
func (s *Scheduler) runAccountPass(email string, registration *accountRegistration, pass *accountPass) {
	defer s.wg.Done()
	defer s.finishAccountPass(email, registration, pass)

	done, ok := s.beginWork("scheduled sync of "+email, true)
	s.mu.Lock()
	valid := s.accounts[email] == registration && registration.active == pass && !s.stopped
	if !ok || !valid {
		if valid {
			delete(s.queuedAt, email)
		}
		s.mu.Unlock()
		if ok {
			done()
		} else {
			s.logger.Info("scheduled sync skipped: daemon is draining", "email", email)
		}
		return
	}
	delete(s.queuedAt, email)
	s.startedAt[email] = time.Now()
	run := s.syncFunc
	if pass.wake && s.accountWakeSync != nil {
		run = s.accountWakeSync
	}
	s.mu.Unlock()
	release := sync.OnceFunc(done)
	defer release()

	s.logger.Info("starting scheduled sync", "email", email)
	start := time.Now()

	s.mu.RLock()
	preemptionPolicy := s.accountPreemptionPolicy
	s.mu.RUnlock()
	preemptible := preemptionPolicy == nil || preemptionPolicy(email)
	runCtx, endRun := s.jobContext("sync "+email, preemptible, false, 0)
	err := s.wrapRun(func(ctx context.Context) error { return run(ctx, email) })(runCtx)
	endRun()
	yielded := yieldedToWaiter(runCtx) || jobctx.PreemptionRequested(runCtx)

	s.mu.Lock()
	if s.accounts[email] != registration || registration.active != pass {
		s.mu.Unlock()
		return
	}
	var completion func()
	if !pass.wake && (!yielded || jobctx.ErrorAfterYield(runCtx, err) != nil) {
		if err == nil && !yielded && !s.stopped && s.ctx.Err() == nil && s.manual[email] {
			completion = s.onCompletion
		}
		delete(s.manual, email)
	}
	if yielded {
		if callbackErr := jobctx.ErrorAfterYield(runCtx, err); callbackErr != nil {
			s.lastErr[email] = callbackErr
			logScheduledSyncError(s.logger, email, time.Since(start), callbackErr)
		}
		if _, scheduled := s.jobs[email]; scheduled {
			if !pass.wake || registration.pending == nil {
				registration.pending = &accountPass{wake: pass.wake}
				s.pending[email] = true
			}
		}
		s.logger.Info("scheduled sync yielded to a waiting operation; queued follow-up",
			"email", email,
			"duration", time.Since(start))
	} else if err != nil && err != ErrDeferUntilNextTrigger { //nolint:errorlint // Only a bare deferral is a clean no-work run.
		s.lastErr[email] = err
		logScheduledSyncError(s.logger, email, time.Since(start), err)
	} else {
		s.lastRun[email] = time.Now()
		s.lastErr[email] = nil
		s.logger.Info("scheduled sync completed",
			"email", email,
			"duration", time.Since(start))
	}
	s.mu.Unlock()
	if completion != nil {
		completion()
	}

	// Release the gate before post-sync jobs queue for it, so a sync that is
	// already waiting runs before the indexing this sync requests.
	release()
	if (err != nil && err != ErrDeferUntilNextTrigger) || yielded { //nolint:errorlint // Only a bare deferral is a clean no-work run.
		return
	}
	for _, name := range []string{embedJobName} {
		s.mu.RLock()
		afterSync := s.genericAfterSync[name]
		s.mu.RUnlock()
		if !afterSync {
			continue
		}
		if _, startErr := s.StartJob(name, false); startErr != nil {
			s.logger.Debug("post-sync job not started", "job", name, "error", startErr)
		}
	}
	s.startVisualPostSync()
}

// logScheduledSyncError keeps transient network failures below the error
// level while preserving other callback errors for scheduled account status.
func logScheduledSyncError(logger *slog.Logger, email string, duration time.Duration, err error) {
	if syncerr.IsTransientNetwork(err) {
		logger.Warn("scheduled sync skipped (transient network)",
			"email", email,
			"duration", duration,
			"error", err)
		return
	}
	logger.Error("scheduled sync failed",
		"email", email,
		"duration", duration,
		"error", err)
}

// startVisualPostSync queues hosted multimodal work after the source sync has
// committed. It deliberately does not wait in the sync goroutine: provider
// latency must never extend or fail an otherwise successful archive sync.
func (s *Scheduler) startVisualPostSync() {
	s.mu.Lock()
	if s.visualPostSync == nil || s.stopped {
		s.mu.Unlock()
		return
	}
	if s.visualPostRunning {
		// A sync finished while a pass is in flight; remember it so the
		// changes it committed are processed right after, instead of waiting
		// for the next sync or cron tick.
		s.visualPostPending = true
		s.mu.Unlock()
		return
	}
	run := s.visualPostSync
	s.visualPostRunning = true
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.visualPostRunning = false
			rerun := s.visualPostPending
			s.visualPostPending = false
			s.mu.Unlock()
			if rerun {
				s.startVisualPostSync()
			}
		}()
		done, ok := s.beginWork("post-sync multimodal indexing", true)
		if !ok {
			return
		}
		defer done()
		visualCtx, endVisual := s.jobContext("post-sync multimodal", true, false, 0)
		defer endVisual()
		err := run(visualCtx)
		if errors.Is(context.Cause(visualCtx), ErrYieldedToWaiter) {
			s.mu.Lock()
			s.visualPostPending = true
			s.mu.Unlock()
		} else if err != nil {
			s.logger.Error("post-sync multimodal pass failed", "error", err)
		}
	}()
}

// IsScheduled returns true if the account has been added to the scheduler.
func (s *Scheduler) IsScheduled(email string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, exists := s.jobs[email]
	return exists
}

// TriggerSync manually triggers a sync for an account (outside of schedule).
// Returns an error if a sync is already running, the account is not scheduled,
// or the scheduler has been stopped.
func (s *Scheduler) TriggerSync(email string, manual bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return errors.New("scheduler is stopped")
	}

	if _, exists := s.jobs[email]; !exists {
		return fmt.Errorf("account %s is not scheduled", email)
	}
	if s.running[email] {
		return fmt.Errorf("sync already running for %s", email)
	}

	s.manual[email] = manual
	s.startAccountPassLocked(email, s.accounts[email], &accountPass{})
	return nil
}

func (s *Scheduler) IsJobScheduled(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.genericJobs[name]
	return ok
}

// TriggerJob synchronously reserves and runs the named generic job. It is
// used by the cron scheduler (which fires jobs from its own goroutine with
// no gate held) and relies on running to completion before returning so
// lastRun/lastErr are recorded synchronously.
func (s *Scheduler) TriggerJob(name string) error {
	run, disp, err := s.reserveGenericJob(name, false, false)
	if err != nil {
		return err
	}
	if disp != JobStarted {
		return nil
	}
	return s.runJob(name, run)
}

// JobDisposition says what a manual trigger of a generic job did.
type JobDisposition string

const (
	// JobStarted: the job was idle and a run was started.
	JobStarted JobDisposition = "started"
	// JobPending: the job was running; one follow-up run was recorded. The
	// value matches the "pending" field that job status reports for it.
	JobPending JobDisposition = "pending"
	// JobCoalesced: the job is waiting to start (its initial run is queued
	// behind the operation gate) or a follow-up is already recorded, so this
	// request added no run.
	JobCoalesced JobDisposition = "coalesced"
)

// StartJob asynchronously reserves and runs the named generic job in a new
// goroutine, returning as soon as the reservation succeeds. This is used by
// callers (e.g. an HTTP handler) that may already hold the daemon's
// operation gate, so the job's gate acquisition must happen after the
// caller has had a chance to return and release it.
//
// A request that arrives while the job is active coalesces like a cron tick:
// at most one follow-up run is kept, and the returned disposition says
// whether a run started, a follow-up was queued, or the request was merged
// into one already pending.
func (s *Scheduler) StartJob(name string, manual bool) (JobDisposition, error) {
	run, disp, err := s.reserveGenericJob(name, true, manual)
	if err != nil {
		return "", err
	}
	if disp != JobStarted {
		return disp, nil
	}
	go func() {
		_ = s.runJob(name, run)
	}()
	return disp, nil
}

// onJobTick handles one cron firing for a generic job, coalescing a tick
// that arrives while the job is active like onAccountTick does.
func (s *Scheduler) onJobTick(name string) {
	run, disp, err := s.reserveGenericJob(name, true, false)
	if err != nil || disp != JobStarted {
		return
	}
	_ = s.runJob(name, run)
}

// reserveGenericJob validates and reserves the named generic job under the
// lock, mirroring TriggerSync's reservation of an account sync. The
// disposition is JobStarted when the caller now owns a run. When the job is
// already running it is JobPending or JobCoalesced if coalesce is set (one
// follow-up run is remembered), and empty otherwise (a no-op, not an error).
func (s *Scheduler) reserveGenericJob(name string, coalesce bool, manual bool) (run func(context.Context) error, disp JobDisposition, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	run = s.genericFuncs[name]
	if run == nil {
		return nil, "", fmt.Errorf("job %q is not scheduled", name)
	}
	if s.stopped {
		return nil, "", errors.New("scheduler is stopped")
	}
	if s.genericRunning[name] {
		if !coalesce {
			return nil, "", nil
		}
		target := s.genericNextManual
		if !s.genericQueuedAt[name].IsZero() {
			target = s.genericManual
		}
		target[name] = target[name] || manual
		delete(s.genericContinue, name)
		if s.coalesceTickLocked("job", name, s.genericQueuedAt, s.genericPending) {
			return nil, JobPending, nil
		}
		return nil, JobCoalesced, nil
	}
	s.genericRunning[name] = true
	s.genericManual[name] = manual
	s.genericQueuedAt[name] = time.Now()
	s.wg.Add(1)
	return run, JobStarted, nil
}

// runJob executes an already-reserved generic job and records the result.
// The caller must have set genericRunning[name] = true and called
// s.wg.Add(1) before invoking runJob.
func (s *Scheduler) runJob(name string, run func(context.Context) error) error {
	defer s.wg.Done()
	defer s.finishGenericRun(name)

	s.mu.Lock()
	preemptible := s.genericPreemptible[name]
	cooperative := s.genericCooperative[name]
	maxRuntime := s.genericMaxRuntime[name]
	background := s.genericBackground[name]
	s.mu.Unlock()
	done, ok := s.beginWork(name, !background)
	s.mu.Lock()
	delete(s.genericQueuedAt, name)
	continuation := s.genericContinue[name]
	delete(s.genericContinue, name)
	if ok {
		s.genericStartedAt[name] = time.Now()
	}
	s.mu.Unlock()
	if !ok {
		return nil
	}
	defer done()

	runCtx, endRun := s.jobContext(name, preemptible, cooperative, maxRuntime)
	if continuation {
		runCtx = jobctx.WithContinuation(runCtx)
	}
	err := s.wrapRun(run)(runCtx)
	endRun()
	s.mu.Lock()
	var completion func()
	defer func() {
		s.mu.Unlock()
		if completion != nil {
			completion()
		}
	}()
	manual := s.genericManual[name]
	delete(s.genericManual, name)
	if err == ErrDeferUntilNextTrigger { //nolint:errorlint // Only a bare deferral suppresses failure; joined errors must remain visible.
		delete(s.genericLastErr, name)
		s.genericLastRun[name] = time.Now()
		return nil
	}
	budgetExpired := errors.Is(context.Cause(runCtx), jobctx.ErrRunBudgetExceeded)
	if budgetExpired && !jobctx.HasProgress(runCtx) {
		err = errors.Join(fmt.Errorf("%w before committing progress", jobctx.ErrRunBudgetExceeded),
			jobctx.ErrorAfterYield(runCtx, err))
		s.genericLastErr[name] = err
		s.logger.Warn("scheduled job reached its runtime limit before committing progress",
			"job", name,
			"max_runtime", maxRuntime,
			"follow_up_pending", s.genericPending[name],
			"error", err)
		return err
	}
	if errors.Is(err, ErrDeferUntilNextTrigger) {
		// A deferral ends the chain even after a yield request; the failures
		// joined with it stay visible.
		err = jobctx.ErrorAfterYield(runCtx, err, ErrDeferUntilNextTrigger)
		if err == nil {
			s.genericLastRun[name] = time.Now()
			delete(s.genericLastErr, name)
			return nil
		}
		s.genericLastErr[name] = err
		return err
	}
	yielded := budgetExpired || yieldedToWaiter(runCtx) || jobctx.PreemptionRequested(runCtx)
	if errors.Is(err, ErrReschedule) {
		s.queueContinuationLocked(name)
		if _, failed := errors.AsType[*RescheduleError](err); failed {
			s.genericLastErr[name] = err
			return err
		}
		s.genericNextManual[name] = s.genericNextManual[name] || manual
		s.logger.Info("scheduled job has remaining work; queued follow-up",
			"job", name)
		return nil
	}
	if yielded {
		s.queueContinuationLocked(name)
		if callbackErr := jobctx.ErrorAfterYield(runCtx, err); callbackErr != nil {
			s.genericLastErr[name] = callbackErr
			s.logger.Error("scheduled job yielded after callback error; queued follow-up",
				"job", name,
				"error", callbackErr)
			return callbackErr
		}
		s.genericNextManual[name] = s.genericNextManual[name] || manual
		delete(s.genericLastErr, name)
		s.logger.Info("scheduled job yielded to waiting work; queued follow-up",
			"job", name)
		return nil
	}
	if err != nil {
		s.genericLastErr[name] = err
		return err
	}
	if manual && !s.stopped && s.genericFuncs[name] != nil && s.ctx.Err() == nil {
		completion = s.onCompletion
	}
	s.genericLastRun[name] = time.Now()
	delete(s.genericLastErr, name)
	return nil
}

// queueContinuationLocked queues the follow-up a yield or reschedule asks for.
// It is a continuation only when no tick or request already queued one.
func (s *Scheduler) queueContinuationLocked(name string) {
	if !s.genericPending[name] {
		s.genericContinue[name] = true
	}
	s.genericPending[name] = true
}

// finishGenericRun releases a generic job run, or hands its reservation to
// the single follow-up requested by a tick, yield, or bounded pass.
func (s *Scheduler) finishGenericRun(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.genericStartedAt, name)
	// Run the job as currently registered: AddJob may have replaced it while
	// this run executed, and RemoveJob drops the follow-up.
	current := s.genericFuncs[name]
	if s.genericPending[name] && !s.stopped && current != nil {
		delete(s.genericPending, name)
		s.genericManual[name] = s.genericNextManual[name]
		delete(s.genericNextManual, name)
		s.genericQueuedAt[name] = time.Now()
		s.wg.Add(1)
		go func() { _ = s.runJob(name, current) }()
		return
	}
	if s.genericPending[name] {
		level := slog.LevelWarn
		if s.stopped {
			level = slog.LevelInfo
		}
		s.logger.Log(context.Background(), level, "scheduled job follow-up dropped without running",
			"job", name, "stopped", s.stopped, "job_registered", current != nil)
		delete(s.genericPending, name)
	}
	delete(s.genericManual, name)
	delete(s.genericNextManual, name)
	delete(s.genericContinue, name)
	s.genericRunning[name] = false
}

// beginWork waits for the work gate. A counted wait makes preemptible
// holders yield after preemptAfter; background maintenance waits uncounted.
func (s *Scheduler) beginWork(label string, counted bool) (func(), bool) {
	if s.work == nil {
		return func() {}, true
	}
	if counted {
		s.mu.Lock()
		s.queuedRuns++
		s.mu.Unlock()
	}
	var done func()
	var ok bool
	if labeled, supportsLabels := s.work.(LabeledWorkTracker); supportsLabels {
		done, ok = labeled.BeginLabeledWorkContext(s.ctx, label)
	} else {
		done, ok = s.work.BeginWorkContext(s.ctx)
	}
	if counted {
		s.mu.Lock()
		s.queuedRuns--
		s.mu.Unlock()
	}
	return done, ok
}

// preemptAfter is how long a scheduled run may hold the work gate while
// other scheduled runs are queued before it is asked to yield.
const preemptAfter = time.Minute

// jobContext derives the context a scheduled job runs with. When the work
// tracker can report waiters, the context is cancelled with cause
// ErrYieldedToWaiter so the resumable job steps aside for the waiter and
// is queued to resume after the waiter. Preemptible contexts also carry a
// cooperative preemption request (see jobctx.WithPreemption), raised once the
// run has held the gate for preemptAfter while other scheduled runs queue
// behind it. Jobs without cooperative preemption that have not stopped at the
// next poll are cancelled with ErrYieldedToWaiter; cooperative jobs stop at
// their next request boundary. A positive maxRuntime ends the run with cause
// jobctx.ErrRunBudgetExceeded. Other jobs keep their own runtime budgets. The
// returned stop function must be called when the job finishes.
func (s *Scheduler) jobContext(label string, preemptible, cooperative bool, maxRuntime time.Duration) (context.Context, func()) {
	return s.cooperativeJobContext(s.ctx, label, preemptible, cooperative, maxRuntime, s.yieldPollInterval)
}

// YieldingJobContext cancels a daemon subprocess when a request needs the gate.
func (s *Scheduler) YieldingJobContext(ctx context.Context, label string) (context.Context, func()) {
	// Leave time in the request's ten-second wait for the child to
	// checkpoint, close the archive, and exit.
	return s.cooperativeJobContext(ctx, label, false, false, 0, 250*time.Millisecond)
}

// CooperativeJobContext gives daemon-owned work the same yield policy as scheduled jobs.
func (s *Scheduler) CooperativeJobContext(ctx context.Context, label string) (context.Context, func()) {
	return s.cooperativeJobContext(ctx, label, true, true, 0, s.yieldPollInterval)
}

func (s *Scheduler) cooperativeJobContext(parent context.Context, label string, preemptible, cooperative bool, maxRuntime, pollInterval time.Duration) (context.Context, func()) {
	started := time.Now()
	baseCtx, cancelShutdown := context.WithCancel(parent)
	stopShutdown := context.AfterFunc(s.ctx, cancelShutdown)
	baseCtx = jobctx.WithProgress(baseCtx)
	stopBudget := func() {}
	if maxRuntime > 0 {
		baseCtx, stopBudget = context.WithTimeoutCause(baseCtx, maxRuntime, jobctx.ErrRunBudgetExceeded)
	}
	preemptCtx, requestPreemption := jobctx.WithPreemption(baseCtx)
	yc, canYield := s.work.(YieldChecker)
	if s.work == nil {
		return preemptCtx, func() { stopBudget(); stopShutdown(); cancelShutdown() }
	}
	if pollInterval <= 0 {
		pollInterval = yieldPollInterval
	}
	preemptWait := s.preemptAfter
	if preemptWait <= 0 {
		preemptWait = preemptAfter
	}
	ctx, cancel := context.WithCancelCause(preemptCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		preempted := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				if canYield && yc.ShouldYield() && !preempted {
					preempted = true
					requestPreemption()
				}
				if preempted && !cooperative {
					cancel(ErrYieldedToWaiter)
					return
				}
				if preemptible && !preempted && time.Since(started) >= preemptWait && s.hasQueuedRuns() {
					preempted = true
					s.logger.Info("scheduled job asked to yield to queued work",
						"job", label,
						"held", time.Since(started).Round(time.Second))
					requestPreemption()
				}
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
		stopBudget()
		stopShutdown()
		cancelShutdown()
	}
}

func (s *Scheduler) hasQueuedRuns() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queuedRuns > 0
}

// nextRun reports when a cron entry fires next. go-cron fills Entry.Next
// only once its run loop has started, so before Start the value is computed
// from the schedule instead of reporting the zero time.
func (s *Scheduler) nextRun(entryID cron.EntryID) time.Time {
	entry := s.cron.Entry(entryID)
	if !entry.Next.IsZero() || entry.Schedule == nil {
		return entry.Next
	}
	return entry.Schedule.Next(time.Now())
}

func yieldedToWaiter(ctx context.Context) bool {
	return jobctx.YieldedToWaiter(ctx)
}

// Status returns the current status of all scheduled accounts.
func (s *Scheduler) Status() []AccountStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var statuses []AccountStatus
	for email, entryID := range s.jobs {
		queuedAt, queued := s.queuedAt[email]
		status := AccountStatus{
			Email:     email,
			Running:   !s.startedAt[email].IsZero(),
			LastRun:   s.lastRun[email],
			NextRun:   s.nextRun(entryID),
			Schedule:  s.schedules[email],
			Queued:    queued,
			QueuedAt:  queuedAt,
			Pending:   s.pending[email],
			StartedAt: s.startedAt[email],
		}
		if err := s.lastErr[email]; err != nil {
			status.LastError = err.Error()
		}
		statuses = append(statuses, status)
	}
	return statuses
}

func (s *Scheduler) JobStatus() []JobStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]JobStatus, 0, len(s.genericFuncs))
	for name := range s.genericFuncs {
		entryID := s.genericJobs[name]
		var lastErr string
		if err := s.genericLastErr[name]; err != nil {
			lastErr = err.Error()
		}
		queuedAt, queued := s.genericQueuedAt[name]
		out = append(out, JobStatus{
			Name:      name,
			Running:   !s.genericStartedAt[name].IsZero(),
			LastRun:   s.genericLastRun[name],
			NextRun:   s.nextRun(entryID),
			Schedule:  s.genericSchedules[name],
			LastError: lastErr,
			Queued:    queued,
			QueuedAt:  queuedAt,
			Pending:   s.genericPending[name],
			StartedAt: s.genericStartedAt[name],
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// NormalizeCronExpr trims a schedule and turns a value that is only a time
// zone prefix into the empty string: with no fields after the zone there is
// no schedule, so it is off rather than an error.
func NormalizeCronExpr(expr string) string {
	trimmed := strings.TrimSpace(expr)
	if strings.HasPrefix(trimmed, "TZ=") || strings.HasPrefix(trimmed, "CRON_TZ=") {
		if !strings.ContainsAny(trimmed, " \t") {
			return ""
		}
	}
	return trimmed
}

// ValidateCronExpr validates a schedule without registering a job.
func ValidateCronExpr(expr string) error {
	return cronexpr.Validate(expr)
}
