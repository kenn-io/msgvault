package storetest

import (
	"strconv"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func loopEmails(now time.Time) (question, ack EmailSpec) {
	const body = "Can you send the contract?"
	question = EmailSpec{Thread: "question", Subject: body, From: "alex@example.test", To: []string{OwnerAddress}, Body: body, SentAt: now.Add(-2 * 24 * time.Hour)}
	ack = EmailSpec{From: question.From, To: question.To, Bcc: question.Bcc, Body: "Thanks!", SentAt: now.Add(-3 * 24 * time.Hour)}
	return question, ack
}

// PersistLoopOriginalReadFixture creates a current question and older acknowledgements.
func PersistLoopOriginalReadFixture(f *Fixture, acknowledgements int, now time.Time) {
	question, ack := loopEmails(now)
	f.PersistEmail(question)
	for i := range acknowledgements {
		ack.Thread = "ack-" + strconv.Itoa(i)
		f.PersistEmail(ack)
	}
}

// PersistLoopRetryThread stores a question and older acknowledgements in one conversation.
func PersistLoopRetryThread(f *Fixture, acknowledgements int, now time.Time) int64 {
	f.T.Helper()
	question, ack := loopEmails(now)
	convID, from, to, bcc := f.resolveEmail(question)
	batch := make([]*store.MessagePersistData, acknowledgements+1)
	batch[0] = f.emailData(question, convID, from, to, bcc)
	for i := range acknowledgements {
		batch[i+1] = f.emailData(ack, convID, from, to, bcc)
	}
	ids, err := f.Store.PersistMessagesContext(f.T.Context(), batch)
	require.NoError(f.T, err)
	return ids[0]
}
