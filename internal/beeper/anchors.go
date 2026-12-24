package beeper

// The reinstall guard. Beeper message IDs are plain per-installation rowids:
// a reinstall or re-index keeps the (network-derived) chat IDs but re-assigns
// every message ID, which would silently corrupt cursor-based dedup. Anchor
// probes — recent messages remembered with their timestamps across several
// distinct chats — fingerprint the installation and are verified before any
// stored cursor is trusted.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

var ErrAccountNotConnected = errors.New("is not connected in Beeper; reconnect it there and sync will resume")

// ErrNeedsReanchor marks evidence that Beeper reassigned its local message IDs.
// Syncs stop for that source until the operator previews and applies a safe
// re-anchor or restores the original Beeper installation.
var ErrNeedsReanchor = errors.New("beeper message IDs appear re-assigned")

// ReanchorPausedError reports that a Beeper source is already marked as
// needing re-anchor and sync paused without starting new failing work.
type ReanchorPausedError struct {
	AccountID string
	Reason    string
	Err       error
}

func (e *ReanchorPausedError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("beeper account %s is paused (re-anchor required): %v", e.AccountID, e.Err)
	}
	return fmt.Sprintf("beeper account %s is paused (re-anchor required: %s); %s",
		e.AccountID, ErrNeedsReanchor, reanchorGuidance(e.AccountID))
}

func (e *ReanchorPausedError) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	return ErrNeedsReanchor
}

func reanchorGuidance(accountID string) string {
	if accountID != "" {
		return fmt.Sprintf("run 'msgvault sync-beeper reanchor --account %s' to preview candidate anchors without deleting archived history", accountID)
	}
	return "run 'msgvault sync-beeper reanchor --account <id>' to preview candidate anchors without deleting archived history"
}

// maxAnchors is how many distinct chats fingerprint the installation.
// Multiple probes keep ordinary churn (the user deleting one anchored chat)
// distinguishable from a reinstall, which invalidates all of them.
const maxAnchors = 3

// archivedSampleTolerance allows for timestamp precision differences between
// the API and the archive's stored sent_at (driver/backend rounding). A
// re-assigned message ID would land at an unrelated timestamp.
const archivedSampleTolerance = 2 * time.Second

// verifyAnchors re-fetches the anchor probe messages. A changed timestamp on
// any probe means the installation re-assigned message IDs: fail fast,
// because continuing would silently duplicate the whole archive. Missing
// probes are ordinary churn (deleted messages or chats) as long as one probe
// survives; when none does — or none was armed — recently archived messages
// arbitrate before any stored cursor is trusted.
func (imp *Importer) verifyAnchors(ctx context.Context, syncID, sourceID int64, accountID string, state *SyncState, accountErr *error) error {
	hadAnchors := len(state.Anchors) > 0
	kept := make([]AnchorProbe, 0, len(state.Anchors))
	for _, a := range state.Anchors {
		m, err := imp.client.GetMessage(ctx, a.ChatID, a.MessageID)
		switch {
		case err == nil:
			if !m.Timestamp.Equal(a.Timestamp) {
				return fmt.Errorf("%w (Beeper Desktop reinstall or re-index?): anchor message %s changed timestamp; %s",
					ErrNeedsReanchor, a.MessageID, reanchorGuidance(accountID))
			}
			kept = append(kept, a)
		case errors.Is(err, ErrNotFound):
			imp.recordItem(syncID, a.MessageID, "anchor", store.SyncRunItemStatusSkipped, "beeper_anchor_lost", err)
		default:
			// Transient probe failure: neither evidence of a reinstall nor of
			// ordinary churn — retry next run instead of alarming the user.
			return fmt.Errorf("verify beeper sync anchor: %w", err)
		}
	}
	state.Anchors = kept
	if len(kept) == 0 {
		_, err := imp.verifyArchivedSample(ctx, sourceID, accountID, state, hadAnchors, accountErr)
		return err
	}
	return nil
}

