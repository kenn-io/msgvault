package telegram

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/chatresume"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportBotExcludedFromWhoKnows(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	testutil.WriteFile(t, root, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"name":"Helper","type":"bot_chat","messages":[{"id":1,"type":"message","from_id":"user2","from":"Helper","text":"topic","date_unixtime":"1610909872"},{"id":2,"type":"message","from_id":"user1","from":"Owner","text":"topic","date_unixtime":"1610909873"}]},{"id":3,"name":"Human","type":"personal_chat","messages":[{"id":1,"type":"message","from_id":"user3","from":"Human","text":"topic","date_unixtime":"1610909872"}]}]}}`))
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(t, err)
	for _, tc := range []struct {
		key    string
		counts bool
	}{{"user2:1", false}, {"user3:1", true}} {
		var message, participant int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id, sender_id FROM messages WHERE source_message_id = ?"), tc.key).Scan(&message, &participant))
		authors, err := st.TopicAuthorsContext(t.Context(), []int64{message}, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.counts, authors[message].Counts, tc.key)
		person, _, err := st.CreatePersonFromParticipant(participant)
		require.NoError(t, err)
		topic := "topic"
		_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person.ID, DefinitionSlug: store.AttributeSlugAskMeAbout, Ordinal: new(int64), Value: store.AttributeValue{Type: store.AttributeValueText, Text: &topic}, Source: store.ProvenanceUser})
		require.NoError(t, err)
	}
	values, _, err := st.AskMeAboutValuesContext(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, values, 1)
	assert.Equal(t, "Human", values[0].PersonName)
}

func TestResumePreUpgradeBotChatMarksExistingParticipant(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	const export = `{"personal_information":{"user_id":1},"chats":{"list":[{"id":2,"name":"Helper","type":"%s","messages":[{"id":1,"type":"message","from_id":"user2","from":"Helper","text":"topic","date_unixtime":"1610909872"}]}]}}`
	// The old bot importer resolved the peer exactly like a personal chat.
	testutil.WriteFile(t, root, "result.json", []byte(fmt.Sprintf(export, "personal_chat")))
	summary, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(t, err)
	var message, sender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT id, sender_id FROM messages WHERE source_message_id = 'user2:1'").Scan(&message, &sender))
	person, _, err := st.CreatePersonFromParticipant(sender)
	require.NoError(t, err)
	testutil.WriteFile(t, root, "result.json", []byte(fmt.Sprintf(export, "bot_chat")))
	reader, err := OpenExport(t.Context(), root)
	require.NoError(t, err)
	checkpoint := telegramCheckpoint{Version: checkpointVersion, RootDir: root, ExportSHA256: reader.Digest(), NextChat: 1}
	require.NoError(t, reader.Close())
	syncID, err := st.StartSyncContext(t.Context(), summary.SourceID, syncType)
	require.NoError(t, err)
	cp, err := chatresume.Save(t.Context(), st, syncID, checkpoint, 1, 1)
	require.NoError(t, err)
	require.NoError(t, st.PauseSyncWithCheckpoint(t.Context(), syncID, cp))
	resumed, err := Import(t.Context(), st, ImportOptions{RootDir: root})
	require.NoError(t, err)
	assert.True(t, resumed.WasResumed)
	authors, err := st.TopicAuthorsContext(t.Context(), []int64{message}, nil)
	require.NoError(t, err)
	assert.False(t, authors[message].Counts)
	linked, _, err := st.CreatePersonFromParticipant(sender)
	require.NoError(t, err)
	assert.Equal(t, person.ID, linked.ID)
}
