package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
)

func TestOutputMessageTextMissingDate(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, outputMessageText(&out, &query.MessageDetail{ID: 42}))
	assert.Contains(t, out.String(), "Date:    unknown\n")
}

func TestOutputMessageTextSanitizesMultilineBody(t *testing.T) {
	assert := assert.New(t)
	done := captureStdout(t)
	err := outputMessageText(os.Stdout, &query.MessageDetail{
		ID:              42,
		SourceMessageID: "remote-\u202e42",
		SentAt:          time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC),
		Subject:         "re\u202eport",
		From:            []query.Address{{Name: "A\u202ena", Email: "ana@example.org"}},
		Attachments:     []query.AttachmentInfo{{Filename: "fi\u202ele", MimeType: "text/\u202eplain", URL: "https://example.org/\u202efile"}},
		BodyText:        "first line\n\x1b]52;c;evil\x07second line\u009b",
	})
	out := done()

	require.NoError(t, err)
	assert.NotContains(out, "\u202e")
	assert.Contains(out, "report")
	assert.Contains(out, "Ana")
	assert.Contains(out, "first line\nsecond line")
	assert.NotContains(out, "\x1b")
	assert.NotContains(out, "\x07")
	assert.NotContains(out, "\u009b")
	assert.NotContains(out, "Deleted from source:")
}

func TestOutputMessageTextSanitizesHeaderEscapesAndOpenLabelOSC(t *testing.T) {
	assert := assert.New(t)
	var out bytes.Buffer
	err := outputMessageText(&out, &query.MessageDetail{
		ID:              7,
		SourceMessageID: "src\x1b]0;title\x07-7",
		SentAt:          time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		Subject:         "\x1b[31mInvoice\x1b[0m\x1b]52;c;cHduZWQ=\x07",
		From:            []query.Address{{Name: "Alice\x1b]0;pwn\x07", Email: "alice\x1b[2J@example.org"}},
		To:              []query.Address{{Name: "Bob\x1b]52;c;YWJj\x07", Email: "bob@example.org"}},
		Labels:          []string{"INBOX\x1b]0;unterminated", "IMPORTANT"},
		Attachments:     []query.AttachmentInfo{{Filename: "doc\x1b]0;att\x07.pdf", MimeType: "application/pdf"}},
		BodyText:        "Clean body",
	})
	require.NoError(t, err)
	got := out.String()
	assert.Contains(got, "Source ID: src-7")
	assert.Contains(got, "From:    Alice <alice@example.org>")
	assert.Contains(got, "To:      Bob <bob@example.org>")
	assert.Contains(got, "Subject: Invoice")
	assert.Contains(got, "Labels:  INBOX, IMPORTANT")
	assert.Contains(got, "• doc.pdf")
	assert.NotContains(got, "\x1b")
	assert.NotContains(got, "\x07")
}

func TestOutputMessageTextShowsDeletedFromSource(t *testing.T) {
	deletedAt := time.Date(2026, time.August, 17, 20, 19, 46, 0, time.FixedZone("UTC+2", 2*60*60))
	done := captureStdout(t)
	err := outputMessageText(os.Stdout, &query.MessageDetail{
		ID:              42,
		SourceMessageID: "remote-42",
		SentAt:          time.Date(2026, time.August, 17, 18, 11, 25, 0, time.UTC),
		DeletedAt:       &deletedAt,
	})
	out := done()

	require.NoError(t, err)
	assert.Contains(t, out, "Deleted from source: 2026-08-17T18:19:46Z\n")
}

func TestMessageJSONDraftReply(t *testing.T) {
	deletedAt := time.Date(2026, time.August, 17, 18, 19, 46, 0, time.UTC)
	msg := &query.MessageDetail{
		IsDraft: true, IsEdited: true, DeletedAt: &deletedAt,
		Reactions:   []store.MessageReaction{{Type: "emoji", Value: "👍"}},
		Attachments: []query.AttachmentInfo{{Filename: "price.pdf"}},
	}
	got := messageJSONValue(msg)
	assert.Equal(t, true, got["is_draft"])
	assert.Equal(t, true, got["is_edited"])
	assert.Equal(t, msg.Reactions, got["reactions"])

	var text bytes.Buffer
	require.NoError(t, outputMessageText(&text, msg))
	assert.Contains(t, text.String(), "Status:  DRAFT, edited\nDeleted from source: ")
	assert.Contains(t, text.String(), "\n\nReactions:\n  👍\n\nAttachments:\n")
}

