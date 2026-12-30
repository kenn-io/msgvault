package beeper

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/beeper/bridge"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/roomretention"
	"go.kenn.io/msgvault/internal/store"
)

const sourceTypeBeeper = "beeper"

// errRetryPage aborts the current chat walk without advancing its cursor, so
// the next run re-fetches the same page (upserts make that idempotent).
var errRetryPage = errors.New("retry page next run")

// checkpointMinInterval throttles checkpoint flushes: the state blob is
// O(chats) JSON, so rewriting it after every chat of a large account is
// mostly wasted I/O. Interruption loses at most this much progress.
// A variable so tests can disable the throttle.
var checkpointMinInterval = 15 * time.Second

const (
	// stoppedImportFinalizeTimeout reserves a small bounded window for
	// checkpoint and terminal sync writes from detection of a stop.
	stoppedImportFinalizeTimeout = 15 * time.Second
	// checkpointPageInterval flushes the sync checkpoint every N pages inside a
	// single chat backfill. Per-chat-only checkpointing is insufficient here:
	// one chat can hold over a million messages (tens of thousands of pages).
	checkpointPageInterval = 25
	// reconcileWindow bounds the head re-walk that catches in-place edits,
	// deletions, and reaction changes the incremental cursor cannot see.
	reconcileWindow = 24 * time.Hour
	// maxReconcilePages caps the reconciliation walk for pathologically busy chats.
	maxReconcilePages = 50
	// maxTailProbePages bounds scans through runs of non-content events. Hitting
	// the bound conservatively reopens the chat so backfill can keep progressing.
	maxTailProbePages = 20
)

// tailScanInterval throttles the completed-chat tail probe (see tailScanDue).
// Beeper Desktop backfills a network's older history over hours-to-weeks after
// it is linked; those messages arrive with old timestamps, so they neither
// advance a chat's lastActivity nor fall in the reconcile window, and a chat
// already marked done would never see them. Probing costs one request per
// completed chat, so it runs at most daily.
// A variable so tests can disable the throttle.
var tailScanInterval = 24 * time.Hour

// routeProbeTimeout bounds each request that runs before listed chats sync:
// the optional account read that supplies route proof and each probe of a
// chat missing from the listing. Retried 503s with a long Retry-After must not
// spend a scheduled run's budget before any listed chat syncs. A variable so
// tests can shorten it.
var routeProbeTimeout = 15 * time.Second

// chatScope carries per-chat state through the persist call chain: the chat
// and store IDs, the run options, and the chat's cursor state (whose
// PendingReplies buffer persistMessage appends to, keeping checkpoints
// consistent with the cursor by construction).
type chatScope struct {
	self, parents      map[string]bool
	retention          conversationpolicy.Tier
	chatID             string
	convID             int64
	sourceID           int64
	syncID             int64
	opts               ImportOptions
	state              *SyncState
	cs                 *ChatState
	membershipComplete bool
	budgetUsed         int
	// tailScan asks a completed chat to re-probe the oldest end of its history
	// before settling into the incremental path (see tailScanInterval).
	tailScan bool
	// merged records that this chat is a Beeper merge container combining
	// member chats across accounts; only messages belonging to opts.AccountID
	// (or messages omitting accountID) are archived under this source.
	merged bool
	// Reconnection context populated during backfillChat when the source still
	// has retired (msgvault-invalidated:*) rows so tryReconnectInvalidatedMessage
	// can verify bidirectional uniqueness across nearby live messages without
	// refetching already-loaded pages.
	reconnectPrevPage    []wire.Message
	reconnectCurPage     []wire.Message
	reconnectPageHasMore bool
	reconnectNextCursor  string
	reconnectPeekedPage  *wire.ListMessagesOutput
	reconnectHasPrev     bool
}

type mediaAttemptKey struct {
	messageID int64
	sourceID  string
}

// chatVisit records why a chat was enumerated. tailOnly means the chat would
// have been excluded by the normal activity filter and is present solely for
// the completed-history probe.
type chatVisit struct {
	wire.Chat

	tailOnly bool
}

var errBeeperEnumerationStopped = errors.New("beeper chat enumeration stopped at budget boundary")
var errBeeperBudgetExpired = errors.New("beeper scheduled budget expired")

func (o ImportOptions) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if o.StopAt.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, o.StopAt)
}

func (o ImportOptions) finalizeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Checkpoint and terminal status writes must finish even after cancellation
	// or a late stop; give them a fresh, bounded window from detection.
	return context.WithTimeout(context.WithoutCancel(ctx), stoppedImportFinalizeTimeout)
}

func (o ImportOptions) conversationStatsContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		return ctx, func() {}
	}
	if !o.stopRequested() {
		if o.StopAt.IsZero() {
			return ctx, func() {}
		}
		return context.WithDeadline(ctx, o.StopAt)
	}
	return context.WithTimeout(ctx, stoppedImportFinalizeTimeout)
}

func (o ImportOptions) budgetError(parent context.Context, err error) error {
	if err != nil && parent.Err() == nil && o.budgetExpired() {
		return errBeeperBudgetExpired
	}
	return err
}

func (o ImportOptions) budgetExpired() bool {
	return !o.StopAt.IsZero() && !time.Now().Before(o.StopAt)
}

func (cc *chatScope) limitReached() bool {
	return cc.opts.Limit > 0 && cc.budgetUsed >= cc.opts.Limit
}

func (cc *chatScope) chargeBudget(processed int) {
	cc.budgetUsed += processed
}

// isMergeContainer reports whether ch is a Beeper merge container combining
// member chats across one or more accounts.
func isMergeContainer(ch *wire.Chat) bool {
	return ch != nil && ch.Merge != nil
}

// messageBelongsToAccount reports whether a message fetched from a chat belongs
// to accountID. Non-merged chats belong wholly to the requested account. Merge
// containers return messages from every member chat, so keep only messages
// whose accountID matches accountID; messages that omit accountID are kept
// rather than dropped.
func messageBelongsToAccount(merged bool, accountID string, m *wire.Message) bool {
	if !merged {
		return true
	}
	if m == nil {
		return false
	}
	msgAccount := strings.TrimSpace(m.AccountID)
	return msgAccount == "" || msgAccount == strings.TrimSpace(accountID)
}

func (cc *chatScope) ownsMessage(m *wire.Message) bool {
	return messageBelongsToAccount(cc.merged, cc.opts.AccountID, m)
}

// Importer ingests Beeper Desktop messages into the msgvault store. One
// Import run covers one Beeper account (= one msgvault source).
type Importer struct {
	store  *store.Store
	client *desktop.Client
	// mediaFailures caches retryable attachment failures for one sync run. The
	// incremental and reconcile passes can both persist the same message.
	mediaFailures map[mediaAttemptKey]store.AttachmentRef
	res           *participantResolver
	// obs captures the addresses Beeper exposes for each participant. It is
	// enrichment beside the resolution ladder, never a replacement for it.
	obs *observationRecorder
	// matcher turns observations into reviewable identity match candidates.
	// Only a repeated stable provider/Beeper ID resolves automatically.
	matcher *identityMatcher
	// lastCheckpoint throttles checkpoint flushes (see checkpointMinInterval).
	lastCheckpoint time.Time
}

// NewImporter creates an Importer backed by the given store and Beeper client.
func NewImporter(s *store.Store, c *desktop.Client) *Importer {
	return &Importer{
		store:   s,
		client:  c,
		res:     newParticipantResolver(s),
		obs:     newObservationRecorder(s),
		matcher: newIdentityMatcher(s),
	}
}

func (imp *Importer) scopedToSync(sourceID, syncID int64) *Importer {
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(sourceID, syncID)
	scoped.mediaFailures = make(map[mediaAttemptKey]store.AttachmentRef)
	accountID := ""
	if imp.res != nil {
		accountID = imp.res.accountID
	}
	scoped.res = newParticipantResolver(scoped.store, accountID)
	scoped.obs = newObservationRecorder(scoped.store)
	scoped.matcher = newIdentityMatcher(scoped.store)
	return &scoped
}

// loadResumeState rebuilds the sync state for a source: the last successful
// run's cursor blob (baseline) merged with the latest interrupted checkpoint,
// so a resumed run skips already-covered work.
func (imp *Importer) loadResumeState(ctx context.Context, sourceID int64, full bool) (*SyncState, error) {
	prev, _ := imp.store.GetLastSuccessfulSyncContext(ctx, sourceID)
	cp, _ := imp.store.GetLatestCheckpointedSyncContext(ctx, sourceID)
	return resumeState(prev, cp, full)
}

func resumeState(prev, cp *store.SyncRun, full bool) (*SyncState, error) {
	// A full sync rebuilds unreadable progress; any other run stops on it.
	load := func(blob string) (*SyncState, error) {
		state, err := LoadSyncState(blob)
		if err != nil && full {
			return NewSyncState(), nil
		}
		if err != nil {
			return nil, fmt.Errorf("unreadable Beeper sync progress; run msgvault sync-beeper --full: %w", err)
		}
		return state, nil
	}
	state := NewSyncState()
	if prev != nil && prev.CursorAfter.Valid {
		var err error
		if state, err = load(prev.CursorAfter.String); err != nil {
			return nil, err
		}
	}
	if cp != nil && cp.CursorBefore.Valid {
		cpState, err := load(cp.CursorBefore.String)
		if err != nil {
			return nil, err
		}
		state.Merge(cpState)
	}
	return state, nil
}

