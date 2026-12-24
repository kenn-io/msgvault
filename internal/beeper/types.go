package beeper

import (
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/beeper/wire"
)

// ---- Importer options/summary ----

// ImportOptions configures one Import run for a single Beeper account
// (= one msgvault source).
type ImportOptions struct {
	// Route proof is obtained from the exact account endpoint during this run.
	// Neither a display label nor a user/account identifier can replace it.
	routeAccount              *wire.Account
	rosterState               *rosterWork
	rosterDetailFetched       bool
	skipRoster                bool
	hasInvalidatedMessages    bool
	hasAnyInvalidatedMessages bool
	// AccountID is the Beeper account to sync (e.g. "whatsapp", "signal").
	// It doubles as the msgvault source identifier.
	AccountID string
	// Limit caps the number of messages processed per chat (0 = no limit).
	// A limited backfill leaves the chat resumable, not complete.
	Limit int
	// Full ignores the prior sync cursor and any interrupted checkpoint so
	// every chat is re-walked and every message re-persisted (repair path).
	Full bool
	// AttachmentsDir is the content-addressed attachment store root. Empty
	// disables media download (as does NoMedia).
	AttachmentsDir string
	// NoMedia skips attachment downloads and writes pending markers for a later
	// backfill or full run.
	NoMedia bool
	// MaxMediaBytes caps individual attachment downloads (0 = 100 MiB).
	// Over-cap attachments leave a typed size-cap exclusion marker.
	MaxMediaBytes int64
	// MediaPolicy is the effective provider/account collection policy.
	MediaPolicy attachmentpolicy.Policy
	// MediaConversation is populated per chat or from archived metadata.
	MediaConversation attachmentpolicy.Conversation
	// Progress, if non-nil, is called after each chat with a human-readable
	// status line. Safe to leave nil (silent mode).
	Progress func(msg string) `json:"-"`
	// ShouldStop, if non-nil, is polled during chat enumeration, between roster
	// member updates, and at message page boundaries in backfill, incremental,
	// reconciliation, and tail-probe walks. The run stops there, checkpoints
	// its cursors, keeps unvisited chats discoverable, and completes normally so
	// the next run resumes. Scheduled runs use it for their time budget and to
	// yield to queued work.
	ShouldStop func() bool `json:"-"`
	// StopAt bounds each provider request for scheduled imports. The parent
	// import context remains live so a spent budget completes as resumable work.
	StopAt time.Time `json:"-"`
	// Scheduled keeps a source's re-anchor marker in place after verification;
	// only a successful manual verification may clear that operator-visible
	// marker.
	Scheduled bool `json:"-"`
}

func (o ImportOptions) stopRequested() bool {
	return (!o.StopAt.IsZero() && !time.Now().Before(o.StopAt)) || (o.ShouldStop != nil && o.ShouldStop())
}

type ImportSummary struct {
	Duration time.Duration
	// Stopped reports that ShouldStop ended the run before every chat was
	// visited; the remaining work resumes on the next run.
	Stopped bool
	// ReanchorRequired reports that the source is paused awaiting explicit
	// re-anchor recovery and no sync work was retried.
	ReanchorRequired  bool
	SourceID          int64
	ChatsProcessed    int64
	MessagesProcessed int64
	// MessagesAdded counts messages archived for the first time this run.
	MessagesAdded int64
	// MessagesUpdated counts already-archived messages rewritten this run:
	// changes the reconcile pass found, reaction refreshes, and --full re-walks.
	MessagesUpdated int64
	// MessagesUnchanged counts messages the reconcile pass skipped because they
	// match their archived copy.
	MessagesUnchanged  int64
	ReactionsRefreshed int64
	// ChatsReopened counts completed chats whose backfill was resumed because
	// Beeper had since added older history behind them (see tailScanInterval).
	ChatsReopened int64
	// BodiesRepaired and AttachmentsRetagged report the one-time re-derivation
	// of rows written by an older build, run before this sync (see
	// rederive.RunIfStale). Both are zero once an archive has caught up.
	BodiesRepaired      int64
	AttachmentsRetagged int64
	// ObservationsRecorded counts participant contact observations created
	// this run. A re-observed address creates no row, so a steady-state
	// incremental sync reports zero.
	ObservationsRecorded int64
	// IdentityAutoResolved counts links a repeated stable provider/Beeper ID
	// resolved automatically this run. IdentityCandidates counts suggestions
	// left for review, and IdentityConflicts counts collisions recorded as
	// conflicts. A suggestion or conflict never changes an identity cluster.
	IdentityAutoResolved int64
	IdentityCandidates   int64
	IdentityConflicts    int64
	// IdentityReplayErrors counts accepted identity matches that could not be
	// re-applied because the participant-link store was unavailable. Contested
	// pairs are recorded as conflicts by the store and are not counted here.
	IdentityReplayErrors int64
	// RosterRepairErrors counts quiet-room membership repairs that failed with
	// a store error. They appear in the run's error count but, unlike Errors,
	// do not withhold source freshness, because message sync already finished.
	RosterRepairErrors int64
	// AttachmentsDownloaded counts media stored this run;
	// AttachmentsPending counts failed/deferred downloads that left a
	// retry marker (see backfill-beeper-media).
	AttachmentsDownloaded int64
	AttachmentsPending    int64
	AttachmentsSkipped    int64
	// AttachmentsUnavailable counts newly terminal media: definitive source
	// loss, or a not-found response that repeated on a separate, later run
	// for a message at least 30 days old.
	AttachmentsUnavailable int64
	// AttachmentsOverCap is the size-specific subset of AttachmentsSkipped.
	// AttachmentsOverCapBytes saturates while summing declared sizes or the
	// minimum observed streamed size. AttachmentsOverCapUnknownSize is nonzero
	// whenever that total is a lower bound rather than an exact value.
	AttachmentsOverCap            int64
	AttachmentsOverCapBytes       int64
	AttachmentsOverCapUnknownSize int64
	// FetchErrors counts Beeper API fetch failures (a subset of Errors). Any
	// fetch failure keeps the discovery watermark from advancing so the
	// affected chats are re-visited next run.
	FetchErrors            int64
	Errors                 int64
	mediaErrorsWithMarkers int64
	FailedChats            map[string]*ChatFailure
	// SkippedRetiredMatches lists live messages skipped during post-reanchor
	// retired-row reconnection because they matched retired archived row(s)
	// ambiguously or with changed/incomplete metadata.
	SkippedRetiredMatches []SkippedRetiredMatch
}

// SkippedRetiredMatch records one live message skipped during post-reanchor
// retired-row reconnection so CLI callers can warn the operator without
// failing the sync run.
type SkippedRetiredMatch struct {
	ChatID             string
	LiveMessageID      string
	ArchivedMessageIDs []int64
}

// ChatFailure counts a chat's fetch and attachment errors during one run.
type ChatFailure struct {
	FetchErrors, MediaErrors int64
	LastError                string
}

func (sum *ImportSummary) failChat(chatID string, media bool, err error) {
	if sum.FailedChats == nil {
		sum.FailedChats = make(map[string]*ChatFailure)
	}
	cf := sum.FailedChats[chatID]
	if cf == nil {
		cf = &ChatFailure{}
		sum.FailedChats[chatID] = cf
	}
	if media {
		cf.MediaErrors++
	} else {
		cf.FetchErrors++
	}
	cf.LastError = err.Error()
}
