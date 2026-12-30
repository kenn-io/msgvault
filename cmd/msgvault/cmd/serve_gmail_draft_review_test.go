package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

type scriptedGmailDraftClient struct {
	createDraft    *gmail.Draft
	createErr      error
	createThreadID string
	getDraft       *gmail.Draft
	getErr         error
	updateDraft    *gmail.Draft
	updateErr      error
	updateHook     func()
	deleteErr      error
	deleteHook     func()
	sendAs         []gmail.SendAs
	sendAsErr      error

	createCalls int
	getCalls    int
	updateCalls int
	updateRaw   []byte
	deleteCalls int
	listCalls   int
}

func (c *scriptedGmailDraftClient) CreateDraft(_ context.Context, raw []byte, threadID string) (*gmail.Draft, error) {
	c.createCalls++
	c.createThreadID = threadID
	if threadID == "" {
		// Gmail assigns a fresh thread to a draft created without one.
		threadID = "gmail-new-thread"
	}
	if c.createErr != nil {
		return nil, c.createErr
	}
	if c.createDraft != nil {
		return c.createDraft, nil
	}
	return &gmail.Draft{
		ID: "gmail-draft-created",
		Message: gmail.RawMessage{
			ID: "gmail-message-created", ThreadID: threadID, Raw: append([]byte(nil), raw...),
		},
	}, nil
}

func (c *scriptedGmailDraftClient) GetDraft(context.Context, string) (*gmail.Draft, error) {
	c.getCalls++
	if c.getErr != nil {
		return nil, c.getErr
	}
	if c.getDraft == nil {
		return nil, errors.New("test Gmail draft was not configured")
	}
	return c.getDraft, nil
}

func (c *scriptedGmailDraftClient) UpdateDraft(_ context.Context, _ string, raw []byte, _ string) (*gmail.Draft, error) {
	c.updateCalls++
	c.updateRaw = append([]byte(nil), raw...)
	if c.updateHook != nil {
		c.updateHook()
	}
	if c.updateErr != nil {
		return nil, c.updateErr
	}
	if c.updateDraft == nil {
		return nil, errors.New("test Gmail update was not configured")
	}
	return c.updateDraft, nil
}

func (c *scriptedGmailDraftClient) DeleteDraft(context.Context, string) error {
	c.deleteCalls++
	if c.deleteHook != nil {
		c.deleteHook()
	}
	return c.deleteErr
}

func (c *scriptedGmailDraftClient) ListSendAs(context.Context) ([]gmail.SendAs, error) {
	c.listCalls++
	if c.sendAsErr != nil {
		return nil, c.sendAsErr
	}
	return c.sendAs, nil
}

func (c *scriptedGmailDraftClient) Close() error { return nil }

type gmailDraftTestFixture struct {
	store          *store.Store
	source         *store.Source
	conversationID int64
	parentID       int64
	client         *scriptedGmailDraftClient
	adapter        *storeAPIAdapter
}

func newGmailDraftTestFixture(t *testing.T) gmailDraftTestFixture {
	t.Helper()
	return newGmailDraftTestFixtureOn(t, store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")))
}

func newSQLiteGmailDraftTestFixture(t *testing.T) gmailDraftTestFixture {
	t.Helper()
	return newGmailDraftTestFixtureOn(t, false)
}

type gmailDraftRows struct{ sourceID, conversationID, parentID int64 }

// gmailDraftArchiveRows holds the IDs in gmailDraftArchive. Copies keep them.
var gmailDraftArchiveRows gmailDraftRows

var gmailDraftArchive = seededArchive{seed: func(t *testing.T, st *store.Store) {
	t.Helper()
	gmailDraftArchiveRows = seedGmailDraftRows(t, st)
}}

func seedGmailDraftRows(t *testing.T, st *store.Store) gmailDraftRows {
	t.Helper()
	source, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(source.ID, source.Identifier, "manual"))
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "gmail-thread-1", "Question")
	require.NoError(t, err)
	senderID, err := st.EnsureParticipant("sender@example.test", "Sender", "example.test")
	require.NoError(t, err)
	ownerID, err := st.EnsureParticipant(source.Identifier, "", "example.test")
	require.NoError(t, err)
	parentRaw := []byte("From: Sender <sender@example.test>\r\n" +
		"To: " + source.Identifier + "\r\n" +
		"Subject: Question\r\n" +
		"Message-ID: <gmail-parent@example.test>\r\n\r\n" +
		"Parent body\r\n")
	parentID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: "gmail-parent-1",
			ConversationID:  conversationID,
			RFC822MessageID: sql.NullString{String: "gmail-parent@example.test", Valid: true},
			MessageType:     store.MessageTypeEmail,
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "gmail-thread-1", ConversationType: "email_thread", Title: "Question",
		},
		BodyText: sql.NullString{String: "Parent body", Valid: true}, RawMIME: parentRaw,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{senderID}, EmailAddresses: []string{"sender@example.test"}},
			{Type: "to", ParticipantIDs: []int64{ownerID}, EmailAddresses: []string{source.Identifier}},
		},
	})
	require.NoError(t, err)
	return gmailDraftRows{sourceID: source.ID, conversationID: conversationID, parentID: parentID}
}

func newGmailDraftTestFixtureOn(t *testing.T, postgres bool) gmailDraftTestFixture {
	t.Helper()
	cfg := &config.Config{
		Data:  config.DataConfig{DataDir: t.TempDir()},
		OAuth: config.OAuthConfig{ServiceAccountKey: "synthetic-service-account"},
	}

	var st *store.Store
	var rows gmailDraftRows
	if postgres {
		st = testutil.NewTestStore(t)
		rows = seedGmailDraftRows(t, st)
	} else {
		st = gmailDraftArchive.open(t, filepath.Join(t.TempDir(), "msgvault.db"))
		rows = gmailDraftArchiveRows
	}
	source, err := st.GetSourceByID(rows.sourceID)
	require.NoError(t, err)

	client := &scriptedGmailDraftClient{
		sendAs: []gmail.SendAs{
			{Email: source.Identifier, Primary: true, Default: true, VerificationStatus: "accepted"},
			{Email: "alias@example.test", VerificationStatus: "accepted"},
		},
	}
	adapter := &storeAPIAdapter{
		store:            st,
		config:           cfg,
		logger:           testLoggerValue(),
		gmailDraftPolicy: []config.GmailDraftSource{{SourceID: source.ID, Enabled: true}},
		gmailDraftClientFactory: func(context.Context, *store.Source) (gmail.DraftAPI, error) {
			return client, nil
		},
	}
	return gmailDraftTestFixture{
		store: st, source: source, conversationID: rows.conversationID,
		parentID: rows.parentID, client: client, adapter: adapter,
	}
}

func gmailDraftTestRaw(body, messageID string) []byte {
	return []byte(fmt.Sprintf(
		"From: owner@example.test\r\nTo: sender@example.test\r\nSubject: Re: Question\r\nMessage-ID: <%s>\r\n\r\n%s\r\n",
		messageID, body,
	))
}

func gmailDraftTestRawWithAttachment(messageID string) []byte {
	return testemail.NewMessage().
		From("owner@example.test").
		To("sender@example.test").
		Subject("Re: Question").
		Header("Message-ID", "<"+messageID+">").
		Body("external with attachment").
		WithAttachment("notes.txt", "text/plain", []byte("attachment bytes")).
		CRLF().
		Bytes()
}

func (f gmailDraftTestFixture) create(t *testing.T, body string, asJSON bool) ([]api.CLIRunEvent, error) {
	t.Helper()
	return f.createContext(t.Context(), t, body, asJSON)
}

