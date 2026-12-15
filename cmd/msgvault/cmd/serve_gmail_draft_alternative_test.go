package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// An external mail client replaces the provider draft before the next edit.
func TestGmailDraftClientAlternativeHandoff(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	draft := f.seedDraft(t)
	raw := []byte("From: owner@example.test\r\nTo: sender@example.test\r\nSubject: Re: Question\r\nMessage-ID: <external@example.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <b>world</b></p>\r\n--a--\r\n")
	// A client saved an inline image and an attachment along with both bodies.
	raw = []byte(strings.Replace(string(raw), "Content-Type: multipart/alternative; boundary=a", "Content-Type: multipart/mixed; boundary=m", 1))
	raw = []byte(strings.Replace(string(raw), "\r\n\r\n--a\r\n", "\r\n\r\n--m\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\n", 1))
	raw = append(raw, []byte("--m\r\nContent-Type: image/png; name=pic.png\r\nContent-Disposition: inline; filename=pic.png\r\nContent-ID: <pic>\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJj\r\n--m\r\nContent-Type: application/octet-stream; name=file.bin\r\nContent-Disposition: attachment; filename=file.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nMTIzNA==\r\n--m--\r\n")...)
	f.client.getDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-client", ThreadID: "gmail-thread-1", Raw: raw}}
	_, err := f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "Hello friend")
	require.EqualError(t, err, "changed_externally")
	assert.Zero(t, f.client.updateCalls)
	adopted, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	require.Equal(t, int64(2), adopted.Revision)
	refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), adopted.CurrentMessageID)
	require.NoError(t, err)
	require.Len(t, refs, 2)
	f.client.updateDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1"}}
	_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, adopted, "Hello friend")
	require.NoError(t, err)
	require.Equal(t, 1, f.client.updateCalls)
	after, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), after.Revision)
	_, result, err := f.store.GetMessageBodyAndRawContext(t.Context(), after.CurrentMessageID)
	require.NoError(t, err)
	assert.Equal(t, result, f.client.updateRaw)
	parsed, err := msgmime.Parse(f.client.updateRaw)
	require.NoError(t, err)
	assert.Equal(t, "Hello friend", strings.TrimSpace(parsed.BodyText))
	assert.Contains(t, parsed.BodyHTML, "<b>friend</b>")
	afterRefs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), after.CurrentMessageID)
	require.NoError(t, err)
	require.Len(t, afterRefs, 2)
	assert.Equal(t, refs[0].ContentHash, afterRefs[0].ContentHash)
	assert.Equal(t, refs[1].ContentHash, afterRefs[1].ContentHash)
	assert.Contains(t, string(result), "YWJj")
	assert.Contains(t, string(result), "MTIzNA==")
	f.client.getDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: "gmail-thread-1", Raw: result}}
	f.client.updateDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-edited-again", ThreadID: "gmail-thread-1"}}
	_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, after, "Hello companion")
	require.NoError(t, err)
	again, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	againRefs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), again.CurrentMessageID)
	require.NoError(t, err)
	require.Len(t, againRefs, 2)
	assert.Equal(t, refs[0].ContentHash, againRefs[0].ContentHash)
	assert.Equal(t, refs[1].ContentHash, againRefs[1].ContentHash)
}

func TestGmailDraftClientMismatchedAlternativesAreNotWritten(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	draft := f.seedDraft(t)
	raw := []byte("From: owner@example.test\r\nTo: sender@example.test\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain\r\n\r\nHello\r\n--a\r\nContent-Type: text/html\r\n\r\n<p>Different</p>\r\n--a--\r\n")
	f.client.getDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-client", ThreadID: "gmail-thread-1", Raw: raw}}
	_, err := f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "New")
	require.EqualError(t, err, "changed_externally")
	adopted, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, adopted, "New")
	require.EqualError(t, err, "invalid_draft")
	assert.Zero(t, f.client.updateCalls)
}

func TestRichIMAPDraftRecoveryPreservesHTMLAndAttachments(t *testing.T) {
	fixture, _ := newDraftRecoveryFixture(t)
	raw := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain\r\n\r\nHello world\r\n--a\r\nContent-Type: text/html\r\n\r\n<p>Hello <b>world</b></p>\r\n--a--\r\n--m\r\nContent-Type: application/octet-stream; name=file.bin\r\nContent-Disposition: attachment; filename=file.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nMTIzNA==\r\n--m--\r\n")
	replacement, err := imaplib.BuildIMAPDraftReplacement(raw, "Hello friend", time.Time{}, "new@example.com")
	require.NoError(t, err)
	require.Len(t, replacement.Parsed.Attachments, 1)
	part := replacement.Parsed.Attachments[0]
	require.NoError(t, fixture.store.UpsertAttachmentRecord(t.Context(), fixture.draft.CurrentMessageID, store.AttachmentWrite{Filename: part.Filename, MIMEType: part.ContentType, ContentHash: part.ContentHash, Size: int64(part.Size), SourcePartKey: part.PartKey, State: attachmentpolicy.StateStored}))
	_, err = fixture.store.ClaimIMAPDraftContext(t.Context(), fixture.draft.DraftID, fixture.draft.Revision, store.IMAPDraftOperationEdit, replacement.Raw)
	require.NoError(t, err)
	receipt := store.IMAPDraftReceipt{SourceID: fixture.source.ID, Mailbox: "Drafts", UIDValidity: 1, UID: 2}
	require.NoError(t, fixture.store.RecordIMAPDraftOutcomeContext(t.Context(), fixture.draft.DraftID, fixture.draft.Revision, "append_uidplus", &receipt))
	pending, err := fixture.store.GetIMAPDraftContext(t.Context(), fixture.draft.DraftID)
	require.NoError(t, err)
	published, err := fixture.adapter.publishRecoveredDraftReplacement(t.Context(), pending)
	require.NoError(t, err)
	refs, err := fixture.store.MessageMIMEAttachmentsContext(t.Context(), published.CurrentMessageID)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, part.ContentHash, refs[0].ContentHash)
	var bodyHTML string
	err = fixture.store.DB().QueryRowContext(t.Context(), fixture.store.Rebind("SELECT body_html FROM message_bodies WHERE message_id = ?"), published.CurrentMessageID).Scan(&bodyHTML)
	require.NoError(t, err)
	assert.Contains(t, bodyHTML, "<b>friend</b>")
}
