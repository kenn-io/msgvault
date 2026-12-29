package cmd

import (
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

// Ported from the compose and forward half of kenn-io/msgvault#1037.
func TestGmailComposeAndForwardDrafts(t *testing.T) {
	for _, tc := range []struct {
		command                string
		crossSource, delegated bool
	}{
		{command: "draft-compose"},
		{command: "draft-compose", delegated: true},
		{command: "draft-forward"},
		{command: "draft-forward", crossSource: true},
	} {
		t.Run(tc.command+"/cross-source="+strconv.FormatBool(tc.crossSource)+"/delegated="+strconv.FormatBool(tc.delegated), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newGmailDraftTestFixture(t)
			if tc.crossSource {
				other, err := f.store.GetOrCreateSource("gmail", "other@example.test")
				require.NoError(err)
				f.source = other
				f.adapter.gmailDraftPolicy = append(f.adapter.gmailDraftPolicy, config.GmailDraftSource{SourceID: other.ID, Enabled: true})
			}
			require.NoError(f.store.AddAccountIdentity(f.source.ID, "alias@example.test", "manual"))
			args := []string{tc.command}
			if tc.command == "draft-forward" {
				args = append(args, strconv.FormatInt(f.parentID, 10))
			}
			args = append(args, "--source-id", strconv.FormatInt(f.source.ID, 10), "--from", "alias@example.test",
				"--to", "to@example.test", "--cc", "copy@example.test", "--bcc", "hidden@example.test", "--body", "note", "--json")
			if tc.command == "draft-compose" {
				args = append(args, "--subject", "New topic")
			}
			var events []api.CLIRunEvent
			emit := func(e api.CLIRunEvent) error { events = append(events, e); return nil }
			req := api.CLIRunRequest{Args: args}
			if tc.delegated {
				req.Grant = &agentgrant.Grant{
					Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
					Sources: []agentgrant.SourceRef{{
						ID: f.source.ID, Type: "gmail", Identifier: f.source.Identifier,
						SenderKeys: []string{"alias@example.test"},
					}},
				}
			}
			var err error
			if tc.command == "draft-compose" {
				err = f.adapter.runCLIComposeDraft(t.Context(), req, emit)
			} else {
				err = f.adapter.runCLIForwardDraft(t.Context(), req, emit)
			}
			require.NoError(err)
			require.Len(events, 1)
			var out gmailDraftReplyOutput
			require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
			assert.Equal(1, f.client.createCalls)
			assert.Empty(f.client.createThreadID, "compose and forward must start a new Gmail thread")
			assert.Equal("gmail-new-thread", out.ThreadID)
			replyTo, err := f.store.GetMessageReplyToMessageIDContext(t.Context(), out.MessageID)
			require.NoError(err)
			assert.False(replyTo.Valid)
			m, err := f.store.GetMessage(out.MessageID)
			require.NoError(err)
			assert.Equal("alias@example.test", m.From)
			assert.Equal([]string{"copy@example.test"}, m.Cc)
			assert.Equal([]string{"hidden@example.test"}, m.Bcc)
			raw, err := f.store.GetMessageRaw(out.MessageID)
			require.NoError(err)
			assert.NotContains(string(raw), "In-Reply-To:")
			assert.NotContains(string(raw), "References:")

			draft, err := f.store.GetGmailDraft(out.DraftID)
			require.NoError(err)
			f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
				ID: draft.CurrentReceipt.GmailMessageID, ThreadID: draft.CurrentReceipt.ThreadID, Raw: raw,
			}}
			f.client.updateDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
				ID: "updated-message", ThreadID: draft.CurrentReceipt.ThreadID,
			}}
			_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "revised note")
			require.NoError(err)
			updated, err := f.store.GetGmailDraft(out.DraftID)
			require.NoError(err)
			updatedRaw, err := f.store.GetMessageRaw(updated.CurrentMessageID)
			require.NoError(err)
			assert.Contains(string(updatedRaw), "revised note")
			if tc.command == "draft-forward" {
				assert.Contains(string(updatedRaw), "Parent body")
				assert.True(strings.HasPrefix(m.Subject, "Fwd:"))
			} else {
				assert.Equal("New topic", m.Subject)
				refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), updated.CurrentMessageID)
				require.NoError(err)
				assert.Empty(refs)
			}
		})
	}
}

