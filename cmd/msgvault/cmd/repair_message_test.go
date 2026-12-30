package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestRepairMessageCommandValidatesModeAndSourceScope(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing repair reference", want: "requires exactly one message reference unless --audit is set"},
		{name: "multiple repair references", args: []string{"one", "two"}, want: "requires exactly one message reference unless --audit is set"},
		{name: "audit rejects reference", args: []string{"--audit", "one"}, want: "--audit does not accept a message reference"},
		{name: "zero source", args: []string{"one", "--source-id", "0"}, want: "--source-id must be a positive integer"},
		{name: "negative source", args: []string{"--audit", "--source-id", "-1"}, want: "--source-id must be a positive integer"},
		{name: "repair rejects json", args: []string{"one", "--json"}, want: "--json requires --audit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opened := false
			command := newRepairMessageCmd(repairMessageCommandDeps{
				openHTTPStore: func(context.Context) (*daemonclient.Client, HTTPStoreInfo, error) {
					opened = true
					return nil, HTTPStoreInfo{}, errors.New("must not open store")
				},
			})
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs(test.args)

			err := command.Execute()
			require.ErrorContains(t, err, test.want)
			assert.False(t, opened)
			assert.Equal(t, 2, ExitCode(err), "invocation errors classify as usage errors")
		})
	}
}

func TestDaemonRepairMessagePrintsStableResultAndDefersPacking(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := storetest.New(t)
	messageID := fixture.CreateMessage("gmail-42")
	var lifecycle []string
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: fixture.Source.Identifier}
	mock.AddMessage("gmail-42", testemail.NewMessage().
		From("alice@example.com").To("bob@example.com").
		Subject("Repaired \u202esubject").Body("Repaired body").Bytes(), []string{"INBOX"})
	pack := packfixture.New(t, attachmentjobs.New, true)
	hash := pack.AddLoose([]byte("repair attachment"))
	adapter := &storeAPIAdapter{store: fixture.Store, attachmentMaintenance: pack.Maintenance}
	archive := syncer.GmailArchive{
		Store: fixture.Store,
		OpenClient: func(_ context.Context, email string, source *store.Source) (gmail.API, error) {
			assert.Equal(fixture.Source.Identifier, email)
			assert.Equal(fixture.Source.ID, source.ID)
			return mock, nil
		},
		RefreshCache: func(context.Context) error {
			lifecycle = append(lifecycle, "cache refreshed")
			return nil
		},
		Options: syncer.Options{AttachmentsDir: filepath.Join(t.TempDir(), "attachments")},
	}
	var output bytes.Buffer
	require.NoError(adapter.repairGmailMessage(t.Context(), archive, api.CLIRepairMessageRequest{Reference: "gmail-42", SourceID: fixture.Source.ID}, &output))
	assert.Nil(pack.PackedEntry(hash))
	assert.True(pack.Maintenance.PackPending())
	assert.Equal(
		"Repaired message "+jsonNumber(messageID)+" (source 1, Gmail gmail-42): Repaired subject\n",
		output.String())
	assert.Equal([]string{"gmail-42"}, mock.GetMessageCalls)
	assert.Equal([]string{"cache refreshed"}, lifecycle)
	var subject string
	require.NoError(fixture.Store.DB().QueryRowContext(
		t.Context(),
		fixture.Store.Rebind(`SELECT subject FROM messages WHERE id = ?`), messageID,
	).Scan(&subject))
	assert.Equal("Repaired \u202esubject", subject)
}

