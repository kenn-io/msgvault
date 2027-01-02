package cmd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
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
	"testing"
	"time"

	emersionimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/draftlint"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

func TestDraftForwardAuthorizationPrecedesContentIO(t *testing.T) {
	requirements := require.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	grant := &agentgrant.Grant{
		ID:          "forward-create-grant",
		Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
		Sources: []agentgrant.SourceRef{{
			ID: fixture.source.ID, Type: fixture.source.SourceType, Identifier: fixture.source.Identifier,
			SenderKeys: []string{testutil.IMAPTestUsername},
		}},
	}
	err := adapter.RunDraft(t.Context(), testDraftRequest(t, []string{
		"draft-forward", strconv.FormatInt(fixture.parentID, 10),
		"--source-id", strconv.FormatInt(fixture.source.ID, 10),
		"--from", testutil.IMAPTestUsername, "--to", "to@example.test",
	}), grant, nil)
	requirements.Error(err)
	requirements.Equal("not_permitted", err.Error())
	_, ok := errors.AsType[*api.CLIRunCodedError](err)
	requirements.True(ok)
}

func TestDraftForwardRejectsUnsupportedDestinationBeforeParentRead(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		destination string
		from        string
		policy      bool
		want        string
	}{
		{name: "Gmail destination", destination: "gmail", from: "gmail@example.test", policy: true, want: "draft_disabled"},
		{name: "disabled IMAP source", destination: "imap", from: testutil.IMAPTestUsername, policy: false, want: "draft_disabled"},
		{name: "disallowed sender", destination: "imap", from: "other@example.test", policy: true, want: "invalid_from"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			requirements := require.New(t)
			fixture := newDraftReplyFixture(t)
			adapter := fixture.grantedAdapter()
			var sourceID int64
			if scenario.destination == "gmail" {
				source, err := fixture.store.GetOrCreateSource("gmail", "gmail@example.test")
				requirements.NoError(err)
				requirements.NoError(fixture.store.AddAccountIdentity(source.ID, source.Identifier, "manual"))
				sourceID = source.ID
			} else {
				sourceID = fixture.source.ID
				adapter.draftPolicy = []config.IMAPDraftSource{{SourceID: sourceID, Enabled: scenario.policy, Mailbox: "Drafts"}}
			}
			err := adapter.RunDraft(t.Context(), testDraftRequest(t, []string{
				"draft-forward", strconv.FormatInt(fixture.parentID, 10),
				"--source-id", strconv.FormatInt(sourceID, 10), "--from", scenario.from, "--to", "recipient@example.test",
			}), nil, nil)
			requirements.Error(err)
			requirements.Equal(scenario.want, err.Error())
		})
	}
}

