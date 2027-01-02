package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestLoadThreadMessagesBeyondRateLimitBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		limiter := api.NewRateLimiter(10, 20)
		defer limiter.Close()
		handler := api.RateLimitMiddleware(limiter, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal("/api/v1/cli/message", r.URL.Path)
			id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			assert.NoError(err)
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{
				"id": id, "conversation_id": 7, "body_text": "Synthetic reply",
			}))
		}))
		srv := httptest.NewTestServer(t, handler)
		httpClient := srv.Client()
		client, err := daemonclient.New(daemonclient.Config{
			URL: srv.URL, AllowInsecure: true, HTTPClient: httpClient,
		})
		require.NoError(err)
		page := &query.ThreadPage{}
		page.ConversationID = 7
		for id := int64(1); id <= 100; id++ {
			page.Messages = append(page.Messages, query.ThreadMessage{ID: id})
		}

		messages, err := loadThreadMessages(t.Context(), client, page, false)
		require.NoError(err)
		require.Len(messages, 100)
		for i, message := range messages {
			assert.Equal(int64(i+1), message.ID)
			assert.Equal("Synthetic reply", message.BodyText)
		}
	})
}

func TestShowThreadPaginationAndIdentity(t *testing.T) {
	// Serving tests permanently disable telemetry in their process.
	// Keep the successful-read assertions in a fresh process.
	const subprocessEnv = "MSGVAULT_SHOW_THREAD_TEST"
	if os.Getenv(subprocessEnv) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestShowThreadPaginationAndIdentity$", "-test.count=1") //nolint:gosec // os.Args[0] is the test binary; args are fixed test flags.
		cmd.Env = append(os.Environ(), subprocessEnv+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CLAUDECODE", "")
	t.Setenv(posthog.PrefixedEnabledEnv("MSGVAULT"), "")
	t.Setenv(posthog.GenericEnabledEnv, "1")
	clearTelemetryVetoEnvironment(t)
	terminal := cliActionTerminal
	cliActionTerminal = func(uintptr) bool { return true }
	t.Cleanup(func() { cliActionTerminal = terminal })
	for _, tc := range []struct {
		name                         string
		offset                       int
		asText                       bool
		quotedBody                   bool
		detailID, detailConversation int64
		wantError                    string
	}{
		{name: "exhausted page", offset: 2},
		{name: "partial JSON page", detailID: 1, detailConversation: 7},
		{name: "partial text page", detailID: 1, detailConversation: 7, asText: true},
		{name: "quoted JSON page", detailID: 1, detailConversation: 7, quotedBody: true},
		{name: "quoted text page", detailID: 1, detailConversation: 7, quotedBody: true, asText: true},
		{name: "detail id mismatch", detailID: 99, detailConversation: 7, wantError: "message"},
		{name: "conversation mismatch", detailID: 1, detailConversation: 99, wantError: "conversation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var events []map[string]any

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/telemetry/events":
					var event map[string]any
					assert.NoError(json.NewDecoder(r.Body).Decode(&event))
					events = append(events, event)
					w.WriteHeader(http.StatusAccepted)
				case "/api/v1/health":
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": "3.3.0"}))
				case "/api/v1/cli/message/thread":
					messages := []map[string]any{}
					if tc.offset == 0 {
						messages = append(messages, map[string]any{"id": 1})
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"conversation_id": 7, "total": 2, "offset": tc.offset, "has_more": tc.offset == 0, "messages": messages}))
				case "/api/v1/cli/message":
					body, messageType := "Synthetic reply\uFFFC", "imessage"
					if tc.quotedBody {
						body, messageType = "> old reply", "email"
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{
						"id":              tc.detailID,
						"conversation_id": tc.detailConversation,
						"body_text":       body,
						"snippet":         "stored preview",
						"from":            []map[string]any{{"email": "alice@example.com", "name": "Alice"}},
						"message_type":    messageType,
						"has_attachments": true,
					}))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			cfg := &config.Config{}
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true
			root := newTestRootCmd()
			root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			root.AddCommand(newShowThreadCmd())
			args := []string{"show-thread", "7", "--offset", strconv.Itoa(tc.offset)}
			if !tc.asText {
				args = append(args, "--json")
			}
			root.SetArgs(args)
			var stderr bytes.Buffer
			root.SetErr(&stderr)
			done := captureStdout(t)
			err := root.Execute()
			invocationFromCommand(root).sends.Wait(time.Second)
			out := done()
			if tc.wantError != "" || tc.offset > 0 {
				assert.Empty(events)
			} else {
				assert.Equal([]map[string]any{{"event": "message_opened", "properties": map[string]any{"surface": "cli"}}}, events)
			}
			if tc.wantError != "" {
				require.ErrorContains(err, tc.wantError)
				assert.NotContains(stderr.String(), "More messages:")
				return
			}
			require.NoError(err)
			if tc.offset == 0 {
				assert.Contains(stderr.String(), "More messages: use --offset 1")
			} else {
				assert.Empty(stderr.String())
			}
			if tc.asText {
				if tc.quotedBody {
					assert.NotContains(out, "old reply")
					assert.NotContains(out, "stored preview")
				} else {
					assert.Contains(out, "Synthetic reply[attachment]")
				}
				assert.Contains(out, "Alice <alice@example.com>")
				assert.Contains(out, "· undated ·")
				assert.NotContains(out, "0001-01-01")
				return
			}
			var page struct {
				ConversationID int64            `json:"conversation_id"`
				Total          int64            `json:"total"`
				Offset         int              `json:"offset"`
				HasMore        bool             `json:"has_more"`
				Messages       []map[string]any `json:"messages"`
			}
			require.NoError(json.Unmarshal([]byte(out), &page))
			assert.Equal(int64(7), page.ConversationID)
			assert.Equal(int64(2), page.Total)
			assert.Equal(tc.offset, page.Offset)
			assert.Equal(tc.offset == 0, page.HasMore)
			if tc.offset == 0 {
				require.Len(page.Messages, 1)
				assert.Equal("stored preview", page.Messages[0]["snippet"])
				if tc.quotedBody {
					assert.Empty(page.Messages[0]["body_text"])
				} else {
					assert.Equal("Synthetic reply\uFFFC", page.Messages[0]["body_text"])
				}
			} else {
				assert.Empty(page.Messages)
			}
		})
	}
}