// Import runs a backfill-then-incremental sync of opts.AccountID's chats.
// New chats backfill their full locally-available history (resumable across
// interrupted runs); completed chats fetch only messages newer than the
// stored cursor. Returns a summary of the run.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, err error) {
	start := time.Now()
	if opts.AccountID == "" {
		return nil, errors.New("beeper account ID required")
	}
	// The CLI and scheduler reuse one Importer across Beeper accounts. These
	// caches only suppress repeated work inside one account import; carrying
	// them into the next account can hide source-specific observations and
	// matching work.
	// The selected import account is authoritative for all Beeper user-ID
	// fallback identifiers, including message senders, mentions, and
	// reactions. Do not use the account field echoed in a remote chat payload.
	imp.res = newParticipantResolver(imp.store, opts.AccountID)
	imp.obs = newObservationRecorder(imp.store)
	imp.matcher = newIdentityMatcher(imp.store)
	src, err := imp.store.GetOrCreateSourceContext(ctx, sourceTypeBeeper, opts.AccountID)
	if err != nil {
		return nil, err
	}
	sum = &ImportSummary{SourceID: src.ID}

	state, err := imp.loadResumeState(ctx, src.ID, opts.Full)
	if err != nil {
		return nil, err
	}
	if opts.Full {
		// Repair path: drop all cursors so every message is re-fetched and
		// upserted in place — but keep the anchors. Skipping their
		// verification would let a --full run against a reinstalled Beeper
		// Desktop (re-assigned message IDs) silently duplicate the archive.
		previous := state
		state = NewSyncState()
		state.Anchors = previous.Anchors
		state.MergedInto = previous.MergedInto
		// Keep known chat IDs so the full listing can reconcile disappearances.
		// Each chat starts with empty progress so its history is fetched again.
		for chatID, previousChat := range previous.Chats {
			cs := state.EnsureChat(chatID)
			cs.PendingReplies = previousChat.PendingReplies
			cs.ReanchorBackfill = previousChat.ReanchorBackfill
			cs.Merged = previousChat.Merged
		}
	}
	if opts.stopRequested() {
		sum.Stopped = true
		return sum, nil
	}

	// If a prior sync already marked this source as needing re-anchor, avoid
	// repeating failing sync runs. Scheduled runs pause immediately without
	// probing Beeper; manual runs do a lightweight read-only check so a
	// restored installation can resume, while a still-reassigned installation
	// reports a paused re-anchor state without creating another failed run.
	markerReason, alreadyMarked, err := imp.store.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	if err != nil {
		return sum, err
	}
	if alreadyMarked {
		if opts.Scheduled {
			sum.ReanchorRequired = true
			return sum, &ReanchorPausedError{AccountID: opts.AccountID, Reason: markerReason}
		}
		requestCtx, cancel := opts.requestContext(ctx)
		verifyErr := imp.verifyAnchorsReadOnly(requestCtx, src.ID, opts.AccountID, state)
		cancel()
		if errors.Is(verifyErr, ErrNeedsReanchor) {
			sum.ReanchorRequired = true
			return sum, &ReanchorPausedError{AccountID: opts.AccountID, Reason: markerReason, Err: verifyErr}
		}
		verifyErr = opts.budgetError(ctx, verifyErr)
		if errors.Is(verifyErr, errBeeperBudgetExpired) {
			sum.Stopped = true
			return sum, nil
		}
		if errors.Is(verifyErr, ErrAccountNotConnected) {
			return sum, fmt.Errorf("%w, then run msgvault source beeper sync --account %s to resume sync", verifyErr, opts.AccountID)
		}
		if verifyErr != nil {
			return sum, verifyErr
		}
	}

	// Capture route proof once per selected account. Older Desktop versions or
	// a failed or slow account read still archive messages, with unresolved
	// route proof.
	requestCtx, cancelRequest := opts.requestContext(ctx)
	lookupCtx, cancelLookup := context.WithTimeout(requestCtx, routeProbeTimeout)
	opts.routeAccount, err = imp.client.GetAccount(lookupCtx, opts.AccountID)
	accountErr := err
	cancelLookup()
	cancelRequest()
	accountRouteFailure := "account_lookup_failed"
	if err != nil {
		opts.routeAccount = nil
		err = nil
	} else {
		accountRouteFailure = accountRouteProofFailure(opts.routeAccount, opts.AccountID)
	}
	routeFailureCtx, cancelRouteFailure := opts.finalizeContext(ctx)
	routeFailureErr := imp.store.SetSourceMessagingRouteFailureContext(routeFailureCtx, src.ID, accountRouteFailure)
	cancelRouteFailure()
	if routeFailureErr != nil {
		return nil, fmt.Errorf("record Beeper account route lookup: %w", routeFailureErr)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Heal rows derived by an older build before syncing new ones, so an
	// upgraded archive converges without the user knowing to run a repair.
	// Ledger-gated, so this costs one indexed lookup on every later run.
	repairCtx, cancelRepair := opts.requestContext(ctx)
	repairProgress := opts.Progress
	if opts.ShouldStop != nil {
		// RepairSource reports progress at batch boundaries. Use those points
		// to turn scheduler preemption into context cancellation so a long
		// offline repair yields without advancing its ledger.
		repairProgress = func(message string) {
			if opts.stopRequested() {
				cancelRepair()
			}
			if opts.Progress != nil {
				opts.Progress(message)
			}
		}
	}
	rsum, ran, rerr := rederive.RunIfStale(repairCtx, imp.store, sourceTypeBeeper, opts.AccountID, src.ID, repairProgress)
	cancelRepair()
	rerr = opts.budgetError(ctx, rerr)
	if ran && rsum != nil {
		sum.BodiesRepaired = rsum.BodiesRewritten
		sum.AttachmentsRetagged = rsum.AttachmentsTagged
		sum.Errors += rsum.Errors
	}
	if errors.Is(rerr, errBeeperBudgetExpired) ||
		(errors.Is(rerr, context.Canceled) && ctx.Err() == nil && opts.stopRequested()) {
		sum.Stopped = true
		return sum, nil
	}
	if rerr != nil {
		return nil, rerr
	}
	if opts.stopRequested() {
		sum.Stopped = true
		return sum, nil
	}

	syncID, err := imp.store.StartSyncContext(ctx, src.ID, sourceTypeBeeper)
	if err != nil {
		return nil, err
	}
	imp = imp.scopedToSync(src.ID, syncID)
	defer imp.store.FailSyncOnPanic(ctx, syncID)
	syncCompleted := false
	// Failures below must ASSIGN to err (never shadow it with :=) so this
	// defer records them on the run. A completed partial run is already
	// terminal and must stay completed while its typed error is returned.
	defer func() {
		if err != nil && !syncCompleted {
			if sum.Stopped {
				failCtx, cancel := opts.finalizeContext(ctx)
				defer cancel()
				_ = imp.store.FailSyncContext(failCtx, syncID, err.Error())
			} else {
				_ = imp.store.FailSyncContext(context.WithoutCancel(ctx), syncID, err.Error())
			}
		}
	}()

	// Persist the merged resume state immediately: if this run fails before
	// its first checkpoint (Beeper not running, anchor mismatch), the next run
	// finds it here instead of losing the previous run's progress — the store
	// only exposes the newest run's checkpoint.
	imp.checkpointNow(ctx, syncID, state, sum)

	// Message IDs are only unique per Beeper installation; verify the anchor
	// messages still exist unchanged before trusting stored cursors.
	if opts.budgetExpired() {
		sum.Stopped = true
	}
	if opts.stopRequested() {
		sum.Stopped = true
	}
	if !sum.Stopped {
		requestCtx, cancel := opts.requestContext(ctx)
		verifyErr := imp.verifyAnchors(requestCtx, syncID, src.ID, opts.AccountID, state, &accountErr)
		cancel()
		if errors.Is(verifyErr, ErrNeedsReanchor) {
			sum.ReanchorRequired = true
			err = imp.recordReanchorRequired(ctx, opts, src.ID, verifyErr)
		} else {
			err = opts.budgetError(ctx, verifyErr)
			if err == nil && !opts.Scheduled && !opts.stopRequested() {
				markerCtx, cancelMarker := opts.finalizeContext(ctx)
				err = imp.store.DeleteArchiveMarker(markerCtx, store.BeeperReanchorMarkerKey(src.ID))
				cancelMarker()
			}
		}
		if errors.Is(err, errBeeperBudgetExpired) {
			err = nil
			sum.Stopped = true
		}
	}
	if err != nil {
		return sum, err
	}
	// Accepting a match and applying its participant link are two
	// transactions, so a crash between them can leave an accepted match
	// unlinked. Finish those first; a contested pair must not block a sync.
	if opts.stopRequested() {
		sum.Stopped = true
	}
	if !sum.Stopped {
		identityCtx, cancelIdentity := opts.requestContext(ctx)
		applied, aerr := imp.store.ApplyAcceptedIdentityMatchesContext(identityCtx, 0)
		cancelIdentity()
		aerr = opts.budgetError(ctx, aerr)
		if errors.Is(aerr, errBeeperBudgetExpired) ||
			(errors.Is(aerr, context.Canceled) && ctx.Err() == nil && opts.stopRequested()) {
			sum.Stopped = true
		} else if aerr != nil {
			sum.IdentityReplayErrors++
			sum.Errors++
			logging.FromContext(ctx).Warn("re-applying accepted identity matches failed", "error", aerr)
		} else if applied > 0 {
			logging.FromContext(ctx).Info("applied accepted identity matches", "count", applied)
		}
		if opts.stopRequested() {
			sum.Stopped = true
		}
	}

	// A tail scan must see every chat, not just recently-active ones: a chat
	// gains backfilled history without its lastActivity moving, so the usual
	// enumeration filter would skip exactly the chats worth probing.
	discardFutureWatermarks(ctx, state, start)
	tailScan := opts.Full || state.TailScanStarted != "" || tailScanDue(state.LastTailScan, start)
	if tailScan && state.TailScanStarted == "" {
		state.TailScanStarted = tailScanCycleID(start)
	}

	if !sum.Stopped {
		var hasInvalidated bool
		hasInvalidated, err = imp.store.HasInvalidatedBeeperMessages(ctx, src.ID)
		if err != nil {
			return sum, err
		}
		opts.hasInvalidatedMessages = hasInvalidated
		opts.hasAnyInvalidatedMessages = hasInvalidated
		if !hasInvalidated {
			opts.hasAnyInvalidatedMessages, err = imp.store.HasAnyInvalidatedBeeperMessages(ctx, src.ID)
			if err != nil {
				return sum, err
			}
		}
	}
	recheckFrom := start
	if wm := parseWatermark(state.ListWatermark); !wm.IsZero() && wm.Before(start) {
		recheckFrom = wm
	}
	reconcileCutoff := recheckFrom.Add(-reconcileWindow)
	var chats []chatVisit
	if !sum.Stopped {
		chats, err = imp.enumerateChats(ctx, syncID, src.ID, opts, state, reconcileCutoff, tailScan, sum)
	}
	if err != nil {
		return sum, err
	}

	// Reconciliation rechecks recent messages in each active chat to catch
	// in-place edits/deletions/reaction changes the forward-only cursor cannot
	// see. Cheap on re-runs: already-stored media is never re-downloaded.
	// Freeze the discovery boundary for this cycle. New activity on a chat
	// already visited belongs to the next cycle and must remain discoverable.
	if state.CycleWatermark == "" {
		maxActivity := parseWatermark(state.ListWatermark)
		for _, ch := range chats {
			if ch.LastActivity.After(maxActivity) {
				maxActivity = ch.LastActivity
			}
		}
		// A sender's clock can be wrong. A later time would hide quiet chats.
		if maxActivity.After(start) {
			maxActivity = start
		}
		if !maxActivity.IsZero() {
			state.CycleWatermark = formatWatermark(maxActivity)
		}
	}
	orderTailsFirst(chats, state)
	total := len(chats)
	// Keep the existing scan identity and watermark until every chat's tail
	// probe completes, so a failed probe is retried on the next scheduled run.
	tailScanComplete := true
	for idx := range chats {
		if sum.Stopped {
			break
		}
		visit := &chats[idx]
		ch := &visit.Chat
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		if cs := state.Chats[ch.ID]; cs != nil {
			if cs.Visited && (!tailScan || cs.TailProbed == state.TailScanStarted) {
				continue
			}
			if visit.tailOnly && cs.TailProbed == state.TailScanStarted {
				continue // already probed earlier in this tail scan
			}
		}
		if opts.stopRequested() {
			sum.Stopped = true
			break
		}
		fetchErrorsBefore := sum.FetchErrors
		var convCount int64
		var chatComplete bool
		convCount, chatComplete, err = imp.syncChat(
			ctx, syncID, src.ID, ch, opts, state, reconcileCutoff, tailScan, visit.tailOnly, sum,
		)
		if err != nil {
			return sum, err
		}
		if tailScan && !chatComplete {
			tailScanComplete = false
		}
		if tailScan && chatComplete {
			state.EnsureChat(ch.ID).TailProbed = state.TailScanStarted
		}
		// Cleanup can notice a stop after the chat itself finished. Preserve
		// its scan and discovery markers so the next tick reaches later chats.
		if chatComplete && sum.FetchErrors == fetchErrorsBefore {
			state.EnsureChat(ch.ID).Visited = true
		}
		sum.ChatsProcessed++
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("chat %d/%d (%s): %d messages", idx+1, total, ch.Network, convCount))
		}
		// Flush checkpoint so an interrupted run can resume from this point.
		imp.checkpoint(ctx, syncID, state, sum)
		if sum.Stopped {
			break
		}
	}
	if !sum.Stopped {
		if err = ctx.Err(); err != nil {
			return sum, err
		}
	}
	// Advance the discovery watermark only for fetch-clean runs that visited
	// every chat: a fetch error or an early stop means some chat's messages
	// are still missing, so it must stay discoverable by the next run's
	// lastActivityAfter filter.
	if sum.FetchErrors == 0 && !sum.Stopped && state.CycleWatermark != "" {
		state.ListWatermark = state.CycleWatermark
	}
	if !sum.Stopped {
		state.CycleWatermark = ""
		for _, cs := range state.Chats {
			cs.Visited = false
		}
	}
	// Record the scan only on a fetch-clean, complete run: a run that failed
	// or stopped partway through may not have probed every chat, and
	// re-probing costs one request per chat rather than any lost data.
	if tailScan && sum.FetchErrors == 0 && tailScanComplete && !sum.Stopped {
		state.LastTailScan = formatWatermark(start)
		state.TailScanStarted = ""
	}

	// Never complete a run under-anchored: incremental-only runs skip the
	// backfill path that normally arms probes, and persisting none would
	// leave the reinstall guard on its slower archived-sample fallback.
	if !sum.Stopped {
		requestCtx, cancel := opts.requestContext(ctx)
		imp.rearmAnchors(requestCtx, opts.AccountID, chats, state)
		cancel()
		if opts.stopRequested() {
			sum.Stopped = true
		}
	}
	// Roster repairs back off per room, so a chat whose messages failed to
	// fetch must not hold up membership repair for every quiet room.
	optionalWorkStopped := false
	if !sum.Stopped {
		optionalWorkStopped, err = imp.repairQuietRosters(ctx, syncID, src.ID, opts, state, chats, sum)
		if err != nil {
			return sum, err
		}
	}

	finalizeCtx := ctx
	if sum.Stopped || optionalWorkStopped {
		var cancel context.CancelFunc
		finalizeCtx, cancel = opts.finalizeContext(ctx)
		defer cancel()
	}
	// Mid-run checkpoints are throttled, so persist the final counters before completing.
	if err = imp.checkpointNowContext(finalizeCtx, syncID, state, sum); err != nil {
		return sum, err
	}
	blob, _ := state.Marshal()
	// Failed downloads with stored retry markers do not leave messages incomplete.
	if sum.Errors == sum.mediaErrorsWithMarkers && !sum.Stopped {
		err = imp.store.CompleteSyncAndPreserveSourceCursorContext(finalizeCtx, syncID, src.ID, blob)
	} else {
		err = imp.store.CompleteSyncContext(finalizeCtx, syncID, blob)
	}
	if err != nil {
		return sum, err
	}
	syncCompleted = true
	sum.Duration = time.Since(start)
	if sum.FetchErrors > 0 {
		// Page failures are isolated so healthy chats still sync. The run
		// completes (with its error count and per-chat error items) so healthy
		// progress becomes the next run's cursor without marking the run
		// failed, which would force a full analytics cache rebuild. The held
		// watermark keeps the failed chats discoverable, and the typed error
		// keeps the partial result visible to callers.
		return sum, &PartialSyncError{FetchErrors: sum.FetchErrors}
	}
	return sum, nil
}

// PartialSyncError reports a completed run in which some chat fetches failed
// even after retries. The failed chats are retried on the next run.
type PartialSyncError struct {
	FetchErrors int64
}

func (e *PartialSyncError) Error() string {
	return fmt.Sprintf("partial Beeper sync: %d fetch error(s)", e.FetchErrors)
}

// fetchRetryBackoff is the wait before each retry of a failed message-page
// fetch. Variable only so tests can shorten it.
var fetchRetryBackoff = []time.Duration{500 * time.Millisecond, 2 * time.Second}

// listMessagesPage fetches one message page, retrying transient failures
// with backoff. A missing chat or a cancelled context is returned at once.
func (imp *Importer) listMessagesPage(ctx context.Context, opts ImportOptions, chatID, cursor, direction string) (*wire.ListMessagesOutput, error) {
	requestCtx, cancel := opts.requestContext(ctx)
	defer cancel()
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = fetchRetryBackoff[0]
	policy.MaxInterval = fetchRetryBackoff[len(fetchRetryBackoff)-1]
	policy.Multiplier = 4
	page, err := backoff.Retry(requestCtx, func() (*wire.ListMessagesOutput, error) {
		page, err := imp.client.ListMessagesPage(requestCtx, chatID, cursor, direction)
		if err != nil && (errors.Is(err, desktop.ErrNotFound) || errors.Is(err, desktop.ErrPermanentResponse) || requestCtx.Err() != nil) {
			return page, backoff.Permanent(err)
		}
		return page, err
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(uint(len(fetchRetryBackoff)+1)), backoff.WithMaxElapsedTime(0))
	if err != nil {
		retryErr := backoff.AsRetryError(err)
		err = retryErr.LastErr
		if !errors.Is(retryErr.Cause, backoff.ErrPermanent) && !errors.Is(retryErr.Cause, backoff.ErrExhausted) {
			return nil, opts.budgetError(ctx, requestCtx.Err())
		}
	}
	return page, opts.budgetError(ctx, err)
}

// orderTailsFirst visits unfinished merged members first, so a merge container
// they reopen is read once, after the reopening. Chats with new messages on a
// finished history come next, then chats still backfilling, then quiet chats
// enumerated only for the tail probe, keeping the listing order within each
// group. New messages never wait behind a large backfill, and a long probe scan
// never starves backfills.
func orderTailsFirst(chats []chatVisit, state *SyncState) {
	slices.SortStableFunc(chats, func(a, b chatVisit) int {
		return visitRank(a, state) - visitRank(b, state)
	})
}

func visitRank(v chatVisit, state *SyncState) int {
	cs := state.Chats[v.ID]
	switch {
	case v.MergedIntoChatID != "" && (cs == nil || !cs.Done):
		return -1
	case v.tailOnly:
		return 2
	case cs != nil && cs.Done && cs.Newest != "":
		return 0
	}
	return 1
}

func (imp *Importer) markChatGone(ctx context.Context, sourceID int64, chatID string, cs *ChatState) error {
	if err := imp.store.MarkSourceConversationMessagingRouteGoneContext(ctx, sourceID, chatID); err != nil {
		return fmt.Errorf("mark missing Beeper chat %q: %w", chatID, err)
	}
	cs.Gone = true
	return nil
}

// enumerateChats lists the chats this run must visit: every chat active in
// the discovery overlap or reconciliation window (all chats on first/full
// runs), plus any chat whose backfill is unfinished or whose newer messages a
// limited run left behind, even without new activity.
// After an unfiltered listing, it also probes missing completed chats.
func (imp *Importer) enumerateChats(ctx context.Context, syncID, sourceID int64, opts ImportOptions, state *SyncState, reconcileCutoff time.Time, tailScan bool, sum *ImportSummary) ([]chatVisit, error) {
	params := desktop.SearchChatsParams{AccountID: opts.AccountID}
	activityCutoff := chatActivityCutoff(opts, state, reconcileCutoff)
	if !tailScan {
		params.LastActivityAfter = activityCutoff
	}
	retired, err := imp.store.RetiredSourceConversationIDs(ctx, sourceID)
	if err != nil {
		return nil, fmt.Errorf("read retired Beeper chats: %w", err)
	}
	var chats []chatVisit
	probeTimedOut := false
	seen := map[string]bool{}
	requestCtx, cancel := opts.requestContext(ctx)
	defer cancel()
	err = imp.client.AllChats(requestCtx, params, func(ch wire.Chat) error {
		if opts.stopRequested() {
			sum.Stopped = true
			return errBeeperEnumerationStopped
		}
		seen[ch.ID] = true
		// Media backfill can observe a 404 independently of the checkpoint.
		if retired[ch.ID] {
			if err := imp.store.ClearSourceConversationMessagingRouteGoneContext(ctx, sourceID, ch.ID); err != nil {
				return fmt.Errorf("clear retirement for relisted Beeper chat %q: %w", ch.ID, err)
			}
		}
		if cs := state.Chats[ch.ID]; cs != nil {
			cs.Gone = false
		}
		tailOnly := tailScan && !activityCutoff.IsZero() && !ch.LastActivity.After(activityCutoff)
		if cs := state.Chats[ch.ID]; cs != nil && (cs.walkUnfinished() || cs.NewerPending) {
			// Unfinished chats are included independently of activity.
			tailOnly = false
		}
		chats = append(chats, chatVisit{Chat: ch, tailOnly: tailOnly})
		return nil
	})
	err = opts.budgetError(ctx, err)
	if errors.Is(err, errBeeperBudgetExpired) {
		sum.Stopped = true
		return chats, nil
	}
	if errors.Is(err, errBeeperEnumerationStopped) {
		return chats, nil
	}
	if err != nil {
		return nil, err
	}
	if params.LastActivityAfter.IsZero() {
		// Subset copies retain conversations but omit sync history. Include
		// archived chat IDs so missing chats cannot keep their old route proof.
		archived, err := imp.store.ListSourceConversationIDsContext(ctx, sourceID)
		if err != nil {
			return nil, fmt.Errorf("load archived Beeper chats: %w", err)
		}
		for _, chatID := range archived {
			state.EnsureChat(chatID)
		}
	}
	for chatID, cs := range state.Chats {
		if opts.stopRequested() {
			sum.Stopped = true
			return chats, nil
		}
		if cs == nil || seen[chatID] {
			continue
		}
		// Only an unfiltered listing can identify missing completed chats.
		// Quiet chats are normally absent from activity-filtered listings.
		if !cs.walkUnfinished() && !cs.NewerPending && !params.LastActivityAfter.IsZero() {
			continue
		}
		// A resumed scan must not spend its budget re-probing chats whose
		// disappearance is already confirmed or checked in this tail scan.
		if cs.Done && cs.Gone {
			if err := imp.markChatGone(ctx, sourceID, chatID, cs); err != nil {
				return nil, err
			}
			continue
		}
		if cs.Done && state.TailScanStarted != "" && cs.TailProbed == state.TailScanStarted {
			// Visited earlier in this scan but missing from this listing, so it
			// may have been deleted since. Clear its route proof without a probe;
			// the next scan that lists or probes the chat restores it.
			if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, chatID); err != nil {
				return nil, fmt.Errorf("invalidate route evidence for unlisted Beeper chat %q: %w", chatID, err)
			}
			continue
		}
		if probeTimedOut {
			// Once a probe times out, later probes likely would too. Defer them
			// so listed chats still sync; each run spends at most one timeout.
			if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(
				ctx, sourceID, chatID, "membership_fetch_failed",
			); err != nil {
				return nil, fmt.Errorf("invalidate route evidence for deferred Beeper chat %q: %w", chatID, err)
			}
			imp.recordItem(ctx, syncID, chatID, "fetch", store.SyncRunItemStatusSkipped, "beeper_probe_deferred", nil)
			sum.failChat(chatID, false, errors.New("probe deferred after an earlier timeout"))
			sum.FetchErrors++
			sum.Errors++
			continue
		}
		if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, chatID); err != nil {
			return nil, fmt.Errorf("invalidate route evidence before probing missing Beeper chat %q: %w", chatID, err)
		}
		requestCtx, cancelRequest := opts.requestContext(ctx)
		probeCtx, cancelProbe := context.WithTimeout(requestCtx, routeProbeTimeout)
		detail, gerr := imp.client.GetChat(probeCtx, chatID)
		probeTimedOut = errors.Is(probeCtx.Err(), context.DeadlineExceeded) && !opts.budgetExpired()
		cancelProbe()
		cancelRequest()
		gerr = opts.budgetError(ctx, gerr)
		if errors.Is(gerr, errBeeperBudgetExpired) {
			if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(
				ctx, sourceID, chatID, "membership_fetch_failed",
			); err != nil {
				return nil, fmt.Errorf("invalidate route evidence for budget-expired Beeper chat %q: %w", chatID, err)
			}
			sum.Stopped = true
			return chats, nil
		}
		if errors.Is(gerr, desktop.ErrNotFound) {
			// The chat no longer exists in Beeper (left/deleted); there is
			// nothing more to fetch. Mark it complete so it stops pinning the
			// discovery watermark; the archived messages are kept.
			if err := imp.markChatGone(ctx, sourceID, chatID, cs); err != nil {
				return nil, err
			}
			cs.Done = true
			cs.OldestUncertain = false
			imp.recordItem(ctx, syncID, chatID, "fetch", store.SyncRunItemStatusSkipped, "beeper_chat_gone", gerr)
			continue
		}
		if gerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(
				ctx, sourceID, chatID, "membership_fetch_failed",
			); err != nil {
				return nil, fmt.Errorf("invalidate route evidence for failed Beeper chat %q: %w", chatID, err)
			}
			imp.recordItem(ctx, syncID, chatID, "fetch", store.SyncRunItemStatusError, "beeper_fetch_error", gerr)
			sum.failChat(chatID, false, gerr)
			sum.FetchErrors++
			sum.Errors++
			continue
		}
		chats = append(chats, chatVisit{Chat: *detail})
	}
	return chats, nil
}

