package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/gmail"
	msgmime "go.kenn.io/msgvault/internal/mime"
)

// An external mail client replaces the provider draft before the next edit.
func TestGmailDraftClientAlternativeHandoff(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	draft := f.seedDraft(t)
	raw := []byte("From: owner@example.test\r\nTo: sender@example.test\r\nSubject: Re: Question\r\nMessage-ID: <external@example.test>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <b>world</b></p>\r\n--a--\r\n")
	f.client.getDraft = &gmail.Draft{ID: "gmail-draft-managed", Message: gmail.RawMessage{ID: "gmail-message-client", ThreadID: "gmail-thread-1", Raw: raw}}
	_, err := f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "Hello friend")
	require.EqualError(t, err, "changed_externally")
	assert.Zero(t, f.client.updateCalls)
	adopted, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(t, err)
	require.Equal(t, int64(2), adopted.Revision)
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
