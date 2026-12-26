package query_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLiveListConversationsNamesUntitledChats(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	st := f.Store
	wa, err := st.GetOrCreateSourceContext(t.Context(), "whatsapp", "+15551234567")
	require.NoError(err)
	waOther, err := st.GetOrCreateSourceContext(t.Context(), "whatsapp", "+15558880001")
	require.NoError(err)
	im, err := st.GetOrCreateSourceContext(t.Context(), "imessage", "+15551234567")
	require.NoError(err)

	seedConv := func(src *store.Source, key, msgType, convType, title string, members ...store.ConversationParticipantIdentity) int64 {
		convID, err := st.EnsureConversation(t.Context(), src.ID, key, title)
		require.NoError(err)
		require.NoError(st.SetConversationPolicyOverride(t.Context(), src.ID, key, conversationpolicy.Full))
		refs := make([]store.ConversationParticipantRef, 0, len(members))
		for _, m := range members {
			resolved, err := st.ResolveConversationParticipantContext(t.Context(), convID, m)
			require.NoError(err)
			refs = append(refs, store.ConversationParticipantRef{ParticipantID: resolved.ParticipantID, Role: "member"})
		}
		_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: src.ID, ConversationID: convID, SourceMessageID: key + "-m1",
				MessageType: msgType, SenderID: sql.NullInt64{Int64: refs[0].ParticipantID, Valid: true},
				SentAt: sql.NullTime{Time: time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC), Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: key, ConversationType: convType, Title: title,
				Participants: refs,
			},
		})
		require.NoError(err)
		return convID
	}

	owner := store.ConversationParticipantIdentity{IdentifierType: "whatsapp", IdentifierValue: "+15551234567", Phone: "+15551234567", DisplayName: "Sam"}
	lena := store.ConversationParticipantIdentity{IdentifierType: "whatsapp", IdentifierValue: "+15558880001", Phone: "+15558880001", DisplayName: "Lena Fischer"}
	phoneOnly := store.ConversationParticipantIdentity{IdentifierType: "whatsapp", IdentifierValue: "+15558880002", Phone: "+15558880002"}
	sender := func(chat, name string) store.ConversationParticipantIdentity {
		return store.ConversationParticipantIdentity{IdentifierType: "whatsapp_txt", IdentifierValue: chat + ":" + name, DisplayName: name}
	}

	cNamed := seedConv(wa, "wa-named", "whatsapp", "direct_chat", "", owner, lena)
	// The same pair appears in both accounts, with opposite owners.
	cOther := seedConv(waOther, "wa-other", "whatsapp", "direct_chat", "", lena, owner)
	cPhone := seedConv(wa, "wa-phone", "whatsapp", "direct_chat", "", owner, phoneOnly)
	cTwo := seedConv(wa, "wa-two", "whatsapp", "direct_chat", "", sender("wa-two", "Rod"), sender("wa-two", "Mira"))
	cThree := seedConv(wa, "wa-three", "whatsapp", "direct_chat", "", sender("wa-three", "Rod"), sender("wa-three", "Mira"), sender("wa-three", "Alex"))
	cSelf := seedConv(wa, "wa-self", "whatsapp", "direct_chat", "", owner)
	cStored := seedConv(wa, "wa-stored", "whatsapp", "direct_chat", "Stored Title", owner, lena)
	cGroup := seedConv(wa, "wa-group", "whatsapp", "group_chat", "", owner, lena)
	cIM := seedConv(im, "im-direct", "imessage", "direct_chat", "", owner, lena)

	teams, err := st.GetOrCreateSourceContext(t.Context(), "teams", "Me@example.com")
	require.NoError(err)
	me := store.ConversationParticipantIdentity{IdentifierType: "teams", IdentifierValue: "u1", Email: "me@example.com", DisplayName: "Me"}
	ana := store.ConversationParticipantIdentity{IdentifierType: "teams", IdentifierValue: "u2", Email: "ana@example.com", DisplayName: "Ana Gomez"}
	priya := store.ConversationParticipantIdentity{IdentifierType: "teams", IdentifierValue: "u3", DisplayName: "Priya Nair"}
	direct := seedConv(teams, "teams-direct", "teams", "direct_chat", "", me, ana)
	group := seedConv(teams, "teams-group", "teams", "group_chat", "", me, priya, ana)
	named := seedConv(teams, "teams-named", "teams", "group_chat", "Project", me, ana)

	engine := query.NewSQLiteEngine(st.DB())
	if st.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(st.DB(), querydialect.PostgreSQL{})
	}
	filter := query.TextFilter{SortField: query.TextSortByName, SortDirection: query.SortAsc}
	rows, _, err := engine.ListConversationsSnapshot(t.Context(), filter)
	require.NoError(err)
	require.Len(rows, 12)

	got := make(map[int64]string, len(rows))
	titles := make([]string, len(rows))
	for i, r := range rows {
		got[r.ConversationID] = r.Title
		titles[i] = r.Title
	}
	assert.Equal(map[int64]string{
		cNamed:  "Lena Fischer",
		cOther:  "Sam",
		cPhone:  "+15558880002",
		cTwo:    "Mira, Rod",
		cThree:  "Alex, Mira, Rod",
		cSelf:   "",
		cStored: "Stored Title",
		cGroup:  "",
		cIM:     "",
		direct:  "Ana Gomez",
		group:   "Ana Gomez, Priya Nair",
		named:   "Project",
	}, got)
	assert.Equal([]string{"", "", "", "+15558880002", "Alex, Mira, Rod", "Ana Gomez", "Ana Gomez, Priya Nair", "Lena Fischer", "Mira, Rod", "Project", "Sam", "Stored Title"}, titles)
}
