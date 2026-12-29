package clitest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// EmailPushFixture creates a scheduled IMAP account in a temporary archive.
func EmailPushFixture(t *testing.T) (*store.Store, *config.Config, *store.Source) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("imap", "imap://owner@example.test")
	requirements.NoError(err)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.EmailPush.IMAPSourceIDs = []int64{src.ID}
	cfg.Accounts = []config.AccountSchedule{{Email: src.Identifier, Schedule: "0 0 * * *", Enabled: true}}
	return st, cfg, src
}
