package slack

import (
	"encoding/json/v2"
	"fmt"
)

// PendingThread is one thread whose replies a window walk still owes: the
// containing history page was consumed (and the page cursor advanced), but
// the reply fetch was deferred or clipped by the --limit budget.
type PendingThread struct {
	RootTS string `json:"root"`
	// DrainedTo is the newest reply ts fetched so far ("" = not started):
	// the drain resumes with oldest=DrainedTo (exclusive), a self-validating
	// ts bound rather than an opaque page cursor.
	DrainedTo string `json:"drained_to,omitempty"`
	// Forecast is the remaining reply_count estimate, charged against the
	// run budget at recording time and converted to actuals as the drain
	// fetches replies. Pacing and progress only — never a completeness
	// signal (counts can be stale).
	Forecast int `json:"forecast,omitzero"`
	// Floor is the entry's coverage claim: replies are owed strictly after
	// it ("" = from the root, the walks' full-drain claim; tail entries
	// carry their seed). The entry has covered (Floor, DrainedTo] and will
	// cover (Floor, ∞) when drained. Merges are decided against Floor, not
	// DrainedTo: a re-discovered hit above the Floor is already owed
	// (progress stands — rolling DrainedTo back would rewind the drain on
	// every overlapped sweep and never converge), while a hit at or below
	// it is genuinely outside the claim and widens the entry.
	Floor string `json:"floor,omitempty"`
}

// ConvState tracks one conversation's sync progress.
//
// Every fetch of top-level history is a pinned WINDOW WALK — the initial
// backfill walks ("", pin]; every later (incremental) walk covers
// (Cursor, pin]. Cursor is therefore a covered-through bound: top-level
// messages at or before it are persisted and their threads' replies (as of
// each walk) drained. BackfillLatest pins an in-flight walk's upper bound
// (arrivals must not shift the pinned newest-first pagination) and
// BackfillCursor is its resumable page cursor; both clear when the walk
// completes and Cursor advances to the pin. Done means the initial walk
// reached the beginning of history.
type ConvState struct {
	Cursor         string `json:"cursor,omitempty"`
	BackfillCursor string `json:"backfill_cursor,omitempty"`
	BackfillLatest string `json:"backfill_latest,omitempty"`
	Done           bool   `json:"done,omitzero"`
	// LastSkippedAt lets unreadable conversations rotate behind older work
	// across interrupted runs. It is only a scheduling marker, not a claim
	// that any history or replies were archived.
	LastSkippedAt string `json:"last_skipped_at,omitempty"`
	// ThreadsPending marks conversation-level thread debt: any initial
	// walk under --no-threads (unconditionally — a message can become a
	// thread root after the walk), or a non-channel conversation
	// recovering a sweep gap, or an unreachable truncated search interval.
	// The thread catch-up walk pays it and clears the flag when the required
	// coverage is reached; CatchUpCursor/CatchUpLatest checkpoint a
	// partially-walked catch-up (the page cursor to resume from and the pin
	// the walk was started under — page cursors are only valid against the
	// bound they were minted with), so limited runs drain the walk across
	// runs instead of restarting it.
	ThreadsPending bool   `json:"threads_pending,omitzero"`
	CatchUpCursor  string `json:"catch_up_cursor,omitempty"`
	CatchUpLatest  string `json:"catch_up_latest,omitempty"`
	// TruncatedSweepThrough is the exclusive day boundary through which a
	// truncated search interval has been converted into this conversation's
	// canonical catch-up debt. It remains as the durable scope/day marker
	// after payment; ThreadsPending stays set until a completed catch-up walk
	// was pinned at or beyond this boundary.
	TruncatedSweepThrough string `json:"truncated_sweep_through,omitempty"`
	// PendingThreads is the window walks' outstanding thread-drain debt,
	// bounded by one history page's roots: a walk never fetches a new
	// page while any entry is outstanding. Drained head-first; an entry
	// leaves the list only when its thread is fully fetched (or the
	// thread is gone).
	PendingThreads []PendingThread `json:"pending_threads,omitempty"`
	// SweptThrough is this conversation's reply-sweep boundary: the pin of
	// the last search sweep that covered it. The next sweep overlaps the
	// boundary to absorb ordinary search-index lag; periodic canonical
	// audits cover replies that search never indexes. It normally tracks
	// the workspace SweepWatermark; it lags
	// when the conversation missed sweeps (excluded, gone, or filtered
	// while the watermark advanced), which the next sweep repairs with a
	// channel-scoped gap sweep before stamping it forward.
	SweptThrough string `json:"swept_through,omitempty"`
	// AuditedThrough is the pin of the last canonical history/thread walk.
	// Search has no published maximum indexing lag, so one conversation at
	// a time is periodically re-walked as a completeness backstop. The next
	// periodic audit skips threads whose newest reply predates this pin.
	AuditedThrough string `json:"audited_through,omitempty"`
	// AuditPending distinguishes a periodic canonical audit from other
	// ThreadsPending causes so completion can advance AuditedThrough.
	AuditPending bool `json:"audit_pending,omitzero"`
}

