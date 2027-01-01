package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"go.kenn.io/msgvault/internal/testutil/storetest"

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

func TestProviderMailboxGmailIncludesLegacyEmptyMessageType(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, src, id := tagFixture(t, "gmail", "legacy-empty-type")
	inbox, err := st.EnsureLabel(t.Context(), src.ID, "INBOX", "Inbox", "system")
	require.NoError(err)
	unread, err := st.EnsureLabel(t.Context(), src.ID, "UNREAD", "Unread", "system")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), id, []int64{inbox, unread}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET message_type = '' WHERE id = ?`), id)
	require.NoError(err)
	gotInbox, gotRead := providerMailboxState(t, st, id)
	assert.Equal("inbox", gotInbox)
	assert.Equal("unread", gotRead)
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

// A merge copies a duplicate's labels onto the live Gmail survivor, except
// the destination's own Inbox and Unread status labels. The hidden duplicate
// keeps them as history.
func TestMergeKeepsLiveGmailSurvivorMailboxState(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("gmail", "history@example.test")
	require.NoError(err)
	into, err := st.GetOrCreateSource("gmail", "live@example.test")
	require.NoError(err)
	survivor := storetest.EmailMergeMessage(t, st, into.ID, "live-1", []string{"recipient@example.test"}, true)
	historical := storetest.EmailMergeMessage(t, st, from.ID, "history-1", []string{"recipient@example.test"}, true)
	for _, id := range []int64{survivor, historical} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET rfc822_message_id = 'duplicate@example.test' WHERE id = ?`), id)
		require.NoError(err)
	}
	label := func(source int64, providerID, name, kind string) int64 {
		id, err := st.EnsureLabel(t.Context(), source, providerID, name, kind)
		require.NoError(err)
		return id
	}
	require.NoError(st.AddMessageLabels(t.Context(), historical, []int64{
		label(from.ID, "INBOX", "INBOX", "system"), label(from.ID, "UNREAD", "UNREAD", "system"),
		label(from.ID, "Label_9", "Receipts", "user"),
	}))
	liveInbox := label(into.ID, "INBOX", "INBOX", "system")
	liveUnread := label(into.ID, "UNREAD", "UNREAD", "system")
	projects := label(into.ID, "Label_1", "Projects", "user")
	require.NoError(st.AddMessageLabels(t.Context(), survivor, []int64{projects}))
	inbox, read := providerMailboxState(t, st, survivor)
	require.Equal("outside", inbox)
	require.Equal("read", read)

	result, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
	require.NoError(err)
	require.Equal(int64(1), result.DuplicatesHidden)

	inbox, read = providerMailboxState(t, st, survivor)
	assert.Equal("outside", inbox, "historical Inbox is not the destination's Inbox")
	assert.Equal("read", read)
	assert.Equal([]string{"Projects", "Receipts"}, mailboxLabelNames(t, st, survivor), "other labels still copy to the survivor")
	assert.Equal([]string{"INBOX", "Receipts", "UNREAD"}, mailboxLabelNames(t, st, historical), "the hidden duplicate keeps its history")
	var historyInbox, historyUnread int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT
		SUM(CASE WHEN label_id = ? THEN 1 ELSE 0 END), SUM(CASE WHEN label_id = ? THEN 1 ELSE 0 END)
		FROM message_labels WHERE message_id = ?`), liveInbox, liveUnread, historical).Scan(&historyInbox, &historyUnread))
	assert.Equal(int64(1), historyInbox)
	assert.Equal(int64(1), historyUnread)
	var recordedSurvivor int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT survivor_message_id FROM source_merge_messages WHERE message_id = ?`), historical).Scan(&recordedSurvivor))
	assert.Equal(survivor, recordedSurvivor)
}