func TestGmailForwardOfflineParent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newGmailDraftTestFixture(t)

	mboxSource, err := f.store.GetOrCreateSource("mbox", "archive@example.test")
	require.NoError(err)
	conversationID, err := f.store.EnsureConversation(t.Context(), mboxSource.ID, "mbox-thread-1", "Offline topic")
	require.NoError(err)
	senderID, err := f.store.EnsureParticipant("sender@example.test", "Sender", "example.test")
	require.NoError(err)
	parentRaw := testemail.NewMessage().
		From("sender@example.test").
		To("archive@example.test").
		Subject("Offline topic").
		Body("Archived offline body").
		CRLF().Bytes()
	offlineID, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: mboxSource.ID, SourceMessageID: "mbox-1",
			ConversationID: conversationID, MessageType: store.MessageTypeEmail,
			SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			Subject:  sql.NullString{String: "Offline topic", Valid: true},
		},
		BodyText: sql.NullString{String: "Archived offline body", Valid: true},
		RawMIME:  parentRaw,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{senderID}, EmailAddresses: []string{"sender@example.test"}},
		},
	})
	require.NoError(err)

	var events []api.CLIRunEvent
	err = f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
		"draft-forward", strconv.FormatInt(offlineID, 10),
		"--source-id", strconv.FormatInt(f.source.ID, 10),
		"--to", "to@example.test", "--body", "from archive", "--json",
	}}, func(e api.CLIRunEvent) error { events = append(events, e); return nil })
	require.NoError(err)
	require.Len(events, 1)
	var out gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
	assert.Equal(f.source.ID, out.SourceID)
	assert.Empty(f.client.createThreadID)
	assert.Equal("gmail-new-thread", out.ThreadID)
	raw, err := f.store.GetMessageRaw(out.MessageID)
	require.NoError(err)
	assert.Contains(string(raw), "Archived offline body")
	assert.Contains(string(raw), "Subject: Fwd: Offline topic")
	assert.NotContains(string(raw), "In-Reply-To:")
}

func TestGmailComposeIncomingSenderAndDelegatedBoundaries(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newGmailDraftTestFixture(t)
	grant := &agentgrant.Grant{
		ID: "g-incoming-restricted",
		Permissions: []agentgrant.Permission{
			agentgrant.PermissionDraftCreate,
			agentgrant.PermissionMessageRead,
		},
		Sources: []agentgrant.SourceRef{{
			ID:                 f.source.ID,
			Type:               sourceTypeGmail,
			Identifier:         f.source.Identifier,
			SenderKeys:         []string{f.source.Identifier},
			IncomingSenderKeys: []string{"allowed@example.test"},
		}},
	}

	var events []api.CLIRunEvent
	err := f.adapter.runCLIComposeDraft(t.Context(), api.CLIRunRequest{
		Args: []string{
			"draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10),
			"--from", f.source.Identifier, "--to", "sender@example.test",
			"--subject", "Hello", "--body", "body", "--json",
		},
		Grant: grant,
	}, func(e api.CLIRunEvent) error { events = append(events, e); return nil })
	require.NoError(err)
	require.Len(events, 1)
	var out gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
	assert.Equal("unchecked", out.RecipientProvenanceStatus)
	assert.Empty(out.RecipientProvenance)
	assert.Empty(out.Warnings)

	// Incoming-sender restricted grants cannot read managed drafts with draft-get.
	err = f.adapter.runCLIDraftLifecycle(t.Context(), api.CLIRunRequest{
		Args:  []string{api.CLIRunDraftGetCommand, out.DraftID, "--json"},
		Grant: grant,
	}, func(api.CLIRunEvent) error { return nil })
	require.EqualError(err, "not_permitted")

	// Delegated tokens cannot run draft-forward on Gmail sources.
	beforeCalls := f.client.createCalls
	err = f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{
		Args: []string{
			"draft-forward", strconv.FormatInt(f.parentID, 10),
			"--source-id", strconv.FormatInt(f.source.ID, 10),
			"--to", "to@example.test", "--body", "note", "--json",
		},
		Grant: grant,
	}, func(api.CLIRunEvent) error { return nil })
	require.EqualError(err, "not_permitted")
	assert.Equal(beforeCalls, f.client.createCalls)
}

