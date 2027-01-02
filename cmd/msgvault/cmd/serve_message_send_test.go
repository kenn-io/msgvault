package cmd

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

const (
	messageSendTestAccount = "beeper-account"
	messageSendTestChat    = "!direct:beeper.local"
	messageSendTestReply   = "remote-original"
)

var messageSendTestSentAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// fakeBeeperSend records requests and answers like Beeper Desktop.
type fakeBeeperSend struct {
	mu           sync.Mutex
	requests     []string
	sent         map[string]any
	account      string
	merged       bool
	chatType     string // live chat type; empty means "single"
	sendStatus   int
	uploadStatus int
	upload       string
}

func (f *fakeBeeperSend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/chats/"+messageSendTestChat+"/messages/"+messageSendTestReply:
		_, _ = fmt.Fprintf(w, `{"id":%q,"chatID":%q,"timestamp":%q}`, messageSendTestReply, messageSendTestChat, messageSendTestSentAt.Format(time.RFC3339))
	case r.Method == http.MethodGet && r.URL.Path == "/v1/chats/"+messageSendTestChat:
		merge := "null"
		if f.merged {
			merge = "{}"
		}
		chatType := f.chatType
		if chatType == "" {
			chatType = "single"
		}
		_, _ = fmt.Fprintf(w, `{"id":%q,"accountID":%q,"type":%q,"merge":%s}`, messageSendTestChat, f.account, chatType, merge)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/assets/upload":
		file, _, err := r.FormFile("file")
		if err == nil {
			data, _ := io.ReadAll(file)
			f.upload = string(data)
			_ = file.Close()
		}
		if f.uploadStatus != 0 {
			w.WriteHeader(f.uploadStatus)
			return
		}
		_, _ = io.WriteString(w, `{"uploadID":"upload-1"}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chats/"+messageSendTestChat+"/messages":
		_ = json.NewDecoder(r.Body).Decode(&f.sent)
		if f.sendStatus != 0 {
			w.WriteHeader(f.sendStatus)
			return
		}
		_, _ = fmt.Fprintf(w, `{"chatID":%q,"pendingMessageID":"pending-1"}`, messageSendTestChat)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// reset forgets earlier requests and answers like a healthy Beeper Desktop.
func (f *fakeBeeperSend) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests, f.sent, f.account, f.merged, f.chatType = nil, nil, messageSendTestAccount, false, ""
	f.sendStatus, f.uploadStatus, f.upload = 0, 0, ""
}

type messageSendFixture struct {
	store          *store.Store
	source         *store.Source
	person         *store.Person
	conversationID int64
	beeper         *fakeBeeperSend
	adapter        *storeAPIAdapter
}

// newMessageSendFixture archives a verified direct Beeper chat with one bound
// person whose person-wide delivery policy is send_allowed.
func newMessageSendFixture(t *testing.T, conversationType string) messageSendFixture {
	t.Helper()
	ctx := t.Context()
	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource("beeper", messageSendTestAccount)
	require.NoError(t, err)
	peer, err := st.EnsureParticipantByIdentifier("email", "peer@example.test", "Avery Example")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(peer)
	require.NoError(t, err)
	conversationID, err := st.EnsureConversationWithType(source.ID, messageSendTestChat, conversationType, "Avery Example")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(conversationID, peer, "member"))
	// An approval covers only the chats that were archived before it.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE conversations SET created_at=? WHERE id=?`), time.Now().Add(-time.Hour).UTC(), conversationID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), source.ID)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, conversationID, store.MessagingRouteEvidence{
		ChatID: messageSendTestChat, AccountID: messageSendTestAccount, Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer},
	}))
	state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: person.VCardUID})
	require.NoError(t, err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: person.VCardUID, ExpectedRevision: state.Revision, Policy: store.DeliverySendAllowed,
		ScopeAcknowledgement: store.DeliveryPersonAllRoutes, Actor: "owner", Reason: "test",
	})
	require.NoError(t, err)
	fake := &fakeBeeperSend{account: messageSendTestAccount}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	cfg.Beeper.URL = server.URL
	require.NoError(t, desktop.SaveToken(cfg.TokensDir(), "test-token"))
	adapter := &storeAPIAdapter{
		store: st, config: cfg, logger: testLoggerValue(),
		beeperDraftPolicy: []config.GmailDraftSource{{SourceID: source.ID, Enabled: true}},
	}
	return messageSendFixture{store: st, source: source, person: person, conversationID: conversationID, beeper: fake, adapter: adapter}
}