// SyncState holds per-conversation cursors plus the reply-sweep watermark
// for one Slack source, persisted as JSON in sync_runs.cursor_after
// (checkpointed mid-run in cursor_before). Resume selection is newest-blob-
// wins — states are never blended field-wise (see loadResumeState). Legacy
// blobs carrying per-root "threads" maps, incremental window cursors
// ("incr_cursor"/"incr_max_ts"), or a "generation" marker load cleanly;
// those fields no longer exist (an upgraded mid-window checkpoint re-walks
// at most one window into idempotent upserts).
type SyncState struct {
	// ScopedSweepAfter resumes channel-scoped search after the last attempted
	// channel so a limited run cannot spend every budget on the same channel.
	ScopedSweepAfter string                `json:"scoped_sweep_after,omitempty"`
	PrincipalID      string                `json:"principal_id,omitempty"`
	Conversations    map[string]*ConvState `json:"conversations"` // key = channel ID
	// HistoryPass remembers visits across interruptions when late replies
	// require walking history. A retry must not start another audit of a
	// channel already visited by this pass.
	HistoryPass *HistoryPass `json:"history_pass,omitempty"`
	// SweepWatermark is the pin of the last completed workspace sweep for
	// the current target set (each conversation's own boundary is its
	// SweptThrough). The trailing margin is re-covered by the next sweep,
	// while canonical audits independently provide eventual completeness.
	// It advances only behind persisted search-discovery work.
	SweepWatermark string `json:"sweep_watermark,omitempty"`
	// SweepOffset records the user tz_offset (seconds) in effect when the
	// watermark was written. Audit trail only: sweep-day arithmetic always
	// uses the IANA zone current at query time (probed live).
	SweepOffset int `json:"sweep_offset,omitzero"`
	// RepairPending marks an in-flight --full repair session. While set,
	// every run — full, plain, or limited — continues the repair through
	// the ordinary resumable walks; it clears when every eligible
	// conversation is Done with all thread debt paid. The --full reset it
	// rides on needs no lineage marker: resume selection is newest-blob-
	// wins (see loadResumeState), so the reset state simply supersedes.
	RepairPending bool `json:"repair_pending,omitzero"`
	// ExcludedChannelIDs maps each configured exclude_channels name to the
	// Slack channel IDs it has matched, so an excluded channel stays excluded
	// after a rename. Entries are kept while the name remains configured.
	ExcludedChannelIDs map[string][]string `json:"excluded_channel_ids,omitempty"`
	// IncludedChannelIDs maps each configured channels name to the Slack
	// channel IDs it has matched, so a selected channel keeps syncing after
	// a rename. Entries are kept while the name remains configured.
	IncludedChannelIDs map[string][]string `json:"included_channel_ids,omitempty"`
}

