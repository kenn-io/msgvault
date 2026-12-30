package loops

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"iter"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

// Options selects which loops List returns. A zero Limit means the default.
type Options struct {
	PersonID int64
	Limit    int
	// CommitmentWindow is how long a promise lists after it was made or due.
	CommitmentWindow time.Duration
	// After continues the reply loops. Promises come with the first page only.
	After *Position
	Cache *Cache
}

// Position identifies the last loop returned, including ties in wait time.
type Position struct {
	OwedSince time.Time
	AnchorID  int64
}

func position(l Loop) Position { return Position{l.OwedSince, l.Anchor.ID} }

func (p Position) compare(other Position) int {
	return cmp.Or(p.OwedSince.Compare(other.OwedSince), cmp.Compare(p.AnchorID, other.AnchorID))
}

// Result holds open reply loops, oldest first, and open promises. Truncated and
// CommitmentsTruncated are set when more than Limit of each are open.
// SkippedUnparseable counts the stored originals the list could not read,
// which may hide a reply that settled a loop.
// CoverageIncomplete is set when List stopped after MaxListEvidenceComputations
// uncached messages; the loops come from the conversations read in full.
type Result struct {
	Loops                []Loop
	Truncated            bool
	Commitments          []Commitment
	CommitmentsTruncated bool
	SkippedUnparseable   int
	CoverageIncomplete   bool
	Unchecked            bool // Some email lacked evidence when the list started.
}

// MaxListEvidenceComputations bounds uncached message classifications per request.
const MaxListEvidenceComputations = 1000

// listEvidenceBudget lets tests exercise continuation across requests.
var listEvidenceBudget = MaxListEvidenceComputations

// OverrideListEvidenceBudgetForTest overrides the per-request uncached evidence
// classification budget for cross-package tests and returns a cleanup function
// that restores it.
func OverrideListEvidenceBudgetForTest(budget int) func() {
	prev := listEvidenceBudget
	listEvidenceBudget = budget
	return func() { listEvidenceBudget = prev }
}

// loopEvidenceRuleVersion changes when detection or body classification changes.
const loopEvidenceRuleVersion = 6

// evidenceVersion packs detector, text preprocessing, and MIME producer
// versions into separate 10-bit fields. Keep each value below 1024.
const evidenceVersion = loopEvidenceRuleVersion<<20 | preprocess.LoopEvidenceTextVersion<<10 | mime.AutomationEvidenceVersion

// EvidenceIncompleteError means an action needs another request to finish reading evidence.
type EvidenceIncompleteError struct{}

func (*EvidenceIncompleteError) Error() string {
	return "loops: evidence incomplete; retry to continue checking"
}

// ErrEvidenceIncomplete allows callers to retry after retained evidence advances.
var ErrEvidenceIncomplete = &EvidenceIncompleteError{}

// Store is what List, Done, and Snooze read and write; *store.Store
// implements it.
type Store interface {
	ArchiveVersionContext(ctx context.Context) (string, error)
	LoopConversationsContext(ctx context.Context, q store.LoopQuery) iter.Seq2[store.LoopConversation, error]
	LoopMarksContext(ctx context.Context) (map[int64]store.LoopMark, error)
	GetMessageBodyText(ctx context.Context, messageID int64) (string, error)
	LoopOriginalEvidenceContext(ctx context.Context, messageID int64) (signals mime.AutomationSignals, hasFileAttachment bool, unreadable bool, err error)
	LoopMessageEvidenceContext(ctx context.Context, messageID int64, version int) (store.LoopMessageEvidence, string, bool, error)
	CachedLoopMessageEvidenceContext(ctx context.Context, messageID int64, version int) (store.LoopMessageEvidence, bool, error)
	SaveLoopMessageEvidenceContext(ctx context.Context, messageID int64, version int, token string, evidence store.LoopMessageEvidence) error
	MessageConversation(ctx context.Context, messageID int64) (store.MessageConversationRef, error)
	MarkLoopDoneContext(ctx context.Context, anchorID int64, questions []store.LoopMessage) (store.LoopDecision, error)
	SnoozeLoopContext(ctx context.Context, anchorID int64, until time.Time, questions []store.LoopMessage) (store.LoopDecision, error)
	ClearLoopDecisionContext(ctx context.Context, messageID int64) (bool, error)
	CommitmentMessagesContext(ctx context.Context, q store.CommitmentQuery) iter.Seq2[store.CommitmentMessage, error]
	SetCommitmentDecisionContext(ctx context.Context, messageID int64, state string, until *time.Time) (bool, error)
}