func TestGmailForwardRetainsAttachmentsThroughEdit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newGmailDraftTestFixture(t)
	raw := testemail.NewMessage().From("sender@example.test").To(f.source.Identifier).Subject("Source topic").
		Body("Original text").WithAttachment("notes.txt", "text/plain", []byte("retained bytes")).CRLF().Bytes()
	parsed, err := msgmime.Parse(raw)
	require.NoError(err)
	require.NoError(f.store.UpsertMessageRaw(f.parentID, raw))
	writes, err := gmailDraftAttachmentWrites(f.adapter.config, parsed.Attachments)
	require.NoError(err)
	require.Len(writes, 1)
	for _, write := range writes {
		require.NoError(f.store.UpsertAttachmentRecord(t.Context(), f.parentID, write))
	}
	maintenance, err := attachmentjobs.New(f.store, f.adapter.config.AttachmentsDir(), testLoggerValue(), true)
	require.NoError(err)
	t.Cleanup(func() { _ = maintenance.Close() })
	f.adapter.attachmentMaintenance = maintenance

	var events []api.CLIRunEvent
	require.NoError(f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
		"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10),
		"--to", "to@example.test", "--body", "note", "--json",
	}}, func(e api.CLIRunEvent) error { events = append(events, e); return nil }))
	require.Len(events, 1)
	var out gmailDraftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
	draft, err := f.store.GetGmailDraft(out.DraftID)
	require.NoError(err)
	created, err := f.store.MessageMIMEAttachmentsContext(t.Context(), draft.CurrentMessageID)
	require.NoError(err)
	require.Len(created, 1, "the forward's own catalog row is written at creation")

	currentRaw, err := f.store.GetMessageRaw(draft.CurrentMessageID)
	require.NoError(err)
	f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
		ID: draft.CurrentReceipt.GmailMessageID, ThreadID: draft.CurrentReceipt.ThreadID, Raw: currentRaw,
	}}
	f.client.updateDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
		ID: "edited-message", ThreadID: draft.CurrentReceipt.ThreadID,
	}}
	_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "new note")
	require.NoError(err)
	latest, err := f.store.GetGmailDraft(out.DraftID)
	require.NoError(err)
	refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), latest.CurrentMessageID)
	require.NoError(err)
	require.Len(refs, 1)
	assert.Equal(writes[0].ContentHash, refs[0].ContentHash)
	editedRaw, err := f.store.GetMessageRaw(latest.CurrentMessageID)
	require.NoError(err)
	edited, err := msgmime.Parse(editedRaw)
	require.NoError(err)
	require.Len(edited.Attachments, 1)
	assert.Equal([]byte("retained bytes"), edited.Attachments[0].Content)
	assert.Contains(edited.BodyText, "Original text")
	assert.Contains(edited.BodyText, "new note")
}