func TestDaemonRepairMessagePropagatesCacheRefreshFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := storetest.New(t)
	fixture.CreateMessage("gmail-42")
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: fixture.Source.Identifier}
	mock.AddMessage("gmail-42", testemail.NewMessage().
		From("alice@example.com").To("bob@example.com").
		Subject("Repaired subject").Body("Repaired body").Bytes(), []string{"INBOX"})
	cacheErr := errors.New("synthetic cache refresh failure")
	archive := syncer.GmailArchive{
		Store:      fixture.Store,
		OpenClient: func(context.Context, string, *store.Source) (gmail.API, error) { return mock, nil },
		RefreshCache: func(ctx context.Context) error {
			var subject string
			require.NoError(fixture.Store.DB().QueryRowContext(ctx, "SELECT subject FROM messages WHERE source_message_id = 'gmail-42'").Scan(&subject))
			assert.Equal("Repaired subject", subject)
			return cacheErr
		},
	}
	var output bytes.Buffer
	adapter := &storeAPIAdapter{store: fixture.Store}
	require.ErrorIs(adapter.repairGmailMessage(t.Context(), archive, api.CLIRepairMessageRequest{Reference: "gmail-42"}, &output), cacheErr)
	assert.NotContains(output.String(), "Repaired message", "do not report complete success before cache refresh")
}

func TestRepairMessageCommandUsesDedicatedRemoteEndpoint(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantBody   generated.CLIRepairMessageRequest
		stdoutLine string
		stderrLine string
	}{
		{
			name:       "hyphen reference",
			args:       []string{"--", "--audit"},
			wantBody:   generated.CLIRepairMessageRequest{Reference: new("--audit")},
			stdoutLine: "repair result\n",
		},
		{
			name: "repair",
			args: []string{"gmail-42", "--source-id", "7"},
			wantBody: generated.CLIRepairMessageRequest{
				Reference: new("gmail-42"),
				SourceID:  new(int64(7)),
			},
			stdoutLine: "repaired remote message\n",
			stderrLine: "repair warning\n",
		},
		{
			name: "audit JSON",
			args: []string{"--audit", "--source-id", "7", "--json"},
			wantBody: generated.CLIRepairMessageRequest{
				Audit:    new(true),
				JSON:     new(true),
				SourceID: new(int64(7)),
			},
			stdoutLine: `{"internal_id":42,"status":"mismatch"}` + "\n",
			stderrLine: "audit warning\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var paths []string
			var preflightCalls atomic.Int32
			var readOnlyCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/api/v1/cli/repair-message":
					assert.Equal(http.MethodPost, r.Method)
					assert.Empty(r.URL.RawQuery)
					var got generated.CLIRepairMessageRequest
					if !assert.NoError(json.NewDecoder(r.Body).Decode(&got)) {
						return
					}
					assert.Equal(test.wantBody, got)
					w.Header().Set("Content-Type", "application/x-ndjson")
					_, _ = w.Write([]byte(`{"type":"stdout","data":` + string(marshalRepairCommandJSON(t, test.stdoutLine)) + `}` + "\n"))
					_, _ = w.Write([]byte(`{"type":"stderr","data":` + string(marshalRepairCommandJSON(t, test.stderrLine)) + `}` + "\n"))
					_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
				default:
					http.Error(w, "unexpected endpoint", http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			testCtx := configureRemoteSyncTest(t, server.URL)
			deps := defaultRepairMessageCommandDeps()
			deps.preflightReauth = func(context.Context, *daemonclient.Client, HTTPStoreInfo, int64) error {
				preflightCalls.Add(1)
				return errors.New("configured remote must not run local OAuth preflight")
			}
			deps.openReadOnlyStore = func(context.Context) (*store.Store, func(), error) {
				readOnlyCalls.Add(1)
				return nil, func() {}, errors.New("configured remote must not require the local archive")
			}

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			command := newRepairMessageCmd(deps)
			command.SetContext(testCtx)
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			command.SetArgs(test.args)

			require.NoError(command.Execute())
			assert.Equal([]string{"/api/v1/cli/repair-message"}, paths)
			assert.Equal(test.stdoutLine, stdout.String())
			assert.Equal(test.stderrLine, stderr.String())
			assert.Zero(preflightCalls.Load())
			assert.Zero(readOnlyCalls.Load())
		})
	}
}