type storeReader struct {
	ctx      context.Context
	st       Store
	left     int
	chat     bool
	whatsapp bool
}

// in points the reader at one conversation's messages.
func (r *storeReader) in(conv store.LoopConversation) *storeReader {
	r.chat = conv.ConversationType == "direct_chat"
	r.whatsapp = conv.SourceType == "whatsapp"
	return r
}

// original reads an email's stored MIME evidence. A direct chat has no MIME
// original, so its evidence comes from the body text alone.
func (r *storeReader) original(id int64) (mime.AutomationSignals, bool, bool, error) {
	if r.chat {
		return mime.AutomationSignals{}, false, false, nil
	}
	return r.st.LoopOriginalEvidenceContext(r.ctx, id)
}

func (r *storeReader) Evidence(id int64) (store.LoopMessageEvidence, error) {
	e, token, hit, err := r.st.LoopMessageEvidenceContext(r.ctx, id, evidenceVersion)
	if err != nil || hit {
		return e, err
	}
	if r.left == 0 {
		return e, ErrEvidenceIncomplete
	}
	r.left--
	body, err := r.st.GetMessageBodyText(r.ctx, id)
	if err != nil {
		return e, err
	}
	signals, attachment, unreadable, err := r.original(id)
	if err != nil {
		return e, err
	}
	e = classify(body, signals, attachment, unreadable, r.chat, r.whatsapp)
	return e, r.st.SaveLoopMessageEvidenceContext(r.ctx, id, evidenceVersion, token, e)
}

// Cache keeps the last complete detection for one archive, before applying
// decisions, grace periods, or pagination. Its zero value is ready for use.
type Cache struct {
	entry atomic.Pointer[cachedList]
}

type cachedList struct {
	version   string
	loops     []Loop
	unparsed  int
	unchecked bool
}

// find derives loops only from conversations whose detection completed. It
// reads conversations oldest activity first, so a request that stops at
// MaxListEvidenceComputations has reached the oldest ones.
func find(ctx context.Context, st Store, q store.LoopQuery, cache *Cache, found func(Loop)) (int, bool, error) {
	var result cachedList
	if cache != nil && q.PersonID == 0 {
		if version, err := st.ArchiveVersionContext(ctx); err == nil {
			if prev := cache.entry.Load(); prev != nil && prev.version == version {
				for _, l := range prev.loops {
					found(l)
				}
				return prev.unparsed, prev.unchecked, nil
			}
			result.version = version
		}
	}
	reader := &storeReader{ctx: ctx, st: st, left: listEvidenceBudget}
	q.EvidenceVersion = evidenceVersion
	for conv, err := range st.LoopConversationsContext(ctx, q) {
		if err != nil {
			return result.unparsed, result.unchecked, err
		}
		result.unchecked = result.unchecked || conv.Unchecked
		detection, err := Detect(conv, reader.in(conv))
		if err != nil {
			return result.unparsed, result.unchecked, err
		}
		result.unparsed += detection.Unparsed
		// A read-only request may classify a chat without saving it.
		// Let the next request discover that it needs a background fill.
		if reader.left != listEvidenceBudget {
			result.version, result.loops = "", nil
		} else if result.version != "" {
			result.loops = append(result.loops, detection.Loops...)
		}
		for _, loop := range detection.Loops {
			found(loop)
		}
	}
	if result.version != "" {
		cache.entry.Store(&result)
	}
	return result.unparsed, result.unchecked, nil
}

