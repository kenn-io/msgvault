package cmd

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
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
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func TestExportEMLUsesLocalDaemonHTTPAndPreservesFileOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	raw := []byte("From: alice@example.com\r\nSubject: Raw\r\n\r\nBody")
	server, rawRequests := emlHTTPDaemon(t, raw)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	outputPath := filepath.Join(dataDir, "message.eml")
	var out bytes.Buffer
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)
	cmd.SetOut(&out)

	err := runExportEML(cmd, "gmail-raw", outputPath)
	require.NoError(err, "export-eml")

	got, err := os.ReadFile(outputPath)
	require.NoError(err, "read output")
	assert.Equal(raw, got, "raw MIME")
	assert.Equal(1, int(rawRequests.Load()), "raw endpoint calls")
	assert.Contains(out.String(), "Exported message to: "+outputPath, "stdout")
	assert.Contains(out.String(), "("+strconv.Itoa(len(raw))+" bytes)", "stdout size")
}

func TestExportEMLHTTPErrors(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		ref, wantError string
		wantCode       string
		wantExit       int
	}{
		{"too large", http.StatusRequestEntityTooLarge, `{"error":"original_message_too_large","message":"Original MIME exceeds the requested byte limit"}`, "gmail-raw", "", "original_message_too_large", 1},
		{"message missing", http.StatusNotFound, `{"error":"message_not_found","message":"Message not found"}`, "missing", "message not found: missing", "message_not_found", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			dataDir := t.TempDir()
			writeStatsHTTPDaemonRuntime(t, dataDir, emlHTTPErrorDaemon(t, tc.status, tc.body))
			testCtx := testInvocationContext(t.Context(), &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}, invocationOptions{})
			invocationFromContext(testCtx).options.useLocal = true
			cmd := &cobra.Command{Use: "export-eml"}
			cmd.SetContext(testCtx)
			var out bytes.Buffer
			cmd.SetOut(&out)

			err := runExportEML(cmd, tc.ref, filepath.Join(dataDir, "message.eml"))
			must.Error(err)
			classified := classifyCLIError(cmd, err)
			assert.Equal(t, tc.wantCode, classified.Code)
			assert.Equal(t, tc.wantExit, classified.ExitCode)
			assert.Empty(t, out.String(), "stdout")
			if tc.wantError != "" {
				must.ErrorContains(err, tc.wantError)
				assert.NotContains(t, err.Error(), "API error")
			}
		})
	}
}

func TestExportEMLRejectsNonMIMERaw(t *testing.T) {
	st := lendTestArchive(t)
	src, err := st.GetOrCreateSource("message_import", "north@example.test")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "room", "Room")
	require.NoError(t, err)
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "post-8",
			MessageType:     "chat_line",
		},
		RawMIME:   []byte(`{"external_id":"post-8","message_type":"chat_line"}`),
		RawFormat: "message_json",
	})
	require.NoError(t, err)

	cmd, out, dataDir := emlArchiveCommand(t, st, nil)
	for _, tc := range []struct {
		name   string
		output string
	}{
		{name: "file", output: filepath.Join(dataDir, "post.eml")},
		{name: "stdout", output: stdoutSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			checks := assert.New(t)
			out.Reset()
			err := runExportEML(cmd, "post-8", tc.output)
			must.Error(err)
			checks.Contains(err.Error(), "original MIME unavailable for message post-8")
			checks.NotContains(err.Error(), "API error")
			classified := classifyCLIError(cmd, err)
			checks.Equal("raw_message_not_found", classified.Code)
			checks.Equal(4, classified.ExitCode)
			checks.Empty(out.Bytes(), "stdout")
			if tc.output != stdoutSentinel {
				_, statErr := os.Stat(tc.output)
				checks.ErrorIs(statErr, os.ErrNotExist, "output file")
			}
		})
	}
}

