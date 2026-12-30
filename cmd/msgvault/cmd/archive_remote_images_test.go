package cmd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

func TestArchiveRemoteImagesRequiresTrackingConsentBeforeDispatch(t *testing.T) {
	require := require.New(t)
	command := newArchiveRemoteImagesCmd()
	command.SetContext(testInvocationContext(t.Context(), config.NewDefaultConfig(), invocationOptions{}))
	require.ErrorContains(command.RunE(command, nil), "--allow-tracking")
	require.NoError(command.Flags().Set("allow-tracking", "true"))
	require.NoError(command.Flags().Set("limit", "-1"))
	require.ErrorContains(command.RunE(command, nil), "limit")
}

func TestArchivedRemoteImagesThroughDaemonAdapter(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	assert.True(attachmentProducingCommand([]string{"archive-remote-images", "--allow-tracking"}))
	st := lendTestArchive(t)
	configuration := config.NewDefaultConfig()
	configuration.Data.DataDir = t.TempDir()
	src, err := st.GetOrCreateSource("eml", "user@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "remote-images", "Images")
	require.NoError(err)
	target := "https://images.example/chart.png"
	key := fmt.Sprintf("remote-image:%x", sha256.Sum256([]byte(target)))
	id, err := st.PersistMessage(&store.MessagePersistData{
		Message:  &store.Message{SourceID: src.ID, SourceMessageID: "remote-image", ConversationID: conv, MessageType: "email"},
		BodyHTML: sql.NullString{String: `<img src="` + target + `">`, Valid: true},
	})
	require.NoError(err)
	content := []byte("\x89PNG\r\n\x1a\nimage")
	receipt, err := export.StoreAttachmentFileDurable(t.Context(), configuration.AttachmentsDir(), &mime.Attachment{ContentType: "image/png", Content: content})
	require.NoError(err)
	require.NoError(st.UpsertAttachmentRecord(t.Context(), id, store.AttachmentWrite{
		Filename: "image.png", MIMEType: "image/png", StoragePath: receipt.StoragePath, ContentHash: receipt.ContentHash,
		Size: int64(len(content)), SourceAttachmentID: key, SourcePartKey: key, ContentID: key,
		Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	daemon := api.NewServerWithOptions(api.ServerOptions{Config: configuration, Store: &storeAPIAdapter{store: st}, Logger: slog.Default()})
	response := httptest.NewRecorder()
	daemon.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", id), nil))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "cid:"+key)
	response = httptest.NewRecorder()
	daemon.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d/inline?cid=%s", id, key), nil))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	assert.Equal(content, response.Body.Bytes())
}

func TestConfiguredRemoteImageFetcherDefaultsOff(t *testing.T) {
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	assert.Nil(configuredRemoteImageFetcher(cfg))
	cfg.Sync.ArchiveRemoteImages = true
	assert.NotNil(configuredRemoteImageFetcher(cfg))
	cfg.Sync.ArchiveRemoteImages = false
	assert.Nil(configuredRemoteImageFetcher(cfg))
}

func TestArchiveRemoteImagesRefreshesExistingCacheOnReuse(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	configuration, st := singleMessageArchive.open(t)
	testCtx := withStoreResolverConfig(t, configuration)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))

	const id = 1
	target := "https://images.example/chart.png"
	key := fmt.Sprintf("remote-image:%x", sha256.Sum256([]byte(target)))
	require.NoError(st.UpsertMessageBody(id, sql.NullString{}, sql.NullString{String: `<img src="` + target + `">`, Valid: true}))

	// Model an interrupted backfill: bytes and rows exist, but the cache
	// still represents the message before remote images were archived.
	content := []byte("\x89PNG\r\n\x1a\nimage")
	receipt, err := export.StoreAttachmentFileDurable(t.Context(), configuration.AttachmentsDir(), &mime.Attachment{ContentType: "image/png", Content: content})
	require.NoError(err)
	require.NoError(st.UpsertRemoteImageAttachment(testCtx, id, store.AttachmentWrite{
		Filename: "image.png", MIMEType: "image/png", StoragePath: receipt.StoragePath, ContentHash: receipt.ContentHash,
		Size: int64(len(content)), SourceAttachmentID: key, SourcePartKey: key, ContentID: key,
		Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	rebuilds := 0
	previous := buildCacheAfterWrite
	t.Cleanup(func() { buildCacheAfterWrite = previous })
	buildCacheAfterWrite = func(_ context.Context, dbPath, analyticsDir string, _ ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
		assert.Equal(configuration.DatabaseDSN(), dbPath)
		assert.Equal(configuration.AnalyticsDir(), analyticsDir)
		rebuilds++
		return &cachebuild.Result{}, nil
	}
	before, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)

	command := newArchiveRemoteImagesCmd()
	command.SetContext(testCtx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--allow-tracking"})
	require.NotNil(invocationFromCommand(command))
	require.Same(configuration, invocationFromCommand(command).cfg)
	require.NoError(command.ExecuteContext(testCtx))
	assert.Equal(1, rebuilds, "reused images must refresh the outdated cache")
	// Without a new revision the rebuild would keep the message's cached attachment count.
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	assert.Equal(before+1, after, "reused images must mark derived data as changed")
}
