package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestRevokeMatrixCredentialsPreservesCredentialsUntilLogoutSucceeds(t *testing.T) {
	const userID = "@archive:example.org"
	credentials := func(homeserver string) matrixsource.Credentials {
		return matrixsource.Credentials{
			Homeserver: homeserver, UserID: userID,
			DeviceID: "ARCHIVEDEVICE", AccessToken: "synthetic-token",
		}
	}

	t.Run("logout failure", func(t *testing.T) {
		require := require.New(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
		}))
		defer server.Close()
		tokensDir := t.TempDir()
		require.NoError(matrixsource.SaveCredentials(tokensDir, credentials(server.URL)))

		err := revokeMatrixCredentials(t.Context(), tokensDir, userID)

		require.Error(err)
		_, loadErr := matrixsource.LoadCredentials(tokensDir, userID)
		require.NoError(loadErr, "failed logout must remain retryable")
	})

	t.Run("credential load failure", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tokensDir := t.TempDir()
		require.NoError(matrixsource.SaveCredentials(tokensDir, credentials("https://example.invalid")))
		matches, err := filepath.Glob(filepath.Join(tokensDir, "matrix_*.json"))
		require.NoError(err)
		require.Len(matches, 1)
		require.NoError(os.WriteFile(matches[0], []byte("not json"), 0o600))

		err = revokeMatrixCredentials(t.Context(), tokensDir, userID)

		require.Error(err)
		contents, readErr := os.ReadFile(matches[0])
		require.NoError(readErr)
		assert.Equal("not json", string(contents))
	})

	t.Run("successful logout", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal("POST", r.Method)
			assert.Equal("/_matrix/client/v3/logout", r.URL.Path)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()
		tokensDir := t.TempDir()
		require.NoError(matrixsource.SaveCredentials(tokensDir, credentials(server.URL)))

		require.NoError(revokeMatrixCredentials(t.Context(), tokensDir, userID))
		exists, err := matrixsource.CredentialsExist(tokensDir, userID)
		require.NoError(err)
		assert.False(exists)
	})

	t.Run("already invalid token", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"expired"}`))
		}))
		defer server.Close()
		tokensDir := t.TempDir()
		require.NoError(matrixsource.SaveCredentials(tokensDir, credentials(server.URL)))

		require.NoError(revokeMatrixCredentials(t.Context(), tokensDir, userID))
		exists, err := matrixsource.CredentialsExist(tokensDir, userID)
		require.NoError(err)
		assert.False(exists)
	})

	t.Run("unfinished renewal", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var loggedOut []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			loggedOut = append(loggedOut, r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{}`))
		}))
		defer server.Close()
		tokensDir := t.TempDir()
		require.NoError(matrixsource.SaveCredentials(tokensDir, credentials(server.URL)))
		pending := credentials(server.URL)
		pending.DeviceID, pending.AccessToken = "PENDINGDEVICE", "pending-token"
		require.NoError(matrixsource.SavePendingCredentials(tokensDir, pending))

		require.NoError(revokeMatrixCredentials(t.Context(), tokensDir, userID))
		assert.ElementsMatch([]string{"Bearer synthetic-token", "Bearer pending-token"}, loggedOut)
		exists, err := matrixsource.PendingCredentialsExist(tokensDir, userID)
		require.NoError(err)
		assert.False(exists)
	})

	t.Run("already revoked", func(t *testing.T) {
		require := require.New(t)
		require.NoError(revokeMatrixCredentials(t.Context(), t.TempDir(), userID))
	})
}

func newRemoveAccountLocalTestCmd() *cobra.Command {
	cmd := newRemoveAccountCmd()
	cmd.RunE = runRemoveAccountLocal
	return cmd
}

// seedAttachmentFile creates a file under attachmentsDir at relPath and returns
// its absolute path. Intermediate directories are created as needed.
func seedAttachmentFile(t *testing.T, attachmentsDir, relPath, content string) string {
	t.Helper()
	absPath := filepath.Join(attachmentsDir, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(absPath), 0o755), "mkdir %s", filepath.Dir(absPath))
	require.NoError(t, os.WriteFile(absPath, []byte(content), 0o600), "write %s", absPath)
	return absPath
}

// seedMessageWithAttachment creates a source (if new), conversation, message, and
// attachment row for use in remove-account tests. Returns nothing; callers that
// need IDs should read them back via the store.
func seedMessageWithAttachment(
	t *testing.T, s *store.Store,
	email, threadKey, msgKey, storagePath, contentHash string,
) {
	t.Helper()
	require := require.New(t)
	src, err := s.GetOrCreateSource("gmail", email)
	require.NoError(err, "GetOrCreateSource(%s)", email)
	convID, err := s.EnsureConversation(t.Context(), src.ID, threadKey, "Thread")
	require.NoError(err, "EnsureConversation")
	msgID, err := s.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: msgKey,
		MessageType:     "email",
	})
	require.NoError(err, "UpsertMessage")
	require.NoError(s.UpsertAttachment(t.Context(), msgID, "a.pdf", "application/pdf",
		storagePath, contentHash, 0), "UpsertAttachment")
}

func seedQueryableMessageWithAttachment(t *testing.T, s *store.Store) {
	t.Helper()
	require := require.New(t)
	const email = "test@example.com"
	const storagePath = "aa/bb/a.pdf"
	src, err := s.GetOrCreateSource(sourceTypeGmail, email)
	require.NoError(err)
	convID, err := s.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread")
	require.NoError(err)
	senderID, err := s.EnsureParticipant(email, "Sender", "example.com")
	require.NoError(err)
	msgID, err := s.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "message-1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
	})
	require.NoError(err)
	require.NoError(s.ReplaceMessageRecipients(msgID, "from", []int64{senderID}, []string{""}))
	require.NoError(s.UpsertAttachment(t.Context(), msgID, "a.pdf", "application/pdf", storagePath, "hash-a", 10))
}

func executeRemoveAccount(t *testing.T, contexts ...context.Context) error {
	t.Helper()
	root := newTestRootCmd()
	if len(contexts) > 0 {
		root.SetContext(contexts[0])
	}
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "test@example.com", "--yes"})
	if err := root.Execute(); err != nil {
		return fmt.Errorf("execute remove-account: %w", err)
	}
	return nil
}

