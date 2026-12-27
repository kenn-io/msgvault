package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
)

func TestDraftForwardArgs(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	intent, err := parseDraftForwardArgs([]string{
		"draft-forward", "42", "--source-id", "7", "--from", "sender@example.test",
		"--to", "to@example.test", "--cc=cc@example.test", "--bcc", "bcc@example.test",
	})
	requirements.NoError(err)
	assertions.Equal(int64(42), intent.MessageID)
	assertions.Equal(int64(7), intent.SourceID)
	assertions.Equal([]string{"to@example.test"}, intent.To)
	assertions.Equal([]string{"cc@example.test"}, intent.Cc)
	assertions.Equal([]string{"bcc@example.test"}, intent.Bcc)
}

func TestDraftForwardArgsRequireExplicitDestinationAndRecipient(t *testing.T) {
	assertions := assert.New(t)
	for _, args := range [][]string{
		{"draft-forward", "42", "--to", "to@example.test"},
		{"draft-forward", "42", "--source-id", "7"},
		{"draft-forward", "42", "--source-id", "7", "--account", "account@example.test", "--to", "to@example.test"},
	} {
		_, err := parseDraftForwardArgs(args)
		assertions.Error(err, args)
	}
}

func TestDraftForwardArgsAllowEmptyNote(t *testing.T) {
	intent, err := parseDraftForwardArgs([]string{
		"draft-forward", "42", "--account=account@example.test", "--to=to@example.test", "--body=",
	})
	require.NoError(t, err)
	assert.Empty(t, intent.Body)
}

func TestPrepareIMAPDraftAttachmentWritesKeepsOccurrences(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	content := []byte("same bytes")
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	draft, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "sender@example.test", To: []string{"recipient@example.test"}, Subject: "Original",
		Attachments: []imaplib.ForwardAttachment{
			{Filename: "one.txt", ContentType: "text/plain", Content: content},
			{Filename: "two.txt", ContentType: "text/plain", Content: content},
		},
	}, time.Now(), "forward@example.test")
	requirements.NoError(err)
	refs := []store.AttachmentRef{
		{Filename: "one.txt", ContentHash: hash, State: attachmentpolicy.StateStored},
		{Filename: "two.txt", ContentHash: hash, State: attachmentpolicy.StateStored},
	}
	writes, err := prepareIMAPDraftAttachmentWrites(t.Context(), draft.Parsed, refs)
	requirements.NoError(err)
	requirements.Len(writes, 2)
	assertions.NotEmpty(writes[0].SourcePartKey)
	assertions.NotEqual(writes[0].SourcePartKey, writes[1].SourcePartKey)
	assertions.Equal(hash, writes[0].ContentHash)
	assertions.Equal(hash, writes[1].ContentHash)
}

func TestPrepareIMAPDraftAttachmentWritesMatchesDecodedContentIDRows(t *testing.T) {
	requirements := require.New(t)
	content := []byte("png")
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	draft, err := imaplib.BuildForward(imaplib.ForwardOptions{
		From: "sender@example.test", To: []string{"recipient@example.test"}, Subject: "Original",
		Attachments: []imaplib.ForwardAttachment{{
			Filename: "logo.png", ContentType: "image/png", ContentID: "part1.abc+def@x.example",
			Disposition: "inline", IsInline: true, Content: content,
		}},
	}, time.Now(), "forward@example.test")
	requirements.NoError(err)
	ref := store.AttachmentRef{
		Filename: "logo.png", ContentHash: hash, SourcePartKey: "mime:2",
		ContentID: "part1.abc def@x.example", State: attachmentpolicy.StateStored,
	}
	writes, err := prepareIMAPDraftAttachmentWrites(t.Context(), draft.Parsed, []store.AttachmentRef{ref})
	requirements.NoError(err)
	requirements.Len(writes, 1)
	assert.Equal(t, "part1.abc+def@x.example", writes[0].ContentID)

	ref.ContentID = "other@x.example"
	_, err = prepareIMAPDraftAttachmentWrites(t.Context(), draft.Parsed, []store.AttachmentRef{ref})
	requirements.Error(err, "a different Content-ID must not match")
}

func TestDraftRequiredFlagGroups(t *testing.T) {
	for _, tc := range []struct {
		cmd  *cobra.Command
		args []string
		want string
	}{
		{newDraftComposeCommand(), []string{"--to", "a@example.com"}, "--account or --source-id"},
		{newDraftComposeCommand(), []string{"--source-id", "7"}, "--to, --cc, or --bcc"},
		{newDraftComposeCommand(), []string{"--reply-to", "9"}, "--reply-to requires --conversation"},
		{newDraftForwardCommand(), []string{"1", "--to", "a@example.com"}, "account source-id"},
		{newDraftForwardCommand(), []string{"1", "--source-id", "7"}, "to cc bcc"},
	} {
		tc.cmd.SetArgs(tc.args)
		require.ErrorContains(t, tc.cmd.Execute(), tc.want)
	}
}