func (f messageSendFixture) run(t *testing.T, req api.CLIRunRequest, flags ...string) (messageSendOutput, []api.CLIRunEvent, error) {
	t.Helper()
	req.Args = append([]string{"message", "send", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", messageSendTestChat, "--json"}, flags...)
	var events []api.CLIRunEvent
	err := f.adapter.runCLIMessageSend(t.Context(), req, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	var output messageSendOutput
	if len(events) > 0 {
		require.NoError(t, json.Unmarshal([]byte(events[len(events)-1].Data), &output))
	}
	return output, events, err
}

func TestMessageSendDeliversAdmittedText(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newMessageSendFixture(t, "direct_chat")
	output, events, err := f.run(t, api.CLIRunRequest{}, "--body", "On my way", "--log-level=debug", "--verbose", "--log-sql", "--log-sql-slow-ms=5")
	require.NoError(err)
	require.Len(events, 1)
	assert.Equal(cliStreamStdout, events[0].Type)
	assert.Equal("accepted", output.Status)
	assert.Equal("pending-1", output.PendingMessageID)
	assert.Equal(f.person.VCardUID, output.PersonUID)
	assert.Equal("person_default", output.PolicyScope)
	assert.Equal([]string{"GET /v1/chats/" + messageSendTestChat, "POST /v1/chats/" + messageSendTestChat + "/messages"}, f.beeper.requests)
	assert.Equal(map[string]any{"text": "On my way"}, f.beeper.sent)
}

func TestMessageSendUsesAccountFallback(t *testing.T) {
	f := newMessageSendFixture(t, "direct_chat")
	ctx := t.Context()
	person, err := f.store.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: f.person.VCardUID})
	require.NoError(t, err)
	_, err = f.store.ClearDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{PersonUID: f.person.VCardUID, ExpectedRevision: person.Revision, Actor: "owner", Reason: "inherit"})
	require.NoError(t, err)
	_, err = f.store.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{SourceID: f.source.ID, Policy: store.DeliverySendAllowed, ExpectedRevision: 1, Actor: "owner", Reason: "allow"})
	require.NoError(t, err)
	output, _, err := f.run(t, api.CLIRunRequest{}, "--body", "Hello")
	require.NoError(t, err)
	assert.Equal(t, "source", output.PolicyScope)
	assert.Equal(t, f.person.VCardUID, output.PersonUID)
	assert.Equal(t, "Hello", f.beeper.sent["text"])
}

func TestMessageSendUploadsOneFileAndReplies(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newMessageSendFixture(t, "direct_chat")
	messageID, err := f.store.UpsertMessage(&store.Message{
		ConversationID: f.conversationID, SourceID: f.source.ID, SourceMessageID: messageSendTestReply,
		MessageType: "beeper", SentAt: sql.NullTime{Time: messageSendTestSentAt, Valid: true},
	})
	require.NoError(err)
	cwd := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(cwd, "photo.txt"), []byte("content"), 0o600))

	output, _, err := f.run(t, api.CLIRunRequest{Cwd: cwd}, "--file", "photo.txt", "--reply-to", strconv.FormatInt(messageID, 10))
	require.NoError(err)
	assert.Equal("accepted", output.Status)
	assert.Equal("photo.txt", output.FileName)
	assert.Equal(messageSendTestReply, output.ReplyToMessageID)
	assert.Equal("content", f.beeper.upload)
	assert.Equal(map[string]any{"replyToMessageID": messageSendTestReply, "attachment": map[string]any{"uploadID": "upload-1"}}, f.beeper.sent)
	assert.Equal([]string{
		"GET /v1/chats/" + messageSendTestChat,
		"GET /v1/chats/" + messageSendTestChat + "/messages/" + messageSendTestReply,
		"POST /v1/assets/upload",
		"POST /v1/chats/" + messageSendTestChat + "/messages",
	}, f.beeper.requests)
}