func TestRemoveAccountUsesDaemonCLIRunnerAndPreservesStreams(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	requests := &atomic.Int32{}

	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodPost, r.Method, "method")
		requests.Add(1)

		var req struct {
			Args []string `json:"args"`
		}
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&req), "decode request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		assert.Equal([]string{"remove-account", "--type=gmail", "--yes", "alice@example.com"}, req.Args, "args")

		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"stdout","data":"Account removed\n"}` + "\n"))
		_, _ = w.Write([]byte(`{"type":"stderr","data":"remove warning\n"}` + "\n"))
		_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})
	cfg = &config.Config{
		HomeDir: t.TempDir(),
		Remote: config.RemoteConfig{
			URL:           server.URL,
			AllowInsecure: true,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := newRemoveAccountCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"alice@example.com", "--yes", "--type", "gmail"})

	require.NoError(cmd.Execute(), "remove-account")

	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Equal("Account removed\n", stdout.String(), "stdout")
	assert.Equal("remove warning\n", stderr.String(), "stderr")
}

func TestRemoveAccountSourceIDUsesDaemonCLIRunner(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)

	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req struct {
			Args []string `json:"args"`
		}
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&req)) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		assert.Equal([]string{"remove-account", "--source-id=42", "--yes"}, req.Args)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})
	cfg = &config.Config{
		HomeDir: t.TempDir(),
		Remote: config.RemoteConfig{
			URL:           server.URL,
			AllowInsecure: true,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false

	cmd := newRemoveAccountCmd()
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--source-id", "42", "--yes"})
	require.NoError(cmd.Execute())
	assert.Equal(int32(1), requests.Load())
}

func TestRemoveAccountSelectorValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "explicit zero", args: []string{"--source-id", "0", "--yes"}, want: "positive"},
		{name: "token plus ID", args: []string{"alice@example.test", "--source-id", "42", "--yes"}, want: "mutually exclusive"},
		{name: "ID plus type", args: []string{"--source-id", "42", "--type", "gmail", "--yes"}, want: "mutually exclusive"},
		{name: "missing selector", args: []string{"--yes"}, want: "required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newRemoveAccountCmd()
			cmd.RunE = runRemoveAccountHTTP
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestRemoveAccountTypeRejectsSameTypeDisplayCollision(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)

	tmpDir := t.TempDir()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	first, err := s.GetOrCreateSource("gmail", "first@example.test")
	require.NoError(err)
	second, err := s.GetOrCreateSource("gmail", "second@example.test")
	require.NoError(err)
	require.NoError(s.UpdateSourceDisplayName(first.ID, "Work"))
	require.NoError(s.UpdateSourceDisplayName(second.ID, "Work"))
	require.NoError(s.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "Work", "--yes", "--type", "gmail"})
	err = root.Execute()
	require.ErrorContains(err, "ambiguous")

	s, err = store.Open(filepath.Join(tmpDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = s.Close() })
	sources, err := s.ListSources("gmail")
	require.NoError(err)
	assert.Len(sources, 2)
}

func TestRemoveAccountMatrixLogoutFailureLeavesSourceAndCredentials(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporary failure", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := s.GetOrCreateSource(sourceTypeMatrix, "@archive:example.org")
	require.NoError(err)
	require.NoError(s.Close())

	testCfg := &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	require.NoError(matrixsource.SaveCredentials(testCfg.TokensDir(), matrixsource.Credentials{
		Homeserver: server.URL, UserID: source.Identifier,
		DeviceID: "ARCHIVEDEVICE", AccessToken: "synthetic-token",
	}))
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{})

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", source.Identifier, "--type", sourceTypeMatrix, "--yes"})
	err = root.Execute()
	require.ErrorContains(err, "account was not removed")

	s, err = store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(s.Close()) })
	_, err = s.GetSourceByID(source.ID)
	require.NoError(err, "source must remain available for retry")
	_, err = matrixsource.LoadCredentials(testCfg.TokensDir(), source.Identifier)
	require.NoError(err, "credentials must remain available for retry")
}

func TestRemoveAccountSourceIDDeletesOnlyExactSource(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	gmail, err := s.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	imap, err := s.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)
	require.NoError(s.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{
		"remove-account", "--source-id", strconv.FormatInt(imap.ID, 10), "--yes",
	})
	require.NoError(root.Execute())

	s, err = store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = s.Close() })
	remaining, err := s.GetSourceByID(gmail.ID)
	require.NoError(err)
	assert.Equal(gmail.ID, remaining.ID)
	_, err = s.GetSourceByID(imap.ID)
	assert.ErrorIs(err, store.ErrSourceNotFound)
}

type preflightConfirmationReader struct {
	*strings.Reader

	t         *testing.T
	completed *atomic.Bool
}

func (r *preflightConfirmationReader) Read(p []byte) (int, error) {
	r.t.Helper()
	require.True(r.t, r.completed.Load(), "eligibility preflight must complete before confirmation is read")
	return r.Reader.Read(p) //nolint:wrapcheck // Test reader transparently delegates after checking ordering.
}

func TestRemoveAccountChecksEligibilityBeforePrompt(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	requests := &atomic.Int32{}
	preflightCompleted := &atomic.Bool{}

	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/run", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodPost, r.Method, "method")
		requests.Add(1)

		var req struct {
			Args []string `json:"args"`
		}
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&req), "decode request") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if requests.Load() == 1 {
			assert.Equal([]string{"remove-account", "--dry-run", "alice@example.com"}, req.Args)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
			preflightCompleted.Store(true)
			return
		}
		assert.Equal([]string{"remove-account", "--confirmed", "alice@example.com"}, req.Args, "args")

		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"type":"stdout","data":"Account removed\n"}` + "\n"))
		_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})
	cfg = &config.Config{
		HomeDir: t.TempDir(),
		Remote: config.RemoteConfig{
			URL:           server.URL,
			AllowInsecure: true,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := newRemoveAccountCmd()
	cmd.SetContext(testCtx)
	cmd.SetIn(&preflightConfirmationReader{Reader: strings.NewReader("y\n"), t: t, completed: preflightCompleted})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"alice@example.com"})

	require.NoError(cmd.Execute(), "remove-account")

	assert.Equal(2, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Remove this account and all its data?", "prompt")
	assert.Contains(stdout.String(), "Account removed\n", "daemon stdout")
	assert.Empty(stderr.String(), "stderr")
}

func TestRemoveAccountCmd_DeletesUniqueAttachmentFiles(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	attachmentsDir := filepath.Join(tmpDir, "attachments")

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a",
		"aa/hashA", "hashA")
	_ = s.Close()

	filePath := seedAttachmentFile(t, attachmentsDir, "aa/hashA", "content-a")
	orphanHash := strings.Repeat("cd", 32)
	orphanPath := seedAttachmentFile(t, attachmentsDir, "cd/"+orphanHash, "unrelated orphan")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})
	require.NoError(root.Execute(), "remove-account")

	_, err := os.Stat(filePath)
	assert.True(t, os.IsNotExist(err), "expected attachment file deleted, err = %v", err)
	assert.FileExists(t, orphanPath, "account removal keeps unrelated orphan files")
}

func TestRemoveAccountCmd_PreservesSharedAttachments(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	attachmentsDir := filepath.Join(tmpDir, "attachments")

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	// Both accounts reference the same content_hash/storage_path.
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a",
		"bb/sharedhash", "sharedhash")
	seedMessageWithAttachment(t, s,
		"bob@example.com", "thread-b", "msg-b",
		"bb/sharedhash", "sharedhash")
	_ = s.Close()

	filePath := seedAttachmentFile(t, attachmentsDir, "bb/sharedhash", "shared-content")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})
	require.NoError(root.Execute(), "remove-account")

	_, err := os.Stat(filePath)
	assert.NoError(t, err, "shared attachment file should be preserved")
}

