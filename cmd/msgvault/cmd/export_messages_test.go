package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/whatsapp"
)

func TestExportMessagesCommandWritesContractOrderAndCounts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := testConfigValue()
	cfg.Data.DataDir = t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("text", "archive")
	require.NoError(err)
	require.NoError(st.UpdateSourceDisplayName(source.ID, "Example Archive"))
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	conversationID := insertExportMessagesConversation(
		t, st, source.ID, "conversation", "Example Conversation",
	)
	insertExportMessagesMessage(
		t, st, source.ID, conversationID, "message", start, "Complete body <safe>&",
	)

	ctx := t.Context()
	cmd := newExportMessagesLocalCmd(exportMessagesDeps{openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil }})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--start", "2026-07-19T20:00:00-04:00",
		"--end", "2026-07-21T00:00:00Z",
	})
	require.NoError(cmd.ExecuteContext(ctx))
	assert.NotContains(output.String(), `\u003c`)
	assert.NotContains(output.String(), `\u0026`)

	records := decodeExportMessageRecords(t, output.Bytes())
	require.Len(records, 5)
	assert.Equal([]string{
		"manifest", "source", "conversation", "message", "complete",
	}, exportMessageRecordTypes(records))

	assert.Equal(export.MessageSchema, records[0]["schema"])
	assert.NotContains(records[0]["filters"], "person_id")
	assert.Equal(Version, records[0]["msgvault_version"])
	window, ok := records[0]["window"].(map[string]any)
	require.True(ok)
	assert.Equal("2026-07-20T00:00:00Z", window["start"])
	assert.Equal("2026-07-21T00:00:00Z", window["end"])

	assert.Equal("text", records[1]["source_type"])
	assert.Equal("archive", records[1]["identifier"])
	assert.Equal("Example Archive", records[1]["display_name"])
	assert.Nil(records[1]["last_successful_sync_at"])

	assert.Equal("conversation", records[2]["id"])
	assert.Equal("direct_chat", records[2]["conversation_type"])
	assert.Nil(records[2]["parent_id"])

	assert.Equal("message", records[3]["id"])
	assert.Equal("Complete body <safe>&", records[3]["text"])
	assert.Equal("2026-07-20T00:00:00Z", records[3]["occurred_at"])
	assert.Nil(records[3]["author"])

	counts, ok := records[4]["counts"].(map[string]any)
	require.True(ok)
	assert.InDelta(1, counts["sources"], 0)
	assert.InDelta(1, counts["conversations"], 0)
	assert.InDelta(1, counts["messages"], 0)
}

func TestExportMessagesCommandNormalizesFilters(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := lendTestArchive(t)
	_, err := st.GetOrCreateSource("text", "alpha:one")
	require.NoError(err)
	_, err = st.GetOrCreateSource("fixture", "beta")
	require.NoError(err)

	cmd := newExportMessagesLocalCmd(exportMessagesDeps{
		openStore: func(context.Context) (*store.Store, func(), error) {
			return st, func() {}, nil
		},
	})
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--start", "2026-07-20T00:00:00Z",
		"--end", "2026-07-21T00:00:00Z",
		"--source", "text:alpha:one",
		"--source", "fixture:beta",
		"--source", "text:alpha:one",
		"--message-type", "sms",
		"--message-type", "email",
		"--message-type", "sms",
		"--format", "jsonl",
	})
	require.NoError(cmd.Execute())

	records := decodeExportMessageRecords(t, output.Bytes())
	manifestFilters, ok := records[0]["filters"].(map[string]any)
	require.True(ok)
	assert.Equal([]any{"email", "sms"}, manifestFilters["message_types"])
	assert.Equal([]any{
		map[string]any{"source_type": "fixture", "identifier": "beta"},
		map[string]any{"source_type": "text", "identifier": "alpha:one"},
	}, manifestFilters["sources"])
	assert.Equal([]string{"manifest", "source", "source", "complete"}, exportMessageRecordTypes(records))
}

