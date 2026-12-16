//go:build cgo

package importer

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMboxCancelAfterLastMessage(t *testing.T) {
	st, dir := openTestStore(t)
	var data strings.Builder
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(&data, "From alice@example.com Mon Jan 1 00:00:00 2024\nFrom: alice@example.com\nTo: bob@example.com\nSubject: Message %d\nMessage-ID: <%d@example.com>\n\nBody\n", i, i)
	}
	path := filepath.Join(dir, "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	calls := 0
	_, err := ImportMbox(ctx, st, path, MboxImportOptions{
		Identifier: "bob@example.com",
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
			if err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log); err != nil {
				return err
			}
			calls++
			if calls == 3 {
				cancel()
			}
			return nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY started_at DESC LIMIT 1`).Scan(&status))
	require.Equal(t, store.SyncStatusCancelled, status)
}