func TestDraftForwardHTTPPublishesManagedDraft(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := newDraftReplyFixture(t)
	attachmentContent := []byte("provider copied attachment bytes")
	parentRaw := []byte("From: Sender <sender@example.com>\r\n" +
		"To: " + testutil.IMAPTestUsername + "\r\n" +
		"Subject: Question\r\n" +
		"Message-ID: <parent@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=source-boundary\r\n\r\n" +
		"--source-boundary\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Parent body\r\n" +
		"--source-boundary\r\n" +
		"Content-Type: text/plain; name=source.txt\r\n" +
		"Content-Disposition: attachment; filename=source.txt\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(attachmentContent) + "\r\n" +
		"--source-boundary--\r\n")
	parsedParent, err := msgmime.Parse(parentRaw)
	requirements.NoError(err)
	requirements.Len(parsedParent.Attachments, 1)
	requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
	digest := sha256.Sum256(attachmentContent)
	hash := hex.EncodeToString(digest[:])
	dataDir := t.TempDir()
	attachmentDir := filepath.Join(dataDir, "attachments")
	relativePath := filepath.Join(hash[:2], hash)
	requirements.NoError(os.MkdirAll(filepath.Dir(filepath.Join(attachmentDir, relativePath)), 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(attachmentDir, relativePath), attachmentContent, 0o600))
	role, roleSource := store.AttachmentRoleFromMIME(
		parsedParent.Attachments[0].Disposition, parsedParent.Attachments[0].IsInline, parsedParent.Attachments[0].ContentID,
	)
	requirements.NoError(fixture.store.UpsertAttachmentRecord(t.Context(), fixture.parentID, store.AttachmentWrite{
		Filename: parsedParent.Attachments[0].Filename, MIMEType: parsedParent.Attachments[0].ContentType,
		StoragePath: filepath.ToSlash(relativePath), ContentHash: hash, Size: int64(len(attachmentContent)),
		Role: role, RoleSource: roleSource, SourcePartKey: parsedParent.Attachments[0].PartKey,
		State: attachmentpolicy.StateStored,
	}))
	remoteKey := "remote-image:" + hash
	requirements.NoError(fixture.store.UpsertRemoteImageAttachment(t.Context(), fixture.parentID, store.AttachmentWrite{
		Filename: "cached-image.png", MIMEType: "image/png", StoragePath: filepath.ToSlash(relativePath),
		ContentHash: hash, Size: int64(len(attachmentContent)), SourceAttachmentID: remoteKey,
		SourcePartKey: remoteKey, ContentID: remoteKey, MediaType: "image", Role: store.AttachmentRoleInline,
		RoleSource: store.AttachmentRoleSourceImporterSemantics, State: attachmentpolicy.StateStored,
	}))
	parentRefs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), fixture.parentID)
	requirements.NoError(err)
	requirements.Len(parentRefs, 1)
	maintenance, err := attachmentjobs.New(fixture.store, attachmentDir, slog.New(slog.DiscardHandler), true)
	requirements.NoError(err)
	t.Cleanup(func() { _ = maintenance.Close() })
	adapter := fixture.grantedAdapter()
	adapter.attachmentMaintenance = maintenance
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{
			HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: dataDir},
			Server: config.ServerConfig{APIKey: "owner-test-key"},
		},
		Store: adapter, Engine: query.NewEngine(fixture.store.DB(), fixture.store.IsPostgreSQL()), BlobStore: maintenance.Blob,
		Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)

	args := []string{
		"draft-forward", strconv.FormatInt(fixture.parentID, 10),
		"--source-id", strconv.FormatInt(fixture.source.ID, 10),
		"--from", testutil.IMAPTestUsername, "--to", "to@example.test",
		"--cc", "copy@example.test", "--bcc", "hidden@example.test",
		"--body", "forward note", "--json",
	}
	body, err := json.Marshal(testDraftRequest(t, args))
	requirements.NoError(err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/cli/draft", bytes.NewReader(body))
	requirements.NoError(err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "owner-test-key")
	response, err := http.DefaultClient.Do(request)
	requirements.NoError(err)
	defer func() { _ = response.Body.Close() }()
	requirements.Equal(http.StatusOK, response.StatusCode)

	var events []api.CLIRunEvent
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		var event api.CLIRunEvent
		requirements.NoError(json.Unmarshal(scanner.Bytes(), &event))
		events = append(events, event)
	}
	requirements.NoError(scanner.Err())
	requirements.Len(events, 2)
	requirements.Equal(cliStreamStdout, events[0].Type)
	requirements.Equal("complete", events[1].Type)

	var result draftReplyOutput
	requirements.NoError(json.Unmarshal([]byte(events[0].Data), &result))
	assertions.Equal(draftReplyStatusCreated, result.Status)
	assertions.Equal(int64(1), result.Revision)

	draft, err := fixture.store.GetIMAPDraft(result.DraftID)
	requirements.NoError(err)
	assertions.Equal(result.MessageID, draft.CurrentMessageID)
	assertions.Equal(result.UID, draft.CurrentReceipt.UID)
	message, err := fixture.store.GetMessage(result.MessageID)
	requirements.NoError(err)
	assertions.Equal([]string{"to@example.test"}, message.To)
	assertions.Equal([]string{"copy@example.test"}, message.Cc)
	assertions.Equal([]string{"hidden@example.test"}, message.Bcc)
	assertions.Len(message.Attachments, 1)
	assertions.Equal(hash, message.Attachments[0].ContentHash)
	draftRefs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), result.MessageID)
	requirements.NoError(err)
	requirements.Len(draftRefs, 1)
	assertions.Empty(draftRefs[0].SourceAttachmentID)
	storedRaw, err := fixture.store.GetMessageRaw(result.MessageID)
	requirements.NoError(err)
	assertions.Contains(string(storedRaw), "X-Msgvault-Forward: 1")
	assertions.Contains(string(storedRaw), "forward note")
	assertions.Contains(string(storedRaw), "Parent body")
	assertions.Contains(string(storedRaw), "Bcc:")
	assertions.Contains(*fixture.refreshed, fixture.source.Identifier)

	_, fetchedRaw := fetchDraftMailboxMessage(t, fixture.config, draft.CurrentReceipt)
	assertions.Equal(storedRaw, fetchedRaw)
	fetched, err := msgmime.Parse(fetchedRaw)
	requirements.NoError(err)
	requirements.Len(fetched.Attachments, 1)
	assertions.Equal(attachmentContent, fetched.Attachments[0].Content)

	getBody, err := json.Marshal(testDraftRequest(t, []string{"draft-get", result.DraftID, "--json"}))
	requirements.NoError(err)
	getRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/cli/draft", bytes.NewReader(getBody))
	requirements.NoError(err)
	getRequest.Header.Set("Content-Type", "application/json")
	getRequest.Header.Set("X-Api-Key", "owner-test-key")
	getResponse, err := http.DefaultClient.Do(getRequest)
	requirements.NoError(err)
	defer func() { _ = getResponse.Body.Close() }()
	requirements.Equal(http.StatusOK, getResponse.StatusCode)
	var getEvents []api.CLIRunEvent
	getScanner := bufio.NewScanner(getResponse.Body)
	for getScanner.Scan() {
		var event api.CLIRunEvent
		requirements.NoError(json.Unmarshal(getScanner.Bytes(), &event))
		getEvents = append(getEvents, event)
	}
	requirements.NoError(getScanner.Err())
	requirements.Len(getEvents, 2)
	var localGet draftLifecycleOutput
	requirements.NoError(json.Unmarshal([]byte(getEvents[0].Data), &localGet))
	assertions.Equal(result.DraftID, localGet.DraftID)
	assertions.Equal(string(storedRaw), localGet.RawMIME)

	editBody, err := json.Marshal(testDraftRequest(t, []string{
		api.DraftEdit, result.DraftID, "--revision", "1", "--body", "edited forward note", "--json",
	}))
	requirements.NoError(err)
	editRequest, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/cli/draft", bytes.NewReader(editBody))
	requirements.NoError(err)
	editRequest.Header.Set("Content-Type", "application/json")
	editRequest.Header.Set("X-Api-Key", "owner-test-key")
	editResponse, err := http.DefaultClient.Do(editRequest)
	requirements.NoError(err)
	defer func() { _ = editResponse.Body.Close() }()
	requirements.Equal(http.StatusOK, editResponse.StatusCode)
	var editEvents []api.CLIRunEvent
	editScanner := bufio.NewScanner(editResponse.Body)
	for editScanner.Scan() {
		var event api.CLIRunEvent
		requirements.NoError(json.Unmarshal(editScanner.Bytes(), &event))
		editEvents = append(editEvents, event)
	}
	requirements.NoError(editScanner.Err())
	requirements.Len(editEvents, 2)
	var editOutput draftLifecycleOutput
	requirements.NoError(json.Unmarshal([]byte(editEvents[0].Data), &editOutput))
	assertions.Equal(int64(2), editOutput.Revision)
	editedDraft, err := fixture.store.GetIMAPDraftContext(t.Context(), result.DraftID)
	requirements.NoError(err)
	assertions.Equal(int64(2), editedDraft.Revision)
	editedRaw, err := fixture.store.GetMessageRawContext(t.Context(), editedDraft.CurrentMessageID)
	requirements.NoError(err)
	edited, err := msgmime.Parse(editedRaw)
	requirements.NoError(err)
	assertions.Contains(edited.BodyText, "edited forward note")
	requirements.Len(edited.Attachments, 1)
	assertions.Equal(attachmentContent, edited.Attachments[0].Content)
	editedRefs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), editedDraft.CurrentMessageID)
	requirements.NoError(err)
	requirements.Len(editedRefs, 1)
	assertions.Equal(hash, editedRefs[0].ContentHash)
}