func (f gmailDraftTestFixture) createContext(ctx context.Context, t *testing.T, body string, asJSON bool) ([]api.CLIRunEvent, error) {
	t.Helper()
	req := apiprotocol.DraftRequest{Operation: api.DraftReply, MessageID: f.parentID, From: &f.source.Identifier, Body: &body, JSON: asJSON}
	var events []api.CLIRunEvent
	err := f.adapter.RunDraft(ctx, req, nil, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	return events, err
}

func (f gmailDraftTestFixture) seedDraft(t *testing.T) store.GmailDraft {
	t.Helper()
	raw := gmailDraftTestRaw("original", "gmail-original@example.test")
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	receipt := store.GmailDraftReceipt{
		SourceID: f.source.ID, GmailDraftID: "gmail-draft-managed",
		GmailMessageID: "gmail-message-original", ThreadID: "gmail-thread-1",
	}
	record := gmailDraftRecord(receipt, parsed, raw, sql.NullInt64{Int64: f.parentID, Valid: true}, nil)
	draft, err := f.store.PersistGmailDraftContext(t.Context(), receipt, record.participants(), record.build)
	require.NoError(t, err)
	f.client.getDraft = &gmail.Draft{
		ID:      receipt.GmailDraftID,
		Message: gmail.RawMessage{ID: receipt.GmailMessageID, ThreadID: receipt.ThreadID, Raw: raw},
	}
	return draft
}

func (f gmailDraftTestFixture) lifecycle(t *testing.T, operation string, draft store.GmailDraft, body string) ([]api.CLIRunEvent, error) {
	t.Helper()
	return f.lifecycleContext(t.Context(), operation, draft, body)
}

func TestGmailDraftInferredSenderRequiresSendAs(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	f := newGmailDraftTestFixture(t)
	requirements.NoError(f.store.AddAccountIdentity(f.source.ID, "shop@example.test", "manual"))
	setDraftParentRecipient(t, f.store, f.parentID, "to")
	err := f.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{"draft-reply", strconv.FormatInt(f.parentID, 10), "--body", "reply"}), nil, func(api.CLIRunEvent) error { return nil })
	requirements.Error(err)
	assertions.Zero(f.client.createCalls)
	assertions.Equal(1, f.client.listCalls)
}

func TestGmailDraftCreateAndSendAsUseLocalBehavior(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)

	fixture.client.sendAs[0].DisplayName = "Ann Lee"
	events, err := fixture.create(t, "created body", true)
	require.NoError(err)
	require.Len(events, 1)
	var created gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &created))
	assert.Equal(gmailDraftStatusCreated, created.Status)
	assert.Equal("gmail-draft-created", created.GmailDraftID)
	assert.Equal(int64(1), created.Revision)
	assert.Equal(1, fixture.client.createCalls)
	draft, err := fixture.store.GetGmailDraftContext(t.Context(), created.DraftID)
	require.NoError(err)
	assert.Equal(created.GmailMessageID, draft.CurrentReceipt.GmailMessageID)

	raw, err := fixture.store.GetMessageRawContext(t.Context(), draft.CurrentMessageID)
	require.NoError(err)
	assert.Contains(string(raw), `From: "Ann Lee" <owner@example.test>`)
	var labelCount int
	require.NoError(fixture.store.DB().QueryRowContext(t.Context(), fixture.store.Rebind(`
		SELECT COUNT(*) FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = ? AND l.source_label_id = 'DRAFT'
	`), draft.CurrentMessageID).Scan(&labelCount))
	assert.Equal(1, labelCount)

	var sendAsEvents []api.CLIRunEvent
	err = fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{api.DraftSendAs, fixture.source.Identifier, "--json"}), nil, func(event api.CLIRunEvent) error {
		sendAsEvents = append(sendAsEvents, event)
		return nil
	})
	require.NoError(err)
	require.Len(sendAsEvents, 1)
	var sendAs gmailSendAsOutput
	require.NoError(json.Unmarshal([]byte(sendAsEvents[0].Data), &sendAs))
	require.Len(sendAs.Entries, 2)
	assert.True(sendAs.Entries[0].ConfirmedIdentity)
}

func TestGmailDraftReplyOmitsArchiveOnlyProviderThread(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	history, err := fixture.store.GetOrCreateSource("gmail", "history@example.test")
	require.NoError(err)
	conversationID, err := fixture.store.EnsureConversationWithType(
		history.ID, "gmail-history-thread", "email_thread", "Historical question",
	)
	require.NoError(err)
	senderID, err := fixture.store.EnsureParticipant("sender@example.test", "Sender", "example.test")
	require.NoError(err)
	ownerID, err := fixture.store.EnsureParticipant(fixture.source.Identifier, "", "example.test")
	require.NoError(err)
	raw := []byte("From: Sender <sender@example.test>\r\n" +
		"To: " + fixture.source.Identifier + "\r\n" +
		"Subject: Historical question\r\n" +
		"Message-ID: <historical-parent@example.test>\r\n\r\n" +
		"Historical body\r\n")
	parentID, err := fixture.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: history.ID, ConversationID: conversationID,
			SourceMessageID: "gmail-history-parent", MessageType: store.MessageTypeEmail,
			RFC822MessageID: sql.NullString{String: "historical-parent@example.test", Valid: true},
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
			Subject:         sql.NullString{String: "Historical question", Valid: true},
		},
		BodyText: sql.NullString{String: "Historical body", Valid: true},
		RawMIME:  raw,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{senderID}, EmailAddresses: []string{"sender@example.test"}},
			{Type: "to", ParticipantIDs: []int64{ownerID}, EmailAddresses: []string{fixture.source.Identifier}},
		},
	})
	require.NoError(err)
	_, err = fixture.store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: history.ID, IntoSourceID: fixture.source.ID,
	})
	require.NoError(err)
	parent, err := fixture.store.GetMessageContext(t.Context(), parentID)
	require.NoError(err)
	assert.True(strings.HasPrefix(parent.SourceMessageID, "msgvault-archive:"))
	assert.True(strings.HasPrefix(parent.SourceConversationID, "msgvault-archive:"))

	fixture.parentID = parentID
	fixture.client.createDraft = &gmail.Draft{
		ID:      "gmail-draft-created",
		Message: gmail.RawMessage{ID: "gmail-message-created", ThreadID: "gmail-created-thread"},
	}
	events, err := fixture.create(t, "reply body", true)
	require.NoError(err)
	require.Len(events, 1)
	assert.Empty(fixture.client.createThreadID)
	var created gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &created))
	assert.Equal("gmail-created-thread", created.ThreadID)
}

func TestGmailDraftReplyAllInfersSenderAndIndexesCc(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	raw, err := fixture.store.GetMessageRaw(fixture.parentID)
	requirements.NoError(err)
	raw = []byte("Cc: copy@example.test\r\n" + string(raw))
	requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, raw))
	var events []api.CLIRunEvent
	err = fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{"draft-reply", strconv.FormatInt(fixture.parentID, 10), "--all", "--body", "reply", "--json"}), nil, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	requirements.NoError(err)
	requirements.Len(events, 1)
	var created gmailDraftReplyOutput
	requirements.NoError(json.Unmarshal([]byte(events[0].Data), &created))
	message, err := fixture.store.GetMessageContext(t.Context(), created.MessageID)
	requirements.NoError(err)
	assertions.Equal("owner@example.test", message.From)
	assertions.Equal([]string{"Sender <sender@example.test>"}, message.To)
	assertions.Equal([]string{"copy@example.test"}, message.Cc)
	assertions.Equal("gmail-thread-1", created.ThreadID)

	// A shared token avoids backend differences in email punctuation handling.
	matches, total, err := fixture.store.SearchMessages("copy", 0, 10)
	requirements.NoError(err)
	requirements.Equal(int64(1), total)
	requirements.Len(matches, 1)
	assertions.Equal(created.MessageID, matches[0].ID)
}

