//go:build cgo

package importer

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestMailCancelCheckpointFailure(t *testing.T) {
	for _, kind := range []string{"mbox", "pst"} {
		t.Run(kind, func(t *testing.T) {
			st, dir := openTestStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ingest := func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
				_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_cancel_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs BEGIN SELECT RAISE(FAIL, 'checkpoint unavailable'); END`)
				require.NoError(t, err)
				cancel()
				return context.Canceled
			}
			var err error
			if kind == "mbox" {
				path := filepath.Join(dir, "first.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: First\n\nBody\n"), 0o600))
				_, err = ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.com", IngestFunc: func(ctx context.Context, st *store.Store, id int64, ident, dir string, labels []int64, msgID, hash string, _ *mbox.Message, log *slog.Logger) error {
					return ingest(ctx, st, id, ident, dir, labels, msgID, hash, nil, time.Time{}, log)
				}})
			} else {
				path, pathErr := filepath.Abs("../pst/testdata/support.pst")
				require.NoError(t, pathErr)
				_, err = importPstWithBatchSize(ctx, st, path, PstImportOptions{Identifier: "owner@example.com", IngestFunc: ingest}, 1)
			}
			require.ErrorContains(t, err, "save cancellation checkpoint")
			require.ErrorContains(t, err, "checkpoint unavailable")
		})
	}
}
