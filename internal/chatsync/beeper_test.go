package chatsync

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncBeeperExplainsFilteredAccountsWithoutBlamingHistoryOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	cfg.Beeper.ExcludeAccounts = []string{"signal"}
	require.NoError(desktop.SaveToken(cfg.TokensDir(), "synthetic-token"))

	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	err = testRunner(st, cfg, io.Discard).SyncBeeper(t.Context(), BeeperOptions{})
	require.ErrorContains(err, "no active Beeper accounts to sync")
	assert.NotContains(err.Error(), "history-only")
}