func TestOutputMessageJSONShowsDeletedFromSourceOnlyWhenPresent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedAt := time.Date(2026, time.August, 17, 20, 19, 46, 0, time.FixedZone("UTC+2", 2*60*60))
	done := captureStdout(t)
	require.NoError(outputMessageJSON(os.Stdout, &query.MessageDetail{DeletedAt: &deletedAt}))
	var got map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &got))
	assert.Equal("2026-08-17T18:19:46Z", got["deleted_from_source_at"])

	done = captureStdout(t)
	require.NoError(outputMessageJSON(os.Stdout, &query.MessageDetail{}))
	got = nil
	require.NoError(json.Unmarshal([]byte(done()), &got))
	assert.NotContains(got, "deleted_from_source_at")
}

func TestShowMessageUsesLocalDaemonHTTPAndPreservesTextOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, messageRequests := messageHTTPDaemon(t, "", false)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedJSON := showMessageJSON
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		showMessageJSON = savedJSON
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	showMessageJSON = false

	done := captureStdout(t)
	cmd := &cobra.Command{Use: "show-message", RunE: showMessageCmd.RunE, Args: showMessageCmd.Args}
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"remote-42"})

	err := cmd.Execute()
	out := done()
	require.NoError(err, "show-message")

	assert.Equal(1, int(messageRequests.Load()), "message endpoint calls")
	assert.Contains(out, "Message ID: 42 (Source ID: remote-42)", "message id")
	assert.Contains(out, "From:    Alice <alice@example.com>", "from")
	assert.Contains(out, "To:      Bob <bob@example.com>", "to")
	assert.Contains(out, "Subject: Test Subject", "subject")
	_, versions, found := strings.Cut(out, "Earlier versions:")
	require.True(found)
	assert.Contains(versions, "mime")
	assert.Contains(versions, "chat_json")
	assert.Contains(out, "Hello over HTTP", "body")
}

func TestShowMessageHTTPNotFoundPreservesCLIError(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server := messageHTTPNotFoundDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedJSON := showMessageJSON
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		showMessageJSON = savedJSON
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	showMessageJSON = false

	done := captureStdout(t)
	cmd := &cobra.Command{Use: "show-message", RunE: showMessageCmd.RunE, Args: showMessageCmd.Args}
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"missing"})

	err := cmd.Execute()
	out := done()
	require.Error(err, "show-message")

	assert.Empty(out, "stdout")
	require.ErrorContains(err, "message not found: missing", "not found error")
	assert.NotContains(err.Error(), "API error", "transport details")
}

func TestShowMessageHiddenHTMLText(t *testing.T) {
	for _, tc := range []struct {
		name     string
		json     bool
		bodyOnly bool
		hidden   bool
	}{
		{"text warning", false, false, true},
		{"body only warning", false, true, true},
		{"JSON flag true", true, false, true},
		{"JSON flag false", true, false, false},
		{"visible text", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			oldJSON, oldBodyOnly, oldStripQuoted := showMessageJSON, showMessageBodyOnly, showMessageStripQuoted
			t.Cleanup(func() {
				showMessageJSON, showMessageBodyOnly, showMessageStripQuoted = oldJSON, oldBodyOnly, oldStripQuoted
			})
			showMessageJSON, showMessageBodyOnly, showMessageStripQuoted = tc.json, tc.bodyOnly, false
			dataDir := t.TempDir()
			server, _ := messageHTTPDaemon(t, "", tc.hidden)
			writeStatsHTTPDaemonRuntime(t, dataDir, server)
			cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})
			cmd := &cobra.Command{Use: "show-message", RunE: showMessageCmd.RunE, Args: showMessageCmd.Args}
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetContext(testCtx)
			cmd.SetArgs([]string{"remote-42"})
			require.NoError(cmd.Execute())
			if tc.json {
				var got map[string]any
				require.NoError(json.Unmarshal(stdout.Bytes(), &got))
				assert.Equal(tc.hidden, got["hidden_text_present"])
				assert.Equal("Hello over HTTP", got["body_text"])
			} else if tc.bodyOnly {
				assert.Equal("Hello over HTTP\n", stdout.String())
			} else {
				assert.Contains(stdout.String(), "Hello over HTTP")
				assert.NotContains(stdout.String(), "Warning:")
			}
			if tc.hidden && !tc.json {
				assert.Equal("Warning: this message's HTML may hide text.\n", stderr.String())
			} else {
				assert.Empty(stderr.String())
			}
		})
	}
}