func TestShowThreadStripsQuotesOnlyFromEmail(t *testing.T) {
	const (
		quotedLine = "> 50 guests means we need the big hall"
		quoteReply = "> dinner at 7?\nyes, book the corner table"
		signature  = "code below\n-- \nselect 1"
		email      = "Let us book.\n\nOn Fri, Jun 12, 2026, Bo wrote:\n> old email history\n-- \nAnn"
	)
	stored := []struct{ messageType, body string }{
		{"beeper", quotedLine}, {"whatsapp", quoteReply}, {"slack", signature}, {"email", email}, {"", email},
	}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"default", nil, []string{quotedLine, quoteReply, signature, "Let us book.", "Let us book."}},
		{"stripping off", []string{"--strip-quoted=false"}, []string{quotedLine, quoteReply, signature, email, email}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": "3.3.0"}))
				case "/api/v1/cli/message/thread":
					messages := make([]map[string]any, len(stored))
					for i := range stored {
						messages[i] = map[string]any{"id": i + 1}
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"conversation_id": 7, "total": len(stored), "messages": messages}))
				case "/api/v1/cli/message":
					id, err := strconv.Atoi(r.URL.Query().Get("id"))
					assert.NoError(err)
					message := stored[id-1]
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{
						"id": id, "conversation_id": 7, "message_type": message.messageType, "body_text": message.body,
					}))
				case "/api/v1/telemetry/events":
					w.WriteHeader(http.StatusAccepted)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			cfg := &config.Config{}
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true
			run := func(args ...string) string {
				root := newTestRootCmd()
				root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
				root.AddCommand(newShowThreadCmd())
				root.SetArgs(append([]string{"show-thread", "1"}, args...))
				var stdout bytes.Buffer
				root.SetOut(&stdout)
				require.NoError(root.Execute())
				return stdout.String()
			}

			var wantText strings.Builder
			wantText.WriteString("Thread 7 (5 messages, offset 0)\n")
			for i, body := range tc.want {
				wantText.WriteString("\nMessage " + strconv.Itoa(i+1) + " · undated · \n\n" + body + "\n")
			}
			assert.Equal(wantText.String(), run(tc.args...))

			var page struct {
				Messages []struct {
					BodyText string `json:"body_text"`
				} `json:"messages"`
			}
			require.NoError(json.Unmarshal([]byte(run(append(tc.args, "--json")...)), &page))
			bodies := make([]string, len(page.Messages))
			for i, message := range page.Messages {
				bodies[i] = message.BodyText
			}
			assert.Equal(tc.want, bodies)
		})
	}
}