func TestDraftForwardIgnoresPreservedHistoricalMIMEAttachments(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newDraftReplyFixture(t)
	attachmentContent := []byte("forwarded attachment bytes")
	parentRaw := []byte("From: Sender <sender@example.com>\r\n" +
		"To: " + testutil.IMAPTestUsername + "\r\n" +
		"Subject: Question\r\n" +
		"Message-ID: <parent@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=source-boundary\r\n\r\n" +
		"--source-boundary\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Parent body\r\n" +
		"--source-boundary\r\n" +
		"Content-Type: text/plain; name=source.txt\r\n" +
		"Content-Disposition: attachment; filename=source.txt\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(attachmentContent) + "\r\n" +
		"--source-boundary--\r\n")
	parsedParent, err := msgmime.Parse(parentRaw)
	requirements.NoError(err)
	requirements.Len(parsedParent.Attachments, 1)
	requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
	digest := sha256.Sum256(attachmentContent)
	hash := hex.EncodeToString(digest[:])
	attachmentDir := filepath.Join(t.TempDir(), "attachments")
	relativePath := filepath.Join(hash[:2], hash)
	requirements.NoError(os.MkdirAll(filepath.Dir(filepath.Join(attachmentDir, relativePath)), 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(attachmentDir, relativePath), attachmentContent, 0o600))
	role, roleSource := store.AttachmentRoleFromMIME(
		parsedParent.Attachments[0].Disposition, parsedParent.Attachments[0].IsInline, parsedParent.Attachments[0].ContentID,
	)
	requirements.NoError(fixture.store.UpsertAttachmentRecord(t.Context(), fixture.parentID, store.AttachmentWrite{
		Filename: parsedParent.Attachments[0].Filename, MIMEType: parsedParent.Attachments[0].ContentType,
		StoragePath: filepath.ToSlash(relativePath), ContentHash: hash, Size: int64(len(attachmentContent)),
		Role: role, RoleSource: roleSource, SourcePartKey: parsedParent.Attachments[0].PartKey,
		State: attachmentpolicy.StateStored,
	}))

	history, err := fixture.store.GetOrCreateSource("imap", "imap://history@example.test")
	requirements.NoError(err)
	historyConversation, err := fixture.store.EnsureConversation(t.Context(), history.ID, "history-thread", "Question")
	requirements.NoError(err)
	senderID, err := fixture.store.EnsureParticipant("sender@example.com", "Sender", "example.com")
	requirements.NoError(err)
	ownerID, err := fixture.store.EnsureParticipant(testutil.IMAPTestUsername, "", "example.com")
	requirements.NoError(err)
	historyMessageID, err := fixture.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: history.ID, SourceMessageID: "INBOX|10", ConversationID: historyConversation,
			RFC822MessageID: sql.NullString{String: "parent@example.com", Valid: true},
			MessageType:     store.MessageTypeEmail,
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
			Subject:         sql.NullString{String: "Question", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		},
		BodyText: sql.NullString{String: "Parent body", Valid: true}, RawMIME: parentRaw,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{senderID}, EmailAddresses: []string{"sender@example.com"}},
			{Type: "to", ParticipantIDs: []int64{ownerID}, EmailAddresses: []string{testutil.IMAPTestUsername}},
		},
	})
	requirements.NoError(err)
	requirements.NoError(fixture.store.UpsertAttachmentRecord(t.Context(), historyMessageID, store.AttachmentWrite{
		Filename: "historical-copy.txt", MIMEType: parsedParent.Attachments[0].ContentType,
		StoragePath: filepath.ToSlash(relativePath), ContentHash: hash, Size: int64(len(attachmentContent)),
		Role: role, RoleSource: roleSource, SourcePartKey: "mime:history-copy",
		State: attachmentpolicy.StateStored,
	}))
	mergeResult, err := fixture.store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: history.ID, IntoSourceID: fixture.source.ID,
	})
	requirements.NoError(err)
	assertions.Equal(int64(1), mergeResult.DuplicatesHidden)

	maintenance, err := attachmentjobs.New(fixture.store, attachmentDir, slog.New(slog.DiscardHandler), true)
	requirements.NoError(err)
	t.Cleanup(func() { _ = maintenance.Close() })
	adapter := fixture.grantedAdapter()
	adapter.attachmentMaintenance = maintenance
	refs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), fixture.parentID)
	requirements.NoError(err)
	attachments, problems := adapter.readForwardAttachments(t.Context(), parsedParent, refs)
	requirements.Len(attachments, 1)
	assertions.Empty(problems)
}

