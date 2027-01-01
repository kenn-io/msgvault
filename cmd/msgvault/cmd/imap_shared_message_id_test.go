package cmd

import (
	"testing"

	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/imaptest"
)

const (
	mondayScan  = "Message-ID: <scan@example.test>\r\nDate: Mon, 07 Dec 2026 09:00:00 +0000\r\nFrom: scanner@example.test\r\nTo: user@example.com\r\nSubject: Scan\r\n\r\nInvoice from Monday\r\n"
	tuesdayScan = "Message-ID: <scan@example.test>\r\nDate: Tue, 08 Dec 2026 09:00:00 +0000\r\nFrom: scanner@example.test\r\nTo: user@example.com\r\nSubject: Scan\r\n\r\nContract of Tuesday\r\n"
)

// originalsByLocation returns the original email for each location and message ID
// that query selects.
func originalsByLocation(t *testing.T, st *store.Store, query string) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	ids := map[string]int64{}
	for rows.Next() {
		var location string
		var id int64
		require.NoError(t, rows.Scan(&location, &id))
		ids[location] = id
	}
	require.NoError(t, rows.Err())
	originals := map[string]string{}
	for location, id := range ids {
		raw, err := st.GetMessageRawContext(t.Context(), id)
		require.NoError(t, err)
		originals[location] = string(raw)
	}
	return originals
}

func TestScheduledIMAPSyncEmailsSharingMessageID(t *testing.T) {
	const received = "Received: from relay.example.test\r\n"
	type mail map[string]string // folder to email
	for _, tc := range []struct {
		name          string
		first, second mail
		expungeFirst  bool // removes INBOX|1 before the second sync
		want          map[string]string
	}{
		{
			name:  "different emails in one sync",
			first: mail{"INBOX": mondayScan, "Archive": tuesdayScan},
			want:  map[string]string{"INBOX|1": mondayScan, "Archive|1": tuesdayScan},
		},
		{
			name:  "different email arrives later",
			first: mail{"INBOX": mondayScan}, second: mail{"Archive": tuesdayScan},
			want: map[string]string{"INBOX|1": mondayScan, "Archive|1": tuesdayScan},
		},
		{
			name:  "different email arrives after the first is deleted",
			first: mail{"INBOX": mondayScan}, second: mail{"Archive": tuesdayScan}, expungeFirst: true,
			want: map[string]string{"INBOX|1": mondayScan, "Archive|1": tuesdayScan},
		},
		{
			name:  "copy in another folder",
			first: mail{"INBOX": mondayScan}, second: mail{"Archive": mondayScan},
			want: map[string]string{"INBOX|1": mondayScan},
		},
		{
			name:  "copy with other delivery headers",
			first: mail{"INBOX": mondayScan}, second: mail{"Archive": received + mondayScan},
			want: map[string]string{"INBOX|1": mondayScan},
		},
		{
			name:  "moved email",
			first: mail{"INBOX": mondayScan}, second: mail{"Archive": mondayScan}, expungeFirst: true,
			want: map[string]string{"Archive|1": mondayScan},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0, "Archive": 0})
			st, src, _, ctx := scheduledIMAPSyncFixture(t, addr)
			sync := func() {
				t.Helper()
				summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
				require.NoError(t, err)
				require.Zero(t, summary.Errors)
			}
			deliver := func(user *imapmemserver.User, mails mail) {
				for folder, raw := range mails {
					testutil.AppendIMAPRawMessage(t, user, folder, []byte(raw))
				}
			}
			deliver(user, tc.first)
			sync()
			if tc.expungeFirst {
				testutil.ExpungeIMAPMessage(t, addr, "INBOX", 1)
			}
			deliver(user, tc.second)
			sync()
			sync()

			assert.Equal(t, tc.want, originalsByLocation(t, st, `SELECT source_message_id, id FROM messages`))
			locations := originalsByLocation(t, st, `SELECT mailbox || '|' || uid, message_id FROM imap_message_memberships`)
			for folder := range tc.want {
				if folder == "INBOX|1" && tc.expungeFirst {
					assert.NotContains(t, locations, folder)
					continue
				}
				assert.Equal(t, tc.want[folder], locations[folder])
			}
		})
	}
}

// A copy belongs to the email that it repeats, not to another one with its
// Message-ID. Otherwise deleting one place of an email marks it as deleted.
func TestScheduledIMAPSyncLinksCopiesToTheirEmail(t *testing.T) {
	const forwarded = "Received: from relay.example.test\r\n" + tuesdayScan
	copies := map[string]string{"Backup": tuesdayScan, "Projects": tuesdayScan, "Shared": forwarded, "Travel": mondayScan}
	for _, later := range []bool{false, true} {
		t.Run(map[bool]string{false: "same sync", true: "later sync"}[later], func(t *testing.T) {
			addr, user := testutil.StartIMAPMemServer(t, map[string]int{
				"Archive": 0, "Backup": 0, "INBOX": 0, "Projects": 0, "Shared": 0, "Travel": 0,
			})
			st, src, _, ctx := scheduledIMAPSyncFixture(t, addr)
			sync := func() {
				t.Helper()
				summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
				require.NoError(t, err)
				require.Zero(t, summary.Errors)
			}
			deliver := func(folder, raw string) { testutil.AppendIMAPRawMessage(t, user, folder, []byte(raw)) }
			deliver("INBOX", mondayScan)
			if later {
				sync()
			}
			deliver("Archive", tuesdayScan)
			if later {
				sync()
			}
			for folder, raw := range copies {
				deliver(folder, raw)
			}
			sync()

			locations := func() map[string]string {
				return originalsByLocation(t, st, `SELECT mailbox || '|' || uid, message_id FROM imap_message_memberships`)
			}
			want := map[string]string{
				"INBOX|1": mondayScan, "Travel|1": mondayScan,
				"Archive|1": tuesdayScan, "Backup|1": tuesdayScan, "Projects|1": tuesdayScan, "Shared|1": tuesdayScan,
			}
			assert.Equal(t, want, locations())

			testutil.ExpungeIMAPMessage(t, addr, "Archive", 1)
			testutil.ExpungeIMAPMessage(t, addr, "INBOX", 1)
			sync()
			delete(want, "Archive|1")
			delete(want, "INBOX|1")
			assert.Equal(t, want, locations())
			assert.Len(t, originalsByLocation(t, st, `SELECT source_message_id, id FROM messages`), 2)
			assert.Zero(t, imaptest.TombstonedMessageCount(t, st, src.ID))
		})
	}
}

func TestScheduledIMAPSyncMalformedMessageID(t *testing.T) {
	for _, id := range []string{
		"<<scan@example.test>>", "<scan@example.test", "<a@example.test> <b@example.test>", "<scan@example.test>x",
	} {
		t.Run(id, func(t *testing.T) {
			addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0, "Archive": 0})
			st, src, _, ctx := scheduledIMAPSyncFixture(t, addr)
			raw := []byte("Message-ID: " + id + "\r\nFrom: sender@example.test\r\nSubject: Odd\r\n\r\nbody\r\n")
			testutil.AppendIMAPRawMessage(t, user, "INBOX", raw)
			testutil.AppendIMAPRawMessage(t, user, "Archive", raw)
			for range 2 {
				summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
				require.NoError(t, err)
				require.Zero(t, summary.Errors)
			}
			assert.Equal(t, 2, imaptest.MembershipRowCount(t, st, src.ID))
			summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
			require.NoError(t, err)
			assert.Zero(t, summary.MessagesFound, "saved folder state should leave nothing to list")
		})
	}
}
