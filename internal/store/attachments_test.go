package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMIMEAttachmentOccurrencesAndMissingSlots(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "attachment-refs@example.test")
	requirements.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "attachment-refs", "Attachment refs")
	requirements.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "attachment-refs-message")
	hash := strings.Repeat("a", 64)
	requirements.NoError(st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "report.txt", MIMEType: "text/plain", StoragePath: "aa/" + hash,
		ContentHash: hash, Size: 12, SourcePartKey: "mime:1", ContentID: "part@example.test",
		Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
		State: attachmentpolicy.StateStored,
	}))
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), messageID)
	requirements.NoError(err)
	requirements.Len(refs, 1)
	assertions.Equal("report.txt", refs[0].Filename)
	assertions.Equal("mime:1", refs[0].SourcePartKey)
	assertions.Equal(attachmentpolicy.StateStored, refs[0].State)
	assertions.Equal("part@example.test", refs[0].ContentID)
	requirements.NoError(st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "missing.txt", MIMEType: "text/plain", SourcePartKey: "mime:2",
		State: attachmentpolicy.StateFailed, SkipReason: attachmentpolicy.SkipSourceUnavailable,
	}))
	missing, err := st.MissingMIMEAttachmentSlotsContext(t.Context(), messageID)
	requirements.NoError(err)
	assertions.Equal(map[string]bool{"mime:2": true}, missing, "only an existing slot without bytes can be repaired")
}

func persistedProviderRef(ref store.AttachmentRef) store.AttachmentRef {
	if ref.Role == "" {
		ref.Role = store.AttachmentRoleUnknown
	}
	if ref.RoleSource == "" {
		ref.RoleSource = store.AttachmentRoleSourceUnknown
	}
	if ref.SourcePartKey == "" {
		ref.SourcePartKey = ref.SourceAttachmentID
	}
	return ref
}

func TestListDiscordPendingAttachmentMessagesManyDownloadedUsesSingleQuery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "source-many-downloaded")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "channel-many", "channel", "many")
	require.NoError(err)
	contentHash := strings.Repeat("a1", 32)
	for i := range 24 {
		messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "downloaded-"+string(rune('a'+i)))
		refHash := contentHash[:62] + string("0123456789abcdef"[i%16]) + string("0123456789abcdef"[(i+1)%16])
		require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
			StoragePath: refHash[:2] + "/" + refHash, ContentHash: refHash,
			SourceAttachmentID: "discord:file-" + string(rune('a'+i)),
		}}))
	}

	logs := storetest.CaptureQueryLogs(t)
	pending, err := st.ListDiscordPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Empty(pending)
	assert.Equal(1, strings.Count(logs.String(), `"kind":"query"`),
		"pending scan must use one query regardless of message count")
}