func TestDraftForwardRefusesCorruptStoredAttachmentBeforeAppend(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := newDraftReplyFixture(t)
	content := []byte("archived attachment")
	corruptContent := bytes.Repeat([]byte("x"), len(content))
	raw := []byte("From: Sender <sender@example.com>\r\n" +
		"To: " + testutil.IMAPTestUsername + "\r\n" +
		"Subject: Question\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=corrupt-boundary\r\n\r\n" +
		"--corrupt-boundary\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Parent body\r\n" +
		"--corrupt-boundary\r\n" +
		"Content-Type: text/plain; name=report.txt\r\n" +
		"Content-Disposition: attachment; filename=report.txt\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(content) + "\r\n" +
		"--corrupt-boundary--\r\n")
	parsed, err := msgmime.Parse(raw)
	requirements.NoError(err)
	requirements.Len(parsed.Attachments, 1)
	requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, raw))
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	attachmentDir := t.TempDir()
	relativePath := filepath.Join(hash[:2], hash)
	requirements.NoError(os.MkdirAll(filepath.Dir(filepath.Join(attachmentDir, relativePath)), 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(attachmentDir, relativePath), corruptContent, 0o600))
	role, roleSource := store.AttachmentRoleFromMIME(
		parsed.Attachments[0].Disposition, parsed.Attachments[0].IsInline, parsed.Attachments[0].ContentID,
	)
	requirements.NoError(fixture.store.UpsertAttachmentRecord(t.Context(), fixture.parentID, store.AttachmentWrite{
		Filename: parsed.Attachments[0].Filename, MIMEType: parsed.Attachments[0].ContentType,
		StoragePath: filepath.ToSlash(relativePath), ContentHash: hash, Size: int64(len(content)),
		Role: role, RoleSource: roleSource, SourcePartKey: parsed.Attachments[0].PartKey,
		State: attachmentpolicy.StateStored,
	}))
	maintenance, err := attachmentjobs.New(fixture.store, attachmentDir, nil, true)
	requirements.NoError(err)
	t.Cleanup(func() { _ = maintenance.Close() })
	adapter := fixture.grantedAdapter()
	adapter.attachmentMaintenance = maintenance
	var events []api.CLIRunEvent
	err = adapter.RunDraft(t.Context(), testDraftRequest(t, []string{
		"draft-forward", strconv.FormatInt(fixture.parentID, 10),
		"--source-id", strconv.FormatInt(fixture.source.ID, 10),
		"--from", testutil.IMAPTestUsername, "--to", "to@example.test", "--json",
	}), nil, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	requirements.Error(err)
	assertions.Equal("attachment_preflight_failed", err.Error())
	requirements.Len(events, 1)
	assertions.Equal(cliStreamStderr, events[0].Type)
	var output draftForwardPreflightOutput
	requirements.NoError(json.Unmarshal([]byte(events[0].Data), &output))
	requirements.Len(output.Problems, 1)
	assertions.Equal("report.txt", output.Problems[0].Filename)
	assertions.Equal("unreadable_file", output.Problems[0].Reason)
	assertions.NotEmpty(output.Problems[0].Detail)
	var drafts int
	requirements.NoError(fixture.store.DB().QueryRowContext(t.Context(), fixture.store.Rebind(
		"SELECT COUNT(*) FROM imap_drafts",
	)).Scan(&drafts))
	assertions.Zero(drafts)
	client, err := imapclient.DialInsecure(fixture.config.Addr(), nil)
	requirements.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	requirements.NoError(client.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
	status, err := client.Status("Drafts", &emersionimap.StatusOptions{NumMessages: true}).Wait()
	requirements.NoError(err)
	requirements.NotNil(status.NumMessages)
	assertions.Zero(*status.NumMessages)
}

func TestDraftForwardLooseAndPackedAttachments(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := packfixture.New(t, attachmentjobs.New, true)
	content := []byte("same archived bytes")
	firstHash := fixture.AddLoose(content)

	draft, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "sender@example.test", To: []string{"recipient@example.test"}, Subject: "Archived",
		Attachments: []imaplib.ForwardAttachment{
			{Filename: "attachment-1.bin", ContentType: "application/octet-stream", Content: content},
		},
	}, time.Now(), "forward@example.test")
	requirements.NoError(err)
	refs, err := fixture.Store.MessageMIMEAttachmentsContext(t.Context(), fixture.MessageID)
	requirements.NoError(err)
	adapter := &storeAPIAdapter{attachmentMaintenance: fixture.Maintenance}
	read := func() {
		attachments, problems := adapter.readForwardAttachments(t.Context(), draft.Parsed, refs)
		requirements.Empty(problems)
		requirements.Len(attachments, 1)
		assertions.Equal(content, attachments[0].Content)
	}
	read()
	_, err = fixture.Maintenance.Pack(t.Context(), 0)
	requirements.NoError(err)
	requirements.NotNil(fixture.PackedEntry(firstHash))
	read()
}

