package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// chatLinkArchive holds one mail and one Slack account. Every participant has
// a stored name that no message carries, so an archive may show that name only
// for people without a link to the Slack account.
type chatLinkArchive struct {
	t             *testing.T
	st            *store.Store
	mail, slack   int64
	thread, room  int64
	people        map[string]int64
	latestMessage int
}

func newChatLinkArchive(t *testing.T, people ...string) *chatLinkArchive {
	t.Helper()
	a := &chatLinkArchive{t: t, st: testutil.NewTestStore(t), people: map[string]int64{}}
	for _, account := range []struct {
		kind, room   string
		source, chat *int64
	}{{"gmail", "email_thread", &a.mail, &a.thread}, {"slack", "channel", &a.slack, &a.room}} {
		source, err := a.st.GetOrCreateSource(account.kind, account.kind+"-account")
		require.NoError(t, err)
		chat, err := a.st.EnsureConversationWithType(source.ID, account.room, account.room, "")
		require.NoError(t, err)
		*account.source, *account.chat = source.ID, chat
	}
	for _, name := range people {
		id, err := a.st.EnsureParticipant(name+"@example.test", name, "example.test")
		require.NoError(t, err)
		a.people[name] = id
	}
	return a
}

func (a *chatLinkArchive) message(source, chat int64, sender string, recipients ...string) int64 {
	a.t.Helper()
	a.latestMessage++
	id, err := a.st.UpsertMessage(&store.Message{
		SourceID: source, ConversationID: chat, MessageType: "email",
		SourceMessageID: "message-" + string(rune('a'+a.latestMessage)),
		SenderID:        sql.NullInt64{Int64: a.people[sender], Valid: sender != ""},
		SentAt:          sql.NullTime{Time: time.Unix(int64(a.latestMessage), 0), Valid: true},
	})
	require.NoError(a.t, err)
	var ids []int64
	for _, name := range recipients {
		ids = append(ids, a.people[name])
	}
	require.NoError(a.t, a.st.ReplaceMessageRecipients(id, "to", ids, make([]string, len(ids))))
	return id
}

func (a *chatLinkArchive) exec(statement string, args ...any) {
	a.t.Helper()
	_, err := a.st.DB().ExecContext(a.t.Context(), a.st.Rebind(statement), args...)
	require.NoError(a.t, err, statement)
}

