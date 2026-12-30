package store_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersistIMAPDraft(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "imap://alice@example.com:143")
	requirements.NoError(err)
	initialStates := []store.IMAPFolderState{
		{Mailbox: "INBOX", UIDValidity: 101, UIDNext: 900, HighestModSeq: 1 << 40},
		{Mailbox: "Drafts*2026", UIDValidity: 6, UIDNext: 41, HighestModSeq: 1 << 41},
		{Mailbox: "Archive", UIDValidity: 8, UIDNext: 77, HighestModSeq: 1 << 42},
	}
	requirements.NoError(st.UpsertIMAPFolderStates(source.ID, initialStates))
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-666", "Thread")
	requirements.NoError(err)
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts*2026", UIDValidity: 7, UID: 42}
	build := func(ids []int64) *store.MessagePersistData {
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
				ConversationID: conversationID, MessageType: store.MessageTypeEmail,
				SenderID:        sql.NullInt64{Int64: ids[0], Valid: true},
				RFC822MessageID: sql.NullString{String: fmt.Sprintf("draft-%d@example.com", receipt.UIDValidity), Valid: true},
				Subject:         sql.NullString{String: "Re: Thread", Valid: true},
				ArchivedAt:      time.Now(), SizeEstimate: 10,
			},
			BodyText: sql.NullString{String: "draft body", Valid: true},
			RawMIME:  fmt.Appendf(nil, "From: alice@example.com\r\n\r\n draft body epoch %d\r\n", receipt.UIDValidity),
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: []int64{ids[0]}, EmailAddresses: []string{"alice@example.com"}},
				{Type: "to", ParticipantIDs: []int64{ids[1]}, EmailAddresses: []string{"user@example.com"}},
			},
		}
	}
	participants := []store.ParticipantPersistData{
		{EmailAddress: "alice@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	draft, err := st.PersistIMAPDraftContext(t.Context(), receipt, participants, build)
	requirements.NoError(err)
	id := draft.CurrentMessageID
	assertions.Positive(id)
	var draftMembershipCount, cursorCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM imap_message_memberships WHERE message_id = ?`), id).Scan(&draftMembershipCount))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM imap_folder_state WHERE source_id = ?`), source.ID).Scan(&cursorCount))
	assertions.Equal(1, draftMembershipCount)
	assertions.Equal(len(initialStates), cursorCount)
	states, err := st.GetIMAPFolderStates(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.ElementsMatch(initialStates, states)
	raw, err := st.GetMessageRaw(id)
	requirements.NoError(err)
	assertions.Contains(string(raw), "draft body")
	requirements.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []store.IMAPMailboxDelta{{
		Mailbox: "Drafts*2026",
		State:   store.IMAPFolderState{Mailbox: "Drafts*2026", UIDValidity: 7, UIDNext: 43, HighestModSeq: 11},
		Memberships: []store.IMAPMembershipObservation{{
			Mailbox: "Drafts*2026", UIDValidity: 7, UID: 42,
			SourceMessageID: store.IMAPDraftSourceMessageID(receipt), Flags: []string{"\\Draft"},
		}},
	}}))
	var reconciledID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_id FROM imap_message_memberships
		WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?
	`), source.ID, receipt.Mailbox, receipt.UIDValidity, receipt.UID).Scan(&reconciledID))
	assertions.Equal(id, reconciledID)

	_, err = st.PersistIMAPDraftContext(t.Context(), receipt, nil, build)
	requirements.ErrorContains(err, "source_key_conflict")
	states, err = st.GetIMAPFolderStates(t.Context(), source.ID)
	requirements.NoError(err)
	receipt.UIDValidity++
	// A failed insert must also roll back the old message's rekey.
	_, err = st.PersistIMAPDraftContext(t.Context(), receipt, nil, func([]int64) *store.MessagePersistData { return nil })
	requirements.ErrorContains(err, "persist message requires a message")
	oldSourceID, err := st.GetMessageSourceID(t.Context(), id)
	requirements.NoError(err)
	assertions.Equal(store.IMAPDraftSourceMessageID(receipt), oldSourceID)

	newDraft, err := st.PersistIMAPDraftContext(t.Context(), receipt, participants, build)
	requirements.NoError(err)
	newID := newDraft.CurrentMessageID
	assertions.NotEqual(id, newID)
	oldRaw, err := st.GetMessageRaw(id)
	requirements.NoError(err)
	assertions.Equal(raw, oldRaw)
	newRaw, err := st.GetMessageRaw(newID)
	requirements.NoError(err)
	assertions.Contains(string(newRaw), "draft body epoch 8")
	oldSourceID, err = st.GetMessageSourceID(t.Context(), id)
	requirements.NoError(err)
	assertions.Equal(fmt.Sprintf("msgvault-invalidated:%d", id), oldSourceID)
	unchangedStates, err := st.GetIMAPFolderStates(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.ElementsMatch(states, unchangedStates)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_id FROM imap_message_memberships
		WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?
	`), source.ID, receipt.Mailbox, receipt.UIDValidity, receipt.UID).Scan(&reconciledID))
	assertions.Equal(newID, reconciledID)

	// The next sync retires the old epoch without replacing the new draft.
	requirements.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []store.IMAPMailboxDelta{{
		Mailbox: receipt.Mailbox, Reset: true,
		State: store.IMAPFolderState{Mailbox: receipt.Mailbox, UIDValidity: receipt.UIDValidity, UIDNext: receipt.UID + 1},
		Memberships: []store.IMAPMembershipObservation{{
			UID: receipt.UID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt), Flags: []string{"\\Draft"},
		}},
	}}))
	assertions.True(messageTombstoned(t, st, id))
	assertions.False(messageTombstoned(t, st, newID))
	assertions.Equal(1, membershipCount(t, st, source.ID))
	var messageCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, store.IMAPDraftSourceMessageID(receipt)).Scan(&messageCount))
	assertions.Equal(1, messageCount)
}