// Warm prepares evidence for a person, or all conversations when personID is zero.
func Warm(ctx context.Context, st Store, personID int64) error {
	reader := &storeReader{ctx: ctx, st: st, left: math.MaxInt}
	q := store.LoopQuery{PersonID: personID, EvidenceVersion: evidenceVersion, UncheckedEmailOnly: true}
	for conv, err := range st.LoopConversationsContext(ctx, q) {
		if err != nil {
			return err
		}
		reader.in(conv)
		if reader.chat {
			if _, err := Detect(conv, reader); err != nil {
				return err
			}
			continue
		}
		// Detection can skip no-reply senders and older, settled messages.
		for m, err := range conv.Walk() {
			if err != nil {
				return err
			}
			if m.ListID != "" {
				continue
			}
			if _, err := reader.Evidence(m.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// graceElapsed is whether a question has waited long enough to list: a reply
// you owe after 24 hours, and a reply you await after 72.
func graceElapsed(kind string, asked, now time.Time) bool {
	after := ReplyOwedAfter
	if kind == AwaitingReply {
		after = AwaitingAfter
	}
	return !now.Before(asked.Add(after))
}

// stoppedEarly reports whether a read ended at a request deadline or the
// evidence budget, which still returns what was checked in full. A caller that
// left gets the error.
func stoppedEarly(ctx context.Context, err error) (bool, error) {
	if err != nil && ctx.Err() != nil {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return false, ctx.Err()
		}
		return true, nil
	}
	if errors.Is(err, ErrEvidenceIncomplete) {
		return true, nil
	}
	return false, err
}

// List returns unanswered questions and open promises. Decisions apply only to
// marked messages.
func List(ctx context.Context, st Store, opts Options, now time.Time) (Result, error) {
	if opts.Limit <= 0 {
		opts.Limit = DefaultLimit
	}
	marks, err := st.LoopMarksContext(ctx)
	if err != nil {
		return Result{}, err
	}
	var kept []Loop
	unparsed, unchecked, err := find(ctx, st, store.LoopQuery{PersonID: opts.PersonID}, opts.Cache,
		func(l Loop) {
			l, ok := openQuestions(l, marks, now)
			if !ok {
				return
			}
			if opts.PersonID != 0 && l.Counterparty.PersonID != opts.PersonID {
				return
			}
			key := position(l)
			if opts.After != nil && key.compare(*opts.After) <= 0 {
				return
			}
			at, _ := slices.BinarySearchFunc(kept, key, func(a Loop, b Position) int {
				return position(a).compare(b)
			})
			kept = slices.Insert(kept, at, l)
			kept = kept[:min(len(kept), opts.Limit+1)]
		})
	incomplete, err := stoppedEarly(ctx, err)
	if err != nil {
		return Result{}, err
	}
	result := Result{Loops: kept, SkippedUnparseable: unparsed, CoverageIncomplete: incomplete, Unchecked: unchecked}
	if len(kept) > opts.Limit {
		result.Loops, result.Truncated = kept[:opts.Limit], true
	}
	if opts.After != nil {
		return result, nil
	}
	commitments, err := listCommitments(ctx, st, opts, now)
	incomplete, err = stoppedEarly(ctx, err)
	if err != nil {
		return Result{}, err
	}
	result.CoverageIncomplete = result.CoverageIncomplete || incomplete
	result.Commitments = commitments
	if len(commitments) > opts.Limit {
		result.Commitments, result.CommitmentsTruncated = commitments[:opts.Limit], true
	}
	return result, nil
}

// openQuestions applies exact decisions before choosing the visible anchor.
// List and actions use the same selection, and each question must be past
// its own grace period.
func openQuestions(loop Loop, marks map[int64]store.LoopMark, now time.Time) (Loop, bool) {
	loop.Questions = slices.DeleteFunc(slices.Clone(loop.Questions), func(question store.LoopMessage) bool {
		mark := marks[question.ID]
		if !graceElapsed(loop.Kind, question.OccurredAt, now) {
			return true
		}
		return mark.State == store.LoopStateDone || (mark.SnoozedUntil != nil && now.Before(*mark.SnoozedUntil))
	})
	if len(loop.Questions) == 0 {
		return Loop{}, false
	}
	loop.Anchor = loop.Questions[0]
	loop.Summary, loop.OwedSince = summary(loop.Anchor), loop.Anchor.OccurredAt
	return loop, true
}

// ErrNotOpen reports a message that does not anchor an open loop.
var ErrNotOpen = errors.New("message does not anchor an open loop")

// Done marks the loop anchored at messageID done. A caller that listed the
// loop passes the questions the list showed, and only those are marked, so a
// question that appeared since stays open. No questions covers every
// question visible now.
func Done(ctx context.Context, st Store, messageID int64, questions []int64, now time.Time) (store.LoopDecision, error) {
	loop, err := requireAnchor(ctx, st, messageID, questions, now)
	if err != nil {
		return store.LoopDecision{}, err
	}
	return st.MarkLoopDoneContext(ctx, messageID, loop.Questions)
}

// Snooze hides the same questions as Done until the given time.
func Snooze(ctx context.Context, st Store, messageID int64, questions []int64, until, now time.Time) (store.LoopDecision, error) {
	loop, err := requireAnchor(ctx, st, messageID, questions, now)
	if err != nil {
		return store.LoopDecision{}, err
	}
	return st.SnoozeLoopContext(ctx, messageID, until, loop.Questions)
}

// ErrDecisionNotFound means the message has no done or snooze choice to clear.
var ErrDecisionNotFound = errors.New("message has no loop decision")

// Reopen clears the done or snooze choice for one exact question.
func Reopen(ctx context.Context, st Store, messageID int64) (store.LoopDecision, error) {
	cleared, err := st.ClearLoopDecisionContext(ctx, messageID)
	if err != nil {
		return store.LoopDecision{}, err
	}
	if !cleared {
		return store.LoopDecision{}, ErrDecisionNotFound
	}
	return store.LoopDecision{AnchorMessageID: messageID, State: store.LoopStateOpen}, nil
}

// requireAnchor returns the loop List would show anchored at the message,
// past its grace period and read as it is now. A reply that
// arrived since the list was read makes the action fail instead of hiding a
// closed loop. Covered questions cannot anchor an action. Listed questions
// narrow the loop to exactly those, and each must still be open in it.
func requireAnchor(ctx context.Context, st Store, messageID int64, questions []int64, now time.Time) (Loop, error) {
	ref, err := st.MessageConversation(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return Loop{}, ErrNotOpen
	}
	if err != nil {
		return Loop{}, err
	}
	marks, err := st.LoopMarksContext(ctx)
	if err != nil {
		return Loop{}, err
	}
	var anchored Loop
	_, _, err = find(ctx, st, store.LoopQuery{ConversationID: ref.ConversationID}, nil,
		func(l Loop) {
			if l, ok := openQuestions(l, marks, now); ok && l.Anchor.ID == messageID {
				anchored = l
			}
		})
	if err != nil {
		return Loop{}, err
	}
	if anchored.Anchor.ID != messageID {
		return Loop{}, ErrNotOpen
	}
	if len(questions) > 0 {
		listed := map[int64]bool{}
		for _, id := range questions {
			listed[id] = true
		}
		anchored.Questions = slices.DeleteFunc(anchored.Questions, func(q store.LoopMessage) bool { return !listed[q.ID] })
		if len(anchored.Questions) != len(listed) {
			return Loop{}, ErrNotOpen
		}
	}
	return anchored, nil
}
