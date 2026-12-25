package cmd

import (
	"database/sql"
	"net"
	"strconv"
	"testing"

	imapv2 "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/testutil"
)

// An IMAP draft removed from the server loses its Drafts records. The next
// sync's retry of pending invitations must still treat it as never sent.
func TestIMAPDiscardedDraftInvitationStaysOffCalendar(t *testing.T) {
	invite := []byte("Message-ID: <draft-invite@example.com>\r\nFrom: organizer@example.com\r\nTo: guest@example.org\r\n" +
		"Subject: Tour\r\nMIME-Version: 1.0\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\n" +
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:tour@example.com\r\n" +
		"DTSTART:20270302T120000Z\r\nORGANIZER:mailto:organizer@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")

	for _, tc := range []struct {
		name string
		sent bool
		want int
	}{
		{name: "discarded", want: 0},
		{name: "sent then removed", sent: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
				map[string]int{"Drafts": 0, "Sent": 0, "INBOX": 0},
				map[string][]imapv2.MailboxAttr{
					"Drafts": {imapv2.MailboxAttrDrafts},
					"Sent":   {imapv2.MailboxAttrSent},
				})
			host, portText, err := net.SplitHostPort(addr)
			require.NoError(err)
			port, err := strconv.Atoi(portText)
			require.NoError(err)
			home := t.TempDir()
			cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			server := &imaplib.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}
			serverJSON, err := server.ToJSON()
			require.NoError(err)
			require.NoError(imaplib.SaveCredentials(cfg.TokensDir(), server.Identifier(), testutil.IMAPTestPassword))
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource(sourceTypeIMAP, server.Identifier())
			require.NoError(err)
			src.SyncConfig = sql.NullString{String: serverJSON, Valid: true}
			sync := func() {
				summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
				require.NoError(err)
				require.Zero(summary.Errors)
			}
			count := func(query string) (n int) {
				require.NoError(st.DB().QueryRowContext(t.Context(), query).Scan(&n))
				return n
			}
			const events = `SELECT COUNT(*) FROM messages WHERE message_type = 'calendar_event'`

			testutil.AppendIMAPRawMessage(t, user, "Drafts", invite)
			sync()
			require.Zero(count(events), "a live draft is not an invitation")
			require.Equal(1, count(`SELECT COUNT(*) FROM messages WHERE draft_authored`))

			testutil.ExpungeIMAPMessage(t, addr, "Drafts", imapv2.UID(1))
			if tc.sent {
				testutil.AppendIMAPRawMessage(t, user, "Sent", invite)
				sync()
				testutil.ExpungeIMAPMessage(t, addr, "Sent", imapv2.UID(1))
			}
			sync() // records the removal
			require.Equal(1, count(`SELECT COUNT(*) FROM messages
				WHERE message_type = 'email' AND deleted_from_source_at IS NOT NULL`))
			sync() // retries pending invitations before reading the mailbox

			assert.Equal(t, tc.want, count(events))
		})
	}
}
