//go:build cgo

package importer

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestMailImport_LookupCancellation(t *testing.T) {
	type lookupMode struct {
		name       string
		failFirst  bool
		cancelRead int
	}
	for _, kind := range []string{"mbox", "pst"} {
		modes := []lookupMode{
			{"first lookup", false, 1},
			{"second lookup after failure", true, 0},
		}
		if kind == "mbox" {
			modes = append(modes, lookupMode{"fallback after failure", true, 2})
		}
		for _, mode := range modes {
			t.Run(kind+"/"+mode.name, func(t *testing.T) {
				st, dir := openTestStore(t)
				path := filepath.Join(dir, "mail.mbox")
				if kind == "mbox" {
					require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
					src, err := st.GetOrCreateSource("mbox", "owner@example.test")
					require.NoError(t, err)
					id, err := st.StartSync(src.ID, "import-mbox")
					require.NoError(t, err)
					require.NoError(t, saveMboxCheckpoint(st, id, path, path, &store.Checkpoint{}))
					require.NoError(t, st.FailSync(id, "interrupted"))
				} else {
					path = filepath.Join(pstTestdataDir, "support.pst")
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				st.DB().SetMaxOpenConns(1)
				conn, err := st.DB().Conn(t.Context())
				require.NoError(t, err)
				reads := 0
				lookup := false
				require.NoError(t, conn.Raw(func(raw any) error {
					c, ok := raw.(*sqlite3.SQLiteConn)
					require.True(t, ok)
					c.RegisterAuthorizer(func(action int, table, column, _ string) int {
						// The lookup reads messages.source_message_id before joining message_raw;
						// earlier archive maintenance also reads message_raw.
						if action == sqlite3.SQLITE_SELECT {
							lookup = false
						} else if action == sqlite3.SQLITE_READ && table == "messages" && column == "source_message_id" {
							lookup = true
						}
						if lookup && action == sqlite3.SQLITE_READ && table == "message_raw" && column == "message_id" {
							reads++
							if reads == 1 && mode.failFirst {
								return sqlite3.SQLITE_DENY
							}
							if reads == mode.cancelRead {
								cancel()
							}
						}
						return sqlite3.SQLITE_OK
					})
					return nil
				}))
				require.NoError(t, conn.Close())
				var logger *slog.Logger
				if mode.cancelRead == 0 {
					logger = slog.New(&cancelOnLogMessageHandler{msg: "existence check failed", cancel: cancel, next: slog.NewTextHandler(io.Discard, nil)}) //nolint:sloglint
				}
				var processed, errs int64
				var sourceID int64
				if kind == "mbox" {
					summary, err := ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.test", Logger: logger})
					require.NoError(t, err)
					processed, errs, sourceID = summary.MessagesProcessed, summary.Errors, summary.SourceID
				} else {
					summary, err := importPstWithBatchSize(ctx, st, path, PstImportOptions{Identifier: "owner@example.test", Logger: logger}, 2)
					require.NoError(t, err)
					processed, errs, sourceID = summary.MessagesProcessed, summary.Errors, summary.SourceID
				}
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Zero(t, processed)
				if !mode.failFirst {
					require.Zero(t, errs)
				} else {
					require.EqualValues(t, 1, errs)
				}
				run, err := st.GetLatestSync(sourceID)
				require.NoError(t, err)
				require.Zero(t, run.MessagesProcessed)
				require.Equal(t, errs, run.ErrorsCount)
				if !mode.failFirst {
					require.Contains(t, run.CursorBefore.String, `"cancelled":true`)
				} else {
					require.NotContains(t, run.CursorBefore.String, `"cancelled":true`)
				}
				if kind == "mbox" {
					resumed, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "owner@example.test"})
					require.NoError(t, err)
					require.Positive(t, resumed.MessagesProcessed)
				} else {
					resumed, err := ImportPst(t.Context(), st, path, PstImportOptions{Identifier: "owner@example.test"})
					require.NoError(t, err)
					require.True(t, resumed.WasResumed)
					require.Positive(t, resumed.MessagesProcessed)
				}
			})
		}
	}
}