func TestDraftForwardAttachmentAvailability(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	content := []byte("archived state")
	draft, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "sender@example.test", To: []string{"recipient@example.test"}, Subject: "Archived",
		Attachments: []imaplib.ForwardAttachment{
			{Filename: "pending.bin", ContentType: "application/octet-stream", Content: content},
			{Filename: "skipped.bin", ContentType: "application/octet-stream", Content: content},
			{Filename: "failed.bin", ContentType: "application/octet-stream", Content: content},
		},
	}, time.Now(), "forward@example.test")
	requirements.NoError(err)
	refs := make([]store.AttachmentRef, 0, len(draft.Parsed.Attachments))
	states := []attachmentpolicy.DownloadState{
		attachmentpolicy.StatePending, attachmentpolicy.StateSkipped, attachmentpolicy.StateFailed,
	}
	for i, part := range draft.Parsed.Attachments {
		refs = append(refs, store.AttachmentRef{
			Filename: part.Filename, ContentHash: part.ContentHash, Size: part.Size,
			State: states[i], SkipReason: attachmentpolicy.SkipReason("policy-test"),
		})
	}
	adapter := &storeAPIAdapter{}
	attachments, problems := adapter.readForwardAttachments(t.Context(), draft.Parsed, refs)
	requirements.Empty(attachments)
	requirements.Len(problems, 3)
	assertions.Equal([]string{"attachment_pending", "attachment_skipped", "attachment_failed"}, []string{
		problems[0].Reason, problems[1].Reason, problems[2].Reason,
	})
	assertions.Equal("policy-test", problems[1].Detail)
}

func TestDraftForwardReportsUnrepresentableAttachment(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := packfixture.New(t, attachmentjobs.New, true)
	content := []byte("Subject: Original\r\n\r\nzero\x00byte")
	fixture.AddLoose(content)
	raw := []byte("From: sender@example.test\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=original\r\n\r\n" +
		"--original\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--original\r\nContent-Type: message/rfc822\r\n" +
		"Content-Disposition: attachment; filename=original.eml\r\n\r\n" +
		string(content) + "\r\n--original--\r\n")
	parent, err := msgmime.Parse(raw)
	requirements.NoError(err)
	refs, err := fixture.Store.MessageMIMEAttachmentsContext(t.Context(), fixture.MessageID)
	requirements.NoError(err)
	adapter := &storeAPIAdapter{attachmentMaintenance: fixture.Maintenance}
	attachments, problems := adapter.readForwardAttachments(t.Context(), parent, refs)
	assertions.Empty(attachments)
	requirements.Len(problems, 1)
	assertions.Equal("original.eml", problems[0].Filename)
	assertions.NotEmpty(problems[0].PartKey)
	assertions.Equal("unrepresentable_attachment", problems[0].Reason)
	assertions.Contains(problems[0].Detail, "binary transport")
}

func TestDraftForwardPreflightWithoutAttachmentIdentity(t *testing.T) {
	adapter := &storeAPIAdapter{}
	var output strings.Builder
	err := adapter.emitDraftForwardPreflight(func(event api.CLIRunEvent) error {
		output.WriteString(event.Data)
		return nil
	}, false, []draftForwardProblem{{Reason: "attachment_reader_unavailable"}})
	require.ErrorContains(t, err, "attachment_preflight_failed")
	assert.Equal(t, "draft-forward refused before APPEND:\nattachment_reader_unavailable\n", output.String())
}