// Refusals before admission or by the delivery policy never contact Beeper.
func TestMessageSendRefusesWithoutContactingBeeper(t *testing.T) {
	off := func(t *testing.T, f messageSendFixture) api.CLIRunRequest {
		t.Helper()
		_, err := f.store.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{SourceID: f.source.ID, ExpectedRevision: 1, Policy: store.DeliveryOff, Actor: "owner", Reason: "pause"})
		require.NoError(t, err)
		return api.CLIRunRequest{}
	}
	shared := newMessageSendFixture(t, "direct_chat")
	for _, tc := range []struct {
		name, code, reason string
		wantScope          string
		wantPerson         bool
		conversationType   string
		// ownArchive marks a case that changes the policies of its archive.
		ownArchive bool
		setup      func(t *testing.T, f messageSendFixture) api.CLIRunRequest
		flags      []string
		// reply names an archived --reply-to target outside the sent chat.
		reply string
	}{
		{name: "account off", ownArchive: true, code: "draft_required", reason: "source_off", wantScope: "source", wantPerson: true, setup: off},
		{name: "group off", ownArchive: true, code: "draft_required", reason: "source_off", wantScope: "source", conversationType: "group_chat", setup: off},
		{name: "person not approved", ownArchive: true, code: "draft_required", reason: "draft_required", wantScope: "person_default", wantPerson: true,
			setup: func(t *testing.T, f messageSendFixture) api.CLIRunRequest {
				t.Helper()
				state, err := f.store.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{PersonUID: f.person.VCardUID})
				require.NoError(t, err)
				_, err = f.store.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{
					PersonUID: f.person.VCardUID, ExpectedRevision: state.Revision, Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "test",
				})
				require.NoError(t, err)
				return api.CLIRunRequest{}
			}},
		{name: "group chat", code: "draft_required", reason: "chat_route_unverified", conversationType: "group_chat"},
		{name: "drafts grant disabled", code: "draft_disabled",
			setup: func(t *testing.T, f messageSendFixture) api.CLIRunRequest {
				t.Helper()
				allowed := f.adapter.beeperDraftPolicy
				t.Cleanup(func() { f.adapter.beeperDraftPolicy = allowed })
				f.adapter.beeperDraftPolicy = nil
				return api.CLIRunRequest{}
			}},
		{name: "draft lint error", code: "draft_lint_failed", flags: []string{"--body", "Hello [NAME]"}},
		{name: "source sync active", code: "sync_active",
			setup: func(t *testing.T, f messageSendFixture) api.CLIRunRequest {
				t.Helper()
				execution, err := f.store.AcquireSyncExecutionContext(t.Context(), f.source.ID)
				require.NoError(t, err)
				t.Cleanup(func() { _ = execution.Release() })
				return api.CLIRunRequest{}
			}},
		{name: "agent grant", code: "not_permitted",
			setup: func(t *testing.T, f messageSendFixture) api.CLIRunRequest {
				t.Helper()
				return api.CLIRunRequest{Grant: &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}}}
			}},
		{name: "relative file without working directory", code: "invalid_args", flags: []string{"--file", "photo.jpg"}},
		{name: "reply in another chat", code: "invalid_reply_target", reply: "other_chat"},
		{name: "reply from another source", code: "invalid_reply_target", reply: "other_source"},
		{name: "missing reply", code: "invalid_reply_target", reply: "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := shared
			if tc.ownArchive || tc.conversationType != "" {
				f = newMessageSendFixture(t, cmp.Or(tc.conversationType, "direct_chat"))
			}
			req := api.CLIRunRequest{}
			if tc.setup != nil {
				req = tc.setup(t, f)
			}
			flags := tc.flags
			if flags == nil {
				flags = []string{"--body", "On my way"}
			}
			if tc.reply != "" {
				flags = append(flags, "--reply-to", strconv.FormatInt(messageSendReplyOutsideChat(t, f, tc.reply), 10))
			}
			output, _, err := f.run(t, req, flags...)
			assertBeeperDraftCode(t, err, tc.code)
			if tc.reason != "" {
				assert.Equal(tc.code, output.Status)
				assert.Equal(tc.reason, output.Reason)
				assert.Equal(tc.wantScope, output.PolicyScope)
				if tc.wantPerson {
					assert.Equal(f.person.VCardUID, output.PersonUID)
				} else {
					assert.Empty(output.PersonUID)
				}
			}
			require.Empty(f.beeper.requests)
		})
	}
}

