// Package sync provides Gmail synchronization workflows.
package sync

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/store/syncstatus"
	"go.kenn.io/msgvault/internal/textutil"
)

// ErrHistoryExpired indicates that the Gmail history ID is too old and requires History recovery.
var ErrHistoryExpired = errors.New("gmail history expired; retry sync")

type HistoryRecoveryStoppedError struct {
	SourceID   int64
	Identifier string
}

func (e *HistoryRecoveryStoppedError) Remediation() string {
	return fmt.Sprintf("gmail history recovery is stopped for this account; run msgvault sync --recover-expired-history --source-id %d to rebuild it", e.SourceID)
}

func (e *HistoryRecoveryStoppedError) Error() string {
	return fmt.Sprintf("gmail history recovery for %s is stopped; run msgvault sync --recover-expired-history --source-id %d to rebuild it", e.Identifier, e.SourceID)
}

const (
	labelTypeSystem               = "system"
	labelIDChat                   = "CHAT"
	conversationTypeChat          = "chat"
	sourceTypeGmail               = "gmail"
	sourceTypeIMAP                = "imap"
	invalidatedIMAPSourceIDPrefix = "msgvault-invalidated:"
)

// Options configures sync behavior.
type Options struct {
	RelayedSenders []mime.RelayedSenderRule
	// SourceType is the type of source being synced ("gmail" or "imap").
	// Defaults to "gmail" if empty.
	SourceType string

	// Query is an optional Gmail search query (e.g., "before:2020/01/01")
	Query string

	// GmailSkipSpamTrash excludes new acquisitions from Spam and Trash.
	GmailSkipSpamTrash bool

	// GmailStopOnExpiredHistory stops automatic recovery; explicit recovery can proceed.
	GmailStopOnExpiredHistory bool

	// NoResume forces a fresh sync even if a checkpoint exists
	NoResume bool

	// RefreshLabels also replaces archived Gmail memberships from metadata.
	// It requires an unrestricted full sync and preserves the consumed History cursor.
	RefreshLabels bool

	// BatchSize is the number of messages to fetch in parallel (default: 10)
	BatchSize int

	// AttachmentsDir is where to store attachments
	AttachmentsDir string
	// RemoteImages is nil unless remote image archiving was explicitly enabled.
	RemoteImages *remoteimage.Fetcher

	// Limit caps the number of messages scanned per sync (0 = unlimited).
	// Enforced by truncating the message ID list before downloading content.
	// The API listing call (which returns lightweight IDs, not bodies) may
	// return more IDs than the limit; only the truncated set is fetched.
	Limit int

	// OperationID attributes every sync phase to one daemon invocation.
	OperationID string
}

func (s *Syncer) startSync(
	ctx context.Context, execution *store.SyncExecution, syncType, requestFingerprint string,
) (int64, error) {
	return execution.StartSyncWithRequestContext(
		ctx, syncType, s.opts.OperationID, requestFingerprint,
	)
}

// DefaultOptions returns sensible defaults.
func DefaultOptions() *Options {
	return &Options{
		BatchSize:  10,
		SourceType: sourceTypeGmail,
	}
}

// Syncer performs Gmail synchronization.
type Syncer struct {
	client             gmail.API
	store              *store.Store
	logger             *slog.Logger
	progress           gmail.SyncProgress
	opts               *Options
	successfulHookName string
	successfulHook     SuccessfulSyncHook

	acquisitionSyncID         int64
	pendingAcquisitions       map[string]struct{}
	pendingAttachmentRepairs  map[string]materializationWork
	deferredAttachmentRepairs map[string]int
	// imageReplayTime is what this run has spent on images of earlier runs.
	imageReplayTime time.Duration

	// failedRelocationGuards holds run-scoped protection for forced
	// relocation targets that failed this run. It is set only on the scoped
	// Syncer copy a single full() run uses and never persists.
	failedRelocationGuards *failedRelocationGuards

	// Cache only raw fingerprints for this run. Membership and source IDs can change after moves.
	imapRawHashes map[int64]imapRawHash

	// Required label observations must complete before advancing the page.
	requireLabelRefresh bool
}

// SuccessfulSyncHook runs after the durable sync run is marked complete.
// mailboxChanged reports whether the run observed provider-side change; a
// no-op incremental run passes false so the hook can skip provider-facing
// work it has performed recently.
// Its failure is warning-only and never replaces the successful sync result.
type SuccessfulSyncHook func(ctx context.Context, source *store.Source, mailboxChanged bool) error

type messageAcknowledger interface {
	AcknowledgeMessages(ctx context.Context, messageIDs []string)
}

type labelSnapshotCompleteness interface {
	LabelsSnapshotComplete() bool
}

type filteredDeletionReconciler interface {
	ReconcilesFilteredDeletions() bool
}

type authoritativeLabelReconciliationDeferrer interface {
	DefersAuthoritativeLabelReconciliation() bool
}

type limitedFullEnumerationForcer interface {
	ForceFullEnumerationForLimitedSync()
}

type sourceMessageMatcher interface {
	SourceMessageMatches(
		ctx context.Context,
		messageID, expectedRFC822MessageID string,
	) (matches bool, conclusive bool, err error)
}

type messageRelocationTargetProvider interface {
	MessageRelocationTarget(sourceMessageID string) (gmail.MessageRelocationTarget, bool)
}

// archivedCopyRecorder is implemented by clients that save the folders of each
// message. Without the match, they can only go by the Message-ID.
type archivedCopyRecorder interface {
	RecordArchivedCopy(sourceMessageID string, archivedMessageID int64)
}

type sourceMessageAliaser interface {
	CanonicalSourceMessageID(sourceMessageID string) (string, bool)
}

type preferredIMAPSourceID interface {
	IsPreferredSourceMessageID(messageID string) bool
}

// trustedOutgoingPlacement is implemented by clients whose production path
// authenticates outgoing-mailbox placement.
type trustedOutgoingPlacement interface {
	// IsTrustedOutgoingMailbox reports whether the mailbox this composite
	// source ID names is trusted to hold only mail the account itself
	// authored: an unambiguous \Sent or \Drafts role advertised by the
	// authenticated LIST response, or an explicit user configuration for
	// servers without role discovery. RFC 6154 roles advise intent rather
	// than prove authorship, so this is a scoped trust assumption — but
	// sender-controlled headers can never produce it.
	IsTrustedOutgoingMailbox(messageID string) bool
}

// sentPrecedencePlacement is implemented by clients that can distinguish a
// Sent placement from a Drafts placement. Both are trusted outgoing
// placements, but a Sent copy is the account's own final form of a message
// while a surviving Drafts copy is usually its earlier draft.
type sentPrecedencePlacement interface {
	// IsSentPlacementMailbox reports whether the mailbox this composite
	// source ID names is a Sent placement (unambiguous advertised \Sent or
	// the explicitly configured Sent folder).
	IsSentPlacementMailbox(messageID string) bool
	// IsDraftsPlacementMailbox reports whether the mailbox this composite
	// source ID names is a Drafts placement and nothing stronger.
	IsDraftsPlacementMailbox(messageID string) bool
}

// relocationContentAuthorized reports whether replacing an archived snapshot
// with content fetched from destinationSourceMessageID is backed by trusted
// outgoing placement. RFC822 Message-ID equality never authorizes replacement
// on its own: the header is sender-controlled, so an incoming message with a
// forged Message-ID must only rekey the location and reconcile labels while
// the canonical snapshot is preserved. Absent, unauthenticated, ambiguous,
// or non-placement evidence denies the refresh.
func (s *Syncer) relocationContentAuthorized(
	destinationSourceMessageID string,
) bool {
	placement, ok := s.client.(trustedOutgoingPlacement)
	return ok && placement.IsTrustedOutgoingMailbox(destinationSourceMessageID)
}

type fetchedSourceMessageMatcher interface {
	FetchedSourceMessageMatches(
		messageID, expectedRFC822MessageID, actualRFC822MessageID string,
	) (matches bool, conclusive bool, err error)
}

type validatedMessageDedupSeeder interface {
	SeedValidatedMessageDedup(
		messageID, rfc822MessageID string, legacy bool,
	) error
}

type messageLabelBatchReader interface {
	GetMessageLabelsBatch(ctx context.Context, messageIDs []string) ([]gmail.MessageLabelsBatchResult, error)
}

// New creates a new Syncer.
func New(client gmail.API, store *store.Store, opts *Options) *Syncer {
	if opts == nil {
		opts = DefaultOptions()
	}

	// Folder shortcuts leave this session's label map covering only the
	// mailboxes that changed, which is safe only because the post-sync
	// mailbox-delta transaction is what reconciles labels. A limited run cannot
	// publish that transaction, and a client that reconciles immediately does
	// not wait for it; either way the session's own view has to be complete.
	if opts.Limit > 0 || !defersAuthoritativeLabelReconciliation(client) {
		if forcer, ok := client.(limitedFullEnumerationForcer); ok {
			forcer.ForceFullEnumerationForLimitedSync()
		}
	}

	return &Syncer{
		client:   client,
		store:    store,
		logger:   slog.Default(),
		progress: gmail.NullProgress{},
		opts:     opts,
	}
}

// WithLogger sets the logger.
func (s *Syncer) WithLogger(logger *slog.Logger) *Syncer {
	s.logger = logger
	return s
}

// WithProgress sets the progress reporter.
func (s *Syncer) WithProgress(p gmail.SyncProgress) *Syncer {
	s.progress = p
	return s
}

func (s *Syncer) labelsSnapshotComplete() bool {
	completeness, ok := s.client.(labelSnapshotCompleteness)
	return !ok || completeness.LabelsSnapshotComplete()
}

func (s *Syncer) scannedSnapshotComplete() bool {
	reconciler, ok := s.client.(filteredDeletionReconciler)
	return ok && reconciler.ReconcilesFilteredDeletions()
}

// defersAuthoritativeLabelReconciliation reports whether client leaves
// authoritative label reconciliation to the post-sync mailbox-delta
// transaction. Clients that do not implement the seam reconcile immediately.
func defersAuthoritativeLabelReconciliation(client gmail.API) bool {
	deferrer, ok := client.(authoritativeLabelReconciliationDeferrer)
	return ok && deferrer.DefersAuthoritativeLabelReconciliation()
}

func (s *Syncer) defersAuthoritativeLabelReconciliation() bool {
	// Only an unlimited run can publish the deferred mailbox snapshot. Limited
	// runs must reconcile each processed message before returning.
	if s.opts.SourceType != sourceTypeIMAP || s.opts.Limit > 0 || !s.labelsSnapshotComplete() {
		return false
	}
	return defersAuthoritativeLabelReconciliation(s.client)
}

// WithSuccessfulSyncHook installs one best-effort post-completion hook.
func (s *Syncer) WithSuccessfulSyncHook(name string, hook SuccessfulSyncHook) *Syncer {
	s.successfulHookName = strings.TrimSpace(name)
	s.successfulHook = hook
	return s
}

func (s *Syncer) runSuccessfulSyncHook(ctx context.Context, source *store.Source, mailboxChanged bool) {
	if s.successfulHook == nil {
		return
	}
	if err := s.successfulHook(ctx, source, mailboxChanged); err != nil {
		s.logger.Warn(
			"successful sync hook failed",
			"hook", s.successfulHookName,
			"source_id", source.ID,
			"error", err,
		)
	}
}

// completeSyncWithoutHook atomically publishes the source cursor and marks the
// still-current run complete.
func (s *Syncer) completeSyncWithoutHook(
	ctx context.Context,
	syncID int64,
	sourceID int64,
	historyID string,
	publishSourceCursor bool,
) error {
	var err error
	if publishSourceCursor {
		err = s.store.CompleteSyncAndUpdateSourceCursorContext(
			ctx, syncID, sourceID, historyID,
		)
	} else {
		err = s.store.CompleteSyncAndPreserveSourceCursorContext(
			ctx, syncID, sourceID, historyID,
		)
	}
	if err != nil {
		if !errors.Is(err, store.ErrSyncRunSuperseded) {
			s.failStoppedSync(syncID, err)
		}
		return fmt.Errorf("publish completed sync: %w", err)
	}
	return nil
}

func (s *Syncer) completeSyncAndRunHook(
	ctx context.Context,
	syncID int64,
	historyID string,
	source *store.Source,
	mailboxChanged bool,
) error {
	// A label refresh never archives missing mail, so it must not seed a
	// cursor that would mark a partial archive as a complete baseline.
	publishSourceCursor := source.SourceType != sourceTypeGmail ||
		(s.opts.Query == "" && s.opts.Limit == 0 && !s.opts.RefreshLabels)
	if err := s.completeSyncWithoutHook(
		ctx, syncID, source.ID, historyID, publishSourceCursor,
	); err != nil {
		return err
	}
	s.runSuccessfulSyncHook(ctx, source, mailboxChanged)
	return nil
}

// identityDiscoveryRetryBackoff is the delay before the second per-page
// identity discovery attempt; each further attempt doubles it. It is a variable
// so tests can run the retry loop without real backoff.
var identityDiscoveryRetryBackoff = time.Second

const (
	identityDiscoveryAttempts          = 3
	identityDiscoveryRetryLogMessage   = "identity discovery failed for sync page; retrying"
	identityDiscoveryBacklogLogMessage = "identity discovery failed for sync page; recorded backlog"
	identityDiscoveryDrainLogMessage   = "draining identity discovery backlog"
)

// runPageIdentityDiscovery merges one page's identity evidence into the
// source's confirmed identities, retrying a bounded number of times.
//
// It deliberately returns no error. The page's messages are already durably
// archived by the time it runs, and the evidence it derives is recomputable
// from them, so failing the run here would discard real archived work over a
// debt that RefreshConfirmedForSource can settle later. Persistent failure is
// logged and parked in a durable per-source backlog marker instead. Callers
// must still check ctx after it returns: a cancelled sync is an interruption,
// not a discovery failure, and has to stay resumable.
//
// It reports whether the page ended up parking a backlog marker, which is the
// signal callers use to decide whether an immediate drain is worth attempting.
func (s *Syncer) runPageIdentityDiscovery(
	ctx context.Context,
	sourceID int64,
	sourceMessageIDs []string,
) (parkedBacklog bool) {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = identityDiscoveryRetryBackoff
	policy.MaxInterval = 2 * identityDiscoveryRetryBackoff
	policy.Multiplier = 2
	attempt := 0
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		attempt++
		_, err := identityops.DiscoverStrongForSourceMessageIDs(
			ctx, s.store, sourceID, sourceMessageIDs)
		return struct{}{}, err
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(identityDiscoveryAttempts),
		backoff.WithMaxElapsedTime(0), backoff.WithNotify(func(err error, _ time.Duration) {
			s.logger.Warn(identityDiscoveryRetryLogMessage,
				"source_id", sourceID, "attempt", attempt, "error", err)
		}))
	if err == nil {
		return false
	}
	err = backoff.AsRetryError(err).LastErr
	if ctx.Err() != nil {
		return false
	}
	err = fmt.Errorf("discover identities for sync page: %w", err)
	s.logger.Warn(identityDiscoveryBacklogLogMessage, "source_id", sourceID, "error", err)
	if setErr := s.store.SetIdentityDiscoveryBacklogContext(ctx, sourceID, err); setErr != nil {
		s.logger.Warn("record identity discovery backlog", "source_id", sourceID, "error", setErr)
	}
	return true
}