// discardFutureWatermarks forgets a saved discovery time that lies ahead of now.
// Chats that were active since the last sync could be older than it, so this
// run lists every chat again. An interrupted cycle starts over as well: the
// chats it had visited can have new messages by now, and the new boundary would
// move past them.
func discardFutureWatermarks(ctx context.Context, state *SyncState, now time.Time) {
	listed := parseWatermark(state.ListWatermark).After(now)
	if !listed && !parseWatermark(state.CycleWatermark).After(now) {
		return
	}
	logging.FromContext(ctx).Warn("saved Beeper activity time is in the future; checking chats again",
		"saved", state.ListWatermark, "cycle", state.CycleWatermark)
	if listed {
		state.ListWatermark = ""
	}
	state.CycleWatermark = ""
	for _, cs := range state.Chats {
		cs.Visited = false
	}
}

// chatActivityCutoff returns the filter a normal incremental run would send
// to chat discovery. Tail scans omit the API filter but retain this value to
// distinguish active work from chats enumerated solely for probing.
func chatActivityCutoff(opts ImportOptions, state *SyncState, reconcileCutoff time.Time) time.Time {
	if opts.Full {
		return time.Time{}
	}
	wm := parseWatermark(state.ListWatermark)
	if wm.IsZero() {
		return time.Time{}
	}
	// Overlap by an hour so clock skew or a mid-listing crash cannot hide a
	// chat, and include the reconciliation window for in-place changes whose
	// LastActivity did not advance.
	cutoff := wm.Add(-time.Hour)
	if reconcileCutoff.Before(cutoff) {
		cutoff = reconcileCutoff
	}
	return cutoff
}

// carryMergedChatExclusions keeps an excluded chat excluded after Beeper merges
// it into another chat or splits it off again. It must run before the visit
// writes messages: new ones arrive first, and the archived ones that show where
// the chat was before may come in a later run or not at all.
func (imp *Importer) carryMergedChatExclusions(ctx context.Context, sourceID int64, opts ImportOptions, ch *wire.Chat, state *SyncState) error {
	if ch.MergedIntoChatID != "" {
		return nil // The container receives the messages.
	}
	if !isMergeContainer(ch) {
		container := state.MergedInto[ch.ID]
		if container == "" {
			return nil
		}
		if err := imp.carryChatExclusion(ctx, sourceID, container, ch); err != nil {
			return err
		}
		delete(state.MergedInto, ch.ID)
		return nil
	}
	for _, memberID := range ch.Merge.ChatIDs {
		previous := state.MergedInto[memberID]
		if previous == ch.ID {
			continue
		}
		// The container also lists chats of other accounts. Their earlier
		// container says nothing about this account's messages.
		_, ours, err := imp.store.LookupConversationIDContext(ctx, sourceID, memberID)
		if err != nil {
			return fmt.Errorf("look up Beeper chat %q: %w", memberID, err)
		}
		if !ours && previous != "" {
			ours = imp.mayOwnChat(ctx, opts, memberID)
		} else if !ours {
			ours, err = imp.archiveConfiguredMember(ctx, sourceID, opts.AccountID, memberID, ch)
			if err != nil {
				return err
			}
		}
		if ours {
			if err := imp.carryChatExclusion(ctx, sourceID, cmp.Or(previous, memberID), ch); err != nil {
				return err
			}
		}
		state.setMergedInto(memberID, ch.ID)
	}
	return nil
}

// mayOwnChat asks Beeper whether a chat that was only ever seen inside a merge
// container belongs to the imported account. Without an answer it may, because
// text that is excluded by mistake can be included later, but not the reverse.
func (imp *Importer) mayOwnChat(ctx context.Context, opts ImportOptions, chatID string) bool {
	requestCtx, cancel := opts.requestContext(ctx)
	defer cancel()
	chat, err := imp.client.GetChat(requestCtx, chatID)
	return err != nil || chat.AccountID == "" || chat.AccountID == opts.AccountID
}

// archiveConfiguredMember creates the conversation of a member that the user's
// configuration names but that was merged before its first import, so that the
// container can take over its tier. It reports whether the member is configured.
func (imp *Importer) archiveConfiguredMember(ctx context.Context, sourceID int64, accountID, memberID string, container *wire.Chat) (bool, error) {
	settings, err := imp.store.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return false, fmt.Errorf("read conversation policy: %w", err)
	}
	if !slices.ContainsFunc(settings.Overrides, func(o conversationpolicy.Override) bool {
		return o.SourceType == sourceTypeBeeper && o.SourceIdentifier == accountID && o.ConversationID == memberID
	}) {
		return false, nil
	}
	if _, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, memberID, conversationType(container.Type), ""); err != nil {
		return false, fmt.Errorf("ensure conversation for Beeper chat %q: %w", memberID, err)
	}
	return true, nil
}

// carryChatExclusion keeps the messages of a chat excluded when they go to
// another chat, even if the user set that chat to full. That choice can be from
// before an earlier merge or split. It runs once per merge or split, so a full
// that the user sets afterwards stays.
func (imp *Importer) carryChatExclusion(ctx context.Context, sourceID int64, fromChatID string, to *wire.Chat) error {
	from, archived, err := imp.store.LookupConversationIDContext(ctx, sourceID, fromChatID)
	if err != nil {
		return fmt.Errorf("look up Beeper chat %q: %w", fromChatID, err)
	}
	if !archived {
		return nil
	}
	convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, to.ID, conversationType(to.Type), to.Title)
	if err != nil {
		return fmt.Errorf("ensure conversation for Beeper chat %q: %w", to.ID, err)
	}
	if err := imp.store.CarryConversationExclusionOverFullContext(ctx, from, convID); err != nil {
		return fmt.Errorf("carry policy of Beeper chat %q to %q: %w", fromChatID, to.ID, err)
	}
	return nil
}

// syncChat ensures the conversation and its participants, then backfills or
// incrementally extends the chat's messages. Returns the processed message
// count, whether the chat work completed, and any fatal error.
func (imp *Importer) syncChat(ctx context.Context, syncID, sourceID int64, ch *wire.Chat, opts ImportOptions, state *SyncState, reconcileCutoff time.Time, tailScan, tailOnly bool, sum *ImportSummary) (_ int64, chatComplete bool, err error) {
	if err := imp.carryMergedChatExclusions(ctx, sourceID, opts, ch, state); err != nil {
		return 0, false, err
	}
	cs := state.EnsureChat(ch.ID)
	cs.Merged = isMergeContainer(ch)
	if cs.RosterWork == nil {
		cs.RosterWork = &rosterWork{MemberFirst: true}
	}
	opts.rosterState = cs.RosterWork
	opts.skipRoster = !cs.RosterWork.MemberFirst && (opts.Scheduled || !opts.StopAt.IsZero() || opts.ShouldStop != nil)
	cs.RosterWork.MemberFirst = !cs.RosterWork.MemberFirst
	before := sum.MessagesProcessed
	convID, membershipComplete, membership, err := imp.ensureConversation(
		ctx, syncID, sourceID, ch, opts, sum,
	)
	defer func() {
		finishRosterTurn(cs, sum.MessagesProcessed > before || chatComplete && err == nil)
	}()
	defer func() {
		if convID == 0 {
			return
		}
		statsCtx, cancel := opts.conversationStatsContext(ctx)
		defer cancel()
		statsErr := imp.store.RecomputeConversationStatsForConversationContext(statsCtx, convID)
		statsRefreshed := statsErr == nil
		statsErr = opts.budgetError(ctx, statsErr)
		if opts.stopRequested() {
			sum.Stopped = true
			if statsErr != nil && (errors.Is(statsErr, errBeeperBudgetExpired) ||
				errors.Is(statsErr, context.Canceled) ||
				errors.Is(statsErr, context.DeadlineExceeded) || ctx.Err() != nil) {
				chatComplete = false
				statsErr = nil
			}
		}
		if statsRefreshed && ctx.Err() == nil && membershipComplete {
			pendingCtx := ctx
			var cancelPending context.CancelFunc
			if opts.stopRequested() {
				pendingCtx, cancelPending = opts.finalizeContext(ctx)
			}
			if cancelPending != nil {
				defer cancelPending()
			}
			if clearErr := imp.store.SetConversationRosterRepairPendingContext(pendingCtx, convID, false); clearErr != nil {
				statsErr = fmt.Errorf("clear roster repair pending marker after active sync: %w", clearErr)
			}
		}
		if ctx.Err() == nil {
			policyCtx := ctx
			if opts.stopRequested() {
				var cancelPolicy context.CancelFunc
				policyCtx, cancelPolicy = opts.finalizeContext(ctx)
				defer cancelPolicy()
			}
			statsErr = errors.Join(statsErr, imp.refreshConversationPolicyAndRoster(policyCtx, sourceID, convID, membership, opts, cs.RosterWork, sum))
		}
		err = errors.Join(err, statsErr)
	}()
	if stopBeforeMessages(cs, opts, err, sum) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	cc := &chatScope{
		chatID: ch.ID, convID: convID, sourceID: sourceID, syncID: syncID,
		opts: opts, state: state, cs: cs, membershipComplete: membershipComplete,
		tailScan: tailScan, merged: isMergeContainer(ch),
	}
	// Keep routing evidence for the member, but only the merge container
	// may assign its messages to a conversation.
	if ch.MergedIntoChatID != "" {
		// Unarchived member messages can predate the container's oldest cursor.
		if !cs.Done {
			merged := state.EnsureChat(ch.MergedIntoChatID)
			merged.Done = false
			merged.Oldest = ""
			merged.UnverifiedBackfillCursor = ""
		}
		imp.flushReplies(ctx, cc, sum)
		// The member's own walk ends here, so waiting replies link next time.
		cs.Done, cs.UnverifiedBackfillCursor = true, ""
		return 0, true, nil
	}
	if membership.known {
		cs.RosterRetryAfter = ""
	}
	cc.opts.MediaConversation = attachmentpolicy.Conversation{
		Type:             conversationType(ch.Type),
		ParticipantCount: membership.policyCount(opts.MediaPolicy),
	}
	cc.retention, err = roomretention.Tier(ctx, imp.store, convID)
	if err != nil || cc.retention == conversationpolicy.Skip {
		return 0, err == nil, err
	}
	if cc.retention == conversationpolicy.Stub {
		cc.parents = make(map[string]bool)
		cc.self = make(map[string]bool)
		addSelf := func(chat *wire.Chat) {
			for _, p := range chat.Participants.Items {
				if p.IsSelf && p.ID != "" {
					cc.self[p.ID] = true
				}
			}
		}
		addSelf(ch)
		addSelf(membership.detail)
		if ch.Participants.HasMore && len(cc.self) == 0 {
			if membership.detailFailed {
				return 0, false, nil
			}
			if opts.skipRoster && !opts.rosterDetailFetched {
				requestCtx, cancel := opts.requestContext(ctx)
				detail, err := imp.client.GetChat(requestCtx, ch.ID)
				cancel()
				if err = opts.budgetError(ctx, err); err != nil {
					if errors.Is(err, errBeeperBudgetExpired) {
						sum.Stopped = true
						return 0, false, nil
					}
					return 0, false, imp.recordChatFetchError(ctx, cc, sum, err)
				}
				addSelf(detail)
			}
		}
		if a := opts.routeAccount; a != nil && a.User.ID != "" {
			cc.self[a.User.ID] = true
		}
		identities, err := roomretention.OwnerIDs(ctx, imp.store, sourceID, participantIdentifierType)
		if err != nil {
			return 0, false, err
		}
		for id := range identities {
			if user := stubUserID(opts.AccountID, id); user != "" {
				cc.self[user] = true
			}
		}
	}
	tailProbeComplete := true

	// Re-open a completed chat whose oldest end has grown since it was walked;
	// clearing Done routes it back through the backfill path below.
	if cs.Done && tailScan && cs.TailProbed != state.TailScanStarted {
		var reopened bool
		reopened, tailProbeComplete, err = imp.probeChatTail(ctx, cc, sum)
		if err != nil {
			return sum.MessagesProcessed - before, false, err
		}
		if sum.Stopped {
			return sum.MessagesProcessed - before, false, nil
		}
		if tailOnly && !reopened && cs.Newest != "" {
			// This quiet chat was enumerated only for the probe. With no new
			// history, its incremental and reconciliation paths have no work.
			// Cursorless chats still need the empty-chat recovery below.
			imp.flushReplies(ctx, cc, sum)
			return sum.MessagesProcessed - before, tailProbeComplete, nil
		}
	}

	// A chat that was empty when backfilled has Done set but no incremental
	// cursor; re-walk it from scratch (cheap) so its first messages are seen.
	// An unfinished walk that already has a Newest cursor (resumed backfill,
	// resumed keep-history walk, or re-anchored unfinished chat) fetches newer
	// messages and refreshes archived replies before continuing older history.
	fetchErrsBefore := sum.FetchErrors
	// A keep-history walk continues before the recheck of recent messages, which
	// can use up a run's limit every time and would then hold the walk back.
	resumesKeepHistory := cs.Done && cs.walkUnfinished()
	if cs.Newest != "" {
		err = imp.incrementalChat(ctx, cc, sum)
		if err == nil && !sum.Stopped && !cc.limitReached() && !resumesKeepHistory && (cs.Done || sum.FetchErrors == fetchErrsBefore) {
			err = imp.reconcileChat(ctx, cc, reconcileCutoff, sum)
		}
	}
	if (cs.walkUnfinished() || cs.Newest == "") && err == nil && !sum.Stopped && !cc.limitReached() && sum.FetchErrors == fetchErrsBefore {
		err = imp.backfillChat(ctx, cc, state, sum)
		if resumesKeepHistory && err == nil && !sum.Stopped && !cc.limitReached() && sum.FetchErrors == fetchErrsBefore {
			err = imp.reconcileChat(ctx, cc, reconcileCutoff, sum)
		}
	}
	if err != nil {
		return sum.MessagesProcessed - before, tailProbeComplete, err
	}
	if sum.Stopped {
		return sum.MessagesProcessed - before, false, nil
	}
	imp.flushReplies(ctx, cc, sum)
	return sum.MessagesProcessed - before, tailProbeComplete, nil
}