func TestGmailDraftRejectsCrossSourceReply(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	other, err := fixture.store.GetOrCreateSource("gmail", "other@example.test")
	requirements.NoError(err)
	requirements.NoError(fixture.store.AddAccountIdentity(other.ID, other.Identifier, "manual"))
	fixture.adapter.gmailDraftPolicy = append(fixture.adapter.gmailDraftPolicy,
		config.GmailDraftSource{SourceID: other.ID, Enabled: true})
	err = fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{"draft-reply", strconv.FormatInt(fixture.parentID, 10), "--source-id", strconv.FormatInt(other.ID, 10), "--body", "reply"}), nil, nil)
	requirements.ErrorContains(err, "draft_disabled")
	assertions.Zero(fixture.client.createCalls)
}

func TestGmailDraftSendAsFailureIsReportedLocally(t *testing.T) {
	fixture := newGmailDraftTestFixture(t)
	fixture.client.sendAsErr = errors.New("send-as unavailable")
	err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{api.DraftSendAs, fixture.source.Identifier}), nil, nil)
	require.Error(t, err)
	assert.Equal(t, "provider_refused", err.Error())
}

func TestGmailDraftLifecyclePublishesEditAndDelete(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.updateDraft = &gmail.Draft{
		ID:      "gmail-draft-managed",
		Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
	}
	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "edited")
	require.NoError(err)
	require.Len(events, 1)
	assert.Contains(events[0].Data, `"status":"edited"`)
	updated, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Equal(int64(2), updated.Revision)
	assert.Equal("gmail-message-edited", updated.CurrentReceipt.GmailMessageID)

	fixture.client.getDraft = &gmail.Draft{
		ID:      "gmail-draft-managed",
		Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
	}
	events, err = fixture.lifecycle(t, api.DraftDelete, updated, "")
	require.NoError(err)
	require.Len(events, 1)
	assert.Contains(events[0].Data, `"status":"deleted"`)
	deleted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.NotNil(deleted.DiscardedAt)
}

func TestGmailDraftRecoverIsNotSupported(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)

	events, err := fixture.lifecycle(t, api.DraftRecover, draft, "")
	require.Error(err)
	assert.Equal("not_supported", err.Error())
	assert.Empty(events)
	assert.Zero(fixture.client.getCalls + fixture.client.updateCalls + fixture.client.deleteCalls)
	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Equal(draft.Revision, latest.Revision)
	assert.Nil(latest.DiscardedAt)
}

func delegatedGmailDraftGrant(f gmailDraftTestFixture, permissions []agentgrant.Permission, sourceType, identifier string, senderKeys ...[]string) *agentgrant.Grant {
	source := agentgrant.SourceRef{ID: f.source.ID, Type: sourceType, Identifier: identifier, SenderKeys: []string{"owner@example.test"}}
	if len(senderKeys) > 0 {
		source.SenderKeys = senderKeys[0]
	}
	return &agentgrant.Grant{
		ID:          "gmail-grant",
		Permissions: permissions,
		Sources:     []agentgrant.SourceRef{source},
	}
}

func TestGmailDraftLifecycleDelegatedGrantManagesDraft(t *testing.T) {
	for _, tc := range []struct {
		name       string
		operation  string
		permission agentgrant.Permission
		body       string
	}{
		{name: "get with create", operation: api.DraftGet, permission: agentgrant.PermissionDraftCreate},
		{name: "get with edit", operation: api.DraftGet, permission: agentgrant.PermissionDraftEdit},
		{name: "get with delete", operation: api.DraftGet, permission: agentgrant.PermissionDraftDelete},
		{name: "edit with edit", operation: api.DraftEdit, permission: agentgrant.PermissionDraftEdit, body: "edited"},
		{name: "delete with delete", operation: api.DraftDelete, permission: agentgrant.PermissionDraftDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := newGmailDraftTestFixture(t)
			draft := fixture.seedDraft(t)
			if tc.operation == api.DraftEdit {
				fixture.client.updateDraft = &gmail.Draft{
					ID:      "gmail-draft-managed",
					Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
				}
			}
			args := []string{tc.operation, draft.DraftID}
			if tc.operation != api.DraftGet {
				args = append(args, "--revision", strconv.FormatInt(draft.Revision, 10))
			}
			if tc.body != "" {
				args = append(args, "--body", tc.body)
			}
			args = append(args, "--json")
			grant := delegatedGmailDraftGrant(fixture, []agentgrant.Permission{tc.permission}, fixture.source.SourceType, fixture.source.Identifier)
			var events []api.CLIRunEvent
			err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
				events = append(events, event)
				return nil
			})
			require.NoError(err)
			require.Len(events, 1)
			var output gmailDraftLifecycleOutput
			require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
			if tc.permission == agentgrant.PermissionDraftDelete {
				assert.Empty(output.Content)
				assert.Empty(output.RawMIME)
				assert.Empty(output.CandidateContent)
			} else {
				assert.NotEmpty(output.Content)
				assert.NotEmpty(output.RawMIME)
			}
			switch tc.operation {
			case api.DraftGet:
				assert.Equal("gmail", output.Provider)
				assert.Zero(fixture.client.getCalls + fixture.client.updateCalls + fixture.client.deleteCalls)
			case api.DraftEdit:
				assert.Equal("edited", output.Status)
				assert.Equal(int64(2), output.Revision)
				assert.Equal(1, fixture.client.getCalls)
				assert.Equal(1, fixture.client.updateCalls)
			case api.DraftDelete:
				assert.Equal("deleted", output.Status)
				assert.Equal("discarded", output.Lifecycle)
				assert.Equal(1, fixture.client.deleteCalls)
			}
		})
	}
}

func TestGmailDraftLifecycleDelegatedSenderScopeFailsClosed(t *testing.T) {
	// Every request is refused, so the cases share one draft.
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	original, err := fixture.store.GetMessageRaw(draft.CurrentMessageID)
	require.NoError(t, err)
	factoryCalls := 0
	factory := fixture.adapter.gmailDraftClientFactory
	fixture.adapter.gmailDraftClientFactory = func(ctx context.Context, source *store.Source) (gmail.DraftAPI, error) {
		factoryCalls++
		return factory(ctx, source)
	}
	for _, access := range []struct {
		operation  string
		permission agentgrant.Permission
	}{
		{api.DraftGet, agentgrant.PermissionDraftCreate},
		{api.DraftGet, agentgrant.PermissionDraftEdit},
		{api.DraftGet, agentgrant.PermissionDraftDelete},
		{api.DraftEdit, agentgrant.PermissionDraftEdit},
		{api.DraftDelete, agentgrant.PermissionDraftDelete},
	} {
		for _, tc := range []struct {
			name       string
			senderKeys []string
			raw        []byte
		}{
			{name: "different From on same source", senderKeys: []string{"owner@example.test"}, raw: []byte("From: other@example.test\r\nTo: sender@example.test\r\nSubject: Re: Question\r\n\r\noriginal\r\n")},
			{name: "empty sender keys", senderKeys: []string{}},
			{name: "absent From", senderKeys: []string{"owner@example.test"}, raw: []byte("To: sender@example.test\r\nSubject: Re: Question\r\n\r\noriginal\r\n")},
			{name: "malformed From", senderKeys: []string{"owner@example.test"}, raw: []byte("From: not-an-address\r\nTo: sender@example.test\r\nSubject: Re: Question\r\n\r\noriginal\r\n")},
		} {
			t.Run(access.operation+"/"+string(access.permission)+"/"+tc.name, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				raw := tc.raw
				if raw == nil {
					raw = original
				}
				require.NoError(fixture.store.UpsertMessageRaw(draft.CurrentMessageID, raw))
				grant := delegatedGmailDraftGrant(fixture, []agentgrant.Permission{access.permission}, fixture.source.SourceType, fixture.source.Identifier, tc.senderKeys)
				args := []string{access.operation, draft.DraftID, "--json"}
				if access.operation != api.DraftGet {
					args = append(args, "--revision", "99")
				}
				if access.operation == api.DraftEdit {
					args = append(args, "--body", "edited")
				}
				var events []api.CLIRunEvent
				err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
					events = append(events, event)
					return nil
				})
				require.Error(err)
				assert.Equal("not_permitted", err.Error())
				if tc.name == "absent From" {
					assert.Contains(errors.Unwrap(err).Error(), "exactly one From address")
				}
				assert.Empty(events)
				assert.Zero(factoryCalls)
				assert.Zero(fixture.client.getCalls + fixture.client.updateCalls + fixture.client.deleteCalls)
			})
		}
	}
}