// pageDiscoveryHealth tracks whether the most recent page's identity discovery
// worked, so a run only spends an end-of-run whole-archive refresh when there
// is reason to believe it can succeed.
type pageDiscoveryHealth struct {
	ran    bool
	parked bool
}

func (h *pageDiscoveryHealth) observe(parkedBacklog bool) {
	h.ran = true
	h.parked = parkedBacklog
}

// shouldDrainAtCompletion reports whether a run that just finished its pages
// should try to settle debt it parked itself. Retrying right after discovery
// failed every attempt on the last page costs a full archive scan to learn
// nothing; debt parked by an earlier page of a run that recovered is worth
// settling now rather than making the archive wait for the next sync.
func (h *pageDiscoveryHealth) shouldDrainAtCompletion() bool {
	return h.ran && !h.parked
}

// drainIdentityDiscoveryBacklog settles a parked discovery debt by re-deriving
// the source's confirmed identities from the whole archive. A refresh that
// fails leaves the marker in place for the next attempt; it never fails the
// sync that happens to be carrying it.
func (s *Syncer) drainIdentityDiscoveryBacklog(ctx context.Context, sourceID int64) {
	found, lastError, err := s.store.IdentityDiscoveryBacklogContext(ctx, sourceID)
	if err != nil {
		s.logger.Warn("read identity discovery backlog", "source_id", sourceID, "error", err)
		return
	}
	if !found {
		return
	}
	s.logger.Info(identityDiscoveryDrainLogMessage,
		"source_id", sourceID, "last_error", lastError)
	if err := identityops.RefreshConfirmedForSource(ctx, s.store, sourceID); err != nil {
		s.logger.Warn("drain identity discovery backlog", "source_id", sourceID, "error", err)
		return
	}
	if err := s.store.ClearIdentityDiscoveryBacklogContext(ctx, sourceID); err != nil {
		s.logger.Warn("clear identity discovery backlog", "source_id", sourceID, "error", err)
	}
}

// syncState holds the state for a sync operation.
type syncState struct {
	syncID        int64
	checkpoint    *store.Checkpoint
	pageToken     string
	handoffCursor string
	recoveryPhase string
	acquisition   *recoveryCounts
	predecessorID int64
	wasResumed    bool
}

func checkpointMatchesRequest(run *store.SyncRun, requestFingerprint string) bool {
	return run != nil &&
		run.RequestFingerprint.Valid &&
		run.RequestFingerprint.String == requestFingerprint
}

func (s *Syncer) fullCheckpointMatchesRequest(
	run *store.SyncRun, requestFingerprint string,
) bool {
	// Pre-coverage tokens (including legacy untyped requests) may have been
	// obtained from a Gmail listing excluding Spam/Trash. Restart those scans.
	return checkpointMatchesRequest(run, requestFingerprint)
}

// Keep the old store fingerprint unchanged: legacy migrations must not stamp
// pre-coverage checkpoints as safe to resume with the wider acquisition scope.
// Restart older scans whose processed prefix may still carry stale labels,
// including scans that skipped label refresh after a file-repair failure.
const gmailHistoryRecoveryPresenceFingerprint = store.GmailHistoryRecoveryRequestFingerprint + ":spam-trash:v1"
const gmailHistoryRecoveryLabelFingerprint = gmailHistoryRecoveryPresenceFingerprint + ":labels:v1"
const gmailHistoryRecoveryCoverageFingerprint = gmailHistoryRecoveryLabelFingerprint + ":files:v1"
const gmailFilteredRecoveryFingerprint = gmailHistoryRecoveryCoverageFingerprint + ":exclude-spam-trash"

func (s *Syncer) historyRecoveryFingerprint() string {
	if s.opts.GmailSkipSpamTrash {
		return gmailFilteredRecoveryFingerprint
	}
	return gmailHistoryRecoveryCoverageFingerprint
}

func isPinnedHistoryRecovery(run *store.SyncRun) bool {
	return (checkpointMatchesRequest(run, gmailFilteredRecoveryFingerprint) ||
		checkpointMatchesRequest(run, gmailHistoryRecoveryCoverageFingerprint) ||
		checkpointMatchesRequest(run, gmailHistoryRecoveryLabelFingerprint) ||
		checkpointMatchesRequest(run, gmailHistoryRecoveryPresenceFingerprint) ||
		checkpointMatchesRequest(run, store.GmailHistoryRecoveryRequestFingerprint)) &&
		run.CursorAfter.Valid && run.CursorAfter.String != ""
}

func (s *Syncer) fullSyncRequestFingerprint() string {
	request := fmt.Sprintf(
		"full:v1\x00%s\x00%s\x00%d\x00%t",
		s.opts.SourceType, s.opts.Query, s.opts.Limit, s.opts.NoResume,
	)
	if s.opts.GmailSkipSpamTrash {
		request += "\x00exclude-spam-trash"
	}
	version := "full:v1"
	if s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail {
		// Checkpoints from before the History boundary was saved must restart.
		version = "full:v3-history-boundary"
	}
	if s.opts.RefreshLabels {
		// Acquire-only prefixes have not observed archived memberships.
		request += "\x00refresh-labels:v1"
		version += syncstatus.RefreshLabelsMarker + "v1"
	}
	return fmt.Sprintf("%s:%x", version, sha256.Sum256([]byte(request)))
}

// CanResumeFullSync reports whether run was started by the same full-sync
// request this Syncer makes, including its query and limit but ignoring
// GmailSkipSpamTrash. A run with the other setting is not reused as a
// checkpoint: the full sync starts its scan over.
func (s *Syncer) CanResumeFullSync(run *store.SyncRun) bool {
	opts := *s.opts
	opts.GmailSkipSpamTrash = !opts.GmailSkipSpamTrash
	other := Syncer{opts: &opts}
	return checkpointMatchesRequest(run, s.fullSyncRequestFingerprint()) ||
		checkpointMatchesRequest(run, other.fullSyncRequestFingerprint())
}

// failStoppedSync attempts to mark a stopped worker's run failed.
// Checkpoints on failed runs remain resumable. If the terminal write fails,
// the run can remain running; callers must still return without completing it.
func (s *Syncer) failStoppedSync(syncID int64, err error) {
	_ = s.store.FailSync(syncID, err.Error())
}

// initSyncState initializes sync state, resuming from checkpoint if possible.
func (s *Syncer) initSyncState(
	ctx context.Context, sourceID int64, execution *store.SyncExecution,
) (*syncState, error) {
	requestFingerprint := s.fullSyncRequestFingerprint()
	state := &syncState{
		checkpoint: &store.Checkpoint{},
	}

	if !s.opts.NoResume {
		priorSync, err := s.store.GetLatestCheckpointedSyncByType(ctx, sourceID, "full")
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return nil, fmt.Errorf("check checkpointed sync: %w", err)
		}
		if s.fullCheckpointMatchesRequest(priorSync, requestFingerprint) {
			if priorSync.Status == store.SyncStatusRunning {
				return nil, fmt.Errorf("source %d sync %d: %w", sourceID, priorSync.ID, store.ErrSyncAlreadyActive)
			}
			if priorSync.CursorBefore.Valid {
				state.pageToken = priorSync.CursorBefore.String
			}
			state.handoffCursor = priorSync.CursorAfter.String
			state.checkpoint = &store.Checkpoint{
				PageToken:         state.pageToken,
				MessagesProcessed: priorSync.MessagesProcessed,
				MessagesAdded:     priorSync.MessagesAdded,
				MessagesUpdated:   priorSync.MessagesUpdated,
				ErrorsCount:       priorSync.ErrorsCount,
			}
			state.wasResumed = true
			s.logger.Info("resuming sync", "messages_processed", state.checkpoint.MessagesProcessed)
		}
	}

	return s.startFullSync(ctx, execution, state, requestFingerprint)
}

func (s *Syncer) startFullSync(ctx context.Context, execution *store.SyncExecution, state *syncState, requestFingerprint string) (*syncState, error) {
	// A rescan sees earlier commits as existing messages. Carry their
	// additions and updates forward without using up the new scan’s page limit.
	if !state.wasResumed && s.opts.OperationID != "" {
		op, err := s.store.GetSyncOperation(s.opts.OperationID)
		if err != nil {
			return nil, fmt.Errorf("load sync operation: %w", err)
		}
		for i := len(op.Runs) - 1; i >= 0 && op.Runs[i].PausedForChange(); i-- {
			run := op.Runs[i]
			if run.SyncType == "incremental" {
				continue
			}
			if state.recoveryPhase == "" && run.CursorAfter.String != "" {
				state.handoffCursor = run.CursorAfter.String
			}
			state.checkpoint.MessagesUpdated = max(state.checkpoint.MessagesUpdated, run.MessagesUpdated)
			state.checkpoint.MessagesAdded = max(state.checkpoint.MessagesAdded, run.MessagesAdded)
		}
	}

	id, err := s.startSync(ctx, execution, "full", requestFingerprint)
	if err != nil {
		return nil, fmt.Errorf("start full sync: %w", err)
	}
	state.syncID = id
	return state, nil
}

// initHistoryRecoveryState resumes pinned recovery from enumeration,
// reconciliation or incremental catch-up (see recoveryCheckpoint). An ordinary
// full-sync checkpoint cannot be reused: its processed prefix may have changed
// before recovery captured the history handoff cursor.
func (s *Syncer) initHistoryRecoveryState(
	ctx context.Context, sourceID int64, execution *store.SyncExecution,
) (*syncState, error) {
	prior, err := s.store.GetLatestCheckpointedSyncContext(ctx, sourceID)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("check checkpointed history recovery: %w", err)
	}
	if prior != nil && prior.Status == store.SyncStatusRunning {
		return nil, fmt.Errorf("source %d sync %d: %w", sourceID, prior.ID, store.ErrSyncAlreadyActive)
	}
	state := &syncState{checkpoint: &store.Checkpoint{}, recoveryPhase: recoveryEnumerate}
	if isPinnedHistoryRecovery(prior) {
		state.predecessorID = prior.ID
		if !s.opts.NoResume {
			state.handoffCursor = prior.CursorAfter.String
			state.wasResumed = true
			if err := restoreRecoveryCheckpoint(state, prior, s.historyRecoveryFingerprint()); err != nil {
				return nil, err
			}
		}
	}
	return s.startFullSync(ctx, execution, state, s.historyRecoveryFingerprint())
}

// batchResult holds the result of processing a batch.
type batchResult struct {
	processed        int64
	added            int64
	updated          int64
	skipped          int64
	oldestDate       time.Time
	acknowledged     []string
	sourceMessageIDs []string
}

type inconclusiveLabelRefresh struct {
	legacyRowID      int64
	labelIDs         []int64
	rfc822MessageID  string
	snapshotComplete bool
}

// processBatch processes a single batch of messages from a list response.
func (s *Syncer) processBatch(ctx context.Context, syncID, sourceID int64, listResp *gmail.MessageListResponse, labelMap map[string]int64, checkpoint *store.Checkpoint, summary *gmail.SyncSummary) (*batchResult, error) {
	return s.processBatchWithArchivedRows(ctx, syncID, sourceID, listResp, labelMap, checkpoint, summary, nil)
}

