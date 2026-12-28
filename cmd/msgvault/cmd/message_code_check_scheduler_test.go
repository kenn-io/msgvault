package cmd

import (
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
		require.NoError(t, registerMessageCodeCheckJob(sched, f.Store))
		sched.Start()
		time.Sleep(time.Minute) // virtual time
		<-sched.Stop().Done()
	})
	var hasCode bool
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT has_code FROM message_code_checks WHERE message_id = ? AND content_changed_at IS NOT NULL`), message).Scan(&hasCode))
	assert.False(t, hasCode)
}
