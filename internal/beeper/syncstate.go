package beeper

import (
	"encoding/json/v2"
	"time"
)

// ChatState tracks one chat's sync progress.
//
// Newest is the cursor to resume incremental fetches from (direction=after).
// Oldest is the backfill resume point (direction=before); it advances as the
// backfill walks toward the beginning of history. Done means the backfill
// reached the beginning of the chat's locally-available history.
type ChatState struct {
	RosterWork *rosterWork `json:"roster_work,omitempty"`
	// Visited records completed work in the current discovery cycle. A
	// budget-limited run resumes at unvisited chats before starting a new cycle.
	Visited bool   `json:"visited,omitzero"`
	Newest  string `json:"newest,omitempty"`
	Oldest  string `json:"oldest,omitempty"`
	// TailProbeCursor resumes a budget-limited history probe at the page
	// boundary it reached, rather than spending every run re-reading the same
	// oldest pages.
	TailProbeCursor string `json:"tail_probe_cursor,omitempty"`
	Done            bool   `json:"done,omitzero"`
	// NewerPending records that the last visit stopped, usually at a run's
	// message limit, before it reached the chat's newest message, or resumed a
	// walk below messages that may have arrived since. The next run
	// visits the chat even when it is Done and too quiet to be listed. Clearing
	// Done instead would walk history again, including history a re-anchor chose
	// to skip.
	NewerPending bool `json:"newer_pending,omitzero"`
	// PendingReplies holds [child, parent] source-message-ID pairs whose
	// parents were not yet archived when the walk stopped (backfill walks
	// newest→oldest) or whose link write failed; they are retried on a later sync.
	PendingReplies [][2]string `json:"pending_replies,omitempty"`
	// TailProbed is the tail-scan cycle (SyncState.TailScanStarted) that last
	// visited this chat, so a budget-limited scan resumes instead of
	// re-probing the same chats every run.
	TailProbed string `json:"tail_probed,omitempty"`
	// Gone records that Beeper reported this chat missing. Unfiltered scans
	// skip it until a chat listing returns it again.
	Gone bool `json:"gone,omitzero"`
	// Merged records that this chat was last seen as a Beeper merge container,
	// so quiet-run anchor probes (which do not re-list the chat) still filter
	// messages by accountID.
	Merged bool `json:"merged,omitzero"`
	// RosterRetryAfter backs off optional metadata repair after a failed read.
	// It never certifies message-history coverage or changes message cursors.
	RosterRetryAfter string `json:"roster_retry_after,omitempty"`
	// Unfinished maps message IDs to their timestamps for messages whose
	// archived JSON is current but one of whose other writes failed. The
	// reconcile pass rewrites them instead of skipping them as unchanged, and
	// drops entries once they fall outside its window.
	Unfinished map[string]time.Time `json:"unfinished,omitempty"`
	// ReconcileAfter prevents reconcileChat from walking behind a re-anchor
	// boundary before the 24-hour reconcile window naturally passes it.
	ReconcileAfter string `json:"reconcile_after,omitempty"`
	// ReanchorBackfill records that the operator explicitly chose --anchor
	// <chatID>=backfill during re-anchor recovery so uncertain retired matches
	// import separately instead of being skipped while backfill runs.
	ReanchorBackfill bool `json:"reanchor_backfill,omitzero"`
	// OldestUncertain marks that Oldest came from a bounded re-anchor window
	// rather than walking to the true oldest archived message. While set,
	// probeChatTail advances Oldest across pages of already-archived messages
	// until it reaches unarchived history or exhausts history.
	OldestUncertain bool `json:"oldest_uncertain,omitzero"`
	// UnverifiedBackfillCursor resumes a history walk that must not save
	// Oldest: one that has so far seen only non-persisted events before any
	// anchor probe could be armed, or a keep-history walk, which stays Done and
	// ends at ReconcileAfter. Excluded from hasSavedSyncPositions so bounded
	// runs advance through event-only pages without tripping
	// verifyArchivedSample; cleared once Oldest takes over or the walk finishes.
	UnverifiedBackfillCursor string `json:"unverified_backfill_cursor,omitempty"`
}

// walkUnfinished reports whether a history walk still has pages to read. A
// keep-history walk leaves Done set, so its saved cursor is the only sign.
func (cs *ChatState) walkUnfinished() bool {
	return !cs.Done || cs.UnverifiedBackfillCursor != ""
}

// hasPendingMessages reports whether the next run must visit the chat to fetch
// messages the last one left behind, however quiet the chat is.
func (cs *ChatState) hasPendingMessages() bool {
	return cs.walkUnfinished() || cs.NewerPending
}

// keepsHistory reports whether the chat was re-anchored with keep-history, so
// normal syncs skip unarchived messages older than ReconcileAfter. It never
// saves Oldest; chats re-anchored at a matched message do.
func (cs *ChatState) keepsHistory() bool {
	return cs.Done && cs.Oldest == "" && cs.ReconcileAfter != "" && !cs.ReanchorBackfill
}

// takeOverPending moves the messages that member still has to fetch to cs, the
// merge container it joined. They can lie anywhere between the container's
// cursors, so the container walks its history again.
func (cs *ChatState) takeOverPending(member *ChatState) {
	if cs.keepsHistory() {
		// Clearing Done would drop the container's own boundary.
		cs.UnverifiedBackfillCursor = cs.Newest
	} else {
		cs.Done = false
		cs.Oldest = ""
		cs.UnverifiedBackfillCursor = ""
	}
	member.Done = true
	member.NewerPending = false
	member.UnverifiedBackfillCursor = ""
}