// The excluded-folder recovery pass supplies the archived rows it already
// selected, including rows with no raw MIME. Ordinary scans use raw MIME
// availability to decide which messages need downloading or repair.
func (s *Syncer) processBatchWithArchivedRows(
	ctx context.Context, syncID, sourceID int64, listResp *gmail.MessageListResponse,
	labelMap map[string]int64, checkpoint *store.Checkpoint, summary *gmail.SyncSummary,
	archivedRows map[string]store.MessageWithRawMetadata,
) (_ *batchResult, err error) {
	result := &batchResult{}
	// Every update counted in result is already saved, so a stopped page keeps its count.
	defer func() {
		if err != nil {
			checkpoint.MessagesUpdated += result.updated
		}
	}()

	if len(listResp.Messages) == 0 {
		return result, nil
	}

	// Build message ID list and thread ID map
	messageIDs := make([]string, len(listResp.Messages))
	threadIDs := make(map[string]string) // messageID -> threadID
	for i, m := range listResp.Messages {
		messageIDs[i] = m.ID
		threadIDs[m.ID] = m.ThreadID
	}
	result.sourceMessageIDs = messageIDs

	result.processed = int64(len(messageIDs))

	finishIngest := func(raw *gmail.RawMessage, updated bool, err error) error {
		deferred, duplicate := errors.Is(err, errDeferredIMAPIdentity), errors.Is(err, errDuplicateRFC822)
		if deferred || duplicate {
			if updated {
				result.updated++
			} else {
				result.skipped++
			}
			if duplicate {
				result.acknowledged = append(result.acknowledged, raw.ID)
			}
			return nil
		}
		if err != nil {
			s.logger.Warn("failed to ingest message", "id", raw.ID, "error", err)
		}
		_, acquired, recErr := s.recordIngestOutcome(syncID, raw.ID, err, checkpoint)
		if recErr != nil {
			return recErr
		}
		if !acquired || (err != nil && s.opts.SourceType != "" && s.opts.SourceType != sourceTypeGmail) {
			return nil
		}

		result.added++
		// Committed messages survive a retry even when the page cursor cannot advance.
		checkpoint.MessagesAdded++
		result.acknowledged = append(result.acknowledged, raw.ID)
		summary.BytesDownloaded += int64(len(raw.Raw))
		return nil
	}

	// Relocate exact targets before ordinary routing can invalidate a reused
	// composite ID. A failing target stays a retryable per-item failure whose
	// old composite key and guarded row survive the run untouched, so ordinary
	// messages (and later pages) keep flowing while the next attempt
	// rediscovers the candidate through the retained key.
	if s.opts.SourceType == sourceTypeIMAP {
		if provider, ok := s.client.(messageRelocationTargetProvider); ok {
			var forcedIDs, ordinaryIDs []string
			targets := make(map[string]gmail.MessageRelocationTarget)
			for _, id := range messageIDs {
				if target, selected := provider.MessageRelocationTarget(id); selected {
					forcedIDs = append(forcedIDs, id)
					targets[id] = target
				} else {
					ordinaryIDs = append(ordinaryIDs, id)
				}
			}
			if len(forcedIDs) > 0 {
				groups := rawMessageGroups{syncer: s, messageIDs: forcedIDs}
				for i, fetch := range groups.all(ctx) {
					id := forcedIDs[i]
					if err := ctx.Err(); err != nil {
						return nil, fmt.Errorf("relocate IMAP message %q: %w", id, err)
					}
					phase, kind := syncItemPhaseIngest, syncItemKindIngestError
					err := fetch.Err
					if err != nil {
						phase, kind = syncItemPhaseFetch, syncItemKindFetchError
					} else {
						err = s.relocateIMAPMessageToTarget(ctx, sourceID, targets[id], fetch.Message, threadIDs[id], labelMap)
					}
					if errors.Is(err, errDifferentIMAPEmail) {
						// The archived message is gone from the server. This
						// one needs a place of its own in the archive.
						updated, err := s.ingestMessage(ctx, sourceID, fetch.Message, threadIDs[id], labelMap)
						if err := finishIngest(fetch.Message, updated, err); err != nil {
							return nil, err
						}
						continue
					}
					if err != nil {
						if fatalRelocationError(err) {
							// Cancellation and sync-generation fencing
							// invalidate the run itself; no further work can
							// commit, so stop instead of deferring.
							return nil, fmt.Errorf("relocate IMAP message %q: %w", id, err)
						}
						// A failed target stays a retryable per-item failure
						// so unrelated mail keeps ingesting, but its old
						// composite key and guarded row must survive this
						// run untouched: the key is what rediscovers the
						// candidate next attempt, and the run cannot commit
						// topology while it reports errors. The target is
						// not acknowledged.
						s.recordSyncItem(syncID, id, phase, store.SyncRunItemStatusError, kind, err)
						checkpoint.ErrorsCount++
						s.guardFailedRelocation(targets[id])
						s.logger.Warn("failed to relocate IMAP message; deferring target and continuing",
							"id", id, "error", err)
						continue
					}
					result.updated++
					result.acknowledged = append(result.acknowledged, id)
					summary.BytesDownloaded += int64(len(fetch.Message.Raw))
				}
				if groups.err != nil {
					s.recordMissingGroups(syncID, &groups, checkpoint)
					return nil, fmt.Errorf("fetch IMAP relocation messages: %w", groups.err)
				}
				messageIDs = ordinaryIDs
			}
		}
	}
	if len(messageIDs) == 0 {
		return result, nil
	}

	// Load ordinary metadata after relocation so reused IDs resolve against
	// the newly committed archive identities.
	lookupMessageIDs := append([]string(nil), messageIDs...)
	aliases := make(map[string]string)
	if s.opts.SourceType == sourceTypeIMAP {
		if aliaser, ok := s.client.(sourceMessageAliaser); ok {
			for _, sourceMessageID := range messageIDs {
				canonicalSourceMessageID, exists := aliaser.CanonicalSourceMessageID(sourceMessageID)
				if !exists || canonicalSourceMessageID == sourceMessageID {
					continue
				}
				aliases[sourceMessageID] = canonicalSourceMessageID
				lookupMessageIDs = append(lookupMessageIDs, canonicalSourceMessageID)
			}
		}
	}
	existingMap := archivedRows
	if existingMap == nil {
		existingMap, err = s.store.MessageMetadataWithRawBatch(ctx, sourceID, lookupMessageIDs)
		if err != nil {
			return nil, fmt.Errorf("check existing: %w", err)
		}
	}
	for sourceMessageID, canonicalSourceMessageID := range aliases {
		if canonical, exists := existingMap[canonicalSourceMessageID]; exists {
			existingMap[sourceMessageID] = canonical
		}
	}
	markedGmailMessageIDs := map[string]struct{}{}
	if s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail {
		markedGmailMessageIDs, err = s.store.MarkedSourceMessageIDsBatchContext(ctx, sourceID, messageIDs)
		if err != nil {
			return nil, fmt.Errorf("check marked Gmail messages: %w", err)
		}
	}

	// Existing exact IDs only need current label metadata. Clients with a
	// lightweight metadata path use it for both complete snapshots (replace
	// labels) and incomplete snapshots (merge labels). Keep the old fallback
	// for clients that cannot fetch labels separately.
	snapshotComplete := s.labelsSnapshotComplete()
	labelReader, hasLabelReader := s.client.(messageLabelBatchReader)
	refreshAllExistingLabels := hasLabelReader
	// Ordinary Gmail full scans keep the existing-RAW shortcut. Recovery and
	// explicit refreshes establish current memberships; marked messages also
	// need current labels to detect a confirmed restore.
	if s.opts.SourceType != sourceTypeIMAP && !s.requireLabelRefresh {
		refreshAllExistingLabels = false
	}
	var fetchIDs []string
	var labelRefreshIDs []string
	var existingCount int
	inconclusiveRefreshes := make(map[string]inconclusiveLabelRefresh)
	// A label refresh covers the archive only. Mail the archive never held,
	// such as mail outside an earlier date filter, is left for ordinary sync.
	var refreshArchived map[string]int64
	if s.opts.RefreshLabels {
		refreshArchived, err = s.store.MessageExistsBatchContext(ctx, sourceID, messageIDs)
		if err != nil {
			return nil, fmt.Errorf("check archived messages: %w", err)
		}
	}
	for _, id := range messageIDs {
		if existing, exists := existingMap[id]; exists &&
			(s.relocationCompositeProtected(id) ||
				s.relocationRowProtectedByID(existing.ID)) {
			// A failed relocation target keeps its keys and row out of
			// ordinary routing entirely: label refresh, preferred rekey
			// through a saved alias, UID-reuse invalidation, and dedup-stub
			// acknowledgement could each consume the old composite key or
			// mutate the guarded row. Leave the item unacknowledged so the
			// next attempt rediscovers it.
			s.logger.Warn("deferring IMAP composite key of a failed relocation target",
				"id", id)
			continue
		}
		if _, exists := existingMap[id]; !exists {
			_, archived := refreshArchived[id]
			_, pending := s.pendingAcquisitions[id]
			if s.opts.RefreshLabels && !archived && !pending {
				continue
			}
			fetchIDs = append(fetchIDs, id)
			continue
		}
		existingCount++
		if _, pending := s.pendingAcquisitions[id]; pending && archivedRows == nil &&
			(s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail) && s.pendingAttachmentRepairs[id] == 0 {
			if err := s.repairPendingAttachments(ctx, sourceID, id); err != nil {
				if ctx.Err() != nil || errors.Is(err, store.ErrSyncRunSuperseded) {
					return nil, err
				}
				if recErr := s.recordAcquisitionFailure(syncID, id, syncItemPhaseIngest, syncItemKindIngestError, err); recErr != nil {
					return nil, recErr
				}
				checkpoint.ErrorsCount++
				if !s.requireLabelRefresh {
					continue
				}
			}
		}
		_, markedGmail := markedGmailMessageIDs[id]
		if refreshAllExistingLabels || (markedGmail && hasLabelReader) {
			labelRefreshIDs = append(labelRefreshIDs, id)
			continue
		}
		if snapshotComplete {
			result.acknowledged = append(result.acknowledged, id)
			continue
		}
		fetchIDs = append(fetchIDs, id)
	}

	result.skipped = int64(existingCount)

	if len(labelRefreshIDs) > 0 {
		labelResults, err := labelReader.GetMessageLabelsBatch(ctx, labelRefreshIDs)
		if err != nil {
			if s.requireLabelRefresh {
				return nil, fmt.Errorf("fetch required message labels: %w", err)
			}
			for _, id := range labelRefreshIDs {
				s.recordSyncItem(syncID, id, syncItemPhaseFetch, store.SyncRunItemStatusError, syncItemKindBatchFetchError, err)
			}
			checkpoint.ErrorsCount += int64(len(labelRefreshIDs))
			return nil, fmt.Errorf("fetch message labels: %w", err)
		}

		for i, sourceMessageID := range labelRefreshIDs {
			_, markedGmail := markedGmailMessageIDs[sourceMessageID]
			if i >= len(labelResults) {
				err := errors.New("label metadata missing from batch response")
				if s.requireLabelRefresh || markedGmail {
					return nil, fmt.Errorf("fetch labels for %s: %w", sourceMessageID, err)
				}
				s.logger.Warn("failed to fetch message labels",
					"id", sourceMessageID, "error", err)
				s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseFetch, store.SyncRunItemStatusError, syncItemKindFetchError, err)
				checkpoint.ErrorsCount++
				continue
			}
			labelResult := labelResults[i]
			if _, gone := messageGoneKind(labelResult.Err); gone {
				// The message left the mailbox mid-run. Deletion detection
				// retires it; acknowledging here is what lets the folder keep
				// its high water mark instead of re-enumerating next run.
				s.logger.Debug("skipping message expunged before label fetch",
					"id", sourceMessageID)
				result.acknowledged = append(result.acknowledged, sourceMessageID)
				continue
			}
			if labelResult.Err != nil {
				if s.requireLabelRefresh || markedGmail {
					return nil, fmt.Errorf("fetch labels for %s: %w", sourceMessageID, labelResult.Err)
				}
				s.logger.Warn("failed to fetch message labels",
					"id", sourceMessageID, "error", labelResult.Err)
				s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseFetch, store.SyncRunItemStatusError, syncItemKindFetchError, labelResult.Err)
				checkpoint.ErrorsCount++
				continue
			}

			existing := existingMap[sourceMessageID]
			if err := s.validateRefreshLabelCatalog(labelResult.LabelIDs, labelMap); err != nil {
				return nil, fmt.Errorf("refresh labels for %s: %w", sourceMessageID, err)
			}
			labelIDs := labelIDsFor(labelResult.LabelIDs, labelMap)
			if s.opts.SourceType == sourceTypeIMAP {
				matcher, ok := s.client.(fetchedSourceMessageMatcher)
				if !ok {
					err := errors.New(
						"fetched source validation unavailable for IMAP exact-ID refresh")
					s.logger.Warn("failed to validate existing message identity",
						"id", sourceMessageID, "error", err)
					s.recordSyncItem(
						syncID,
						sourceMessageID,
						syncItemPhaseIngest,
						store.SyncRunItemStatusError,
						syncItemKindIngestError,
						err,
					)
					checkpoint.ErrorsCount++
					continue
				}

				matches, conclusive, err := matcher.FetchedSourceMessageMatches(
					sourceMessageID,
					existing.RFC822MessageID.String,
					labelResult.RFC822MessageID,
				)
				if err != nil {
					s.logger.Warn("failed to validate existing message identity",
						"id", sourceMessageID, "error", err)
					s.recordSyncItem(
						syncID,
						sourceMessageID,
						syncItemPhaseIngest,
						store.SyncRunItemStatusError,
						syncItemKindIngestError,
						err,
					)
					checkpoint.ErrorsCount++
					continue
				}
				if !conclusive {
					pending := inconclusiveLabelRefresh{
						labelIDs:         labelIDs,
						rfc822MessageID:  labelResult.RFC822MessageID,
						snapshotComplete: snapshotComplete,
					}
					if mime.NormalizeMessageID(existing.RFC822MessageID.String) != labelResult.RFC822MessageID {
						pending.legacyRowID = existing.ID
					}
					inconclusiveRefreshes[sourceMessageID] = pending
					fetchIDs = append(fetchIDs, sourceMessageID)
					continue
				}
				if !matches {
					if s.relocationRowProtected(existing.ID, sourceMessageID) {
						// The row is a failed relocation target: its old
						// composite key is the provenance the next retry
						// rediscovers the candidate with, so this run must not
						// consume the key. Leave the item unacknowledged.
						s.logger.Warn("deferring reused IMAP composite key of a failed relocation target",
							"id", sourceMessageID)
						continue
					}
					err := s.preserveReusedIMAPSource(
						ctx,
						existing.ID, sourceMessageID)
					if err != nil {
						s.logger.Warn("failed to preserve reused IMAP source ID",
							"id", sourceMessageID, "error", err)
						s.recordSyncItem(
							syncID,
							sourceMessageID,
							syncItemPhaseIngest,
							store.SyncRunItemStatusError,
							syncItemKindIngestError,
							err,
						)
						checkpoint.ErrorsCount++
						continue
					}
					delete(existingMap, sourceMessageID)
					fetchIDs = append(fetchIDs, sourceMessageID)
					result.skipped--
					continue
				}
			}

			changed, err := s.reconcileValidatedMessageLabels(
				ctx,
				existing.ID, existing.RFC822MessageID.String,
				sourceMessageID,
				labelResult.RFC822MessageID,
				labelIDs,
				snapshotComplete,
			)
			if err != nil {
				if s.requireLabelRefresh || markedGmail {
					return nil, fmt.Errorf("replace labels for %s: %w", sourceMessageID, err)
				}
				s.logger.Warn("failed to refresh existing message labels",
					"id", sourceMessageID, "error", err)
				s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseIngest, store.SyncRunItemStatusError, syncItemKindIngestError, err)
				checkpoint.ErrorsCount++
				continue
			}
			if markedGmail {
				cleared, err := s.clearRestoredGmailMessage(ctx, sourceID, sourceMessageID, labelResult.LabelIDs)
				if err != nil {
					return nil, fmt.Errorf(
						"clear Gmail deletion mark for restored message %s: %w",
						sourceMessageID, err,
					)
				}
				changed = changed || cleared
			}
			if changed {
				result.updated++
				result.skipped--
			}
			result.acknowledged = append(result.acknowledged, sourceMessageID)
		}
	}

	// Raw MIME is needed for new messages and as a compatibility fallback for
	// incomplete snapshots whose client cannot fetch labels separately.
	if len(fetchIDs) > 0 {
		// Messages that need identity validation come first, because their
		// Message-IDs turn later copies into dedup stubs.
		slices.SortStableFunc(fetchIDs, func(a, b string) int {
			_, validateA := inconclusiveRefreshes[a]
			_, validateB := inconclusiveRefreshes[b]
			switch {
			case validateA == validateB:
				return 0
			case validateA:
				return -1
			}
			return 1
		})
		groups := rawMessageGroups{syncer: s, messageIDs: fetchIDs, validationIDs: inconclusiveRefreshes}
		for i, fetch := range groups.all(ctx) {
			// A canceled page will be retried. Don't write a failure for
			// every message still buffered or waiting to be fetched.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sourceMessageID := fetchIDs[i]
			existing, alreadyExists := existingMap[sourceMessageID]
			pendingRefresh, needsRawComparison :=
				inconclusiveRefreshes[sourceMessageID]
			raw := fetch.Message

			if raw == nil {
				if kind, gone := messageGoneKind(fetch.Err); gone {
					s.logger.Debug("skipping message deleted before fetch", "id", sourceMessageID)
					s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseFetch, store.SyncRunItemStatusSkipped, kind, fetch.Err)
					if !alreadyExists {
						result.skipped++
					}
					result.acknowledged = append(result.acknowledged, sourceMessageID)
					continue
				}
				errMsg := syncItemErrorMessage(fetch.Err, errRawBatchMissing.Error())
				s.logger.Warn("failed to fetch message", "id", sourceMessageID, "error", errMsg)
				if !alreadyExists {
					if err := s.recordAcquisitionFailure(syncID, sourceMessageID, syncItemPhaseFetch, syncItemKindFetchError, fetch.Err); err != nil {
						return nil, err
					}
				} else {
					s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseFetch, store.SyncRunItemStatusError, syncItemKindFetchError, fetch.Err)
				}
				checkpoint.ErrorsCount++
				continue
			}
			// A refresh restores an archived message whose original is missing,
			// even in Spam or Trash; only new mail there is skipped.
			_, archived := refreshArchived[sourceMessageID]
			if !alreadyExists && !archived && s.skipGmailAcquisition(syncID, sourceMessageID, raw.LabelIDs) {
				result.skipped++
				continue
			}
			if err := s.validateRefreshLabelCatalog(raw.LabelIDs, labelMap); err != nil {
				return nil, fmt.Errorf("refresh labels for %s: %w", sourceMessageID, err)
			}
			if needsRawComparison && raw.Raw == nil {
				err := errors.New(
					"inconclusive IMAP identity returned a dedup stub")
				s.logger.Warn("failed to compare existing message identity",
					"id", sourceMessageID, "error", err)
				s.recordSyncItem(
					syncID,
					sourceMessageID,
					syncItemPhaseIngest,
					store.SyncRunItemStatusError,
					syncItemKindIngestError,
					err,
				)
				checkpoint.ErrorsCount++
				continue
			}
			// Non-nil stub with nil Raw signals a cross-mailbox
			// dedup skip (e.g. same message in All Mail and Trash).
			// Distinct from []byte{} which is a genuine empty body.
			duplicate := raw.Raw == nil || raw.SharedMessageID != "" && alreadyExists && !needsRawComparison
			if raw.SharedMessageID != "" && !alreadyExists {
				duplicate, err = s.matchArchivedIMAPCopy(ctx, sourceID, raw)
				if err != nil {
					s.logger.Warn("failed to compare emails that share a Message-ID",
						"id", sourceMessageID, "error", err)
					s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseIngest, store.SyncRunItemStatusError, syncItemKindIngestError, err)
					checkpoint.ErrorsCount++
					continue
				}
			}
			if duplicate {
				if s.relocationCompositeProtected(sourceMessageID) {
					// Never acknowledge a failed relocation target's key
					// through a dedup stub.
					s.logger.Warn("deferring IMAP composite key of a failed relocation target",
						"id", sourceMessageID)
					continue
				}
				if !alreadyExists {
					result.skipped++
				}
				result.acknowledged = append(result.acknowledged, sourceMessageID)
				continue
			}

			if needsRawComparison {
				archivedRaw, err := s.imapRawHash(ctx, existing.ID)
				if err != nil {
					s.logger.Warn("failed to load archived message for identity comparison",
						"id", sourceMessageID, "error", err)
					s.recordSyncItem(
						syncID,
						sourceMessageID,
						syncItemPhaseIngest,
						store.SyncRunItemStatusError,
						syncItemKindIngestError,
						err,
					)
					checkpoint.ErrorsCount++
					continue
				}
				if archivedRaw == sha256.Sum256(raw.Raw) {
					changed, err := s.reconcileValidatedMessageLabels(
						ctx,
						existing.ID, existing.RFC822MessageID.String,
						sourceMessageID,
						pendingRefresh.rfc822MessageID,
						pendingRefresh.labelIDs,
						pendingRefresh.snapshotComplete,
					)
					if err != nil {
						s.logger.Warn("failed to refresh raw-validated message labels",
							"id", sourceMessageID, "error", err)
						s.recordSyncItem(
							syncID,
							sourceMessageID,
							syncItemPhaseIngest,
							store.SyncRunItemStatusError,
							syncItemKindIngestError,
							err,
						)
						checkpoint.ErrorsCount++
						continue
					}
					if changed {
						result.updated++
						result.skipped--
					}
					result.acknowledged = append(
						result.acknowledged, sourceMessageID)
					summary.BytesDownloaded += int64(len(raw.Raw))
					continue
				}

				if s.relocationRowProtected(existing.ID, sourceMessageID) {
					// Same protection as the label path: never consume the
					// old composite key of a failed relocation target.
					s.logger.Warn("deferring reused IMAP composite key of a failed relocation target",
						"id", sourceMessageID)
					continue
				}
				if err := s.preserveReusedIMAPSource(
					ctx,
					existing.ID, sourceMessageID); err != nil {
					s.logger.Warn("failed to preserve reused IMAP source ID",
						"id", sourceMessageID, "error", err)
					s.recordSyncItem(
						syncID,
						sourceMessageID,
						syncItemPhaseIngest,
						store.SyncRunItemStatusError,
						syncItemKindIngestError,
						err,
					)
					checkpoint.ErrorsCount++
					continue
				}
				delete(existingMap, sourceMessageID)
				alreadyExists = false
				result.skipped--
			}

			if alreadyExists {
				changed := false
				if !s.defersAuthoritativeLabelReconciliation() {
					changed, err = s.store.ReconcileMessageLabels(
						ctx,
						existing.ID,
						labelIDsFor(raw.LabelIDs, labelMap),
						false,
					)
					if err != nil {
						s.logger.Warn("failed to merge existing message labels",
							"id", sourceMessageID, "error", err)
						s.recordSyncItem(syncID, sourceMessageID, syncItemPhaseIngest, store.SyncRunItemStatusError, syncItemKindIngestError, err)
						checkpoint.ErrorsCount++
						continue
					}
				}
				if changed {
					result.updated++
					result.skipped--
				}
				result.acknowledged = append(result.acknowledged, sourceMessageID)
				summary.BytesDownloaded += int64(len(raw.Raw))
				continue
			}

			// Track oldest message date for progress display
			// Gmail returns messages newest-to-oldest, so oldest shows where we've reached
			if raw.InternalDate > 0 {
				// .UTC() to match how InternalDate is normalized everywhere
				// else (the stored message date and parsed.Date both use
				// .UTC()); without it oldestDate carries the local zone and
				// callers reading its calendar day are off by one east of UTC.
				msgDate := time.UnixMilli(raw.InternalDate).UTC()
				if result.oldestDate.IsZero() || msgDate.Before(result.oldestDate) {
					result.oldestDate = msgDate
				}
			}

			threadID := threadIDs[sourceMessageID]
			updated, err := s.ingestMessage(
				ctx, sourceID, raw, threadID, labelMap)
			_, committed := errors.AsType[*committedMessageError](err)
			if err == nil || committed {
				if _, marked := markedGmailMessageIDs[sourceMessageID]; marked {
					if _, clearErr := s.clearRestoredGmailMessage(ctx, sourceID, sourceMessageID, raw.LabelIDs); clearErr != nil {
						return nil, fmt.Errorf("clear Gmail deletion mark for restored message %s: %w", sourceMessageID, clearErr)
					}
				}
			}
			if err := finishIngest(raw, updated, err); err != nil {
				return nil, err
			}
		}
		if groups.err != nil {
			if ctx.Err() == nil {
				s.recordMissingGroups(syncID, &groups, checkpoint)
			}
			return nil, fmt.Errorf("fetch messages: %w", groups.err)
		}

		// Newly-persisted messages get embed_gen = NULL by column default,
		// so the scan-and-fill embed worker picks them up automatically on
		// its next run — no sync-time enqueue step is needed.
	}

	return result, nil
}