// HistoryPass is traversal progress, separate from each channel's coverage.
// Changing the requested work starts another traversal without losing cursors.
type HistoryPass struct {
	Skipped     map[string]bool `json:"skipped,omitempty"`
	Limit       int             `json:"limit,omitzero"`
	Visited     map[string]bool `json:"visited"`
	FetchErrors int             `json:"fetch_errors,omitzero"`
	NoThreads   bool            `json:"no_threads,omitzero"`
	Maintenance bool            `json:"maintenance,omitzero"`
}

func NewSyncState() *SyncState {
	return &SyncState{Conversations: map[string]*ConvState{}}
}

// resetForRepair starts a clean repair state while keeping remembered channel
// ID mappings so renamed channels keep their configured selection across
// --full or principal revalidation runs.
func (s *SyncState) resetForRepair() *SyncState {
	next := NewSyncState()
	next.RepairPending = true
	if len(s.ExcludedChannelIDs) > 0 {
		next.ExcludedChannelIDs = make(map[string][]string, len(s.ExcludedChannelIDs))
		for name, ids := range s.ExcludedChannelIDs {
			next.ExcludedChannelIDs[name] = append([]string(nil), ids...)
		}
	}
	if len(s.IncludedChannelIDs) > 0 {
		next.IncludedChannelIDs = make(map[string][]string, len(s.IncludedChannelIDs))
		for name, ids := range s.IncludedChannelIDs {
			next.IncludedChannelIDs[name] = append([]string(nil), ids...)
		}
	}
	return next
}

func LoadSyncState(blob string) (*SyncState, error) {
	s := NewSyncState()
	if blob == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(blob), s); err != nil {
		return nil, err
	}
	if s.Conversations == nil {
		s.Conversations = map[string]*ConvState{}
	}
	if s.HistoryPass != nil && s.HistoryPass.Visited == nil {
		s.HistoryPass.Visited = map[string]bool{}
	}
	for channelID, cs := range s.Conversations {
		if cs == nil {
			return nil, fmt.Errorf("slack sync state conversation %q is null", channelID)
		}
	}
	// Legacy drain entries predate the Floor field. An in-flight entry
	// with progress but no floor is normalized to Floor = DrainedTo — the
	// safe misread in both directions: a legacy TAIL read as full coverage
	// would silently skip replies below its seed, while a legacy FULL walk
	// entry read as a tail merely widens down and re-fetches an idempotent
	// stretch if a hit surfaces beneath its progress.
	for _, cs := range s.Conversations {
		for i := range cs.PendingThreads {
			if cs.PendingThreads[i].Floor == "" && cs.PendingThreads[i].DrainedTo != "" {
				cs.PendingThreads[i].Floor = cs.PendingThreads[i].DrainedTo
			}
		}
	}
	return s, nil
}

func (s *SyncState) Marshal() (string, error) {
	b, err := json.Marshal(s, json.Deterministic(true))
	return string(b), err
}

// RecordPendingThread commits a thread to the drain debt as FULL coverage:
// every reply from the root onward (Floor = ""). An existing entry with the
// same claim keeps its progress — that progress is contiguous from the root
// (a page refetched after a failure re-discovers its roots harmlessly). An
// existing TAIL entry cannot satisfy the claim: its parked DrainedTo proves
// nothing below its own seed, and keeping it would silently skip every
// reply under that seed while the caller (a walk or catch-up) certifies
// the thread covered. Such an entry WIDENS: progress resets to the root
// and the fresh forecast is taken. The reset re-fetches the tail's stretch
// into idempotent upserts, at most once — the widened entry answers every
// later record as full coverage.
func (cs *ConvState) RecordPendingThread(rootTS string, forecast int) {
	for i := range cs.PendingThreads {
		if cs.PendingThreads[i].RootTS == rootTS {
			if cs.PendingThreads[i].Floor != "" {
				cs.PendingThreads[i].Floor = ""
				cs.PendingThreads[i].DrainedTo = ""
				cs.PendingThreads[i].Forecast = forecast
			}
			return
		}
	}
	cs.PendingThreads = append(cs.PendingThreads, PendingThread{RootTS: rootTS, Forecast: forecast})
}

