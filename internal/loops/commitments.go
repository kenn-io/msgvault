package loops

import (
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

const (
	// OwedBy is a promise you made, and OwedTo one made to you.
	OwedBy = "owed_by"
	OwedTo = "owed_to"
)

// Commitment is one message with open promises. The message is the unit you
// act on: done and snooze cover every promise in it.
type Commitment struct {
	MessageID    int64
	Direction    string
	Counterparty store.LoopParticipant
	PromisedAt   time.Time
	Promises     []peoplesweep.CommitmentPromise
	Overdue      bool
}

var ErrInvalidCommitmentID = errors.New("commitment ID must be c followed by a positive integer")

// FormatCommitmentID names a message's promises, as opposed to the question a
// bare message ID names.
func FormatCommitmentID(messageID int64) string {
	return "c" + strconv.FormatInt(messageID, 10)
}

func ParseCommitmentID(value string) (int64, error) {
	number, found := strings.CutPrefix(value, "c")
	id, err := strconv.ParseInt(number, 10, 64)
	if !found || err != nil || id <= 0 || FormatCommitmentID(id) != value {
		return 0, ErrInvalidCommitmentID
	}
	return id, nil
}

// commitmentParties decides who a message's promises are between, by the same
// rules that open a reply loop. Choosing what a sweep reads and listing what it
// found both call it, so identity links are always the current ones.
func commitmentParties(m store.CommitmentMessage) (direction string, other store.LoopParticipant, ok bool) {
	// A forwarded message holds someone else's words, so it promises nothing.
	if m.GroupChat || m.Forwarded {
		return "", store.LoopParticipant{}, false
	}
	w := walker{email: m.ConversationType == "email_thread"}
	switch m.Direction {
	case activityrecord.DirectionInbound:
		direction, other, ok = OwedTo, m.Sender, w.addressedToOwner(m.LoopMessage)
	case activityrecord.DirectionOutbound:
		direction = OwedBy
		other, ok = w.awaitedParticipant(m.LoopMessage)
	case activityrecord.DirectionObserved:
		return "", store.LoopParticipant{}, false
	}
	ok = ok && !other.IsOwner && participantIdentity(other) != (loopParticipantIdentity{})
	return direction, other, ok
}

// commitmentVouched reports whether a person wrote the message, as reply loops
// judge it. It may parse the stored original, so callers check the parties
// first.
func commitmentVouched(m store.CommitmentMessage, r *storeReader) (bool, error) {
	r.chat = m.ConversationType == "direct_chat"
	w := walker{email: !r.chat, r: r, evidence: map[int64]store.LoopMessageEvidence{}}
	if neutral, err := w.neutral(m.LoopMessage); err != nil || neutral {
		return false, err
	}
	return w.vouched(m.LoopMessage)
}

// listCommitments returns up to one more than the limit, overdue first and
// then oldest first. On an error it still returns those already checked.
func listCommitments(ctx context.Context, st Store, opts Options, now time.Time) ([]Commitment, error) {
	window := opts.CommitmentWindow
	if window <= 0 {
		window = peoplesweep.DefaultCommitmentWindow
	}
	reader := &storeReader{ctx: ctx, st: st, left: listEvidenceBudget}
	today := now.Format(time.DateOnly)
	var kept []Commitment
	for m, err := range st.CommitmentMessagesContext(ctx, store.CommitmentQuery{Now: now}) {
		if err != nil {
			return kept, err
		}
		overdue, listed := commitmentDue(m, window, now, today)
		if !listed {
			continue
		}
		direction, other, ok := commitmentParties(m)
		if !ok || (opts.PersonID != 0 && other.PersonID != opts.PersonID) {
			continue
		}
		if vouched, err := commitmentVouched(m, reader); err != nil {
			return kept, err
		} else if !vouched {
			continue
		}
		c := Commitment{
			MessageID: m.ID, Direction: direction, Counterparty: other,
			PromisedAt: m.OccurredAt, Promises: m.Promises, Overdue: overdue,
		}
		at, _ := slices.BinarySearchFunc(kept, c, compareCommitments)
		kept = slices.Insert(kept, at, c)
		kept = kept[:min(len(kept), opts.Limit+1)]
	}
	return kept, nil
}

func compareCommitments(a, b Commitment) int {
	if a.Overdue != b.Overdue {
		if a.Overdue {
			return -1
		}
		return 1
	}
	return cmp.Or(a.PromisedAt.Compare(b.PromisedAt), cmp.Compare(a.MessageID, b.MessageID))
}

// commitmentDue reports whether any promise is past its date, and whether the
// message still lists: until the window has passed since it was sent or since
// its last deadline, whichever is later.
func commitmentDue(m store.CommitmentMessage, window time.Duration, now time.Time, today string) (overdue, listed bool) {
	last := m.OccurredAt
	for _, p := range m.Promises {
		if p.DueOn == nil {
			continue
		}
		overdue = overdue || *p.DueOn < today
		if due, err := time.ParseInLocation(time.DateOnly, *p.DueOn, now.Location()); err == nil && due.After(last) {
			last = due
		}
	}
	return overdue, now.Before(last.Add(window))
}

// CommitmentReader is the store a people sweep reads promises through. It adds
// the reply-loop rules, which the sweep and the store do not know.
type CommitmentReader struct{ *store.Store }

var _ peoplesweep.CommitmentStore = CommitmentReader{}

// PersonTracked reports whether the owner tracks a person right now. A person
// merged into another is gone, so a sweep must not read for them either.
func (r CommitmentReader) PersonTracked(ctx context.Context, personID int64) (bool, error) {
	state, err := r.GetPersonTrackingContext(ctx, personID)
	if errors.Is(err, store.ErrPersonNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state.Tracked, nil
}

// UnreadCommitments groups recent unread messages by the tracked person on the
// other side, newest first. One pass over the window serves everyone, so its
// cost does not grow with the number of people.
func (r CommitmentReader) UnreadCommitments(ctx context.Context, since time.Time) (map[int64][]int64, error) {
	tracked, err := r.TrackedPersonIDsContext(ctx)
	if err != nil || len(tracked) == 0 {
		return nil, err
	}
	unread := make(map[int64][]int64, len(tracked))
	for _, id := range tracked {
		unread[id] = nil
	}
	for m, err := range r.CommitmentMessagesContext(ctx, store.CommitmentQuery{Since: since}) {
		if err != nil {
			return nil, err
		}
		_, other, ok := commitmentParties(m)
		if !ok {
			continue
		}
		if ids, ok := unread[other.PersonID]; ok {
			unread[other.PersonID] = append(ids, m.ID)
		}
	}
	return unread, nil
}

// CommitmentSources fills one provider call from the front of q.MessageIDs and
// returns the IDs still to do.
func (r CommitmentReader) CommitmentSources(ctx context.Context, q peoplesweep.CommitmentQuery) ([]peoplesweep.CommitmentSource, []int64, error) {
	reader := &storeReader{ctx: ctx, st: r.Store, left: math.MaxInt}
	batch := peoplesweep.CommitmentBatch{MaxItems: q.MaxItems, MaxBytes: q.MaxBytes}
	ids := q.MessageIDs
	for len(ids) > 0 {
		page := ids[:min(len(ids), commitmentPage)]
		for m, err := range r.CommitmentMessagesContext(ctx, store.CommitmentQuery{MessageIDs: page}) {
			if err != nil {
				return nil, nil, err
			}
			source, ok, err := r.commitmentSource(ctx, m, q, reader)
			if err != nil {
				return nil, nil, err
			}
			if !ok {
				continue
			}
			fits, err := batch.Add(source)
			if err != nil {
				return nil, nil, err
			}
			if !fits {
				return batch.Sources, ids[slices.Index(ids, m.ID):], nil
			}
		}
		ids = ids[len(page):]
	}
	return batch.Sources, nil, nil
}

// commitmentPage is how many messages load at once while filling a call.
const commitmentPage = 200

func (r CommitmentReader) commitmentSource(ctx context.Context, m store.CommitmentMessage, q peoplesweep.CommitmentQuery, reader *storeReader) (peoplesweep.CommitmentSource, bool, error) {
	day := m.OccurredAt.UTC().Format(time.DateOnly)
	direction, other, ok := commitmentParties(m)
	if !ok || other.PersonID != q.PersonID || day < q.SourceSince || (q.SourceUntil != "" && day > q.SourceUntil) {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	if vouched, err := commitmentVouched(m, reader); err != nil || !vouched {
		return peoplesweep.CommitmentSource{}, false, err
	}
	body, err := r.GetMessageBodyText(ctx, m.ID)
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	authored := body
	if !reader.chat {
		authored = preprocess.MaskReplyQuotes(body)
	}
	return peoplesweep.CommitmentSource{
		MessageID: m.ID, FromOwner: direction == OwedBy, SentAt: m.OccurredAt,
		Body: body, BodySHA256: store.CommitmentBodyHash(body), Authored: authored,
	}, strings.TrimSpace(authored) != "", nil
}

// ErrInvalidCommitmentDecision means the state or snooze time is not usable.
var ErrInvalidCommitmentDecision = errors.New("commitment state must be open, done, or snoozed until a future time")

// DecideCommitment sets one message's promises done, snoozed, or open.
func DecideCommitment(ctx context.Context, st Store, messageID int64, state string, until *time.Time, now time.Time) error {
	snoozing := state == store.LoopStateSnoozed
	if (!snoozing && state != store.LoopStateDone && state != store.LoopStateOpen) ||
		snoozing != (until != nil) || (snoozing && !until.After(now)) {
		return ErrInvalidCommitmentDecision
	}
	found, err := st.SetCommitmentDecisionContext(ctx, messageID, state, until)
	if err != nil {
		return err
	}
	if !found {
		return ErrDecisionNotFound
	}
	return nil
}
