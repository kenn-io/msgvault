// Package loops finds conversations that still wait on a reply. It works them
// out from the archive when asked, so a reply that just synced to the same
// conversation clears its loop on the next list.
package loops

import (
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
)

const (
	ReplyOwed      = "reply_owed"
	AwaitingReply  = "awaiting_reply"
	DefaultLimit   = 50
	MaxLimit       = 200
	ReplyOwedAfter = 24 * time.Hour
	AwaitingAfter  = 72 * time.Hour
)

// Loop is one conversation turn that waits on a reply.
type Loop struct {
	Kind           string
	Anchor         store.LoopMessage
	ConversationID int64
	SourceID       int64
	Channel        activityrecord.Channel
	Counterparty   store.LoopParticipant
	Summary        string
	OwedSince      time.Time
	LastActivity   time.Time
	Questions      []store.LoopMessage
}

// QuestionIDs returns the question message IDs in order.
func (l Loop) QuestionIDs() []int64 {
	ids := make([]int64, len(l.Questions))
	for i, q := range l.Questions {
		ids[i] = q.ID
	}
	return ids
}

// Reader supplies the message facts Detect needs.
type Reader interface {
	Evidence(messageID int64) (store.LoopMessageEvidence, error)
}