func TestShowThreadHiddenHTMLText(t *testing.T) {
	for _, tc := range []struct {
		name, html     string
		asJSON, hidden bool
	}{
		{"hidden text warning once", `<div hidden>Hidden text</div>`, false, true},
		{"visible text", `<p>Visible text</p>`, false, false},
		{"hidden JSON", `<div hidden>Hidden text</div>`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": "3.3.0"}))
				case "/api/v1/cli/message/thread":
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{
						"conversation_id": 7, "total": 3, "messages": []map[string]any{{"id": 1}, {"id": 2}, {"id": 3}},
					}))
				case "/api/v1/cli/message":
					id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
					assert.NoError(err)
					bodyHTML := tc.html
					if id == 1 {
						bodyHTML = "<p>Visible text</p>"
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{
						"id": id, "conversation_id": 7, "body_text": "Archived text", "body_html": bodyHTML,
						"hidden_text_present": id != 1 && tc.hidden,
					}))
				case "/api/v1/telemetry/events":
					w.WriteHeader(http.StatusAccepted)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			cfg := &config.Config{}
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true
			root := newTestRootCmd()
			root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			root.AddCommand(newShowThreadCmd())
			args := []string{"show-thread", "1"}
			if tc.asJSON {
				args = append(args, "--json")
			}
			root.SetArgs(args)
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			require.NoError(root.Execute())
			if tc.asJSON {
				var page struct {
					Messages []map[string]any `json:"messages"`
				}
				require.NoError(json.Unmarshal(stdout.Bytes(), &page))
				require.Len(page.Messages, 3)
				assert.Equal(false, page.Messages[0]["hidden_text_present"])
				for _, msg := range page.Messages[1:] {
					assert.Equal(tc.hidden, msg["hidden_text_present"])
				}
			} else {
				assert.Contains(stdout.String(), "Archived text")
				assert.NotContains(stdout.String(), "Warning:")
			}
			if tc.hidden && !tc.asJSON {
				assert.Equal("Warning: this message's HTML may hide text.\n", stderr.String())
			} else {
				assert.Empty(stderr.String())
			}
		})
	}
}

func TestShowThreadInvalidPaginationShowsUsage(t *testing.T) {
	for _, args := range [][]string{{"--limit", "0"}, {"--limit", "501"}, {"--offset", "-1"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := newRootCommand()
			root.AddCommand(newShowThreadCmd())
			root.SetArgs(append([]string{"--home", t.TempDir(), "--no-log-file", "--log-level", "error", "show-thread", "1"}, args...))
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			err := executeRootContext(t.Context(), root)
			require.ErrorContains(t, err, args[0]+" must be")
			assert.Equal(t, 2, ExitCode(err))
			assert.Contains(t, output.String(), "hint:")
		})
	}
}