// Full performs a full synchronization.
func (s *Syncer) Full(ctx context.Context, email string) (summary *gmail.SyncSummary, err error) {
	sourceType := s.opts.SourceType
	if sourceType == "" {
		sourceType = sourceTypeGmail
	}
	if err := s.validateLabelRefreshOptions(sourceType); err != nil {
		return nil, err
	}
	source, err := s.store.GetOrCreateSource(sourceType, email)
	if err != nil {
		return nil, fmt.Errorf("get/create source: %w", err)
	}
	return s.FullWithFinalizer(ctx, source, nil)
}

// FullWithFinalizer performs a full synchronization and runs finalizer before
// releasing source ownership. The source must be the persisted row selected by
// the caller so execution locks and operation attribution use that exact row.
func (s *Syncer) FullWithFinalizer(
	ctx context.Context,
	source *store.Source,
	finalizer func(*gmail.SyncSummary) error,
) (summary *gmail.SyncSummary, err error) {
	if source == nil || source.ID == 0 {
		return nil, errors.New("full sync: persisted source is required")
	}
	resolvedSource := *source
	sourceType := resolvedSource.SourceType
	if sourceType == "" {
		sourceType = sourceTypeGmail
		resolvedSource.SourceType = sourceType
	}
	if err := s.validateLabelRefreshOptions(sourceType); err != nil {
		return nil, err
	}
	return s.runWithSyncExecution(ctx, resolvedSource.ID, func(execution *store.SyncExecution) (*gmail.SyncSummary, error) {
		if sourceType == sourceTypeGmail {
			prior, priorErr := s.store.GetLatestCheckpointedSyncContext(ctx, resolvedSource.ID)
			if priorErr != nil && !errors.Is(priorErr, store.ErrSyncRunNotFound) {
				return nil, fmt.Errorf("check checkpointed history recovery: %w", priorErr)
			}
			if isPinnedHistoryRecovery(prior) {
				if s.opts.RefreshLabels {
					s.logger.Warn("resuming pending Gmail History recovery; this also reconciles missing messages")
				}
				return s.recoverExpiredHistory(ctx, &resolvedSource, execution)
			}
		}
		summary, err := s.full(ctx, &resolvedSource, false, execution)
		if err != nil {
			return nil, err
		}
		if finalizer != nil {
			if err := finalizer(summary); err != nil {
				return nil, fmt.Errorf("finalize full sync: %w", err)
			}
		}
		return summary, nil
	})
}

func (s *Syncer) validateLabelRefreshOptions(sourceType string) error {
	if !s.opts.RefreshLabels {
		return nil
	}
	if sourceType != sourceTypeGmail || (s.opts.SourceType != "" && s.opts.SourceType != sourceTypeGmail) {
		return errors.New("label refresh requires a Gmail source")
	}
	if s.opts.Query != "" || s.opts.Limit != 0 {
		return errors.New("label refresh requires an unfiltered, unlimited full sync")
	}
	if _, ok := s.client.(messageLabelBatchReader); !ok || !s.labelsSnapshotComplete() {
		return errors.New("label refresh requires complete Gmail label metadata")
	}
	return nil
}

func (s *Syncer) validateRefreshLabelCatalog(labelIDs []string, labelMap map[string]int64) error {
	if s.opts.RefreshLabels {
		for _, id := range labelIDs {
			if _, exists := labelMap[id]; !exists {
				return fmt.Errorf("gmail returned label %q, which was created after this refresh started; run sync-full --refresh-labels again to continue", id)
			}
		}
	}
	return nil
}

func (s *Syncer) runWithSyncExecution(
	ctx context.Context,
	sourceID int64,
	run func(*store.SyncExecution) (*gmail.SyncSummary, error),
) (summary *gmail.SyncSummary, err error) {
	execution, err := s.store.AcquireSyncExecutionContext(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("acquire source %d sync ownership: %w", sourceID, err)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = execution.Release()
			panic(recovered)
		}
		if releaseErr := execution.Release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	src, err := s.store.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("load source %d: %w", sourceID, err)
	}
	if src != nil {
		rederive.Heal(ctx, s.logger, s.store, src)
	}
	return run(execution)
}

// RecoverExpiredHistory rebuilds the archive from a complete Gmail listing,
// reconciles source-presence metadata, then consumes changes made after the
// full run pinned its starting history cursor.
func (s *Syncer) RecoverExpiredHistory(
	ctx context.Context, source *store.Source,
) (*gmail.SyncSummary, error) {
	if source == nil {
		return nil, errors.New("recover expired history: no source provided")
	}
	if source.SourceType != sourceTypeGmail {
		return nil, fmt.Errorf("recover expired history: source %d is %s, not gmail", source.ID, source.SourceType)
	}
	if err := s.validateHistoryRecoveryOptions(); err != nil {
		return nil, err
	}
	return s.runWithSyncExecution(ctx, source.ID, func(execution *store.SyncExecution) (*gmail.SyncSummary, error) {
		return s.recoverExpiredHistory(ctx, source, execution)
	})
}

func (s *Syncer) validateHistoryRecoveryOptions() error {
	if s.opts.Query != "" || s.opts.Limit > 0 {
		return errors.New("recover expired history requires an unfiltered, unlimited full sync")
	}
	return nil
}

func (s *Syncer) recoverExpiredHistory(
	ctx context.Context, source *store.Source, execution *store.SyncExecution,
) (*gmail.SyncSummary, error) {
	if s.opts.RefreshLabels {
		// Recovery keeps its own observation, retry, and cursor policy for
		// both its scan and its catch-up; it already refreshes labels.
		scoped := *s
		opts := *s.opts
		opts.RefreshLabels = false
		scoped.opts = &opts
		s = &scoped
	}
	return s.recoverExpiredHistoryAttempt(ctx, source, execution, true)
}