func (cs *ChatState) markUnfinished(messageID string, timestamp time.Time) {
	if cs.Unfinished == nil {
		cs.Unfinished = map[string]time.Time{}
	}
	cs.Unfinished[messageID] = timestamp
}

// pruneUnfinished forgets unfinished messages older than cutoff, which no
// reconcile pass revisits.
func (cs *ChatState) pruneUnfinished(cutoff time.Time) {
	for id, ts := range cs.Unfinished {
		if ts.Before(cutoff) {
			delete(cs.Unfinished, id)
		}
	}
	if len(cs.Unfinished) == 0 {
		cs.Unfinished = nil
	}
}

// AnchorProbe fingerprints the Beeper installation's message-ID space.
// Message IDs are only unique per installation; a reinstall or re-index could
// re-assign them, which would silently corrupt incremental dedup. Each run
// re-fetches the anchor message and aborts on mismatch instead.
type AnchorProbe struct {
	ChatID    string    `json:"chat_id"`
	MessageID string    `json:"message_id"`
	Timestamp time.Time `json:"timestamp"`
}

// SyncState holds per-chat incremental cursors for one Beeper account source,
// persisted as JSON in sync_runs.cursor_after (and checkpointed mid-run in
// cursor_before).
type SyncState struct {
	Chats map[string]*ChatState `json:"chats"` // key = chat ID (Matrix room ID)
	// Anchors fingerprint the installation across several distinct chats (see
	// AnchorProbe): ordinary churn can delete any one anchor's chat, so a
	// reinstall is only concluded when no anchor survives.
	Anchors []AnchorProbe `json:"anchors,omitempty"`
	// ListWatermark is the max chat lastActivity observed (RFC3339); the next
	// incremental run enumerates only chats active after it.
	ListWatermark string `json:"list_watermark,omitempty"`
	// CycleWatermark freezes the discovery boundary while Visited chats wait
	// for the remaining chats in a budget-limited cycle.
	CycleWatermark string `json:"cycle_watermark,omitempty"`
	// LastTailScan is when this source last re-probed completed chats for
	// history Beeper backfilled after they were marked done (RFC3339). See
	// tailScanInterval.
	LastTailScan string `json:"last_tail_scan,omitempty"`
	// TailScanStarted identifies the tail scan in progress (RFC3339 start).
	// It is cleared when a run finishes the scan.
	TailScanStarted string `json:"tail_scan_started,omitempty"`
}

func NewSyncState() *SyncState {
	return &SyncState{Chats: map[string]*ChatState{}}
}

func LoadSyncState(blob string) (*SyncState, error) {
	s := NewSyncState()
	if blob == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(blob), s); err != nil {
		return nil, err
	}
	if s.Chats == nil {
		s.Chats = map[string]*ChatState{}
	}
	return s, nil
}

func (s *SyncState) Marshal() (string, error) {
	b, err := json.Marshal(s, json.Deterministic(true))
	return string(b), err
}

// EnsureChat returns the (created-if-missing) state for chatID.
func (s *SyncState) EnsureChat(chatID string) *ChatState {
	cs, ok := s.Chats[chatID]
	if !ok {
		cs = &ChatState{}
		s.Chats[chatID] = cs
	}
	return cs
}

// Merge incorporates cursors from other into s. Cursors are opaque API tokens
// that cannot be compared by value; like the Teams deltaLink merge, we prefer
// other's non-empty values wholesale on the assumption that other represents a
// more recent (checkpoint) run whose cursors are at least as advanced. Tail
// scan cursors, pending replies, and unfinished messages are authoritative in
// a checkpoint because an empty value clears completed work. Checkpoint Done values are authoritative so a reopened
// chat can clear a previous completion. The later ListWatermark wins
// (RFC3339 is order-comparable).
func (s *SyncState) Merge(other *SyncState) {
	if other == nil {
		return
	}
	for chatID, ocs := range other.Chats {
		if ocs == nil {
			continue
		}
		cs := s.EnsureChat(chatID)
		if ocs.Newest != "" {
			cs.Newest = ocs.Newest
		}
		if ocs.Oldest != "" || (ocs.Merged && !ocs.Done) {
			cs.Oldest = ocs.Oldest
		}
		cs.Visited = ocs.Visited
		cs.TailProbeCursor = ocs.TailProbeCursor
		cs.PendingReplies = ocs.PendingReplies
		cs.Done = ocs.Done
		cs.NewerPending = ocs.NewerPending
		cs.Gone = ocs.Gone
		cs.Merged = ocs.Merged
		cs.RosterRetryAfter = ocs.RosterRetryAfter
		cs.RosterWork = ocs.RosterWork
		cs.Unfinished = ocs.Unfinished
		cs.ReconcileAfter = ocs.ReconcileAfter
		cs.ReanchorBackfill = ocs.ReanchorBackfill
		cs.OldestUncertain = ocs.OldestUncertain
		cs.UnverifiedBackfillCursor = ocs.UnverifiedBackfillCursor
		if ocs.TailProbed > cs.TailProbed {
			cs.TailProbed = ocs.TailProbed
		}
	}
	if len(s.Anchors) == 0 {
		s.Anchors = other.Anchors
	}
	if other.ListWatermark > s.ListWatermark {
		s.ListWatermark = other.ListWatermark
	}
	if other.LastTailScan > s.LastTailScan {
		s.LastTailScan = other.LastTailScan
	}
	s.CycleWatermark = other.CycleWatermark
	s.TailScanStarted = other.TailScanStarted
}
