package imapsync

import (
	"fmt"
	"log/slog"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/imaptest"
)

func TestIMAPLegacyMessageIDFullSyncPersistsMemberships(t *testing.T) {
	malformed := []string{"<<a@x.example>>", "< a@x.example >", "<>", "<a@x.example> <b@x.example>"}
	for _, tc := range []struct {
		folder  string
		attrs   map[string][]imapapi.MailboxAttr
		rows    int
		headers []string
	}{
		{"All Mail", map[string][]imapapi.MailboxAttr{"All Mail": {imapapi.MailboxAttrAll}}, 1, []string{"123456789", "<[legacy-token==@example.test]>"}},
		// A rejected ID cannot claim the row the INBOX import made.
		{"All Mail", map[string][]imapapi.MailboxAttr{"All Mail": {imapapi.MailboxAttrAll}}, 2, malformed},
		{"Archive", nil, 2, malformed},
	} {
		for _, header := range tc.headers {
			t.Run(tc.folder+"/"+header, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
					map[string]int{tc.folder: 0, "INBOX": 0},
					tc.attrs,
				)
				raw := []byte(fmt.Sprintf("From: sender@example.test\r\nTo: recipient@example.test\r\n"+
					"Date: Mon, 1 Jan 2024 00:00:00 +0000\r\nMessage-ID: %s\r\n"+
					"Subject: Synthetic legacy identifier\r\n\r\nSynthetic body.\r\n", header))
				for _, mailbox := range []string{tc.folder, "INBOX"} {
					testutil.AppendIMAPRawMessage(t, user, mailbox, raw)
				}
				st := testutil.NewTestStore(t)
				source, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://legacy@example.test")
				require.NoError(err)
				initial := newScriptedRFC7162Client(t, addr, imaplib.WithFolderFilter([]string{"INBOX"}, nil))
				initialOptions := msgsync.DefaultOptions()
				initialOptions.SourceType = sourceTypeIMAP
				initialSummary, err := newTestSyncer(initial, st, initialOptions,
					config.NewDefaultConfig()).Full(t.Context(), source.Identifier)
				require.NoError(err)
				require.Zero(initialSummary.Errors)
				require.NoError(initial.Close())

				// After a filtered import, both a full scan and a repeated refresh must
				// publish the same two mailbox memberships.
				for attempt := range 2 {
					client := newScriptedRFC7162Client(t, addr, FolderStateOptions(st, source, true, config.NewDefaultConfig(), slog.New(slog.DiscardHandler))...)
					options := msgsync.DefaultOptions()
					options.SourceType = sourceTypeIMAP
					options.NoResume = true
					summary, err := newTestSyncer(client, st, options,
						config.NewDefaultConfig()).
						FullWithFinalizer(t.Context(), source, func(summary *gmail.SyncSummary) error {
							return SaveFolderStates(t.Context(), st, source, client, summary, 0)
						})
					require.NoError(err, "sync attempt %d", attempt+1)
					require.Zero(summary.Errors)
					assert.Equal(2, imaptest.MembershipRowCount(t, st, source.ID))

					var count int
					require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
						`SELECT COUNT(*) FROM messages WHERE source_id = ?`), source.ID).Scan(&count))
					assert.Equal(tc.rows, count)
					var folderID, inboxID int64
					for mailbox, target := range map[string]*int64{tc.folder: &folderID, "INBOX": &inboxID} {
						require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
							`SELECT message_id FROM imap_message_memberships WHERE source_id = ? AND mailbox = ? AND uid = 1`,
						), source.ID, mailbox).Scan(target))
					}
					if tc.attrs != nil {
						assert.Equal(folderID, inboxID)
					} else {
						assert.NotEqual(folderID, inboxID)
					}
					storedRaw, err := st.GetMessageRaw(folderID)
					require.NoError(err)
					assert.Equal(raw, storedRaw)
					states, err := loadFolderStates(st, source.ID)
					require.NoError(err)
					assert.Len(states, 2)
					require.NoError(client.Close())
				}
			})
		}
	}
}