func TestGmailDraftLifecycleDelegatedDenialPrecedesProviderWork(t *testing.T) {
	// Every request is refused, so the cases share one draft.
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	factoryCalls := 0
	factory := fixture.adapter.gmailDraftClientFactory
	fixture.adapter.gmailDraftClientFactory = func(ctx context.Context, source *store.Source) (gmail.DraftAPI, error) {
		factoryCalls++
		return factory(ctx, source)
	}
	policy := fixture.adapter.gmailDraftPolicy
	for _, tc := range []struct {
		name          string
		operation     string
		permissions   []agentgrant.Permission
		sourceType    string
		identifier    string
		draftID       string
		wrongRevision bool
		emptyPolicy   bool
	}{
		{name: "edit with create", operation: api.DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}},
		{name: "delete with edit", operation: api.DraftDelete, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}},
		{name: "get with wrong identifier", operation: api.DraftGet, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, identifier: "other@example.test"},
		{name: "edit with wrong source type", operation: api.DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit}, sourceType: "imap"},
		{name: "edit with wrong permission and revision", operation: api.DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, wrongRevision: true},
		{name: "edit with wrong permission and policy", operation: api.DraftEdit, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, emptyPolicy: true},
		{name: "unknown draft ID", operation: api.DraftGet, permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, draftID: "draft-unknown"},
		{name: "Gmail recovery", operation: api.DraftRecover, permissions: []agentgrant.Permission{agentgrant.PermissionDraftEdit, agentgrant.PermissionDraftDelete}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture.adapter.gmailDraftPolicy = policy
			if tc.emptyPolicy {
				fixture.adapter.gmailDraftPolicy = nil
			}
			identifier := fixture.source.Identifier
			if tc.identifier != "" {
				identifier = tc.identifier
			}
			sourceType := fixture.source.SourceType
			if tc.sourceType != "" {
				sourceType = tc.sourceType
			}
			grant := delegatedGmailDraftGrant(fixture, tc.permissions, sourceType, identifier)
			draftID := draft.DraftID
			if tc.draftID != "" {
				draftID = tc.draftID
			}
			args := []string{tc.operation, draftID}
			if tc.operation != api.DraftGet {
				revision := draft.Revision
				if tc.wrongRevision {
					revision++
				}
				args = append(args, "--revision", strconv.FormatInt(revision, 10))
			}
			if tc.operation == api.DraftEdit {
				args = append(args, "--body", "delegated")
			}
			var events []api.CLIRunEvent
			err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
				events = append(events, event)
				return nil
			})
			require.Error(err)
			assert.Equal("not_permitted", err.Error())
			assert.Empty(events)
			assert.Equal(0, factoryCalls)
			assert.Zero(fixture.client.getCalls + fixture.client.updateCalls + fixture.client.deleteCalls)
			latest, loadErr := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(loadErr)
			assert.Equal(draft.Revision, latest.Revision)
			assert.Nil(latest.DiscardedAt)
		})
	}
}

func TestGmailDraftDelegatedUncertainEditStaysPending(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.updateErr = &gmail.DraftWriteError{
		State: gmail.DraftStateRemoteUnknown, Code: "remote_unknown", Err: errors.New("response lost"),
	}
	grant := delegatedGmailDraftGrant(fixture, []agentgrant.Permission{agentgrant.PermissionDraftEdit}, fixture.source.SourceType, fixture.source.Identifier)
	args := []string{api.DraftEdit, draft.DraftID, "--revision", strconv.FormatInt(draft.Revision, 10), "--body", "candidate", "--json"}
	var events []api.CLIRunEvent
	err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	require.Error(err)
	assert.Equal("remote_unknown", err.Error())
	require.Len(events, 1)
	assert.Equal(cliStreamStderr, events[0].Type)
	var pendingOutput gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &pendingOutput))
	assert.Equal("edit", pendingOutput.PendingOperation)
	assert.Contains(pendingOutput.CandidateContent, "candidate")

	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(latest.Pending)
	assert.Equal("edit", latest.Pending.Operation)
	updateCalls := fixture.client.updateCalls
	getArgs := []string{api.DraftGet, draft.DraftID, "--json"}
	events = nil
	err = fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, getArgs), grant, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	require.NoError(err)
	require.Len(events, 1)
	var getOutput gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &getOutput))
	assert.Equal("edit", getOutput.PendingOperation)
	assert.Contains(getOutput.CandidateContent, "candidate")
	assert.Equal(updateCalls, fixture.client.updateCalls)

	grant.Permissions = []agentgrant.Permission{agentgrant.PermissionDraftDelete}
	for _, asJSON := range []bool{false, true} {
		args := []string{api.DraftGet, draft.DraftID}
		if asJSON {
			args = append(args, "--json")
		}
		events = nil
		err = fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		})
		require.NoError(err)
		require.Len(events, 1)
		assert.NotContains(events[0].Data, `"content"`)
		assert.NotContains(events[0].Data, "content:\noriginal")
		assert.NotContains(events[0].Data, "candidate")
		assert.NotContains(events[0].Data, `"raw_mime"`)
		assert.Contains(events[0].Data, "remote_unknown")
	}
}

func TestGmailDraftLifecycleDelegatedStaleRevisionStopsBeforeProvider(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	factoryCalls := 0
	factory := fixture.adapter.gmailDraftClientFactory
	fixture.adapter.gmailDraftClientFactory = func(ctx context.Context, source *store.Source) (gmail.DraftAPI, error) {
		factoryCalls++
		return factory(ctx, source)
	}
	grant := delegatedGmailDraftGrant(fixture, []agentgrant.Permission{agentgrant.PermissionDraftEdit}, fixture.source.SourceType, fixture.source.Identifier)
	args := []string{api.DraftEdit, draft.DraftID, "--revision", "2", "--body", "stale"}
	var events []api.CLIRunEvent
	err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	require.Error(err)
	assert.Equal("revision_mismatch", err.Error())
	assert.Empty(events)
	assert.Zero(factoryCalls)
	assert.Zero(fixture.client.getCalls + fixture.client.updateCalls + fixture.client.deleteCalls)
	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Equal(draft.Revision, latest.Revision)
	assert.Nil(latest.DiscardedAt)
}