func TestMessageSendReportsSharedAddressConflictAttribution(t *testing.T) {
	for _, tc := range []struct {
		name           string
		otherDraftOnly bool
		wantScope      string
	}{
		{name: "conflicting send_allowed person", otherDraftOnly: false, wantScope: "source"},
		{name: "conflicting draft_only person", otherDraftOnly: true, wantScope: "person_default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newMessageSendFixture(t, "direct_chat")
			ctx := t.Context()

			// Switch Avery to inherit account-level send_allowed so Bob's
			// person_default draft_only scope is visibly distinct from source.
			averyState, err := f.store.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: f.person.VCardUID})
			require.NoError(err)
			_, err = f.store.ClearDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
				PersonUID: f.person.VCardUID, ExpectedRevision: averyState.Revision, Actor: "owner", Reason: "inherit",
			})
			require.NoError(err)
			_, err = f.store.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
				SourceID: f.source.ID, ExpectedRevision: 1, Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "allow",
			})
			require.NoError(err)

			otherPeer, err := f.store.EnsureParticipantByPhone(ctx, "+12025550199", "Bob Conflict", "beeper")
			require.NoError(err)
			other, _, err := f.store.CreatePersonFromParticipantContext(ctx, otherPeer)
			require.NoError(err)
			if tc.otherDraftOnly {
				otherState, err := f.store.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: other.VCardUID})
				require.NoError(err)
				_, err = f.store.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
					PersonUID: other.VCardUID, ExpectedRevision: otherState.Revision,
					Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "veto",
				})
				require.NoError(err)
			}

			// Give Avery's chat peer an active observation for Bob's phone number.
			require.NoError(f.store.SetConversationPolicyOverride(ctx, f.source.ID, messageSendTestChat, "full"))
			var averyPeer int64
			require.NoError(f.store.DB().QueryRowContext(ctx, f.store.Rebind(`SELECT participant_id FROM person_participants WHERE person_id=?`), f.person.ID).Scan(&averyPeer))
			_, err = f.store.RecordContactObservationContext(ctx, averyPeer, store.ParticipantContactObservationInput{
				SourceID: &f.source.ID, ConversationID: &f.conversationID,
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550199",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
			})
			require.NoError(err)

			// JSON output reports verified recipient, conflict person, reason, and deciding scope.
			output, events, err := f.run(t, api.CLIRunRequest{}, "--body", "Hello")
			assertBeeperDraftCode(t, err, "draft_required")
			assert.Equal("draft_required", output.Status)
			assert.Equal("chat_address_conflict", output.Reason)
			assert.Equal(f.person.VCardUID, output.PersonUID)
			assert.Equal([]string{other.VCardUID}, output.ConflictPersonUIDs)
			assert.Equal(tc.wantScope, output.PolicyScope)
			require.NotEmpty(events)
			assert.Equal(cliStreamStderr, events[len(events)-1].Type)
			assert.Empty(f.beeper.requests)

			// Plain text output reports the same attribution and conflict.
			var textEvents []api.CLIRunEvent
			err = f.adapter.runCLIMessageSend(ctx, api.CLIRunRequest{
				Args: []string{"message", "send", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", messageSendTestChat, "--body", "Hello"},
			}, func(event api.CLIRunEvent) error {
				textEvents = append(textEvents, event)
				return nil
			})
			assertBeeperDraftCode(t, err, "draft_required")
			require.Len(textEvents, 1)
			assert.Equal(cliStreamStderr, textEvents[0].Type)
			text := textEvents[0].Data
			assert.Contains(text, "status: draft_required\n")
			assert.Contains(text, "reason: chat_address_conflict\n")
			assert.Contains(text, "person: "+f.person.VCardUID+"\n")
			assert.Contains(text, "conflict person: "+other.VCardUID+"\n")
			assert.Contains(text, "policy: "+tc.wantScope+"\n")
			assert.Empty(f.beeper.requests)
		})
	}
}

// messageSendReplyOutsideChat returns the ID of an archived message that the
// sent chat cannot reply to: one in another chat of the same source, one in
// the same chat ID under another source, or an ID that was never archived.
func messageSendReplyOutsideChat(t *testing.T, f messageSendFixture, where string) int64 {
	t.Helper()
	sourceID, chat := f.source.ID, "!other:beeper.local"
	switch where {
	case "missing":
		return 999999
	case "other_source":
		other, err := f.store.GetOrCreateSource("beeper", "other-account")
		require.NoError(t, err)
		sourceID, chat = other.ID, messageSendTestChat
	}
	conversationID, err := f.store.EnsureConversationWithType(sourceID, chat, "direct_chat", "Other chat")
	require.NoError(t, err)
	id, err := f.store.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: sourceID, SourceMessageID: messageSendTestReply,
		MessageType: "beeper", SentAt: sql.NullTime{Time: messageSendTestSentAt, Valid: true},
	})
	require.NoError(t, err)
	return id
}

