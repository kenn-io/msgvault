package importer

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportEmlxDir_DiscoveryPermissions(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "no readable mailboxes"
		if partial {
			name = "partial import"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Mail")
			blocked := filepath.Join(root, "Blocked.mbox", "Messages")
			require.NoError(os.MkdirAll(blocked, 0700))
			require.NoError(os.Chmod(blocked, 0))
			t.Cleanup(func() { require.NoError(os.Chmod(blocked, 0700)) })
			if _, err := os.ReadDir(blocked); err == nil {
				t.Skip("requires a user subject to filesystem permissions")
			}
			if partial {
				mkMailboxDir(t, filepath.Join(root, "Readable.mbox"), map[string][]byte{
					"1.emlx": email.NewMessage().From("user@example.com").
						To("other@example.com").Subject("Permission fixture").
						Body("Synthetic message.").Bytes(),
				})
			}
			var logs bytes.Buffer
			summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{
				Identifier: "user@example.com",
				Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
			})
			if !partial {
				require.ErrorIs(err, os.ErrPermission)
				assert.Nil(summary)
				return
			}
			require.NoError(err)
			require.NotNil(summary)
			assert.Equal(int64(1), summary.MessagesAdded)
			assert.Equal(int64(1), summary.Errors)
			assert.False(summary.HardErrors)
			assert.Contains(logs.String(), "WARN")
			assert.Contains(logs.String(), blocked)
			assert.Contains(logs.String(), "msgvault daemon restart")
			checkDiscoveryFailure(t, st, summary.SourceID, blocked)
		})
	}
}

func TestImportEmlxDir_DiscoveryErrorsOnResume(t *testing.T) {
	for _, initiallyDenied := range []bool{false, true} {
		name := "new denial on resume"
		if initiallyDenied {
			name = "repeated denial"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Mail")
			blocked := filepath.Join(root, "Blocked.mbox", "Messages")
			require.NoError(os.MkdirAll(blocked, 0700))
			t.Cleanup(func() { require.NoError(os.Chmod(blocked, 0700)) })
			deny := func() {
				t.Helper()
				require.NoError(os.Chmod(blocked, 0))
				if _, err := os.ReadDir(blocked); err == nil {
					t.Skip("requires a user subject to filesystem permissions")
				}
			}
			if initiallyDenied {
				deny()
			}
			mkMailboxDir(t, filepath.Join(root, "Readable.mbox"), map[string][]byte{
				"1.emlx": email.NewMessage().From("user@example.com").
					Subject("Resume fixture").Body("Synthetic message.").Bytes(),
			})
			opts := EmlxImportOptions{Identifier: "user@example.com"}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			first, err := ImportEmlxDir(ctx, st, root, opts)
			require.ErrorIs(err, context.Canceled)
			require.NotNil(first)
			var firstErrors int64
			if initiallyDenied {
				firstErrors = 1
			}
			assert.Equal(firstErrors, first.Errors)
			deny()

			resumed, err := ImportEmlxDir(t.Context(), st, root, opts)
			require.NoError(err)
			require.NotNil(resumed)
			assert.True(resumed.WasResumed)
			assert.Equal(int64(1), resumed.MessagesAdded)
			// The user sees one failure in this invocation, whether the same
			// path failed before or permissions changed during the interruption.
			assert.Equal(int64(1), resumed.Errors)
			checkDiscoveryFailure(t, st, resumed.SourceID, blocked)
		})
	}
}

func checkDiscoveryFailure(t *testing.T, st *store.Store, sourceID int64, blocked string) {
	t.Helper()
	run, err := st.GetLatestSyncContext(t.Context(), sourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), run.ErrorsCount)
	items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, "error", 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].ErrorMessage, blocked)
}

func TestImportEmlxDir_LabelFailure(t *testing.T) {
	st, root := openTestStore(t)
	mbox := filepath.Join(root, "Inbox.mbox")
	raw := email.NewMessage().Subject("Label fixture").Body("Good").Bytes()
	mkMailboxDir(t, mbox, map[string][]byte{"1.emlx": raw, "2.emlx": raw})
	_, err := st.DB().ExecContext(t.Context(), "CREATE TRIGGER fail_label BEFORE INSERT ON labels BEGIN SELECT RAISE(FAIL, 'label unavailable'); END")
	require.NoError(t, err)
	summary, err := ImportEmlxDir(t.Context(), st, root, EmlxImportOptions{Identifier: "owner@example.test"})
	require.NoError(t, err)
	assert.True(t, summary.HardErrors)
	assert.Equal(t, int64(2), summary.Errors)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, "error", 10)
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.ElementsMatch(t, []string{filepath.Join(mbox, "Messages", "1.emlx"), filepath.Join(mbox, "Messages", "2.emlx")}, []string{items[0].SourceMessageID, items[1].SourceMessageID})
}