func TestGmailDraftDeleteFinishFailureIsRetryableWithoutProviderMutation(t *testing.T) {
	for _, test := range []struct {
		name       string
		absent     bool
		blockedBy  string
		wantStatus string
		wantCode   string
	}{
		{name: "provider confirms delete", wantStatus: "deleted", wantCode: "deleted"},
		{name: "inspection confirms absence", absent: true, wantStatus: "already_absent", wantCode: "already_absent"},
		{name: "disabled grant keeps confirmed delete pending", blockedBy: "grant", wantStatus: "deleted", wantCode: "deleted"},
		{name: "changed source keeps confirmed delete pending", blockedBy: "source", wantStatus: "deleted", wantCode: "deleted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := newSQLiteGmailDraftTestFixture(t)
			draft := fixture.seedDraft(t)
			if test.absent {
				fixture.client.getErr = &gmail.NotFoundError{Path: "/drafts/gmail-draft-managed"}
			}
			_, err := fixture.store.DB().ExecContext(t.Context(), `
				CREATE TRIGGER fail_gmail_draft_finish
				BEFORE UPDATE OF discarded_at ON gmail_drafts
				WHEN NEW.discarded_at IS NOT NULL
				BEGIN
					SELECT RAISE(FAIL, 'injected Gmail draft finish failure');
				END
			`)
			require.NoError(err)

			events, err := fixture.lifecycle(t, api.DraftDelete, draft, "")
			require.Error(err)
			assert.Equal("cleanup_local_failed", err.Error())
			require.Len(events, 1)
			var pendingOutput gmailDraftLifecycleOutput
			require.NoError(json.Unmarshal([]byte(events[0].Data), &pendingOutput))
			assert.Equal("pending", pendingOutput.Status)
			assert.Equal(test.wantCode, pendingOutput.PendingCode)
			assert.Equal(draft.CurrentReceipt.GmailMessageID, pendingOutput.Receipt.GmailMessageID)
			require.NotNil(pendingOutput.ProviderObservation)
			assert.Equal(test.wantCode, pendingOutput.ProviderObservation.Code)

			pending, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(err)
			require.NotNil(pending.Pending)
			assert.Equal(test.wantCode, pending.Pending.Code)
			getCalls := fixture.client.getCalls
			deleteCalls := fixture.client.deleteCalls

			_, err = fixture.store.DB().ExecContext(t.Context(), "DROP TRIGGER fail_gmail_draft_finish")
			require.NoError(err)
			if test.blockedBy != "" {
				switch test.blockedBy {
				case "grant":
					fixture.adapter.gmailDraftPolicy = []config.GmailDraftSource{{SourceID: fixture.source.ID, Enabled: false}}
				case "source":
					_, err = fixture.store.DB().ExecContext(t.Context(), "UPDATE sources SET source_type = ? WHERE id = ?", "imap", fixture.source.ID)
					require.NoError(err)
				}

				events, err = fixture.lifecycle(t, api.DraftDelete, draft, "")
				require.Error(err)
				assert.Equal("draft_disabled", err.Error())
				assert.Empty(events)
				assert.Equal(getCalls, fixture.client.getCalls)
				assert.Equal(deleteCalls, fixture.client.deleteCalls)

				blocked, readErr := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
				require.NoError(readErr)
				require.NotNil(blocked.Pending)
				assert.Equal(test.wantCode, blocked.Pending.Code)
				assert.Nil(blocked.DiscardedAt)

				if test.blockedBy == "grant" {
					fixture.adapter.gmailDraftPolicy = []config.GmailDraftSource{{SourceID: fixture.source.ID, Enabled: true}}
				} else {
					_, err = fixture.store.DB().ExecContext(t.Context(), "UPDATE sources SET source_type = ? WHERE id = ?", sourceTypeGmail, fixture.source.ID)
					require.NoError(err)
				}
			}
			events, err = fixture.lifecycle(t, api.DraftDelete, draft, "")
			require.NoError(err)
			require.Len(events, 1)
			var finishedOutput gmailDraftLifecycleOutput
			require.NoError(json.Unmarshal([]byte(events[0].Data), &finishedOutput))
			assert.Equal(test.wantStatus, finishedOutput.Status)
			assert.Equal(getCalls, fixture.client.getCalls)
			assert.Equal(deleteCalls, fixture.client.deleteCalls)

			finished, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(err)
			assert.NotNil(finished.DiscardedAt)
			assert.Nil(finished.Pending)
		})
	}
}

func TestGmailDraftUncertainOutcomeRecordFailureReturnsLocalPersistenceCode(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newSQLiteGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	_, err := fixture.store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_gmail_draft_uncertain_outcome
		BEFORE UPDATE OF pending_code ON gmail_drafts
		WHEN NEW.pending_code = 'remote_unknown'
		BEGIN
			SELECT RAISE(FAIL, 'injected Gmail uncertain outcome failure');
		END
	`)
	require.NoError(err)
	fixture.client.updateErr = &gmail.DraftWriteError{
		State: gmail.DraftStateRemoteUnknown, Code: "remote_unknown", Err: errors.New("response lost"),
	}

	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("local_persistence_failed", err.Error())
	require.Len(events, 1)
	var output gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal("pending", output.Status)
	assert.Equal(store.GmailDraftOperationEdit, output.PendingOperation)
	assert.Equal("remote_unknown", output.PendingCode)
	assert.Equal(draft.CurrentReceipt.GmailMessageID, output.Receipt.GmailMessageID)
	assert.Contains(output.CandidateContent, "candidate")

	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(latest.Pending)
	assert.Empty(latest.Pending.Code)
	assert.Equal(1, fixture.client.updateCalls)
}

func TestGmailDraftDeleteOutcomeRecordFailureIsRetryableAfterReinspection(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newSQLiteGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	_, err := fixture.store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_gmail_draft_delete_outcome
		BEFORE UPDATE OF pending_code ON gmail_drafts
		WHEN NEW.pending_code = 'deleted'
		BEGIN
			SELECT RAISE(FAIL, 'injected Gmail delete outcome failure');
		END
	`)
	require.NoError(err)

	events, err := fixture.lifecycle(t, api.DraftDelete, draft, "")
	require.Error(err)
	assert.Equal("local_persistence_failed", err.Error())
	require.Len(events, 1)
	pending, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(pending.Pending)
	assert.Empty(pending.Pending.Code)
	deleteCalls := fixture.client.deleteCalls

	_, err = fixture.store.DB().ExecContext(t.Context(), "DROP TRIGGER fail_gmail_draft_delete_outcome")
	require.NoError(err)
	fixture.client.getErr = &gmail.NotFoundError{Path: "/drafts/gmail-draft-managed"}
	events, err = fixture.lifecycle(t, api.DraftDelete, draft, "")
	require.NoError(err)
	require.Len(events, 1)
	assert.Equal(deleteCalls, fixture.client.deleteCalls)

	finished, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.NotNil(finished.DiscardedAt)
	assert.Nil(finished.Pending)
}

func TestGmailDraftExternalAdoptionKeepsListID(t *testing.T) {
	require := require.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.getDraft = &gmail.Draft{
		ID: "gmail-draft-managed",
		Message: gmail.RawMessage{
			ID: "gmail-message-external-list", ThreadID: "gmail-thread-1",
			Raw: append([]byte("List-Id: Example List <list.example.test>\r\n"),
				gmailDraftTestRaw("external", "gmail-external-list@example.test")...),
		},
	}

	_, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.EqualError(err, "changed_externally")

	adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	var listID sql.NullString
	require.NoError(fixture.store.DB().QueryRowContext(t.Context(),
		fixture.store.Rebind(`SELECT list_id FROM messages WHERE id = ?`), adopted.CurrentMessageID).Scan(&listID))
	assert.Equal(t, "<list.example.test>", listID.String)
}

func TestGmailDraftExternalAdoptionReturnsFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.getDraft = &gmail.Draft{
		ID: "gmail-draft-managed",
		Message: gmail.RawMessage{
			ID: "gmail-message-external", ThreadID: "gmail-thread-1",
			Raw: gmailDraftTestRaw("external", "gmail-external@example.test"),
		},
	}
	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("changed_externally", err.Error())
	require.Len(events, 1)
	assert.Equal(cliStreamStderr, events[0].Type)
	var output gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal("changed_externally", output.Status)
	require.NotNil(output.ProviderObservation)
	assert.Equal("gmail-message-external", output.ProviderObservation.GmailMessageID)
	assert.Equal(0, fixture.client.updateCalls)
	adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Equal(int64(2), adopted.Revision)
	assert.Equal("gmail-message-external", adopted.CurrentReceipt.GmailMessageID)
}