// stopBeforeMessages ends a visit whose roster turn used the budget. Roster
// progress stays saved, and the next visit gives messages their turn first.
func stopBeforeMessages(cs *ChatState, opts ImportOptions, err error, sum *ImportSummary) bool {
	if !errors.Is(err, errBeeperBudgetExpired) && (err != nil || !opts.stopRequested()) {
		return false
	}
	cs.RosterWork.MemberFirst = false
	sum.Stopped = true
	return true
}

// finishRosterTurn keeps a finished roster turn until the chat's messages
// advance or the chat completes, so a message turn that runs out of budget is
// retried before the roster is matched again.
func finishRosterTurn(cs *ChatState, messagesMoved bool) {
	if cs.RosterWork.Phase != "done" {
		return
	}
	if messagesMoved {
		cs.RosterWork.MemberFirst = true
		return
	}
	cs.RosterWork.MemberFirst = false
}

// chatMembership is the roster media policy weighs for one chat: the
// participant total Beeper reports, or the full participant list when no
// total is reported. Neither is known when a truncated listing reports no
// total and the detail fetch failed; that roster stays unresolved.
type chatMembership struct {
	detail       *wire.Chat
	detailFailed bool
	coldRoster   *coldRoster
	count        int
	known        bool
}

// chatMembershipOf resolves the roster from the freshest payload this run has
// for the chat and whether that payload's participant list is complete.
func chatMembershipOf(chat *wire.Chat, membershipComplete bool) chatMembership {
	if chat == nil {
		return chatMembership{}
	}
	if chat.Participants.Total > 0 {
		return chatMembership{count: chat.Participants.Total, known: true}
	}
	return chatMembership{count: len(chat.Participants.Items), known: membershipComplete}
}

// policyCount is the count media policy evaluates: an unresolved roster must
// not read as a chat under a configured limit, so it fails closed there. The
// resulting skips stay retryable, and the archived unknown marker keeps the
// backfill closed until a run reads the roster.
func (m chatMembership) policyCount(policy attachmentpolicy.Policy) int {
	if !m.known && policy.MaxParticipants > 0 {
		return policy.MaxParticipants + 1
	}
	return m.count
}

// ensureConversation upserts the conversation row and its membership,
// fetching the full participant list on roster turns when search truncated it
// (chat search returns at most 20 participants per chat). It archives the
// roster media policy weighs — the reported total, or the unknown marker
// when there is none and the list is incomplete — so backfill and purge
// evaluate the same membership rather than the participant rows, which a
// truncated listing undercounts.
func (imp *Importer) ensureConversation(
	ctx context.Context, syncID, sourceID int64, ch *wire.Chat, opts ImportOptions, sum *ImportSummary,
) (int64, bool, chatMembership, error) {
	listingSignature, err := rosterSignature(ch, opts.AccountID)
	if err != nil {
		return 0, false, chatMembership{}, err
	}
	detail := ch
	detailFailed := false
	membershipComplete := !ch.Participants.HasMore
	if !opts.skipRoster && !opts.rosterDetailFetched && (ch.Participants.HasMore || (opts.rosterState != nil && opts.rosterState.DetailBacked)) {
		if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, ch.ID); err != nil {
			return 0, false, chatMembership{}, fmt.Errorf("invalidate route evidence before Beeper roster refresh for chat %q: %w", ch.ID, err)
		}
		requestCtx, cancel := opts.requestContext(ctx)
		d, gerr := imp.client.GetChat(requestCtx, ch.ID)
		cancel()
		gerr = opts.budgetError(ctx, gerr)
		if errors.Is(gerr, errBeeperBudgetExpired) {
			return 0, false, chatMembership{}, gerr
		}
		if gerr != nil {
			if ctx.Err() != nil {
				return 0, false, chatMembership{}, ctx.Err()
			}
			if ch.Participants.HasMore {
				detailFailed = true
				imp.recordItem(ctx, syncID, ch.ID, "fetch", store.SyncRunItemStatusError, "beeper_fetch_error", gerr)
				sum.failChat(ch.ID, false, gerr)
				sum.FetchErrors++
				sum.Errors++
			} else {
				imp.recordItem(ctx, syncID, ch.ID, "membership", store.SyncRunItemStatusSkipped, "beeper_roster_verification_deferred", gerr)
			}
			membershipComplete = false
		} else {
			detail = d
			membershipComplete = !d.Participants.HasMore
			if opts.rosterState != nil {
				opts.rosterState.DetailBacked = true
			}
		}
	}
	membership := chatMembershipOf(detail, membershipComplete)
	membership.detail = detail
	membership.detailFailed = detailFailed
	convID, err := imp.store.EnsureConversationWithTypeContext(
		ctx, sourceID, ch.ID, conversationType(ch.Type), ch.Title,
	)
	if err != nil {
		return 0, false, chatMembership{}, err
	}
	// Keep the resolver tied to the import option, not to any account value
	// echoed by the remote chat payload. This also covers direct callers of
	// ensureConversation that do not go through Import's cache reset.
	imp.res.accountID = opts.AccountID
	full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
	if err != nil {
		return 0, false, chatMembership{}, err
	}
	if err := imp.res.useMessageRoster(ctx, sourceID, detail, opts.skipRoster || !membershipComplete, !full); err != nil {
		return 0, false, chatMembership{}, err
	}
	routeEvidence := routeEvidenceFor(detail, opts)
	if ch.AccountID != opts.AccountID {
		routeEvidence.Failure = "account_binding_mismatch"
	}
	routeEvidence.ChatID = ch.ID
	if detail.ID != ch.ID {
		routeEvidence.Failure = "chat_binding_mismatch"
	}
	if membership.known {
		err = imp.store.SetConversationMemberCountContext(ctx, convID, membership.count)
	} else {
		err = imp.store.MarkConversationMemberCountUnknownContext(ctx, convID)
	}
	if err != nil {
		return 0, false, chatMembership{}, err
	}
	signature, err := rosterSignature(detail, opts.AccountID)
	if err != nil {
		return 0, false, chatMembership{}, err
	}
	if opts.skipRoster {
		if opts.rosterState != nil && opts.rosterState.Verified && opts.rosterState.ListingSignature == listingSignature && opts.rosterState.Signature == signature {
			keys := imp.rosterKeys(detail.Participants.Items)
			settled, err := imp.refreshRosterProof(ctx, sourceID, convID, rosterProvider(ch.ID), detail, detail.Participants.Items, keys, opts.AccountID, routeEvidence, membership, opts.rosterState)
			if err != nil {
				return convID, false, membership, err
			}
			if settled {
				return convID, true, membership, nil
			}
		}
		if opts.rosterState != nil && opts.rosterState.Verified && (!ch.Participants.HasMore || opts.rosterState.ListingSignature != listingSignature) {
			opts.rosterState.Verified = false
			opts.rosterState.Phase = rosterPhaseMembers
			opts.rosterState.Next = 0
		}
		if err := imp.store.SetConversationRosterRepairPendingContext(ctx, convID, true); err != nil {
			return convID, false, membership, err
		}
		if err := imp.store.InvalidateConversationMessagingRouteEvidence(ctx, convID); err != nil {
			return convID, false, membership, err
		}
		// The roster changed, so its stored tier may predate the new member
		// count. Refresh it before this visit's messages resolve anyone.
		if _, err := imp.store.RefreshConversationPolicy(ctx, []int64{convID}, time.Now()); err != nil {
			return convID, false, membership, err
		}
		return convID, false, membership, nil
	}
	work := opts.rosterState
	if work == nil {
		work = &rosterWork{}
	}
	if work.Signature != signature {
		work.Signature = signature
		work.Phase = rosterPhaseMembers
		work.Verified = false
	}
	if !opts.rosterDetailFetched {
		work.ListingSignature = listingSignature
	}
	if work.Phase == "" {
		work.Phase = rosterPhaseMembers
	}
	if work.Phase == "done" && !membershipComplete {
		work.Phase = rosterPhaseMembers
		work.Verified = false
	}
	provider := rosterProvider(ch.ID)
	items := slices.Clone(detail.Participants.Items)
	slices.SortStableFunc(items, func(a, b wire.Participant) int { return strings.Compare(a.ID, b.ID) })
	keys := imp.rosterKeys(items)
	if work.Verified && work.Phase != rosterPhaseMembers {
		settled, err := imp.refreshRosterProof(ctx, sourceID, convID, provider, detail, items, keys, opts.AccountID, routeEvidence, membership, work)
		if err != nil {
			return convID, false, membership, err
		}
		if !settled {
			work.Verified = false
			work.Phase = rosterPhaseMembers
		}
	}
	// Invalidate earlier proof before any roster writes. Provider self proof
	// is independent of rich phone/email identity, so the account-scoped
	// anchors are published first. Policy is then refreshed with them and with
	// the member count just saved, so the user's own activity can promote the
	// room, and a roster that outgrew its limit demotes it, before any member
	// is resolved.
	needsMembers := work.Phase == rosterPhaseMembers || !work.Verified
	if needsMembers {
		owners, err := imp.store.BeeperRosterOwnersContext(ctx, keys)
		if err != nil {
			return 0, false, chatMembership{}, err
		}
		anchored := routeEvidence
		for i := range items {
			if !items[i].IsSelf {
				continue
			}
			pid := owners[keys[i]]
			if pid == 0 {
				// Bare resolution leaves the member's roster details for the
				// policy-aware resolution below.
				if pid, err = imp.res.resolveIDFallback(ctx, items[i].ID, ""); err != nil {
					return 0, false, chatMembership{}, err
				}
			}
			if pid != 0 {
				anchored.ParticipantIDs = append(anchored.ParticipantIDs, pid)
				anchored.SelfParticipantIDs = append(anchored.SelfParticipantIDs, pid)
			}
		}
		if err := imp.store.SetConversationMessagingRouteEvidence(ctx, convID, anchored); err != nil {
			return 0, false, chatMembership{}, err
		}
		if _, err := imp.store.RefreshConversationPolicy(ctx, []int64{convID}, time.Now()); err != nil {
			return 0, false, chatMembership{}, err
		}
		if full, err = imp.store.ConversationFullEligibleContext(ctx, convID); err != nil {
			return 0, false, chatMembership{}, err
		}
	}
	var bridgePrefix string
	if membershipComplete {
		bridgePrefix = bridge.ParticipantPrefix(detail.Participants.Items)
	}
	if needsMembers {
		if err := imp.store.SetConversationRosterRepairPendingContext(ctx, convID, true); err != nil {
			return convID, false, membership, err
		}
		if err := imp.resolveRosterMembers(ctx, sourceID, convID, provider, detail, items, keys, opts, bridgePrefix, full); err != nil {
			return convID, false, membership, err
		}
		verified, verifyErr := imp.verifyRosterMembers(ctx, ch.ID, membershipComplete, opts)
		if errors.Is(verifyErr, errBeeperBudgetExpired) {
			return convID, false, membership, verifyErr
		}
		if err := ctx.Err(); err != nil {
			return convID, false, membership, err
		}
		var verifiedSignature string
		if verifyErr == nil && verified != nil {
			verifiedSignature, verifyErr = rosterSignature(verified, opts.AccountID)
		}
		if verifyErr == nil && (verified == nil || verified.ID != ch.ID || verified.Participants.HasMore || verifiedSignature != signature) {
			verifyErr = errors.New("beeper roster changed or became incomplete during verification")
			work.DetailBacked = true
		}
		if verifyErr != nil {
			imp.recordItem(ctx, syncID, ch.ID, "membership", store.SyncRunItemStatusSkipped, "beeper_roster_verification_deferred", verifyErr)
			membership.known = membership.known && verified == nil
			work.Verified = false
		} else {
			owners, err := imp.replaceRosterMembership(ctx, sourceID, convID, provider, keys, items, opts)
			if err != nil {
				return convID, false, membership, err
			}
			if err := imp.publishRosterEvidence(ctx, convID, routeEvidence, items, keys, owners, membership); err != nil {
				return convID, false, membership, err
			}
			work.Verified = true
			work.DetailBacked = ch.Participants.HasMore
			imp.obs = newObservationRecorder(imp.store)
			imp.matcher = newIdentityMatcher(imp.store)
		}
		if verifyErr == nil || work.Phase == rosterPhaseMembers {
			work.Phase = "matching"
			work.Next = 0
		}
	}
	// Membership must be visible before matching. The roster supplies contact
	// details used to gather shared-conversation evidence for new candidates.
	if work.Phase == "matching" || work.Phase == "matching_retry" {
		if err := imp.matchRosterMembers(ctx, sourceID, convID, provider, detail, items, opts, bridgePrefix, work, sum); err != nil {
			return convID, work.Verified, membership, err
		}
	}
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
		return 0, false, chatMembership{}, err
	}
	if needsMembers && !full {
		membership.coldRoster = &coldRoster{detail: detail, routeEvidence: routeEvidence}
	}
	return convID, work.Verified, membership, nil
}

// coldRoster is a roster whose members this visit resolved while the room was
// cold. It is kept so a promotion later in the same visit can resolve them
// again without another provider request.
type coldRoster struct {
	detail        *wire.Chat
	routeEvidence store.MessagingRouteEvidence
}

