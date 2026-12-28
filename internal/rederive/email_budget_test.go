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
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEmailRepairBudgetExpiresDuringSave(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "reader@example.net")
	require.NoError(t, err)
	first := archiveEmail(t, st, src, "first", "old")
	last := archiveEmail(t, st, src, "last", "old")
	ctx, cancel := context.WithCancelCause(jobctx.WithProgress(t.Context()))
	defer cancel(nil)
	// Expire the budget inside the first body transaction, before it commits.
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		driver, ok := raw.(*sqlite3.SQLiteConn)
		require.True(t, ok)
		driver.RegisterUpdateHook(func(_ int, _, table string, _ int64) {
			if table == "message_bodies" {
				cancel(jobctx.ErrRunBudgetExceeded)
			}
		})
		return nil
	}))
	require.NoError(t, conn.Close())

	logger := slog.New(slog.DiscardHandler)
	require.True(t, HealEmailText(ctx, logger, st, src))
	require.ErrorIs(t, context.Cause(ctx), jobctx.ErrRunBudgetExceeded)
	assert.True(t, jobctx.HasProgress(ctx))
	body, err := st.GetMessageBodyText(t.Context(), first)
	require.NoError(t, err)
	assert.Equal(t, "Heizkörper", body)
	body, err = st.GetMessageBodyText(t.Context(), last)
	require.NoError(t, err)
	assert.Equal(t, "old", body)
	require.True(t, HealEmailText(t.Context(), logger, st, src))
	body, err = st.GetMessageBodyText(t.Context(), last)
	require.NoError(t, err)
	assert.Equal(t, "Heizkörper", body)
}
