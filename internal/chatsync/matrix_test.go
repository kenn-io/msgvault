package chatsync

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMatrixSyncSummaryBackupFailureAndKeyHint(t *testing.T) {
	setup := func(t *testing.T) (*store.Store, *config.Config, matrix.Credentials) {
		t.Helper()
		req := require.New(t)
		mux := http.NewServeMux()
		mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{}}}`))
		})
		mux.HandleFunc("GET /_matrix/client/v3/user/{user}/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		})
		mux.HandleFunc("GET /_matrix/client/v3/room_keys/version", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		s := testutil.NewTestStore(t)
		source, err := s.GetOrCreateSource(matrix.SourceType, "@archive:example.org")
		req.NoError(err)
		convID, err := s.EnsureConversation(t.Context(), source.ID, "!room:example.org", "Room")
		req.NoError(err)
		_, err = s.PersistMatrixMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{SourceID: source.ID, ConversationID: convID, SourceMessageID: "$pending", MessageType: "matrix", Snippet: sql.NullString{String: store.MatrixEncryptedPlaceholder, Valid: true}},
			RawMIME: []byte(`{"type":"m.room.encrypted"}`), RawFormat: "matrix_json",
		}, store.MatrixPersist{SessionID: "session"})
		req.NoError(err)
		home := t.TempDir()
		cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
		creds := matrix.Credentials{Homeserver: server.URL, UserID: source.Identifier, DeviceID: "ARCHIVE", AccessToken: "token"}
		return s, cfg, creds
	}
	t.Run("saved backup key overrides skip preference", func(t *testing.T) {
		req := require.New(t)
		s, cfg, creds := setup(t)
		source, err := s.GetSourceByTypeAndIdentifier(t.Context(), matrix.SourceType, creds.UserID)
		req.NoError(err)
		req.NoError(s.UpdateSourceSyncConfig(t.Context(), source.ID, `{"skip_key_backup":true}`))
		creds.BackupKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		req.NoError(matrix.SaveCredentials(cfg.TokensDir(), creds))
		var out bytes.Buffer
		req.ErrorContains(testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{}), "key backup unavailable: ")
		assert.Contains(t, out.String(), "1 encrypted placeholders", "the summary reports the pending count")
	})
	t.Run("single hint across sources", func(t *testing.T) {
		req, check := require.New(t), assert.New(t)
		s, cfg, creds := setup(t)
		req.NoError(matrix.SaveCredentials(cfg.TokensDir(), creds))
		var out bytes.Buffer
		second, err := s.GetOrCreateSource(matrix.SourceType, "@second:example.org")
		req.NoError(err)
		secondRoom, err := s.EnsureConversation(t.Context(), second.ID, "!room:example.org", "Room")
		req.NoError(err)
		_, err = s.PersistMatrixMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: second.ID, ConversationID: secondRoom, SourceMessageID: "$second", MessageType: "matrix", Snippet: sql.NullString{String: store.MatrixEncryptedPlaceholder, Valid: true}}, RawMIME: []byte(`{"type":"m.room.encrypted"}`), RawFormat: "matrix_json"}, store.MatrixPersist{SessionID: "session"})
		req.NoError(err)
		req.NoError(matrix.SaveCredentials(cfg.TokensDir(), matrix.Credentials{Homeserver: creds.Homeserver, UserID: second.Identifier, DeviceID: "ARCHIVE", AccessToken: "token"}))
		req.NoError(testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{}))
		check.Equal(1, strings.Count(out.String(), "run msgvault add-matrix --homeserver"))
	})
	t.Run("unreadable preference", func(t *testing.T) {
		req, check := require.New(t), assert.New(t)
		s, cfg, creds := setup(t)
		sources, err := s.ListSources(matrix.SourceType)
		req.NoError(err)
		req.NoError(s.UpdateSourceSyncConfig(t.Context(), sources[0].ID, `"invalid JSON"`))
		req.NoError(matrix.SaveCredentials(cfg.TokensDir(), creds))
		var out bytes.Buffer
		req.NoError(testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{}))
		check.Contains(out.String(), "run msgvault add-matrix --homeserver")
	})
	t.Run("skip key backup", func(t *testing.T) {
		req, check := require.New(t), assert.New(t)
		s, cfg, creds := setup(t)
		sources, err := s.ListSources(matrix.SourceType)
		req.NoError(err)
		req.NoError(s.UpdateSourceSyncConfig(t.Context(), sources[0].ID, `{"skip_key_backup":true}`))
		req.NoError(matrix.SaveCredentials(cfg.TokensDir(), creds))
		var out bytes.Buffer
		req.NoError(testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{}))
		check.NotContains(out.String(), "--recovery-file")
	})
}

func TestMatrixSyncSummaryMediaOutput(t *testing.T) {
	req, check := require.New(t), assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/{user}/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	s := testutil.NewTestStore(t)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	creds := matrix.Credentials{Homeserver: server.URL, UserID: "@archive:example.org", DeviceID: "ARCHIVE", AccessToken: "token"}
	req.NoError(matrix.SaveCredentials(cfg.TokensDir(), creds))
	source, err := s.GetOrCreateSource(matrix.SourceType, creds.UserID)
	req.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "!room:example.org", "Media")
	req.NoError(err)
	for i, state := range []attachmentpolicy.DownloadState{attachmentpolicy.StatePending, attachmentpolicy.StateFailed} {
		messageID, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: fmt.Sprintf("$media%d", i), MessageType: "matrix"})
		req.NoError(err)
		req.NoError(s.ReplaceMessageMatrixAttachments(t.Context(), messageID, []store.AttachmentRef{{SourceAttachmentID: "matrix:mxc://example.org/file", StoragePath: "mxc://example.org/file", State: state}}))
	}
	var out bytes.Buffer
	req.NoError(testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{Account: creds.UserID, NoMedia: true}))
	check.Contains(out.String(), "1 media pending, 1 media failed")
}

func TestMatrixSyncSummaryRefusedRoom(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{"!room:example.org":{},"!other:example.org":{}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/{user}/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"room denied"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	s := testutil.NewTestStore(t)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	creds := matrix.Credentials{Homeserver: server.URL, UserID: "@archive:example.org", DeviceID: "ARCHIVE", AccessToken: "token"}
	require.NoError(t, matrix.SaveCredentials(cfg.TokensDir(), creds))
	_, err := s.GetOrCreateSource(matrix.SourceType, creds.UserID)
	require.NoError(t, err)
	var out bytes.Buffer
	err = testRunner(s, cfg, &out).SyncMatrix(t.Context(), MatrixOptions{Account: creds.UserID, NoMedia: true})
	require.ErrorContains(t, err, "!room:example.org")
	require.ErrorContains(t, err, "M_FORBIDDEN")
	require.ErrorContains(t, err, "!other:example.org")
	assert.Contains(t, out.String(), "Matrix @archive:example.org: 0 rooms")
}

func TestMatrixSyncRejectsUnavailableWhatsAppBridge(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(matrix.SourceType, "@archive:example.org")
	require.NoError(t, err)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	cfg.Matrix.WhatsAppBridgeDB = filepath.Join(home, "bridge.db")
	require.NoError(t, matrix.SaveCredentials(cfg.TokensDir(), matrix.Credentials{Homeserver: server.URL, UserID: source.Identifier, DeviceID: "ARCHIVE", AccessToken: "token"}))
	err = testRunner(st, cfg, io.Discard).SyncMatrix(t.Context(), MatrixOptions{})
	require.ErrorContains(t, err, "WhatsApp bridge unavailable")
}

func testRunner(s *store.Store, cfg *config.Config, out io.Writer) Runner {
	return Runner{
		Store: s, Config: cfg, Out: out,
		RecordAttempt: func(_ context.Context, _, _ string, err error) error { return err },
	}
}

func retiredMatrixSyncFixture(t *testing.T) (*store.Store, *store.Source) {
	t.Helper()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	retired, err := st.GetOrCreateSource(matrix.SourceType, "@history:example.org")
	require.NoError(err)
	active, err := st.GetOrCreateSource(matrix.SourceType, "@active:example.org")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)
	return st, retired
}

func TestRunMatrixSyncSkipsRetiredSourcesForAllAccounts(t *testing.T) {
	require := require.New(t)
	st, _ := retiredMatrixSyncFixture(t)
	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	active, err := st.GetSourceByTypeAndIdentifier(t.Context(), matrix.SourceType, "@active:example.org")
	require.NoError(err)
	var syncRequests int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		syncRequests++
		_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@active:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	require.NoError(matrix.SaveCredentials(cfg.TokensDir(), matrix.Credentials{
		Homeserver: server.URL, UserID: active.Identifier, DeviceID: "device", AccessToken: "token",
	}))

	err = testRunner(st, cfg, io.Discard).SyncMatrix(t.Context(), MatrixOptions{})
	require.NoError(err)
	assert.Equal(t, 1, syncRequests, "only the active source is synced")
}

func TestRunMatrixSyncRejectsExplicitRetiredAccountBeforeCredentials(t *testing.T) {
	require := require.New(t)
	st, retired := retiredMatrixSyncFixture(t)
	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}

	err := testRunner(st, cfg, io.Discard).SyncMatrix(t.Context(), MatrixOptions{Account: retired.Identifier})
	require.ErrorIs(err, store.ErrSourceRetired)
}