func TestWriteExportedEMLDefaultsToSourceMessageIDFilename(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	outputDir := t.TempDir()
	t.Chdir(outputDir)
	raw := []byte("From: alice@example.com\r\nSubject: Raw\r\n\r\nBody")
	var out bytes.Buffer
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetOut(&out)

	err := writeExportedEML(cmd, "INBOX|\x00/42", "", raw)
	require.NoError(err)

	outputPath := filepath.Join(outputDir, "INBOX___42.eml")
	got, err := os.ReadFile(outputPath)
	require.NoError(err)
	assert.Equal(raw, got)
	assert.Contains(out.String(), "Exported message to: INBOX___42.eml")
}

func TestWriteExportedEMLKeepsLongIMAPMessagesApart(t *testing.T) {
	t.Chdir(t.TempDir())
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetOut(io.Discard)
	// The UID that tells messages apart comes after the mailbox name.
	mailbox := strings.Repeat("a", 240)
	for _, uid := range []string{"1", "2"} {
		require.NoError(t, writeExportedEML(cmd, mailbox+"|"+uid, "", []byte("message "+uid)))
	}
	for _, uid := range []string{"1", "2"} {
		got, err := os.ReadFile(mailbox + "_" + uid + ".eml")
		require.NoError(t, err)
		assert.Equal(t, "message "+uid, string(got))
	}
}

func TestWriteExportedEMLWritesRawBytesToStdout(t *testing.T) {
	raw := []byte("From: alice@example.com\r\nSubject: Raw\r\n\r\nBody")
	var out bytes.Buffer
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetOut(&out)

	err := writeExportedEML(cmd, "gmail-raw", stdoutSentinel, raw)
	require.NoError(t, err)
	assert.Equal(t, raw, out.Bytes())
}