func TestGmailDraftExternalAdoptionAfterUnbuildableArchive(t *testing.T) {
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.getDraft.Message.ID = "gmail-message-multipart"
	fixture.client.getDraft.Message.Raw = gmailDraftTestRawWithAttachment("multipart@example.test")
	_, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.EqualError(t, err, "changed_externally")
	adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)

	fixture.client.getDraft.Message.ID = "gmail-message-plain"
	fixture.client.getDraft.Message.Raw = gmailDraftTestRaw("plain text", "plain@example.test")
	events, err := fixture.lifecycle(t, api.DraftEdit, adopted, "candidate")
	require.EqualError(t, err, "changed_externally")
	require.Len(t, events, 1)
	var output gmailDraftLifecycleOutput
	require.NoError(t, json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal(t, "changed_externally", output.Status)
	require.NotNil(t, output.ProviderObservation)
	assert.Equal(t, "gmail-message-plain", output.ProviderObservation.GmailMessageID)
	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), latest.Revision)
	assert.Equal(t, "gmail-message-plain", latest.CurrentReceipt.GmailMessageID)
	assert.Zero(t, fixture.client.updateCalls)
}

func TestGmailDraftDelegatedExternalAdoptionChecksSender(t *testing.T) {
	for _, operation := range []string{api.DraftEdit, api.DraftDelete} {
		for _, sender := range []string{"owner@example.test", "other@example.test"} {
			t.Run(operation+"/"+sender, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				fixture := newGmailDraftTestFixture(t)
				draft := fixture.seedDraft(t)
				fixture.client.getDraft.Message.ID = "gmail-message-external"
				fixture.client.getDraft.Message.Raw = []byte(strings.Replace(string(gmailDraftTestRaw("external body", "external@example.test")), "From: owner@example.test", "From: "+sender, 1))
				permissions := []agentgrant.Permission{agentgrant.PermissionDraftEdit}
				args := []string{operation, draft.DraftID, "--revision", "1", "--json"}
				if operation == api.DraftEdit {
					args = append(args, "--body", "candidate")
				} else {
					permissions = []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionDraftDelete}
				}
				grant := delegatedGmailDraftGrant(fixture, permissions, fixture.source.SourceType, fixture.source.Identifier)
				var events []api.CLIRunEvent
				err := fixture.adapter.RunDraft(t.Context(), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
					events = append(events, event)
					return nil
				})
				require.Error(err)
				if sender == "other@example.test" {
					assert.Equal("not_permitted", err.Error())
					assert.Empty(events)
				} else {
					assert.Equal("changed_externally", err.Error())
					require.Len(events, 1)
					assert.Contains(events[0].Data, "external body")
				}
				assert.Zero(fixture.client.updateCalls + fixture.client.deleteCalls)
				adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
				require.NoError(err)
				assert.Equal(int64(2), adopted.Revision)
			})
		}
	}
}

func TestGmailDraftExternalAdoptionPersistsAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	fixture.client.getDraft = &gmail.Draft{
		ID: "gmail-draft-managed",
		Message: gmail.RawMessage{
			ID: "gmail-message-external-attachment", ThreadID: "gmail-thread-1",
			Raw: gmailDraftTestRawWithAttachment("gmail-external-attachment@example.test"),
		},
	}

	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("changed_externally", err.Error())
	require.Len(events, 1)

	adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	message, err := fixture.store.GetMessageContext(t.Context(), adopted.CurrentMessageID)
	require.NoError(err)
	require.Len(message.Attachments, 1)
	assert.True(message.HasAttachments)
	assert.Equal("notes.txt", message.Attachments[0].Filename)
	assert.Equal("text/plain", message.Attachments[0].MimeType)
	assert.Equal(int64(len("attachment bytes")), message.Attachments[0].Size)
	assert.NotEmpty(message.Attachments[0].ContentHash)

	_, err = fixture.lifecycle(t, api.DraftEdit, adopted, "candidate")
	require.Error(err)
	assert.Equal("invalid_draft", err.Error())
	assert.Equal(0, fixture.client.updateCalls)
}

func TestGmailDraftExternalAdoptionUsesHTMLWhenPlainTextBlank(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	raw := "From: owner@example.test\r\n" +
		"To: sender@example.test\r\n" +
		"Subject: Re: Question\r\n" +
		"Message-ID: <gmail-external-blank@example.test>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=\"b1\"\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n \r\n\r\n" +
		"--b1\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>html reply zebrafish</p>\r\n" +
		"--b1--\r\n"
	fixture.client.getDraft = &gmail.Draft{
		ID: "gmail-draft-managed",
		Message: gmail.RawMessage{
			ID: "gmail-message-external-blank", ThreadID: "gmail-thread-1",
			Raw: []byte(raw),
		},
	}

	_, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("changed_externally", err.Error())

	adopted, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	message, err := fixture.store.GetMessageContext(t.Context(), adopted.CurrentMessageID)
	require.NoError(err)
	assert.Contains(message.BodyText, "html reply zebrafish")
	assert.Contains(message.Snippet, "html reply zebrafish")
	assert.Contains(message.BodyHTML, "html reply zebrafish")
}

func TestGmailDraftCancellationClearsClaim(t *testing.T) {
	for _, operation := range []string{api.DraftEdit, api.DraftDelete} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := newGmailDraftTestFixture(t)
			draft := fixture.seedDraft(t)
			ctx, cancel := context.WithCancel(t.Context())
			fixture.client.updateDraft = &gmail.Draft{
				ID:      "gmail-draft-managed",
				Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
			}
			fixture.client.updateErr = &gmail.DraftWriteError{
				State: gmail.DraftStateCancelled, Code: "cancelled", Err: context.Canceled,
			}
			if operation == api.DraftDelete {
				fixture.client.updateErr = nil
				fixture.client.deleteErr = &gmail.DraftWriteError{
					State: gmail.DraftStateCancelled, Code: "cancelled", Err: context.Canceled,
				}
			}
			fixture.client.updateHook = cancel
			if operation == api.DraftDelete {
				fixture.client.updateHook = nil
				fixture.client.deleteErr = &gmail.DraftWriteError{
					State: gmail.DraftStateCancelled, Code: "cancelled", Err: context.Canceled,
				}
			}
			fixture.client.getDraft = &gmail.Draft{
				ID:      "gmail-draft-managed",
				Message: gmail.RawMessage{ID: "gmail-message-original", ThreadID: "gmail-thread-1"},
			}
			if operation == api.DraftDelete {
				fixture.client.deleteErr = &gmail.DraftWriteError{
					State: gmail.DraftStateCancelled, Code: "cancelled", Err: context.Canceled,
				}
				fixture.client.deleteHook = cancel
			}
			events, err := fixture.lifecycleContext(ctx, operation, draft, "candidate")
			require.Error(err)
			assert.Equal("cancelled", err.Error())
			assert.Len(events, 1)
			latest, loadErr := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(loadErr)
			assert.Nil(latest.Pending)
		})
	}
}

func TestGmailDraftAcceptedResponseSurvivesCancellation(t *testing.T) {
	for _, operation := range []string{api.DraftEdit, api.DraftDelete} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)
			fixture := newGmailDraftTestFixture(t)
			draft := fixture.seedDraft(t)
			ctx, cancel := context.WithCancel(t.Context())
			if operation == api.DraftEdit {
				fixture.client.updateDraft = &gmail.Draft{
					ID:      "gmail-draft-managed",
					Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
				}
				fixture.client.updateHook = cancel
			} else {
				fixture.client.deleteHook = cancel
			}
			events, err := fixture.lifecycleContext(ctx, operation, draft, "edited")
			require.NoError(err)
			require.Len(events, 1)
			latest, loadErr := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(loadErr)
			if operation == api.DraftEdit {
				require.Equal(int64(2), latest.Revision)
				require.Equal("gmail-message-edited", latest.CurrentReceipt.GmailMessageID)
			} else {
				require.NotNil(latest.DiscardedAt)
			}
			require.Nil(latest.Pending)
		})
	}
}

