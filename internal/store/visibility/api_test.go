package visibility_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

const inlineMessage = "MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=part\r\nSubject: test\r\n\r\n" +
	"--part\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html><body><img src=\"cid:logo\"></body></html>\r\n" +
	"--part\r\nContent-Type: image/png\r\nContent-Disposition: inline\r\nContent-ID: <logo>\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\nbG9nbw==\r\n--part--\r\n"

func TestSavedMessageAndAttachmentReadsFollowDedupVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := storetest.New(t)
	keep := f.CreateMessage("keep")
	id := f.CreateMessage("drop")
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	content := []byte("drop")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	seedAttachmentFile(t, cfg, hash, content)
	// Missing media on the visible message must never authorize another blob.
	require.NoError(t, f.Store.UpsertAttachment(ctx, keep, "missing.png", "image/png", "", "", 0))
	// Legacy rows can store an uppercase digest for a lowercase CAS path.
	require.NoError(t, f.Store.UpsertAttachment(ctx, id, "drop.txt", "text/plain", hash[:2]+"/"+hash, strings.ToUpper(hash), len(content)))
	require.NoError(t, f.Store.UpsertMessageRaw(id, []byte(inlineMessage)))
	attachmentID := apiSingleAttachmentID(t, f, id)
	blobs, err := attachmentstore.New(packcatalog.New(f.Store), cfg.AttachmentsDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
	probe := &countingFileBlobStore{}
	opts := api.ServerOptions{Config: cfg, Store: f.Store, Logger: slog.New(slog.DiscardHandler), BlobStore: probe}
	fallback := api.NewServerWithOptions(opts)
	t.Cleanup(func() { assert.NoError(t, fallback.Shutdown(context.WithoutCancel(t.Context()))) })
	opts.BlobStore = blobs
	opts.Engine = query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	srv := api.NewServerWithOptions(opts)
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	router := srv.Router()
	message := fmt.Sprintf("/api/v1/messages/%d", id)
	check := func(want int) {
		t.Helper()
		for _, path := range []string{
			message, message + "/tasks", "/api/v1/cli/message?id=drop", message + "/inline?cid=logo",
			fmt.Sprintf("/api/v1/attachments/%d", attachmentID),
			"/api/v1/attachments/" + hash + "/content",
			"/api/v1/attachments/" + strings.ToUpper(hash) + "/content",
			"/api/v1/cli/attachment?content_hash=" + hash,
			"/api/v1/cli/attachment?content_hash=" + strings.ToUpper(hash),
		} {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			req.RemoteAddr = "127.0.0.1:4242"
			router.ServeHTTP(w, req)
			assert.Equal(t, want, w.Code, "%s: %s", path, w.Body)
		}
		w := httptest.NewRecorder()
		fallback.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, message, nil))
		assert.Equal(t, want, w.Code, "store fallback: %s", w.Body)
	}
	check(http.StatusOK)
	_, err = f.Store.MergeDuplicates(ctx, keep, []int64{id}, "batch")
	require.NoError(t, err)
	check(http.StatusNotFound)

	w := httptest.NewRecorder()
	fallback.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/attachment?content_hash="+hash, nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, probe.calls, "hidden bytes must not be opened")

	_, err = f.Store.UndoDedup(ctx, "batch")
	require.NoError(t, err)
	check(http.StatusOK)
	require.NoError(t, f.Store.MarkMessageDeletedContext(ctx, f.Source.ID, "drop"))
	check(http.StatusOK)
}

func TestSharedBlobRetainsVisibleReference(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	survivorID := f.CreateMessage("dedup-file-keep")
	hiddenID := f.CreateMessage("dedup-file-drop")
	requirements.NoError(f.Store.UpsertAttachment(
		t.Context(),
		survivorID, "shared.pdf", "application/pdf", "ab/"+strings.Repeat("ab", 32), strings.Repeat("ab", 32), 2048,
	))
	requirements.NoError(f.Store.UpsertAttachment(
		t.Context(),
		hiddenID, "shared.pdf", "application/pdf", "ab/"+strings.Repeat("ab", 32), strings.Repeat("ab", 32), 2048,
	))
	survivorFileID := apiSingleAttachmentID(t, f, survivorID)
	_, err := f.Store.MergeDuplicates(t.Context(), survivorID, []int64{hiddenID}, "dedup-file-batch")
	requirements.NoError(err)
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	refs, err := engine.GetAttachmentsByHash(t.Context(), strings.Repeat("ab", 32))
	requirements.NoError(err)
	requirements.Len(refs, 1)
	assertions.Equal(survivorFileID, refs[0].ID)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  f.Store, Engine: engine, BlobStore: fixedFileBlobStore{content: []byte("shared content")}, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	shared := httptest.NewRecorder()
	srv.Router().ServeHTTP(shared, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/cli/attachment?content_hash="+refs[0].ContentHash, nil))
	requirements.Equal(http.StatusOK, shared.Code, shared.Body.String())
	assertions.Equal("shared content", shared.Body.String())
}

func TestCLIAttachmentDistinguishesUnlinkedAndHidden(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	hash := strings.Repeat("ab", 32)
	seedAttachmentFile(t, cfg, hash, []byte("loose"))
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: f.Store,
		Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()), Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	download := func() *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/attachment?content_hash="+hash, nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	unlinked := download()
	require.Equal(t, http.StatusOK, unlinked.Code)
	assert.Equal(t, "loose", unlinked.Body.String())

	keep, drop := f.CreateMessage("keep"), f.CreateMessage("drop")
	require.NoError(t, f.Store.UpsertAttachment(t.Context(), drop, "file.txt", "text/plain", hash[:2]+"/"+hash, hash, 5))
	_, err := f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "batch")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, download().Code)

	// The store fallback can read hidden rows for undo, so the API must gate it.
	fallback := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: f.Store, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assert.NoError(t, fallback.Shutdown(context.WithoutCancel(t.Context()))) })
	for id, want := range map[int64]int{keep: http.StatusOK, drop: http.StatusNotFound} {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", id), nil)
		fallback.Router().ServeHTTP(w, req)
		assert.Equal(t, want, w.Code, w.Body.String())
	}
}