func TestExportMessagesCommandRejectsPreflightErrorsWithoutOutput(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{
			name: "invalid bounds",
			args: []string{
				"--start", "2026-07-21T00:00:00Z",
				"--end", "2026-07-20T00:00:00Z",
			},
		},
		{
			name: "zero start",
			args: []string{
				"--start", "0001-01-01T00:00:00Z",
				"--end", "2026-07-20T00:00:00Z",
			},
		},
		{
			name: "missing source",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--source", "text:missing",
			},
		},
		{
			name: "invalid source selector",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--source", "missing-separator",
			},
		},
		{
			name: "empty message type",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--message-type", " ",
			},
		},
		{
			name: "blank message type",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--message-type", "",
			},
		},
		{
			name: "mixed valid and blank message type",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--message-type", "email",
				"--message-type", "",
			},
		},
		{
			name: "blank source",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--source", "",
			},
		},
		{
			name: "mixed valid and blank source",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--source", "text:archive",
				"--source", "",
			},
		},
		{
			name: "unsupported format",
			args: []string{
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				"--format", "json",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := lendTestArchive(t)
			cmd := newExportMessagesLocalCmd(exportMessagesDeps{
				openStore: func(context.Context) (*store.Store, func(), error) {
					return st, func() {}, nil
				},
			})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			require.Error(cmd.Execute())
			require.Empty(output.String())
		})
	}
}

type failAfterFirstExportWrite struct {
	output bytes.Buffer
	writes int
}

func (w *failAfterFirstExportWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("synthetic writer failure")
	}
	_, _ = w.output.Write(p)
	return len(p), nil
}

func TestExportMessagesCommandOmitsCompletionAfterStreamFailure(t *testing.T) {
	require := require.New(t)
	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource("text", "archive")
	require.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	conversationID := insertExportMessagesConversation(
		t, st, source.ID, "conversation", "",
	)
	insertExportMessagesMessage(
		t, st, source.ID, conversationID, "message", start, "body",
	)

	cmd := newExportMessagesLocalCmd(exportMessagesDeps{
		openStore: func(context.Context) (*store.Store, func(), error) {
			return st, func() {}, nil
		},
	})
	writer := &failAfterFirstExportWrite{}
	cmd.SetOut(writer)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--start", "2026-07-20T00:00:00Z",
		"--end", "2026-07-21T00:00:00Z",
	})
	require.Error(cmd.Execute())
	require.Contains(writer.output.String(), `"record_type":"manifest"`)
	require.NotContains(writer.output.String(), `"record_type":"complete"`)
}

// exportCompleteEvents is the daemon CLI stream of an export that wrote one
// complete record.
const exportCompleteEvents = "{\"type\":\"stdout\",\"data\":\"{\\\"record_type\\\":\\\"complete\\\"}\\n\"}\n" +
	"{\"type\":\"complete\"}"