func emlHTTPDaemon(t *testing.T, raw []byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/message/original", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("source_message_id") != "gmail-raw" {
			http.Error(w, "wrong id", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"message":{"source_message_id":"gmail-raw"},"mime":%q}`, base64.StdEncoding.EncodeToString(raw))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}

func emlHTTPErrorDaemon(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/message/original", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// TestExportEMLThreadWritesEveryOriginalInOrder runs against the real API
// server with an IMAP-style source: no provider thread IDs, so the
// conversation key is the root Message-ID msgvault derived from References.
func TestExportEMLThreadWritesEveryOriginalInOrder(t *testing.T) {
	must := require.New(t)
	checks := assert.New(t)
	st := lendTestArchive(t)

	src, err := st.GetOrCreateSource("imap", "owner@example.com")
	must.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "<root@example.com>", "Quarterly report")
	must.NoError(err)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	persist := func(sourceMessageID string, sentAt time.Time, raw []byte) {
		_, err := st.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID: src.ID, ConversationID: convID, SourceMessageID: sourceMessageID,
				MessageType: "email", SentAt: sql.NullTime{Time: sentAt, Valid: true},
			},
			RawMIME: raw,
		})
		must.NoError(err)
	}
	reply := []byte("Message-ID: <reply@example.com>\r\nReferences: <root@example.com>\r\n\r\nreply \xe9\n")
	root := []byte("Message-ID: <root@example.com>\r\n\r\nroot\r\n")
	persist("INBOX|2", base.Add(time.Hour), reply)
	persist("INBOX|1", base, root)
	persist("INBOX|3", base.Add(2*time.Hour), nil)

	cmd, out, dataDir := emlArchiveCommand(t, st, nil)
	outDir := filepath.Join(dataDir, "thread")
	must.NoError(runExportEMLThread(cmd, "INBOX|2", "", outDir))

	entries, err := os.ReadDir(outDir)
	must.NoError(err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	checks.Equal([]string{"1-INBOX_1.eml", "2-INBOX_2.eml"}, names)
	got, err := os.ReadFile(filepath.Join(outDir, "1-INBOX_1.eml"))
	must.NoError(err)
	checks.Equal(root, got)
	got, err = os.ReadFile(filepath.Join(outDir, "2-INBOX_2.eml"))
	must.NoError(err)
	checks.Equal(reply, got)
	checks.Contains(out.String(), "Skipped INBOX|3: no original MIME stored")
	checks.Contains(out.String(), "Exported 2 of 3 messages")
	checks.Contains(out.String(), "owner@example.com has never completed a sync")

	err = runExportEMLThread(cmd, "INBOX|2", "", "-")
	checks.ErrorContains(err, "--thread writes one file per message")
}

// emlArchiveCommand uses the real daemon handlers and a private runtime record.
// beforeRequest lets tests coordinate actual store mutations between reads.
func emlArchiveCommand(t *testing.T, st *store.Store, beforeRequest func(*http.Request)) (*cobra.Command, *bytes.Buffer, string) {
	t.Helper()
	dataDir := t.TempDir()
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	t.Cleanup(func() { _ = engine.Close() })
	router := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: st, Engine: engine, Logger: slog.New(slog.DiscardHandler),
	}).Router()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if beforeRequest != nil {
			beforeRequest(r)
		}
		router.ServeHTTP(w, r)
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	return cmd, out, dataDir
}

func TestExportEMLThreadResolvesNumericReferencesAndAccount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := lendTestArchive(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "wanted-thread", "Wanted")
	require.NoError(err)
	persist := func(source, conversation int64, provider, body string) int64 {
		id, err := st.PersistMessage(&store.MessagePersistData{Message: &store.Message{
			SourceID: source, ConversationID: conversation, SourceMessageID: provider, MessageType: "email",
		}, RawMIME: []byte(body)})
		require.NoError(err)
		return id
	}
	wantedID := persist(src.ID, conv, "999999", "wanted MIME\x00\xff")
	other, err := st.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(err)
	otherConv, err := st.EnsureConversation(t.Context(), other.ID, "other-thread", "Other")
	require.NoError(err)
	persist(other.ID, otherConv, strconv.FormatInt(wantedID, 10), "unrelated MIME")
	cmd, out, dataDir := emlArchiveCommand(t, st, nil)
	path := filepath.Join(dataDir, "numeric.eml")
	require.NoError(runExportEML(cmd, "999999", path))
	got, err := os.ReadFile(path)
	require.NoError(err)
	assert.Equal("wanted MIME\x00\xff", string(got))
	for _, ref := range []string{"999999", strconv.FormatInt(wantedID, 10)} {
		outDir := filepath.Join(dataDir, ref)
		require.NoError(runExportEMLThread(cmd, ref, "", outDir))
		got, err := os.ReadFile(filepath.Join(outDir, "1-999999.eml"))
		require.NoError(err)
		assert.Equal("wanted MIME\x00\xff", string(got))
	}
	persist(other.ID, otherConv, "999999", "other MIME")
	out.Reset()
	err = runExportEML(cmd, "999999", stdoutSentinel)
	require.Error(err)
	classified := classifyCLIError(cmd, err)
	assert.Equal(6, classified.ExitCode)
	assert.Equal("message_ambiguous", classified.Code)
	assert.Empty(out.Bytes())
	err = runExportEMLThread(cmd, "999999", "", filepath.Join(dataDir, "ambiguous"))
	require.ErrorIs(err, query.ErrAmbiguousReference)
	assert.Equal(1, strings.Count(err.Error(), "--account"))
	assert.NotContains(err.Error(), "; pass account")
	out.Reset()
	require.NoError(runExportEMLThread(cmd, "999999", "owner@example.com", filepath.Join(dataDir, "scoped")))
	assert.Contains(out.String(), "thread wanted-thread")
}

func TestExportEMLThreadHandlesOriginalReadFailures(t *testing.T) {
	for _, missing := range []string{"message", "MIME", "corrupt MIME"} {
		t.Run(missing, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := lendTestArchive(t)
			src, err := st.GetOrCreateSource("gmail", "owner@example.com")
			require.NoError(err)
			conv, err := st.EnsureConversation(t.Context(), src.ID, "partial-thread", "Partial")
			require.NoError(err)
			var ids []int64
			for _, name := range []string{"first", "middle", "last"} {
				id, err := st.PersistMessage(&store.MessagePersistData{Message: &store.Message{
					SourceID: src.ID, ConversationID: conv, SourceMessageID: name, MessageType: "email",
				}, RawMIME: []byte("original MIME")})
				require.NoError(err)
				ids = append(ids, id)
			}
			cmd, out, dataDir := emlArchiveCommand(t, st, func(r *http.Request) {
				if r.URL.Path != "/api/v1/cli/message/original" || r.URL.Query().Get("id") != strconv.FormatInt(ids[1], 10) {
					return
				}
				switch missing {
				case "message":
					_, err := st.MergeDuplicates(t.Context(), ids[0], []int64{ids[1]}, "test-dedup")
					if !assert.NoError(err) { //nolint:testifylint // HTTP callback cannot call FailNow on the test goroutine.
						return
					}
				case "MIME":
					_, err := st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM message_raw WHERE message_id = ?"), ids[1])
					if !assert.NoError(err) { //nolint:testifylint // HTTP callback cannot call FailNow on the test goroutine.
						return
					}
				case "corrupt MIME":
					_, err := st.DB().ExecContext(t.Context(), st.Rebind("UPDATE message_raw SET raw_data = ? WHERE message_id = ?"), []byte("invalid zlib data"), ids[1])
					assert.NoError(err)
				}
			})
			outDir := filepath.Join(dataDir, "thread")
			err = runExportEMLThread(cmd, "first", "", outDir)
			if missing == "corrupt MIME" {
				require.ErrorContains(err, "export message")
				return
			}
			require.NoError(err)
			entries, err := os.ReadDir(outDir)
			require.NoError(err)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			assert.Equal([]string{"1-first.eml", "3-last.eml"}, names)
			assert.Contains(out.String(), "Skipped middle:")
			assert.Contains(out.String(), "Exported 2 of 3 messages")
			assert.Contains(out.String(), "owner@example.com has never completed a sync")
		})
	}
}

func TestExportEMLThreadKeepsInitialMembershipDuringInsert(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := lendTestArchive(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "large-thread", "Large")
	require.NoError(err)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	persist := func(name string, sentAt time.Time) error {
		_, err := st.PersistMessage(&store.MessagePersistData{Message: &store.Message{
			SourceID: src.ID, ConversationID: conv, SourceMessageID: name, MessageType: "email",
			SentAt: sql.NullTime{Time: sentAt, Valid: true},
		}, RawMIME: []byte(name)})
		return err
	}
	at := func(position int) time.Time { return base.Add(time.Duration(position) * time.Minute) }
	require.NoError(persist("original-001", at(1)))
	require.NoError(persist("original-002", at(2)))
	// Pass the 500 messages that one internal batch holds. The filler has no
	// original MIME, so the export lists it without downloading it.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		WITH RECURSIVE filler(i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM filler WHERE i < 500)
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sent_at)
		SELECT ?, ?, 'filler-' || i, 'email', ? FROM filler`), src.ID, conv, at(3))
	require.NoError(err)
	require.NoError(persist("original-501", at(501)))
	var inserted sync.Once
	cmd, out, dataDir := emlArchiveCommand(t, st, func(r *http.Request) {
		if r.URL.Path == "/api/v1/cli/message/original" ||
			(r.URL.Path == "/api/v1/cli/message/thread" && r.URL.Query().Get("offset") != "") {
			inserted.Do(func() { assert.NoError(persist("new-older-message", base)) })
		}
	})
	outDir := filepath.Join(dataDir, "thread")
	require.NoError(runExportEMLThread(cmd, "original-001", "", outDir))
	entries, err := os.ReadDir(outDir)
	require.NoError(err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal([]string{"001-original-001.eml", "002-original-002.eml", "501-original-501.eml"}, names)
	assert.Contains(out.String(), "Exported 3 of 501 messages")
}