func TestListDiscordPendingAttachmentMessagesGroupsScopesAndOrders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "source-target")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "channel-target", "channel", "target")
	require.NoError(err)
	otherSource, err := st.GetOrCreateSource("discord", "source-other")
	require.NoError(err)
	otherConversationID, err := st.EnsureConversationWithType(otherSource.ID, "channel-other", "channel", "other")
	require.NoError(err)

	firstPendingID := insertStoreTestMessage(t, st, source.ID, conversationID, "pending-first")
	mixedPendingID := insertStoreTestMessage(t, st, source.ID, conversationID, "pending-mixed")
	beeperOnlyID := insertStoreTestMessage(t, st, source.ID, conversationID, "beeper-only")
	otherPendingID := insertStoreTestMessage(t, st, otherSource.ID, otherConversationID, "other-pending")

	firstHash := strings.Repeat("b2", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(firstPendingID, []store.AttachmentRef{{
		StoragePath: "discord:pending:first", SourceAttachmentID: "discord:first",
	}}))
	require.NoError(st.ReplaceMessageDiscordAttachments(mixedPendingID, []store.AttachmentRef{
		{
			StoragePath: firstHash[:2] + "/" + firstHash, ContentHash: firstHash,
			SourceAttachmentID: "discord:mixed-downloaded-1",
		},
		{
			StoragePath: firstHash[:2] + "/" + firstHash, ContentHash: firstHash,
			SourceAttachmentID: "discord:mixed-downloaded-2",
		},
		{
			StoragePath:        "https://cdn.discordapp.com/attachments/1/2/pending.bin",
			SourceAttachmentID: "discord:mixed-pending",
		},
	}))
	require.NoError(st.ReplaceMessageBeeperAttachments(beeperOnlyID, []store.AttachmentRef{{
		StoragePath: "beeper:pending", SourceAttachmentID: "beeper:only",
	}}))
	require.NoError(st.ReplaceMessageDiscordAttachments(otherPendingID, []store.AttachmentRef{{
		StoragePath: "discord:pending:other", SourceAttachmentID: "discord:other",
	}}))

	pending, err := st.ListDiscordPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Equal([]store.DiscordPendingAttachmentMessage{
		{MessageID: firstPendingID, ConversationID: conversationID, SourceMessageID: "pending-first", ChatID: "channel-target"},
		{MessageID: mixedPendingID, ConversationID: conversationID, SourceMessageID: "pending-mixed", ChatID: "channel-target"},
	}, pending)
}

