package imap

import (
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
