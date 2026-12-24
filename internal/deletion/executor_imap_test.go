package deletion

import (
	"net"
	"strconv"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func imapMailboxStatus(t *testing.T, user *imapmemserver.User, mailbox string) *imapapi.StatusData {
	t.Helper()
	status, err := user.Status(mailbox, &imapapi.StatusOptions{NumMessages: true, UIDValidity: true})
	require.NoError(t, err)
	return status
}

func TestExecutorRefusesRenumberedIMAPMailbox(t *testing.T) {
	for _, tc := range []struct {
		name          string
		beforeExecute func(*testing.T, *imapmemserver.User)
		dropBinding   bool
		wantInbox     uint32
		wantTrash     uint32
		wantStatus    Status
	}{
		{name: "unchanged mailbox", wantTrash: 1, wantStatus: StatusCompleted},
		{
			name: "mailbox recreated with another message",
			beforeExecute: func(t *testing.T, user *imapmemserver.User) {
				t.Helper()
				require.NoError(t, user.Delete("INBOX"))
				require.NoError(t, user.Create("INBOX", nil))
				testutil.AppendIMAPMessage(t, user, "INBOX")
			},
			wantInbox: 1, wantStatus: StatusFailed,
		},
		{name: "batch staged without mailbox state", dropBinding: true, wantInbox: 1, wantStatus: StatusFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			ctx := NewTestContext(t)
			addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1, "Trash": 0})
			source, err := ctx.Store.GetOrCreateSource("imap", "user@example.test")
			require.NoError(err)
			conversationID, err := ctx.Store.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
			require.NoError(err)
			_, err = ctx.Store.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: conversationID, SourceMessageID: "INBOX|1", MessageType: "email",
			})
			require.NoError(err)
			uidValidity := imapMailboxStatus(t, user, "INBOX").UIDValidity
			require.NoError(ctx.Store.ApplyIMAPMailboxDeltas(source.ID, []store.IMAPMailboxDelta{{
				Mailbox:     "INBOX",
				State:       store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: uidValidity, UIDNext: 2},
				Memberships: []store.IMAPMembershipObservation{{Mailbox: "INBOX", UIDValidity: uidValidity, UID: 1, SourceMessageID: "INBOX|1"}},
			}}))

			manifest := NewManifestForSource("batch", []string{"INBOX|1"},
				SourceReference{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier})
			require.NoError(manifest.BindMailboxes(t.Context(), ctx.Store))
			if tc.dropBinding {
				manifest.MailboxUIDValidity = nil
			}
			require.NoError(ctx.Mgr.SaveManifest(manifest))
			if tc.beforeExecute != nil {
				tc.beforeExecute(t, user)
			}

			host, portText, err := net.SplitHostPort(addr)
			require.NoError(err)
			port, err := strconv.Atoi(portText)
			require.NoError(err)
			client := imap.NewClient(&imap.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}, testutil.IMAPTestPassword)
			t.Cleanup(func() { _ = client.Close() })
			err = NewExecutor(ctx.Mgr, ctx.Store, client).Execute(t.Context(), manifest.ID, DefaultExecuteOptions())
			if tc.dropBinding {
				require.ErrorContains(err, "stage the messages again")
			} else {
				require.NoError(err)
			}

			_, status, err := ctx.Mgr.GetManifestWithStatus(manifest.ID)
			require.NoError(err)
			assert.Equal(tc.wantStatus, status)
			assert.Equal(tc.wantInbox, *imapMailboxStatus(t, user, "INBOX").NumMessages)
			assert.Equal(tc.wantTrash, *imapMailboxStatus(t, user, "Trash").NumMessages)
		})
	}
}

func TestBindMailboxesRequiresSyncedMessage(t *testing.T) {
	ctx := NewTestContext(t)
	source, err := ctx.Store.GetOrCreateSource("imap", "user@example.test")
	require.NoError(t, err)
	manifest := NewManifestForSource("batch", []string{"INBOX|7"},
		SourceReference{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier})
	manifest.MailboxUIDValidity = map[string]uint32{"INBOX": 5}
	require.ErrorIs(t, manifest.BindMailboxes(t.Context(), ctx.Store), store.ErrIMAPMembershipNotCurrent)
	assert.Nil(t, manifest.MailboxUIDValidity, "a caller cannot supply the mailbox state")
}