func messageHTTPDaemon(t *testing.T, bodyHTML string, hidden bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	registerStatsProbeHandler(mux)
	mux.HandleFunc("/api/v1/cli/message", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("id") != "remote-42" {
			http.Error(w, "wrong id", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"id":                42,
			"source_message_id": "remote-42",
			"rfc822_message_id": "Case-ID@example.test",
			"raw_versions": []map[string]string{
				{"replaced_at": "2024-01-02T04:05:06Z", "raw_format": "mime"},
				{"replaced_at": "2024-01-02T05:06:07Z", "raw_format": "chat_json"},
			},
			"conversation_id":     7,
			"subject":             "Test Subject",
			"snippet":             "short",
			"sent_at":             "2024-01-02T03:04:05Z",
			"size_estimate":       512,
			"has_attachments":     false,
			"from":                []map[string]string{{"email": "alice@example.com", "name": "Alice"}},
			"to":                  []map[string]string{{"email": "bob@example.com", "name": "Bob"}},
			"labels":              []string{"INBOX"},
			"attachments":         []any{},
			"body_text":           "Hello over HTTP",
			"body_html":           bodyHTML,
			"hidden_text_present": hidden,
		}))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}

func messageHTTPNotFoundDaemon(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	registerStatsProbeHandler(mux)
	mux.HandleFunc("/api/v1/cli/message", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found","message":"Message not found"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestResolveMessageIDArg(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "plain numeric", in: "42", want: "42"},
		{name: "leading zeros", in: "007", want: "007"},
		{name: "leading plus", in: "+42", want: "+42"},
		{name: "surrounding whitespace", in: " 42 ", want: "42"},
		{name: "gmail hex id", in: "18f0abc123def", want: "18f0abc123def"},
		{name: "source id with dash", in: "remote-42", want: "remote-42"},
		{name: "empty", in: "", wantErr: true},
		{name: "whitespace only", in: "   ", wantErr: true},
		{name: "decimal", in: "42.5", wantErr: true},
		{name: "scientific", in: "1e3", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			got, err := resolveMessageIDArg(tt.in)
			if tt.wantErr {
				require.Error(err, "resolveMessageIDArg(%q)", tt.in)
				assert.Contains(err.Error(), "invalid message ID", "error text")
				return
			}
			require.NoError(err, "resolveMessageIDArg(%q)", tt.in)
			assert.Equal(tt.want, got, "resolveMessageIDArg(%q)", tt.in)
		})
	}
}

func TestOutputMessageSanitizesTextLabelsAndPreservesRelatedID(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	label := "Résolu\x1b[2J\x1b]52;c;eA==\x07\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\"
	msg := &query.MessageDetail{ReplyToMessageID: new(int64(41)), RelatedMessageID: new(int64(43)), Labels: []string{label, "ordinary"}}
	done := captureStdout(t)
	err := outputMessageText(os.Stdout, msg)
	out := done()
	require.NoError(err)
	assert.Contains(out, "Labels:  Résolulink, ordinary\n")
	assert.NotContains(out, "\x1b")
	assert.Contains(out, "show-message 41")
	assert.Contains(out, "show-message 43")

	done = captureStdout(t)
	err = outputMessageJSON(os.Stdout, msg)
	out = done()
	require.NoError(err)
	var got struct {
		Labels           []string `json:"labels"`
		ReplyToMessageID *int64   `json:"reply_to_message_id"`
		RelatedMessageID *int64   `json:"related_message_id"`
	}
	require.NoError(json.Unmarshal([]byte(out), &got))
	assert.Equal([]string{label, "ordinary"}, got.Labels)
	assert.Equal(msg.ReplyToMessageID, got.ReplyToMessageID)
	assert.Equal(msg.RelatedMessageID, got.RelatedMessageID)
}

