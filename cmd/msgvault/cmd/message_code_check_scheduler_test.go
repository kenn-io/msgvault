package cmd

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageCodeCheckJobChecksNewMessages(t *testing.T) {
	f := storetest.New(t)
	message := f.CreateMessage("message")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET content_changed_at = '1999-01-01 00:00:00.000' WHERE id = ?`), message)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		sched := scheduler.New(nil)
		require.NoError(t, registerMessageCodeCheckJob(sched, f.Store, messageCodeCheckBatchSize))
		sched.Start()
		time.Sleep(time.Minute) // virtual time
		<-sched.Stop().Done()
	})
	var hasCode bool
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT has_code FROM message_code_checks WHERE message_id = ? AND content_changed_at IS NOT NULL`), message).Scan(&hasCode))
	assert.False(t, hasCode)
}

// oneTurn gives the work gate away once, as when a long job takes it next.
type oneTurn struct{ taken atomic.Bool }

func (g *oneTurn) BeginWork() (func(), bool) { return g.BeginWorkContext(context.Background()) }

func (g *oneTurn) BeginWorkContext(ctx context.Context) (func(), bool) {
	if g.taken.Swap(true) {
		<-ctx.Done()
		return nil, false
	}
	return func() {}, true
}

func TestMessageCodeCheckJobChecksManyMessagesInOneTurn(t *testing.T) {
	f := storetest.New(t)
	f.CreateMessages(5)
	_, err := f.Store.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '1999-01-01 00:00:00.000'`)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		sched := scheduler.New(nil).WithWorkTracker(&oneTurn{})
		require.NoError(t, registerMessageCodeCheckJob(sched, f.Store, 2))
		sched.Start()
		time.Sleep(time.Minute) // virtual time
		<-sched.Stop().Done()
	})
	var unchecked int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages m WHERE NOT EXISTS (
		SELECT 1 FROM message_code_checks c WHERE c.message_id = m.id AND c.content_changed_at IS NOT NULL)`).Scan(&unchecked))
	assert.Zero(t, unchecked)
}