// Some providers number their messages, so a hidden archive ID can equal
// another message's provider ID.
func TestHiddenNumericIDNeverOpensProviderMatch(t *testing.T) {
	st := lendTestArchive(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	persist := func(thread, provider, body string) int64 {
		conv, err := st.EnsureConversation(t.Context(), src.ID, thread, thread)
		require.NoError(t, err)
		id, err := st.PersistMessage(&store.MessagePersistData{
			Message:  &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: provider, MessageType: "email"},
			BodyText: sql.NullString{String: body, Valid: true},
			RawMIME:  []byte("Subject: " + body + "\r\n\r\n" + body),
		})
		require.NoError(t, err)
		return id
	}
	keep, hidden := persist("copies", "keep", "copy"), persist("copies", "drop", "copy")
	ref := strconv.FormatInt(hidden, 10)
	persist("unrelated", ref, "unrelated")
	_, err = st.MergeDuplicates(t.Context(), keep, []int64{hidden}, "batch")
	require.NoError(t, err)

	cmd, out, dataDir := emlArchiveCommand(t, st, nil)
	exportDir := filepath.Join(dataDir, "export")
	for name, run := range map[string]func() error{
		"show":                func() error { return showHTTPMessage(cmd, ref) },
		"export attachments":  func() error { return runExportAttachmentsHTTP(cmd, ref) },
		"export eml":          func() error { return runExportEML(cmd, ref, stdoutSentinel) },
		"export eml --thread": func() error { return runExportEMLThread(cmd, ref, "", exportDir) },
		"show thread": func() error {
			thread := newShowThreadCmd()
			thread.SetContext(cmd.Context())
			thread.SetOut(out)
			return thread.RunE(thread, []string{ref})
		},
	} {
		t.Run(name, func(t *testing.T) {
			out.Reset()
			err := run()
			require.Error(t, err)
			classified := classifyCLIError(cmd, err)
			assert.Equal(t, "message_hidden", classified.Code)
			assert.Equal(t, 4, classified.ExitCode)
			assert.Contains(t, classified.Message+classified.Hint, "deduplicate --undo")
			assert.Empty(t, out.String(), "stdout")
			assert.NoDirExists(t, exportDir)
		})
	}
}