// linked lists the people whose stored name is withheld because of a chat link.
func (a *chatLinkArchive) linked() []string {
	a.t.Helper()
	rows, err := a.st.DB().QueryContext(a.t.Context(), `SELECT p.display_name FROM participants p
		WHERE NOT `+store.FullParticipantNameWhere("p.id", "p.display_name")+` ORDER BY p.display_name`)
	require.NoError(a.t, err)
	defer func() { _ = rows.Close() }()
	names := []string{}
	for rows.Next() {
		var name string
		require.NoError(a.t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(a.t, rows.Err())
	return names
}

func (a *chatLinkArchive) recorded(name string) bool {
	a.t.Helper()
	var found bool
	require.NoError(a.t, a.st.DB().QueryRowContext(a.t.Context(), a.st.Rebind(
		`SELECT EXISTS (SELECT 1 FROM chat_message_participants WHERE participant_id = ?)`), a.people[name]).Scan(&found))
	return found
}

func TestChatLinksFollowArchiveChanges(t *testing.T) {
	a := newChatLinkArchive(t, "ann", "bob", "cat", "dan", "eve", "fay", "gus")
	var chat int64
	for _, step := range []struct {
		name   string
		change func()
		linked []string
	}{
		{"mail only", func() { a.message(a.mail, a.thread, "ann", "bob") }, []string{}},
		{"chat sender and recipient", func() { chat = a.message(a.slack, a.room, "cat", "dan") }, []string{"cat", "dan"}},
		{"chat message without a sender", func() { a.message(a.slack, a.room, "", "dan") }, []string{"cat", "dan"}},
		{"chat sender replaced", func() {
			a.exec(`UPDATE messages SET sender_id = ? WHERE id = ?`, a.people["eve"], chat)
		}, []string{"dan", "eve"}},
		{"chat recipients replaced", func() {
			require.NoError(t, a.st.ReplaceMessageRecipients(chat, "to", []int64{a.people["fay"]}, []string{""}))
		}, []string{"dan", "eve", "fay"}},
		{"recipient reassigned", func() {
			a.exec(`UPDATE message_recipients SET participant_id = ? WHERE message_id = ?`, a.people["gus"], chat)
		}, []string{"dan", "eve", "gus"}},
		{"chat message removed", func() { a.exec(`DELETE FROM messages WHERE id = ?`, chat) }, []string{"dan"}},
		{"mail to people who left the chat", func() { a.message(a.mail, a.thread, "eve", "gus") }, []string{"dan"}},
	} {
		step.change()
		assert.Equal(t, step.linked, a.linked(), step.name)
	}
}

func TestChatLinksFollowMergedParticipants(t *testing.T) {
	a := newChatLinkArchive(t, "ann", "bob", "cat", "dan")
	a.message(a.mail, a.thread, "ann", "bob")
	a.message(a.slack, a.room, "cat", "dan")
	require.False(t, a.recorded("ann"))
	require.NoError(t, a.st.MergeParticipants(a.people["cat"], a.people["ann"]))
	require.NoError(t, a.st.MergeParticipants(a.people["dan"], a.people["bob"]))
	assert.Equal(t, []string{"ann", "bob"}, a.linked())
}

// An archive from an earlier release has chat messages but no recorded links.
// Results must not change before, during, or after its upgrade.
func TestChatLinksOfEarlierArchive(t *testing.T) {
	a := newChatLinkArchive(t, "ann", "bob", "cat", "dan")
	a.message(a.mail, a.thread, "ann", "bob")
	a.message(a.slack, a.room, "cat", "dan")
	a.exec(`DELETE FROM applied_migrations WHERE name LIKE 'chat_message_participants_v1:%'`)
	a.exec(`DELETE FROM chat_message_participants`)
	assert.Equal(t, []string{"cat", "dan"}, a.linked(), "before the upgrade")

	require.NoError(t, a.st.InitSchemaContext(t.Context()))
	assert.Equal(t, []string{"cat", "dan"}, a.linked(), "after the upgrade")
	assert.True(t, a.recorded("cat"), "chat sender")
	assert.True(t, a.recorded("dan"), "chat recipient")
	assert.False(t, a.recorded("ann"), "a mail-only participant must not need the message walk")
	assert.False(t, a.recorded("bob"), "a mail-only participant must not need the message walk")
}

// Archives written before foreign keys were enforced can hold chat messages
// whose sender or recipient is gone. They must not stop the upgrade.
func TestChatLinksOfEarlierArchiveWithMissingParticipants(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL never stored rows without their participant")
	a := newChatLinkArchive(t, "ann", "bob", "cat", "dan")
	message := a.message(a.slack, a.room, "cat", "dan")
	a.st.DB().SetMaxOpenConns(1)
	a.exec(`PRAGMA foreign_keys = OFF`)
	a.exec(`UPDATE messages SET sender_id = 9001 WHERE id = ?`, message)
	a.exec(`INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (?, 9002, 'mention')`, message)
	a.exec(`PRAGMA foreign_keys = ON`)
	a.exec(`DELETE FROM applied_migrations WHERE name LIKE 'chat_message_participants_v1:%'`)
	a.exec(`DELETE FROM chat_message_participants`)

	require.NoError(t, a.st.InitSchemaContext(t.Context()))
	assert.Equal(t, []string{"dan"}, a.linked())
	assert.True(t, a.recorded("dan"))
}

func TestChatLinksSurviveSubsetCopy(t *testing.T) {
	testutil.SkipIfPostgres(t, "subsets are SQLite files")
	a := newChatLinkArchive(t, "ann", "bob", "cat", "dan")
	a.message(a.mail, a.thread, "ann", "bob")
	a.message(a.slack, a.room, "cat", "dan")
	var archive string
	require.NoError(t, a.st.DB().QueryRowContext(t.Context(),
		`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&archive))
	dir := filepath.Join(t.TempDir(), "subset")
	_, err := store.CopySubset(t.Context(), archive, dir, 10, false)
	require.NoError(t, err)
	subset, err := store.OpenForTest(t.Context(), filepath.Join(dir, "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, subset.Close()) })
	require.NoError(t, subset.InitSchema())
	a.st = subset
	assert.Equal(t, []string{"cat", "dan"}, a.linked())
}