func TestShowThreadProviderResolution(t *testing.T) {
	for _, tc := range []struct {
		name, ref, queryKey, code, wantError string
		status                               int
		wantCalls                            int
	}{
		{name: "numeric provider fallback", ref: "123", queryKey: "id", code: "message_not_found", status: 404, wantCalls: 2},
		{name: "ambiguous reference", ref: "provider-123", queryKey: "source_message_id", code: "message_ambiguous", status: 409, wantError: "use an internal message ID", wantCalls: 1},
		{name: "server failure", ref: "123", queryKey: "id", code: "search_failed", status: 500, wantError: "get thread", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					assertions.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": "3.3.0"}))
					return
				}
				assertions.Equal("/api/v1/cli/message/thread", r.URL.Path)
				calls++
				if calls == 1 {
					assertions.Equal(tc.ref, r.URL.Query().Get(tc.queryKey))
					if tc.queryKey == "source_message_id" {
						assertions.Empty(r.URL.Query().Get("id"))
					}
					w.WriteHeader(tc.status)
					assertions.NoError(json.NewEncoder(w).Encode(map[string]any{"error": tc.code, "message": "Synthetic reference response"}))
					return
				}
				assertions.Empty(r.URL.Query().Get("id"))
				assertions.Equal("123", r.URL.Query().Get("source_message_id"))
				assertions.NoError(json.NewEncoder(w).Encode(map[string]any{"conversation_id": 7, "total": 0, "messages": []any{}}))
			}))
			t.Cleanup(srv.Close)
			cfg := &config.Config{}
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true
			root := newTestRootCmd()
			root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			root.AddCommand(newShowThreadCmd())
			root.SetArgs([]string{"show-thread", tc.ref, "--json"})
			done := captureStdout(t)
			err := root.Execute()
			_ = done()
			if tc.wantError != "" {
				requirements.ErrorContains(err, tc.wantError)
			} else {
				requirements.NoError(err)
			}
			assertions.Equal(tc.wantCalls, calls)
		})
	}
}

// A request barrier proves overlap and the bound without asserting runner speed.
func TestLoadThreadMessagesBoundedAndOrdered(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	lastEntered := make(chan struct{})
	var active, maximum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		for prev := maximum.Load(); n > prev; prev = maximum.Load() {
			if maximum.CompareAndSwap(prev, n) {
				break
			}
		}
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		assert.NoError(err)
		if id == 8 {
			close(lastEntered)
		}
		if id == 1 {
			select {
			case <-lastEntered:
			case <-r.Context().Done():
				return
			}
		}
		assert.NoError(json.NewEncoder(w).Encode(map[string]any{"id": id, "conversation_id": 7, "body_text": "Synthetic reply\n> old reply"}))
	}))
	defer srv.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: srv.URL, AllowInsecure: true})
	require.NoError(err)
	defer func() { assert.NoError(client.Close()) }()
	page := &query.ThreadPage{}
	page.ConversationID = 7
	for id := int64(1); id <= 8; id++ {
		page.Messages = append(page.Messages, query.ThreadMessage{ID: id})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var messages []*query.MessageDetail
	var loadErr error
	done := make(chan struct{})
	go func() { messages, loadErr = loadThreadMessages(ctx, client, page, true); close(done) }()
	overlapped := true
	for range 4 {
		select {
		case <-entered:
		case <-ctx.Done():
			overlapped = false
		}
		if !overlapped {
			break
		}
	}
	close(release)
	<-done
	require.True(overlapped, "four detail requests must reach the barrier together")
	require.NoError(loadErr)
	require.Len(messages, 8)
	assert.Equal(int32(4), maximum.Load())
	for i, msg := range messages {
		assert.Equal(int64(i+1), msg.ID)
		assert.Equal("Synthetic reply\n> old reply", msg.BodyText)
	}
}