// verifyAnchorsReadOnly probes the source's saved anchors (falling back to the
// archived sample) without recording sync_run_items or mutating state. Used on
// repeat manual syncs of an already-paused source so a restored installation
// can resume cleanly while a still-reassigned installation pauses without
// creating another failed sync_runs row.
func (imp *Importer) verifyAnchorsReadOnly(ctx context.Context, sourceID int64, accountID string, state *SyncState) (bool, error) {
	hadAnchors := len(state.Anchors) > 0
	survived := 0
	for _, a := range state.Anchors {
		m, err := imp.client.GetMessage(ctx, a.ChatID, a.MessageID)
		switch {
		case err == nil:
			if !m.Timestamp.Equal(a.Timestamp) {
				return false, fmt.Errorf("%w (Beeper Desktop reinstall or re-index?): anchor message %s changed timestamp; %s",
					ErrNeedsReanchor, a.MessageID, reanchorGuidance(accountID))
			}
			survived++
		case errors.Is(err, ErrNotFound):
			continue
		default:
			return false, fmt.Errorf("verify beeper sync anchor: %w", err)
		}
	}
	if survived == 0 {
		return imp.verifyArchivedSample(ctx, sourceID, accountID, state, hadAnchors, nil)
	}
	return true, nil
}

func hasSavedSyncPositions(state *SyncState) bool {
	if state == nil {
		return false
	}
	for _, cs := range state.Chats {
		if cs != nil && (cs.Newest != "" || cs.Oldest != "" || cs.TailProbeCursor != "") {
			return true
		}
	}
	return false
}

// verifyArchivedSample checks whether recently archived messages still
// resolve to the same content at the source. It is the tie-breaker when no
// anchor probe survives (and the fallback when none was armed): a match means
// the losses were ordinary churn; different content or nothing resolving
// means the installation was rebuilt and stored cursors must not be trusted.
// With no history, check that the account is still connected.
func (imp *Importer) verifyArchivedSample(ctx context.Context, sourceID int64, accountID string, state *SyncState, hadAnchors bool, lookupErr *error) (bool, error) {
	refs, err := imp.store.ListRecentMessagesForSource(ctx, sourceID, 5)
	if err != nil {
		return false, err
	}
	if len(refs) == 0 && hasSavedSyncPositions(state) {
		needVerify := hadAnchors
		if !needVerify {
			hasRetired, rerr := imp.store.HasAnyInvalidatedBeeperMessages(ctx, sourceID)
			if rerr != nil {
				return false, rerr
			}
			needVerify = hasRetired
		}
		if needVerify {
			return false, fmt.Errorf("%w (Beeper Desktop reinstall or re-index?): no anchor or active archived message could verify saved sync cursors; %s",
				ErrNeedsReanchor, reanchorGuidance(accountID))
		}
	}
	for _, ref := range refs {
		m, err := imp.client.GetMessage(ctx, ref.ChatID, ref.SourceMessageID)
		switch {
		case err == nil:
			diff := m.Timestamp.Sub(ref.SentAt)
			if diff < 0 {
				diff = -diff
			}
			if diff <= archivedSampleTolerance {
				return true, nil // the archive still matches the source
			}
			return false, fmt.Errorf("%w (Beeper Desktop reinstall or re-index?): archived message %s resolves to different content; %s",
				ErrNeedsReanchor, ref.SourceMessageID, reanchorGuidance(accountID))
		case errors.Is(err, ErrNotFound):
			continue
		default:
			return false, fmt.Errorf("verify beeper sync anchor: %w", err)
		}
	}
	// Normal imports already looked up the account for route verification.
	if lookupErr == nil {
		_, err := imp.client.GetAccount(ctx, accountID)
		lookupErr = &err
	}
	if errors.Is(*lookupErr, ErrNotFound) {
		page, err := imp.client.SearchChats(ctx, SearchChatsParams{AccountID: accountID})
		if err != nil {
			return false, err
		}
		if len(page.Items) == 0 {
			src, err := imp.store.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, accountID)
			if err != nil {
				return false, err
			}
			return false, fmt.Errorf("%s %w", cmp.Or(strings.TrimPrefix(src.DisplayName.String, "Beeper "), accountID), ErrAccountNotConnected)
		}
	} else if len(refs) > 0 && *lookupErr != nil {
		return false, fmt.Errorf("verify beeper account: %w", *lookupErr)
	}
	if len(refs) == 0 {
		return false, nil
	}
	return false, fmt.Errorf("%w (Beeper Desktop reinstall or re-index?): no anchor and none of the %d most recently archived messages resolve at the source; %s",
		ErrNeedsReanchor, len(refs), reanchorGuidance(accountID))
}