func TestExportMessagesStreamsFromRemoteServer(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	root := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(root, "msgvault.db"))
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for _, identifier := range []string{"archive", "other"} {
		source, err := st.GetOrCreateSource("text", identifier)
		require.NoError(err)
		conversationID := insertExportMessagesConversation(t, st, source.ID, identifier+"-conversation", identifier)
		insertExportMessagesMessage(t, st, source.ID, conversationID, identifier+"-message", start, identifier+" body")
	}
	cfg := &config.Config{HomeDir: root, Server: config.ServerConfig{
		APIKey:        "synthetic-owner-key",
		RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: "synthetic-reader-key"}},
	}}
	cfg.Data.DataDir = root
	logger := slog.New(slog.DiscardHandler)
	server := api.NewServerWithOptions(api.ServerOptions{
		Config:        cfg,
		Store:         &storeAPIAdapter{store: st, config: cfg, logger: logger},
		Engine:        query.NewSQLiteEngine(st.DB()),
		Logger:        logger,
		DaemonVersion: Version,
	})
	// An export starting on 2026-07-19 ends after its first record, as a
	// server does when it fails mid-stream.
	router := server.Router()
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/cli/messages/export" && strings.HasPrefix(r.URL.Query().Get("start"), "2026-07-19") {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = io.WriteString(w, `{"record_type":"manifest"}`+"\n")
			return
		}
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	t.Cleanup(func() { require.NoError(server.Shutdown(context.WithoutCancel(t.Context()))) })

	window := []string{"--start", "2026-07-20T00:00:00Z", "--end", "2026-07-21T00:00:00Z"}

	run := func(cmd *cobra.Command, ctx context.Context, args ...string) (string, error) {
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		return output.String(), err
	}
	remote := func(args ...string) (string, error) {
		ctx := configureRemoteDaemonForTest(t, httpServer.URL, &config.Config{
			HomeDir: t.TempDir(),
			Remote:  config.RemoteConfig{APIKey: "synthetic-reader-key"},
		})
		return run(newExportMessagesCmd(), ctx, args...)
	}

	selected := append(append([]string(nil), window...), "--source", "text:archive")
	remoteOutput, err := remote(selected...)
	require.NoError(err, "a read-only remote client key can export")
	localOutput, err := run(newExportMessagesLocalCmd(exportMessagesDeps{
		openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil },
	}), t.Context(), selected...)
	require.NoError(err)
	assert.Equal(localOutput, remoteOutput, "remote export matches local export byte for byte")

	records := decodeExportMessageRecords(t, []byte(remoteOutput))
	assert.Equal([]string{"manifest", "source", "conversation", "message", "complete"}, exportMessageRecordTypes(records))
	assert.Equal("archive", records[1]["identifier"], "the source selector excludes other sources")
	assert.Equal("archive body", records[3]["text"])

	_, err = remote(append(append([]string(nil), window...), "--source", "text:missing")...)
	require.ErrorContains(err, "source text:missing not found")

	output, err := remote("--start", "2026-07-20T00:00:00Z", "--end", "2026-07-20T00:00:00.5Z", "--source", "text:archive")
	require.NoError(err, "a sub-second window reaches the server intact")
	assert.Equal([]string{"manifest", "source", "conversation", "message", "complete"},
		exportMessageRecordTypes(decodeExportMessageRecords(t, []byte(output))))

	output, err = remote("--start", "2026-07-19T00:00:00Z", "--end", "2026-07-21T00:00:00Z")
	require.ErrorContains(err, "without its completion record")
	assert.Equal([]string{"manifest"}, exportMessageRecordTypes(decodeExportMessageRecords(t, []byte(output))),
		"the received records still reach stdout")
}

func decodeExportMessageRecords(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	require := require.New(t)
	var records []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		var record map[string]any
		require.NoError(json.Unmarshal(scanner.Bytes(), &record))
		records = append(records, record)
	}
	require.NoError(scanner.Err())
	return records
}

func exportMessageRecordTypes(records []map[string]any) []string {
	types := make([]string, len(records))
	for i, record := range records {
		types[i], _ = record["record_type"].(string)
	}
	return types
}