// runShowThread runs show-thread against a daemon serving a real store.
func runShowThread(t *testing.T, st *store.Store, args ...string) string {
	t.Helper()
	cmd, out, _ := emlArchiveCommand(t, st, nil)
	thread := newShowThreadCmd()
	thread.SetContext(cmd.Context())
	thread.SetOut(out)
	thread.SetErr(&bytes.Buffer{})
	thread.SetArgs(args)
	require.NoError(t, thread.Execute())
	return out.String()
}

func TestShowThreadNamesRepliesEditsReactionsAndFiles(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "+15550100000")
	require.NoError(err)
	conv, err := st.EnsureConversation(ctx, source.ID, "chat", "Chat")
	require.NoError(err)
	ann, err := st.EnsureParticipantContext(ctx, "ann@example.com", "Ann", "example.com")
	require.NoError(err)
	bo, err := st.EnsureParticipantContext(ctx, "bo@example.com", "Bo", "example.com")
	require.NoError(err)

	minute := 0
	add := func(sender int64, body string, replyTo int64, edited bool) int64 {
		minute++
		key := strconv.Itoa(minute)
		id, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: key, MessageType: "beeper",
				SenderID:         sql.NullInt64{Int64: sender, Valid: true},
				SentAt:           sql.NullTime{Time: time.Date(2026, 9, 1, 9, minute, 0, 0, time.UTC), Valid: true},
				ReplyToMessageID: sql.NullInt64{Int64: replyTo, Valid: replyTo != 0},
			},
			BodyText: sql.NullString{String: body, Valid: true},
			Edited:   edited,
		})
		require.NoError(err)
		return id
	}
	price := add(ann, "Is the price right?", 0, false)
	date := add(ann, "Is Friday still on?", 0, false)
	add(bo, "no", price, false)
	yes := add(bo, "yes\n", date, true)
	require.NoError(st.ReplaceReactionsContext(ctx, yes, []store.ReactionRef{
		{ParticipantID: ann, Type: "emoji", Value: "👍"}, {ParticipantID: bo, Type: "emoji", Value: "👍"},
	}))
	require.NoError(st.UpsertAttachment(ctx, yes, "price.pdf", "application/pdf", "aa/price", "aa-price", 10))
	require.NoError(st.UpsertAttachment(ctx, yes, "map.png", "image/png", "bb/map", "bb-map", 10))
	require.NoError(st.MarkMessageDeletedContext(ctx, source.ID, "4"))

	out := runShowThread(t, st, strconv.FormatInt(price, 10))
	// The daemon prints times in the database's zone, so match after the date.
	assert.Contains(out, fmt.Sprintf(" · Ann <ann@example.com>\n\nIs the price right?\n\nMessage %d ·", date),
		"a plain message has no added marks or lines")
	assert.Contains(out, fmt.Sprintf("Bo <bo@example.com>\n↳ replying to message %d\n\nno\n\n", price))
	assert.Contains(out, fmt.Sprintf(" · Bo <bo@example.com> · edited · deleted from source\n"+
		"↳ replying to message %d\n\nyes\nReactions: 👍 👍\nFiles: price.pdf, map.png\n", date))
}

func TestShowThreadMarksDrafts(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "owner@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(ctx, source.ID, "thread", "Quote")
	require.NoError(err)
	id, err := st.PersistMessageContext(ctx, &store.MessagePersistData{Message: &store.Message{
		SourceID: source.ID, ConversationID: conv, SourceMessageID: "unsent", MessageType: "email",
		IsSent: sql.NullBool{Valid: true},
	}, BodyText: sql.NullString{String: "Not sent yet", Valid: true}})
	require.NoError(err)

	assert.Contains(runShowThread(t, st, strconv.FormatInt(id, 10)), "· DRAFT\n\nNot sent yet\n")
}
