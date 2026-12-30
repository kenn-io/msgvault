package beeper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store"
)

// Optional repairs follow message work, at most sixteen per run. Failed rooms
// back off for a day so they cannot starve later rooms, pin discovery, or fail
// a sync whose message work already completed.
const maxRosterRepairsPerRun = 16

// rosterRepairBackoff is how long a failed quiet-room repair waits before the
// next attempt. A full sync or new activity in the room refreshes it sooner.
const rosterRepairBackoff = 24 * time.Hour

func (imp *Importer) repairQuietRosters(ctx context.Context, syncID, sourceID int64, opts ImportOptions, state *SyncState, chats []chatVisit, sum *ImportSummary) (bool, error) {
	ids, err := imp.store.ListUnresolvedConversationIDs(ctx, sourceID)
	if err != nil {
		return false, err
	}
	queued := make(map[string]bool, len(ids))
	for _, id := range ids {
		queued[id] = true
	}
	for id, room := range state.Chats {
		if room != nil && room.RosterWork != nil && room.RosterWork.Phase != "done" && !queued[id] {
			ids = append(ids, id)
		}
	}
	seen := make(map[string]bool, len(chats))
	for _, chat := range chats {
		seen[chat.ID] = true // Normal sync already attempted these rosters.
	}
	now := time.Now().UTC()
	attempts := 0
	for _, chatID := range ids {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if opts.stopRequested() {
			return true, nil // Completed message work remains complete.
		}
		if attempts == maxRosterRepairsPerRun {
			return false, nil
		}
		cs := state.Chats[chatID]
		if seen[chatID] || cs == nil || !cs.Done || cs.Gone || parseWatermark(cs.RosterRetryAfter).After(now) {
			continue
		}
		attempts++
		stop, err := imp.repairQuietRoster(ctx, syncID, sourceID, chatID, opts, cs, now, sum)
		if err != nil || stop {
			return stop, err
		}
	}
	return false, nil
}

// repairQuietRoster refreshes one quiet room's membership. It returns stop when
// optional work should end for this run, and an error only when the import
// context is canceled. Every other failure defers the room.
func (imp *Importer) repairQuietRoster(ctx context.Context, syncID, sourceID int64, chatID string, opts ImportOptions, cs *ChatState, now time.Time, sum *ImportSummary) (bool, error) {
	deferRoom := func(reason string, status string, cause error) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		cs.RosterRetryAfter = formatWatermark(now.Add(rosterRepairBackoff))
		if status == store.SyncRunItemStatusError {
			sum.RosterRepairErrors++
			logging.FromContext(ctx).Warn("quiet Beeper roster repair failed", "chat", chatID, "error", cause)
		}
		imp.recordItem(ctx, syncID, chatID, "membership", status, reason, cause)
		return opts.stopRequested(), nil
	}
	failed := func(cause error) (bool, error) {
		if errors.Is(opts.budgetError(ctx, cause), errBeeperBudgetExpired) {
			return deferRoom("beeper_roster_repair_deferred", store.SyncRunItemStatusSkipped, cause)
		}
		return deferRoom("beeper_roster_repair_failed", store.SyncRunItemStatusError, cause)
	}

	// The probe timeout bounds only the provider request. Roster writes for a
	// large room can outlast it, so they share the run's budget instead.
	requestCtx, cancelRequest := opts.requestContext(ctx)
	defer cancelRequest()
	probeCtx, cancelProbe := context.WithTimeout(requestCtx, routeProbeTimeout)
	detail, fetchErr := imp.client.GetChat(probeCtx, chatID)
	timedOut := errors.Is(probeCtx.Err(), context.DeadlineExceeded)
	cancelProbe()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	work := cs.RosterWork
	if errors.Is(opts.budgetError(ctx, fetchErr), errBeeperBudgetExpired) && work != nil && work.Verified && (work.Phase == "matching" || work.Phase == "matching_retry") {
		return true, nil
	}
	if errors.Is(fetchErr, desktop.ErrNotFound) {
		if err := imp.markChatGone(ctx, sourceID, chatID, cs); err != nil {
			return failed(err)
		}
		return deferRoom("beeper_chat_gone", store.SyncRunItemStatusSkipped, fetchErr)
	}
	if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, chatID); err != nil {
		return failed(fmt.Errorf("invalidate route before roster repair: %w", err))
	}
	if fetchErr == nil && (detail.ID != chatID || detail.AccountID != opts.AccountID) {
		fetchErr = errors.New("roster chat does not match the requested account and conversation")
	}
	if fetchErr != nil {
		if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(ctx, sourceID, chatID, "membership_fetch_failed"); err != nil {
			return failed(fmt.Errorf("record roster fetch failure: %w", err))
		}
		stop, err := deferRoom("beeper_roster_repair_deferred", store.SyncRunItemStatusSkipped, fetchErr)
		// Spend at most one timeout on optional work.
		return stop || timedOut || opts.budgetExpired(), err
	}

	// Metadata-only failures are recorded separately from missing messages.
	// Reuse the normal roster writer and its exact count. The pending marker
	// keeps the room unresolved until every step below has finished.
	if err := imp.store.SetSourceConversationRosterRepairPendingContext(ctx, sourceID, chatID, true); err != nil {
		return failed(fmt.Errorf("mark roster repair pending: %w", err))
	}
	if cs.RosterWork == nil {
		cs.RosterWork = &rosterWork{MemberFirst: true}
	}
	opts.rosterState = cs.RosterWork
	opts.rosterDetailFetched = true
	conversationID, complete, membership, err := imp.ensureConversation(ctx, syncID, sourceID, detail, opts, &ImportSummary{})
	if conversationID != 0 {
		statsCtx, cancel := opts.conversationStatsContext(ctx)
		statsErr := imp.store.RecomputeConversationStatsForConversationContext(statsCtx, conversationID)
		cancel()
		if statsErr != nil {
			err = fmt.Errorf("recompute conversation stats after roster repair: %w", statsErr)
		} else if complete {
			pendingCtx := ctx
			if opts.stopRequested() {
				var cancelPending context.CancelFunc
				pendingCtx, cancelPending = opts.finalizeContext(ctx)
				defer cancelPending()
			}
			if pendingErr := imp.store.SetConversationRosterRepairPendingContext(pendingCtx, conversationID, false); pendingErr != nil {
				err = fmt.Errorf("clear roster repair pending marker: %w", pendingErr)
			}
		}
	}
	if errors.Is(err, errBeeperBudgetExpired) {
		return true, nil
	}
	if err != nil {
		return failed(fmt.Errorf("repair archived roster: %w", err))
	}
	refreshCtx := ctx
	if opts.stopRequested() {
		// A requested stop still finishes the room's policy refresh.
		var cancelRefresh context.CancelFunc
		refreshCtx, cancelRefresh = opts.finalizeContext(ctx)
		defer cancelRefresh()
	}
	if err := imp.refreshConversationPolicyAndRoster(refreshCtx, sourceID, conversationID, membership, opts, cs.RosterWork, &ImportSummary{}); err != nil {
		return failed(fmt.Errorf("refresh repaired roster policy: %w", err))
	}
	if !complete {
		stop, err := deferRoom("beeper_roster_repair_deferred", store.SyncRunItemStatusSkipped, nil)
		return stop || opts.budgetExpired(), err
	}
	if cs.RosterWork.Phase == "matching_retry" {
		return deferRoom("beeper_roster_repair_failed", store.SyncRunItemStatusError, errors.New("contact matching pending"))
	}
	cs.RosterRetryAfter = ""
	return opts.stopRequested(), nil
}