func TestGmailDraftLifecycleRefreshRunsAfterOutput(t *testing.T) {
	for _, operation := range []string{
		api.DraftEdit,
		api.DraftDelete,
		api.DraftEdit + " external adoption",
	} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			fixture := newGmailDraftTestFixture(t)
			draft := fixture.seedDraft(t)
			switch operation {
			case api.DraftEdit:
				fixture.client.updateDraft = &gmail.Draft{
					ID:      "gmail-draft-managed",
					Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
				}
			case api.DraftEdit + " external adoption":
				fixture.client.getDraft = &gmail.Draft{
					ID: "gmail-draft-managed",
					Message: gmail.RawMessage{
						ID: "gmail-message-external", ThreadID: "gmail-thread-1",
						Raw: gmailDraftTestRaw("external", "gmail-external@example.test"),
					},
				}
			}

			var events []api.CLIRunEvent
			refreshSawOutput := false
			fixture.adapter.draftCacheRefresh = func(ctx context.Context, _ string) error {
				refreshSawOutput = len(events) == 1
				require.NoError(ctx.Err())
				return nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			args := []string{api.DraftDelete, draft.DraftID, "--revision", strconv.FormatInt(draft.Revision, 10), "--json"}
			if operation == api.DraftEdit || strings.HasSuffix(operation, "external adoption") {
				args[0] = api.DraftEdit
				args = append(args, "--body", "candidate")
			}
			err := fixture.adapter.RunDraft(ctx, testDraftRequest(t, args), nil, func(event api.CLIRunEvent) error {
				events = append(events, event)
				cancel()
				return nil
			})
			if strings.HasSuffix(operation, "external adoption") {
				require.ErrorContains(err, "changed_externally")
			} else {
				require.NoError(err)
			}
			require.Len(events, 1)
			assert.True(refreshSawOutput)
		})
	}
}

func TestGmailDraftCreateOutputsReceiptBeforeCacheRefreshAfterCancellation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	var events []api.CLIRunEvent
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refreshCalls := 0
	fixture.adapter.draftCacheRefresh = func(refreshCtx context.Context, _ string) error {
		refreshCalls++
		assert.Len(events, 1)
		require.ErrorIs(ctx.Err(), context.Canceled)
		assert.NoError(refreshCtx.Err())
		return nil
	}
	args := []string{
		api.DraftReply, strconv.FormatInt(fixture.parentID, 10),
		"--from", fixture.source.Identifier, "--body", "created after cancellation", "--json",
	}
	err := fixture.adapter.RunDraft(ctx, testDraftRequest(t, args), nil, func(event api.CLIRunEvent) error {
		events = append(events, event)
		cancel()
		return nil
	})
	require.NoError(err)
	require.Equal(1, refreshCalls)
	require.Len(events, 1)
	var output gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal(gmailDraftStatusCreated, output.Status)
	assert.Equal("gmail-draft-created", output.GmailDraftID)
}

func (f gmailDraftTestFixture) lifecycleContext(ctx context.Context, operation string, draft store.GmailDraft, body string) ([]api.CLIRunEvent, error) {
	req := apiprotocol.DraftRequest{Operation: operation, DraftID: draft.DraftID, Revision: &draft.Revision, JSON: true}
	if operation == api.DraftEdit {
		req.Body = &body
	}
	var events []api.CLIRunEvent
	err := f.adapter.RunDraft(ctx, req, nil, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	return events, err
}

func TestGmailDraftAcceptedReplacementReceiptIsOutputWhenPublicationFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	conflictRaw := gmailDraftTestRaw("conflict", "gmail-conflict@example.test")
	conflictSender, err := fixture.store.EnsureParticipant("owner@example.test", "", "example.test")
	require.NoError(err)
	conflictTo, err := fixture.store.EnsureParticipant("sender@example.test", "", "example.test")
	require.NoError(err)
	_, err = fixture.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: fixture.source.ID, SourceMessageID: "gmail-message-edited",
			ConversationID: fixture.conversationID, MessageType: store.MessageTypeEmail,
			SenderID: sql.NullInt64{Int64: conflictSender, Valid: true},
		},
		BodyText: sql.NullString{String: "conflict", Valid: true}, RawMIME: conflictRaw,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{conflictSender}, EmailAddresses: []string{"owner@example.test"}},
			{Type: "to", ParticipantIDs: []int64{conflictTo}, EmailAddresses: []string{"sender@example.test"}},
		},
	})
	require.NoError(err)
	fixture.client.updateDraft = &gmail.Draft{
		ID:      "gmail-draft-managed",
		Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
	}

	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("accepted_local_failed", err.Error())
	require.Len(events, 1)
	var output gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal("gmail-message-edited", output.PendingReplacementGmailMessageID)
	require.NotNil(output.ProviderObservation)
	assert.Equal("gmail-message-edited", output.ProviderObservation.GmailMessageID)
	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(latest.Pending)
	assert.Equal("gmail-message-edited", latest.Pending.ReplacementGmailMessageID)

	var human api.CLIRunEvent
	require.NoError(emitGmailDraftLifecycleOutput(func(event api.CLIRunEvent) error {
		human = event
		return nil
	}, cliStreamStderr, draftLifecycleIntent{}, output))
	assert.Contains(human.Data, "pending replacement Gmail message ID: gmail-message-edited")
	assert.Contains(human.Data, "acknowledged replacement receipt:")
}