func TestRepairMessageCommandPreflightsOAuthForSelectedLocalSource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var sequence atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "repair must not start", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: server.URL, AllowInsecure: true, HTTPClient: server.Client(),
	})
	require.NoError(err)

	var selectedSourceID int64
	var preflightStep atomic.Int32
	command := newRepairMessageCmd(repairMessageCommandDeps{
		openHTTPStore: func(context.Context) (*daemonclient.Client, HTTPStoreInfo, error) {
			return client, HTTPStoreInfo{Kind: HTTPStoreLocalDaemon}, nil
		},
		preflightReauth: func(_ context.Context, _ *daemonclient.Client, _ HTTPStoreInfo, sourceID int64) error {
			preflightStep.Store(sequence.Add(1))
			selectedSourceID = sourceID
			return errors.New("reauth failed")
		},
	})
	command.SilenceUsage = true
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"gmail-42", "--source-id", "42"})

	err = command.Execute()
	require.EqualError(err, "reauth failed")
	assert.Equal(int64(42), selectedSourceID)
	assert.Equal(int32(1), preflightStep.Load())
	assert.True(command.SilenceUsage, "runtime preflight errors hide usage")
}

func TestRepairMessageCommandResolvesOmittedLocalSourceBeforeScopedOAuthPreflight(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := storetest.New(t)
	targetSource, err := fixture.Store.GetOrCreateSource("gmail", "target@example.com")
	require.NoError(err)
	targetConversation, err := fixture.Store.EnsureConversation(t.Context(), targetSource.ID, "target-thread", "")
	require.NoError(err)
	_, err = fixture.Store.UpsertMessage(&store.Message{
		ConversationID:  targetConversation,
		SourceID:        targetSource.ID,
		SourceMessageID: "gmail-target",
		MessageType:     "email",
	})
	require.NoError(err)

	var sequence atomic.Int32
	var repairStep atomic.Int32
	requestBody := make(chan generated.CLIRepairMessageRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli/repair-message":
			repairStep.Store(sequence.Add(1))
			var body generated.CLIRepairMessageRequest
			if !assert.NoError(json.NewDecoder(r.Body).Decode(&body)) {
				return
			}
			requestBody <- body
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
		default:
			http.Error(w, "unexpected endpoint", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: server.URL, AllowInsecure: true, HTTPClient: server.Client(),
	})
	require.NoError(err)

	var selectedSourceID atomic.Int64
	var preflightStep atomic.Int32
	readOnlyOpened := false
	command := newRepairMessageCmd(repairMessageCommandDeps{
		openHTTPStore: func(context.Context) (*daemonclient.Client, HTTPStoreInfo, error) {
			return client, HTTPStoreInfo{Kind: HTTPStoreLocalDaemon}, nil
		},
		openReadOnlyStore: func(context.Context) (*store.Store, func(), error) {
			readOnlyOpened = true
			return fixture.Store, func() {}, nil
		},
		preflightReauth: func(_ context.Context, _ *daemonclient.Client, _ HTTPStoreInfo, sourceID int64) error {
			selectedSourceID.Store(sourceID)
			preflightStep.Store(sequence.Add(1))
			return nil
		},
	})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"gmail-target"})

	require.NoError(command.Execute())
	assert.True(readOnlyOpened)
	assert.Equal(targetSource.ID, selectedSourceID.Load())
	assert.Equal(int32(1), preflightStep.Load())
	assert.Equal(int32(2), repairStep.Load())
	body := <-requestBody
	require.NotNil(body.SourceID)
	assert.Equal(targetSource.ID, *body.SourceID)
}