func TestMessageSendProviderOutcomes(t *testing.T) {
	f := newMessageSendFixture(t, "direct_chat")
	for _, tc := range []struct {
		name, code string
		mutate     func(*fakeBeeperSend)
		file       bool
		requests   int
	}{
		{name: "unknown outcome", code: "remote_unknown", mutate: func(b *fakeBeeperSend) { b.sendStatus = 500 }, requests: 2},
		{name: "rejected", code: "provider_rejected", mutate: func(b *fakeBeeperSend) { b.sendStatus = 409 }, requests: 2},
		{name: "foreign account", code: "provider_identity_mismatch", mutate: func(b *fakeBeeperSend) { b.account = "other-account" }, requests: 1},
		{name: "merged chat", code: "not_supported", mutate: func(b *fakeBeeperSend) { b.merged = true }, requests: 1},
		{name: "upload rejected", code: "provider_rejected", mutate: func(b *fakeBeeperSend) { b.uploadStatus = 413 }, file: true, requests: 2},
		{name: "upload failed", code: "provider_unavailable", mutate: func(b *fakeBeeperSend) { b.uploadStatus = 500 }, file: true, requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			f.beeper.reset()
			tc.mutate(f.beeper)
			flags := []string{"--body", "On my way"}
			req := api.CLIRunRequest{}
			if tc.file {
				req.Cwd = t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(req.Cwd, "photo.txt"), []byte("content"), 0o600))
				flags = append(flags, "--file", "photo.txt")
			}
			output, events, err := f.run(t, req, flags...)
			assertBeeperDraftCode(t, err, tc.code)
			assert.Equal(tc.code, output.Status)
			if assert.NotEmpty(events) {
				assert.Equal(cliStreamStderr, events[len(events)-1].Type)
			}
			assert.Len(f.beeper.requests, tc.requests)
		})
	}
}

// Archived route proof can lag the live chat. A chat Beeper now reports as
// anything but a direct chat gets no upload and no message.
func TestMessageSendRefusesChatThatIsNoLongerDirect(t *testing.T) {
	f := newMessageSendFixture(t, "direct_chat")
	for _, chatType := range []string{"group", "channel"} {
		t.Run(chatType, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f.beeper.reset()
			f.beeper.chatType = chatType
			req := api.CLIRunRequest{Cwd: t.TempDir()}
			require.NoError(os.WriteFile(filepath.Join(req.Cwd, "photo.txt"), []byte("content"), 0o600))
			output, events, err := f.run(t, req, "--body", "On my way", "--file", "photo.txt")
			assertBeeperDraftCode(t, err, "draft_required")
			assert.Equal("draft_required", output.Status)
			assert.Equal("chat_not_direct", output.Reason)
			if assert.NotEmpty(events) {
				assert.Equal(cliStreamStderr, events[len(events)-1].Type)
			}
			assert.Equal([]string{"GET /v1/chats/" + messageSendTestChat}, f.beeper.requests)
			assert.Empty(f.beeper.upload)
			assert.Nil(f.beeper.sent)
		})
	}
}

func TestParseMessageSendArgs(t *testing.T) {
	for _, args := range [][]string{
		{"--to", "chat", "--body", "hi"},
		{"--source-id", "1", "--account", "a", "--to", "chat", "--body", "hi"},
		{"--source-id", "1", "--body", "hi"},
		{"--source-id", "1", "--to", "chat"},
		{"--source-id", "1", "--to", "chat", "--body", "hi", "--body", "again"},
		{"--source-id", "1", "--to", "chat", "--body", "hi", "--cc", "x"},
		{"--source-id", "1", "--to", "chat", "--file", ""},
		{"--source-id", "1", "--to", "chat", "positional"},
	} {
		_, err := parseMessageSendArgs(append([]string{"message", "send"}, args...))
		assertBeeperDraftCode(t, err, "invalid_args")
	}
	intent, err := parseMessageSendArgs([]string{"message", "send", "--source-id=7", "--to= chat ", "--file=/tmp/x", "--json"})
	require.NoError(t, err)
	assert.Equal(t, messageSendIntent{SourceID: 7, SourceIDSet: true, To: "chat", File: "/tmp/x", JSON: true}, intent)
	// The client forwards root logging flags; boolean ones never take a value.
	for _, logging := range [][]string{
		{"--log-level", "debug"},
		{"--log-level=warn"},
		{"--verbose", "--log-sql"},
		{"--verbose=false"},
		{"--log-sql-slow-ms", "5"},
		{"--log-sql-slow-ms=250"},
	} {
		args := append([]string{"message", "send"}, logging...)
		intent, err := parseMessageSendArgs(append(args, "--source-id", "7", "--to", "chat", "--body", "hi"))
		require.NoError(t, err, "flags: %v", logging)
		assert.Equal(t, messageSendIntent{SourceID: 7, SourceIDSet: true, To: "chat", Body: "hi"}, intent)
	}
	_, err = parseMessageSendArgs([]string{"message", "send", "--source-id", "7", "--to", "chat", "--body", "hi", "--verbose=maybe"})
	assertBeeperDraftCode(t, err, "invalid_args")
}
