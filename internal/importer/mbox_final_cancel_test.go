//go:build cgo

package importer

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMboxCancelAfterLastMessage(t *testing.T) {
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From alice@example.com Mon Jan 1 00:00:00 2024\nFrom: alice@example.com\nTo: bob@example.com\nSubject: Message\n\nBody\n"), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	summary, err := ImportMbox(ctx, st, path, MboxImportOptions{
		Identifier: "bob@example.com",
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
			if err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log); err != nil {
				return err
			}
			cancel()
			return nil
		},
	})
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, store.SyncStatusCancelled, run.Status)
}