func TestGmailForwardRecoveryPreservesAttachmentCatalog(t *testing.T) {
	for _, tc := range []struct {
		name string
	}{
		{name: "unsynced"},
		{name: "synced_complete"},
		{name: "synced_raw_only"},
		{name: "synced_skipped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newGmailDraftTestFixture(t)
			raw := testemail.NewMessage().From("sender@example.test").To(f.source.Identifier).Subject("Source topic").
				Body("Original text").WithAttachment("photo.png", "image/png", []byte("png-bytes")).CRLF().Bytes()
			parsed, err := msgmime.Parse(raw)
			require.NoError(err)
			require.NoError(f.store.UpsertMessageRaw(f.parentID, raw))
			writes, err := gmailDraftAttachmentWrites(f.adapter.config, parsed.Attachments)
			require.NoError(err)
			require.Len(writes, 1)
			writes[0].MediaType = "image"
			writes[0].Width = 640
			writes[0].Height = 480
			writes[0].Metadata = `{"camera":"test"}`
			writes[0].State = attachmentpolicy.StateStored
			require.NoError(f.store.UpsertAttachmentRecord(t.Context(), f.parentID, writes[0]))
			maintenance, err := attachmentjobs.New(f.store, f.adapter.config.AttachmentsDir(), testLoggerValue(), true)
			require.NoError(err)
			t.Cleanup(func() { _ = maintenance.Close() })
			f.adapter.attachmentMaintenance = maintenance

			var events []api.CLIRunEvent
			require.NoError(f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
				"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10),
				"--to", "to@example.test", "--body", "note", "--json",
			}}, func(e api.CLIRunEvent) error { events = append(events, e); return nil }))
			require.Len(events, 1)
			var out gmailDraftReplyOutput
			require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
			draft, err := f.store.GetGmailDraft(out.DraftID)
			require.NoError(err)
			currentRaw, err := f.store.GetMessageRaw(draft.CurrentMessageID)
			require.NoError(err)
			replacement, err := imaplib.BuildIMAPDraftReplacement(currentRaw, "recovered note", time.Now(), "")
			require.NoError(err)

			// Simulate an edit whose remote outcome was uncertain, then observed on retry.
			_, err = f.store.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationEdit, replacement.Raw)
			require.NoError(err)
			require.NoError(f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, draft.Revision, "remote_unknown", "recovered-msg"))

			var syncedMessageID int64
			if tc.name != "unsynced" {
				senderID, senderErr := f.store.EnsureParticipant(f.source.Identifier, "", "example.test")
				require.NoError(senderErr)
				convID, convErr := f.store.EnsureConversation(t.Context(), f.source.ID, draft.CurrentReceipt.ThreadID, replacement.Parsed.Subject)
				require.NoError(convErr)
				starredID, labelErr := f.store.EnsureLabel(t.Context(), f.source.ID, "STARRED", "STARRED", "system")
				require.NoError(labelErr)
				syncedMessageID, err = f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
					Message: &store.Message{
						SourceID: f.source.ID, SourceMessageID: "recovered-msg",
						MessageType: store.MessageTypeEmail, ConversationID: convID,
						SenderID: sql.NullInt64{Int64: senderID, Valid: true},
						Subject:  sql.NullString{String: replacement.Parsed.Subject, Valid: true},
					},
					BodyText: sql.NullString{String: "synced-body-marker", Valid: true},
					RawMIME:  replacement.Raw,
					LabelIDs: []int64{starredID},
				})
				require.NoError(err)
				switch tc.name {
				case "synced_complete":
					require.NoError(f.store.UpsertAttachmentRecord(t.Context(), syncedMessageID, store.AttachmentWrite{
						Filename:      "photo.png",
						MIMEType:      "image/png",
						StoragePath:   writes[0].StoragePath,
						ContentHash:   writes[0].ContentHash,
						Size:          writes[0].Size,
						SourcePartKey: replacement.Parsed.Attachments[0].PartKey,
						State:         attachmentpolicy.StateStored,
					}))
				case "synced_skipped":
					require.NoError(f.store.UpsertAttachmentRecord(t.Context(), syncedMessageID, store.AttachmentWrite{
						Filename:      "photo.png",
						MIMEType:      "image/png",
						ContentHash:   writes[0].ContentHash,
						Size:          writes[0].Size,
						SourcePartKey: replacement.Parsed.Attachments[0].PartKey,
						State:         attachmentpolicy.StateSkipped,
						SkipReason:    attachmentpolicy.SkipSizeCap,
					}))
				}
			}

			// Point AttachmentsDir at an empty temp dir to prove recovery reuses the
			// catalog row instead of writing a duplicate loose file.
			freshDir := t.TempDir()
			f.adapter.config.Data.DataDir = freshDir
			f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
				ID: "recovered-msg", ThreadID: draft.CurrentReceipt.ThreadID, Raw: replacement.Raw,
			}}
			// Retrying the accepted forward edit returns its receipt.
			_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "recovered note")
			require.NoError(err)

			adopted, err := f.store.GetGmailDraft(out.DraftID)
			require.NoError(err)
			assert.Equal(int64(2), adopted.Revision)
			if tc.name != "unsynced" {
				assert.Equal(syncedMessageID, adopted.CurrentMessageID)
				msg, msgErr := f.store.GetMessageContext(t.Context(), adopted.CurrentMessageID)
				require.NoError(msgErr)
				assert.Equal("synced-body-marker", msg.BodyText, "other archived fields on the synced message must be preserved")
				assert.Contains(msg.Labels, "STARRED", "synced labels must be preserved")
				assert.True(msg.HasAttachments)
			}
			refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), adopted.CurrentMessageID)
			require.NoError(err)
			require.Len(refs, 1)
			assert.Equal(writes[0].StoragePath, refs[0].StoragePath)
			assert.Equal("image", refs[0].MediaType)
			assert.Equal(int64(640), refs[0].Width)
			assert.Equal(int64(480), refs[0].Height)
			assert.JSONEq(`{"camera":"test"}`, refs[0].Metadata)
			assert.Equal(attachmentpolicy.StateStored, refs[0].State)
			assert.Empty(refs[0].SkipReason)
			entries, err := os.ReadDir(f.adapter.config.AttachmentsDir())
			if err == nil {
				assert.Empty(entries, "recovery should reuse the retained catalog row instead of writing a duplicate file")
			} else {
				require.ErrorIs(err, os.ErrNotExist)
			}

			// A subsequent edit after recovery must succeed and preserve the catalog row.
			f.client.updateDraft = &gmail.Draft{ID: adopted.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
				ID: "post-recovery-edit", ThreadID: adopted.CurrentReceipt.ThreadID,
			}}
			_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, adopted, "after recovery note")
			require.NoError(err)
			edited, err := f.store.GetGmailDraft(out.DraftID)
			require.NoError(err)
			assert.Equal(int64(3), edited.Revision)
			editedRefs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), edited.CurrentMessageID)
			require.NoError(err)
			require.Len(editedRefs, 1)
			assert.Equal(writes[0].StoragePath, editedRefs[0].StoragePath)
			assert.Equal("image", editedRefs[0].MediaType)
			assert.Equal(int64(640), editedRefs[0].Width)
			assert.Equal(int64(480), editedRefs[0].Height)
			assert.JSONEq(`{"camera":"test"}`, editedRefs[0].Metadata)
			editedRaw, err := f.store.GetMessageRaw(edited.CurrentMessageID)
			require.NoError(err)
			editedParsed, err := msgmime.Parse(editedRaw)
			require.NoError(err)
			require.Len(editedParsed.Attachments, 1)
			assert.Equal([]byte("png-bytes"), editedParsed.Attachments[0].Content)
			assert.Contains(editedParsed.BodyText, "after recovery note")
		})
	}
}