// rearmAnchors tops the anchor set back up to maxAnchors, probing the heads
// of the most recently active chats first and falling back to chats known
// from prior runs when this run enumerated none (quiet account) — the guard
// must not stay weakened just because nothing happened lately. Best-effort; a
// failure leaves the remaining slots for the next run to fill.
func (imp *Importer) rearmAnchors(ctx context.Context, accountID string, chats []chatVisit, state *SyncState) {
	if len(state.Anchors) >= maxAnchors {
		return
	}
	anchored := make(map[string]bool, len(state.Anchors))
	for _, a := range state.Anchors {
		anchored[a.ChatID] = true
	}
	mergedChats := make(map[string]bool, len(chats))
	for i := range chats {
		if isMergeContainer(&chats[i].Chat) {
			mergedChats[chats[i].ID] = true
		}
	}
	const maxProbes = 8
	candidates := make([]string, 0, maxProbes)
	for i := range chats {
		if len(candidates) >= maxProbes {
			break
		}
		if !anchored[chats[i].ID] {
			candidates = append(candidates, chats[i].ID)
		}
	}
	for chatID := range state.Chats {
		if len(candidates) >= maxProbes {
			break
		}
		if !anchored[chatID] {
			candidates = append(candidates, chatID)
		}
	}
	for _, chatID := range candidates {
		if len(state.Anchors) >= maxAnchors {
			return
		}
		page, err := imp.client.ListMessagesPage(ctx, chatID, "", "")
		if err != nil {
			return
		}
		isMerged := mergedChats[chatID]
		if !isMerged && state.Chats[chatID] != nil {
			isMerged = state.Chats[chatID].Merged
		}
		armAnchorFromPage(state, chatID, isMerged, accountID, page.Items)
	}
}

// armAnchorFromPage adds an anchor probe from a page of messages when the
// anchor set is below target and the chat is not already anchored.
func armAnchorFromPage(state *SyncState, chatID string, merged bool, accountID string, items []Message) {
	if len(state.Anchors) >= maxAnchors {
		return
	}
	for _, a := range state.Anchors {
		if a.ChatID == chatID {
			return
		}
	}
	if a := anchorFrom(chatID, merged, accountID, items); a != nil {
		state.Anchors = append(state.Anchors, *a)
	}
}

// anchorFrom picks a stable anchor message from a page: a regular content
// message belonging to accountID (not a reaction, tombstone, hidden event, or
// another member account's message in a merge container), preferring the newest.
func anchorFrom(chatID string, merged bool, accountID string, items []Message) *AnchorProbe {
	var best *Message
	for i := range items {
		m := &items[i]
		if !messageBelongsToAccount(merged, accountID, m) || !persistsMessageRow(m) {
			continue
		}
		if best == nil || m.Timestamp.After(best.Timestamp) {
			best = m
		}
	}
	if best == nil {
		return nil
	}
	return &AnchorProbe{ChatID: chatID, MessageID: best.ID, Timestamp: best.Timestamp}
}

// ClearVerifiedReanchor resumes scheduled sync only after a positive ID match.
func (imp *Importer) ClearVerifiedReanchor(ctx context.Context, sourceID int64, accountID string) error {
	state, err := imp.loadResumeState(ctx, sourceID, false)
	if err != nil {
		return err
	}
	matched, err := imp.verifyAnchorsReadOnly(context.WithValue(ctx, yieldRetriesKey{}, true), sourceID, accountID, state)
	if err != nil {
		return err
	}
	if !matched {
		return ErrNeedsReanchor
	}
	return imp.store.DeleteArchiveMarker(ctx, store.BeeperReanchorMarkerKey(sourceID))
}