// A handoff can itself age out during a long recovery. Rebuild once per
// invocation, and leave a durable recovery if Gmail expires that baseline too.
func (s *Syncer) recoverExpiredHistoryAttempt(
	ctx context.Context, source *store.Source, execution *store.SyncExecution, allowRestart bool,
) (*gmail.SyncSummary, error) {
	if err := s.validateHistoryRecoveryOptions(); err != nil {
		return nil, err
	}
	fullSummary, err := s.full(ctx, source, true, execution)
	if err != nil {
		return nil, fmt.Errorf("recover expired history: full sync: %w", err)
	}
	refreshed, err := s.store.GetSourceByIDContext(ctx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("recover expired history: reload source: %w", err)
	}
	refreshed.SyncCursor = sql.NullString{String: strconv.FormatUint(fullSummary.FinalHistoryID, 10), Valid: true}
	catchup, err := s.incrementalWithRecovery(ctx, refreshed, execution, true)
	if errors.Is(err, ErrHistoryExpired) && allowRestart {
		restarted := *s
		opts := *s.opts
		opts.NoResume = true
		restarted.opts = &opts
		return restarted.recoverExpiredHistoryAttempt(ctx, source, execution, false)
	}
	if err != nil {
		return nil, fmt.Errorf("recover expired history: catch up from full-sync cursor: %w", err)
	}
	fullSummary.MessagesFound += catchup.MessagesFound
	fullSummary.MessagesAdded += catchup.MessagesAdded
	fullSummary.MessagesUpdated += catchup.MessagesUpdated
	fullSummary.MessagesSkipped += catchup.MessagesSkipped
	fullSummary.BytesDownloaded += catchup.BytesDownloaded
	fullSummary.Errors += catchup.Errors
	fullSummary.EndTime = catchup.EndTime
	fullSummary.Duration = fullSummary.EndTime.Sub(fullSummary.StartTime)
	fullSummary.FinalHistoryID = catchup.FinalHistoryID
	fullSummary.SyncRunID = catchup.SyncRunID
	s.progress.OnComplete(fullSummary)
	return fullSummary, nil
}

// IncrementalWithHistoryRecovery resumes an interrupted history recovery
// before starting a new incremental run. If Gmail reports an expired cursor,
// it starts recovery immediately. onRecovery runs before the potentially long
// recovery; resumed distinguishes a saved recovery from a newly expired cursor.
func (s *Syncer) IncrementalWithHistoryRecovery(
	ctx context.Context, source *store.Source, onRecovery func(resumed bool),
) (*gmail.SyncSummary, error) {
	if source == nil {
		return nil, errors.New("no source provided - run full sync first")
	}
	if s.opts.RefreshLabels {
		return nil, errors.New("label refresh requires a full sync")
	}
	return s.runWithSyncExecution(ctx, source.ID, func(execution *store.SyncExecution) (*gmail.SyncSummary, error) {
		return s.incrementalWithHistoryRecovery(ctx, source, onRecovery, execution)
	})
}

func (s *Syncer) incrementalWithHistoryRecovery(
	ctx context.Context,
	source *store.Source,
	onRecovery func(resumed bool),
	execution *store.SyncExecution,
) (*gmail.SyncSummary, error) {
	prior, err := s.store.GetLatestCheckpointedSyncContext(ctx, source.ID)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("check checkpointed history recovery: %w", err)
	}
	if prior != nil && prior.Status == store.SyncStatusRunning {
		return nil, fmt.Errorf("source %d sync %d: %w", source.ID, prior.ID, store.ErrSyncAlreadyActive)
	}
	if isPinnedHistoryRecovery(prior) {
		if s.opts.GmailStopOnExpiredHistory {
			return nil, &HistoryRecoveryStoppedError{SourceID: source.ID, Identifier: source.Identifier}
		}
		if onRecovery != nil {
			onRecovery(true)
		}
		return s.recoverExpiredHistory(ctx, source, execution)
	}

	summary, err := s.incremental(ctx, source, execution)
	if !errors.Is(err, ErrHistoryExpired) {
		return summary, err
	}
	if s.opts.GmailStopOnExpiredHistory {
		return nil, &HistoryRecoveryStoppedError{SourceID: source.ID, Identifier: source.Identifier}
	}
	if onRecovery != nil {
		onRecovery(false)
	}
	return s.recoverExpiredHistory(ctx, source, execution)
}

func (s *Syncer) full(
	ctx context.Context,
	source *store.Source,
	reconcilePresence bool,
	execution *store.SyncExecution,
) (summary *gmail.SyncSummary, err error) {
	startTime := time.Now()
	summary = &gmail.SyncSummary{StartTime: startTime}

	// Recovery has its own phase protocol and cannot reuse an ordinary
	// full-sync checkpoint, even if it pinned a History boundary.
	var state *syncState
	if reconcilePresence {
		state, err = s.initHistoryRecoveryState(ctx, source.ID, execution)
	} else {
		state, err = s.initSyncState(ctx, source.ID, execution)
	}
	if err != nil {
		return nil, err
	}
	scoped := *s
	scoped.store = s.store.ScopedToSync(source.ID, state.syncID)
	scoped.failedRelocationGuards = newFailedRelocationGuards()
	if s.opts.SourceType == sourceTypeIMAP {
		scoped.imapRawHashes = make(map[int64]imapRawHash)
	}
	scoped.requireLabelRefresh = reconcilePresence || s.opts.RefreshLabels
	s = &scoped
	summary.SyncRunID = state.syncID

	if s.opts.SourceType != sourceTypeIMAP {
		if err := s.initAcquisitionReplay(ctx, source.ID, state.syncID); err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("find pending acquisition replays: %w", err)
		}
	}
	summary.WasResumed = state.wasResumed
	summary.ResumedFromToken = state.pageToken

	// Defer failure handling — recover from panics and return as error
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			s.logger.Error("sync panic recovered", "panic", r, "stack", string(stack))
			if failErr := s.store.FailSync(state.syncID, fmt.Sprintf("panic: %v", r)); failErr != nil {
				s.logger.Error("failed to record sync failure", "error", failErr)
			}
			summary = nil
			err = fmt.Errorf("sync panicked: %v", r)
		}
	}()

	if reconcilePresence && state.handoffCursor != "" {
		if err := s.saveFullCheckpoint(ctx, state); err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("inherit Gmail recovery checkpoint: %w", err)
		}
	}

	// Get profile to verify connection and get historyId
	profile, err := s.client.GetProfile(ctx)
	if err != nil {
		s.failStoppedSync(state.syncID, err)
		return nil, fmt.Errorf("get profile: %w", err)
	}
	if err := s.refreshProfileIdentity(ctx, source, profile); err != nil {
		s.failStoppedSync(state.syncID, err)
		return nil, err
	}
	handoffHistoryID := profile.HistoryID
	isUnrestrictedGmailFull := source.SourceType == sourceTypeGmail && s.opts.Query == "" && s.opts.Limit == 0
	if isUnrestrictedGmailFull {
		if state.handoffCursor == "" {
			state.handoffCursor = strconv.FormatUint(profile.HistoryID, 10)
			if reconcilePresence {
				if err := s.saveFullCheckpoint(ctx, state); err != nil {
					s.failStoppedSync(state.syncID, err)
					return nil, fmt.Errorf("pin Gmail history recovery cursor: %w", err)
				}
			}
		} else {
			handoffHistoryID, err = strconv.ParseUint(state.handoffCursor, 10, 64)
			if err != nil {
				s.failStoppedSync(state.syncID, err)
				return nil, fmt.Errorf("parse Gmail full-sync history cursor %q: %w", state.handoffCursor, err)
			}
		}
	}

	s.logger.Info("syncing account", "email", profile.EmailAddress, "messages", profile.MessagesTotal)

	// Sync labels
	labelMap, err := s.syncLabels(ctx, source.ID)
	if err != nil {
		s.failStoppedSync(state.syncID, err)
		return nil, fmt.Errorf("sync labels: %w", err)
	}

	// Settle any discovery debt a previous run parked before this run adds to it.
	s.drainIdentityDiscoveryBacklog(ctx, source.ID)

	// List and sync messages
	var totalEstimate int64
	var discoveryHealth pageDiscoveryHealth
	if s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail {
		replayed, err := s.replayLocalMaterialization(ctx, state.syncID, source.ID, state.checkpoint)
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, err
		}
		if len(replayed) > 0 {
			discoveryHealth.observe(s.runPageIdentityDiscovery(ctx, source.ID, replayed))
			if err := ctx.Err(); err != nil {
				s.failStoppedSync(state.syncID, err)
				return nil, err
			}
			// An empty Gmail listing saves no page checkpoint, so record
			// replay failures in the stored run before enumeration.
			if err := s.saveFullCheckpoint(ctx, state); err != nil {
				if s.requireLabelRefresh {
					s.failStoppedSync(state.syncID, err)
					return nil, fmt.Errorf("save local replay checkpoint: %w", err)
				}
				s.logger.Warn("failed to save checkpoint", "error", err)
			}
		}
	}
	firstPage := true
	pageToken := state.pageToken
	seen := map[string]bool{}

	for !reconcilePresence || state.recoveryPhase == recoveryEnumerate {
		seen[pageToken] = true
		// List messages
		listResp, err := s.listAcquisitionMessages(ctx, pageToken)
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("list messages: %w", err)
		}
		if listResp.NextPageToken != "" && seen[listResp.NextPageToken] {
			err = fmt.Errorf("list messages: page token repeated %q", listResp.NextPageToken)
			s.failStoppedSync(state.syncID, err)
			return nil, err
		}

		if firstPage {
			totalEstimate = listResp.ResultSizeEstimate
			s.progress.OnStart(totalEstimate)
			firstPage = false
		}

		if len(listResp.Messages) == 0 {
			if listResp.NextPageToken == "" {
				break
			}
			pageToken = listResp.NextPageToken
			continue
		}

		// Enforce limit by truncating before the expensive content download
		if s.opts.Limit > 0 {
			remaining := int64(s.opts.Limit) - state.checkpoint.MessagesProcessed
			if remaining <= 0 {
				break
			}
			if int64(len(listResp.Messages)) > remaining {
				listResp.Messages = listResp.Messages[:int(remaining)]
			}
		}

		errorsBeforePage := state.checkpoint.ErrorsCount
		result, err := s.processBatch(ctx, state.syncID, source.ID, listResp, labelMap, state.checkpoint, summary)
		if err == nil {
			state.checkpoint.MessagesUpdated += result.updated
			discoveryHealth.observe(s.runPageIdentityDiscovery(ctx, source.ID, result.sourceMessageIDs))
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = fmt.Errorf("sync canceled during identity discovery: %w", ctxErr)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				state.checkpoint.ErrorsCount = errorsBeforePage // The next attempt retries this page.
			}
			if checkpointErr := s.saveFullCheckpoint(context.WithoutCancel(ctx), state); checkpointErr != nil {
				s.logger.Warn("failed to save checkpoint before failing sync", "error", checkpointErr)
			}
			s.failStoppedSync(state.syncID, err)
			return nil, err
		}
		if ack, ok := s.client.(messageAcknowledger); ok && len(result.acknowledged) > 0 {
			ack.AcknowledgeMessages(ctx, result.acknowledged)
		}

		state.checkpoint.MessagesProcessed += result.processed

		// Report current position date before progress (so UI shows consistent state)
		if !result.oldestDate.IsZero() {
			if p, ok := s.progress.(gmail.SyncProgressWithDate); ok {
				p.OnLatestDate(result.oldestDate)
			}
		}

		// Report progress
		s.progress.OnProgress(state.checkpoint.MessagesProcessed, state.checkpoint.MessagesAdded, result.skipped)

		// Save checkpoint, even if canceled: the page's messages are committed.
		// While relocation targets remain failed, the saved cursor stays empty.
		// The resume query only picks up runs with a non-empty cursor_before,
		// so the next attempt is a fresh full replan whose first page carries
		// the forced targets ahead of any ordinary routing — the run-scoped
		// guards cannot be lost across a resume boundary. Production IMAP syncs
		// disable resume anyway (session-local page offsets).
		pageToken = listResp.NextPageToken
		state.checkpoint.PageToken = pageToken
		if reconcilePresence && pageToken == "" {
			state.recoveryPhase = recoveryReconcile
		}
		if s.relocationGuardsActive() {
			state.checkpoint.PageToken = ""
		}
		if err := s.saveFullCheckpoint(context.WithoutCancel(ctx), state); err != nil {
			if s.requireLabelRefresh {
				s.failStoppedSync(state.syncID, err)
				return nil, fmt.Errorf("save Gmail full-sync page: %w", err)
			}
			s.logger.Warn("failed to save checkpoint", "error", err)
		}

		// Stop if we've hit the limit
		if s.opts.Limit > 0 && state.checkpoint.MessagesProcessed >= int64(s.opts.Limit) {
			break
		}

		// No more pages
		if pageToken == "" {
			break
		}
	}

	if reconcilePresence && state.recoveryPhase == recoveryEnumerate {
		state.recoveryPhase = recoveryReconcile
		state.checkpoint.PageToken = ""
		if err := s.saveFullCheckpoint(ctx, state); err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("checkpoint Gmail reconciliation phase: %w", err)
		}
	}
	if reconcilePresence && state.recoveryPhase == recoveryReconcile {
		if s.opts.GmailSkipSpamTrash {
			if err := s.refreshArchivedSpamTrashLabels(ctx, state, source.ID, labelMap, summary); err != nil {
				s.failStoppedSync(state.syncID, err)
				return nil, err
			}
		}
		present, err := s.listCompleteMessageSnapshot(ctx)
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, err
		}
		reconciled, err := s.store.ReconcileSourceMessageSnapshot(ctx, source.ID, present)
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("reconcile Gmail message snapshot: %w", err)
		}
		if reconciled > 0 {
			s.logger.Info("reconciled Gmail source deletions", "source_id", source.ID, "messages", reconciled)
		}
		state.recoveryPhase = recoveryCatchup
		state.acquisition = &recoveryCounts{
			Processed: state.checkpoint.MessagesProcessed,
			Added:     state.checkpoint.MessagesAdded,
			Updated:   state.checkpoint.MessagesUpdated,
			Errors:    state.checkpoint.ErrorsCount,
		}
		if err := s.saveFullCheckpoint(ctx, state); err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("checkpoint Gmail catch-up phase: %w", err)
		}
	}

	// Debt parked by an earlier page of this run is settled now, provided the
	// run showed discovery recovering.
	if discoveryHealth.shouldDrainAtCompletion() {
		s.drainIdentityDiscoveryBacklog(ctx, source.ID)
	}

	// A full scan does not consume History. Even a label refresh is a sequence
	// of per-message observations, so preserve the consumed cursor until an
	// incremental replays pending changes and deletions.
	// A first full sync seeds its starting cursor. Recovery publishes after catch-up.
	completionHistoryID := handoffHistoryID
	if !reconcilePresence && isUnrestrictedGmailFull {
		current, err := s.store.GetSourceByIDContext(ctx, source.ID)
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, fmt.Errorf("read saved sync progress: %w", err)
		}
		if currentHistoryID, err := strconv.ParseUint(current.SyncCursor.String, 10, 64); err == nil && currentHistoryID > 0 {
			completionHistoryID = currentHistoryID
		}
	}
	historyIDStr := strconv.FormatUint(completionHistoryID, 10)
	if state.checkpoint.ErrorsCount > 0 {
		s.logger.Warn("full sync completed with errors",
			"errors", state.checkpoint.ErrorsCount,
			"history_id", historyIDStr)
	}
	// Complete ordinary full sync before best-effort provider maintenance;
	// recovery remains paused and discoverable for catch-up.
	if reconcilePresence {
		// Keep the phase discoverable until catch-up publishes the source cursor.
		cp, err := state.durableCheckpoint()
		if err != nil {
			s.failStoppedSync(state.syncID, err)
			return nil, err
		}
		// A canceled run still records its terminal state.
		if err := s.store.PauseSyncWithCheckpoint(context.WithoutCancel(ctx), state.syncID, cp); err != nil {
			return nil, fmt.Errorf("pause Gmail recovery for catch-up: %w", err)
		}
	} else if err := s.completeSyncAndRunHook(ctx, state.syncID, historyIDStr, source, true); err != nil {
		return nil, err
	}

	// Fold what the WAL can give back without waiting on readers or writers.
	// A busy archive usually leaves frames behind; the daemon's daily SQLite
	// maintenance truncates the WAL off-peak.
	if err := s.store.CheckpointWALPassive(ctx); err != nil {
		s.logger.Debug("wal checkpoint after sync incomplete", "error", err)
	}

	// Build summary
	summary.EndTime = time.Now()
	summary.Duration = summary.EndTime.Sub(summary.StartTime)
	summary.MessagesFound = state.checkpoint.MessagesProcessed
	summary.MessagesAdded = state.checkpoint.MessagesAdded
	summary.MessagesUpdated = state.checkpoint.MessagesUpdated
	summary.MessagesSkipped = state.checkpoint.MessagesProcessed - state.checkpoint.MessagesAdded - state.checkpoint.MessagesUpdated
	summary.Errors = state.checkpoint.ErrorsCount
	summary.FinalHistoryID = completionHistoryID

	if !reconcilePresence {
		s.progress.OnComplete(summary)
	}
	return summary, nil
}