// refreshConversationPolicyAndRoster refreshes room policy after a visit.
// Complete membership is part of what classifies a room, so clearing the
// roster repair marker can promote the room its members were just resolved
// under. Their roster is then resolved and matched again at once, because a
// quiet room may not be visited again soon. A requested stop or an expired
// budget leaves that work in the members phase for the next visit.
func (imp *Importer) refreshConversationPolicyAndRoster(ctx context.Context, sourceID, convID int64, membership chatMembership, opts ImportOptions, work *rosterWork, sum *ImportSummary) error {
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
		return err
	}
	roster := membership.coldRoster
	if roster == nil || work == nil || !work.Verified || work.Phase != "done" {
		return nil
	}
	full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
	if err != nil || !full {
		return err
	}
	// A message fetch can invalidate the route proof after the roster was
	// verified, for example when the chat is gone. Never publish over that.
	metadata, err := imp.store.GetConversationMetadataContext(ctx, convID)
	if err != nil {
		return err
	}
	var current struct {
		Route store.MessagingRouteEvidence `json:"messaging_route"`
	}
	if metadata.Valid {
		if err := json.Unmarshal([]byte(metadata.String), &current); err != nil {
			return fmt.Errorf("read current roster route proof: %w", err)
		}
	}
	if !current.Route.MembershipComplete {
		return nil
	}
	work.Phase, work.Next = rosterPhaseMembers, 0
	if opts.stopRequested() {
		return nil
	}
	detail := roster.detail
	provider := rosterProvider(detail.ID)
	items := slices.Clone(detail.Participants.Items)
	slices.SortStableFunc(items, func(a, b wire.Participant) int { return strings.Compare(a.ID, b.ID) })
	keys := imp.rosterKeys(items)
	bridgePrefix := bridge.ParticipantPrefix(detail.Participants.Items)
	err = imp.resolveRosterMembers(ctx, sourceID, convID, provider, detail, items, keys, opts, bridgePrefix, true)
	if err == nil {
		var owners map[string]int64
		if owners, err = imp.replaceRosterMembership(ctx, sourceID, convID, provider, keys, items, opts); err == nil {
			err = imp.publishRosterEvidence(ctx, convID, roster.routeEvidence, items, keys, owners, membership)
		}
	}
	if err == nil {
		work.Phase = "matching"
		err = imp.matchRosterMembers(ctx, sourceID, convID, provider, detail, items, opts, bridgePrefix, work, sum)
	}
	if errors.Is(err, errBeeperBudgetExpired) {
		return nil
	}
	return err
}

// recordChatFetchError records a failed message-page read for one chat. Route
// proof for the chat was written before its messages were read, so a chat
// Beeper reports missing must not keep that proof. Its archived messages stay.
func (imp *Importer) recordChatFetchError(ctx context.Context, cc *chatScope, sum *ImportSummary, err error) error {
	if errors.Is(err, desktop.ErrNotFound) {
		if ierr := imp.store.InvalidateConversationMessagingRouteEvidence(ctx, cc.convID); ierr != nil {
			return fmt.Errorf("invalidate route evidence for missing Beeper chat %q: %w", cc.chatID, ierr)
		}
	}
	imp.recordItem(ctx, cc.syncID, cc.chatID, "fetch", store.SyncRunItemStatusError, "beeper_fetch_error", err)
	sum.failChat(cc.chatID, false, err)
	sum.FetchErrors++
	sum.Errors++
	return nil
}

// recordReanchorRequired stores the marker for a source whose message IDs may
// have been reassigned. Scheduled syncs skip the source and route lookup
// reports its routes unresolved until an operator re-verifies it.
func (imp *Importer) recordReanchorRequired(ctx context.Context, opts ImportOptions, sourceID int64, verifyErr error) error {
	markerCtx, cancel := opts.finalizeContext(ctx)
	defer cancel()
	markerErr := imp.store.SetArchiveMarker(
		markerCtx,
		store.BeeperReanchorMarkerKey(sourceID),
		fmt.Sprintf("Beeper message IDs may have been reassigned; %s.", reanchorGuidance(opts.AccountID)),
	)
	return errors.Join(verifyErr, markerErr)
}

// probeChatTail searches past a completed chat's oldest cursor and clears Done
// when it finds messages the archive has never seen, so the backfill resumes
// into history Beeper added after the chat was first walked.
//
// The archive is consulted rather than just trusting a non-empty page: near the
// beginning of history the API re-serves the tail it already returned (the same
// misbehaviour backfillChat's recentIDWindow defends against), so a page of
// familiar messages must leave the chat done or every scan would re-walk it.
//
// A failed probe leaves the scan due for immediate retry. Context cancellation
// aborts the run; provider page failures are counted as fetch errors so callers
// can report the partial run.
func (imp *Importer) probeChatTail(ctx context.Context, cc *chatScope, sum *ImportSummary) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	clearProbeCursor := func() { cc.cs.TailProbeCursor = "" }
	cursor := cc.cs.TailProbeCursor
	if cursor == "" {
		cursor = cc.cs.Oldest
	}
	if cursor == "" {
		clearProbeCursor()
		cc.cs.OldestUncertain = false
		return false, true, nil
	}
	recent := newRecentIDWindow(recentIDWindowPages)
	advancedArchived := false
	for range maxTailProbePages {
		page, err := imp.listMessagesPage(ctx, cc.opts, cc.chatID, cursor, "before")
		if errors.Is(err, errBeeperBudgetExpired) {
			sum.Stopped = true
			return false, false, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, false, ctxErr
		}
		if err != nil {
			clearProbeCursor()
			return false, false, imp.recordChatFetchError(ctx, cc, sum, err)
		}
		if len(page.Items) == 0 {
			clearProbeCursor()
			cc.cs.OldestUncertain = false
			return false, true, nil
		}
		ids := make([]string, 0, len(page.Items))
		pageIDs := make([]string, 0, len(page.Items))
		candidates := make([]*wire.Message, 0, len(page.Items))
		newItems := 0
		for i := range page.Items {
			m := &page.Items[i]
			pageIDs = append(pageIDs, m.ID)
			if recent.contains(m.ID) {
				continue
			}
			newItems++
			if cc.ownsMessage(m) && persistsMessageRow(m) {
				ids = append(ids, m.ID)
				candidates = append(candidates, m)
			}
		}
		if newItems == 0 {
			clearProbeCursor()
			cc.cs.OldestUncertain = false
			return false, true, nil
		}
		recent.add(pageIDs)

		familiar := false
		if len(ids) > 0 {
			archived, err := imp.store.ArchivedSourceMessageIDs(ctx, cc.sourceID, ids)
			if err != nil {
				sum.Errors++
				clearProbeCursor()
				return false, false, nil //nolint:nilerr // keep the scan due so the next run retries this best-effort lookup
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, false, ctxErr
			}
			cc.rememberParents(page.Items)
			familiar = len(archived) > 0
			for _, m := range candidates {
				if _, ok := archived[m.ID]; ok {
					continue
				}
				keep, err := imp.retainMessage(ctx, cc, m, nil, sum)
				if errors.Is(err, errRetryPage) {
					return false, false, nil
				}
				if err != nil {
					return false, false, err
				}
				if keep {
					cc.cs.Done = false
					sum.ChatsReopened++
					clearProbeCursor()
					return true, true, nil
				}
			}
		}
		if familiar {
			if !cc.cs.OldestUncertain {
				clearProbeCursor()
				return false, true, nil
			}
			if !page.HasMore || page.OldestCursor == "" || page.OldestCursor == cursor {
				if page.OldestCursor != "" {
					cc.cs.Oldest = page.OldestCursor
				}
				cc.cs.OldestUncertain = false
				clearProbeCursor()
				return false, true, nil
			}
			cc.cs.Oldest = page.OldestCursor
			cursor = page.OldestCursor
			clearProbeCursor()
			advancedArchived = true
			if cc.opts.stopRequested() {
				sum.Stopped = true
				return false, false, nil
			}
			continue
		}

		if !page.HasMore || page.OldestCursor == "" || page.OldestCursor == cursor {
			clearProbeCursor()
			cc.cs.OldestUncertain = false
			return false, true, nil
		}
		advancedArchived = advancedArchived || len(ids) > 0
		cursor = page.OldestCursor
		cc.cs.TailProbeCursor = cursor
		if cc.opts.stopRequested() {
			sum.Stopped = true
			return false, false, nil
		}
	}

	if advancedArchived {
		// Resume beyond archived or policy-omitted pages without a backfill.
		return false, false, nil
	}

	// A very long event-only run is unusual. Route it through normal backfill
	// rather than letting the probe bound hide content on every future scan.
	clearProbeCursor()
	cc.cs.Done = false
	sum.ChatsReopened++
	return true, true, nil
}

// captureObservations records the addresses observed on one chat participant.
// Capture is enrichment, not archive integrity: failures are logged and
// counted on the run, never fatal, so a hostile payload or unavailable service
// catalog cannot stop messages being archived.
func (imp *Importer) captureObservations(
	ctx context.Context,
	participantID int64,
	u *wire.User,
	ch *wire.Chat,
	sourceID int64,
	conversationID int64,
	accountID string,
	bridgePrefix string,
	sum *ImportSummary,
) {
	results, err := imp.obs.capture(ctx, participantID, u, captureContext{
		SourceID: sourceID, ConversationID: conversationID, AccountID: accountID, Network: ch.Network,
		BridgePrefix: bridgePrefix,
	})
	if err != nil && ctx.Err() == nil {
		logging.FromContext(ctx).Warn("beeper observation capture failed",
			"participant_id", participantID, "beeper_user_id", u.ID, "error", err)
		sum.Errors++
	}
	for _, result := range results {
		if ctx.Err() != nil {
			return
		}
		if result.Created {
			sum.ObservationsRecorded++
		}
		outcome, merr := imp.matcher.match(ctx, participantID, result)
		if merr != nil {
			imp.obs = newObservationRecorder(imp.store)
			if ctx.Err() == nil {
				logging.FromContext(ctx).Warn("beeper identity matching failed",
					"participant_id", participantID, "beeper_user_id", u.ID, "error", merr)
				sum.Errors++
			}
			continue
		}
		sum.IdentityAutoResolved += int64(len(outcome.AutoResolved))
		sum.IdentityCandidates += int64(len(outcome.Suggested))
		sum.IdentityConflicts += int64(len(outcome.Conflicts))
	}
}

// recentIDWindow remembers the message IDs of the last few pages of a
// backfill walk. The live API's degenerate end-of-history pages re-serve the
// immediately preceding tail, so a few pages of memory detect them — and stay
// bounded on multi-million-message chats.
type recentIDWindow struct {
	pages []map[string]struct{}
	max   int
}

// recentIDWindowPages bounds the duplicate-detection window (see recentIDWindow).
const recentIDWindowPages = 5

func newRecentIDWindow(maxPages int) *recentIDWindow {
	return &recentIDWindow{max: maxPages}
}

func (w *recentIDWindow) contains(id string) bool {
	for _, page := range w.pages {
		if _, ok := page[id]; ok {
			return true
		}
	}
	return false
}

func (w *recentIDWindow) add(pageIDs []string) {
	page := make(map[string]struct{}, len(pageIDs))
	for _, id := range pageIDs {
		page[id] = struct{}{}
	}
	w.pages = append(w.pages, page)
	if len(w.pages) > w.max {
		w.pages = w.pages[1:]
	}
}

