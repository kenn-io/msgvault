package storetest

import (
	"strconv"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// PersistLoopOriginalReadFixture creates a current question and older acknowledgements.
func PersistLoopOriginalReadFixture(f *Fixture, acknowledgements int, now time.Time) {
	f.PersistEmail(EmailSpec{Thread: "question", Subject: "Can you send the contract?", From: "alex@example.test", To: []string{OwnerAddress}, Body: "Can you send the contract?", SentAt: now.Add(-2 * 24 * time.Hour)})
	for i := range acknowledgements {
		f.PersistEmail(EmailSpec{Thread: "ack-" + strconv.Itoa(i), From: "alex@example.test", To: []string{OwnerAddress}, Body: "Thanks!", SentAt: now.Add(-3 * 24 * time.Hour)})
	}
}

// PersistLoopRetryThread stores a question and older acknowledgements in one conversation.
func PersistLoopRetryThread(f *Fixture, acknowledgements int, now time.Time) int64 {
	f.T.Helper()
	const sender = "alex@example.test"
	const question = "Can you send the contract?"
	require.NoError(f.T, f.Store.AddAccountIdentity(f.Source.ID, OwnerAddress, "manual"))
	convID, err := f.Store.EnsureConversation(f.T.Context(), f.Source.ID, "question", question)
	require.NoError(f.T, err)
	from := f.EnsureParticipant(sender, "", "example.com")
	to := []int64{f.EnsureParticipant(OwnerAddress, "", "example.com")}
	batch := make([]*store.MessagePersistData, acknowledgements+1)
	for i := range batch {
		spec := EmailSpec{From: sender, To: []string{OwnerAddress}, Body: "Thanks!", SentAt: now.Add(-3 * 24 * time.Hour)}
		if i == 0 {
			spec.Subject, spec.Body, spec.SentAt = question, question, now.Add(-2*24*time.Hour)
		}
		batch[i] = f.emailData(spec, convID, from, to, nil)
	}
	ids, err := f.Store.PersistMessagesContext(f.T.Context(), batch)
	require.NoError(f.T, err)
	return ids[0]
}
