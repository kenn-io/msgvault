//go:build cgo

package importer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func TestMailImportCancelDuringBatchLookup(t *testing.T) {
	for _, tc := range []struct {
		name, kind, table, lookup string
		fail                      bool
	}{
		{"mbox raw cancellation", "mbox", "message_raw", "MessageExistsWithRawBatchContext", false},
		{"pst raw cancellation", "pst", "message_raw", "MessageExistsWithRawBatchContext", false},
		{"mbox existence cancellation", "mbox", "messages", "MessageExistsBatchContext", false},
		{"pst existence cancellation", "pst", "messages", "MessageExistsBatchContext", false},
		{"mbox database failure", "mbox", "message_raw", "MessageExistsWithRawBatchContext", true},
		{"pst database failure", "pst", "message_raw", "MessageExistsWithRawBatchContext", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, dir := openTestStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var reached atomic.Bool
			st.DB().SetMaxOpenConns(1)
			conn, err := st.DB().Conn(t.Context())
			require.NoError(t, err)
			require.NoError(t, conn.Raw(func(raw any) error {
				connection, ok := raw.(*sqlite3.SQLiteConn)
				require.True(t, ok)
				connection.RegisterAuthorizer(func(action int, table, _, _ string) int {
					if action == sqlite3.SQLITE_READ && table == tc.table {
						var pcs [64]uintptr
						frames := runtime.CallersFrames(pcs[:runtime.Callers(0, pcs[:])])
						for {
							frame, more := frames.Next()
							if strings.HasSuffix(frame.Function, ".(*Store)."+tc.lookup) && reached.CompareAndSwap(false, true) {
								if tc.fail {
									return sqlite3.SQLITE_DENY
								}
								cancel()
							}
							if !more {
								break
							}
						}
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}))
			require.NoError(t, conn.Close())
			if tc.kind == "mbox" {
				path := filepath.Join(dir, "first.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: First\n\nBody\n"), 0o600))
				summary, err := ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.com"})
				require.NoError(t, err)
				require.True(t, reached.Load())
				if tc.fail {
					require.Positive(t, summary.Errors)
				} else {
					require.Zero(t, summary.Errors)
					require.False(t, summary.HardErrors)
				}
			} else {
				path, err := filepath.Abs("../pst/testdata/support.pst")
				require.NoError(t, err)
				summary, err := importPstWithBatchSize(ctx, st, path, PstImportOptions{Identifier: "owner@example.com"}, 1)
				require.NoError(t, err)
				require.True(t, reached.Load())
				if tc.fail {
					require.Positive(t, summary.Errors)
				} else {
					require.Zero(t, summary.Errors)
					require.False(t, summary.HardErrors)
				}
			}
		})
	}
}