func TestOutputMessageImportedRecords(t *testing.T) {
	msg := &query.MessageDetail{ImportedRecords: []mailrecords.ImportedRecord{
		{Type: "ParcelDelivery", Fields: map[string]string{"tracking_number": "00123"}},
	}}
	var out bytes.Buffer
	require.NoError(t, outputMessageJSON(&out, msg))
	var decoded struct {
		ImportedRecords []mailrecords.ImportedRecord `json:"imported_records"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, msg.ImportedRecords, decoded.ImportedRecords)
}

func TestShowMessageJSONPreservesRFCMessageIDFromDaemon(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	assert, require := assert.New(t), require.New(t)
	dataDir := t.TempDir()
	server, _ := messageHTTPDaemon(t, "", false)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)
	oldCfg, oldLocal, oldJSON := cfg, useLocal, showMessageJSON
	t.Cleanup(func() { cfg, useLocal, showMessageJSON = oldCfg, oldLocal, oldJSON })
	cfg = &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal, showMessageJSON = true, true
	done := captureStdout(t)
	cmd := &cobra.Command{Use: "show-message", RunE: showMessageCmd.RunE, Args: showMessageCmd.Args}
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"remote-42"})
	err := cmd.Execute()
	output := done()
	require.NoError(err)
	var decoded map[string]any
	require.NoError(json.Unmarshal([]byte(output), &decoded))
	assert.Equal("Case-ID@example.test", decoded["rfc822_message_id"])
	assert.Contains(decoded, "raw_versions")
}

func TestOutputMessageJSONIncludesAbsentRFCMessageID(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	done := captureStdout(t)
	err := outputMessageJSON(os.Stdout, &query.MessageDetail{})
	output := done()
	requirements.NoError(err)
	var decoded map[string]any
	requirements.NoError(json.Unmarshal([]byte(output), &decoded))
	value, ok := decoded["rfc822_message_id"].(string)
	requirements.True(ok, "RFC Message-ID must be present as a string")
	assertions.Empty(value)
}

func TestOutputMessageJSONIncludesBrowserURL(t *testing.T) {
	done := captureStdout(t)
	require.NoError(t, outputMessageJSON(os.Stdout, &query.MessageDetail{ID: 42, WebURL: "https://archive.example/messages/42"}))
	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(done()), &result))
	assert.Equal(t, "https://archive.example/messages/42", result["web_url"])
}

func TestMessageAttachmentDocbankTextView(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	done := captureStdout(t)
	msg := &query.MessageDetail{Attachments: []query.AttachmentInfo{
		{ID: 1, Filename: "report.pdf", Docbank: []ledger.DocbankAttachmentRef{{Endpoint: "https://docbank.example.com", Folder: "/msgvault\x1b[31m", NodeID: 8, BlobHash: "hash"}}},
		{ID: 2, Filename: "photo.png", Docbank: []ledger.DocbankAttachmentRef{{Endpoint: "https://docbank.example.com", Folder: "/msgvault", NodeID: 9, BlobHash: "other"}}},
	}}
	require.NoError(outputMessageText(os.Stdout, msg))
	output := done()
	first := strings.Index(output, "• report.pdf")
	firstNode := strings.Index(output, "Docbank node 8 (https://docbank.example.com/msgvault)")
	second := strings.Index(output, "• photo.png")
	secondNode := strings.Index(output, "Docbank node 9 (https://docbank.example.com/msgvault)")
	require.GreaterOrEqual(first, 0)
	require.Greater(firstNode, first)
	require.Greater(second, firstNode)
	assert.Greater(secondNode, second)
	assert.NotContains(output, "\x1b")
}

func TestMessageJSONValueSenderAuth(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	msg := &query.MessageDetail{}
	assert.NotContains(messageJSONValue(msg), "sender_auth")
	msg.SenderAuth = &senderauth.Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.google.com", DMARC: "pass"}
	var out bytes.Buffer
	require.NoError(outputMessageJSON(&out, msg))
	var got map[string]json.RawMessage
	require.NoError(json.Unmarshal(out.Bytes(), &got))
	assert.JSONEq(`{"verified":true,"domain":"example.test","authserv_id":"mx.google.com","dmarc":"pass"}`, string(got["sender_auth"]))
}

func TestOutputMessageRawVersions(t *testing.T) {
	msg := &query.MessageDetail{}
	var out bytes.Buffer
	require.NoError(t, outputMessageText(&out, msg))
	assert.NotContains(t, out.String(), "Earlier versions")
	out.Reset()
	require.NoError(t, outputMessageJSON(&out, msg))
	assert.NotContains(t, out.String(), "raw_versions")

	msg.RawVersions = []store.MessageRawVersion{
		{RawFormat: "\x1b[31mmime\x1b[0m", ReplacedAt: time.Unix(42, 0).UTC()},
		{RawFormat: "chat_json", ReplacedAt: time.Unix(43, 0).UTC()},
	}
	out.Reset()
	require.NoError(t, outputMessageText(&out, msg))
	assert.Contains(t, out.String(), "Earlier versions:\n  • replaced 1970-01-01T00:00:42Z (mime)\n  • replaced 1970-01-01T00:00:43Z (chat_json)\n")
	assert.NotContains(t, out.String(), "\x1b")
	out.Reset()
	require.NoError(t, outputMessageJSON(&out, msg))
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, []any{
		map[string]any{"replaced_at": "1970-01-01T00:00:42Z", "raw_format": "\x1b[31mmime\x1b[0m"},
		map[string]any{"replaced_at": "1970-01-01T00:00:43Z", "raw_format": "chat_json"},
	}, decoded["raw_versions"])
	assert.NotContains(t, messageJSONValue(msg), "raw_versions", "thread output stays unchanged")
}

func TestOutputMessageShowsLinkedMessages(t *testing.T) {
	msg := &query.MessageDetail{LinkedMessageIDs: []int64{7, 9}}
	var out bytes.Buffer
	require.NoError(t, outputMessageText(&out, msg))
	assert.Contains(t, out.String(), "Linked message: 7")
	assert.Contains(t, out.String(), "Linked message: 9")
	out.Reset()
	require.NoError(t, outputMessageJSON(&out, msg))
	var decoded struct {
		LinkedMessageIDs []int64 `json:"linked_message_ids"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, msg.LinkedMessageIDs, decoded.LinkedMessageIDs)
}