func TestGmailDraftAcceptedReplacementReceiptIsOutputWhenOutcomeRecordFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newSQLiteGmailDraftTestFixture(t)
	draft := fixture.seedDraft(t)
	_, err := fixture.store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_gmail_draft_outcome
		BEFORE UPDATE OF pending_code ON gmail_drafts
		WHEN NEW.pending_code = 'accepted_local_failed'
		BEGIN
			SELECT RAISE(FAIL, 'injected Gmail outcome failure');
		END
	`)
	require.NoError(err)
	fixture.client.updateDraft = &gmail.Draft{
		ID:      "gmail-draft-managed",
		Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"},
	}

	events, err := fixture.lifecycle(t, api.DraftEdit, draft, "candidate")
	require.Error(err)
	assert.Equal("accepted_local_failed", err.Error())
	require.Len(events, 1)
	var output gmailDraftLifecycleOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	assert.Equal("accepted_local_failed", output.Status)
	assert.Equal("gmail-message-original", output.Receipt.GmailMessageID)
	assert.Equal("gmail-message-edited", output.PendingReplacementGmailMessageID)
	require.NotNil(output.ProviderObservation)
	assert.Equal("gmail-message-edited", output.ProviderObservation.GmailMessageID)

	latest, err := fixture.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(latest.Pending)
	assert.Empty(latest.Pending.ReplacementGmailMessageID)
}

func TestGmailDraftRemoteUnknownCreateHumanOutputIncludesRFC822ID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newGmailDraftTestFixture(t)
	fixture.client.createErr = &gmail.DraftWriteError{
		State: gmail.DraftStateRemoteUnknown, Code: "remote_unknown", Err: errors.New("response lost"),
	}

	events, err := fixture.create(t, "unknown create", false)
	require.Error(err)
	assert.Equal("remote_unknown", err.Error())
	require.Len(events, 1)
	assert.Equal(cliStreamStderr, events[0].Type)
	assert.Contains(events[0].Data, "RFC822 Message-ID: <")
	assert.Contains(events[0].Data, "inspect operation")
	var count int
	require.NoError(fixture.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM gmail_drafts").Scan(&count))
	assert.Zero(count)
}

func TestGmailDraftPendingDeleteReconciles(t *testing.T) {
	for _, code := range []string{"", "remote_unknown", "local_persistence_failed"} {
		for _, absent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/absent=%t", code, absent), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				f := newGmailDraftTestFixture(t)
				draft := f.seedDraft(t)
				_, err := f.store.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationDelete, nil)
				require.NoError(err)
				if code != "" {
					require.NoError(f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, draft.Revision, code, ""))
				}
				if absent {
					f.client.getErr = &gmail.NotFoundError{Path: "/drafts/gmail-draft-managed"}
				}
				_, err = f.lifecycle(t, api.DraftDelete, draft, "")
				require.NoError(err)
				latest, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
				require.NoError(err)
				assert.Nil(latest.Pending)
				assert.NotNil(latest.DiscardedAt)
				assert.Equal(1, f.client.getCalls)
				if absent {
					assert.Zero(f.client.deleteCalls)
				} else {
					assert.Equal(1, f.client.deleteCalls)
				}
			})
		}
	}
}

func TestGmailDraftPendingEditReconciles(t *testing.T) {
	for _, observed := range []string{"original", "replacement", "synced_replacement", "external", "absent", "strict unaccepted", "strict accepted same"} {
		t.Run(observed, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newGmailDraftTestFixture(t)
			draft := f.seedDraft(t)
			raw := gmailDraftTestRaw("candidate", "candidate@example.test")
			if strings.HasPrefix(observed, "strict ") {
				current, err := f.store.GetMessageRawContext(t.Context(), draft.CurrentMessageID)
				require.NoError(err)
				candidate, err := imap.BuildDraftReplacement(current, "FIRST_NAME", time.Now(), "candidate@example.test")
				require.NoError(err)
				raw = candidate.Raw
			}
			_, err := f.store.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationEdit, raw)
			require.NoError(err)
			code, replacementID := "remote_unknown", ""
			if observed == "replacement" || observed == "synced_replacement" || observed == "strict accepted same" {
				code, replacementID = "accepted_local_failed", "gmail-message-replacement"
			}
			require.NoError(f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, draft.Revision, code, replacementID))
			switch observed {
			case "replacement", "synced_replacement", "strict accepted same":
				f.client.getDraft.Message.ID = "gmail-message-replacement"
				f.client.getDraft.Message.Raw = raw
			case "external":
				f.client.getDraft.Message.ID = "gmail-message-external"
				f.client.getDraft.Message.Raw = gmailDraftTestRaw("external", "external@example.test")
			case "absent":
				f.client.getErr = &gmail.NotFoundError{Path: "/drafts/gmail-draft-managed"}
			}
			var syncedMessageID int64
			if observed == "synced_replacement" {
				senderID, senderErr := f.store.EnsureParticipant("owner@example.test", "", "example.test")
				require.NoError(senderErr)
				syncedMessageID, err = f.store.PersistMessage(&store.MessagePersistData{
					Message: &store.Message{
						SourceID: f.source.ID, SourceMessageID: "gmail-message-replacement",
						MessageType: store.MessageTypeEmail, ConversationID: f.conversationID,
						SenderID: sql.NullInt64{Int64: senderID, Valid: true},
					},
					BodyText: sql.NullString{String: "candidate", Valid: true}, RawMIME: raw,
				})
				require.NoError(err)
			}
			f.client.updateDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-new", ThreadID: "gmail-thread-1"}}
			var events []api.CLIRunEvent
			if strings.HasPrefix(observed, "strict ") {
				events, err = lintRun(t, f.adapter, nil, "draft-edit", draft.DraftID, "--revision", strconv.FormatInt(draft.Revision, 10), "--body", "FIRST_NAME", "--strict", "--json")
			} else {
				events, err = f.lifecycle(t, api.DraftEdit, draft, "new body")
			}
			switch observed {
			case "original":
				require.NoError(err)
				assert.Equal(1, f.client.updateCalls)
			case "strict unaccepted":
				require.EqualError(err, "draft_lint_failed")
				assert.Zero(f.client.updateCalls)
			case "strict accepted same":
				require.NoError(err)
				require.Len(events, 1)
				assert.Equal(cliStreamStdout, events[0].Type)
				assert.Contains(events[0].Data, `"status":"recovered"`)
				assert.Contains(events[0].Data, `"code":"unresolved_placeholder"`)
				assert.Zero(f.client.updateCalls)
			case "replacement", "synced_replacement":
				require.ErrorContains(err, "revision_mismatch")
				require.Len(events, 1)
				assert.Contains(events[0].Data, `"status":"recovered"`)
				assert.Zero(f.client.updateCalls)
			case "external":
				require.ErrorContains(err, "changed_externally")
				assert.Zero(f.client.updateCalls)
			case "absent":
				require.ErrorContains(err, "provider_absent")
				assert.Zero(f.client.updateCalls)
			}
			latest, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(err)
			if observed == "absent" {
				require.NotNil(latest.Pending)
				assert.Equal(raw, latest.Pending.Raw)
				_, err = f.lifecycle(t, api.DraftDelete, latest, "")
				require.NoError(err)
				latest, err = f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
				require.NoError(err)
				assert.NotNil(latest.DiscardedAt)
				assert.Zero(f.client.deleteCalls)
			}
			assert.Nil(latest.Pending)
			if observed == "replacement" || observed == "synced_replacement" || observed == "external" {
				assert.Equal(f.client.getDraft.Message.ID, latest.CurrentReceipt.GmailMessageID)
				if observed == "synced_replacement" {
					assert.Equal(syncedMessageID, latest.CurrentMessageID)
				}
				assert.Equal(int64(2), latest.Revision)
				message, err := f.store.GetMessageContext(t.Context(), latest.CurrentMessageID)
				require.NoError(err)
				wantBody := "candidate"
				if observed == "external" {
					wantBody = "external"
				}
				assert.Contains(message.BodyText, wantBody)
			}
		})
	}
}

func TestGmailDraftSendAsRefusesDelegatedGrant(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	err := f.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{api.DraftSendAs, f.source.Identifier}), &agentgrant.Grant{}, nil)
	require.ErrorContains(t, err, "not_permitted")
	assert.Zero(t, f.client.listCalls)
}

func TestGmailDraftLifecycleReportsStoreReadFailure(t *testing.T) {
	f := newSQLiteGmailDraftTestFixture(t)
	draft := f.seedDraft(t)
	_, err := f.store.DB().ExecContext(t.Context(), "DROP TABLE gmail_drafts")
	require.NoError(t, err)
	err = f.adapter.RunDraft(t.Context(), testDraftRequest(t, []string{api.DraftGet, draft.DraftID}), nil, nil)
	require.ErrorContains(t, err, "draft_read_failed")
}

func TestGmailDraftIgnoresInvalidArchivedName(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	owner := f.source.Identifier
	id, err := f.store.EnsureParticipant(owner, "", "example.test")
	require.NoError(t, err)
	conversation, err := f.store.EnsureConversation(t.Context(), f.source.ID, "sent", "Sent")
	require.NoError(t, err)
	_, err = f.store.PersistMessage(&store.MessagePersistData{
		Message:    &store.Message{ConversationID: conversation, SourceID: f.source.ID, SourceMessageID: "sent-1", MessageType: store.MessageTypeEmail, SenderID: sql.NullInt64{Int64: id, Valid: true}},
		Metadata:   &sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true},
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{id}, EmailAddresses: []string{owner}, DisplayNames: []string{"Ann\tLee"}}},
	})
	require.NoError(t, err)
	_, err = f.create(t, "reply", true)
	require.NoError(t, err)
	assert.Equal(t, 1, f.client.createCalls)
}