func TestWriteExportedEMLSanitizesOutputPath(t *testing.T) {
	outputDir := t.TempDir()
	outputPath := filepath.Join(outputDir, "mail\x1b]0;pwned\x07\x1b[31m.eml")
	raw := []byte("From: alice@example.com\r\nSubject: Hi\r\n\r\nBody")
	var out bytes.Buffer
	cmd := &cobra.Command{Use: "export-eml"}
	cmd.SetOut(&out)

	require.NoError(t, writeExportedEML(cmd, "msg-1", outputPath, raw))
	assert.Contains(t, out.String(), "mail.eml (")
	assert.NotContains(t, out.String(), "\x1b")
	assert.NotContains(t, out.String(), "\x07")
}

func TestExportEMLThreadSanitizesTerminalOutput(t *testing.T) {
	must := require.New(t)
	checks := assert.New(t)
	st := lendTestArchive(t)

	account := "owner\x1b]0;acct\x07@example.com"
	convKey := "<root\x1b[31m@example.com>"
	src, err := st.GetOrCreateSource("imap", account)
	must.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, convKey, "Thread")
	must.NoError(err)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: src.ID, ConversationID: convID,
			SourceMessageID: "INBOX|1", MessageType: "email",
			SentAt: sql.NullTime{Time: base, Valid: true},
		},
		RawMIME: []byte("Subject: Ok\r\n\r\nbody"),
	})
	must.NoError(err)
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: src.ID, ConversationID: convID,
			SourceMessageID: "INBOX|\x1b]52;c;cHduZWQ=\x07\x1b[31m2", MessageType: "email",
			SentAt: sql.NullTime{Time: base.Add(time.Minute), Valid: true},
		},
	})
	must.NoError(err)

	cmd, out, dataDir := emlArchiveCommand(t, st, nil)
	outDir := filepath.Join(dataDir, "thread\x1b]0;dir\x07out")
	must.NoError(runExportEMLThread(cmd, "INBOX|1", "", outDir))

	got := out.String()
	checks.Contains(got, "Skipped INBOX|2: no original MIME stored")
	checks.Contains(got, "in thread <root@example.com> to ")
	checks.Contains(got, "threadout")
	checks.Contains(got, "owner@example.com has never completed a sync")
	checks.NotContains(got, "\x1b")
	checks.NotContains(got, "\x07")
}