func TestGmailForwardExternalAttachmentEditWhenSynced(t *testing.T) {
	t.Run("synced_incomplete_added_attachment", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newGmailDraftTestFixture(t)
		parentRaw := testemail.NewMessage().From("sender@example.test").To(f.source.Identifier).Subject("Source topic").
			Body("Original text").WithAttachment("photo.png", "image/png", []byte("png-bytes")).CRLF().Bytes()
		parsedParent, err := msgmime.Parse(parentRaw)
		require.NoError(err)
		require.NoError(f.store.UpsertMessageRaw(f.parentID, parentRaw))
		parentWrites, err := gmailDraftAttachmentWrites(f.adapter.config, parsedParent.Attachments)
		require.NoError(err)
		require.Len(parentWrites, 1)
		parentWrites[0].MediaType = "image"
		parentWrites[0].Width = 640
		parentWrites[0].Height = 480
		parentWrites[0].Metadata = `{"camera":"test"}`
		parentWrites[0].State = attachmentpolicy.StateStored
		require.NoError(f.store.UpsertAttachmentRecord(t.Context(), f.parentID, parentWrites[0]))
		maintenance, err := attachmentjobs.New(f.store, f.adapter.config.AttachmentsDir(), testLoggerValue(), true)
		require.NoError(err)
		t.Cleanup(func() { _ = maintenance.Close() })
		f.adapter.attachmentMaintenance = maintenance

		var events []api.CLIRunEvent
		require.NoError(f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
			"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10),
			"--to", "to@example.test", "--body", "note", "--json",
		}}, func(e api.CLIRunEvent) error { events = append(events, e); return nil }))
		require.Len(events, 1)
		var out gmailDraftReplyOutput
		require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
		draft, err := f.store.GetGmailDraft(out.DraftID)
		require.NoError(err)

		// Another client kept the forward layout and photo.png, and added extra.txt.
		modifiedForward, err := imaplib.BuildForward(imaplib.ForwardOptions{
			From: f.source.Identifier, To: []string{"to@example.test"},
			Subject: "Source topic", Body: "external note",
			QuotedHeader: "From: sender@example.test", QuotedText: "Original text",
			Attachments: []imaplib.ForwardAttachment{
				{Filename: "photo.png", ContentType: "image/png", Disposition: "attachment", Content: []byte("png-bytes")},
				{Filename: "extra.txt", ContentType: "text/plain", Disposition: "attachment", Content: []byte("added bytes")},
			},
		}, time.Now(), "")
		require.NoError(err)

		// Sync archived the message row before attachment storage failed.
		senderID, err := f.store.EnsureParticipant(f.source.Identifier, "", "example.test")
		require.NoError(err)
		convID, err := f.store.EnsureConversation(t.Context(), f.source.ID, draft.CurrentReceipt.ThreadID, modifiedForward.Parsed.Subject)
		require.NoError(err)
		starredID, err := f.store.EnsureLabel(t.Context(), f.source.ID, "STARRED", "STARRED", "system")
		require.NoError(err)
		syncedMessageID, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: f.source.ID, SourceMessageID: "external-added-att",
				MessageType: store.MessageTypeEmail, ConversationID: convID,
				SenderID: sql.NullInt64{Int64: senderID, Valid: true},
				Subject:  sql.NullString{String: modifiedForward.Parsed.Subject, Valid: true},
			},
			BodyText: sql.NullString{String: "synced-body-marker", Valid: true},
			RawMIME:  modifiedForward.Raw,
			LabelIDs: []int64{starredID},
		})
		require.NoError(err)

		// Fresh AttachmentsDir catches only newly written files (extra.txt, not photo.png).
		freshDir := t.TempDir()
		f.adapter.config.Data.DataDir = freshDir
		f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
			ID: "external-added-att", ThreadID: draft.CurrentReceipt.ThreadID, Raw: modifiedForward.Raw,
		}}
		_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "my edit")
		require.EqualError(err, "changed_externally")

		adopted, err := f.store.GetGmailDraft(out.DraftID)
		require.NoError(err)
		assert.Equal(int64(2), adopted.Revision)
		assert.Equal(syncedMessageID, adopted.CurrentMessageID)
		msg, err := f.store.GetMessageContext(t.Context(), syncedMessageID)
		require.NoError(err)
		assert.Equal("synced-body-marker", msg.BodyText)
		assert.Contains(msg.Labels, "STARRED")
		assert.True(msg.HasAttachments)

		refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), syncedMessageID)
		require.NoError(err)
		require.Len(refs, 2)
		byName := map[string]store.AttachmentRef{}
		for _, ref := range refs {
			byName[ref.Filename] = ref
		}
		require.Contains(byName, "photo.png")
		require.Contains(byName, "extra.txt")
		assert.Equal(parentWrites[0].StoragePath, byName["photo.png"].StoragePath)
		assert.Equal("image", byName["photo.png"].MediaType)
		assert.Equal(int64(640), byName["photo.png"].Width)
		assert.Equal(int64(480), byName["photo.png"].Height)
		assert.JSONEq(`{"camera":"test"}`, byName["photo.png"].Metadata)
		assert.NotEmpty(byName["extra.txt"].StoragePath)

		// Subsequent edit must succeed and keep both attachments.
		f.client.updateDraft = &gmail.Draft{ID: adopted.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
			ID: "post-adopt-edit", ThreadID: adopted.CurrentReceipt.ThreadID,
		}}
		_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, adopted, "revised after adopt")
		require.NoError(err)
		edited, err := f.store.GetGmailDraft(out.DraftID)
		require.NoError(err)
		assert.Equal(int64(3), edited.Revision)
		editedRaw, err := f.store.GetMessageRaw(edited.CurrentMessageID)
		require.NoError(err)
		editedParsed, err := msgmime.Parse(editedRaw)
		require.NoError(err)
		require.Len(editedParsed.Attachments, 2)
		assert.Contains(editedParsed.BodyText, "revised after adopt")
	})

	t.Run("synced_complete_added_attachment", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newGmailDraftTestFixture(t)
		parentRaw := testemail.NewMessage().From("sender@example.test").To(f.source.Identifier).Subject("Source topic").
			Body("Original text").WithAttachment("photo.png", "image/png", []byte("png-bytes")).CRLF().Bytes()
		parsedParent, err := msgmime.Parse(parentRaw)
		require.NoError(err)
		require.NoError(f.store.UpsertMessageRaw(f.parentID, parentRaw))
		parentWrites, err := gmailDraftAttachmentWrites(f.adapter.config, parsedParent.Attachments)
		require.NoError(err)
		require.NoError(f.store.UpsertAttachmentRecord(t.Context(), f.parentID, parentWrites[0]))
		maintenance, err := attachmentjobs.New(f.store, f.adapter.config.AttachmentsDir(), testLoggerValue(), true)
		require.NoError(err)
		t.Cleanup(func() { _ = maintenance.Close() })
		f.adapter.attachmentMaintenance = maintenance

		var events []api.CLIRunEvent
		require.NoError(f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
			"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10),
			"--to", "to@example.test", "--body", "note", "--json",
		}}, func(e api.CLIRunEvent) error { events = append(events, e); return nil }))
		var out gmailDraftReplyOutput
		require.NoError(json.Unmarshal([]byte(events[0].Data), &out))
		draft, err := f.store.GetGmailDraft(out.DraftID)
		require.NoError(err)

		modifiedForward, err := imaplib.BuildForward(imaplib.ForwardOptions{
			From: f.source.Identifier, To: []string{"to@example.test"},
			Subject: "Source topic", Body: "external note",
			QuotedHeader: "From: sender@example.test", QuotedText: "Original text",
			Attachments: []imaplib.ForwardAttachment{
				{Filename: "photo.png", ContentType: "image/png", Disposition: "attachment", Content: []byte("png-bytes")},
				{Filename: "extra.txt", ContentType: "text/plain", Disposition: "attachment", Content: []byte("added bytes")},
			},
		}, time.Now(), "")
		require.NoError(err)
		syncedWrites, err := gmailDraftAttachmentWrites(f.adapter.config, modifiedForward.Parsed.Attachments)
		require.NoError(err)
		require.Len(syncedWrites, 2)
		syncedWrites[1].Metadata = `{"synced":"keep"}`

		senderID, err := f.store.EnsureParticipant(f.source.Identifier, "", "example.test")
		require.NoError(err)
		convID, err := f.store.EnsureConversation(t.Context(), f.source.ID, draft.CurrentReceipt.ThreadID, modifiedForward.Parsed.Subject)
		require.NoError(err)
		syncedMessageID, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: f.source.ID, SourceMessageID: "external-complete-att",
				MessageType: store.MessageTypeEmail, ConversationID: convID,
				SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			},
			BodyText: sql.NullString{String: modifiedForward.Parsed.BodyText, Valid: true},
			RawMIME:  modifiedForward.Raw,
		})
		require.NoError(err)
		for _, w := range syncedWrites {
			require.NoError(f.store.UpsertAttachmentRecord(t.Context(), syncedMessageID, w))
		}

		freshDir := t.TempDir()
		f.adapter.config.Data.DataDir = freshDir
		f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
			ID: "external-complete-att", ThreadID: draft.CurrentReceipt.ThreadID, Raw: modifiedForward.Raw,
		}}
		_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "my edit")
		require.EqualError(err, "changed_externally")

		refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), syncedMessageID)
		require.NoError(err)
		require.Len(refs, 2)
		byName := map[string]store.AttachmentRef{}
		for _, ref := range refs {
			byName[ref.Filename] = ref
		}
		assert.JSONEq(`{"synced":"keep"}`, byName["extra.txt"].Metadata)
		entries, err := os.ReadDir(f.adapter.config.AttachmentsDir())
		if err == nil {
			assert.Empty(entries)
		} else {
			require.ErrorIs(err, os.ErrNotExist)
		}
	})

	t.Run("synced_non_forward_skipped", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newGmailDraftTestFixture(t)
		draft := f.seedDraft(t)
		externalRaw := gmailDraftTestRawWithAttachment("external-non-forward@example.test")
		parsedExternal, err := msgmime.Parse(externalRaw)
		require.NoError(err)
		syncedWrites, err := gmailDraftAttachmentWrites(f.adapter.config, parsedExternal.Attachments)
		require.NoError(err)
		require.Len(syncedWrites, 1)
		syncedWrites[0].Metadata = `{"synced":"keep"}`

		senderID, err := f.store.EnsureParticipant(f.source.Identifier, "", "example.test")
		require.NoError(err)
		syncedMessageID, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: f.source.ID, SourceMessageID: "external-non-forward",
				MessageType: store.MessageTypeEmail, ConversationID: f.conversationID,
				SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			},
			BodyText: sql.NullString{String: parsedExternal.BodyText, Valid: true},
			RawMIME:  externalRaw,
		})
		require.NoError(err)
		require.NoError(f.store.UpsertAttachmentRecord(t.Context(), syncedMessageID, syncedWrites[0]))

		freshDir := t.TempDir()
		f.adapter.config.Data.DataDir = freshDir
		f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
			ID: "external-non-forward", ThreadID: draft.CurrentReceipt.ThreadID, Raw: externalRaw,
		}}
		_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "my edit")
		require.EqualError(err, "changed_externally")

		refs, err := f.store.MessageMIMEAttachmentsContext(t.Context(), syncedMessageID)
		require.NoError(err)
		require.Len(refs, 1)
		assert.JSONEq(`{"synced":"keep"}`, refs[0].Metadata)
		entries, err := os.ReadDir(f.adapter.config.AttachmentsDir())
		if err == nil {
			assert.Empty(entries)
		} else {
			require.ErrorIs(err, os.ErrNotExist)
		}
	})
}
