package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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

// mailboxMergeMessage stores one email whose payload matches no other fixture.
func mailboxMergeMessage(t *testing.T, st *store.Store, sourceID int64, providerID string) int64 {
	t.Helper()
	conv, err := st.EnsureConversation(t.Context(), sourceID, "thread-"+providerID, "Merge fixture")
	require.NoError(t, err)
	id, err := st.UpsertMessage(&store.Message{SourceID: sourceID, SourceMessageID: providerID, ConversationID: conv, MessageType: "email",
		Subject: sql.NullString{String: "Subject " + providerID, Valid: true}})
	require.NoError(t, err)
	return id
}

// A merged message is archive-only: the destination provider never reports
// it, so whatever its old account reported is not destination status.
func TestProviderMailboxArchiveOnlyMessagesAreUnknown(t *testing.T) {
	for _, tc := range []struct {
		provider string
		// destinationLabels gives the destination Gmail system labels the
		// incoming ones merge into; without them they lose provider IDs.
		destinationLabels bool
	}{{"gmail", true}, {"gmail", false}, {"msmail", false}, {"imap", false}} {
		t.Run(fmt.Sprintf("%s/destination labels %v", tc.provider, tc.destinationLabels), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			from, err := st.GetOrCreateSource(tc.provider, "history@example.test")
			require.NoError(err)
			into, err := st.GetOrCreateSource(tc.provider, "live@example.test")
			require.NoError(err)
			moved := mailboxMergeMessage(t, st, from.ID, "history-1")
			live := mailboxMergeMessage(t, st, into.ID, "live-1")
			switch tc.provider {
			case "gmail":
				for _, source := range []int64{from.ID, into.ID} {
					if source == into.ID && !tc.destinationLabels {
						continue
					}
					message := map[int64]int64{from.ID: moved, into.ID: live}[source]
					var labels []int64
					for _, system := range []string{"INBOX", "UNREAD"} {
						label, err := st.EnsureLabel(t.Context(), source, system, system, "system")
						require.NoError(err)
						labels = append(labels, label)
					}
					require.NoError(st.AddMessageLabels(t.Context(), message, labels))
				}
			case "msmail":
				for source, provider := range map[int64]string{from.ID: "history-1", into.ID: "live-1"} {
					require.NoError(st.ObserveMicrosoftMailboxesContext(t.Context(), source,
						[]store.MicrosoftMailboxObservation{{ProviderID: provider, Inbox: new(true), Read: new(false)}}))
				}
			case "imap":
				for source, message := range map[int64]int64{from.ID: moved, into.ID: live} {
					_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO imap_folder_state (source_id,mailbox,uidvalidity,uidnext) VALUES (?,'INBOX',1,2)`), source)
					require.NoError(err)
					_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO imap_message_memberships (source_id,mailbox,uidvalidity,uid,message_id,flags) VALUES (?,'INBOX',1,1,?,'[]')`), source, message)
					require.NoError(err)
				}
			}
			wantLive, wantLiveRead := providerMailboxState(t, st, live)
			gotInbox, gotRead := providerMailboxState(t, st, moved)
			require.Equal("inbox", gotInbox, "fixture reports the old account's Inbox")
			require.Equal("unread", gotRead)

			_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
			require.NoError(err)
			gotInbox, gotRead = providerMailboxState(t, st, moved)
			assert.Equal("unknown", gotInbox)
			assert.Equal("unknown", gotRead)
			gotInbox, gotRead = providerMailboxState(t, st, live)
			assert.Equal(wantLive, gotInbox, "destination mail keeps its observed state")
			assert.Equal(wantLiveRead, gotRead)
		})
	}
}
