package clitest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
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

// OpenArchive supplies a fixture archive whose lifetime is managed by the test.
func OpenArchive(st *store.Store, cfg *config.Config) func(context.Context) (*store.Store, *config.Config, func(), error) {
	return func(context.Context) (*store.Store, *config.Config, func(), error) {
		return st, cfg, func() {}, nil
	}
}

// AttachmentState reads the archived download state of an attachment occurrence.
func AttachmentState(t *testing.T, st *store.Store, attachmentID int64) attachmentpolicy.DownloadState {
	t.Helper()
	var state sql.NullString
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT attachment_state FROM attachments WHERE id = ?`), attachmentID,
	).Scan(&state))
	return attachmentpolicy.DownloadState(state.String)
}