func (s *Syncer) listCompleteMessageSnapshot(ctx context.Context) (map[string]struct{}, error) {
	lister, ok := s.client.(gmail.CompleteMessageSnapshotReader)
	if !ok {
		return nil, errors.New("complete Gmail message snapshot is unavailable")
	}

	present := make(map[string]struct{})
	seen := map[string]bool{}
	pageToken := ""
	for {
		seen[pageToken] = true
		response, err := lister.ListCompleteMessageSnapshot(ctx, pageToken)
		if err != nil {
			return nil, fmt.Errorf("list complete Gmail message snapshot: %w", err)
		}
		for _, message := range response.Messages {
			present[message.ID] = struct{}{}
		}
		next := response.NextPageToken
		if next == "" {
			return present, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("list complete Gmail message snapshot: page token repeated %q", next)
		}
		pageToken = next
	}
}

// syncLabels syncs all labels and returns a map of Gmail label ID to internal ID.
func (s *Syncer) syncLabels(ctx context.Context, sourceID int64) (map[string]int64, error) {
	labels, err := s.client.ListLabels(ctx)
	if err != nil {
		return nil, err
	}

	labelInfos := make(map[string]store.LabelInfo)
	for _, l := range labels {
		labelType := l.Type
		if labelType == "" {
			labelType = "user"
			if store.IsSystemLabel(l.ID) {
				labelType = labelTypeSystem
			}
		}
		labelInfos[l.ID] = store.LabelInfo{
			Name:       l.Name,
			Type:       labelType,
			SystemRole: l.SystemRole,
		}
	}

	return s.store.EnsureLabelsBatch(ctx, sourceID, labelInfos)
}

// messageData holds all parsed data for a message before persistence.
type messageData struct {
	relayType         string
	relayValue        string
	originalMessageID string // Parsed identity evidence, before omission from new projections.
	metadata          *sql.NullString
	message           *store.Message
	threadID          string
	conversationType  string
	conversationTitle string
	bodyText          string
	bodyHTML          string
	rawMIME           []byte
	from              []mime.Address
	to                []mime.Address
	cc                []mime.Address
	bcc               []mime.Address
	gmailLabelIDs     []string
	attachments       []mime.Attachment
	mimeIncomplete    bool
	participantMap    map[string]int64
}