func TestDraftForwardEditChecksAttachmentsBeforeConnecting(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture, _ := newDraftRecoveryFixture(t)
	forward, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "sender@example.test", To: []string{"recipient@example.test"},
		Attachments: []imaplib.ForwardAttachment{{Filename: "missing.bin", ContentType: "application/octet-stream", Content: []byte("missing catalog row")}},
	}, time.Now(), "forward@example.test")
	requirements.NoError(err)
	requirements.NoError(fixture.store.UpsertMessageRaw(fixture.draft.CurrentMessageID, forward.Raw))
	connections := 0
	fixture.adapter.draftClientFactory = func(context.Context, *store.Source) (*imaplib.Client, error) {
		connections++
		return nil, errors.New("provider offline")
	}
	_, err = runReviewLifecycle(t, fixture.adapter, "draft-edit", fixture.draft.DraftID, "--revision", "1", "--body", "updated", "--validate-only")
	requirements.ErrorContains(err, "invalid_draft")
	assertions.Zero(connections)
	_, err = runReviewLifecycle(t, fixture.adapter, "draft-edit", fixture.draft.DraftID, "--revision", "1", "--body", "updated")
	requirements.ErrorContains(err, "invalid_draft")
	assertions.Zero(connections)
	current, err := fixture.store.GetIMAPDraftContext(t.Context(), fixture.draft.DraftID)
	requirements.NoError(err)
	assertions.Nil(current.Pending)
}

func TestDraftForwardEditRecoveryRetainsAttachments(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture, _ := newDraftRecoveryFixture(t)
	content := []byte("recovered attachment")
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	requirements.NoError(fixture.store.UpsertAttachmentRecord(t.Context(), fixture.draft.CurrentMessageID, store.AttachmentWrite{
		Filename: "recovered.txt", MIMEType: "text/plain", ContentHash: hash, Size: int64(len(content)), ContentID: "recovered@example.com",
		Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
		SourcePartKey: "mime:original", State: attachmentpolicy.StateStored,
	}))
	const note = "distinctive recovered note"
	forward, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "alice@example.com", To: []string{"bob@example.com"}, Subject: "Original", Body: note,
		QuotedHeader: "From: Alice <alice@example.com>\r\nSubject: Original",
		QuotedText:   "distinctive recovered quote",
		Attachments: []imaplib.ForwardAttachment{{
			Filename: "recovered.txt", ContentType: "text/plain", ContentID: "recovered@example.com", IsInline: true, Content: content,
		}},
	}, time.Now(), "forward@example.com")
	requirements.NoError(err)
	_, err = fixture.store.ClaimIMAPDraftContext(t.Context(), fixture.draft.DraftID, fixture.draft.Revision, store.IMAPDraftOperationEdit, forward.Raw)
	requirements.NoError(err)
	replacement := store.IMAPDraftReceipt{SourceID: fixture.source.ID, Mailbox: "Drafts", UIDValidity: 1, UID: 2}
	requirements.NoError(fixture.store.RecordIMAPDraftOutcomeContext(t.Context(), fixture.draft.DraftID, fixture.draft.Revision, "append_uidplus", &replacement))
	pending, err := fixture.store.GetIMAPDraftContext(t.Context(), fixture.draft.DraftID)
	requirements.NoError(err)
	published, err := fixture.adapter.publishRecoveredDraftReplacement(t.Context(), pending)
	requirements.NoError(err)
	refs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), published.CurrentMessageID)
	requirements.NoError(err)
	requirements.Len(refs, 1)
	assertions.Equal(hash, refs[0].ContentHash)
	assertions.Equal("recovered.txt", refs[0].Filename)
	assertions.Equal("recovered@example.com", refs[0].ContentID)
	recoveredRaw, err := fixture.store.GetMessageRawContext(t.Context(), published.CurrentMessageID)
	requirements.NoError(err)
	assertions.Equal(forward.Raw, recoveredRaw)
	recovered, err := msgmime.Parse(recoveredRaw)
	requirements.NoError(err)
	assertions.Equal(1, strings.Count(recovered.BodyText, note))
	assertions.Contains(recovered.BodyText, "distinctive recovered quote")
}

func TestDraftForwardAttachmentsSurviveParentRemoval(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := packfixture.New(t, attachmentjobs.New, true)
	content := []byte("retained draft bytes")
	hash := fixture.AddLoose(content)
	source, err := fixture.Store.GetOrCreateSource("imap", "retained-draft@example.test")
	requirements.NoError(err)
	conversationID, err := fixture.Store.EnsureConversation(t.Context(), source.ID, "retained-draft", "Retained draft")
	requirements.NoError(err)
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts", UIDValidity: 1, UID: 1}
	draft, err := fixture.Store.PersistIMAPDraftContext(t.Context(), receipt, nil, func(_ []int64) *store.MessagePersistData {
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
				MessageType: store.MessageTypeEmail, ConversationID: conversationID,
			},
			BodyText: sql.NullString{String: "forward", Valid: true},
			RawMIME:  []byte("From: test@example.com\r\nTo: recipient@example.com\r\n\r\nforward\r\n"),
			MIMEAttachmentReplacement: &[]store.AttachmentWrite{{
				Filename: "retained.txt", MIMEType: "text/plain", StoragePath: hash[:2] + "/" + hash,
				ContentHash: hash, Size: int64(len(content)), Role: store.AttachmentRoleStandalone,
				RoleSource: store.AttachmentRoleSourceMIMEDisposition, SourcePartKey: "mime:retained",
				State: attachmentpolicy.StateStored,
			}},
		}
	})
	requirements.NoError(err)
	requirements.NotEmpty(draft.DraftID)
	_, err = fixture.Maintenance.Pack(t.Context(), 0)
	requirements.NoError(err)
	_, err = fixture.Store.DB().ExecContext(t.Context(), fixture.Store.Rebind("DELETE FROM messages WHERE id = ?"), fixture.MessageID)
	requirements.NoError(err)
	_, err = fixture.Maintenance.Repack(t.Context(), 0)
	requirements.NoError(err)
	reader, _, err := fixture.Maintenance.Blob.OpenStream(t.Context(), hash)
	requirements.NoError(err)
	got, err := io.ReadAll(reader)
	requirements.NoError(err)
	requirements.NoError(reader.Close())
	assertions.Equal(content, got)
}

