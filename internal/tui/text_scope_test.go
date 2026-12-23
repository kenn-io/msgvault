package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func textAccountScopeModel(t *testing.T) Model {
	t.Helper()
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := tdb.DB.Exec(`
		INSERT INTO sources (id, source_type, identifier) VALUES
			(7, 'imessage', 'first@example.com'), (8, 'imessage', 'second@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES
			(701, 7, 'chat-701', 'direct_chat', 'First'),
			(702, 8, 'chat-702', 'direct_chat', 'Second');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject) VALUES
			(801, 701, 7, 'message-801', 'imessage', '2026-01-01 10:00:00', 'hello first'),
			(802, 702, 8, 'message-802', 'imessage', '2026-01-01 11:00:00', 'hello second');
		CREATE VIRTUAL TABLE messages_fts USING fts5(subject, body);
		INSERT INTO messages_fts (rowid, subject, body) VALUES
			(801, 'hello first', ''), (802, 'hello second', '');
	`)
	require.NoError(t, err)
	model := New(query.NewSQLiteEngine(tdb.DB), Options{DataDir: t.TempDir(), Version: "test"})
	model.mode = modeTexts
	model.textState.sourceID = new(int64(7))
	return model
}

func TestGlobalTextSearchRespectsSelectedAccount(t *testing.T) {
	require := require.New(t)
	model := textAccountScopeModel(t)
	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("hello")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	require.NoError(model.err)
	require.Len(model.textState.messages, 1)
	assert.Equal(t, int64(801), model.textState.messages[0].ID)
}

func TestTextConversationsResetPreservesSelectedAccount(t *testing.T) {
	require := require.New(t)
	model := textAccountScopeModel(t)
	model.textState.viewType = query.TextViewSources
	model.textState.level = textLevelAggregate
	model, cmd := sendKey(t, model, key('a'))
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	require.NoError(model.err)
	require.Len(model.textState.conversations, 1)
	assert.Equal(t, int64(701), model.textState.conversations[0].ConversationID)
}

func TestContactDrillTimelineShowsBothSides(t *testing.T) {
	for _, view := range []query.TextViewType{query.TextViewContacts, query.TextViewContactNames} {
		t.Run(view.String(), func(t *testing.T) {
			require := require.New(t)
			tdb := dbtest.NewTestDB(t, "../store/schema.sql")
			_, err := tdb.DB.Exec(`
				INSERT INTO sources (id, source_type, identifier) VALUES (7, 'imessage', 'me@example.com');
				INSERT INTO participants (id, phone_number, display_name) VALUES
					(1, '+15550100001', 'Ann Example'), (2, '+15550100002', 'Me Example');
				INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
					VALUES (701, 7, 'chat-701', 'direct_chat', 'Ann Example');
				INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, sender_id, is_from_me) VALUES
					(801, 701, 7, 'message-801', 'imessage', '2026-01-01 10:00:00', 1, 0),
					(802, 701, 7, 'message-802', 'imessage', '2026-01-01 11:00:00', 2, 1);
			`)
			require.NoError(err)
			model := New(query.NewSQLiteEngine(tdb.DB), Options{DataDir: t.TempDir(), Version: "test"})
			model.mode = modeTexts
			model.textState.viewType = view
			model.textState.level = textLevelAggregate
			model = sendMsg(t, model, model.loadTextAggregate()())
			for i, row := range model.textState.aggregateRows {
				if row.Key == "+15550100001" || row.Key == "Ann Example" {
					model.textState.cursor = i
				}
			}

			for range 2 { // contact, then conversation
				var cmd tea.Cmd
				model, cmd = sendKey(t, model, keyEnter())
				require.NotNil(cmd)
				model = sendMsg(t, model, cmd())
			}

			require.NoError(model.err)
			require.Equal(textLevelTimeline, model.textState.level)
			assert.Len(t, model.textState.messages, 2)
		})
	}
}
