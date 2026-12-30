package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

func TestRepairDerivedAttachmentMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	testutil.SkipIfPostgres(t, "command fixture opens its own local SQLite archive")
	stubMaintenanceCache(t, func(_ context.Context, emit func(api.CLICacheBuildEvent) error) error {
		if err := emit(api.CLICacheBuildEvent{Type: "stdout", Data: "building cache\n"}); err != nil {
			return err
		}
		return emit(api.CLICacheBuildEvent{Type: "stderr", Data: "cache warning\n"})
	})
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	require.NoError(st.InitSchema())
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: "synthetic@example.com", HistoryID: 1000}
	raw := testemail.NewMessage().WithAttachment("restore.bin", "application/octet-stream", []byte("local bytes")).Bytes()
	mock.AddMessage("local-attachment", raw, []string{"INBOX"})
	_, err = syncer.New(mock, st, &syncer.Options{}).Full(t.Context(), "synthetic@example.com")
	require.NoError(err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), "gmail", "synthetic@example.com")
	require.NoError(err)
	ids, err := st.MessageExistsBatch(source.ID, []string{"local-attachment"})
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	a := &storeAPIAdapter{store: st, config: cfg}
	for range 2 {
		req := api.CLIRunRequest{Args: []string{"repair-derived", "--attachment-message", "local-attachment", "--source-id", strconv.FormatInt(source.ID, 10)}}
		streams := map[string]string{}
		err := a.RunCLICommand(t.Context(), req, func(event api.CLIRunEvent) error {
			streams[event.Type] += event.Data
			return nil
		})
		require.NoError(err, streams)
		assert.Equal("Attachments restored\nbuilding cache\n", streams["stdout"])
		assert.Equal("cache warning\n", streams["stderr"])
	}
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["local-attachment"])
	require.NoError(err)
	require.Len(refs, 1)
	got, err := os.ReadFile(filepath.Join(cfg.AttachmentsDir(), refs[0].StoragePath))
	require.NoError(err)
	assert.Equal([]byte("local bytes"), got)
	got, err = st.GetMessageRaw(ids["local-attachment"])
	require.NoError(err)
	assert.Equal(raw, got)
}
