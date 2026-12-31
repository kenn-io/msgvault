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

// archivedIMAPMail returns the original of every archived email by its folder
// and UID, and which archived email each saved folder entry belongs to.
func archivedIMAPMail(t *testing.T, st *store.Store) (originals, locations map[string]string) {
	t.Helper()
	originals, locations = map[string]string{}, map[string]string{}
	for _, query := range []struct {
		sql string
		to  map[string]string
	}{
		{`SELECT source_message_id, id FROM messages`, originals},
		{`SELECT mailbox || '|' || uid, message_id FROM imap_message_memberships`, locations},
	} {
		rows, err := st.DB().QueryContext(t.Context(), query.sql)
		require.NoError(t, err)
		ids := map[string]int64{}
		for rows.Next() {
			var key string
			var id int64
			require.NoError(t, rows.Scan(&key, &id))
			ids[key] = id
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		for key, id := range ids {
			raw, err := st.GetMessageRawContext(t.Context(), id)
			require.NoError(t, err)
			query.to[key] = string(raw)
		}
	}
	return originals, locations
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

			originals, locations := archivedIMAPMail(t, st)
			assert.Equal(t, tc.want, originals)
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
