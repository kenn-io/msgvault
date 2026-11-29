package store_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
)

// providerMailboxState reads one message's row of the mailbox projection and
// reports a missing row as unknown, as Explore does.
func providerMailboxState(t *testing.T, st *store.Store, id int64) (inbox, read string) {
	t.Helper()
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT inbox_state, read_state FROM ("+store.MailboxStateSelectSQL("")+") state WHERE message_id = ?"), id,
	).Scan(&inbox, &read)
	if errors.Is(err, sql.ErrNoRows) {
		return "unknown", "unknown"
	}
	require.NoError(t, err)
	return inbox, read
}

func skipCacheJournalOnPostgres(t *testing.T, st *store.Store) {
	t.Helper()
	if st.IsPostgreSQL() {
		t.Skip("the analytics cache journal is SQLite-only")
	}
}

func TestProviderMailboxGmailFollowsSystemLabels(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, src, id := tagFixture(t, "gmail", "provider-1")
	inbox, err := st.EnsureLabel(t.Context(), src.ID, "INBOX", "Inbox", "system")
	require.NoError(err)
	unread, err := st.EnsureLabel(t.Context(), src.ID, "UNREAD", "Unread", "system")
	require.NoError(err)
	userUnread, err := st.EnsureLabel(t.Context(), src.ID, "Label_7", "UNREAD", "user")
	require.NoError(err)
	check := func(wantInbox, wantRead string) {
		t.Helper()
		gotInbox, gotRead := providerMailboxState(t, st, id)
		assert.Equal(wantInbox, gotInbox)
		assert.Equal(wantRead, gotRead)
	}

	check("unknown", "unknown")
	require.NoError(st.AddMessageLabels(t.Context(), id, []int64{inbox, unread, userUnread}))
	check("inbox", "unread")
	require.NoError(st.RemoveMessageLabels(t.Context(), id, []int64{unread}))
	check("inbox", "read")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_read = FALSE WHERE id = ?`), id)
	require.NoError(err)
	check("inbox", "read")
	_, err = st.ReconcileMessageLabels(t.Context(), id, []int64{userUnread}, true)
	require.NoError(err)
	check("outside", "read")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`), id)
	require.NoError(err)
	check("unknown", "unknown")
}

func TestProviderMailboxIMAPReadsTheInboxCopy(t *testing.T) {
	seen, unseen := []string{`\Seen`}, []string{}
	for _, tc := range []struct {
		name                string
		mailboxes           []string // mailboxes holding a copy of the message
		flags               [][]string
		syncInbox           bool
		wantInbox, wantRead string
	}{
		{"unread Inbox copy", []string{"INBOX", "Archive"}, [][]string{unseen, seen}, true, "inbox", "unread"},
		{"unread archived copy", []string{"INBOX", "Archive"}, [][]string{seen, unseen}, true, "inbox", "read"},
		{"lowercase Inbox", []string{"inbox"}, [][]string{unseen}, true, "inbox", "unread"},
		{"outside a synced Inbox", []string{"Archive"}, [][]string{unseen}, true, "outside", "unread"},
		{"Inbox not synced", []string{"Archive"}, [][]string{seen}, false, "unknown", "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, src, id := tagFixture(t, "imap", "INBOX|7")
			var deltas []store.IMAPMailboxDelta
			for i, mailbox := range tc.mailboxes {
				deltas = append(deltas, store.IMAPMailboxDelta{
					Mailbox: mailbox,
					State:   store.IMAPFolderState{Mailbox: mailbox, UIDValidity: uint32(i + 1), UIDNext: 8},
					Memberships: []store.IMAPMembershipObservation{
						{UID: 7, CanonicalSourceMessageID: "INBOX|7", Flags: tc.flags[i]},
					},
				})
			}
			if tc.syncInbox && tc.mailboxes[0] == "Archive" {
				deltas = append(deltas, store.IMAPMailboxDelta{
					Mailbox: "INBOX", State: store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: 9, UIDNext: 1},
				})
			}
			require.NoError(st.ApplyIMAPMailboxDeltas(src.ID, deltas))
			inbox, read := providerMailboxState(t, st, id)
			assert.Equal(tc.wantInbox, inbox)
			assert.Equal(tc.wantRead, read)
		})
	}
}

func TestProviderMailboxChangesReachTheCacheJournal(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, src, id := tagFixture(t, "imap", "INBOX|7")
	skipCacheJournalOnPostgres(t, st)
	journaled := func() int {
		t.Helper()
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'mailbox_state' AND message_id = ?`, id,
		).Scan(&count))
		return count
	}
	state := store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: 1, UIDNext: 8}
	apply := func(flags []string) {
		t.Helper()
		require.NoError(st.ApplyIMAPMailboxDeltas(src.ID, []store.IMAPMailboxDelta{{
			Mailbox: "INBOX", State: state,
			Memberships: []store.IMAPMembershipObservation{{UID: 7, CanonicalSourceMessageID: "INBOX|7", Flags: flags}},
		}}))
	}

	apply([]string{})
	before := journaled()
	assert.Positive(before, "a new copy changes the message's state")
	apply([]string{`\Seen`})
	afterRead := journaled()
	assert.Greater(afterRead, before, "a flag-only change refreshes the cached state")
	_, read := providerMailboxState(t, st, id)
	assert.Equal("read", read)

	countFor := func(messageID int64) int {
		t.Helper()
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'mailbox_state' AND message_id = ?`, messageID,
		).Scan(&count))
		return count
	}
	inboxDelta := store.IMAPMailboxDelta{
		Mailbox: "INBOX", State: state,
		Memberships: []store.IMAPMembershipObservation{{UID: 7, CanonicalSourceMessageID: "INBOX|7", Flags: []string{`\Seen`}}},
	}
	archiveDelta := store.IMAPMailboxDelta{Mailbox: "Archive", State: store.IMAPFolderState{Mailbox: "Archive", UIDValidity: 2, UIDNext: 1}}
	wide, own := countFor(0), countFor(id)
	require.NoError(st.ApplyIMAPMailboxDeltas(src.ID, []store.IMAPMailboxDelta{inboxDelta, archiveDelta}))
	assert.Equal(wide, countFor(0), "syncing another mailbox does not change Inbox coverage")
	assert.Equal(own, countFor(id), "an unchanged copy does not churn the cached state")
	require.NoError(st.ApplyIMAPMailboxDeltas(src.ID, []store.IMAPMailboxDelta{archiveDelta}))
	assert.Greater(countFor(0), wide, "retiring the Inbox changes every message without an Inbox copy")

	msmail, mailID := msmailFixture(t, st)
	inboxValue := true
	observe := func(read *bool) {
		t.Helper()
		require.NoError(st.ObserveMicrosoftMailboxesContext(t.Context(), msmail, []store.MicrosoftMailboxObservation{
			{ProviderID: "graph-1", Inbox: &inboxValue, Read: read},
		}))
	}
	observe(new(false))
	first := countFor(mailID)
	observe(new(false))
	assert.Equal(first, countFor(mailID), "repeating an observation writes nothing")
	observe(nil)
	_, read = providerMailboxState(t, st, mailID)
	assert.Equal("unread", read, "a response without isRead keeps the earlier read state")
}

func msmailFixture(t *testing.T, st *store.Store) (sourceID, messageID int64) {
	t.Helper()
	require := require.New(t)
	source, err := st.GetOrCreateSource("msmail", "mail@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "thread-graph", "Graph fixture")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, SourceMessageID: "graph-1", ConversationID: conv, MessageType: "email"})
	require.NoError(err)
	return source.ID, id
}
