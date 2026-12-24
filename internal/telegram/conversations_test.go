package telegram_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestListConversationSummaries(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("telegram_sync", "user1")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("telegram_sync", "user2")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), source.ID, "chat456", "group_chat", "Book club")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), source.ID, "user11", "direct_chat", "Ada Example")
	requirements.NoError(err)
	_, err = st.EnsureConversationWithTypeContext(t.Context(), other.ID, "chat999", "group_chat", "Other account")
	requirements.NoError(err)
	_, err = st.EnsureParticipantByIdentifierContext(t.Context(), telegram.SourceType, "user11", "Ada Example")
	requirements.NoError(err)
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "chat456", "book_club"))
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "user11", "ada_old"))
	requirements.NoError(telegram.RecordUsername(t.Context(), st, source.ID, "user11", "ada"))

	got, err := st.ListConversationSummariesContext(t.Context(), source.ID, telegram.SourceType)
	requirements.NoError(err)
	assert.Equal(t, []store.ConversationSummary{
		{SourceConversationID: "chat456", Title: "Book club", ConversationType: "group_chat", Username: "book_club"},
		{SourceConversationID: "user11", Title: "Ada Example", ConversationType: "direct_chat", Username: "ada"},
	}, got)
}