func TestRepairMessageCommandLocalResolutionFailsBeforeOAuthOrRepair(t *testing.T) {
	requirements := require.New(t)
	fixture := storetest.New(t)
	otherSource, err := fixture.Store.GetOrCreateSource("gmail", "other@example.com")
	requirements.NoError(err)
	otherConversation, err := fixture.Store.EnsureConversation(t.Context(), otherSource.ID, "other-thread", "")
	requirements.NoError(err)
	_, err = fixture.Store.UpsertMessage(&store.Message{
		ConversationID: otherConversation, SourceID: otherSource.ID,
		SourceMessageID: "shared", MessageType: "email",
	})
	requirements.NoError(err)
	fixture.CreateMessage("shared")
	imap, err := fixture.Store.GetOrCreateSource("imap", "imap@example.com")
	requirements.NoError(err)
	imapConversation, err := fixture.Store.EnsureConversation(t.Context(), imap.ID, "imap-thread", "")
	requirements.NoError(err)
	_, err = fixture.Store.UpsertMessage(&store.Message{
		ConversationID: imapConversation, SourceID: imap.ID,
		SourceMessageID: "imap-message", MessageType: "email",
	})
	requirements.NoError(err)

	for _, test := range []struct {
		name      string
		reference string
		want      string
	}{
		{name: "ambiguous", reference: "shared", want: "ambiguous"},
		{name: "non Gmail", reference: "imap-message", want: "not gmail"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var repairRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				repairRequests.Add(1)
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
			}))
			t.Cleanup(server.Close)
			client, clientErr := daemonclient.New(daemonclient.Config{
				URL: server.URL, AllowInsecure: true, HTTPClient: server.Client(),
			})
			require.NoError(clientErr)

			var preflightCalls atomic.Int32
			command := newRepairMessageCmd(repairMessageCommandDeps{
				openHTTPStore: func(context.Context) (*daemonclient.Client, HTTPStoreInfo, error) {
					return client, HTTPStoreInfo{Kind: HTTPStoreLocalDaemon}, nil
				},
				openReadOnlyStore: func(context.Context) (*store.Store, func(), error) {
					return fixture.Store, func() {}, nil
				},
				preflightReauth: func(context.Context, *daemonclient.Client, HTTPStoreInfo, int64) error {
					preflightCalls.Add(1)
					return errors.New("OAuth preflight must not run")
				},
			})
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs([]string{test.reference})

			require.ErrorContains(command.Execute(), test.want)
			assert.Zero(preflightCalls.Load())
			assert.Zero(repairRequests.Load())
		})
	}
}

func TestDaemonRepairMessageAuditStreamsExactJSONWithoutPacking(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := storetest.New(t)
	messageID := fixture.CreateMessage("gmail-audit")
	_, err := fixture.Store.DB().ExecContext(
		t.Context(),
		fixture.Store.Rebind(`UPDATE messages SET subject = 'stored subject' WHERE id = ?`), messageID)
	require.NoError(err)
	require.NoError(fixture.Store.UpsertMessageRaw(messageID,
		testemail.NewMessage().Subject("raw subject").Body("body").Bytes()))
	pack := packfixture.New(t, attachmentjobs.New, true)
	adapter := &storeAPIAdapter{store: fixture.Store, attachmentMaintenance: pack.Maintenance}
	server := api.NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, adapter, nil, slog.New(slog.DiscardHandler))
	httpServer := httptest.NewServer(server.Router())
	t.Cleanup(httpServer.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: httpServer.URL, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
	require.NoError(err)
	defer func() { _ = client.Close() }()
	var output bytes.Buffer
	require.NoError(client.RunCLIRepairMessage(t.Context(), generated.CLIRepairMessageRequest{Audit: new(true), JSON: new(true), SourceID: &fixture.Source.ID}, func(stream, data string) error {
		assert.Equal("stdout", stream)
		output.WriteString(data)
		return nil
	}))
	assert.False(pack.Maintenance.PackPending())
	var result syncer.RepairAuditResult
	require.NoError(json.Unmarshal(bytes.TrimSpace(output.Bytes()), &result))
	assert.Equal(messageID, result.InternalID)
	assert.Equal(syncer.AuditMismatch, result.Status)
	assert.Equal(syncer.AuditMismatch, result.Fields[syncer.AuditFieldSubject])
	assert.Equal(
		`{"internal_id":`+jsonNumber(messageID)+`,"source_id":1,"source_message_id":"gmail-audit","status":"mismatch","fields":{"attachment_hashes":"match","attachment_part_keys":"match","bcc":"match","body_html":"match","body_text":"inconclusive","cc":"match","from":"mismatch","raw_mime":"match","rfc822_message_id":"match","subject":"mismatch","to":"mismatch"}}`+"\n",
		output.String())
}