func TestRemoveAccountCmd_DeletesUniquePackedMappings(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	attachmentsDir := filepath.Join(tmpDir, "attachments")
	content := []byte("unique packed attachment")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	storagePath := hash[:2] + "/" + hash
	thumbnail := []byte("unique packed thumbnail")
	thumbnailHash := fmt.Sprintf("%x", sha256.Sum256(thumbnail))
	thumbnailPath := thumbnailHash[:2] + "/" + thumbnailHash

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a", storagePath, hash)
	_, err := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE attachments SET size = ? WHERE content_hash = ?`), len(content), hash)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`
		UPDATE attachments SET thumbnail_hash = ?, thumbnail_path = ?
		WHERE content_hash = ?`), thumbnailHash, thumbnailPath, hash)
	require.NoError(err)
	seedAttachmentFile(t, attachmentsDir, storagePath, string(content))
	seedAttachmentFile(t, attachmentsDir, thumbnailPath, string(thumbnail))
	maintenance, err := attachmentjobs.New(s, attachmentsDir, nil, true)
	require.NoError(err)
	packed, err := maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	require.Equal(2, packed.BlobsPacked)
	require.NoError(maintenance.Close())
	require.NoError(s.Close())

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})
	getOutput := captureStdout(t)
	require.NoError(root.Execute(), "packed removal succeeds without unpacking first")
	output := getOutput()
	assert.Contains(t, output, "Removed 2 packed blob mapping(s)")
	assert.Contains(t, output, "repack")

	removed, err := store.Open(filepath.Join(tmpDir, "msgvault.db"))
	require.NoError(err)
	defer func() { require.NoError(removed.Close()) }()
	_, err = removed.GetSourceByIdentifier(t.Context(), "alice@example.com")
	require.ErrorIs(err, store.ErrSourceNotFound)
	bs, err := attachmentstore.New(packcatalog.New(removed), attachmentsDir)
	require.NoError(err)
	defer func() { require.NoError(bs.Close()) }()
	_, _, err = bs.Open(t.Context(), hash)
	require.ErrorIs(err, fs.ErrNotExist, "removed blob is no longer addressable by hash")
	_, _, err = bs.Open(t.Context(), thumbnailHash)
	require.ErrorIs(err, fs.ErrNotExist, "removed thumbnail is no longer addressable by hash")
	recs, err := removed.ListPackRecordsContext(t.Context())
	require.NoError(err)
	assert.Len(t, recs, 1, "logical deletion leaves immutable pack reclamation to repack")
}

func TestRemoveAccountCmd_SkipsDeletionDuringActiveSync(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	attachmentsDir := filepath.Join(tmpDir, "attachments")

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a",
		"cc/hashA", "hashA")
	// Simulate a concurrent sync on an unrelated source.
	otherSrc, err := s.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(err, "create other source")
	_, err = s.StartSync(otherSrc.ID, "full")
	require.NoError(err, "StartSync")
	_ = s.Close()

	filePath := seedAttachmentFile(t, attachmentsDir, "cc/hashA", "content-a")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})
	require.NoError(root.Execute(), "remove-account")

	// File should remain because an active sync on another source blocks deletion.
	_, err = os.Stat(filePath)
	require.NoError(err, "attachment file should be preserved while another sync is active")

	// DB cleanup still runs — account is gone.
	s2, err := store.Open(filepath.Join(tmpDir, "msgvault.db"))
	require.NoError(err, "reopen store")
	defer func() { _ = s2.Close() }()
	require.NoError(s2.InitSchema(), "reinit schema")
	src, err := s2.GetSourceByIdentifier(t.Context(), "alice@example.com")
	require.ErrorIs(err, store.ErrSourceNotFound, "GetSourceByIdentifier")
	assert.Nil(src, "source should have been removed from DB despite skipped file deletion")
}

// Regression test: if the account being removed has its own active sync,
// RemoveSource's cascade deletes that sync_runs row. A post-RemoveSource
// HasAnyActiveSync would return false and the deletion loop would run even
// though the sync worker may still be writing attachment files. The
// pre-RemoveSource check must catch this and skip file deletion.
func TestRemoveAccountCmd_SkipsDeletionWhenRemovedAccountHasActiveSync(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	attachmentsDir := filepath.Join(tmpDir, "attachments")

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a",
		"dd/hashA", "hashA")
	aliceSrc, err := s.GetSourceByIdentifier(t.Context(), "alice@example.com")
	require.NoError(err, "GetSourceByIdentifier")
	require.NotNil(aliceSrc, "expected alice source to exist")
	// Active sync on the account being removed — this is the row that
	// RemoveSource cascades away.
	_, err = s.StartSync(aliceSrc.ID, "full")
	require.NoError(err, "StartSync")

	filePath := seedAttachmentFile(t, attachmentsDir, "dd/hashA", "content-a")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	// --yes bypasses the initial GetActiveSync guard so we exercise the
	// later file-deletion path.
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})
	require.NoError(root.Execute(), "remove-account")

	_, err = os.Stat(filePath)
	assert.NoError(t, err, "attachment file should be preserved when the removed account has an active sync")
}

func TestRemoveAccountConfirmedDoesNotBypassActiveSyncGuard(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	seedMessageWithAttachment(t, s,
		"alice@example.com", "thread-a", "msg-a",
		"ee/hashA", "hashA")
	aliceSrc, err := s.GetSourceByIdentifier(t.Context(), "alice@example.com")
	require.NoError(err, "GetSourceByIdentifier")
	_, err = s.StartSync(aliceSrc.ID, "full")
	require.NoError(err, "StartSync")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--confirmed"})

	err = root.Execute()
	require.Error(err, "confirmed prompt must not force active-sync removal")
	require.ErrorContains(err, "active sync in progress")
}

// A historical import reserves its source with a sync operation, which stays
// unfinished while the import pauses between runs.
func TestRemoveAccountRefusesSourceWithImportBeforeTouchingCache(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	source, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")
	_, err = s.CreateSyncOperation(source.ID, "first-sync")
	require.NoError(err, "CreateSyncOperation")
	require.NoError(s.Close())

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	touchedCache := false
	removeAccountAfterCascadeHook = func() { touchedCache = true }
	t.Cleanup(func() { removeAccountAfterCascadeHook = nil })

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "alice@example.com", "--yes"})

	require.ErrorIs(root.Execute(), store.ErrSyncAlreadyActive)
	assert.False(t, touchedCache, "refused removal must not rebuild the analytics cache")
}

func TestRemoveAccountCmd_RequiresEmail(t *testing.T) {
	root := newTestRootCmd()
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account"})

	require.Error(t, root.Execute(), "expected error for missing email arg")
}

func TestRemoveAccountCmd_NotFound(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{
		"remove-account", "nobody@example.com", "--yes",
	})

	err := root.Execute()
	require.Error(err, "expected error for unknown email")
	assert.ErrorContains(t, err, "no account found")
}

func TestRemoveAccountCmd_WithYesFlag(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	_, err := s.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(err, "create source")
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{
		"remove-account", "test@example.com", "--yes",
	})

	require.NoError(root.Execute(), "remove-account --yes")

	// Verify account is gone
	s, err = store.Open(dbPath)
	require.NoError(err, "reopen store")
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema(), "reinit schema")

	src, err := s.GetSourceByIdentifier(t.Context(), "test@example.com")
	require.ErrorIs(err, store.ErrSourceNotFound, "GetSourceByIdentifier")
	assert.Nil(t, src, "account should be removed after --yes")
}

func TestRemoveNonMatrixAccountDoesNotWaitForMatrixLifecycleLock(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	_, err := s.GetOrCreateSource(sourceTypeGmail, "test@example.com")
	require.NoError(err)
	require.NoError(s.Close())
	testCfg := &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	ctx := testInvocationContext(t.Context(), testCfg, invocationOptions{})

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	releaseMatrixLock := sync.OnceFunc(func() { close(releaseLock) })
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- matrixsource.WithCredentialLifecycleLock(testCfg.TokensDir(), func() error {
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	t.Cleanup(func() {
		releaseMatrixLock()
		assert.NoError(t, <-lockDone)
	})
	select {
	case <-lockHeld:
	case <-time.After(5 * time.Second):
		require.FailNow("Matrix lifecycle lock was not acquired")
	}
	// Observe account deletion while the Matrix lock is held. Pause here so
	// the analytics rebuild cannot consume the deadline for that observation.
	cascadeFinished := make(chan struct{})
	resumeCache := make(chan struct{})
	removeAccountAfterCascadeHook = func() {
		close(cascadeFinished)
		<-resumeCache
	}
	removeDone := make(chan error, 1)
	go func() { removeDone <- executeRemoveAccount(t, ctx) }()
	finishRemoval := sync.OnceFunc(func() {
		releaseMatrixLock()
		close(resumeCache)
		// Join the command before resetting its hook or removing its fixtures.
		err := <-removeDone
		removeAccountAfterCascadeHook = nil
		assert.NoError(t, err)
	})
	t.Cleanup(finishRemoval)
	select {
	case <-cascadeFinished:
	case <-time.After(5 * time.Second):
		require.FailNow("unrelated account removal waited for Matrix lifecycle lock")
	}
	finishRemoval()
}

func TestRemoveAccountCmd_LiveSQLWhileRemovalPausedAfterCascade(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := testConfigValue()
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedQueryableMessageWithAttachment(t, s)
	src, err := s.GetOrCreateSource(sourceTypeGmail, "kept@example.com")
	require.NoError(err)
	convID, err := s.EnsureConversation(t.Context(), src.ID, "kept-thread", "Kept")
	require.NoError(err)
	senderID, err := s.EnsureParticipant("kept@example.com", "Kept", "example.com")
	require.NoError(err)
	msgID, err := s.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "kept-message",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
	})
	require.NoError(err)
	require.NoError(s.ReplaceMessageRecipients(msgID, "from", []int64{senderID}, []string{""}))
	t.Cleanup(func() { require.NoError(s.Close()) })
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_, err = cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err)
	engine, err := analytics.Open(t.Context(), cfg.AnalyticsDir(), "", s.DB(), query.DuckDBOptions{LiveSQLWhenCacheUnavailable: true})
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })
	strict, err := analytics.Open(t.Context(), cfg.AnalyticsDir(), "", s.DB())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(strict.Close()) })
	cascadePaused := make(chan struct{})
	resumeRemoval := make(chan struct{})
	removeAccountAfterCascadeHook = func() {
		close(cascadePaused)
		<-resumeRemoval
	}
	removeDone := make(chan error, 1)
	go func() { removeDone <- executeRemoveAccount(t, testCtx) }()
	resumed := false
	t.Cleanup(func() {
		if !resumed {
			close(resumeRemoval)
			require.NoError(<-removeDone)
		}
		removeAccountAfterCascadeHook = nil
	})
	select {
	case <-cascadePaused:
	case <-time.After(5 * time.Second):
		require.FailNow("timed out waiting after account cascade")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	releaseRead, err := cachepub.AcquireCacheReadLock(ctx, cfg.AnalyticsDir())
	require.NoError(err, "removal must release the reader lock before rebuilding")
	_, markerErr := os.Stat(cachepub.CacheStatePath(cfg.AnalyticsDir()))
	releaseRead()
	require.ErrorIs(markerErr, os.ErrNotExist, "removal must invalidate the cache before the cascade")
	rows, err := engine.Aggregate(ctx, query.ViewSenders, query.DefaultAggregateOptions())
	require.NoError(err, "analytics must answer while removal is paused")
	// Keep the paused result check: the rebuilt cache cannot prove the cascade
	// had already removed the source while maintenance was still in progress.
	require.Len(rows, 1)
	assert.Equal("kept@example.com", rows[0].Key)
	close(resumeRemoval)
	resumed = true
	require.NoError(<-removeDone)
	rows, err = strict.Aggregate(t.Context(), query.ViewSenders, query.DefaultAggregateOptions())
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal("kept@example.com", rows[0].Key)
}

// TestRemoveAccountCmd_FailedCacheRebuildInvalidatesSyncState pins that a
// failed post-removal cache rebuild can never leave the pre-removal cache
// looking fresh: cascading deletion also removes the sync history that
// staleness probes compare against, so the sync state must be gone and the
// next probe must demand a full rebuild.
func TestRemoveAccountCmd_FailedCacheRebuildInvalidatesSyncState(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedMessageWithAttachment(t, s, "test@example.com",
		"thread1", "msg1", "aa/bb/a.pdf", "hash-a")
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	_, err := cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err, "initial cache build")
	stateFile := filepath.Join(cfg.AnalyticsDir(), "_last_sync.json")
	_, err = os.Stat(stateFile)
	require.NoError(err, "sync state exists after initial build")

	cachebuild.BuildCacheWriteStateFile = func(string, []byte, os.FileMode) error {
		return errors.New("simulated rebuild failure")
	}
	defer func() { cachebuild.BuildCacheWriteStateFile = cachebuild.WriteCacheStateFile }()

	err = executeRemoveAccount(t, testCtx)
	require.Error(err, "mandatory cache rebuild failure must reach the command")
	require.ErrorContains(err, "account was removed")
	require.ErrorContains(err, "analytics cache refresh failed")
	require.ErrorContains(err, "simulated rebuild failure")

	_, err = os.Stat(stateFile)
	assert.True(os.IsNotExist(err),
		"a failed rebuild must not leave the pre-removal sync state behind")
	staleness := cachebuild.NeedsBuild(dbPath, cfg.AnalyticsDir())
	assert.True(staleness.NeedsBuild && staleness.FullRebuild,
		"the pre-removal cache must never look fresh after a failed rebuild")
	readiness, inspectErr := cachepub.InspectCacheReadiness(cfg.AnalyticsDir())
	require.NoError(inspectErr)
	assert.Equal(cachepub.CacheInterrupted, readiness)

	s, openErr := store.Open(dbPath)
	require.NoError(openErr)
	defer func() { _ = s.Close() }()
	_, sourceErr := s.GetSourceByIdentifier(t.Context(), "test@example.com")
	require.ErrorIs(sourceErr, store.ErrSourceNotFound, "source deletion committed")

	_, lockErr := cachepub.AcquireReadyCacheReadLock(testCtx, cfg.AnalyticsDir())
	assert.ErrorIs(lockErr, cachepub.ErrCacheUnavailable)
}

func TestRemoveAccountCmd_CascadeFailureRestoresCache(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	attachmentPath := seedAttachmentFile(t, filepath.Join(tmpDir, "attachments"), "aa/bb/a.pdf", "attachment")

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedQueryableMessageWithAttachment(t, s)
	_, err := s.DB().ExecContext(t.Context(), `
		CREATE TRIGGER abort_source_delete
		BEFORE DELETE ON sources
		BEGIN
			SELECT RAISE(ABORT, 'simulated cascade failure');
		END`)
	require.NoError(err, "install aborting delete trigger")
	require.NoError(s.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	tokenPath := oauth.TokenFilePath(cfg.TokensDir(), "test@example.com")
	require.NoError(os.MkdirAll(filepath.Dir(tokenPath), 0o755))
	require.NoError(os.WriteFile(tokenPath, []byte("token"), 0o600))
	_, err = cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err, "initial cache build")

	err = executeRemoveAccount(t, testCtx)
	require.Error(err, "cascade failure must reach the command")
	require.ErrorContains(err, "simulated cascade failure")

	readiness, inspectErr := cachepub.InspectCacheReadiness(cfg.AnalyticsDir())
	require.NoError(inspectErr)
	assert.Equal(cachepub.CacheReady, readiness, "failed removal must restore the unchanged cache")
	assert.Equal(1, cachetest.CountCachedMessages(t, cfg.AnalyticsDir(), 0))

	s, err = store.Open(dbPath)
	require.NoError(err)
	defer func() { _ = s.Close() }()
	_, err = s.GetSourceByIdentifier(t.Context(), "test@example.com")
	require.NoError(err, "source remains after rolled-back cascade")
	_, err = os.Stat(attachmentPath)
	require.NoError(err, "attachment cleanup must not run after failed cascade")
	_, err = os.Stat(tokenPath)
	require.NoError(err, "credential cleanup must not run after failed cascade")
}

func TestRemoveAccountCmd_CascadeFailureJoinsRecoveryFailure(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedQueryableMessageWithAttachment(t, s)
	_, err := s.DB().ExecContext(t.Context(), `
		CREATE TRIGGER abort_source_delete
		BEFORE DELETE ON sources
		BEGIN
			SELECT RAISE(ABORT, 'simulated cascade failure');
		END`)
	require.NoError(err)
	require.NoError(s.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	_, err = cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err, "initial cache build")

	cachebuild.BuildCacheWriteStateFile = func(string, []byte, os.FileMode) error {
		return errors.New("simulated recovery failure")
	}
	t.Cleanup(func() { cachebuild.BuildCacheWriteStateFile = cachebuild.WriteCacheStateFile })

	err = executeRemoveAccount(t, testCtx)
	require.Error(err)
	require.ErrorContains(err, "simulated cascade failure")
	require.ErrorContains(err, "simulated recovery failure")
	readiness, inspectErr := cachepub.InspectCacheReadiness(cfg.AnalyticsDir())
	require.NoError(inspectErr)
	assert.Equal(cachepub.CacheInterrupted, readiness)
}

func TestRemoveAccountCmd_LockFailureLeavesSourceUntouched(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedQueryableMessageWithAttachment(t, s)
	require.NoError(s.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	_, err := cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err, "initial cache build")

	statePath := cachepub.CacheStatePath(cfg.AnalyticsDir())
	require.NoError(os.Remove(statePath))
	require.NoError(os.Mkdir(statePath, 0o755))
	require.NoError(os.WriteFile(filepath.Join(statePath, "keep"), []byte("x"), 0o600))

	err = executeRemoveAccount(t, testCtx)
	require.Error(err, "invalidation failure must abort removal")
	require.ErrorContains(err, "invalidate")

	s, err = store.Open(dbPath)
	require.NoError(err)
	defer func() { _ = s.Close() }()
	_, err = s.GetSourceByIdentifier(t.Context(), "test@example.com")
	require.NoError(err, "source must remain when cache protection cannot be established")
}

// TestRemoveAccountCmd_LastAccountLeavesReadableEmptyCache pins that
// removing the only account still leaves a queryable cache: a running daemon
// keeps its DuckDB engine, so read_parquet over the messages glob must
// return zero rows instead of failing on an empty directory.
func TestRemoveAccountCmd_LastAccountLeavesReadableEmptyCache(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	seedQueryableMessageWithAttachment(t, s)
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	_, err := cachebuild.Build(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	require.NoError(err, "initial cache build")
	require.Equal(1, cachetest.CountCachedMessages(t, cfg.AnalyticsDir(), 0), "the cache starts with a message to remove")

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "test@example.com", "--yes"})
	require.NoError(root.Execute(), "remove last account")

	require.Equal(0, cachetest.CountCachedMessages(t, cfg.AnalyticsDir(), 0),
		"the messages glob must stay readable and empty after removing the last account")
}

func TestRemoveAccountCmd_DuplicateIdentifierRequiresType(
	t *testing.T,
) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	_, err := s.GetOrCreateSource("gmail", "dup@example.com")
	require.NoError(err, "create gmail source")
	_, err = s.GetOrCreateSource("mbox", "dup@example.com")
	require.NoError(err, "create mbox source")
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	// Without --type should fail
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{
		"remove-account", "dup@example.com", "--yes",
	})

	err = root.Execute()
	require.Error(err, "expected error for ambiguous identifier")
	require.ErrorContains(err, "ambiguous")

	// With --type should succeed
	root2 := newTestRootCmd()
	root2.SetContext(testCtx)
	root2.AddCommand(newRemoveAccountLocalTestCmd())
	root2.SetArgs([]string{
		"remove-account", "dup@example.com",
		"--yes", "--type", "mbox",
	})

	require.NoError(root2.Execute(), "remove-account --type mbox")

	// Verify only mbox source was removed
	s, err = store.Open(dbPath)
	require.NoError(err, "reopen store")
	defer func() { _ = s.Close() }()
	require.NoError(s.InitSchema(), "reinit schema")

	sources, err := s.GetSourcesByIdentifier("dup@example.com")
	require.NoError(err, "GetSourcesByIdentifier")
	require.Len(sources, 1)
	assert.Equal("gmail", sources[0].SourceType, "remaining source type")
}

func TestRemoveAccountCmd_RemovesTokenPerSourceType(t *testing.T) {
	tests := []struct {
		name        string
		sourceType  string
		identifier  string
		args        []string
		microsoft   config.MicrosoftConfig
		writeToken  func(t *testing.T, tokensDir string) string
		wantRemoved bool
	}{
		{
			name: "gmail", sourceType: "gmail", identifier: "tok@example.com",
			args: []string{"remove-account", "tok@example.com", "--yes"},
			writeToken: func(t *testing.T, tokensDir string) string {
				t.Helper()
				path := oauth.TokenFilePath(tokensDir, "tok@example.com")
				require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600), "write token")
				return path
			},
			wantRemoved: true,
		},
		{
			name: "teams graph token", sourceType: "teams", identifier: "tok@example.com",
			args:      []string{"remove-account", "tok@example.com", "--yes", "--type", "teams"},
			microsoft: config.MicrosoftConfig{ClientID: "client-id"},
			writeToken: func(t *testing.T, tokensDir string) string {
				t.Helper()
				path := microsoft.NewGraphManager("client-id", "", "", tokensDir, nil).TokenPath("tok@example.com")
				require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600), "write teams token")
				return path
			},
			wantRemoved: true,
		},
		{
			name: "circleback", sourceType: sourceTypeCircleback, identifier: "tok@example.com",
			args: []string{"remove-account", "tok@example.com", "--yes", "--type", sourceTypeCircleback},
			writeToken: func(t *testing.T, tokensDir string) string {
				t.Helper()
				path := circleback.NewManager("", tokensDir, nil).TokenPath("tok@example.com")
				require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600), "write circleback token")
				return path
			},
			wantRemoved: true,
		},
		{
			name: "slack", sourceType: sourceTypeSlack, identifier: "T01:UME",
			args: []string{"remove-account", "T01:UME", "--yes", "--type", sourceTypeSlack},
			writeToken: func(t *testing.T, tokensDir string) string {
				t.Helper()
				require.NoError(t, slack.SaveToken(tokensDir, "T01", "testers", "UME", "xoxp-test"), "write slack token")
				path := filepath.Join(tokensDir, "slack_T01_UME.json")
				require.FileExists(t, path, "slack token file must exist before removal")
				return path
			},
			wantRemoved: true,
		},
		{
			name: "non-gmail source keeps the token", sourceType: "mbox", identifier: "imp@example.com",
			args: []string{"remove-account", "imp@example.com", "--yes"},
			writeToken: func(t *testing.T, tokensDir string) string {
				t.Helper()
				path := oauth.TokenFilePath(tokensDir, "imp@example.com")
				require.NoError(t, os.WriteFile(path, []byte(`{}`), 0600), "write token")
				return path
			},
			wantRemoved: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfigValue()
			require := require.New(t)
			tmpDir := t.TempDir()
			tokensDir := filepath.Join(tmpDir, "tokens")
			require.NoError(os.MkdirAll(tokensDir, 0700), "mkdir tokens")

			s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
			_, err := s.GetOrCreateSource(tt.sourceType, tt.identifier)
			require.NoError(err, "create source")
			require.NoError(s.Close(), "close store")
			tokenPath := tt.writeToken(t, tokensDir)

			savedCfg := cfg
			t.Cleanup(func() { cfg = savedCfg })
			cfg = &config.Config{
				HomeDir:   tmpDir,
				Data:      config.DataConfig{DataDir: tmpDir},
				Microsoft: tt.microsoft,
			}
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(newRemoveAccountLocalTestCmd())
			root.SetArgs(tt.args)
			require.NoError(root.Execute(), "remove-account")

			_, err = os.Stat(tokenPath)
			assert.Equal(t, tt.wantRemoved, os.IsNotExist(err), "token file removal")
		})
	}
}

func TestRemoveAccountMicrosoftNamedApp(t *testing.T) {
	for _, graph := range []bool{false, true} {
		for _, dropped := range []bool{false, true} {
			t.Run(fmt.Sprintf("graph=%t/dropped=%t", graph, dropped), func(t *testing.T) {
				dir := t.TempDir()
				cfg := lifecycleTestConfig(dir)
				cfg.Analytics.AutoBuildCache = false
				cfg.Microsoft.Apps = map[string]config.MicrosoftApp{"orgb": {ClientID: "client-b"}}
				_, tokenDir, err := microsoftMailApp(cfg, "orgb")
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(tokenDir, 0o700))
				typ, identifier := sourceTypeIMAP, "imaps://user@example.com@outlook.office365.com:993"
				var path string
				if graph {
					typ, identifier = sourceTypeMSMail, "user@example.com"
					path = microsoft.NewGraphMailManager("", "", "", tokenDir, nil).TokenPath("user@example.com")
				} else {
					path = microsoft.NewManager("", "", "", tokenDir, nil).TokenPath("user@example.com")
				}
				require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
				require.NoError(t, os.MkdirAll(cfg.TokensDir(), 0o700))
				oldPath := microsoft.NewManager("", "", "", cfg.TokensDir(), nil).TokenPath("user@example.com")
				if graph {
					oldPath = microsoft.NewGraphMailManager("", "", "", cfg.TokensDir(), nil).TokenPath("user@example.com")
				}
				require.NoError(t, os.WriteFile(oldPath, []byte(`{}`), 0o600))
				st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
				src, err := st.GetOrCreateSource(typ, identifier)
				require.NoError(t, err)
				require.NoError(t, st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "orgb", Valid: true}))
				if !graph {
					require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), src.ID, `{"username":"user@example.com","auth_method":"xoauth2"}`))
				}
				require.NoError(t, st.Close())
				if dropped {
					delete(cfg.Microsoft.Apps, "orgb")
				}
				root := newTestRootCmd()
				root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
				root.AddCommand(newRemoveAccountLocalTestCmd())
				root.SetArgs([]string{"remove-account", identifier, "--yes", "--type", typ})
				captureStderrDuring(t, func() { require.NoError(t, root.Execute()) })
				_, err = os.Stat(path)
				assert.True(t, os.IsNotExist(err))
				_, err = os.Stat(oldPath)
				assert.True(t, os.IsNotExist(err), "remove the previous app's token")
				st, err = store.Open(filepath.Join(dir, "msgvault.db"))
				require.NoError(t, err)
				defer func() { _ = st.Close() }()
				_, err = st.GetSourceByID(src.ID)
				require.ErrorIs(t, err, store.ErrSourceNotFound)
			})
		}
	}
}

func TestRemoveAccountKeepsSharedMicrosoftToken(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			dir := t.TempDir()
			cfg := lifecycleTestConfig(dir)
			cfg.Analytics.AutoBuildCache = false
			cfg.Microsoft.Apps = map[string]config.MicrosoftApp{"first": {ClientID: "client-a"}, "second": {ClientID: "client-b"}}
			if shared {
				cfg.Microsoft.Apps["second"] = config.MicrosoftApp{ClientID: "client-a"}
			}
			_, tokenDir, err := microsoftMailApp(cfg, "first")
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(tokenDir, 0o700))
			path := microsoft.NewManager("", "", "", tokenDir, nil).TokenPath("user@example.com")
			require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
			st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
			var removedID int64
			for i, host := range []string{"outlook.office365.com", "outlook.office.com"} {
				src, err := st.GetOrCreateSource(sourceTypeIMAP, "imaps://user@example.com@"+host+":993")
				require.NoError(t, err)
				app := []string{"first", "second"}[i]
				require.NoError(t, st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: app, Valid: true}))
				require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), src.ID, `{"username":"user@example.com","auth_method":"xoauth2"}`))
				if i == 0 {
					removedID = src.ID
				}
			}
			_, _, err = st.RemoveSourceSerialized(t.Context(), removedID)
			require.NoError(t, err)
			used, err := microsoftMailTokenInUse(st, cfg, "user@example.com", path, false)
			require.NoError(t, err)
			assert.Equal(t, shared, used)
		})
	}
}

func TestMicrosoftGraphTokenUseByRemainingSource(t *testing.T) {
	dir := t.TempDir()
	cfg := lifecycleTestConfig(dir)
	cfg.Microsoft.Apps = map[string]config.MicrosoftApp{"first": {ClientID: "client-a"}, "second": {ClientID: "client-a"}}
	_, tokenDir, err := microsoftMailApp(cfg, "first")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(tokenDir, 0o700))
	mgr := microsoft.NewGraphMailManager("", "", "", tokenDir, nil)
	require.NoError(t, os.WriteFile(mgr.TokenPath("user@example.com"), []byte(`{}`), 0o600))
	_, caseErr := os.Stat(mgr.TokenPath("USER@example.com"))
	if caseErr != nil {
		require.ErrorIs(t, caseErr, os.ErrNotExist)
	}
	require.NoError(t, os.WriteFile(mgr.TokenPath("USER@example.com"), []byte(`{}`), 0o600))
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	src, err := st.GetOrCreateSource(sourceTypeMSMail, "USER@example.com")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "second", Valid: true}))
	used, err := microsoftMailTokenInUse(st, cfg, "USER@example.com", mgr.TokenPath("USER@example.com"), true)
	require.NoError(t, err)
	assert.True(t, used)
	if errors.Is(caseErr, os.ErrNotExist) {
		used, err = microsoftMailTokenInUse(st, cfg, "user@example.com", mgr.TokenPath("user@example.com"), true)
		require.NoError(t, err)
		assert.False(t, used)
	}
	cfg.Microsoft.Apps["second"] = config.MicrosoftApp{ClientID: "client-b"}
	used, err = microsoftMailTokenInUse(st, cfg, "USER@example.com", mgr.TokenPath("USER@example.com"), true)
	require.NoError(t, err)
	assert.False(t, used)
	_, otherDir, err := microsoftMailApp(cfg, "second")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(otherDir, 0o700))
	otherPath := microsoft.NewGraphMailManager("", "", "", otherDir, nil).TokenPath("USER@example.com")
	require.NoError(t, os.Link(mgr.TokenPath("USER@example.com"), otherPath))
	used, err = microsoftMailTokenInUse(st, cfg, "USER@example.com", mgr.TokenPath("USER@example.com"), true)
	require.NoError(t, err)
	assert.True(t, used)
}

func TestRemoveAccountCmd_MSCalendarRemovesTokenAfterLastCalendar(t *testing.T) {
	requirements := require.New(t)
	tmpDir := t.TempDir()
	tokensDir := filepath.Join(tmpDir, "tokens")
	requirements.NoError(os.MkdirAll(tokensDir, 0700))
	s, err := store.Open(filepath.Join(tmpDir, "msgvault.db"))
	requirements.NoError(err)
	requirements.NoError(s.InitSchema())
	for _, id := range []string{"cal-a", "cal-b"} {
		src, err := s.GetOrCreateSource(mscalendar.SourceType, "tok@example.com/"+id)
		requirements.NoError(err)
		requirements.NoError(s.UpdateSourceSyncConfig(t.Context(), src.ID, `{"account_email":"tok@example.com","calendar_id":"`+id+`"}`))
	}
	_ = s.Close()
	tokenPath := microsoft.NewGraphCalendarManager("client-id", "", "", tokensDir, nil).TokenPath("tok@example.com")
	requirements.NoError(os.WriteFile(tokenPath, []byte(`{}`), 0600))

	cfg := &config.Config{
		HomeDir:   tmpDir,
		Data:      config.DataConfig{DataDir: tmpDir},
		Microsoft: config.MicrosoftConfig{ClientID: "client-id"},
	}
	remove := func(id string) {
		root := newTestRootCmd()
		root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		root.AddCommand(newRemoveAccountLocalTestCmd())
		root.SetArgs([]string{"remove-account", "tok@example.com/" + id, "--yes", "--type", mscalendar.SourceType})
		requirements.NoError(root.Execute())
	}
	remove("cal-a")
	requirements.FileExists(tokenPath, "another calendar still uses the token")
	remove("cal-b")
	requirements.NoFileExists(tokenPath)
}

func TestRemoveAccountCmd_DiscordDeletesTokenOnlyAfterFinalBotReference(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	first, err := st.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)
	second, err := st.GetOrCreateSource(sourceTypeDiscord, "223456789012345678")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), first.ID, sql.NullString{String: "archive", Valid: true}))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), second.ID, sql.NullString{String: "archive", Valid: true}))
	require.NoError(st.Close())

	manager := discord.NewTokenManager(filepath.Join(tmpDir, "tokens"))
	require.NoError(manager.Save(discord.NewTokenRecord(
		"333456789012345678", "archive-bot", "synthetic-secret", "archive",
	)))
	tokenPath := manager.TokenPath("333456789012345678")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	remove := func(guildID string) {
		root := newTestRootCmd()
		root.SetContext(testCtx)
		root.AddCommand(newRemoveAccountLocalTestCmd())
		root.SetArgs([]string{"remove-account", guildID, "--yes", "--type", sourceTypeDiscord})
		require.NoError(root.Execute())
	}
	remove(first.Identifier)
	_, err = os.Stat(tokenPath)
	require.NoError(err, "shared bot token must remain while another guild uses it")

	remove(second.Identifier)
	_, err = os.Stat(tokenPath)
	assert.True(os.IsNotExist(err), "final Discord source removal must delete its bot credential")
}

func TestRemoveAccountCmd_DiscordPreservesTokenDuringActiveSync(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	source, err := st.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)
	_, err = st.StartSync(source.ID, "discord")
	require.NoError(err)

	manager := discord.NewTokenManager(filepath.Join(tmpDir, "tokens"))
	require.NoError(manager.Save(discord.NewTokenRecord(
		"333456789012345678", "archive-bot", "synthetic-secret", "",
	)))
	tokenPath := manager.TokenPath("333456789012345678")
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", source.Identifier, "--yes", "--type", sourceTypeDiscord})
	require.NoError(root.Execute())
	_, err = os.Stat(tokenPath)
	assert.NoError(t, err, "forced removal during an active sync must preserve Discord credentials")
}

func TestRemoveAccountCmd_DiscordPreservesTokenWhenRemainingBindingCannotResolve(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))
	removed, err := st.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)
	remaining, err := st.GetOrCreateSource(sourceTypeDiscord, "223456789012345678")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), removed.ID, sql.NullString{String: "archive", Valid: true}))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), remaining.ID, sql.NullString{String: "missing", Valid: true}))
	require.NoError(st.Close())

	manager := discord.NewTokenManager(filepath.Join(tmpDir, "tokens"))
	require.NoError(manager.Save(discord.NewTokenRecord(
		"333456789012345678", "archive-bot", "synthetic-secret", "archive",
	)))
	tokenPath := manager.TokenPath("333456789012345678")
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	readStderr := captureStderr(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", removed.Identifier, "--yes", "--type", sourceTypeDiscord})
	require.NoError(root.Execute())
	warning := readStderr()
	assert.Contains(warning, "credential was preserved")
	assert.NotContains(warning, "synthetic-secret")
	_, err = os.Stat(tokenPath)
	assert.NoError(err, "unresolved remaining source must conservatively preserve token")
}

func TestDiscordAddLifecycleBlocksFinalCredentialRemovalUntilGuildRegistration(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	first, err := st.GetOrCreateSource(sourceTypeDiscord, "113456789012345678")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), first.ID, sql.NullString{String: "archive", Valid: true}))

	manager := discord.NewTokenManager(filepath.Join(tmpDir, "tokens"))
	record := discord.NewTokenRecord(
		"333456789012345678", "archive-bot", "synthetic-secret", "archive",
	)
	require.NoError(manager.Save(record))
	tokenPath := manager.TokenPath(record.BotUserID)

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	credentialSaved := make(chan struct{})
	resumeAdd := make(chan struct{})
	addDiscordAfterCredentialSaveHook = func() {
		close(credentialSaved)
		<-resumeAdd
	}
	t.Cleanup(func() { addDiscordAfterCredentialSaveHook = nil })

	addDone := make(chan error, 1)
	go func() {
		addDone <- saveAndRegisterDiscordCredential(
			t.Context(),
			st, manager, record,
			[]discord.Guild{{ID: "223456789012345678", Name: "Second Guild"}},
			discordCommandDeps{
				registerGuild:        registerDiscordGuild,
				postSourceMigrations: func(*store.Store) error { return nil },
			},
		)
	}()
	select {
	case <-credentialSaved:
	case err := <-addDone:
		require.FailNow("Discord add ended before lifecycle pause", "error: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow("timed out waiting for Discord credential save")
	}

	removeReachedLifecycleLock := make(chan struct{})
	removeAccountBeforeDiscordLifecycleLockHook = func() {
		close(removeReachedLifecycleLock)
	}
	t.Cleanup(func() { removeAccountBeforeDiscordLifecycleLockHook = nil })

	removalFinishedCascade := make(chan struct{})
	removeAccountAfterCascadeHook = func() { close(removalFinishedCascade) }
	t.Cleanup(func() { removeAccountAfterCascadeHook = nil })

	removeDone := make(chan error, 1)
	go func() {
		root := newTestRootCmd()
		root.SetContext(testCtx)
		root.AddCommand(newRemoveAccountLocalTestCmd())
		root.SetArgs([]string{"remove-account", first.Identifier, "--yes", "--type", sourceTypeDiscord})
		removeDone <- root.Execute()
	}()
	select {
	case <-removeReachedLifecycleLock:
	case err := <-removeDone:
		require.FailNow("removal ended before reaching Discord lifecycle lock", "error: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow("timed out waiting for removal to reach Discord lifecycle lock")
	}
	select {
	case err := <-removeDone:
		require.FailNow("removal bypassed Discord lifecycle lock", "error: %v", err)
	case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the paused Discord add holds the lifecycle lock
	}

	close(resumeAdd)
	waitResult := func(label string, result <-chan error) error {
		select {
		case err := <-result:
			return err
		case <-time.After(5 * time.Second):
			require.FailNow("timed out waiting for Discord lifecycle operation", "operation: %s", label)
			return errors.New("unreachable timeout")
		}
	}
	require.NoError(waitResult("add", addDone))
	select {
	case <-removalFinishedCascade:
	case <-time.After(5 * time.Second):
		require.FailNow("timed out waiting for Discord removal cascade")
	}
	// Cache rebuilding follows the lifecycle operation and is bounded by the
	// package timeout, not the deadline for observing the cascade.
	require.NoError(<-removeDone)
	require.NoError(st.Close())
	_, err = os.Stat(tokenPath)
	require.NoError(err, "credential must survive because the newly registered guild references it")

	check, err := store.Open(dbPath)
	require.NoError(err)
	defer func() { require.NoError(check.Close()) }()
	_, err = check.GetSourceByIdentifier(t.Context(), first.Identifier)
	require.ErrorIs(err, store.ErrSourceNotFound)
	second, err := check.GetSourceByIdentifier(t.Context(), "223456789012345678")
	require.NoError(err)
	assert.Equal(sourceTypeDiscord, second.SourceType)
}

func TestRemoveAccountCmd_RemovesNotionMeetingSource(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_, err := st.GetOrCreateSource(sourceTypeNotionMeetings, "notion-personal")
	require.NoError(err)
	require.NoError(st.Close())

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{
		"remove-account", "notion-personal", "--yes", "--type", sourceTypeNotionMeetings,
	})
	require.NoError(root.Execute())

	check, err := store.Open(dbPath)
	require.NoError(err)
	defer func() { require.NoError(check.Close()) }()
	_, err = check.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeNotionMeetings, "notion-personal")
	require.ErrorIs(err, store.ErrSourceNotFound)
}

func TestResolveSource_IMAPDisplayName(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	// Create an IMAP source whose identifier is a URL, display_name is the email.
	src, err := s.GetOrCreateSource("imap", "imaps://user%40outlook.com@outlook.office365.com:993")
	require.NoError(err, "create source")
	require.NoError(s.UpdateSourceDisplayName(src.ID, "user@outlook.com"), "set display name")
	_ = s.Close()

	s2, err := store.Open(dbPath)
	require.NoError(err, "reopen store")
	require.NoError(s2.InitSchema(), "reinit schema")
	defer func() { _ = s2.Close() }()

	found, err := resolveSource(s2, "user@outlook.com", "")
	require.NoError(err, "resolveSource by display name")
	assert.Equal(t, "imaps://user%40outlook.com@outlook.office365.com:993", found.Identifier, "identifier should be IMAP URL")
}

func TestRemoveAccountCmd_ClosedStdinReturnsError(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_, err := s.GetOrCreateSource("gmail", "eof@example.com")
	require.NoError(err, "create source")
	_ = s.Close()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	// Replace stdin with a closed pipe to simulate EOF
	r, w, err := os.Pipe()
	require.NoError(err, "create pipe")
	_ = w.Close()

	origStdin := os.Stdin
	os.Stdin = r
	defer func() {
		os.Stdin = origStdin
		_ = r.Close()
	}()

	// Run WITHOUT --yes so it tries to read confirmation
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "eof@example.com"})

	err = root.Execute()
	require.Error(err, "expected error when stdin is closed")
	assert.ErrorContains(t, err, "use --yes")
}

func TestRemoveAccountCommandStorePreservesSharedGrant(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			commands := config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			cfg.OAuth.Tokens = commands
			var revoked atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assert.NoError(r.ParseForm()) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal("example-refresh", r.Form.Get("refresh_token"))
				w.Header().Set("Content-Type", "application/json")
				if revoked.Load() > 0 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
					return
				}
				_, _ = io.WriteString(w, `{"access_token":"remaining-access","token_type":"Bearer","expires_in":3600}`)
			}))
			defer provider.Close()
			cfg.OAuth.ClientSecretsCommand = append(testutil.SecretCommand(t, "echo"), fmt.Sprintf(`{"installed":{"client_id":"example-client","client_secret":"example-secret","token_uri":%q,"redirect_uris":["http://localhost"]}}`, provider.URL))
			previous := http.DefaultTransport
			http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == "https://oauth2.googleapis.com/revoke" {
					revoked.Add(1)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
				}
				return previous.RoundTrip(r)
			})
			defer func() { http.DefaultTransport = previous }()
			tokenStore := oauth.NewTokenStore(cfg.TokensDir(), commands)
			token := []byte(`{"access_token":"expired","refresh_token":"example-refresh","expiry":"2000-01-01T00:00:00Z","client_id":"example-client","scopes":["https://www.googleapis.com/auth/gmail.readonly"]}`)
			const removedEmail, remainingEmail = "user.name@gmail.com", "username@gmail.com"
			require.NoError(tokenStore.Write(t.Context(), removedEmail, token))
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			removed, err := st.GetOrCreateSource("gmail", removedEmail)
			require.NoError(err)
			if shared {
				_, err = st.GetOrCreateSource("gmail", remainingEmail)
				require.NoError(err)
				require.NoError(tokenStore.Write(t.Context(), remainingEmail, token))
			}
			require.NoError(st.Close())
			cmd := newRemoveAccountLocalTestCmd()
			cmd.SetContext(withTestConfig(t, cfg))
			cmd.SetArgs([]string{"--source-id", strconv.FormatInt(removed.ID, 10), "--yes"})
			if err := cmd.Execute(); err != nil {
				// Cache rebuilding follows credential cleanup and has its own regression tests.
				require.ErrorContains(err, "account was removed, but analytics cache refresh failed")
			}
			_, err = tokenStore.Read(t.Context(), removedEmail)
			require.ErrorIs(err, os.ErrNotExist)
			if shared {
				assert.Zero(revoked.Load())
				credentials, err := cfg.OAuth.CredentialsFor("")
				require.NoError(err)
				mgr, err := oauth.NewManagerWithCredentials(t.Context(), credentials, cfg.TokensDir(), commands, nil, oauth.ScopesGmailReadonly)
				require.NoError(err)
				source, err := mgr.TokenSource(t.Context(), remainingEmail)
				require.NoError(err)
				remaining, err := source.Token()
				require.NoError(err)
				assert.Equal("remaining-access", remaining.AccessToken)
			} else {
				assert.EqualValues(1, revoked.Load())
			}
		})
	}
}

func TestRemoveAccountMatrixPreservesMergedDestinationCredentials(t *testing.T) {
	for _, merged := range []bool{false, true} {
		name := "ordinary"
		if merged {
			name = "merged"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "msgvault.db")
			var logouts atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(http.MethodPost, r.Method)
				assert.Equal("/_matrix/client/v3/logout", r.URL.Path)
				logouts.Add(1)
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(server.Close)
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			destination, err := st.GetOrCreateSource(sourceTypeMatrix, "@archive:example.org")
			require.NoError(err)
			if merged {
				history, err := st.GetOrCreateSource(sourceTypeMatrix, "@history:example.org")
				require.NoError(err)
				_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: history.ID, IntoSourceID: destination.ID})
				require.NoError(err)
			}
			testCfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
			credentials := matrixsource.Credentials{
				Homeserver: server.URL, UserID: destination.Identifier,
				DeviceID: "ARCHIVEDEVICE", AccessToken: "synthetic-token",
			}
			require.NoError(matrixsource.SaveCredentials(testCfg.TokensDir(), credentials))
			root := newTestRootCmd()
			root.SetContext(testInvocationContext(t.Context(), testCfg, invocationOptions{}))
			root.AddCommand(newRemoveAccountLocalTestCmd())
			root.SetArgs([]string{"remove-account", destination.Identifier, "--type", sourceTypeMatrix, "--yes"})

			if merged {
				// Refusal must precede stdin confirmation, even without --yes.
				root.SetArgs([]string{"remove-account", destination.Identifier, "--type", sourceTypeMatrix})
			}

			removeErr := root.Execute()

			_, sourceErr := st.GetSourceByID(destination.ID)
			if merged {
				require.ErrorIs(removeErr, store.ErrSourceMergeParticipant)
				require.NoError(sourceErr)
				assert.Zero(logouts.Load(), "refused removal must not revoke the device")
				retained, err := matrixsource.LoadCredentials(testCfg.TokensDir(), destination.Identifier)
				require.NoError(err)
				assert.Equal(credentials, retained)
			} else {
				require.NoError(removeErr)
				require.ErrorIs(sourceErr, store.ErrSourceNotFound)
				exists, err := matrixsource.CredentialsExist(testCfg.TokensDir(), destination.Identifier)
				require.NoError(err)
				assert.False(exists)
				assert.Equal(int64(1), logouts.Load())
			}
		})
	}
}

func TestRemoveAccountMatrixFencesMergeDuringLogout(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	destination, err := st.GetOrCreateSource(sourceTypeMatrix, "@archive:example.org")
	require.NoError(err)
	history, err := st.GetOrCreateSource(sourceTypeMatrix, "@history:example.org")
	require.NoError(err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	logoutStarted := make(chan struct{})
	resumeLogout := make(chan struct{})
	releaseLogout := sync.OnceFunc(func() { close(resumeLogout) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodPost, r.Method)
		assert.Equal("/_matrix/client/v3/logout", r.URL.Path)
		close(logoutStarted)
		select {
		case <-resumeLogout:
			_, _ = w.Write([]byte(`{}`))
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	defer releaseLogout()
	testCfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
	require.NoError(matrixsource.SaveCredentials(testCfg.TokensDir(), matrixsource.Credentials{
		Homeserver: server.URL, UserID: destination.Identifier,
		DeviceID: "ARCHIVEDEVICE", AccessToken: "synthetic-token",
	}))
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(ctx, testCfg, invocationOptions{}))
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", destination.Identifier, "--type", sourceTypeMatrix, "--yes"})
	removed := make(chan error, 1)
	go func() { removed <- root.Execute() }()
	select {
	case <-logoutStarted:
	case <-ctx.Done():
		require.FailNow("removal did not reach Matrix logout")
	}

	_, mergeErr := st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: history.ID, IntoSourceID: destination.ID})
	releaseLogout()
	select {
	case err := <-removed:
		require.NoError(err)
	case <-ctx.Done():
		require.FailNow("removal did not finish after logout")
	}
	require.ErrorIs(mergeErr, store.ErrSyncAlreadyActive, "logout must own the destination until removal commits")
	_, err = st.GetSourceByID(destination.ID)
	require.ErrorIs(err, store.ErrSourceNotFound)
	history, err = st.GetSourceByID(history.ID)
	require.NoError(err)
	assert.Zero(history.MergedIntoSourceID, "the refused merge must not retire its source")
}

func TestRemoveMicrosoftMailTokensPreservesRemainingSource(t *testing.T) {
	dir := t.TempDir()
	cfg := lifecycleTestConfig(dir)
	cfg.Microsoft.ClientID = "default-client"
	cfg.Microsoft.Apps = map[string]config.MicrosoftApp{"work": {ClientID: "work-client"}}
	_, namedDir, err := microsoftMailApp(cfg, "work")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(namedDir, 0o700))
	defaultPath := microsoft.NewManager("", "", "", cfg.TokensDir(), nil).TokenPath("user@example.com")
	namedPath := microsoft.NewManager("", "", "", namedDir, nil).TokenPath("user@example.com")
	require.NoError(t, os.WriteFile(defaultPath, []byte(`{}`), 0o600))
	require.NoError(t, os.WriteFile(namedPath, []byte(`{}`), 0o600))
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	removed, err := st.GetOrCreateSource(sourceTypeIMAP, "imaps://user@example.com@outlook.office.com:993")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceOAuthApp(t.Context(), removed.ID, sql.NullString{String: "work", Valid: true}))
	remaining, err := st.GetOrCreateSource(sourceTypeIMAP, "imaps://user@example.com@outlook.office365.com:993")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), remaining.ID, `{"username":"user@example.com","auth_method":"xoauth2"}`))
	_, _, err = st.RemoveSourceSerialized(t.Context(), removed.ID)
	require.NoError(t, err)
	removed.OAuthApp = sql.NullString{String: "work", Valid: true}
	require.NoError(t, removeMicrosoftMailTokens(st, cfg, testDiscardLogger(), removed, "user@example.com", false))
	_, err = os.Stat(defaultPath)
	require.NoError(t, err)
	_, err = os.Stat(namedPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func runRemoveTelegramAccount(t *testing.T, logOutErr error) (*config.Config, string, int64, []string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	require.NoError(t, s.Close())

	testCfg := &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	require.NoError(t, telegramsync.SaveCredentials(testCfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"live"}`),
	}))
	var calls []string
	prev := telegramLogOut
	t.Cleanup(func() { telegramLogOut = prev })
	telegramLogOut = func(_ context.Context, creds telegramsync.Credentials, _ string) error {
		calls = append(calls, string(creds.Session))
		return logOutErr
	}

	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), testCfg, invocationOptions{}))
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "user42", "--type", telegramsync.SourceType, "--yes"})
	err = root.Execute()
	if logOutErr == nil {
		require.NoError(t, err)
	} else {
		require.ErrorContains(t, err, "account was not removed")
	}
	return testCfg, dbPath, source.ID, calls
}