func insertExportMessagesConversation(
	t *testing.T,
	st *store.Store,
	sourceID int64,
	sourceConversationID, title string,
) int64 {
	t.Helper()
	require := require.New(t)
	var conversationID int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO conversations (
			source_id, source_conversation_id, conversation_type, title
		) VALUES (?, ?, 'direct_chat', ?)
		RETURNING id
	`), sourceID, sourceConversationID, title).Scan(&conversationID)
	require.NoError(err)
	return conversationID
}

func insertExportMessagesMessage(
	t *testing.T,
	st *store.Store,
	sourceID, conversationID int64,
	sourceMessageID string,
	occurredAt time.Time,
	body string,
) {
	t.Helper()
	require := require.New(t)
	var messageID int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		INSERT INTO messages (
			conversation_id, source_id, source_message_id, message_type,
			sent_at, received_at
		) VALUES (?, ?, ?, 'text', ?, ?)
		RETURNING id
	`), conversationID, sourceID, sourceMessageID, occurredAt, occurredAt).
		Scan(&messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)
	`), messageID, body)
	require.NoError(err)
}

func TestExportMessagesCommandPersonScopeUsesBoundParticipants(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource("text", "archive")
	requirements.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.com", "Alice Observed", "example.com")
	requirements.NoError(err)
	bob, err := st.EnsureParticipant("bob@example.com", "Bob Observed", "example.com")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(alice)
	requirements.NoError(err)
	_, err = st.LinkParticipants(alice, bob)
	requirements.NoError(err)
	// Persist the permitted linked-but-unbound state independently of link-time binding.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_participants WHERE participant_id = ?`), bob)
	requirements.NoError(err)
	live, err := st.GetPerson(person.ID)
	requirements.NoError(err)
	assertions.Equal([]int64{alice}, live.ParticipantIDs)
	name := "Alice Curated"
	_, err = st.UpdatePersonDisplayName(live.ID, live.Revision, &name)
	requirements.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for i, id := range []int64{alice, bob} {
		key := strconv.Itoa(i)
		conv := insertExportMessagesConversation(t, st, source.ID, key, "Test Conversation")
		insertExportMessagesMessage(t, st, source.ID, conv, key, start, "body")
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE source_id = ? AND source_message_id = ?`), id, source.ID, key)
		requirements.NoError(err)
	}
	personIDText := strconv.FormatInt(person.ID, 10)
	for _, selector := range []string{personIDText, "0", "-1", "999999", ""} {
		t.Run(selector, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			cmd := newExportMessagesLocalCmd(exportMessagesDeps{openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil }})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--start", start.Format(time.RFC3339), "--end", start.Add(time.Hour).Format(time.RFC3339), "--source", "text:archive", "--person-id", selector})
			err := cmd.Execute()
			if selector != personIDText {
				requirements.Error(err)
				assertions.Empty(output.String())
				return
			}
			requirements.NoError(err)
			rows := decodeExportMessageRecords(t, output.Bytes())
			requirements.Len(rows, 5)
			assertions.Equal("0", rows[2]["id"])
			assertions.Equal("0", rows[3]["id"])
			assertions.Equal(map[string]any{"display_name": name, "address": "alice@example.com"}, rows[3]["author"])
			filters, ok := rows[0]["filters"].(map[string]any)
			requirements.True(ok)
			assertions.InDelta(float64(person.ID), filters["person_id"], 0)
			t.Logf("bound=%v linked sibling=%d exported message=%v", live.ParticipantIDs, bob, rows[3]["id"])
		})
	}
}

func TestExportMessagesRequiredBoundsBeforeDaemonAccess(t *testing.T) {
	for _, test := range []struct {
		name    string
		args    []string
		missing string
	}{
		{"none", nil, `required flag(s) "end", "start" not set`},
		{"start only", []string{"--start", "2026-09-01T00:00:00Z"}, `required flag(s) "end" not set`},
		{"end only", []string{"--end", "2026-10-01T00:00:00Z"}, `required flag(s) "start" not set`},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			home := t.TempDir()
			configPath := filepath.Join(home, "config.toml")
			require.NoError(os.WriteFile(configPath, []byte("[remote]\nurl = \""+server.URL+"\"\nallow_insecure = true\n"), 0o600))
			root := newRootCommand()
			root.AddCommand(newExportMessagesCmd())
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetErr(&output)
			args := append([]string{"--home", home, "--config", configPath, "export-messages"}, test.args...)
			root.SetArgs(args)
			err := executeRootContext(t.Context(), root)
			require.ErrorContains(err, test.missing)
			assert.Equal(2, ExitCode(err))
			assert.Contains(output.String(), "hint:")
			assert.NotContains(output.String(), "Starting local msgvault daemon")
			assert.Zero(requests.Load(), "missing bounds must not contact the daemon")
			for _, name := range []string{"daemon.json", "msgvault.db", "serve.log"} {
				_, err := os.Stat(filepath.Join(home, name))
				require.ErrorIs(err, os.ErrNotExist)
			}
			opened := false
			local := newExportMessagesLocalCmd(exportMessagesDeps{openStore: func(context.Context) (*store.Store, func(), error) {
				opened = true
				return nil, nil, errors.New("unexpected store access")
			}})
			local.SetOut(io.Discard)
			local.SetErr(io.Discard)
			local.SetArgs(append([]string{}, test.args...))
			require.ErrorContains(local.Execute(), test.missing)
			assert.False(opened)
		})
	}
}

func TestExportMessagesCommandConcurrentParticipantMerge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource("text", "archive")
	require.NoError(err)
	oldID, err := st.EnsureParticipant("person@example.com", "Example Person", "example.com")
	require.NoError(err)
	newID, err := st.EnsureParticipant("alias@example.com", "Example Alias", "example.com")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(oldID)
	require.NoError(err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	conversationID := insertExportMessagesConversation(t, st, source.ID, "conversation", "Example Conversation")
	insertExportMessagesMessage(t, st, source.ID, conversationID, "message", start, "body")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE source_id = ?`), oldID, source.ID)
	require.NoError(err)

	cmd := newExportMessagesLocalCmd(exportMessagesDeps{openStore: func(context.Context) (*store.Store, func(), error) {
		return st, func() {}, nil
	}})
	var output bytes.Buffer
	merged := false
	cmd.SetOut(archiveOutput(func(data string) error {
		if !merged {
			merged = true
			require.NoError(st.MergeParticipants(oldID, newID))
		}
		_, _ = output.WriteString(data)
		return nil
	}))
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--start", start.Format(time.RFC3339), "--end", start.Add(time.Hour).Format(time.RFC3339), "--source", "text:archive", "--person-id", strconv.FormatInt(person.ID, 10)})
	require.NoError(cmd.Execute())
	require.True(merged)
	records := decodeExportMessageRecords(t, output.Bytes())
	require.Len(records, 5)
	assert.Equal("message", records[3]["id"])
	assert.Equal("complete", records[4]["record_type"])
}