func TestOutputMessageShowsCalendar(t *testing.T) {
	msg := &query.MessageDetail{Calendar: &store.CalendarProjection{Status: new("cancelled")}}
	var text, encoded bytes.Buffer
	require.NoError(t, outputMessageText(&text, msg))
	assert.Contains(t, text.String(), "Status:  cancelled\nSize:")
	require.NoError(t, outputMessageJSON(&encoded, msg))
	assert.Contains(t, encoded.String(), `"calendar": {`)
}

func TestShowMessageRequestsSenderClassOnlyForJSON(t *testing.T) {
	for _, tc := range []struct {
		name      string
		asJSON    bool
		wantQuery string
	}{
		{name: "text skips sender class", asJSON: false, wantQuery: "false"},
		{name: "json includes sender class", asJSON: true, wantQuery: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldJSON, oldBodyOnly, oldStripQuoted := showMessageJSON, showMessageBodyOnly, showMessageStripQuoted
			t.Cleanup(func() {
				showMessageJSON, showMessageBodyOnly, showMessageStripQuoted = oldJSON, oldBodyOnly, oldStripQuoted
			})
			showMessageJSON, showMessageBodyOnly, showMessageStripQuoted = tc.asJSON, false, false

			var gotQuery string
			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService,
				Version: Version,
			}))
			registerStatsProbeHandler(mux)
			mux.HandleFunc("/api/v1/cli/message", func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.Query().Get("include_sender_class")
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"id":                42,
					"source_message_id": "remote-42",
					"subject":           "Hello",
					"body_text":         "World",
				}))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			dataDir := t.TempDir()
			writeStatsHTTPDaemonRuntime(t, dataDir, server)
			cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})

			cmd := &cobra.Command{Use: "show-message", RunE: showMessageCmd.RunE, Args: showMessageCmd.Args}
			cmd.SetContext(ctx)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"42"})
			require.NoError(t, cmd.Execute())
			assert.Equal(t, tc.wantQuery, gotQuery)
		})
	}
}