// RecordPendingThreadTail records a thread whose replies are owed from
// drainedTo (exclusive) onward — the reply sweep's shape: anchorTS is any
// in-thread ts (conversations.replies resolves it) and drainedTo sits just
// before the earliest discovered hit. The merge with an existing entry is
// decided against the entry's coverage Floor, NOT its progress:
//   - seed at/above the Floor: the hit is already inside the entry's claim
//     (fetched, or ahead of the resume point) — the entry stands. Sweep
//     floors overlap, so live runs re-discover the SAME hits every pass;
//     re-seeding progress from them would rewind the drain each run and a
//     long tail would never converge.
//   - seed below the Floor: a late-indexed reply surfaced beneath the
//     claim; the day's certification is already advancing past it, so this
//     merge is its last chance — the entry widens down (Floor and resume
//     point drop to the seed). The re-fetch of the already-drained stretch
//     above is an idempotent upsert.
func (cs *ConvState) RecordPendingThreadTail(anchorTS, drainedTo string) {
	for i := range cs.PendingThreads {
		if cs.PendingThreads[i].RootTS == anchorTS {
			if cs.PendingThreads[i].Floor != "" && tsLess(drainedTo, cs.PendingThreads[i].Floor) {
				cs.PendingThreads[i].Floor = drainedTo
				cs.PendingThreads[i].DrainedTo = drainedTo
			}
			return
		}
	}
	cs.PendingThreads = append(cs.PendingThreads, PendingThread{RootTS: anchorTS, DrainedTo: drainedTo, Floor: drainedTo})
}

// auditSettledAt is when this conversation last had its turn at a canonical
// audit: the last walk's pin, or a later attempt that found the conversation
// unreadable. Scheduling waits from it. Thread coverage is AuditedThrough
// alone, because an unreadable attempt fetched nothing.
func (cs *ConvState) auditSettledAt() string {
	if tsLess(cs.AuditedThrough, cs.LastSkippedAt) {
		return cs.LastSkippedAt
	}
	return cs.AuditedThrough
}

// PendingForecast sums the remaining reply forecasts of the outstanding
// drain debt: the budget charge for work committed but not yet performed.
func (cs *ConvState) PendingForecast() int {
	n := 0
	for i := range cs.PendingThreads {
		n += cs.PendingThreads[i].Forecast
	}
	return n
}

// EnsureConv returns the (created-if-missing) state for channelID.
func (s *SyncState) EnsureConv(channelID string) *ConvState {
	cs, ok := s.Conversations[channelID]
	if !ok {
		cs = &ConvState{}
		s.Conversations[channelID] = cs
	}
	return cs
}

func (cs *ConvState) recordTruncatedSweep(boundary string) {
	if cs.TruncatedSweepThrough == "" || tsLess(cs.TruncatedSweepThrough, boundary) {
		cs.TruncatedSweepThrough = boundary
	}
}

// RepairComplete reports whether an in-flight repair session has finished:
// every ELIGIBLE conversation's initial walk is done and all its thread
// debt is paid. Completion is a question about the currently eligible set
// (the conversations this run enumerated), not the historical one: state is
// deliberately retained for departed/excluded conversations (it powers gap
// recovery and re-entry resume), and a conversation the repair can no
// longer reach must not wedge the session open forever — its generation-
// reset Done flag already guarantees a fresh walk if it ever re-enters.
func (s *SyncState) RepairComplete(eligible map[string]bool) bool {
	for cid := range eligible {
		cs, ok := s.Conversations[cid]
		if !ok || !cs.Done || cs.ThreadsPending || len(cs.PendingThreads) > 0 {
			return false
		}
	}
	return true
}