func TestPersistIMAPDraftAttachmentsAtomic(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "imap://draft-attachments@example.test:143")
	requirements.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "draft-attachments", "Attachments")
	requirements.NoError(err)
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts", UIDValidity: 4, UID: 8}
	participants := []store.ParticipantPersistData{
		{EmailAddress: "sender@example.test", Domain: "example.test"},
		{EmailAddress: "recipient@example.test", Domain: "example.test"},
	}
	contentHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	raw := []byte("From: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody\r\n")
	build := func(ids []int64) *store.MessagePersistData {
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
				ConversationID: conversationID, MessageType: store.MessageTypeEmail,
				SenderID:   sql.NullInt64{Int64: ids[0], Valid: true},
				ArchivedAt: time.Now(), SizeEstimate: int64(len(raw)),
			},
			BodyText: sql.NullString{String: "body", Valid: true}, RawMIME: raw,
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: []int64{ids[0]}, EmailAddresses: []string{"sender@example.test"}},
				{Type: "to", ParticipantIDs: []int64{ids[1]}, EmailAddresses: []string{"recipient@example.test"}},
			},
			MIMEAttachmentReplacement: &[]store.AttachmentWrite{{
				Filename: "forwarded.txt", MIMEType: "text/plain", ContentHash: contentHash,
				Size: 7, Role: store.AttachmentRoleStandalone,
				RoleSource:    store.AttachmentRoleSourceMIMEDisposition,
				SourcePartKey: "mime:forwarded", State: attachmentpolicy.StateStored,
			}},
		}
	}
	draft, err := st.PersistIMAPDraftContext(t.Context(), receipt, participants, build)
	requirements.NoError(err)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), draft.CurrentMessageID)
	requirements.NoError(err)
	requirements.Len(refs, 1)
	assertions.Equal("forwarded.txt", refs[0].Filename)
	assertions.Equal(contentHash, refs[0].ContentHash)
	var hasAttachments bool
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT has_attachments FROM messages WHERE id = ?"), draft.CurrentMessageID).Scan(&hasAttachments))
	assertions.True(hasAttachments)
}

func TestPersistIMAPDraftAttachmentsRollsBackAfterAttachmentFailure(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "imap://draft-attachments-rollback@example.test:143")
	requirements.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "draft-attachments-rollback", "Attachments rollback")
	requirements.NoError(err)
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts", UIDValidity: 5, UID: 9}
	participants := []store.ParticipantPersistData{
		{EmailAddress: "sender@example.test", Domain: "example.test"},
		{EmailAddress: "recipient@example.test", Domain: "example.test"},
	}
	validHash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	invalid := store.AttachmentWrite{
		Filename: "second.txt", MIMEType: "text/plain", ContentHash: validHash, Size: 7,
		Role: store.AttachmentRole("invalid"), RoleSource: store.AttachmentRoleSourceMIMEDisposition,
		SourcePartKey: "mime:second", State: attachmentpolicy.StateStored,
	}
	raw := []byte("From: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody\r\n")
	_, err = st.PersistIMAPDraftContext(t.Context(), receipt, participants, func(ids []int64) *store.MessagePersistData {
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
				ConversationID: conversationID, MessageType: store.MessageTypeEmail,
				SenderID: sql.NullInt64{Int64: ids[0], Valid: true},
			},
			BodyText: sql.NullString{String: "body", Valid: true}, RawMIME: raw,
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: []int64{ids[0]}, EmailAddresses: []string{"sender@example.test"}},
				{Type: "to", ParticipantIDs: []int64{ids[1]}, EmailAddresses: []string{"recipient@example.test"}},
			},
			MIMEAttachmentReplacement: &[]store.AttachmentWrite{
				{Filename: "first.txt", MIMEType: "text/plain", ContentHash: validHash, Size: 7,
					Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
					SourcePartKey: "mime:first", State: attachmentpolicy.StateStored},
				invalid,
			},
		}
	})
	requirements.ErrorContains(err, "invalid attachment role")
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), source.ID).Scan(&count))
	assertions.Zero(count)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM imap_message_memberships WHERE source_id = ?"), source.ID).Scan(&count))
	assertions.Zero(count)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM imap_drafts WHERE source_id = ?"), source.ID).Scan(&count))
	assertions.Zero(count)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments").Scan(&count))
	assertions.Zero(count)
}