func TestDaemonRepairMessageChecksTargetBeforeProviderAccess(t *testing.T) {
	requirements := require.New(t)
	fixture := storetest.New(t)
	otherSource, err := fixture.Store.GetOrCreateSource("gmail", "other@example.com")
	requirements.NoError(err)
	otherConversation, err := fixture.Store.EnsureConversation(t.Context(), otherSource.ID, "other-thread", "")
	requirements.NoError(err)
	_, err = fixture.Store.UpsertMessage(&store.Message{
		ConversationID: otherConversation, SourceID: otherSource.ID,
		SourceMessageID: "shared", MessageType: "email",
	})
	requirements.NoError(err)
	fixture.CreateMessage("shared")
	imap, err := fixture.Store.GetOrCreateSource("imap", "imap@example.com")
	requirements.NoError(err)
	imapConversation, err := fixture.Store.EnsureConversation(t.Context(), imap.ID, "imap-thread", "")
	requirements.NoError(err)
	_, err = fixture.Store.UpsertMessage(&store.Message{
		ConversationID: imapConversation, SourceID: imap.ID,
		SourceMessageID: "imap-message", MessageType: "email", Subject: sql.NullString{String: "imap", Valid: true},
	})
	requirements.NoError(err)
	clientCalls := 0
	archive := syncer.GmailArchive{
		Store: fixture.Store,
		OpenClient: func(context.Context, string, *store.Source) (gmail.API, error) {
			clientCalls++
			return gmail.NewMockAPI(), nil
		},
	}
	for _, test := range []struct {
		name string
		arg  string
		want string
	}{
		{name: "ambiguous", arg: "shared", want: "ambiguous"},
		{name: "non gmail", arg: "imap-message", want: "not gmail"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			_, err := archive.Repair(t.Context(), syncer.RepairRequest{Reference: test.arg})
			require.ErrorContains(err, test.want)
		})
	}
	assert.Zero(t, clientCalls)
}

func jsonNumber(value int64) string {
	return strconv.FormatInt(value, 10)
}

func marshalRepairCommandJSON(t *testing.T, value string) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}

func TestDaemonRepairMessageAuditStopsOnCancellationAndStreamFailure(t *testing.T) {
	f := storetest.New(t)
	f.CreateMessage("one")
	f.CreateMessage("two")
	adapter := &storeAPIAdapter{store: f.Store}
	req := api.CLIRepairMessageRequest{Audit: true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := 0
	err := adapter.RunCLIRepairMessage(ctx, req, func(api.CLIRepairMessageEvent) error {
		count++
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, count)
	disconnected := errors.New("stream disconnected")
	err = adapter.RunCLIRepairMessage(t.Context(), req, func(api.CLIRepairMessageEvent) error { return disconnected })
	require.ErrorIs(t, err, disconnected)
}

func TestDaemonRepairMessageTreatsFlagAsReference(t *testing.T) {
	_, state := setupCommandOAuth(t)
	f := storetest.New(t)
	adapter := &storeAPIAdapter{store: f.Store, config: state.cfg, logger: state.logger}
	err := adapter.RunCLIRepairMessage(t.Context(), api.CLIRepairMessageRequest{Reference: "--audit"}, nil)
	require.EqualError(t, err, `repair message "--audit" not found`)
}