// resolvePreparedMessage performs the store-mutating resolution needed by
// ordinary ingest after pure MIME preparation and deduplication have finished.
func (s *Syncer) resolvePreparedMessage(ctx context.Context, data *messageData) (*messageData, error) {
	allAddresses := make([]mime.Address, 0, len(data.from)+len(data.to)+len(data.cc)+len(data.bcc))
	if data.relayType == "" {
		allAddresses = append(allAddresses, data.from...)
	}
	allAddresses = append(allAddresses, data.to...)
	allAddresses = append(allAddresses, data.cc...)
	allAddresses = append(allAddresses, data.bcc...)
	participantMap, err := s.store.EnsureParticipantsBatch(ctx, allAddresses)
	if err != nil {
		return nil, fmt.Errorf("ensure participants: %w", err)
	}
	if data.relayType != "" {
		id, err := s.store.EnsureParticipantByIdentifierContext(ctx, data.relayType, data.relayValue, strings.TrimSpace(data.from[0].Name))
		if err != nil {
			return nil, fmt.Errorf("ensure relay author: %w", err)
		}
		data.message.SenderID = sql.NullInt64{Int64: id, Valid: true}
	}

	if data.relayType == "" && len(data.from) > 0 && data.from[0].Email != "" {
		if id, ok := participantMap[data.from[0].Email]; ok {
			data.message.SenderID = sql.NullInt64{Int64: id, Valid: true}
		}
	}

	var conversationID int64
	if data.conversationType == conversationTypeChat {
		conversationID, err = s.store.EnsureConversationWithTypeContext(
			ctx,
			data.message.SourceID, data.threadID, data.conversationType, data.conversationTitle,
		)
	} else {
		conversationID, err = s.store.EnsureConversation(
			ctx,
			data.message.SourceID, data.threadID, data.conversationTitle,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("ensure conversation: %w", err)
	}
	data.message.ConversationID = conversationID
	data.participantMap = participantMap
	return data, nil
}

// prepareMessage converts one provider payload into an immutable in-memory
// snapshot without touching the store. Repair selects strict parsing; ordinary
// ingest keeps recovery parsing and performs its writes only after this returns.
func (s *Syncer) prepareMessage(
	sourceID int64, raw *gmail.RawMessage, threadID string, strict bool,
) (*messageData, error) {
	// Validate raw MIME data exists
	if len(raw.Raw) == 0 {
		return nil, fmt.Errorf("missing raw MIME data for message %s", raw.ID)
	}

	// Fall back to raw.ThreadID if list response threadID is missing,
	// then to message ID as last resort
	if threadID == "" {
		threadID = raw.ThreadID
		if threadID == "" {
			threadID = raw.ID
		}
	}

	rawSnippet := raw.Snippet
	if s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail {
		// Gmail's API returns snippet HTML-escaped (for example &#39;, &amp;).
		// Unescape once before UTF-8 and NUL sanitization so the stored preview
		// and MIME-recovery fallback subject are plain text.
		rawSnippet = html.UnescapeString(rawSnippet)
	}
	snippet := textutil.ReplaceNUL(textutil.EnsureUTF8(rawSnippet))

	// Parse MIME - on failure, salvage headers and store a placeholder body
	// (threading override for IMAP happens after parsing below)
	var parsed *mime.Message
	var parseErr error
	if strict {
		parsed, parseErr = mime.Parse(raw.Raw)
		if parseErr != nil {
			return nil, fmt.Errorf("strictly parse MIME message %s: %w", raw.ID, parseErr)
		}
		if parsed.Incomplete {
			return nil, fmt.Errorf("strictly parse MIME message %s: parsed message is incomplete", raw.ID)
		}
	} else {
		parsed, parseErr = mime.ParseWithRecovery(
			raw.Raw,
			extractSubjectFromSnippet(snippet),
		)
	}
	if parseErr != nil {
		// Extract just the first line of error (enmime includes full stack traces)
		errMsg := textutil.FirstLine(parseErr.Error())
		s.logger.Warn("MIME parse failed, storing partial message",
			"id", raw.ID,
			"error", errMsg)
	}

	originalMessageID := parsed.MessageID
	parsed.OmitNULIdentities()

	// For IMAP sources, the API provides no real thread info —
	// ThreadID is just the composite message ID. Derive a thread
	// key from MIME threading headers to group related messages
	// into conversations.
	if s.opts.SourceType == sourceTypeIMAP {
		if derived := deriveThreadKey(parsed); derived != "" {
			threadID = derived
		}
	}

	// Ensure all text fields are valid UTF-8
	subject := textutil.EnsureUTF8(parsed.Subject)
	bodyText := textutil.EnsureUTF8(parsed.GetBodyText())
	bodyHTML := textutil.EnsureUTF8(parsed.BodyHTML)

	// Ensure participant names are valid UTF-8 before database insertion
	ensureAddressUTF8(parsed.From)
	ensureAddressUTF8(parsed.To)
	ensureAddressUTF8(parsed.Cc)
	ensureAddressUTF8(parsed.Bcc)

	// Ensure attachment filenames and content types are valid UTF-8
	for i := range parsed.Attachments {
		parsed.Attachments[i].Filename = textutil.EnsureUTF8(parsed.Attachments[i].Filename)
		parsed.Attachments[i].ContentType = textutil.EnsureUTF8(parsed.Attachments[i].ContentType)
	}

	// Use placeholder for conversation matching only (subject can be empty for storage)
	convSubject := subject
	if convSubject == "" {
		convSubject = "(no subject)"
	}
	messageType := store.MessageTypeEmail
	conversationType := "email_thread"
	if s.isGmailChat(raw.LabelIDs) {
		messageType = store.MessageTypeGoogleChat
		conversationType = conversationTypeChat
	}

	// Build message record
	rfc822ID := sql.NullString{}
	if id := mime.StorableMessageID(parsed.MessageID); id != "" {
		rfc822ID = sql.NullString{String: id, Valid: true}
	}
	listID := sql.NullString{}
	if parsed.ListID != "" {
		listID = sql.NullString{String: parsed.ListID, Valid: true}
	}
	msg := &store.Message{
		SourceID:        sourceID,
		SourceMessageID: raw.ID,
		RFC822MessageID: rfc822ID,
		ListID:          listID,
		MessageType:     messageType,
		Subject:         sql.NullString{String: subject, Valid: subject != ""},
		Snippet:         sql.NullString{String: snippet, Valid: snippet != ""},
		SizeEstimate:    raw.SizeEstimate,
		HasAttachments:  len(parsed.Attachments) > 0,
		AttachmentCount: len(parsed.Attachments),
	}

	// Set dates - always store in UTC for consistent querying.
	now := time.Now().UTC()
	var fallbackDate time.Time
	if raw.InternalDate > 0 {
		fallbackDate = time.UnixMilli(raw.InternalDate).UTC()
		msg.InternalDate = sql.NullTime{Time: fallbackDate, Valid: true}
	}
	resolvedDate, dateSource := mime.ResolveMessageDate(
		parsed.Date,
		parsed.ReceivedDates,
		fallbackDate,
		now,
	)
	if !parsed.Date.IsZero() && !mime.IsPlausibleDate(parsed.Date, now) {
		s.logger.Warn(
			"ignored implausible email Date header",
			"id", raw.ID,
			"header_date", parsed.Date.UTC(),
			"replacement_source", dateSource,
		)
	}
	if !resolvedDate.IsZero() {
		msg.SentAt = sql.NullTime{Time: resolvedDate, Valid: true}
	}

	var metadata *sql.NullString
	if origin := s.imapContentOrigin(raw.ID); s.opts.SourceType == sourceTypeIMAP && origin != "" {
		encoded, err := json.Marshal(imapMessageMetadata{ContentOrigin: origin}, json.Deterministic(true))
		if err != nil {
			return nil, fmt.Errorf("encode IMAP content origin: %w", err)
		}
		metadata = &sql.NullString{String: string(encoded), Valid: true}
	}

	var relayType, relayValue string
	if messageType == store.MessageTypeEmail {
		relayType, relayValue = mime.RelayedSender(raw.Raw, parsed.From, mime.RelayedSenderRules(s.opts.RelayedSenders))
	}
	return &messageData{
		relayType: relayType, relayValue: relayValue,
		originalMessageID: originalMessageID,
		metadata:          metadata,
		message:           msg,
		threadID:          threadID,
		conversationType:  conversationType,
		conversationTitle: convSubject,
		bodyText:          bodyText,
		bodyHTML:          bodyHTML,
		rawMIME:           raw.Raw,
		from:              parsed.From,
		to:                parsed.To,
		cc:                parsed.Cc,
		bcc:               parsed.Bcc,
		gmailLabelIDs:     raw.LabelIDs,
		attachments:       parsed.Attachments,
		mimeIncomplete:    parsed.Incomplete,
	}, nil
}

func (s *Syncer) isGmailChat(labelIDs []string) bool {
	if s.opts.SourceType != "" && s.opts.SourceType != sourceTypeGmail {
		return false
	}
	return slices.Contains(labelIDs, labelIDChat)
}

// persistMessage stores a parsed message and all related data, returning
// the internal message ID to callers. No vector-search enqueue happens
// here: persisted rows leave embed_gen NULL (column default) and the
// scan-and-fill worker discovers them later.
func (s *Syncer) persistMessage(ctx context.Context, data *messageData, labelMap map[string]int64) (int64, error) {
	// Map Gmail label IDs to internal IDs
	var labelIDs []int64
	for _, gmailLabelID := range data.gmailLabelIDs {
		if internalID, ok := labelMap[gmailLabelID]; ok {
			labelIDs = append(labelIDs, internalID)
		}
	}

	// Build recipient sets
	recipients := []struct {
		typ   string
		addrs []mime.Address
	}{
		{"from", data.from},
		{"to", data.to},
		{"cc", data.cc},
		{"bcc", data.bcc},
	}
	var recipientSets []store.RecipientSet
	for _, r := range recipients {
		rs := buildRecipientSet(r.typ, r.addrs, data.participantMap)
		recipientSets = append(recipientSets, rs)
	}
	if data.relayType != "" {
		recipientSets[0] = store.RelayedFromRecipient(data.from[0], data.message.SenderID.Int64)
	}

	// Retain the original even if later file publication fails. A pending
	// acquisition is settled only after its required files have been stored.
	resolution := s.acquisitionResolution(data.message.SourceMessageID)
	materialize := s.opts.AttachmentsDir != "" && len(data.attachments) > 0
	work := s.requiredMaterialization(data)
	gmailMaterialization := (s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail) && work != 0
	if gmailMaterialization {
		if s.acquisitionSyncID == 0 {
			return 0, errors.New("materialization requires an active acquisition run")
		}
		// This obligation and RAW are one transaction. A process exit or a
		// rejected ledger write cannot leave committed RAW without retry debt.
		resolution = &store.SyncRunItem{SyncRunID: s.acquisitionSyncID, SourceMessageID: data.message.SourceMessageID,
			Phase: syncItemPhaseIngest, Status: store.SyncRunItemStatusError, ErrorKind: materializationKind(work), ErrorMessage: store.SyncRunItemFilesPendingMessage}
	}
	// Publish the search document with RAW before interruptible file I/O.
	messageID, err := s.store.PersistMessageContext(ctx, &store.MessagePersistData{
		Message:     data.message,
		Metadata:    data.metadata,
		BodyText:    sql.NullString{String: data.bodyText, Valid: data.bodyText != ""},
		BodyHTML:    sql.NullString{String: data.bodyHTML, Valid: data.bodyHTML != ""},
		RawMIME:     data.rawMIME,
		Recipients:  recipientSets,
		LabelIDs:    labelIDs,
		SyncRunItem: resolution,
		FTS: &store.FTSDoc{
			Subject:  data.message.Subject.String,
			Body:     data.bodyText,
			FromAddr: joinEmails(data.from),
			ToAddrs:  joinEmails(data.to),
			CcAddrs:  joinEmails(data.cc),
		},
	})
	if err != nil {
		return 0, err
	}
	s.rememberIMAPRaw(messageID, data.rawMIME)
	if gmailMaterialization {
		if s.pendingAcquisitions == nil {
			s.pendingAcquisitions = make(map[string]struct{})
		}
		if s.pendingAttachmentRepairs == nil {
			s.pendingAttachmentRepairs = make(map[string]materializationWork)
		}
		s.pendingAcquisitions[data.message.SourceMessageID] = struct{}{}
		s.pendingAttachmentRepairs[data.message.SourceMessageID] = work
	} else {
		delete(s.pendingAcquisitions, data.message.SourceMessageID)
	}
	// The message row is committed. Finish its local attachment writes so a
	// cancellation cannot leave them incomplete; image downloads stay cancellable.
	postCommit := context.WithoutCancel(ctx)

	// File I/O stays outside the RAW transaction. Gmail retains the expected
	// count on failure; IMAP keeps its existing best-effort subset statistics.
	var attachmentErr error
	mimeIncomplete := gmailMaterialization && work&materializeMIME != 0 && data.mimeIncomplete
	if work&materializeMIME != 0 && s.opts.AttachmentsDir == "" {
		attachmentErr = errors.Join(attachmentErr, errors.New("set an attachments directory to finish saving files"))
	}
	if materialize {
		for _, att := range data.attachments {
			if err := s.storeAttachment(postCommit, messageID, &att); err != nil {
				if s.opts.SourceType == sourceTypeIMAP {
					s.logger.Warn("failed to store attachment", "message", messageID, "attachment", att.Filename, "error", err)
					continue
				}
				attachmentErr = errors.Join(attachmentErr, fmt.Errorf("store attachment %q: %w", att.Filename, err))
			}
		}

		if attachmentErr == nil && !mimeIncomplete {
			attachmentErr = s.store.RecomputeMessageAttachmentStatsContext(postCommit, messageID)
			if attachmentErr != nil && s.opts.SourceType == sourceTypeIMAP {
				s.logger.Warn("failed to recompute attachment stats", "message", messageID, "error", attachmentErr)
				attachmentErr = nil
			}
		}
	}
	if attachmentErr == nil && (s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail) && (work&materializeMIME != 0 || !data.mimeIncomplete) {
		var outcomeErr error
		if mimeIncomplete {
			outcomeErr = s.deferAttachmentRepair(postCommit, data.message.SourceMessageID)
		} else {
			outcomeErr = s.resolveAttachmentRepair(postCommit, data.message.SourceMessageID)
		}
		if outcomeErr != nil {
			return messageID, &committedMessageError{messageID: messageID, err: outcomeErr}
		}
		if mimeIncomplete {
			// Only the decode deferral remains. A later image error must
			// not record the successful attachment writes as pending.
			s.pendingAttachmentRepairs[data.message.SourceMessageID] &^= materializeMIME
		}
	}
	if attachmentErr != nil {
		attachmentErr = fmt.Errorf("%w: %w", errAttachmentMaterialization, attachmentErr)
	}
	if work&archiveRemoteImages != 0 {
		imageErr := s.archiveMessageRemoteImages(ctx, messageID, data.bodyHTML, mimeIncomplete || attachmentErr != nil)
		if gmailMaterialization {
			if imageErr == nil && attachmentErr != nil {
				s.finishImageWork(data.message.SourceMessageID)
			}
			attachmentErr = errors.Join(attachmentErr, imageErr)
		}
	}

	if attachmentErr == nil && gmailMaterialization {
		attachmentErr = s.settleAcquisition(data.message.SourceMessageID)
	}
	if attachmentErr != nil {
		return messageID, &committedMessageError{messageID: messageID, err: attachmentErr}
	}
	return messageID, nil
}

// errDuplicateRFC822 signals that a message was skipped because
// another message with the same RFC822 Message-ID already exists
// for this source. Used for cross-sync dedup on IMAP where
// composite IDs change when messages move between mailboxes.
var errDuplicateRFC822 = errors.New("duplicate RFC822 Message-ID")

// errDeferredIMAPIdentity signals that deduplication found an archived
// canonical ID whose mailbox is outside the current folder selection. The
// alternate ID remains unacknowledged so a later inclusive scan retries it.
var errDeferredIMAPIdentity = errors.New(
	"deferred IMAP source identity validation")

// errDifferentIMAPEmail signals that an email in the last known folder of an
// archived message only shares its Message-ID.
var errDifferentIMAPEmail = errors.New("different email with the same Message-ID")

func labelIDsFor(sourceLabelIDs []string, labelMap map[string]int64) []int64 {
	labelIDs := make([]int64, 0, len(sourceLabelIDs))
	for _, label := range sourceLabelIDs {
		if id, ok := labelMap[label]; ok {
			labelIDs = append(labelIDs, id)
		}
	}
	return labelIDs
}

type imapRawHash struct {
	sum [sha256.Size]byte
	err error
}

func (s *Syncer) rememberIMAPRaw(id int64, raw []byte) {
	if s.imapRawHashes != nil {
		s.imapRawHashes[id] = imapRawHash{sum: sha256.Sum256(raw)}
	}
}

func (s *Syncer) imapRawHash(ctx context.Context, id int64) ([sha256.Size]byte, error) {
	if cached, ok := s.imapRawHashes[id]; ok {
		return cached.sum, cached.err
	}
	raw, err := s.store.GetMessageRawContext(ctx, id)
	sum := sha256.Sum256(raw)
	if s.imapRawHashes != nil {
		s.imapRawHashes[id] = imapRawHash{sum, err}
	}
	return sum, err
}

// Prefer identical bytes. A different live UID distinguishes a second
// delivery from a move or an edit that replaced the old UID.
func (s *Syncer) imapDedupCandidate(ctx context.Context, sourceID int64, rfcID string, raw *gmail.RawMessage) (int64, error) {
	ids, err := s.store.GetMessageIDsByRFC822ID(ctx, sourceID, rfcID)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	mailbox, _, _ := strings.CutLast(raw.ID, "|")
	repeats, _ := s.client.(interface {
		MailboxRepeatsMessageID(mailbox, rfcID string) bool
	})
	repeated := repeats != nil && repeats.MailboxRepeatsMessageID(mailbox, rfcID)
	matcher, _ := s.client.(sourceMessageMatcher)
	distinct := false
	incoming, empty := sha256.Sum256(raw.Raw), sha256.Sum256(nil)
	for _, id := range ids {
		hash, err := s.imapRawHash(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, rawmessage.ErrInvalid) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if hash == incoming {
			return id, nil
		}
		if matcher == nil || distinct || hash == empty || s.relocationRowProtectedByID(id) {
			continue
		}
		old, err := s.store.GetMessageSourceID(ctx, id)
		if err != nil {
			return 0, err
		}
		folder, _, ok := strings.CutLast(old, "|")
		if !ok || old == raw.ID || isInvalidatedIMAPSourceID(old) ||
			folder != mailbox {
			continue
		}
		matches, conclusive, err := matcher.SourceMessageMatches(ctx, old, rfcID)
		if err != nil {
			return 0, err
		}
		distinct = matches && conclusive
	}
	if distinct || repeated {
		return 0, nil
	}
	return s.sameIMAPEmail(ctx, ids, raw)
}

// sameIMAPEmail returns the first of the archived messages that raw is a copy
// or a newer version of, or 0 if it is a different email. All of them have its
// Message-ID, but the sender chooses that, and some scanners never change it.
func (s *Syncer) sameIMAPEmail(ctx context.Context, ids []int64, raw *gmail.RawMessage) (int64, error) {
	if len(ids) > 0 && s.imapContentOrigin(raw.ID) != "" {
		return ids[0], nil // the owner's own mail can change until it is sent
	}
	for _, id := range ids {
		if s.relocationRowProtectedByID(id) {
			return id, nil // the next run settles where this message is
		}
		archived, err := s.store.GetMessageRawContext(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, rawmessage.ErrInvalid) {
			return id, nil // nothing to compare with
		}
		if err != nil {
			return 0, fmt.Errorf("compare with archived message %d: %w", id, err)
		}
		if !dedup.DifferentOriginals(archived, raw.Raw) {
			return id, nil
		}
		marks, err := s.store.LoadMessageMarks(ctx, []int64{id})
		if err != nil {
			return 0, fmt.Errorf("check archived message %d for a draft: %w", id, err)
		}
		if marks[id].IsDraft {
			return id, nil // the finished version of an archived draft
		}
	}
	return 0, nil
}

// matchArchivedIMAPCopy reports whether the archive already has the email of a
// message that shares its Message-ID with another one.
func (s *Syncer) matchArchivedIMAPCopy(ctx context.Context, sourceID int64, raw *gmail.RawMessage) (bool, error) {
	ids, err := s.store.GetMessageIDsByRFC822ID(ctx, sourceID, "<"+raw.SharedMessageID+">")
	if err != nil {
		return false, err
	}
	match := int64(0)
	for _, id := range ids {
		hash, err := s.imapRawHash(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, rawmessage.ErrInvalid) {
			continue
		}
		if err != nil {
			return false, err
		}
		if hash == sha256.Sum256(raw.Raw) {
			match = id
			break
		}
	}
	if match == 0 {
		if match, err = s.sameIMAPEmail(ctx, ids, raw); err != nil || match == 0 {
			return false, err
		}
	}
	s.recordArchivedIMAPCopy(raw.ID, match)
	return true, nil
}

func (s *Syncer) recordArchivedIMAPCopy(sourceMessageID string, archivedID int64) {
	if recorder, ok := s.client.(archivedCopyRecorder); ok {
		recorder.RecordArchivedCopy(sourceMessageID, archivedID)
	}
}

// ingestMessage parses and stores a single message. The boolean reports
// whether RFC822 dedup reconciliation changed an existing message. It returns
// errDuplicateRFC822 or errDeferredIMAPIdentity for IMAP deduplication skips.
func (s *Syncer) ingestMessage(
	ctx context.Context,
	sourceID int64,
	raw *gmail.RawMessage,
	threadID string,
	labelMap map[string]int64,
) (bool, error) {
	data, err := s.prepareMessage(sourceID, raw, threadID, false)
	if err != nil {
		return false, err
	}

	// For IMAP sources, check if a message with the same RFC822
	// Message-ID already exists under a different composite ID.
	// This handles messages that moved between mailboxes across
	// syncs (e.g. All Mail → Trash changes the mailbox|uid key).
	// Validate the archived composite ID before replacing it regardless of
	// snapshot completeness. Completeness controls only whether reconciled
	// labels replace the stored memberships or merge with them.
	if s.opts.SourceType == sourceTypeIMAP &&
		data.message.RFC822MessageID.Valid && s.matchesByMessageID(data.message) {
		existingID, err := s.imapDedupCandidate(ctx, sourceID, data.message.RFC822MessageID.String, raw)
		if err != nil {
			return false, fmt.Errorf("check rfc822 dedup: %w", err)
		}
		if existingID > 0 {
			s.recordArchivedIMAPCopy(raw.ID, existingID)
			labelIDs := labelIDsFor(data.gmailLabelIDs, labelMap)
			matcher, ok := s.client.(sourceMessageMatcher)
			if !ok {
				return false, errors.New(
					"exact source validation unavailable for IMAP dedup")
			}

			oldSourceMessageID, err := s.store.GetMessageSourceID(ctx, existingID)
			if err != nil {
				return false, fmt.Errorf("get dedup source ID: %w", err)
			}
			if s.relocationRowProtectedByID(existingID) {
				// A failed relocation target keeps its snapshot and identity
				// this run; a duplicate copy reaching it through alias,
				// composite, or RFC822 routing is deferred unacknowledged
				// instead of mutating the guarded row.
				return false, errDeferredIMAPIdentity
			}
			matches := false
			conclusive := true
			if !isInvalidatedIMAPSourceID(oldSourceMessageID) {
				matches, conclusive, err = matcher.SourceMessageMatches(
					ctx,
					oldSourceMessageID,
					data.message.RFC822MessageID.String,
				)
				if err != nil {
					return false, fmt.Errorf(
						"validate dedup source ID %q: %w",
						oldSourceMessageID, err)
				}
			}
			deferLabels := s.defersAuthoritativeLabelReconciliation()
			if !conclusive {
				if deferLabels {
					return false, errDeferredIMAPIdentity
				}
				changed, err := s.store.ReconcileMessageLabels(
					ctx,
					existingID, labelIDs, false)
				return dedupMutationResultWithSentinel(
					changed,
					"merge deferred dedup labels",
					err,
					errDeferredIMAPIdentity,
				)
			}
			savedOrigin, err := s.savedIMAPContentOrigin(ctx, existingID)
			if err != nil {
				return false, err
			}
			destinationOrigin := s.imapContentOrigin(data.message.SourceMessageID)
			canonicalOrigin := s.imapContentOrigin(oldSourceMessageID)

			complete := s.labelsSnapshotComplete()
			scopedComplete := s.scannedSnapshotComplete()
			if matches {
				if (complete || scopedComplete) && oldSourceMessageID != data.message.SourceMessageID {
					if destinationOrigin.canRefresh(savedOrigin, true) && destinationOrigin.canRefresh(canonicalOrigin, true) {
						storedRaw, err := s.imapRawHash(ctx, existingID)
						if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, rawmessage.ErrInvalid) {
							return false, fmt.Errorf("read canonical IMAP raw: %w", err)
						}
						if err != nil || storedRaw != sha256.Sum256(raw.Raw) {
							// A missing or unreadable snapshot still needs the fetched copy.
							expected := store.MessageIdentityGuard{
								ID: existingID, SourceID: sourceID,
								SourceMessageID: oldSourceMessageID,
							}
							err := s.relocateIMAPMessage(
								ctx, expected, raw, threadID, labelMap,
								complete, deferLabels,
							)
							return dedupMutationResult(
								true, "refresh relocated IMAP message", err)
						}
						// Identical bytes need no content rewrite or relocation. Save
						// their outgoing origin so later stale Drafts copies still
						// lose, then apply the normal location and label rules.
						if err := s.store.SetMessageMetadataContext(ctx, existingID, *data.metadata); err != nil {
							return false, fmt.Errorf("record identical IMAP content origin: %w", err)
						}
					}
					if complete {
						if preferred, ok := s.client.(preferredIMAPSourceID); ok &&
							preferred.IsPreferredSourceMessageID(data.message.SourceMessageID) {
							// The preferred copy sits where the provider also files
							// received mail (\All or unadvertised), so its content is
							// not trusted: adopt the stable canonical ID and keep the
							// archived snapshot. Rekey and label reconciliation share
							// one guarded transaction so a late failure or
							// cancellation cannot consume the old composite key
							// without the labels the adoption intended.
							adopted, err := s.store.AdoptMessageSourceIDContext(
								ctx,
								existingID, oldSourceMessageID, data.message.SourceMessageID,
								!deferLabels, labelIDs, complete)
							if err != nil {
								return false, fmt.Errorf(
									"adopt preferred IMAP source ID: %w", err)
							}
							return dedupMutationResult(
								adopted, "adopt preferred IMAP source ID", nil)
						}
					}
				}
				changed := false
				if !deferLabels {
					changed, err = s.store.ReconcileMessageLabels(
						ctx,
						existingID, labelIDs, complete)
					if err != nil {
						return false, fmt.Errorf(
							"reconcile validated dedup labels: %w", err)
					}
				}
				return dedupMutationResult(
					changed, "reconcile validated dedup labels", nil)
			}
			if destinationOrigin.canRefresh(savedOrigin, false) && destinationOrigin.canRefresh(canonicalOrigin, false) {
				expected := store.MessageIdentityGuard{
					ID: existingID, SourceID: sourceID,
					SourceMessageID: oldSourceMessageID,
				}
				err = s.relocateIMAPMessage(
					ctx, expected, raw, threadID, labelMap,
					complete, deferLabels,
				)
				return dedupMutationResult(
					true, "refresh relocated IMAP message", err)
			}
			// The vanished canonical cannot be tied to this survivor by
			// provider evidence, so a matching RFC822 Message-ID authorizes
			// only the location adoption: keep the archived snapshot and
			// follow the previous rekey and label behavior.
			if complete {
				if deferLabels {
					rekeyed, err := s.store.RekeyMessageSourceID(
						ctx,
						existingID, oldSourceMessageID, data.message.SourceMessageID)
					if err != nil {
						return false, fmt.Errorf("rekey dedup message: %w", err)
					}
					if !rekeyed {
						return false, fmt.Errorf(
							"source message ID %q changed before dedup rekey",
							oldSourceMessageID)
					}
					return dedupMutationResult(
						true, "rekey dedup message", nil)
				}
				changed, err := s.store.UpdateMessageOnDedup(
					ctx,
					existingID,
					data.message.SourceMessageID,
					labelIDs,
				)
				return dedupMutationResult(
					changed, "update dedup message", err)
			}
			changed, err := s.store.UpdateMessageOnPartialDedup(
				ctx,
				existingID,
				data.message.SourceMessageID,
				labelIDs,
			)
			return dedupMutationResult(
				changed, "update moved dedup message", err)
		}
	}

	data, err = s.resolvePreparedMessage(ctx, data)
	if err != nil {
		return false, err
	}
	_, err = s.persistMessage(ctx, data, labelMap)
	return false, err
}