func TestListDiscordAttachmentMessagesIncludesCompletedAndPendingInOneQuery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "source-all-attachments")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "channel-all", "channel", "all")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET participant_count = 12 WHERE id = ?`), conversationID)
	require.NoError(err)
	completedID := insertStoreTestMessage(t, st, source.ID, conversationID, "completed")
	pendingID := insertStoreTestMessage(t, st, source.ID, conversationID, "pending")
	beeperOnlyID := insertStoreTestMessage(t, st, source.ID, conversationID, "beeper-only")
	otherSource, err := st.GetOrCreateSource("discord", "other-all-attachments")
	require.NoError(err)
	otherConversationID, err := st.EnsureConversationWithType(otherSource.ID, "channel-other", "channel", "other")
	require.NoError(err)
	otherID := insertStoreTestMessage(t, st, otherSource.ID, otherConversationID, "other")

	hash := strings.Repeat("c3", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(completedID, []store.AttachmentRef{{
		StoragePath: hash[:2] + "/" + hash, ContentHash: hash, SourceAttachmentID: "discord:completed",
	}}))
	require.NoError(st.ReplaceMessageDiscordAttachments(pendingID, []store.AttachmentRef{{
		StoragePath: "discord:pending:pending", SourceAttachmentID: "discord:pending",
	}}))
	require.NoError(st.ReplaceMessageBeeperAttachments(beeperOnlyID, []store.AttachmentRef{{
		StoragePath: "beeper:pending", SourceAttachmentID: "beeper:only",
	}}))
	require.NoError(st.ReplaceMessageDiscordAttachments(otherID, []store.AttachmentRef{{
		StoragePath: "discord:pending:other", SourceAttachmentID: "discord:other",
	}}))

	logs := storetest.CaptureQueryLogs(t)
	items, err := st.ListDiscordAttachmentMessages(t.Context(), source.ID)
	require.NoError(err)
	assert.Equal([]store.DiscordPendingAttachmentMessage{
		{MessageID: completedID, ConversationID: conversationID, SourceMessageID: "completed", ChatID: "channel-all", ConversationType: "channel", ParticipantCount: 12},
		{MessageID: pendingID, ConversationID: conversationID, SourceMessageID: "pending", ChatID: "channel-all", ConversationType: "channel", ParticipantCount: 12},
	}, items)
	assert.Equal(1, strings.Count(logs.String(), `"kind":"query"`), "all-attachment scan must use one query")
}

func TestProviderAttachmentReplacementChecksSyncSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	id := f.CreateMessage("other-source")
	other, err := f.Store.GetOrCreateSource("slack", "other")
	require.NoError(err)
	run, err := f.Store.StartSync(other.ID, "full")
	require.NoError(err)
	scoped := f.Store.ScopedToSync(other.ID, run)
	for prefix, replace := range map[string]func(int64, []store.AttachmentRef) error{
		"beeper:":  scoped.ReplaceMessageBeeperAttachments,
		"discord:": scoped.ReplaceMessageDiscordAttachments,
		"slack:":   scoped.ReplaceMessageSlackAttachments,
	} {
		err := replace(id, []store.AttachmentRef{{SourceAttachmentID: prefix + "1", StoragePath: "pending"}})
		require.ErrorContains(err, "is scoped to source")
	}
	msg, err := f.Store.GetMessageContext(t.Context(), id)
	require.NoError(err)
	require.Empty(msg.Attachments)
	require.False(msg.HasAttachments)
}

func TestReplaceMessageDiscordAttachmentsPreservesDuplicateContentSourceIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "123456789012345678")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "234567890123456789", "channel", "general",
	)
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "345678901234567890")

	contentHash := strings.Repeat("ab", 32)
	storagePath := contentHash[:2] + "/" + contentHash
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{
		{
			Filename: "first.bin", MimeType: "application/octet-stream",
			StoragePath: storagePath, ContentHash: contentHash, Size: 12,
			SourceAttachmentID: "discord:attachment-1",
		},
		{
			Filename: "second.bin", MimeType: "application/x-second",
			StoragePath: storagePath, ContentHash: contentHash, Size: 12,
			SourceAttachmentID: "discord:attachment-2",
		},
	}))

	got, err := st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	require.Len(got, 2)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT attachment_count FROM messages WHERE id = ?`), messageID).Scan(&count))
	assert.Equal(2, count, "count occurrences even when their bytes match")
	assert.Equal("first.bin", got["discord:attachment-1"].Filename)
	assert.Equal("second.bin", got["discord:attachment-2"].Filename)
	assert.Equal(storagePath, got["discord:attachment-1"].StoragePath)
	assert.Equal(storagePath, got["discord:attachment-2"].StoragePath)
	assert.Equal(contentHash, got["discord:attachment-1"].ContentHash)
	assert.Equal(contentHash, got["discord:attachment-2"].ContentHash)

	message, err := st.GetMessage(messageID)
	require.NoError(err)
	require.Len(message.Attachments, 2)
	assert.Equal(contentHash, message.Attachments[0].ContentHash)
	assert.Equal(contentHash, message.Attachments[1].ContentHash)

	pending, err := st.ListDiscordPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Empty(pending, "hashless aliases of trusted local CAS paths are downloaded")

	remaining := got["discord:attachment-2"]
	var storedHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(content_hash, '') FROM attachments
		WHERE message_id = ? AND source_attachment_id = ?
	`), messageID, "discord:attachment-2").Scan(&storedHash))
	assert.Equal(contentHash, storedHash,
		"source-part identity permits duplicate occurrences to retain their canonical hash")
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{remaining}))
	got, err = st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	require.Len(got, 1)
	assert.Equal(contentHash, got["discord:attachment-2"].ContentHash)
}

func TestReplaceMessageDiscordAttachmentsPersistsEmptyURLMarker(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "123456789012345678")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "234567890123456789", "channel", "general",
	)
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "345678901234567890")

	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		Filename: "unavailable.bin", MimeType: "application/octet-stream", Size: 42,
		SourceAttachmentID: "discord:attachment-empty",
	}}))

	got, err := st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	assert.Equal(map[string]store.AttachmentRef{
		"discord:attachment-empty": persistedProviderRef(store.AttachmentRef{
			Filename: "unavailable.bin", MimeType: "application/octet-stream", Size: 42,
			StoragePath: "discord:pending:attachment-empty", SourceAttachmentID: "discord:attachment-empty",
		}),
	}, got)
	pending, err := st.ListDiscordPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Equal([]store.DiscordPendingAttachmentMessage{{
		MessageID: messageID, ConversationID: conversationID, SourceMessageID: "345678901234567890", ChatID: "234567890123456789",
	}}, pending)
}

func TestIsDiscordAttachmentDownloadedRequiresTrustedCASPath(t *testing.T) {
	contentHash := strings.Repeat("ef", 32)
	localPath := contentHash[:2] + "/" + contentHash
	tests := []struct {
		name string
		ref  store.AttachmentRef
		want bool
	}{
		{name: "hashed local CAS row", ref: store.AttachmentRef{StoragePath: localPath, ContentHash: contentHash}, want: true},
		{name: "hashless local duplicate alias", ref: store.AttachmentRef{StoragePath: localPath}, want: true},
		{name: "source URL with hash", ref: store.AttachmentRef{StoragePath: "https://cdn.discordapp.com/attachments/1/2/file.bin", ContentHash: contentHash}},
		{name: "provider pending sentinel", ref: store.AttachmentRef{StoragePath: "discord:pending:2"}},
		{name: "mismatched hash and path", ref: store.AttachmentRef{StoragePath: localPath, ContentHash: strings.Repeat("ab", 32)}},
		{name: "malformed local path", ref: store.AttachmentRef{StoragePath: "../" + contentHash}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, store.IsDiscordAttachmentDownloaded(tt.ref))
		})
	}
}

func TestBeeperHashlessLocalPathRemainsPending(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "synthetic-account")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat-1", "chat", "synthetic chat")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "message-1")
	contentHash := strings.Repeat("ef", 32)
	require.NoError(st.ReplaceMessageBeeperAttachments(messageID, []store.AttachmentRef{{
		StoragePath: contentHash[:2] + "/" + contentHash, SourceAttachmentID: "beeper:asset-1",
	}}))

	pending, err := st.ListBeeperPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Equal([]store.BeeperPendingAttachmentMessage{{
		MessageID: messageID, ConversationID: conversationID, SourceMessageID: "message-1", ChatID: "chat-1",
	}}, pending)

	refs, err := st.MessageBeeperAttachments(t.Context(), messageID)
	require.NoError(err)
	assert.Empty(refs["beeper:asset-1"].ContentHash)
	message, err := st.GetMessage(messageID)
	require.NoError(err)
	require.Len(message.Attachments, 1)
	assert.Empty(message.Attachments[0].ContentHash)
}

func TestBeeperUnavailableAttachmentIsNeverRetried(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "synthetic-account")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat-1", "direct_chat", "synthetic chat")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "message-1")
	require.NoError(st.ReplaceMessageBeeperAttachments(messageID, []store.AttachmentRef{{
		StoragePath: "mxc://example.test/expired", SourceAttachmentID: "beeper:mxc://example.test/expired",
		State: attachmentpolicy.StateUnavailable, SkipReason: attachmentpolicy.SkipSourceUnavailable,
	}}))

	retryable, err := st.ListBeeperRetryableAttachmentMessages(t.Context(), source.ID, attachmentpolicy.Policy{})
	require.NoError(err)
	assert.Empty(retryable)
	pending, err := st.ListBeeperPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Empty(pending)

	result, err := st.ApplyBeeperRetryableAttachmentPolicy(
		t.Context(), source.ID, attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeNone})
	require.NoError(err)
	assert.Zero(result.NewlySkipped)
	assert.False(result.HasExcluded)
	refs, err := st.MessageBeeperAttachments(t.Context(), messageID)
	require.NoError(err)
	ref := refs["beeper:mxc://example.test/expired"]
	assert.Equal(attachmentpolicy.StateUnavailable, ref.State)
	assert.Equal(attachmentpolicy.SkipSourceUnavailable, ref.SkipReason)
}

func TestSlackAliasRowsServeHashesThroughMessageAPI(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "C01", "channel", "general")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "C01:1.000100")

	// Two Slack source parts may retain the same canonical content hash.
	contentHash := strings.Repeat("ab", 32)
	casPath := contentHash[:2] + "/" + contentHash
	require.NoError(st.ReplaceMessageSlackAttachments(messageID, []store.AttachmentRef{
		{Filename: "a.png", StoragePath: casPath, ContentHash: contentHash, SourceAttachmentID: "slack:F1", MediaType: "image"},
		{Filename: "copy.png", StoragePath: casPath, ContentHash: contentHash, SourceAttachmentID: "slack:F2", MediaType: "image"},
	}))

	// The message-detail API must serve both occurrences as accessible.
	message, err := st.GetMessage(messageID)
	require.NoError(err)
	require.Len(message.Attachments, 2)
	for _, att := range message.Attachments {
		assert.Equal(contentHash, att.ContentHash,
			"a duplicate-byte Slack occurrence must stay accessible through the API (%s)", att.Filename)
		assert.Empty(att.URL)
	}
	retryable, err := st.ListSlackRetryableAttachmentMessages(source.ID, attachmentpolicy.Policy{})
	require.NoError(err)
	assert.Empty(retryable, "a hashless canonical CAS alias is already downloaded")
}

func TestReplaceAndListMessageDiscordAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "123456789012345678")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "234567890123456789", "channel", "general",
	)
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "345678901234567890")

	beeperRef := store.AttachmentRef{
		Filename:           "beeper.jpg",
		MimeType:           "image/jpeg",
		StoragePath:        "be/eper",
		ContentHash:        "beeper-hash",
		Size:               12,
		SourceAttachmentID: "beeper:asset-1",
	}
	require.NoError(st.ReplaceMessageBeeperAttachments(messageID, []store.AttachmentRef{beeperRef}))

	want := map[string]store.AttachmentRef{
		"discord:attachment-1": {
			Filename:           "image.png",
			MimeType:           "image/png",
			StoragePath:        "ab/abcdef",
			ContentHash:        "abcdef",
			Size:               4096,
			SourceAttachmentID: "discord:attachment-1",
			MediaType:          "image",
			Width:              640,
			Height:             480,
			Metadata:           `{"source_url":"https://example.com/post/1"}`,
		},
		"discord:attachment-2": {
			Filename:           "later.bin",
			MimeType:           "application/octet-stream",
			StoragePath:        "https://cdn.discordapp.com/attachments/1/2/later.bin",
			Size:               8192,
			SourceAttachmentID: "discord:attachment-2",
		},
	}
	for key, ref := range want {
		want[key] = persistedProviderRef(ref)
	}
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{
		want["discord:attachment-1"],
		want["discord:attachment-2"],
	}))

	got, err := st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	assert.JSONEq(want["discord:attachment-1"].Metadata, got["discord:attachment-1"].Metadata)
	wantMetadata := want["discord:attachment-1"]
	wantMetadata.Metadata = got["discord:attachment-1"].Metadata
	want["discord:attachment-1"] = wantMetadata
	assert.Equal(want, got)

	keep := want["discord:attachment-2"]
	keep.StoragePath = "https://cdn.discordapp.com/attachments/1/2/refreshed.bin"
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{keep}))
	got, err = st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	assert.Equal(map[string]store.AttachmentRef{keep.SourceAttachmentID: keep}, got)

	beeperGot, err := st.MessageBeeperAttachments(t.Context(), messageID)
	require.NoError(err)
	assert.Equal(map[string]store.AttachmentRef{
		beeperRef.SourceAttachmentID: persistedProviderRef(beeperRef),
	}, beeperGot)
}

func TestListDiscordPendingAttachmentMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "123456789012345678")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "234567890123456789", "channel", "general",
	)
	require.NoError(err)
	pendingMessageID := insertStoreTestMessage(t, st, source.ID, conversationID, "345678901234567890")
	downloadedMessageID := insertStoreTestMessage(t, st, source.ID, conversationID, "345678901234567891")
	downloadedHash := strings.Repeat("cd", 32)

	require.NoError(st.ReplaceMessageDiscordAttachments(pendingMessageID, []store.AttachmentRef{{
		StoragePath:        "https://cdn.discordapp.com/attachments/1/2/pending.bin",
		SourceAttachmentID: "discord:pending",
	}}))
	require.NoError(st.ReplaceMessageDiscordAttachments(downloadedMessageID, []store.AttachmentRef{{
		StoragePath:        downloadedHash[:2] + "/" + downloadedHash,
		ContentHash:        downloadedHash,
		SourceAttachmentID: "discord:downloaded",
	}}))
	require.NoError(st.ReplaceMessageBeeperAttachments(downloadedMessageID, []store.AttachmentRef{{
		StoragePath:        "https://example.com/beeper-pending.bin",
		SourceAttachmentID: "beeper:pending",
	}}))

	otherSource, err := st.GetOrCreateSource("discord", "999999999999999999")
	require.NoError(err)
	otherConversationID, err := st.EnsureConversationWithType(
		otherSource.ID, "888888888888888888", "channel", "other",
	)
	require.NoError(err)
	otherMessageID := insertStoreTestMessage(t, st, otherSource.ID, otherConversationID, "777777777777777777")
	require.NoError(st.ReplaceMessageDiscordAttachments(otherMessageID, []store.AttachmentRef{{
		StoragePath:        "https://cdn.discordapp.com/attachments/9/8/pending.bin",
		SourceAttachmentID: "discord:other-pending",
	}}))

	items, err := st.ListDiscordPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Equal([]store.DiscordPendingAttachmentMessage{{
		MessageID:       pendingMessageID,
		ConversationID:  conversationID,
		SourceMessageID: "345678901234567890",
		ChatID:          "234567890123456789",
	}}, items)

	beeperItems, err := st.ListBeeperPendingAttachmentMessages(source.ID)
	require.NoError(err)
	assert.Equal([]store.BeeperPendingAttachmentMessage{{
		MessageID:       downloadedMessageID,
		ConversationID:  conversationID,
		SourceMessageID: "345678901234567891",
		ChatID:          "234567890123456789",
	}}, beeperItems)
}

func TestSetDiscordAttachmentMetadataPreservesMediaState(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "metadata-source")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "metadata-channel", "channel", "metadata")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "metadata-message")
	hash := strings.Repeat("a", 64)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{
		{
			Filename: "voice.ogg", MimeType: "audio/ogg", StoragePath: hash[:2] + "/" + hash,
			ContentHash: hash, Size: 42, SourceAttachmentID: "discord:keep",
		},
		{SourceAttachmentID: "discord:stale", StoragePath: "discord:pending:stale"},
	}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE attachments
		SET attachment_role = ?, role_source = ?, attachment_state = ?,
		    attachment_skip_reason = ?, source_part_key = ?
		WHERE message_id = ? AND source_attachment_id = ?
	`), string(store.AttachmentRoleStandalone), string(store.AttachmentRoleSourceProviderExplicit),
		string(attachmentpolicy.StateStored), "", "part-keep", messageID, "discord:keep")
	require.NoError(err)
	_, err = st.SetDiscordAttachmentMetadata(messageID, map[string]string{
		"discord:keep":  `{"discord":{"waveform":"old"}}`,
		"discord:stale": `{"discord":{}}`,
	})
	require.NoError(err)

	type snapshot struct {
		storagePath, contentHash, role, roleSource, state, skipReason, sourcePartKey, metadata string
		size                                                                                   int64
	}
	read := func(id string) snapshot {
		var got snapshot
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT storage_path, COALESCE(content_hash, ''), size, attachment_role,
			       role_source, COALESCE(attachment_state, ''), COALESCE(attachment_skip_reason, ''),
			       COALESCE(source_part_key, ''), COALESCE(CAST(attachment_metadata AS TEXT), '')
			FROM attachments WHERE message_id = ? AND source_attachment_id = ?
		`), messageID, id).Scan(&got.storagePath, &got.contentHash, &got.size, &got.role,
			&got.roleSource, &got.state, &got.skipReason, &got.sourcePartKey, &got.metadata))
		return got
	}
	before := read("discord:keep")
	changed, err := st.SetDiscordAttachmentMetadata(messageID, map[string]string{
		"discord:keep": `{"discord":{"waveform":"new"}}`,
	})
	require.NoError(err)
	assert.Equal(int64(2), changed)
	after := read("discord:keep")
	assert.Equal(before.storagePath, after.storagePath)
	assert.Equal(before.contentHash, after.contentHash)
	assert.Equal(before.size, after.size)
	assert.Equal(before.role, after.role)
	assert.Equal(before.roleSource, after.roleSource)
	assert.Equal(before.state, after.state)
	assert.Equal(before.skipReason, after.skipReason)
	assert.Equal(before.sourcePartKey, after.sourcePartKey)
	assert.JSONEq(`{"discord":{"waveform":"new"}}`, after.metadata)
	assert.Empty(read("discord:stale").metadata)

	changed, err = st.SetDiscordAttachmentMetadata(messageID, map[string]string{
		"discord:keep": `{"discord":{"waveform":"new"}}`,
	})
	require.NoError(err)
	assert.Equal(int64(0), changed)
}

func TestInlineRetryableMediaFailsClosedOnUnknownRoster(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("inline", "api.inline.chat:user:42")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat:123", "group_chat", "Example group")
	require.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "chat:123:message:7")
	refs := []store.AttachmentRef{{SourceAttachmentID: "inline:photo:70", Filename: "example.jpg", MediaType: "image",
		StoragePath: "inline:pending:photo:70",
		State:       attachmentpolicy.StateSkipped, SkipReason: attachmentpolicy.SkipParticipantThreshold}}
	require.NoError(st.ReplaceMessageInlineProviderAttachments(messageID, refs))
	stored, err := st.MessageInlineProviderAttachments(t.Context(), messageID)
	require.NoError(err)
	require.Contains(stored, "inline:photo:70")
	assert.Equal(refs[0].SkipReason, stored["inline:photo:70"].SkipReason)
	blocked, err := st.ListInlineProviderRetryableAttachmentMessages(t.Context(), source.ID, attachmentpolicy.Policy{MaxParticipants: 20})
	require.NoError(err)
	assert.Empty(blocked, "observed senders cannot stand in for a complete effective roster")
	allowed, err := st.ListInlineProviderRetryableAttachmentMessages(t.Context(), source.ID, attachmentpolicy.Policy{})
	require.NoError(err)
	require.Len(allowed, 1)
	assert.Equal(messageID, allowed[0].MessageID)
	assert.Equal("chat:123", allowed[0].ChatID)
}

func TestInlineAttachmentReplacementRecomputesStatsAndPreservesOtherOccurrences(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("inline", "api.inline.chat:user:42")
	requires.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "chat:1", "direct_chat", "Synthetic chat")
	requires.NoError(err)
	messageID := insertStoreTestMessage(t, st, source.ID, conversationID, "chat:1:message:1")
	requires.NoError(st.UpsertAttachment(t.Context(), messageID, "legacy.txt", "text/plain", "legacy:1", "", 1))
	var has bool
	var count int
	requires.NoError(st.ReplaceMessageInlineProviderAttachments(messageID, []store.AttachmentRef{{
		SourceAttachmentID: "inline:document:1", StoragePath: "inline:pending:document:1", State: attachmentpolicy.StatePending,
	}}))
	requires.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT has_attachments, attachment_count FROM messages WHERE id = ?`), messageID).Scan(&has, &count))
	assertions.True(has)
	assertions.Equal(2, count)
	requires.NoError(st.ReplaceMessageInlineProviderAttachments(messageID, nil))
	requires.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT has_attachments, attachment_count FROM messages WHERE id = ?`), messageID).Scan(&has, &count))
	assertions.True(has)
	assertions.Equal(1, count)
	refs, err := st.MessageInlineProviderAttachments(t.Context(), messageID)
	requires.NoError(err)
	assertions.Empty(refs)
}
