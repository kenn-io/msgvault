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

func TestIMAPRejectedMessageIDKeepsAllMailMessagesApart(t *testing.T) {
	for _, tc := range []struct {
		name, header, second string
		inbox                bool
	}{
		{"empty ID", "<>", "Second body.", false},
		{"nested brackets", "<<a@x.example>>", "Second body.", false},
		{"two IDs", "<a@x.example> <b@x.example>", "Second body.", false},
		{"identical bytes", "<>", "First body.", false},
		{"identical bytes imported from INBOX first", "<>", "First body.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
				map[string]int{"All Mail": 0, "INBOX": 0},
				map[string][]imapapi.MailboxAttr{"All Mail": {imapapi.MailboxAttrAll}},
			)
			var raws [][]byte
			for _, body := range []string{"First body.", tc.second} {
				raw := []byte(fmt.Sprintf("From: sender@example.test\r\nTo: recipient@example.test\r\n"+
					"Date: Mon, 1 Jan 2024 00:00:00 +0000\r\nMessage-ID: %s\r\n"+
					"Subject: Synthetic rejected identifier\r\n\r\n%s\r\n", tc.header, body))
				testutil.AppendIMAPRawMessage(t, user, "All Mail", raw)
				raws = append(raws, raw)
			}
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://rejected@example.test")
			require.NoError(err)
			options := msgsync.DefaultOptions()
			options.SourceType = sourceTypeIMAP
			if tc.inbox {
				testutil.AppendIMAPRawMessage(t, user, "INBOX", raws[0])
				initial := newScriptedRFC7162Client(t, addr, imaplib.WithFolderFilter([]string{"INBOX"}, nil))
				_, err := newTestSyncer(initial, st, options,
					config.NewDefaultConfig()).Full(t.Context(), source.Identifier)
				require.NoError(err)
				require.NoError(initial.Close())
				options.NoResume = true
			}
			client := newScriptedRFC7162Client(t, addr, FolderStateOptions(st, source, true, config.NewDefaultConfig(), slog.New(slog.DiscardHandler))...)
			summary, err := newTestSyncer(client, st, options,
				config.NewDefaultConfig()).
				FullWithFinalizer(t.Context(), source, func(summary *gmail.SyncSummary) error {
					return SaveFolderStates(t.Context(), st, source, client, summary, 0)
				})
			require.NoError(err)
			require.Zero(summary.Errors)
			require.NoError(client.Close())
			want := 2
			if tc.inbox {
				want = 3
			}
			assert.Equal(want, imaptest.MembershipRowCount(t, st, source.ID))

			ids := make([]int64, len(raws))
			for i, raw := range raws {
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
					`SELECT message_id FROM imap_message_memberships WHERE source_id = ? AND mailbox = ? AND uid = ?`,
				), source.ID, "All Mail", i+1).Scan(&ids[i]))
				stored, err := st.GetMessageRaw(ids[i])
				require.NoError(err)
				assert.Equal(raw, stored)
			}
			assert.NotEqual(ids[0], ids[1])
		})
	}
}