func TestRemoveTelegramAccountLogsOutBeforeDelete(t *testing.T) {
	cfg, dbPath, sourceID, calls := runRemoveTelegramAccount(t, nil)

	assert.Equal(t, []string{`{"session":"live"}`}, calls)
	_, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.ErrorIs(t, err, telegramsync.ErrNoCredentials)
	s, err := store.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.GetSourceByID(sourceID)
	require.Error(t, err)
}

func TestRemoveTelegramAccountKeepsSourceWhenLogoutFails(t *testing.T) {
	cfg, dbPath, sourceID, calls := runRemoveTelegramAccount(t, errors.New("network down"))

	assert.Len(t, calls, 1)
	_, err := telegramsync.LoadCredentials(cfg.TokensDir(), 42)
	require.NoError(t, err)
	s, err := store.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.GetSourceByID(sourceID)
	require.NoError(t, err)
}

func TestRemoveTelegramAccountLogsOutPendingSessionToo(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := s.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(t, err)
	require.NoError(t, s.Close())

	testCfg := &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	require.NoError(t, telegramsync.SaveCredentials(testCfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"active"}`),
	}))
	require.NoError(t, telegramsync.SavePendingCredentials(testCfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"pending"}`),
	}))
	var calls []string
	prev := telegramLogOut
	t.Cleanup(func() { telegramLogOut = prev })
	telegramLogOut = func(_ context.Context, creds telegramsync.Credentials, _ string) error {
		calls = append(calls, string(creds.Session))
		return nil
	}

	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), testCfg, invocationOptions{}))
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "user42", "--type", telegramsync.SourceType, "--yes"})
	require.NoError(t, root.Execute())

	assert.Equal(t, []string{`{"session":"pending"}`, `{"session":"active"}`}, calls)
	_, hasPending, err := telegramsync.LoadPendingCredentials(testCfg.TokensDir(), 42)
	require.NoError(t, err)
	assert.False(t, hasPending)
	_, err = telegramsync.LoadCredentials(testCfg.TokensDir(), 42)
	require.ErrorIs(t, err, telegramsync.ErrNoCredentials)
	s, err = store.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	_, err = s.GetSourceByID(source.ID)
	require.Error(t, err)
}