// mailboxLabelNames lists a message's label names in order.
func mailboxLabelNames(t *testing.T, st *store.Store, id int64) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT l.name FROM message_labels ml JOIN labels l ON l.id = ml.label_id WHERE ml.message_id = ? ORDER BY l.name`), id)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

func setRFC822ID(t *testing.T, st *store.Store, id int64, rfc822ID string) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), rfc822ID, id)
	require.NoError(t, err)
}

// Deduplication, like a source merge, leaves a live Gmail survivor's Inbox and
// Unread state to its own labels, whether the hidden copy is another live
// copy in the same account or merged history that Gmail later delivered again.
func TestDedupKeepsLiveGmailSurvivorMailboxState(t *testing.T) {
	for _, history := range []bool{false, true} {
		t.Run(map[bool]string{false: "same account", true: "merged history"}[history], func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			live, err := st.GetOrCreateSource("gmail", "live@example.test")
			require.NoError(err)
			hiddenSource := live.ID
			if history {
				from, err := st.GetOrCreateSource("gmail", "history@example.test")
				require.NoError(err)
				hiddenSource = from.ID
			}
			label := func(source int64, providerID, name, kind string) int64 {
				id, err := st.EnsureLabel(t.Context(), source, providerID, name, kind)
				require.NoError(err)
				return id
			}
			hidden := storetest.EmailMergeMessage(t, st, hiddenSource, "copy-a", []string{"recipient@example.test"}, true)
			setRFC822ID(t, st, hidden, "duplicate@example.test")
			require.NoError(st.AddMessageLabels(t.Context(), hidden, []int64{
				label(hiddenSource, "INBOX", "INBOX", "system"), label(hiddenSource, "UNREAD", "UNREAD", "system"),
				label(hiddenSource, "Label_9", "Receipts", "user"),
			}))
			label(live.ID, "INBOX", "INBOX", "system")
			label(live.ID, "UNREAD", "UNREAD", "system")
			projects := label(live.ID, "Label_1", "Projects", "user")
			if history {
				_, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: hiddenSource, IntoSourceID: live.ID})
				require.NoError(err)
			}
			// Gmail delivers the same mail to the live account, read and archived.
			survivor := storetest.EmailMergeMessage(t, st, live.ID, "copy-b", []string{"recipient@example.test"}, true)
			setRFC822ID(t, st, survivor, "duplicate@example.test")
			require.NoError(st.AddMessageLabels(t.Context(), survivor, []int64{projects}))
			groups, err := st.FindDuplicatesByRFC822ID(t.Context(), live.ID)
			require.NoError(err)
			require.Len(groups, 1)
			preserved, err := st.DuplicateMergePreservesHistoryContext(t.Context(), survivor, []int64{hidden})
			require.NoError(err)
			require.True(preserved)

			result, err := st.MergeDuplicates(t.Context(), survivor, []int64{hidden}, "batch-1")
			require.NoError(err)
			assert.Equal(1, result.LabelsTransferred)
			inbox, read := providerMailboxState(t, st, survivor)
			assert.Equal("outside", inbox)
			assert.Equal("read", read)
			assert.Equal([]string{"Projects", "Receipts"}, mailboxLabelNames(t, st, survivor))
			assert.Equal([]string{"INBOX", "Receipts", "UNREAD"}, mailboxLabelNames(t, st, hidden), "the hidden copy keeps its labels")
		})
	}
}

// A Gmail message is observed only through its own account's provider
// labels. Labels from another account, or historical labels without a
// provider ID, do not make an unobserved message outside the Inbox and read.
func TestProviderMailboxGmailObservationNeedsOwnProviderLabels(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	gmail, err := st.GetOrCreateSource("gmail", "live@example.test")
	require.NoError(err)
	other, err := st.GetOrCreateSource("imap", "other@example.test")
	require.NoError(err)

	// Cross-source deduplication copies an IMAP label.
	crossSource := storetest.EmailMergeMessage(t, st, gmail.ID, "gmail-1", []string{"recipient@example.test"}, true)
	imapCopy := storetest.EmailMergeMessage(t, st, other.ID, "INBOX|1", []string{"recipient@example.test"}, true)
	setRFC822ID(t, st, crossSource, "cross@example.test")
	setRFC822ID(t, st, imapCopy, "cross@example.test")
	work, err := st.EnsureLabel(t.Context(), other.ID, "Work", "Work", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), imapCopy, []int64{work}))
	_, err = st.MergeDuplicates(t.Context(), crossSource, []int64{imapCopy}, "batch-1")
	require.NoError(err)
	assert.Equal([]string{"Work"}, mailboxLabelNames(t, st, crossSource))
	inbox, read := providerMailboxState(t, st, crossSource)
	assert.Equal("unknown", inbox, "another source's label is not a Gmail observation")
	assert.Equal("unknown", read)

	// A label stored with an empty provider ID is not a provider label either.
	unnamed := mailboxMergeMessage(t, st, gmail.ID, "gmail-3")
	var empty int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO labels (source_id, source_label_id, name, label_type) VALUES (?, '', 'Imported', 'user') RETURNING id`), gmail.ID).Scan(&empty))
	require.NoError(st.AddMessageLabels(t.Context(), unnamed, []int64{empty}))
	inbox, read = providerMailboxState(t, st, unnamed)
	assert.Equal("unknown", inbox, "a label without a provider ID is not a Gmail observation")
	assert.Equal("unknown", read)

	// A source merge moves a history label that has no destination
	// counterpart, so it loses its provider ID.
	st = testutil.NewTestStore(t)
	gmail, err = st.GetOrCreateSource("gmail", "live@example.test")
	require.NoError(err)
	history, err := st.GetOrCreateSource("gmail", "history@example.test")
	require.NoError(err)
	merged := storetest.EmailMergeMessage(t, st, gmail.ID, "gmail-2", []string{"recipient@example.test"}, true)
	historical := storetest.EmailMergeMessage(t, st, history.ID, "history-2", []string{"recipient@example.test"}, true)
	setRFC822ID(t, st, merged, "merged@example.test")
	setRFC822ID(t, st, historical, "merged@example.test")
	receipts, err := st.EnsureLabel(t.Context(), history.ID, "Label_9", "Receipts", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), historical, []int64{receipts}))
	result, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: history.ID, IntoSourceID: gmail.ID})
	require.NoError(err)
	require.Equal(int64(1), result.DuplicatesHidden)
	assert.Equal([]string{"Receipts"}, mailboxLabelNames(t, st, merged))
	inbox, read = providerMailboxState(t, st, merged)
	assert.Equal("unknown", inbox, "a history label without a provider ID is not a Gmail observation")
	assert.Equal("unknown", read)
}