func invalidatedIMAPSourceID(messageID int64) string {
	return invalidatedIMAPSourceIDPrefix +
		strconv.FormatInt(messageID, 10)
}

func (s *Syncer) preserveReusedIMAPSource(
	ctx context.Context,
	existingID int64,
	sourceMessageID string,
) error {
	rekeyed, err := s.store.RekeyMessageSourceID(
		ctx,
		existingID,
		sourceMessageID,
		invalidatedIMAPSourceID(existingID),
	)
	if err != nil {
		return err
	}
	if !rekeyed {
		return fmt.Errorf(
			"source message ID %q changed before invalidation",
			sourceMessageID,
		)
	}
	return nil
}

func (s *Syncer) reconcileValidatedMessageLabels(
	ctx context.Context,
	existingID int64,
	archivedRFC822ID string,
	sourceMessageID string,
	rfc822MessageID string,
	labelIDs []int64,
	snapshotComplete bool,
) (bool, error) {
	changed := false
	if !s.defersAuthoritativeLabelReconciliation() {
		var err error
		changed, err = s.store.ReconcileMessageLabels(
			ctx,
			existingID, labelIDs, snapshotComplete)
		if err != nil {
			return false, err
		}
	}
	if seeder, ok := s.client.(validatedMessageDedupSeeder); ok {
		if err := seeder.SeedValidatedMessageDedup(
			sourceMessageID, rfc822MessageID, mime.NormalizeMessageID(archivedRFC822ID) != rfc822MessageID); err != nil {
			return false, fmt.Errorf("seed validated message dedup: %w", err)
		}
	}
	return changed, nil
}

func isInvalidatedIMAPSourceID(sourceMessageID string) bool {
	return strings.HasPrefix(
		sourceMessageID, invalidatedIMAPSourceIDPrefix)
}

func dedupMutationResult(
	changed bool,
	action string,
	err error,
) (bool, error) {
	return dedupMutationResultWithSentinel(
		changed, action, err, errDuplicateRFC822)
}

func dedupMutationResultWithSentinel(
	changed bool,
	action string,
	err, sentinel error,
) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("%s: %w", action, err)
	}
	return changed, sentinel
}

// ensureAddressUTF8 validates and converts address names to valid UTF-8 in place.
func ensureAddressUTF8(addrs []mime.Address) {
	for i := range addrs {
		addrs[i].Name = textutil.EnsureUTF8(addrs[i].Name)
	}
}

// buildRecipientSet deduplicates addresses and returns a RecipientSet
// ready for store.PersistMessage.
func buildRecipientSet(recipientType string, addresses []mime.Address, participantMap map[string]int64) store.RecipientSet {
	rs := store.RecipientSet{Type: recipientType}
	if len(addresses) == 0 {
		return rs
	}

	// One row per (participant, normalized envelope address): two aliases
	// that resolve to the same already-merged participant each keep their
	// own envelope snapshot instead of collapsing onto the first-seen
	// address, so identity discovery still observes both. Display names
	// stay per participant, preferring non-empty names — a duplicate whose
	// first occurrence has an empty name picks up a later, better one, and
	// every row of that participant carries the same name.
	type rowKey struct {
		participantID int64
		email         string
	}
	idToName := make(map[int64]string)
	seen := make(map[rowKey]struct{})
	var orderedIDs []int64
	var orderedEmails []string

	for _, addr := range addresses {
		id, ok := participantMap[addr.Email]
		if !ok {
			continue
		}
		name := textutil.EnsureUTF8(addr.Name)
		if existing, tracked := idToName[id]; !tracked || (existing == "" && name != "") {
			idToName[id] = name
		}
		key := rowKey{participantID: id, email: strings.ToLower(addr.Email)}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		orderedIDs = append(orderedIDs, id)
		orderedEmails = append(orderedEmails, addr.Email)
	}

	rs.ParticipantIDs = orderedIDs
	rs.DisplayNames = make([]string, len(orderedIDs))
	rs.EmailAddresses = orderedEmails
	for i, id := range orderedIDs {
		rs.DisplayNames[i] = idToName[id]
	}
	return rs
}

// StoreMIMEAttachment publishes one MIME attachment through the same
// content-addressed path used by ordinary sync and returns its row data.
func StoreMIMEAttachment(attachmentsDir string, att *mime.Attachment) (store.AttachmentWrite, error) {
	storagePath, err := export.StoreAttachmentFile(attachmentsDir, att)
	if err != nil || storagePath == "" {
		return store.AttachmentWrite{}, err
	}

	return mimeAttachmentWrite(att, storagePath), nil
}

func mimeAttachmentWrite(att *mime.Attachment, storagePath string) store.AttachmentWrite {
	role, roleSource := store.AttachmentRoleFromMIME(
		att.Disposition, att.IsInline, att.ContentID)
	return store.AttachmentWrite{
		Filename:      att.Filename,
		MIMEType:      att.ContentType,
		StoragePath:   storagePath,
		ContentHash:   att.ContentHash,
		Size:          int64(len(att.Content)),
		Role:          role,
		RoleSource:    roleSource,
		SourcePartKey: att.PartKey,
		ContentID:     att.ContentID,
	}
}

// storeAttachment stores an attachment to disk and records it in the database.
func (s *Syncer) storeAttachment(ctx context.Context, messageID int64, att *mime.Attachment) error {
	if s.opts.SourceType == "" || s.opts.SourceType == sourceTypeGmail {
		if len(att.Content) == 0 {
			return nil
		}
		receipt, err := export.StoreAttachmentFileDurable(ctx, s.opts.AttachmentsDir, att)
		if err != nil {
			return err
		}
		return s.store.UpsertAttachmentRecord(ctx, messageID, mimeAttachmentWrite(att, receipt.StoragePath))
	}
	write, err := StoreMIMEAttachment(s.opts.AttachmentsDir, att)
	if err != nil || write.StoragePath == "" {
		return err
	}
	return s.store.UpsertAttachmentRecord(ctx, messageID, write)
}

// joinEmails concatenates email addresses from a slice of mime.Address with spaces.
func joinEmails(addrs []mime.Address) string {
	if len(addrs) == 0 {
		return ""
	}
	emails := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Email != "" {
			emails = append(emails, a.Email)
		}
	}
	return strings.Join(emails, " ")
}

// deriveThreadKey extracts a thread identifier from parsed MIME
// headers. Returns the thread root Message-ID from References
// (first entry per RFC 2822), falls back to InReplyTo for simple
// replies, then to the message's own Message-ID. Returns "" when
// no threading info is available.
//
// InReplyTo is parsed as a msg-id list per RFC 2822 (it may
// contain multiple IDs and comments); only the first valid ID
// is used. Angle brackets are stripped for consistency with
// parseReferences.
func deriveThreadKey(parsed *mime.Message) string {
	if len(parsed.References) > 0 {
		return parsed.References[0]
	}
	if parsed.InReplyTo != "" {
		if ids := parseMsgIDList(parsed.InReplyTo); len(ids) > 0 {
			return ids[0]
		}
	}
	if parsed.MessageID != "" {
		if ids := parseMsgIDList(parsed.MessageID); len(ids) > 0 {
			return ids[0]
		}
	}
	return ""
}

// matchesByMessageID reports whether an IMAP copy may join an archived row by
// Message-ID. A value folder reads cannot parse proves nothing: the IMAP client
// joins such copies to \All mail only when their raw bytes match unambiguously.
func (s *Syncer) matchesByMessageID(msg *store.Message) bool {
	id := msg.RFC822MessageID.String
	return cmp.Or(mime.NormalizeMessageID(id), mime.NormalizeLegacyMessageID(id)) != ""
}

// parseMsgIDList extracts angle-bracketed message-IDs from a
// header value (In-Reply-To, Message-ID, References). Only
// content inside < > pairs is returned, with brackets stripped.
// Comments, CFWS, and bare tokens are ignored per RFC 2822
// msg-id syntax.
func parseMsgIDList(s string) []string {
	var result []string
	for {
		open := strings.IndexByte(s, '<')
		if open < 0 {
			break
		}
		closeIdx := strings.IndexByte(s[open+1:], '>')
		if closeIdx < 0 {
			break
		}
		id := s[open+1 : open+1+closeIdx]
		if id != "" {
			result = append(result, id)
		}
		s = s[open+1+closeIdx+1:]
	}
	return result
}

// extractSubjectFromSnippet attempts to extract a subject from the message snippet.
// Used as fallback when MIME parsing fails.
func extractSubjectFromSnippet(snippet string) string {
	if snippet == "" {
		return "(MIME parse error)"
	}
	// Use first line of snippet, truncated
	line := textutil.FirstLine(snippet)
	return textutil.TruncateRunes(line, 80)
}
