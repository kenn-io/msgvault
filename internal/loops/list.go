package loops

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"iter"
	"math"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

// Options selects which loops List returns. A zero Limit means the default.
type Options struct {
	PersonID int64
	Limit    int

	IncludeClosed bool
	// CommitmentOffset skips that many listed promises, so promises past the
	// limit stay reachable. Reply loops are not paged.
	CommitmentOffset int
}

// Result lists reply loops and promises. Truncated is set when either
// collection exceeds Limit. SkippedUnparseable counts the stored originals
// the list could not read, which may hide a reply that settled a loop.
// CoverageIncomplete is set when List stopped after MaxListEvidenceComputations
// uncached messages; the loops come from the conversations read in full.
type Result struct {
	Loops              []Loop
	Commitments        []store.PersonCommitment
	Truncated          bool
	SkippedUnparseable int
	CoverageIncomplete bool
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
const loopEvidenceRuleVersion = 2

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
	ListPersonCommitmentsContext(ctx context.Context, personID int64, now time.Time, offset, limit int, includeClosed bool) ([]store.PersonCommitment, error)
	DecidePersonCommitmentContext(ctx context.Context, id int64, state string, until *time.Time, now time.Time) (store.PersonCommitment, error)
	HasActivePersonCommitmentConsent(ctx context.Context, fingerprint string) (bool, error)
	PersonCommitmentDiscoveryContext(ctx context.Context, personID int64, scopeFingerprint string) (*time.Time, bool, error)
	PersonCommitmentOversizedContext(ctx context.Context, personID int64, maxBytes int) (int64, error)
}

type storeReader struct {
	ctx  context.Context
	st   Store
	left int
	chat bool
}

// in points the reader at one conversation's messages.
func (r *storeReader) in(conv store.LoopConversation) *storeReader {
	r.chat = conv.ConversationType == "direct_chat"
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
	e = classify(body, signals, attachment, unreadable)
	return e, r.st.SaveLoopMessageEvidenceContext(r.ctx, id, evidenceVersion, token, e)
}

// find derives loops only from conversations whose detection completed. It
// reads conversations oldest activity first, so a request that stops at
// MaxListEvidenceComputations has reached the oldest ones.
func find(ctx context.Context, st Store, q store.LoopQuery, now time.Time, marks map[int64]store.LoopMark, found func(Loop) error) (int, error) {
	reader := &storeReader{ctx: ctx, st: st, left: listEvidenceBudget}
	var unparsed int
	for conv, err := range st.LoopConversationsContext(ctx, q) {
		if err != nil {
			return unparsed, err
		}
		detection, err := Detect(conv, reader.in(conv))
		if err != nil {
			return unparsed, err
		}
		unparsed += detection.Unparsed
		for _, loop := range detection.Loops {
			if loop, ok := openQuestions(loop, marks, now); ok {
				if err := found(loop); err != nil {
					return 0, err
				}
			}
		}
	}
	return unparsed, nil
}

// Warm prepares evidence for a person, or all conversations when personID is zero.
func Warm(ctx context.Context, st Store, personID int64) error {
	reader := &storeReader{ctx: ctx, st: st, left: math.MaxInt}
	for conv, err := range st.LoopConversationsContext(ctx, store.LoopQuery{PersonID: personID}) {
		if err != nil {
			return err
		}
		if _, err := Detect(conv, reader.in(conv)); err != nil {
			return err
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

// requestStop classifies a phase failure against the request context. A
// deadline is incomplete coverage, a caller that left gets the context error,
// and any other error passes through while the request is live.
func requestStop(ctx context.Context, err error) (bool, error) {
	if err != nil && ctx.Err() != nil {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return false, ctx.Err()
		}
		err = ErrEvidenceIncomplete
	}
	if errors.Is(err, ErrEvidenceIncomplete) {
		return true, nil
	}
	return false, err
}

// List returns unanswered questions. Decisions apply only to marked questions.
func List(ctx context.Context, st Store, opts Options, now time.Time) (Result, error) {
	if opts.Limit <= 0 {
		opts.Limit = DefaultLimit
	}
	marks, err := st.LoopMarksContext(ctx)
	if err != nil {
		return Result{}, err
	}
	var kept []Loop
	unparsed, err := find(ctx, st, store.LoopQuery{PersonID: opts.PersonID}, now, marks,
		func(l Loop) error {
			if opts.PersonID != 0 && l.Counterparty.PersonID != opts.PersonID {
				return nil
			}
			at, _ := slices.BinarySearchFunc(kept, l, func(a, b Loop) int {
				return cmp.Or(a.OwedSince.Compare(b.OwedSince), cmp.Compare(a.Anchor.ID, b.Anchor.ID))
			})
			kept = slices.Insert(kept, at, l)
			kept = kept[:min(len(kept), opts.Limit+1)]
			return nil
		})
	incomplete, err := requestStop(ctx, err)
	if err != nil {
		return Result{}, err
	}
	result := Result{Loops: kept, SkippedUnparseable: unparsed, CoverageIncomplete: incomplete}
	if len(kept) > opts.Limit {
		result.Loops, result.Truncated = kept[:opts.Limit], true
	}
	{
		var commitments []store.PersonCommitment
		err := ctx.Err()
		if err == nil {
			commitments, err = st.ListPersonCommitmentsContext(ctx, opts.PersonID, now, opts.CommitmentOffset, min(opts.Limit, MaxLimit)+1, opts.IncludeClosed)
		}
		stopped, err := requestStop(ctx, err)
		if err != nil {
			return Result{}, err
		}
		result.CoverageIncomplete = result.CoverageIncomplete || stopped
		if len(commitments) > opts.Limit {
			commitments = commitments[:opts.Limit]
			result.Truncated = true
		}
		result.Commitments = commitments
	}
	return result, nil
}

// WalkOpen visits all open loops without the list response limit.
func WalkOpen(ctx context.Context, st Store, now time.Time, visit func(Loop) error) error {
	marks, err := st.LoopMarksContext(ctx)
	if err != nil {
		return err
	}
	_, err = find(ctx, st, store.LoopQuery{}, now, marks, visit)
	return err
}

// openQuestions applies exact decisions before choosing the visible anchor.
// List and actions use the same selection, and each question must be past
// its own grace period.
func openQuestions(loop Loop, marks map[int64]store.LoopMark, now time.Time) (Loop, bool) {
	loop.Questions = slices.DeleteFunc(loop.Questions, func(question store.LoopMessage) bool {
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

// Open returns the loop currently anchored at messageID.
func Open(ctx context.Context, st Store, messageID int64, now time.Time) (Loop, error) {
	return requireAnchor(ctx, st, messageID, nil, now)
}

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
	_, err = find(ctx, st, store.LoopQuery{ConversationID: ref.ConversationID}, now, marks,
		func(l Loop) error {
			if l.Anchor.ID == messageID {
				anchored = l
			}
			return nil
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
