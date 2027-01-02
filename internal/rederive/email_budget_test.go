//go:build cgo

package rederive

import (
	"context"
	"log/slog"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEmailRepairBudgetExpires(t *testing.T) {
	for _, phase := range []string{"read", "save", "exhausted"} {
		t.Run(phase, func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			src, err := st.GetOrCreateSource("mbox", "reader@example.net")
			require.NoError(t, err)
			var first, last int64
			if phase != "exhausted" {
				first = archiveEmail(t, st, src, "first", "old")
				last = archiveEmail(t, st, src, "last", "old")
			}
			ctx, cancel := context.WithCancelCause(jobctx.WithProgress(t.Context()))
			defer cancel(nil)
			st.DB().SetMaxOpenConns(1)
			conn, err := st.DB().Conn(t.Context())
			require.NoError(t, err)
			require.NoError(t, conn.Raw(func(raw any) error {
				driver, ok := sqliteutil.SQLiteConnection(raw)
				require.True(t, ok)
				if phase != "save" {
					driver.RegisterAuthorizer(func(action int, table, _, _ string) int {
						if action == sqlite3.SQLITE_READ && table == "message_raw" {
							cancel(jobctx.ErrRunBudgetExceeded)
						}
						return sqlite3.SQLITE_OK
					})
				} else {
					driver.RegisterUpdateHook(func(_ int, _, table string, _ int64) {
						if table == "message_bodies" {
							cancel(jobctx.ErrRunBudgetExceeded)
						}
					})
				}
				return nil
			}))
			require.NoError(t, conn.Close())

			logger := slog.New(slog.DiscardHandler)
			assert.Equal(t, phase == "exhausted", HealEmailText(ctx, logger, st, src))
			require.ErrorIs(t, context.Cause(ctx), jobctx.ErrRunBudgetExceeded)
			assert.True(t, jobctx.HasProgress(ctx))
			if phase == "exhausted" {
				assert.False(t, HealEmailText(t.Context(), logger, st, src))
				return
			}
			body, err := st.GetMessageBodyText(t.Context(), first)
			require.NoError(t, err)
			assert.Equal(t, "Heizkörper", body)
			body, err = st.GetMessageBodyText(t.Context(), last)
			require.NoError(t, err)
			assert.Equal(t, "old", body)
		})
	}
}