// backfillChat walks the chat's history oldest-ward (direction=before) from
// the stored resume cursor until the beginning of locally-available history.
// The incremental cursor (Newest) is primed from the first page so later runs
// can extend forward. Fetch errors leave the chat resumable rather than
// failing the run.
func (imp *Importer) backfillChat(ctx context.Context, cc *chatScope, state *SyncState, sum *ImportSummary) error {
	cs := cc.cs
	pages := 0
	recent := newRecentIDWindow(recentIDWindowPages)
	startedWithoutPosition := cs.Newest == "" && cs.Oldest == ""
	keepHistoryWalk := cs.Done && !cc.opts.Full && !cs.ReanchorBackfill && cs.ReconcileAfter != ""
	var insertFloor time.Time
	if keepHistoryWalk {
		insertFloor = parseReconcileAfter(cs.ReconcileAfter)
	}
	deferredNewest := ""
	walkCursor := cs.Oldest
	if walkCursor == "" {
		walkCursor = cs.UnverifiedBackfillCursor
	}
	if cs.Newest == "" {
		// Nothing covers the chat's newest messages until this walk finishes a
		// page read from the head. A walk that resumes lower down never does, so
		// a later run must come back for what arrived in the meantime.
		cs.NewerPending = true
	}
	var prevPageItems []wire.Message
	var peekedPage *wire.ListMessagesOutput
	hadPrevPage := false
	defer func() {
		cc.reconnectPrevPage = nil
		cc.reconnectCurPage = nil
		cc.reconnectPageHasMore = false
		cc.reconnectNextCursor = ""
		cc.reconnectPeekedPage = nil
		cc.reconnectHasPrev = false
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cursor, direction := walkCursor, "before"
		if cursor == "" {
			direction = "" // first page: newest messages
		}
		var page *wire.ListMessagesOutput
		var err error
		if peekedPage != nil {
			page = peekedPage
			peekedPage = nil
		} else {
			page, err = imp.listMessagesPage(ctx, cc.opts, cc.chatID, cursor, direction)
		}
		if err != nil {
			if errors.Is(err, errBeeperBudgetExpired) {
				sum.Stopped = true
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return imp.recordChatFetchError(ctx, cc, sum, err)
		}
		if deferredNewest == "" && cs.Newest == "" && page.NewestCursor != "" {
			deferredNewest = page.NewestCursor
		}
		deferUnverifiableCursors := startedWithoutPosition && cc.opts.hasAnyInvalidatedMessages && len(state.Anchors) == 0
		// A keep-history walk stays Done, so saving Newest before the page's
		// resume point would hide the messages it has not reached yet.
		if !deferUnverifiableCursors && !keepHistoryWalk {
			cs.UnverifiedBackfillCursor = ""
			if cs.Newest == "" && deferredNewest != "" {
				cs.Newest = deferredNewest
			}
		}
		// The live API does not report hasMore=false at the beginning of
		// history (observed stuck true): exhaustion is signalled by an empty
		// page with null cursors.
		if len(page.Items) == 0 {
			if cursor == "" {
				cs.NewerPending = false
			}
			cs.Done = true
			cs.ReanchorBackfill = false
			cs.OldestUncertain = false
			cs.UnverifiedBackfillCursor = ""
			return nil
		}
		// A chat that was empty when it finished is Done until its first
		// messages arrive. Reopen it so a walk that stops early can resume.
		if !keepHistoryWalk {
			cs.Done = false
		}
		// Near the beginning of history the live API degenerates: it re-serves
		// the oldest messages under a synthetic decrementing cursor, still with
		// hasMore=true. Skip items this walk already persisted and treat a page
		// with nothing new as end-of-history.
		pageIDs := pageMessageIDs(page.Items)
		cc.rememberParents(page.Items)
		persistIDs := make([]string, 0, len(page.Items))
		for i := range page.Items {
			m := &page.Items[i]
			if !recent.contains(m.ID) && cc.ownsMessage(m) && persistsMessageRow(m) {
				persistIDs = append(persistIDs, m.ID)
			}
		}
		existing, err := imp.store.MessageExistsBatchContext(ctx, cc.sourceID, persistIDs)
		if err != nil {
			return fmt.Errorf("look up archived Beeper messages: %w", err)
		}
		if cc.opts.hasInvalidatedMessages {
			cc.reconnectPrevPage = prevPageItems
			cc.reconnectCurPage = page.Items
			cc.reconnectPageHasMore = page.HasMore
			cc.reconnectNextCursor = page.OldestCursor
			cc.reconnectPeekedPage = nil
			cc.reconnectHasPrev = hadPrevPage || cursor == ""
		}
		newItems := 0
		sawPastInsertFloor := false
		for i := range page.Items {
			m := &page.Items[i]
			if recent.contains(m.ID) {
				continue
			}
			newItems++
			if !insertFloor.IsZero() && !m.Timestamp.IsZero() && m.Timestamp.Before(insertFloor.Add(-desktop.ArchivedSampleTolerance)) {
				sawPastInsertFloor = true
			}
			if !cc.ownsMessage(m) {
				continue
			}
			if !insertFloor.IsZero() && persistsMessageRow(m) && !m.Timestamp.IsZero() && m.Timestamp.Before(insertFloor) {
				if _, ok := existing[m.ID]; !ok {
					if cc.opts.hasInvalidatedMessages {
						reconnectedID, skipInsert, rerr := imp.tryReconnectInvalidatedMessage(ctx, cc, m, sum)
						if rerr != nil {
							if errors.Is(rerr, errRetryPage) {
								return nil
							}
							return rerr
						}
						if skipInsert || reconnectedID == 0 {
							continue
						}
						existing[m.ID] = reconnectedID
					} else {
						continue
					}
				}
			}
			if err := imp.processMessageWithExisting(ctx, cc, m, false, existing, sum); err != nil {
				if errors.Is(err, errRetryPage) {
					return nil
				}
				return err
			}
			if sum.Stopped {
				return nil
			}
		}
		if cc.opts.hasInvalidatedMessages {
			prevPageItems = page.Items
			hadPrevPage = true
			if cc.reconnectPeekedPage != nil {
				peekedPage = cc.reconnectPeekedPage
				cc.reconnectPeekedPage = nil
			}
		}
		// A canceled auxiliary write only counts as an item error, so stop
		// before the resume cursor moves past the item that missed it.
		if err := ctx.Err(); err != nil {
			return err
		}
		cc.chargeBudget(newItems)
		recent.add(pageIDs)
		armAnchorFromPage(state, cc.chatID, cc.merged, cc.opts.AccountID, page.Items)
		if cursor == "" {
			cs.NewerPending = false
		}
		deferUnverifiableCursors = startedWithoutPosition && cc.opts.hasAnyInvalidatedMessages && len(state.Anchors) == 0
		if !deferUnverifiableCursors {
			if !keepHistoryWalk {
				cs.UnverifiedBackfillCursor = ""
			}
			if cs.Newest == "" && deferredNewest != "" {
				cs.Newest = deferredNewest
			}
		}
		if newItems == 0 {
			cs.Done = true
			cs.ReanchorBackfill = false
			cs.OldestUncertain = false
			cs.UnverifiedBackfillCursor = ""
			return nil
		}
		if keepHistoryWalk && sawPastInsertFloor && !deferUnverifiableCursors {
			cs.UnverifiedBackfillCursor = ""
			return nil
		}
		if page.OldestCursor != "" {
			walkCursor = page.OldestCursor
			if deferUnverifiableCursors || keepHistoryWalk {
				cs.UnverifiedBackfillCursor = page.OldestCursor
			} else {
				cs.Oldest = page.OldestCursor
			}
		}
		pages++
		if pages%checkpointPageInterval == 0 {
			imp.checkpoint(ctx, cc.syncID, state, sum)
		}
		if !page.HasMore {
			cs.Done = true
			cs.ReanchorBackfill = false
			cs.OldestUncertain = false
			cs.UnverifiedBackfillCursor = ""
			return nil
		}
		if cc.limitReached() {
			return nil // resumable: walkUnfinished stays true
		}
		if cc.opts.stopRequested() {
			sum.Stopped = true
			return nil // resumable: walkUnfinished stays true
		}
		if page.OldestCursor == "" {
			// Defensive: hasMore without a cursor would loop on the same page.
			return nil
		}
	}
}

// incrementalChat fetches messages newer than the stored cursor
// (direction=after, oldest→newest) and advances the cursor.
func (imp *Importer) incrementalChat(ctx context.Context, cc *chatScope, sum *ImportSummary) error {
	cs := cc.cs
	cursor := cs.Newest
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cc.limitReached() {
			return nil
		}
		page, err := imp.listMessagesPage(ctx, cc.opts, cc.chatID, cursor, "after")
		if err != nil {
			if errors.Is(err, errBeeperBudgetExpired) {
				sum.Stopped = true
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return imp.recordChatFetchError(ctx, cc, sum, err)
		}
		// An empty page (null cursors) marks the head; hasMore is not a
		// reliable signal on the live API.
		if len(page.Items) == 0 {
			cs.NewerPending = false
			return nil
		}
		cc.rememberParents(page.Items)
		persistIDs := make([]string, 0, len(page.Items))
		for i := range page.Items {
			m := &page.Items[i]
			if !cc.ownsMessage(m) {
				continue
			}
			if persistsMessageRow(m) {
				persistIDs = append(persistIDs, m.ID)
			} else if m.Type == "REACTION" && m.LinkedMessageID != "" {
				persistIDs = append(persistIDs, m.LinkedMessageID)
			}
		}
		existing, err := imp.store.MessageExistsBatchContext(ctx, cc.sourceID, persistIDs)
		if err != nil {
			return fmt.Errorf("look up archived Beeper messages: %w", err)
		}
		processed := 0
		for i := range page.Items {
			m := &page.Items[i]
			if !cc.ownsMessage(m) {
				processed++
				continue
			}
			if err := imp.processMessageWithExisting(ctx, cc, m, true, existing, sum); err != nil {
				if errors.Is(err, errRetryPage) {
					if sum.Stopped {
						return nil
					}
					return nil // cursor not advanced; next run retries this page
				}
				return err
			}
			if sum.Stopped {
				return nil
			}
			processed++
		}
		// A canceled auxiliary write only counts as an item error, so stop
		// before the cursor moves past the item that missed it.
		if err := ctx.Err(); err != nil {
			return err
		}
		cc.chargeBudget(processed)
		// A non-advancing cursor means the API is re-serving the same page
		// (same misbehavior the backfill defends against): stop rather than
		// spin forever.
		if page.NewestCursor == "" || page.NewestCursor == cursor {
			cs.NewerPending = false
			return nil
		}
		cursor = page.NewestCursor
		cs.Newest = cursor
		cs.NewerPending = page.HasMore
		if cc.opts.stopRequested() {
			sum.Stopped = true
			return nil
		}
		if cc.limitReached() || !page.HasMore {
			return nil
		}
	}
}

// reconcileChat re-walks the head of the chat (newest-ward pages) re-upserting
// messages newer than cutoff that changed since they were archived. This
// catches in-place edits, deletions, and reaction changes on recent messages,
// which the forward-only incremental cursor cannot observe. Messages that
// match their archived copy are skipped, so a frequent schedule does not
// rewrite the whole window on every run. Changes older than the window are
// only repaired by --full runs (documented limitation).
func (imp *Importer) reconcileChat(ctx context.Context, cc *chatScope, cutoff time.Time, sum *ImportSummary) error {
	var insertFloor time.Time
	if cc.cs.ReconcileAfter != "" {
		if floor := parseReconcileAfter(cc.cs.ReconcileAfter); !floor.IsZero() && floor.After(cutoff) {
			insertFloor = floor
		}
	}
	cc.cs.pruneUnfinished(cutoff)
	cursor, direction := "", ""
	for range maxReconcilePages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cc.limitReached() {
			return nil
		}
		page, err := imp.listMessagesPage(ctx, cc.opts, cc.chatID, cursor, direction)
		if err != nil {
			if errors.Is(err, errBeeperBudgetExpired) {
				sum.Stopped = true
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return imp.recordChatFetchError(ctx, cc, sum, err)
		}
		cc.rememberParents(page.Items)
		ownedIDs := make([]string, 0, len(page.Items))
		for i := range page.Items {
			if cc.ownsMessage(&page.Items[i]) {
				ownedIDs = append(ownedIDs, page.Items[i].ID)
			}
		}
		archived, err := imp.store.StoredMessagesContext(ctx, cc.sourceID, rawArchiveFormat, ownedIDs)
		if err != nil {
			return fmt.Errorf("look up archived Beeper messages: %w", err)
		}
		existing := make(map[string]int64, len(archived))
		for id, stored := range archived {
			existing[id] = stored.ID
		}
		reachedCutoff := false
		processed := 0
		for i := range page.Items {
			m := &page.Items[i]
			if m.Timestamp.Before(cutoff) {
				reachedCutoff = true
				continue
			}
			if !cc.ownsMessage(m) {
				continue
			}
			if prior, ok := archived[m.ID]; ok {
				unchanged, err := imp.matchesArchive(ctx, cc, m, prior)
				if err != nil {
					return err
				}
				if unchanged {
					// A reply archived before its parent links to nothing.
					// Retry the link until the parent arrives; the chat's
					// buffered pairs flush after the walk.
					if m.LinkedMessageID != "" && !prior.ReplyToMessageID.Valid {
						cc.cs.PendingReplies = append(cc.cs.PendingReplies, [2]string{m.ID, m.LinkedMessageID})
					}
					sum.MessagesUnchanged++
					continue
				}
			} else if !insertFloor.IsZero() && m.Timestamp.Before(insertFloor) {
				// Do not insert unknown messages predating the re-anchor floor
				// (such as unarchived messages skipped by keep-history); existing
				// archived rows above still refresh across the full recheck window.
				continue
			}
			// Targets in this window are re-persisted when they change,
			// refreshing their embedded reactions[], so REACTION events need
			// no refetch.
			if err := imp.processMessageWithExisting(ctx, cc, m, false, existing, sum); err != nil {
				if errors.Is(err, errRetryPage) {
					return nil
				}
				return err
			}
			if sum.Stopped {
				return nil
			}
			processed++
		}
		cc.chargeBudget(processed)
		if cc.opts.stopRequested() {
			sum.Stopped = true
			return nil
		}
		if cc.limitReached() || reachedCutoff || len(page.Items) == 0 || !page.HasMore || page.OldestCursor == "" {
			return nil
		}
		cursor, direction = page.OldestCursor, "before"
	}
	return nil
}

// processMessage routes one message event: REACTION events refresh their
// target (when refetchReactionTarget is set), deletions tombstone, hidden
// events are skipped, and everything else persists.
func (imp *Importer) processMessage(ctx context.Context, cc *chatScope, m *wire.Message, refetchReactionTarget bool, sum *ImportSummary) error {
	return imp.processMessageWithExisting(ctx, cc, m, refetchReactionTarget, nil, sum)
}

func (imp *Importer) processMessageWithExisting(ctx context.Context, cc *chatScope, m *wire.Message, refetchReactionTarget bool, existing map[string]int64, sum *ImportSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !cc.ownsMessage(m) {
		return nil
	}
	if m.Type == "REACTION" {
		// The target message's embedded reactions[] are the authoritative
		// current state. Backfill and reconcile walks visit the target
		// anyway; only the incremental walk must refetch it (the target is
		// older than its cursor).
		if !refetchReactionTarget || m.LinkedMessageID == "" {
			return nil
		}
		return imp.refreshReactionTarget(ctx, cc, m, existing, sum)
	}
	if m.IsDeleted {
		if err := imp.store.MarkMessageDeletedContext(ctx, cc.sourceID, m.ID); err != nil {
			sum.Errors++
		}
		sum.MessagesProcessed++
		return nil
	}
	if !persistsMessageRow(m) {
		return nil
	}
	if existing == nil {
		var err error
		existing, err = imp.store.MessageExistsBatchContext(ctx, cc.sourceID, []string{m.ID})
		if err != nil {
			return fmt.Errorf("look up archived Beeper message: %w", err)
		}
	}
	if cc.opts.hasInvalidatedMessages && existing[m.ID] == 0 {
		reconnectedID, skipInsert, rerr := imp.tryReconnectInvalidatedMessage(ctx, cc, m, sum)
		if rerr != nil {
			return rerr
		}
		if skipInsert {
			return nil
		}
		if reconnectedID > 0 {
			existing[m.ID] = reconnectedID
		}
	}
	if keep, err := imp.retainMessageAndRoster(ctx, cc, m, existing, sum); err != nil || !keep {
		return err
	}
	err := imp.persistMessage(ctx, cc, m, existing, sum)
	if err == nil {
		sum.MessagesProcessed++
	}
	return err
}

// matchesArchive reports whether m is unchanged since it was archived, so a
// re-walk can skip rewriting it. The archived Beeper JSON carries every field
// the API sends, including edits, deletion flags, and embedded reactions, and
// persistMessage writes it last, so a match also means the earlier writes for
// that message finished, unless a write failed and left it unfinished. A
// message with media that still needs a download,
// or that the current media policy no longer excludes, is treated as changed,
// so the re-walk keeps retrying the fetch.
func (imp *Importer) matchesArchive(ctx context.Context, cc *chatScope, m *wire.Message, prior store.StoredMessage) (bool, error) {
	// A deletion leaves the last live JSON intact, so a returning message
	// can match it while still needing its tombstone cleared.
	if prior.DeletedFromSourceAt.Valid {
		return false, nil
	}
	if _, unfinished := cc.cs.Unfinished[m.ID]; unfinished || !persistsMessageRow(m) || !sameJSON(prior.Raw, m.Raw) {
		return false, nil
	}
	if len(m.Attachments) == 0 || cc.opts.NoMedia || cc.opts.AttachmentsDir == "" {
		return true, nil
	}
	policy := effectiveMediaPolicy(cc.opts)
	existing, err := imp.store.MessageBeeperAttachments(ctx, prior.ID)
	if err != nil {
		return false, fmt.Errorf("load archived Beeper attachments: %w", err)
	}
	for i := range m.Attachments {
		ref := wire.AssetRef(&m.Attachments[i])
		if ref == "" {
			continue
		}
		stored, ok := existing[wire.AttachmentID(ref)]
		if !ok {
			return false, nil
		}
		switch {
		case stored.ContentHash != "",
			stored.State == attachmentpolicy.StateUnavailable,
			stored.State == attachmentpolicy.StateSkipped &&
				policy.Evaluate(cc.opts.MediaConversation, int64(stored.Size)) != "":
		default:
			return false, nil
		}
	}
	return true, nil
}

// sameJSON reports whether two JSON values are equal, ignoring member order
// and insignificant whitespace.
func sameJSON(a, b jsontext.Value) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	ca, cb := slices.Clone(a), slices.Clone(b)
	if ca.Canonicalize() != nil || cb.Canonicalize() != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// pageMessageIDs returns the Beeper message IDs on one page.
func pageMessageIDs(items []wire.Message) []string {
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	return ids
}

// persistsMessageRow reports whether processMessage archives a message row.
// Reactions update their target, deletions tombstone an existing row, and
// hidden events are intentionally omitted.
func persistsMessageRow(m *wire.Message) bool {
	return m.Type != "REACTION" && !m.IsDeleted && !m.IsHidden
}

// refreshReactionTarget re-fetches and re-persists the message a REACTION
// event points at, refreshing its embedded reactions (and any edit). A 404
// target is expected churn; other fetch failures return errRetryPage so the
// incremental cursor does not advance past the event — the reaction would
// otherwise be lost, since its target is outside the reconcile window.
func (imp *Importer) refreshReactionTarget(ctx context.Context, cc *chatScope, m *wire.Message, existing map[string]int64, sum *ImportSummary) error {
	target, found, err := imp.fetchLinkedMessage(ctx, cc, m, "reaction", sum)
	if err != nil || !found {
		return err
	}
	if target.IsDeleted {
		if derr := imp.store.MarkMessageDeletedContext(ctx, cc.sourceID, target.ID); derr != nil {
			sum.Errors++
		}
		return nil
	}
	if target.IsHidden || target.Type == "REACTION" {
		return nil
	}
	if existing == nil {
		existing = make(map[string]int64)
	}
	if _, ok := existing[target.ID]; !ok {
		found, lerr := imp.store.MessageExistsBatchContext(ctx, cc.sourceID, []string{target.ID})
		if lerr != nil {
			return fmt.Errorf("look up archived Beeper message: %w", lerr)
		}
		if id, ok := found[target.ID]; ok {
			existing[target.ID] = id
		}
	}
	_, existed := existing[target.ID]
	if !existed && cc.opts.hasInvalidatedMessages {
		reconnectedID, skipInsert, rerr := imp.tryReconnectInvalidatedMessage(ctx, cc, target, sum)
		if rerr != nil {
			return rerr
		}
		if skipInsert {
			return nil
		}
		if reconnectedID > 0 {
			existing[target.ID] = reconnectedID
			existed = true
		}
	}
	if !existed && !cc.opts.Full && !cc.cs.ReanchorBackfill && cc.cs.ReconcileAfter != "" {
		if floor := parseReconcileAfter(cc.cs.ReconcileAfter); !floor.IsZero() && target.Timestamp.Before(floor) {
			return nil
		}
	}
	if keep, err := imp.retainMessageAndRoster(ctx, cc, target, existing, sum); err != nil || !keep {
		return err
	}
	if err := imp.persistMessage(ctx, cc, target, existing, sum); err != nil {
		return err
	}
	sum.ReactionsRefreshed++
	return nil
}

func (imp *Importer) resolveMessageSender(ctx context.Context, cc *chatScope, m *wire.Message, sum *ImportSummary) (int64, error) {
	id, err := imp.res.resolveIDForPolicy(ctx, m.SenderID, m.SenderName, cc.convID)
	if err != nil {
		return 0, err
	}
	if id != 0 && !cc.membershipComplete {
		if err := imp.store.EnsureConversationParticipantContext(ctx, cc.convID, id, "member"); err != nil {
			sum.Errors++
		}
	}
	return id, nil
}

// persistMessage writes a single message via the granular store path.
// Store-level failures are fatal (they indicate DB problems, not item churn);
// per-item auxiliary failures (FTS, recipients, reactions) are counted and
// recorded but do not abort the run. A rewrite of an archived message counts
// as updated rather than added.
func (imp *Importer) persistMessage(ctx context.Context, cc *chatScope, m *wire.Message, existing map[string]int64, sum *ImportSummary) (err error) {
	_, existed := existing[m.ID]
	// A failed per-item write below marks the message unfinished, so the
	// reconcile pass rewrites it even though its archived JSON matches.
	// Failed downloads are excluded: their typed markers already drive retries.
	errorsBefore := sum.Errors
	msg, text := mapMessage(m, cc.convID, cc.sourceID)
	senderPID, err := imp.resolveMessageSender(ctx, cc, m, sum)
	if err != nil {
		return err
	}
	if senderPID != 0 {
		msg.SenderID = sql.NullInt64{Int64: senderPID, Valid: true}
	}
	messageID, err := imp.store.UpsertMessageContext(ctx, &msg)
	if err != nil {
		return err
	}
	existing[m.ID] = messageID
	// The stored rows may now show a newer version than the archived JSON,
	// which a later revert at the source would match. Any failure from here
	// on marks the message unfinished so the reconcile pass still rewrites it.
	marked := false
	defer func() {
		if err != nil && !marked {
			// Cleanup must finish after cancellation.
			err = errors.Join(err, imp.recordUnfinished(context.WithoutCancel(ctx), cc, m, sum))
		}
	}()
	bodyHTML := MessageHTML(m)
	if err := imp.store.UpsertMessageBodyContext(ctx, messageID, sql.NullString{String: text, Valid: text != ""}, sql.NullString{String: bodyHTML, Valid: bodyHTML != ""}); err != nil {
		return err
	}
	if err := imp.store.IndexStoredMessageWithSenderNameContext(ctx, messageID, m.SenderName); err != nil {
		sum.Errors++
	}
	if m.EditedTimestamp != nil && !m.EditedTimestamp.IsZero() {
		if err := imp.store.SetMessageEditedContext(ctx, messageID); err != nil {
			sum.Errors++
		}
	}

	// Runs even without media downloads, so an edit that removed every
	// attachment clears the stale rows.
	attachmentErrorsBefore := sum.Errors
	requestCtx, cancel := cc.opts.requestContext(ctx)
	attachmentsStored := imp.persistAttachments(requestCtx, cc.syncID, messageID, cc.chatID, m, cc.opts, sum)
	cancel()
	if cc.opts.budgetExpired() {
		sum.Stopped = true
	}
	attachmentErrors := sum.Errors - attachmentErrorsBefore
	if attachmentsStored {
		sum.mediaErrorsWithMarkers += attachmentErrors
	}

	if err := imp.persistMentions(ctx, cc.convID, messageID, m, sum); err != nil {
		return err
	}
	if err := imp.persistReactions(ctx, cc.convID, messageID, m, sum); err != nil {
		return err
	}
	// Archive the exact original message JSON. m.Raw is captured verbatim at
	// decode time (Message.UnmarshalJSON) so it preserves every API field
	// including ones we do not model; fall back to re-marshalling only if a
	// message was constructed without going through a decode. It is written
	// last because reconcileChat skips a message whose archived JSON matches:
	// a run interrupted before this point must leave the message to be redone.
	raw := []byte(m.Raw)
	if len(raw) == 0 {
		marshaled, merr := json.Marshal(m, json.Deterministic(true))
		if merr != nil {
			return fmt.Errorf("marshal beeper message raw archive: %w", merr)
		}
		raw = marshaled
	}
	unfinished := !attachmentsStored || sum.Errors-errorsBefore > attachmentErrors
	if unfinished {
		marked = true
		// Cleanup must finish after cancellation.
		if err := imp.recordUnfinished(context.WithoutCancel(ctx), cc, m, sum); err != nil {
			return err
		}
	}
	if err := imp.store.UpsertMessageRawWithFormatContext(ctx, messageID, raw, rawArchiveFormat); err != nil {
		return fmt.Errorf("archive beeper message raw: %w", err)
	}
	if existed {
		if err := imp.store.ClearMessageDeletedFromSourceContext(ctx, cc.sourceID, m.ID); err != nil {
			return fmt.Errorf("clear Beeper message tombstone: %w", err)
		}
	}
	if !unfinished {
		delete(cc.cs.Unfinished, m.ID)
	}

	// Pages arrive newest-first, so a reply can precede its parent even
	// within one page; buffer all pairs in the (checkpointed) chat state and
	// link after the walk.
	if m.LinkedMessageID != "" {
		cc.cs.PendingReplies = append(cc.cs.PendingReplies, [2]string{m.ID, m.LinkedMessageID})
	}

	if existed {
		sum.MessagesUpdated++
	} else {
		sum.MessagesAdded++
	}
	return nil
}

// tryReconnectInvalidatedMessage checks whether a live message not currently
// matched by source_message_id corresponds to a retired (msgvault-invalidated:*)
// archived message from a prior Beeper re-anchor (for example, during --full
// runs or reaction refreshes targeting messages older than the re-anchor
// overlap window). A unique stable-identifier match is rekeyed in place so the
// subsequent upsert updates the existing row without duplicating history. An
// ambiguous or uncertain match is recorded as an error and skipped rather than
// guessing or duplicating.
func (imp *Importer) tryReconnectInvalidatedMessage(
	ctx context.Context,
	cc *chatScope,
	m *wire.Message,
	sum *ImportSummary,
) (reconnectedID int64, skipInsert bool, err error) {
	if m.Timestamp.IsZero() {
		if cc.cs != nil && cc.cs.ReanchorBackfill {
			return 0, false, nil
		}
		retiredIDs, rerr := imp.store.FindTimestamplessInvalidatedBeeperMessageIDs(ctx, cc.sourceID, cc.convID)
		if rerr != nil {
			return 0, false, rerr
		}
		if len(retiredIDs) == 0 {
			return 0, false, nil
		}
		candidateIDs := make([]string, len(retiredIDs))
		for i, id := range retiredIDs {
			candidateIDs[i] = fmt.Sprintf("#%d", id)
		}
		ambigErr := fmt.Errorf(
			"live message %s in chat %s has no timestamp and retired timestampless archived message(s) [%s] exist; skipped without duplicating or overwriting archived history",
			m.ID, cc.chatID, strings.Join(candidateIDs, ", "),
		)
		imp.recordItem(ctx, cc.syncID, m.ID, "reanchor", store.SyncRunItemStatusSkipped, "beeper_retired_match_uncertain", ambigErr)
		sum.SkippedRetiredMatches = append(sum.SkippedRetiredMatches, SkippedRetiredMatch{
			ChatID:             cc.chatID,
			LiveMessageID:      m.ID,
			ArchivedMessageIDs: retiredIDs,
		})
		return 0, true, nil
	}
	ts := m.Timestamp.UTC()
	retiredRows, err := imp.store.FindInvalidatedBeeperMessagesInRange(
		ctx, cc.sourceID, cc.convID,
		ts.Add(-desktop.ArchivedSampleTolerance),
		ts.Add(desktop.ArchivedSampleTolerance),
	)
	if err != nil {
		return 0, false, err
	}
	if len(retiredRows) == 0 {
		return 0, false, nil
	}

	retiredEv := make([]archivedEvidence, len(retiredRows))
	var uncertainIDs []int64
	hasUncertainRaw := false
	hasUncertainSameInstant := false
	liveSenderID := strings.TrimSpace(m.SenderID)
	for i := range retiredRows {
		ev := buildArchivedEvidence(cc.opts.AccountID, cc.chatID, &retiredRows[i])
		retiredEv[i] = ev
		if ev.isSender != m.IsSender {
			continue
		}
		diff := ts.Sub(ev.timestamp)
		if diff < 0 {
			diff = -diff
		}
		if diff > desktop.ArchivedSampleTolerance {
			continue
		}
		archHasSender := strings.TrimSpace(ev.senderID) != "" || len(ev.senderBeeperIdentifiers) > 0
		if liveSenderID == "" || !archHasSender {
			hasUncertainRaw = true
			uncertainIDs = append(uncertainIDs, ev.dbID)
			continue
		}
		if !ev.matchesSenderID(cc.opts.AccountID, liveSenderID) {
			continue
		}
		if !ev.hasRaw {
			hasUncertainRaw = true
			uncertainIDs = append(uncertainIDs, ev.dbID)
			continue
		}
		if ev.hasRawTimestamp && ev.timestamp.Equal(ts) {
			hasUncertainSameInstant = true
			uncertainIDs = append(uncertainIDs, ev.dbID)
		}
	}

	// First test m directly against all retired archived rows in the tolerance
	// window. If m matches none of them and no retired row has incomplete raw
	// metadata or shares m's exact instant, m is a proven non-match and can
	// import without needing a bounded live-neighbor scan.
	directMatches := matchOverlapWindows(retiredEv, []wire.Message{*m})
	directMatched := directMatches.liveToArch[0]
	if len(directMatched) == 0 && !hasUncertainRaw && !hasUncertainSameInstant {
		return 0, false, nil
	}

	var matched []int
	windowComplete := true
	ambiguousLiveToArch := false
	ambiguousArchToLive := false
	if len(directMatched) > 0 {
		liveWindow, complete, werr := imp.nearbyLiveMessagesForReconnect(ctx, cc, m, ts, sum)
		if werr != nil {
			return 0, false, werr
		}
		windowComplete = complete
		matches := matchOverlapWindows(retiredEv, liveWindow)
		matched = matches.liveToArch[0]
		ambiguousLiveToArch = len(matched) > 1
		ambiguousArchToLive = len(matched) == 1 && len(matches.archToLive[matched[0]]) > 1

		if windowComplete && len(matched) == 1 && !ambiguousArchToLive && !hasUncertainRaw {
			targetID := retiredEv[matched[0]].dbID
			rekeyed, rerr := imp.store.RekeyInvalidatedBeeperMessage(ctx, cc.sourceID, targetID, m.ID)
			if rerr != nil {
				return 0, false, rerr
			}
			if rekeyed {
				return targetID, false, nil
			}
		}
	}

	if !windowComplete || ambiguousLiveToArch || ambiguousArchToLive || (len(matched) == 1 && hasUncertainRaw) || (len(matched) == 0 && (hasUncertainRaw || hasUncertainSameInstant)) {
		if cc.cs != nil && cc.cs.ReanchorBackfill {
			// Operator explicitly requested --anchor <chat>=backfill: preserve
			// archived rows untouched and import uncertain live messages separately.
			return 0, false, nil
		}
		var candidateIDs []string
		var candidateDBIDs []int64
		candIdx := matched
		if len(candIdx) == 0 {
			candIdx = directMatched
		}
		if len(candIdx) > 0 {
			for _, idx := range candIdx {
				id := retiredEv[idx].dbID
				candidateDBIDs = append(candidateDBIDs, id)
				candidateIDs = append(candidateIDs, fmt.Sprintf("#%d", id))
			}
		} else {
			for _, id := range uncertainIDs {
				candidateDBIDs = append(candidateDBIDs, id)
				candidateIDs = append(candidateIDs, fmt.Sprintf("#%d", id))
			}
		}
		ambigErr := fmt.Errorf(
			"live message %s in chat %s matches retired archived message(s) [%s] ambiguously or with changed/incomplete metadata; skipped without duplicating or overwriting archived history",
			m.ID, cc.chatID, strings.Join(candidateIDs, ", "),
		)
		imp.recordItem(ctx, cc.syncID, m.ID, "reanchor", store.SyncRunItemStatusSkipped, "beeper_retired_match_uncertain", ambigErr)
		sum.SkippedRetiredMatches = append(sum.SkippedRetiredMatches, SkippedRetiredMatch{
			ChatID:             cc.chatID,
			LiveMessageID:      m.ID,
			ArchivedMessageIDs: candidateDBIDs,
		})
		return 0, true, nil
	}

	return 0, false, nil
}

const maxReconnectNeighborPages = 5

// nearbyLiveMessagesForReconnect gathers persisted live messages around ts
// (within ±2*desktop.ArchivedSampleTolerance) so tryReconnectInvalidatedMessage can
// verify bidirectional uniqueness across nearby live candidates without
// letting whichever live message arrives first claim a shared archived row.
// It returns complete=false if the page bound is reached before scanning past
// both ends of the timestamp window.
func (imp *Importer) nearbyLiveMessagesForReconnect(
	ctx context.Context,
	cc *chatScope,
	target *wire.Message,
	ts time.Time,
	sum *ImportSummary,
) ([]wire.Message, bool, error) {
	windowRadius := 2 * desktop.ArchivedSampleTolerance
	lo := ts.Add(-windowRadius)
	hi := ts.Add(windowRadius)

	out := []wire.Message{*target}
	seen := map[string]struct{}{target.ID: {}}
	addItems := func(items []wire.Message) (passedLo, passedHi bool) {
		for i := range items {
			item := &items[i]
			if !persistsMessageRow(item) {
				continue
			}
			t := item.Timestamp.UTC()
			if !t.IsZero() {
				if t.Before(lo) {
					passedLo = true
				}
				if t.After(hi) {
					passedHi = true
				}
			}
			if !cc.ownsMessage(item) {
				continue
			}
			if _, dup := seen[item.ID]; dup {
				continue
			}
			if t.Before(lo) || t.After(hi) {
				continue
			}
			seen[item.ID] = struct{}{}
			out = append(out, *item)
		}
		return passedLo, passedHi
	}

	countNewAndRecord := func(dirSeen map[string]struct{}, items []wire.Message) int {
		n := 0
		for i := range items {
			if _, ok := dirSeen[items[i].ID]; !ok {
				dirSeen[items[i].ID] = struct{}{}
				n++
			}
		}
		return n
	}

	scanDirection := func(startCursor, dir string, maxPages int, initialSeen ...[]string) (bool, error) {
		cursor := startCursor
		dirSeen := make(map[string]struct{})
		for _, ids := range initialSeen {
			for _, id := range ids {
				dirSeen[id] = struct{}{}
			}
		}
		for range maxPages {
			if cursor == "" {
				return true, nil
			}
			neighborPage, err := imp.listMessagesPage(ctx, cc.opts, cc.chatID, cursor, dir)
			if errors.Is(err, errBeeperBudgetExpired) {
				sum.Stopped = true
				return false, errRetryPage
			}
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				_ = imp.recordChatFetchError(ctx, cc, sum, err)
				return false, errRetryPage
			}
			if len(neighborPage.Items) == 0 {
				return true, nil
			}
			newInDir := countNewAndRecord(dirSeen, neighborPage.Items)
			passedLo, passedHi := addItems(neighborPage.Items)
			if newInDir == 0 {
				// Degenerate end-of-history in this direction (e.g. TailCountdown
				// re-serving the oldest messages under a decrementing cursor).
				return true, nil
			}
			if (dir == "before" && passedLo) || (dir == "after" && passedHi) {
				return true, nil
			}
			nextCursor := neighborPage.OldestCursor
			if dir == "after" {
				nextCursor = neighborPage.NewestCursor
			}
			if !neighborPage.HasMore || nextCursor == "" || nextCursor == cursor {
				return true, nil
			}
			cursor = nextCursor
		}
		return false, nil
	}

	if len(cc.reconnectCurPage) > 0 {
		prevPassedLo, prevPassedHi := addItems(cc.reconnectPrevPage)
		curPassedLo, curPassedHi := addItems(cc.reconnectCurPage)
		passedLo := prevPassedLo || curPassedLo
		passedHi := prevPassedHi || curPassedHi
		curPageIDs := pageMessageIDs(cc.reconnectCurPage)

		beforeComplete := passedLo || !cc.reconnectPageHasMore || cc.reconnectNextCursor == ""
		if !beforeComplete {
			if cc.reconnectPeekedPage == nil {
				nextPage, err := imp.listMessagesPage(ctx, cc.opts, cc.chatID, cc.reconnectNextCursor, "before")
				if errors.Is(err, errBeeperBudgetExpired) {
					sum.Stopped = true
					return nil, false, errRetryPage
				}
				if err != nil {
					if ctx.Err() != nil {
						return nil, false, ctx.Err()
					}
					_ = imp.recordChatFetchError(ctx, cc, sum, err)
					return nil, false, errRetryPage
				}
				cc.reconnectPeekedPage = nextPage
			}
			if cc.reconnectPeekedPage == nil || len(cc.reconnectPeekedPage.Items) == 0 {
				beforeComplete = true
			} else {
				peekSeen := make(map[string]struct{}, len(curPageIDs))
				for _, id := range curPageIDs {
					peekSeen[id] = struct{}{}
				}
				peekNewIDs := countNewAndRecord(peekSeen, cc.reconnectPeekedPage.Items)
				peekPassedLo, _ := addItems(cc.reconnectPeekedPage.Items)
				if peekNewIDs == 0 || peekPassedLo || !cc.reconnectPeekedPage.HasMore || cc.reconnectPeekedPage.OldestCursor == "" || cc.reconnectPeekedPage.OldestCursor == cc.reconnectNextCursor {
					beforeComplete = true
				} else {
					var err error
					beforeComplete, err = scanDirection(cc.reconnectPeekedPage.OldestCursor, "before", maxReconnectNeighborPages-1, curPageIDs, pageMessageIDs(cc.reconnectPeekedPage.Items))
					if err != nil {
						return nil, false, err
					}
				}
			}
		}

		// When backfill started from the live head (cursor == "" -> reconnectHasPrev=true
		// with empty prevPage) there are no newer messages above curPage; otherwise
		// scan newer pages until passing hi. Seed only curPageIDs (not prevPage) so
		// advancing through the cached prevPage continues to newer pages.
		afterComplete := passedHi || (cc.reconnectHasPrev && len(cc.reconnectPrevPage) == 0)
		if !afterComplete {
			if target.SortKey == "" {
				afterComplete = false
			} else {
				var err error
				afterComplete, err = scanDirection(target.SortKey, "after", maxReconnectNeighborPages, curPageIDs)
				if err != nil {
					return nil, false, err
				}
			}
		}
		return out, beforeComplete && afterComplete, nil
	}

	// Reaction refresh or single-message path without page context: probe in
	// both directions around target.SortKey until both ends of [lo, hi] are covered.
	if target.SortKey == "" {
		return out, false, nil
	}
	targetIDs := []string{target.ID}
	beforeComplete, err := scanDirection(target.SortKey, "before", maxReconnectNeighborPages, targetIDs)
	if err != nil {
		return nil, false, err
	}
	afterComplete, err := scanDirection(target.SortKey, "after", maxReconnectNeighborPages, targetIDs)
	if err != nil {
		return nil, false, err
	}
	return out, beforeComplete && afterComplete, nil
}

