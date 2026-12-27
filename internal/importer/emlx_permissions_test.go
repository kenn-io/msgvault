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
			run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
			require.NoError(err)
			assert.Equal(int64(1), run.ErrorsCount)
			items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, "error", 10)
			require.NoError(err)
			require.Len(items, 1)
			assert.Contains(items[0].ErrorMessage, blocked)
		})
	}
}

func TestImportEmlxDir_DiscoveryErrorsOnResume(t *testing.T) {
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
	assert.Equal(int64(1), first.Errors)

	resumed, err := ImportEmlxDir(t.Context(), st, root, opts)
	require.NoError(err)
	require.NotNil(resumed)
	assert.True(resumed.WasResumed)
	assert.Equal(int64(1), resumed.MessagesAdded)
	assert.Equal(int64(1), resumed.Errors)
	run, err := st.GetLatestSyncContext(t.Context(), resumed.SourceID, 0)
	require.NoError(err)
	assert.Equal(int64(1), run.ErrorsCount)
}