func TestExportMessagesUnicodeThroughDaemonCLI(t *testing.T) {
	cfg := testConfigValue()
	cfg.Data.DataDir = t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("text", "archive")
	require.NoError(t, err)
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	conversation := insertExportMessagesConversation(t, st, source.ID, "conversation", "Example")
	body := strings.Repeat("x", 33000) + "é界😀"
	insertExportMessagesMessage(t, st, source.ID, conversation, "message", start, body)
	command := newExportMessagesLocalCmd(exportMessagesDeps{openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil }})
	var native bytes.Buffer
	command.SetOut(&native)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--start", start.Format(time.RFC3339), "--end", start.Add(time.Hour).Format(time.RFC3339)})
	require.NoError(t, command.ExecuteContext(t.Context()))

	runner := &storeAPIAdapter{store: st, config: cfg}
	daemon := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: runner, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(daemon.Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
	require.NoError(t, err)
	var received bytes.Buffer
	err = client.RunCLICommand(t.Context(), daemonclient.CLIRunRequest{Args: []string{"export-messages", "--start", start.Format(time.RFC3339), "--end", start.Add(time.Hour).Format(time.RFC3339)}}, func(stream, data string) error {
		assert.Equal(t, cliStreamStdout, stream)
		_, _ = received.WriteString(data)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, native.String(), received.String())
	records := decodeExportMessageRecords(t, received.Bytes())
	require.GreaterOrEqual(t, len(records), 4)
	assert.Equal(t, body, records[3]["text"])
}

func TestExportMessagesGrammarRefusesBlankFilters(t *testing.T) {
	home := t.TempDir()
	for _, flag := range []string{"--source", "--message-type"} {
		t.Run(flag, func(t *testing.T) {
			var stdout bytes.Buffer
			err := executeRootForTest(t.Context(), strings.NewReader(""), &stdout, io.Discard,
				"--home", home, "export", "messages",
				"--start", "2026-07-20T00:00:00Z",
				"--end", "2026-07-21T00:00:00Z",
				flag, "",
			)
			require.ErrorContains(t, err, "invalid "+flag+": blank value")
			assert.Equal(t, 2, ExitCode(err))
			assert.Empty(t, stdout.String())
		})
	}
}

func TestExportMessagesImportersPreserveSentStateAndWhatsAppOrder(t *testing.T) {
	t.Run("whatsapp tied minute preserves chat sequence in both directions", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"Hold the shipment", "Release the shipment"},
			{"Release the shipment", "Hold the shipment"},
		} {
			st := testutil.NewSQLiteTestStore(t)
			chatPath := filepath.Join(t.TempDir(), "chat.txt")
			content := "13/6/26, 10:00 - Mira: " + pair[0] + "\n13/6/26, 10:00 - Mira: " + pair[1] + "\n"
			require.NoError(t, os.WriteFile(chatPath, []byte(content), 0o600))
			input, err := whatsapp.LoadText(t.Context(), chatPath, whatsapp.TextOptions{
				Phone: "+12025550123", ChatID: "dispatch", ChatType: "direct", DateOrder: "dmy", Timezone: "UTC",
			})
			require.NoError(t, err)
			_, err = whatsapp.NewImporter(st, nil).ImportText(t.Context(), input)
			require.NoError(t, err)

			cmd := newExportMessagesLocalCmd(exportMessagesDeps{
				openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil },
			})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--start", "2026-06-13T00:00:00Z", "--end", "2026-06-14T00:00:00Z"})
			require.NoError(t, cmd.ExecuteContext(t.Context()))

			var texts []string
			for _, rec := range decodeExportMessageRecords(t, output.Bytes()) {
				if rec["record_type"] == "message" {
					text, ok := rec["text"].(string)
					require.True(t, ok)
					texts = append(texts, text)
				}
			}
			assert.Equal(t, []string{pair[0], pair[1]}, texts)
		}
	})

	t.Run("synctech mms outbox and failed export as unsent until sent retry", func(t *testing.T) {
		st := testutil.NewSQLiteTestStore(t)
		dir := t.TempDir()
		imp := synctechsms.NewImporter(st, synctechsms.ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
		const tsMillis = "1784505600000" // 2026-07-20T00:00:00Z
		run := func(msgBox, text string) (string, map[string]any) {
			xml := `<smses><mms date="` + tsMillis + `" msg_box="` + msgBox + `" m_id="gate-mms">` +
				`<parts><part seq="0" ct="text/plain" text="` + text + `" /></parts>` +
				`<addrs><addr address="+15550000001" type="137" /><addr address="+15551234567" type="151" /></addrs>` +
				`</mms></smses>`
			require.NoError(t, os.WriteFile(filepath.Join(dir, "mms.xml"), []byte(xml), 0o600))
			_, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)

			cmd := newExportMessagesLocalCmd(exportMessagesDeps{
				openStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil },
			})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--start", "2026-07-19T00:00:00Z", "--end", "2026-07-21T00:00:00Z"})
			require.NoError(t, cmd.ExecuteContext(t.Context()))
			for _, rec := range decodeExportMessageRecords(t, output.Bytes()) {
				if rec["record_type"] == "message" {
					return output.String(), rec
				}
			}
			require.FailNow(t, "expected one exported message")
			return "", nil
		}

		_, outbox := run("4", "Meet at gate one")
		assert.Equal(t, "Meet at gate one", outbox["text"])
		assert.Equal(t, true, outbox["unsent"])

		failedJSONL, failed := run("5", "Meet at gate two")
		assert.Equal(t, "Meet at gate two", failed["text"])
		assert.Equal(t, true, failed["unsent"])

		sentJSONL, sent := run("2", "Meet at gate two")
		assert.Equal(t, "Meet at gate two", sent["text"])
		assert.Equal(t, false, sent["unsent"])
		assert.NotEqual(t, failedJSONL, sentJSONL)
	})
}
