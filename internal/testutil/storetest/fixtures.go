package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/testutil"
)

// EmailMergeMessage archives the email that source-merge tests match on.
func EmailMergeMessage(
	t *testing.T,
	st *store.Store,
	sourceID int64,
	providerID string,
	recipients []string,
	includeEnvelope bool,
) int64 {
	t.Helper()
	sender, err := st.EnsureParticipant("sender@example.test", "Example Sender", "example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversationWithType(sourceID, "thread-example", "email_thread", "Example subject")
	require.NoError(t, err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: sourceID, ConversationID: conversation, SourceMessageID: providerID,
		MessageType: "email", SenderID: sql.NullInt64{Int64: sender, Valid: true},
		SentAt:  sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		Subject: sql.NullString{String: "Example subject", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(messageID,
		sql.NullString{String: "same body", Valid: true}, sql.NullString{}))
	for _, address := range recipients {
		participant, err := st.EnsureParticipant(address, "Example Recipient", "example.test")
		require.NoError(t, err)
		envelope := address
		if !includeEnvelope {
			envelope = ""
		}
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients(
			message_id, participant_id, recipient_type, email_address
		) VALUES (?, ?, 'to', ?)`), messageID, participant, envelope)
		require.NoError(t, err)
	}
	return messageID
}

// PersistChatQuestion saves an incoming direct question and, if supplied, the owner's reply a day later.
func (f *Fixture) PersistChatQuestion(provider string, sentAt time.Time, replyBody string) (question, reply int64) {
	t := f.T
	t.Helper()
	require := require.New(t)
	source, err := f.Store.GetOrCreateSourceContext(t.Context(), provider, OwnerAddress)
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(source.ID, OwnerAddress, "manual"))
	owner := f.EnsureParticipant(OwnerAddress, "", "example.com")
	friend := f.EnsureParticipant("alex@example.test", "", "example.test")
	conversation, err := f.Store.EnsureConversationWithType(source.ID, "chat-question", "direct_chat", "Question")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(conversation, owner, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(conversation, friend, "member"))
	persist := func(sender int64, key, body string, at time.Time) int64 {
		t.Helper()
		id, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conversation, MessageType: provider, SourceMessageID: key,
				SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: at, Valid: true},
			},
			BodyText: sql.NullString{String: body, Valid: true},
		})
		require.NoError(err)
		return id
	}
	question = persist(friend, "question", "What happened to my pinned post?", sentAt)
	if replyBody != "" {
		reply = persist(owner, "reply", replyBody, sentAt.Add(24*time.Hour))
	}
	return question, reply
}

// NewCardDAVStore returns a store with one discovered CardDAV address book.
func NewCardDAVStore(t *testing.T) (*store.Store, carddavrecord.Account, carddavrecord.AddressBook) {
	t.Helper()
	st := testutil.NewTestStore(t)
	allowed := true
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: "https://contacts.example/books/alice/personal/",
			DisplayName:  "Personal", SupportsSyncCollection: true,
			SupportsMultiget: true, CanCreate: &allowed,
		}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)
	return st, *account, books[0]
}