func TestDraftForwardHTMLOnlyOmitsHiddenTextAndWarns(t *testing.T) {
	runCommand := func(t *testing.T, adapter *storeAPIAdapter, args []string) []api.CLIRunEvent {
		t.Helper()
		var events []api.CLIRunEvent
		err := adapter.RunDraft(t.Context(), testDraftRequest(t, args), nil, func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		})
		require.NoError(t, err)
		return events
	}
	warningCodes := func(warnings []draftlint.Warning) []string {
		codes := make([]string, len(warnings))
		for i, w := range warnings {
			codes[i] = w.Code
		}
		return codes
	}

	t.Run("omits hidden text and links while keeping visible links and archive search text", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newDraftReplyFixture(t)
		htmlBody := `<div style="display:none">Member number: 41509</div>` +
			`<p>Meet at <span hidden>North Annex</span> South Hall. ` +
			`<a href="https://example.test/map">Map</a></p>` +
			`<div style="display:none"><a href="https://example.test/settings?token=secret">Change settings</a></div>`
		parentRaw := []byte("From: Event Desk <events@example.test>\r\n" +
			"To: " + testutil.IMAPTestUsername + "\r\n" +
			"Subject: Event details\r\n" +
			"Message-ID: <html-only-hidden@example.test>\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			htmlBody + "\r\n")
		requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
		adapter := fixture.grantedAdapter()

		validateEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--validate-only", "--json",
		})
		requirements.Len(validateEvents, 1)
		var validated draftValidateOutput
		requirements.NoError(json.Unmarshal([]byte(validateEvents[0].Data), &validated))
		assertions.True(validated.Valid)
		assertions.Contains(warningCodes(validated.Warnings), draftlint.CodeHiddenHTMLOmitted)
		for _, w := range validated.Warnings {
			if w.Code == draftlint.CodeHiddenHTMLOmitted {
				assertions.Equal("warn", w.Severity)
			}
		}

		createEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--strict", "--json",
		})
		requirements.Len(createEvents, 1)
		var created draftReplyOutput
		requirements.NoError(json.Unmarshal([]byte(createEvents[0].Data), &created))
		assertions.Equal(draftReplyStatusCreated, created.Status)
		assertions.Contains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLOmitted)

		draftRaw, err := fixture.store.GetMessageRaw(created.MessageID)
		requirements.NoError(err)
		forwarded, err := msgmime.Parse(draftRaw)
		requirements.NoError(err)
		assertions.Contains(forwarded.BodyText, "Meet at South Hall.")
		assertions.Contains(forwarded.BodyText, "https://example.test/map")
		assertions.NotContains(forwarded.BodyText, "41509")
		assertions.NotContains(forwarded.BodyText, "Member number")
		assertions.NotContains(forwarded.BodyText, "North Annex")
		assertions.NotContains(forwarded.BodyText, "settings?token=secret")
		assertions.NotContains(forwarded.BodyText, "Change settings")

		// Archive raw MIME and search text extraction remain untouched.
		storedParentRaw, err := fixture.store.GetMessageRaw(fixture.parentID)
		requirements.NoError(err)
		assertions.Equal(parentRaw, storedParentRaw)
		storedParent, err := msgmime.Parse(storedParentRaw)
		requirements.NoError(err)
		assertions.Contains(storedParent.GetBodyText(), "Member number: 41509")
	})

	t.Run("no hidden text emits no hidden html warning and keeps visible link", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newDraftReplyFixture(t)
		parentRaw := []byte("From: Event Desk <events@example.test>\r\n" +
			"To: " + testutil.IMAPTestUsername + "\r\n" +
			"Subject: Event details\r\n" +
			"Message-ID: <html-only-clean@example.test>\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			`<p>Meet at South Hall. <a href="https://example.test/map">Map</a></p>` + "\r\n")
		requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
		adapter := fixture.grantedAdapter()

		validateEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--validate-only", "--json",
		})
		requirements.Len(validateEvents, 1)
		var validated draftValidateOutput
		requirements.NoError(json.Unmarshal([]byte(validateEvents[0].Data), &validated))
		assertions.True(validated.Valid)
		assertions.NotContains(warningCodes(validated.Warnings), draftlint.CodeHiddenHTMLOmitted)
		assertions.NotContains(warningCodes(validated.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		createEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--json",
		})
		requirements.Len(createEvents, 1)
		var created draftReplyOutput
		requirements.NoError(json.Unmarshal([]byte(createEvents[0].Data), &created))
		assertions.NotContains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLOmitted)
		assertions.NotContains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		draftRaw, err := fixture.store.GetMessageRaw(created.MessageID)
		requirements.NoError(err)
		forwarded, err := msgmime.Parse(draftRaw)
		requirements.NoError(err)
		assertions.Contains(forwarded.BodyText, "Meet at South Hall.")
		assertions.Contains(forwarded.BodyText, "https://example.test/map")
	})

	t.Run("hidden text plus empty oversized style stays omitted and warns", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newDraftReplyFixture(t)
		htmlBody := `<div style="display:none">Member number: 41509</div>` +
			`<div style="` + strings.Repeat("a(", 9000) + `"></div>`
		parentRaw := []byte("From: Event Desk <events@example.test>\r\n" +
			"To: " + testutil.IMAPTestUsername + "\r\n" +
			"Subject: Oversized style\r\n" +
			"Message-ID: <html-only-oversized-style@example.test>\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			htmlBody + "\r\n")
		requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
		adapter := fixture.grantedAdapter()

		createEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--json",
		})
		requirements.Len(createEvents, 1)
		var created draftReplyOutput
		requirements.NoError(json.Unmarshal([]byte(createEvents[0].Data), &created))
		assertions.Contains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		draftRaw, err := fixture.store.GetMessageRaw(created.MessageID)
		requirements.NoError(err)
		forwarded, err := msgmime.Parse(draftRaw)
		requirements.NoError(err)
		assertions.NotContains(forwarded.BodyText, "41509")
		assertions.NotContains(forwarded.BodyText, "Member number")
	})

	t.Run("uncheckable html warns and falls back instead of empty forward", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newDraftReplyFixture(t)
		htmlBody := `<p>Meet at South Hall.</p>` + strings.Repeat("<div>", 513)
		parentRaw := []byte("From: Event Desk <events@example.test>\r\n" +
			"To: " + testutil.IMAPTestUsername + "\r\n" +
			"Subject: Deep HTML\r\n" +
			"Message-ID: <html-only-deep@example.test>\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			htmlBody + "\r\n")
		requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
		adapter := fixture.grantedAdapter()

		createEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--json",
		})
		requirements.Len(createEvents, 1)
		var created draftReplyOutput
		requirements.NoError(json.Unmarshal([]byte(createEvents[0].Data), &created))
		assertions.Contains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		draftRaw, err := fixture.store.GetMessageRaw(created.MessageID)
		requirements.NoError(err)
		forwarded, err := msgmime.Parse(draftRaw)
		requirements.NoError(err)
		assertions.Contains(forwarded.BodyText, "Meet at South Hall.")
	})

	t.Run("plain text email keeps plain body with no hidden html warning", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newDraftReplyFixture(t)
		parentRaw := []byte("From: Event Desk <events@example.test>\r\n" +
			"To: " + testutil.IMAPTestUsername + "\r\n" +
			"Subject: Plain and HTML\r\n" +
			"Message-ID: <multipart-plain-html@example.test>\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/alternative; boundary=alt\r\n\r\n" +
			"--alt\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
			"Plain text alternative wording.\r\n" +
			"--alt\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			`<div style="display:none">Member number: 41509</div><p>HTML alternative wording.</p>` + "\r\n" +
			"--alt--\r\n")
		requirements.NoError(fixture.store.UpsertMessageRaw(fixture.parentID, parentRaw))
		adapter := fixture.grantedAdapter()

		validateEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--validate-only", "--json",
		})
		requirements.Len(validateEvents, 1)
		var validated draftValidateOutput
		requirements.NoError(json.Unmarshal([]byte(validateEvents[0].Data), &validated))
		assertions.NotContains(warningCodes(validated.Warnings), draftlint.CodeHiddenHTMLOmitted)
		assertions.NotContains(warningCodes(validated.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		createEvents := runCommand(t, adapter, []string{
			"draft-forward", strconv.FormatInt(fixture.parentID, 10),
			"--source-id", strconv.FormatInt(fixture.source.ID, 10),
			"--from", testutil.IMAPTestUsername, "--to", "supplier@example.test",
			"--json",
		})
		requirements.Len(createEvents, 1)
		var created draftReplyOutput
		requirements.NoError(json.Unmarshal([]byte(createEvents[0].Data), &created))
		assertions.NotContains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLOmitted)
		assertions.NotContains(warningCodes(created.Warnings), draftlint.CodeHiddenHTMLUnchecked)

		draftRaw, err := fixture.store.GetMessageRaw(created.MessageID)
		requirements.NoError(err)
		forwarded, err := msgmime.Parse(draftRaw)
		requirements.NoError(err)
		assertions.Contains(forwarded.BodyText, "Plain text alternative wording.")
		assertions.NotContains(forwarded.BodyText, "HTML alternative wording.")
		assertions.NotContains(forwarded.BodyText, "41509")
	})
}