// recordUnfinished marks m unfinished and checkpoints the state at once. The
// checkpoint must land before the message's JSON is archived: otherwise an
// interrupted run could leave current JSON with no record that the message
// still needs work, and the reconcile pass would skip it.
func (imp *Importer) recordUnfinished(ctx context.Context, cc *chatScope, m *wire.Message, sum *ImportSummary) error {
	cc.cs.markUnfinished(m.ID, m.Timestamp)
	if err := imp.checkpointNowContext(ctx, cc.syncID, cc.state, sum); err != nil {
		return fmt.Errorf("checkpoint unfinished Beeper message: %w", err)
	}
	return nil
}

// persistMentions writes "mention" recipient rows. No from/to rows are
// written: sender attribution lives in messages.sender_id and membership in
// conversation_participants (WhatsApp-importer precedent), which avoids a
// messages × group-size row explosion.
func (imp *Importer) persistMentions(ctx context.Context, convID, messageID int64, m *wire.Message, sum *ImportSummary) error {
	var ids []int64
	seen := map[int64]struct{}{}
	for _, uid := range m.Mentions {
		if uid == "" || uid == "@room" {
			continue
		}
		pid, err := imp.res.resolveIDForPolicy(ctx, uid, "", convID)
		if err != nil {
			return err
		}
		if _, dup := seen[pid]; pid == 0 || dup {
			continue
		}
		seen[pid] = struct{}{}
		ids = append(ids, pid)
	}
	if err := imp.store.ReplaceMessageRecipientsContext(ctx, messageID, "mention", ids, make([]string, len(ids))); err != nil {
		sum.Errors++
	}
	return nil
}

