package imap

import (
	"context"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestTrashMessageWithoutMove(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caps      []imapapi.Cap
		mailboxes map[string]int
		wantErr   string
		wantInbox uint32
	}{
		{"copies, then removes one message", []imapapi.Cap{imapapi.CapUIDPlus}, map[string]int{"INBOX": 2, "Trash": 0}, "", 1},
		{"keeps the message when the copy fails", []imapapi.Cap{imapapi.CapUIDPlus}, map[string]int{"INBOX": 2}, "COPY to", 2},
		{"refuses a server that cannot remove one message", nil, map[string]int{"INBOX": 2, "Trash": 0}, "neither MOVE nor UIDPLUS", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			caps := imapapi.CapSet{imapapi.CapIMAP4rev1: {}}
			for _, capability := range tc.caps {
				caps[capability] = struct{}{}
			}
			addr, user := testutil.StartIMAPMemServerForDrafts(t, testutil.IMAPDraftServerOptions{MessagesPerMailbox: tc.mailboxes, Caps: caps})
			options := &imapapi.StatusOptions{NumMessages: true, UIDValidity: true}
			before, err := user.Status("INBOX", options)
			require.NoError(err)
			client := newTestClient(t, addr)
			client.ExpectUIDValidity(map[string]uint32{"INBOX": before.UIDValidity})

			err = client.TrashMessage(t.Context(), "INBOX|1")
			if tc.wantErr == "" {
				require.NoError(err)
			} else {
				require.ErrorContains(err, tc.wantErr)
			}
			after, err := user.Status("INBOX", options)
			require.NoError(err)
			assert.Equal(t, tc.wantInbox, *after.NumMessages)
			if _, ok := tc.mailboxes["Trash"]; ok {
				trash, err := user.Status("Trash", options)
				require.NoError(err)
				assert.Equal(t, 2-tc.wantInbox, *trash.NumMessages)
			}
		})
	}
}

func TestRemovalOfAMessageThatLeftItsMailbox(t *testing.T) {
	for _, capability := range []imapapi.Cap{imapapi.CapMove, imapapi.CapUIDPlus} {
		for name, remove := range map[string]func(*Client, context.Context, string) error{
			"trash": (*Client).TrashMessage, "delete": (*Client).DeleteMessage,
		} {
			t.Run(string(capability)+" "+name, func(t *testing.T) {
				addr, user := testutil.StartIMAPMemServerForDrafts(t, testutil.IMAPDraftServerOptions{
					MessagesPerMailbox: map[string]int{"INBOX": 2, "Archive": 0, "Trash": 0},
					Caps:               imapapi.CapSet{imapapi.CapIMAP4rev1: {}, imapapi.CapUIDPlus: {}, capability: {}},
				})
				options := &imapapi.StatusOptions{NumMessages: true, UIDValidity: true}
				inbox, err := user.Status("INBOX", options)
				require.NoError(t, err)
				testutil.ExpungeIMAPMessage(t, addr, "INBOX", 1)
				client := newTestClient(t, addr)
				client.ExpectUIDValidity(map[string]uint32{"INBOX": inbox.UIDValidity})

				require.ErrorContains(t, remove(client, t.Context(), "INBOX|1"), "moved or already deleted")
				inbox, err = user.Status("INBOX", options)
				require.NoError(t, err)
				assert.EqualValues(t, 1, *inbox.NumMessages, "the other message stays")
				require.NoError(t, remove(client, t.Context(), "INBOX|2"))
				require.ErrorContains(t, remove(client, t.Context(), "INBOX|2"), "moved or already deleted", "the mailbox is empty now")
			})
		}
	}
}