func TestCLIMessageReadsReportHiddenNumericID(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	withRaw := f.CreateMessage("provider-original")
	noRaw := f.CreateMessage("provider-no-raw")
	require.NoError(t, f.Store.UpsertMessageRaw(withRaw, []byte("From: owner@example.com\r\nSubject: Original\r\n\r\nbody \xe9\n")))
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	t.Cleanup(func() { _ = engine.Close() })
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  f.Store, Engine: engine, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return w
	}
	hidden := strconv.FormatInt(withRaw, 10)
	conv, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread-other", "Other")
	require.NoError(t, err)
	_, err = f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{SourceID: f.Source.ID, ConversationID: conv, SourceMessageID: hidden, MessageType: "email"},
		RawMIME: []byte("Subject: Other\r\n\r\nother"),
	})
	require.NoError(t, err)
	routes := []string{"", "/raw", "/original", "/thread"}
	_, err = f.Store.MergeDuplicates(t.Context(), noRaw, []int64{withRaw}, "batch")
	require.NoError(t, err)
	for _, route := range routes {
		requireErrorCode(t, get("/api/v1/cli/message"+route+"?id="+hidden), http.StatusNotFound, "message_hidden")
	}
	_, err = f.Store.UndoDedup(t.Context(), "batch")
	require.NoError(t, err)
	for _, route := range routes {
		w := get("/api/v1/cli/message" + route + "?id=" + hidden)
		assert.Equal(t, http.StatusOK, w.Code, "%s: %s", route, w.Body)
	}
}

func TestHiddenMessageOutsideAgentGrant(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	outside, err := st.GetOrCreateSource("test", "outside@example.test")
	requirements.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), outside.ID, "outside", "Synthetic")
	requirements.NoError(err)
	hidden, err := st.UpsertMessage(&store.Message{
		SourceID: outside.ID, ConversationID: conv, SourceMessageID: "shared", MessageType: "email",
	})
	requirements.NoError(err)
	keep := f.CreateMessage("shared")
	numericSourceMessage := f.CreateMessage(strconv.FormatInt(hidden, 10))
	cfg := &config.Config{
		Server: config.ServerConfig{APIKey: "owner", AgentAccess: true},
		Data:   config.DataConfig{DataDir: t.TempDir()},
	}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })

	body := fmt.Sprintf(`{"label":"reader","permissions":["message.read"],"source_ids":[%d]}`, f.Source.ID)
	issue := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/agent-tokens", strings.NewReader(body))
	issue.RemoteAddr = "127.0.0.1:12345"
	issue.Host = "127.0.0.1:8080"
	issue.Header.Set("Content-Type", "application/json")
	issue.Header.Set("X-Api-Key", "owner")
	issued := httptest.NewRecorder()
	srv.Router().ServeHTTP(issued, issue)
	requirements.Equal(http.StatusCreated, issued.Code, issued.Body.String())
	var grant struct {
		Secret string `json:"secret"`
	}
	requirements.NoError(json.Unmarshal(issued.Body.Bytes(), &grant))
	requirements.NotEmpty(grant.Secret)

	// A hidden message outside the grant stays undisclosed: the token still reads its own match.
	_, err = st.MergeDuplicates(t.Context(), keep, []int64{hidden}, "batch")
	requirements.NoError(err)
	for _, agent := range []bool{true, false} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id="+strconv.FormatInt(hidden, 10), nil)
		w := httptest.NewRecorder()
		if !agent {
			req.Header.Set("Authorization", "Bearer owner")
			srv.Router().ServeHTTP(w, req)
			requireErrorCode(t, w, http.StatusNotFound, "message_hidden")
			continue
		}
		req.Header.Set(apiprotocol.AgentTokenHeader, grant.Secret)
		srv.Router().ServeHTTP(w, req)
		requirements.Equal(http.StatusOK, w.Code, w.Body.String())
		var response struct {
			ID int64 `json:"id"`
		}
		requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
		assertions.Equal(numericSourceMessage, response.ID)
	}
	_, err = st.UndoDedup(t.Context(), "batch")
	requirements.NoError(err)
}

type countingFileBlobStore struct{ calls int }

func (s *countingFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	s.calls++
	return nil, 0, os.ErrPermission
}

type fixedFileBlobStore struct{ content []byte }

func (s fixedFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(s.content)), int64(len(s.content)), nil
}

func apiSingleAttachmentID(t *testing.T, f *storetest.Fixture, messageID int64) int64 {
	t.Helper()
	var id int64
	err := f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		"SELECT id FROM attachments WHERE message_id = ?"), messageID).Scan(&id)
	require.NoError(t, err, "look up attachment for message %d", messageID)
	return id
}

func seedAttachmentFile(t *testing.T, cfg *config.Config, hash string, content []byte) {
	t.Helper()
	dir := filepath.Join(cfg.AttachmentsDir(), hash[:2])
	require.NoError(t, os.MkdirAll(dir, 0o755), "mkdir attachment dir")
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash), content, 0o644), "write attachment file")
}

func requireErrorCode(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, w.Code, "status for body %s", w.Body.String())
	var resp apiwire.ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, code, resp.Error)
}