// persistReactions replaces the message's reactions from the embedded set.
// Embedded reactions carry no timestamp; created_at approximates with the
// target message's timestamp (cosmetic only).
func (imp *Importer) persistReactions(ctx context.Context, convID, messageID int64, m *wire.Message, sum *ImportSummary) error {
	reactions := make([]store.ReactionRef, 0, len(m.Reactions))
	for _, rc := range m.Reactions {
		pid, err := imp.res.resolveIDForPolicy(ctx, rc.ParticipantID, "", convID)
		if err != nil {
			return err
		}
		if pid == 0 {
			continue
		}
		typ := "key"
		if rc.Emoji {
			typ = "emoji"
		}
		reactions = append(reactions, store.ReactionRef{
			ParticipantID: pid,
			Type:          typ,
			Value:         rc.ReactionKey,
			CreatedAt:     m.Timestamp,
		})
	}
	if err := imp.store.ReplaceReactionsContext(ctx, messageID, reactions); err != nil {
		sum.Errors++
	}
	return nil
}

// flushReplies links the chat's buffered reply pairs once no history walk is
// unfinished.
// Pairs link parents by lookup, so until the backfill has archived the parents
// they ride along in the checkpointed chat state. SetReplyTo is idempotent;
// pairs whose parents are beyond locally-available history resolve to NULL. A
// canceled write keeps every pair buffered; other failed writes stay buffered
// for retry.
func (imp *Importer) flushReplies(ctx context.Context, cc *chatScope, sum *ImportSummary) {
	if cc.cs.walkUnfinished() || len(cc.cs.PendingReplies) == 0 {
		return
	}
	deduped := make([][2]string, 0, len(cc.cs.PendingReplies))
	seen := make(map[string]bool, len(cc.cs.PendingReplies))
	parentIDs := make([]string, 0, len(cc.cs.PendingReplies))
	for _, pr := range slices.Backward(cc.cs.PendingReplies) {
		if seen[pr[0]] {
			continue
		}
		seen[pr[0]] = true
		deduped = append(deduped, pr)
		if pr[1] != "" {
			parentIDs = append(parentIDs, pr[1])
		}
	}
	var archivedParents map[string]struct{}
	if len(parentIDs) > 0 && cc.opts.hasAnyInvalidatedMessages {
		archived, err := imp.store.ArchivedSourceMessageIDs(ctx, cc.sourceID, parentIDs)
		if err != nil {
			// Keep pending replies buffered when we cannot verify whether a
			// retired parent has reconnected yet.
			return
		}
		archivedParents = archived
	}
	var failed [][2]string
	for _, pr := range deduped {
		if archivedParents != nil && pr[1] != "" {
			if _, ok := archivedParents[pr[1]]; !ok {
				// Preserve retired links, but don't wait for a peer parent omitted by stub.
				if own, seen := cc.parents[pr[1]]; !seen || own {
					failed = append(failed, pr)
				}
				continue
			}
		}
		if err := imp.store.SetReplyToContext(ctx, cc.sourceID, pr[0], pr[1]); err != nil {
			if ctx.Err() != nil {
				return
			}
			sum.Errors++
			imp.recordItem(ctx, cc.syncID, pr[0], "reply", store.SyncRunItemStatusError, "beeper_reply_link_error",
				fmt.Errorf("link reply %s in chat %s: %w", pr[0], cc.chatID, err))
			failed = append(failed, pr)
		}
	}
	slices.Reverse(failed)
	cc.cs.PendingReplies = failed
}

// checkpoint persists the sync state mid-run so an interrupted run resumes.
// Flushes are throttled — the blob is O(chats) JSON (see checkpointMinInterval).
func (imp *Importer) checkpoint(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) {
	if time.Since(imp.lastCheckpoint) < checkpointMinInterval {
		return
	}
	imp.checkpointNow(ctx, syncID, state, sum)
}

// checkpointNow persists the sync state unconditionally: for the initial
// resume-state write and the final counters, which must never be skipped.
// It ignores cancellation so a stopped run still records where to resume.
func (imp *Importer) checkpointNow(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) {
	_ = imp.checkpointNowContext(context.WithoutCancel(ctx), syncID, state, sum)
}

func (imp *Importer) checkpointNowContext(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) error {
	blob, err := state.Marshal()
	if err != nil {
		return err
	}
	err = imp.store.UpdateSyncCheckpointContext(ctx, syncID, &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: sum.MessagesProcessed,
		MessagesAdded:     sum.MessagesAdded,
		MessagesUpdated:   sum.MessagesUpdated,
		ErrorsCount:       sum.Errors + sum.RosterRepairErrors,
	})
	if err == nil {
		imp.lastCheckpoint = time.Now()
	}
	return err
}

// recordItem records a per-item outcome on the sync run, including the one
// that a cancellation caused.
func (imp *Importer) recordItem(ctx context.Context, syncID int64, sourceMessageID, phase, status, kind string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_ = imp.store.RecordSyncRunItemContext(context.WithoutCancel(ctx), store.SyncRunItem{
		SyncRunID:       syncID,
		SourceMessageID: sourceMessageID,
		Phase:           phase,
		Status:          status,
		ErrorKind:       kind,
		ErrorMessage:    msg,
	})
}

// tailScanCycleID names a tail scan by its start time. Fixed-width
// nanoseconds keep IDs unique across back-to-back scans and make string
// order chronological (SyncState.Merge compares them).
func tailScanCycleID(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

// tailScanDue reports whether completed chats should be re-probed this run.
// An unset or unparseable timestamp counts as due, so archives written before
// tail scanning existed pick it up on their next sync.
func tailScanDue(last string, now time.Time) bool {
	t := parseWatermark(last)
	if t.IsZero() {
		return true
	}
	return now.Sub(t) >= tailScanInterval
}

func parseWatermark(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func parseReconcileAfter(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return parseWatermark(s)
}

// formatWatermark renders a fixed-width UTC RFC3339 string so watermarks are
// order-comparable as strings (see SyncState.Merge).
func formatWatermark(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func (imp *Importer) fetchLinkedMessage(ctx context.Context, cc *chatScope, m *wire.Message, phase string, sum *ImportSummary) (*wire.Message, bool, error) {
	requestCtx, cancel := cc.opts.requestContext(ctx)
	target, err := imp.client.GetMessage(requestCtx, cc.chatID, m.LinkedMessageID)
	cancel()
	err = cc.opts.budgetError(ctx, err)
	if errors.Is(err, errBeeperBudgetExpired) {
		sum.Stopped = true
		return nil, false, errRetryPage
	}
	if errors.Is(err, desktop.ErrNotFound) {
		imp.recordItem(ctx, cc.syncID, m.ID, phase, store.SyncRunItemStatusSkipped, "beeper_"+phase+"_target_missing", err)
		return nil, false, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		imp.recordItem(ctx, cc.syncID, m.ID, phase, store.SyncRunItemStatusError, "beeper_fetch_error", err)
		sum.failChat(cc.chatID, false, err)
		sum.FetchErrors++
		sum.Errors++
		return nil, false, errRetryPage
	}
	if !cc.ownsMessage(target) {
		return nil, false, nil
	}
	return target, true, nil
}

// Only unwrap account-scoped Beeper IDs belonging to the current account.
func stubUserID(account, id string) string {
	if !strings.HasPrefix(id, beeperidentity.Prefix+":") {
		return id
	}
	prefix := beeperidentity.Prefix + ":" + beeperidentity.EncodePart(account) + ":"
	_, raw, ok := strings.Cut(strings.TrimPrefix(id, prefix), ":")
	if !ok || beeperidentity.Fallback(account, raw) != id {
		return ""
	}
	return raw
}

func (cc *chatScope) sentByOwner(m *wire.Message) bool {
	return m.IsSender || cc.self[m.SenderID]
}

func (cc *chatScope) directlyInvolvesOwner(m *wire.Message) bool {
	if cc.sentByOwner(m) {
		return true
	}
	if m.Mentions != nil {
		return slices.ContainsFunc(m.Mentions, func(id string) bool { return cc.self[id] })
	}
	// Legacy messages omit mentions and can quote the parent's links.
	text := textWithoutTags(m.Text)
	for id := range cc.self {
		if strings.Contains(text, "(https://matrix.to/#/"+id+")") {
			return true
		}
	}
	return false
}

// A reply can precede its parent or refer to a message skipped by the page walk.
func (cc *chatScope) rememberParents(items []wire.Message) {
	if cc.parents == nil {
		return
	}
	for i := range items {
		m := &items[i]
		if cc.ownsMessage(m) {
			cc.parents[m.ID] = cc.sentByOwner(m)
		}
	}
}

func (imp *Importer) retainMessageAndRoster(ctx context.Context, cc *chatScope, m *wire.Message, existing map[string]int64, sum *ImportSummary) (bool, error) {
	keep, err := imp.retainMessage(ctx, cc, m, existing, sum)
	if err == nil && !keep && !cc.membershipComplete {
		_, err = imp.resolveMessageSender(ctx, cc, m, sum)
	}
	return keep, err
}

func (imp *Importer) retainMessage(ctx context.Context, cc *chatScope, m *wire.Message, existing map[string]int64, sum *ImportSummary) (bool, error) {
	if cc.retention != conversationpolicy.Stub || existing[m.ID] != 0 || cc.directlyInvolvesOwner(m) {
		return true, nil
	}
	id := m.LinkedMessageID
	if id == "" {
		return false, nil
	}
	if own, ok := cc.parents[id]; ok {
		return own, nil
	}
	stored, err := roomretention.StoredOwnership(ctx, imp.store, cc.sourceID, cc.convID, []string{id}, participantIdentifierType, func(sender string) bool {
		return cc.self[stubUserID(cc.opts.AccountID, sender)]
	})
	if err != nil {
		return false, err
	}
	own, ok := stored[id]
	if !ok {
		parent, found, err := imp.fetchLinkedMessage(ctx, cc, m, "reply", sum)
		if err != nil {
			return false, err
		}
		// A missing parent may have been ours.
		own = !found || cc.sentByOwner(parent)
	}
	cc.parents[id] = own
	return own, nil
}
