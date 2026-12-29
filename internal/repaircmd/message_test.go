package repaircmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func testMessage(rt MessageRuntime) *cobra.Command {
	return Message(func(*cobra.Command) MessageRuntime { return rt })
}

func TestRepairMessageCommandTreatsHyphenReferenceAfterTerminatorAsRepair(t *testing.T) {
	storeErr := errors.New("writable store opened for repair")
	auditOpened := false
	command := testMessage(MessageRuntime{
		IsSubprocess: true,
		OpenWritable: func(context.Context) (*store.Store, func(), error) {
			return nil, func() {}, storeErr
		},
		OpenReadOnly: func(context.Context) (*store.Store, func(), error) {
			auditOpened = true
			return nil, func() {}, errors.New("must not audit")
		},
	})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--", "--audit"})

	require.ErrorIs(t, command.Execute(), storeErr)
	assert.False(t, auditOpened, "a reference spelled like a flag must not select audit mode")
}

func TestRepairMessageCommandRunsProductionRepairAndPrintsStableResult(t *testing.T) {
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
	command := testMessage(MessageRuntime{
		IsSubprocess: true,
		OpenWritable: func(context.Context) (*store.Store, func(), error) {
			return fixture.Store, func() { lifecycle = append(lifecycle, "store closed") }, nil
		},
		Refresh: func(context.Context) error {
			lifecycle = append(lifecycle, "cache refreshed")
			return nil
		},
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
		NewGmailClient: func(context.Context, *store.Source) (gmail.API, error) {
			return mock, nil
		},
	})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"gmail-42", "--source-id", "1"})

	require.NoError(command.Execute())
	assert.Equal(
		"Repaired message "+jsonNumber(messageID)+" (source 1, Gmail gmail-42): Repaired subject\n",
		output.String())
	assert.Equal([]string{"gmail-42"}, mock.GetMessageCalls)
	assert.Equal([]string{"store closed", "cache refreshed"}, lifecycle)
	var subject string
	require.NoError(fixture.Store.DB().QueryRowContext(
		t.Context(),
		fixture.Store.Rebind(`SELECT subject FROM messages WHERE id = ?`), messageID,
	).Scan(&subject))
	assert.Equal("Repaired \u202esubject", subject)
}

func TestRepairMessageCommandPropagatesCacheRefreshFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := storetest.New(t)
	fixture.CreateMessage("gmail-42")
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: fixture.Source.Identifier}
	mock.AddMessage("gmail-42", testemail.NewMessage().
		From("alice@example.com").To("bob@example.com").
		Subject("Repaired subject").Body("Repaired body").Bytes(), []string{"INBOX"})
	storeClosed := false
	cacheErr := errors.New("synthetic cache refresh failure")
	command := testMessage(MessageRuntime{
		IsSubprocess: true,
		OpenWritable: func(context.Context) (*store.Store, func(), error) {
			return fixture.Store, func() { storeClosed = true }, nil
		},
		Refresh: func(context.Context) error {
			assert.True(storeClosed, "writable store must close before cache refresh")
			return cacheErr
		},
		NewGmailClient: func(context.Context, *store.Source) (gmail.API, error) {
			return mock, nil
		},
	})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"gmail-42", "--source-id", "1"})

	require.ErrorIs(command.Execute(), cacheErr)
	assert.True(storeClosed)
	assert.NotContains(output.String(), "Repaired message", "do not report complete success before cache refresh")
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
	command := testMessage(MessageRuntime{
		OpenDaemon: func(context.Context) (MessageDaemon, error) {
			return MessageDaemon{Client: client, Local: true, Preflight: func(_ context.Context, sourceID int64) error {
				preflightStep.Store(sequence.Add(1))
				selectedSourceID = sourceID
				return errors.New("reauth failed")
			}}, nil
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
	command := testMessage(MessageRuntime{
		OpenReadOnly: func(context.Context) (*store.Store, func(), error) {
			readOnlyOpened = true
			return fixture.Store, func() {}, nil
		},
		OpenDaemon: func(context.Context) (MessageDaemon, error) {
			return MessageDaemon{Client: client, Local: true, Preflight: func(_ context.Context, sourceID int64) error {
				selectedSourceID.Store(sourceID)
				preflightStep.Store(sequence.Add(1))
				return nil
			}}, nil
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
			command := testMessage(MessageRuntime{
				OpenReadOnly: func(context.Context) (*store.Store, func(), error) {
					return fixture.Store, func() {}, nil
				},
				OpenDaemon: func(context.Context) (MessageDaemon, error) {
					return MessageDaemon{Client: client, Local: true, Preflight: func(context.Context, int64) error {
						preflightCalls.Add(1)
						return errors.New("OAuth preflight must not run")
					}}, nil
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

func TestRepairMessageCommandAuditUsesReadOnlyStoreAndExactJSON(t *testing.T) {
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
	readOnlyOpened := false
	command := testMessage(MessageRuntime{
		IsSubprocess: true,
		OpenWritable: func(context.Context) (*store.Store, func(), error) {
			return nil, func() {}, errors.New("audit must not open writable store")
		},
		OpenReadOnly: func(context.Context) (*store.Store, func(), error) {
			readOnlyOpened = true
			return fixture.Store, func() {}, nil
		},
	})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--audit", "--source-id", "1", "--json"})

	require.NoError(command.Execute())
	assert.True(readOnlyOpened)
	var result syncer.RepairAuditResult
	require.NoError(json.Unmarshal(bytes.TrimSpace(output.Bytes()), &result))
	assert.Equal(messageID, result.InternalID)
	assert.Equal(syncer.AuditMismatch, result.Status)
	assert.Equal(syncer.AuditMismatch, result.Fields[syncer.AuditFieldSubject])
	assert.Equal(
		`{"internal_id":`+jsonNumber(messageID)+`,"source_id":1,"source_message_id":"gmail-audit","status":"mismatch","fields":{"attachment_hashes":"match","attachment_part_keys":"match","bcc":"match","body_html":"match","body_text":"inconclusive","cc":"match","from":"mismatch","raw_mime":"match","rfc822_message_id":"match","subject":"mismatch","to":"mismatch"}}`+"\n",
		output.String())
}

func TestRepairMessageCommandSurfacesAmbiguousAndNonGmailTargetsBeforeProviderAccess(t *testing.T) {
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
	rt := MessageRuntime{
		IsSubprocess: true,
		OpenWritable: func(context.Context) (*store.Store, func(), error) { return fixture.Store, func() {}, nil },
		NewGmailClient: func(context.Context, *store.Source) (gmail.API, error) {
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
			command := testMessage(rt)
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs([]string{test.arg})
			require.ErrorContains(command.Execute(), test.want)
		})
	}
	assert.Zero(t, clientCalls)
}

func jsonNumber(value int64) string {
	return strconv.FormatInt(value, 10)
}