// A provider can adopt a retained label without renaming it or touching its
// messages. Changes to what Gmail state reads from a label reach the cache
// journal, and display-name changes do not.
func TestLabelProviderStateChangesReachTheCacheJournal(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, src, id := tagFixture(t, "gmail", "provider-1")
	skipCacheJournalOnPostgres(t, st)
	var retained int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`INSERT INTO labels (source_id, name, label_type) VALUES (?, 'Receipts', 'user') RETURNING id`), src.ID).Scan(&retained))
	require.NoError(st.AddMessageLabels(t.Context(), id, []int64{retained}))
	journaled := func() int {
		t.Helper()
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'mailbox_state' AND message_id = 0`).Scan(&count))
		return count
	}

	before := journaled()
	inbox, _ := providerMailboxState(t, st, id)
	require.Equal("unknown", inbox)
	_, err := st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{"Label_42": {Name: "Receipts", Type: "user"}})
	require.NoError(err)
	var adopted int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM labels WHERE source_label_id = 'Label_42'`).Scan(&adopted))
	require.Equal(retained, adopted, "the sync adopts the retained row in place")
	inbox, read := providerMailboxState(t, st, id)
	assert.Equal("outside", inbox)
	assert.Equal("read", read)
	assert.Equal(before+1, journaled(), "adoption changes the message's state")

	before = journaled()
	_, err = st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{"Label_42": {Name: "Receipts 2026", Type: "user"}})
	require.NoError(err)
	assert.Equal(before, journaled(), "a display-name change leaves the state alone")
	_, err = st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{"Label_42": {Name: "Receipts 2026", Type: "system"}})
	require.NoError(err)
	assert.Equal(before+1, journaled(), "a type change can change the state")
}

// An archive from before the trigger gains it when its schema is upgraded.
func TestLabelProviderStateTriggerUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, src, _ := tagFixture(t, "gmail", "provider-1")
	skipCacheJournalOnPostgres(t, st)
	_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER trg_cache_label_provider_state_update`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value = '54' WHERE key = 'schema_version'`)
	require.NoError(err)
	require.NoError(st.InitSchema())
	version, err := st.SchemaVersionContext(t.Context())
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)
	var installed int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'trg_cache_label_provider_state_update'`).Scan(&installed))
	assert.Equal(1, installed)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO labels (source_id, name, label_type) VALUES (?, 'Receipts', 'user')`), src.ID)
	require.NoError(err)
	_, err = st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{"Label_42": {Name: "Receipts", Type: "user"}})
	require.NoError(err)
	var journaled int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'mailbox_state' AND message_id = 0`).Scan(&journaled))
	assert.Equal(1, journaled)
}
