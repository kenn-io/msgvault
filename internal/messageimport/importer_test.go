package messageimport

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImporterCreatesMessageAndSyncRun(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	sourceHookCalls := 0
	var cacheLabels []string
	importer := NewImporter(st, Hooks{
		AfterSourceSetup: func() error {
			sourceHookCalls++
			return nil
		},
		RefreshCache: func(_ context.Context, label string) error {
			cacheLabels = append(cacheLabels, label)
			return nil
		},
	})

	result, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)

	assert.Equal(StatusCreated, result.Status)
	assert.Equal("entry-42", result.SourceMessageID)
	assert.NotZero(result.SourceID)
	assert.NotZero(result.MessageID)
	assert.Equal(1, sourceHookCalls)
	assert.Equal([]string{"message_import:feeds"}, cacheLabels)

	var sourceType, identifier, displayName string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT source_type, identifier, display_name FROM sources WHERE id = ?
	`), result.SourceID).Scan(&sourceType, &identifier, &displayName))
	assert.Equal(SourceType, sourceType)
	assert.Equal("feeds", identifier)
	assert.Equal("Feeds", displayName)

	identities, err := st.ListAccountIdentities(result.SourceID)
	require.NoError(err)
	require.Len(identities, 1)
	assert.Equal("user@example.com", identities[0].Address)

	var (
		messageType, sourceMessageID, subject, snippet string
		sentAt                                         time.Time
		isFromMe                                       bool
		senderName                                     sql.NullString
		identifierType, identifierValue                string
		conversationType, conversationKey, convTitle   string
		bodyText, rawFormat, metadataJSON              string
		bodyHTML                                       sql.NullString
		messageCount                                   int
	)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.message_type, m.source_message_id, m.subject, m.snippet, m.sent_at, m.is_from_me,
		       p.display_name, pi.identifier_type, pi.identifier_value,
		       c.conversation_type, c.source_conversation_id, c.title, c.message_count,
		       mb.body_text, mb.body_html, mr.raw_format, m.metadata
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN participants p ON p.id = m.sender_id
		JOIN participant_identifiers pi ON pi.participant_id = p.id
		JOIN message_bodies mb ON mb.message_id = m.id
		JOIN message_raw mr ON mr.message_id = m.id
		WHERE m.id = ?
	`), result.MessageID).Scan(
		&messageType, &sourceMessageID, &subject, &snippet, &sentAt, &isFromMe,
		&senderName, &identifierType, &identifierValue,
		&conversationType, &conversationKey, &convTitle, &messageCount,
		&bodyText, &bodyHTML, &rawFormat, &metadataJSON,
	))
	assert.Equal("feed_item", messageType)
	assert.Equal("entry-42", sourceMessageID)
	assert.Equal("Example Project 1.2.0", subject)
	assert.Equal("## Changes\n\n- Faster widgetsync for everyone.\n\nhttps://example.com/releases/1.2.0", snippet)
	assert.True(sentAt.Equal(time.Date(2026, time.November, 7, 15, 0, 0, 0, time.UTC)))
	assert.False(isFromMe)
	assert.Equal("Example Project", senderName.String)
	assert.Equal(SenderIdentifierType, identifierType)
	assert.Equal("url:https://example.com/blog", identifierValue)
	assert.Equal(ConversationType, conversationType)
	assert.Equal("feed-7", conversationKey)
	assert.Equal("Example Project releases", convTitle)
	assert.Equal(1, messageCount)
	assert.Contains(bodyText, "Faster widgetsync")
	assert.False(bodyHTML.Valid)
	assert.Equal(RawFormat, rawFormat)

	var metadata map[string]any
	require.NoError(json.Unmarshal([]byte(metadataJSON), &metadata))
	assert.Equal(SourceType, metadata["platform"])

	latest, err := st.GetLatestSync(result.SourceID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, latest.Status)
	assert.Equal(int64(1), latest.MessagesProcessed)
	assert.Equal(int64(1), latest.MessagesAdded)
	assert.Equal(int64(0), latest.MessagesUpdated)

	req := validRequest(t)
	req.Message.ExternalID = "entry-43"
	req.Message.SentAt = "0001-01-01T00:00:00Z"
	result, err = importer.Import(t.Context(), req)
	require.NoError(err)
	var zeroSentAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sent_at FROM messages WHERE id = ?"), result.MessageID).Scan(&zeroSentAt))
	assert.True(zeroSentAt.Valid)
	assert.True(zeroSentAt.Time.IsZero())
}

func TestImporterUnchangedRetryAttachesSavedContact(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	importer := NewImporter(st, Hooks{})
	req := validRequest(t)
	_, err := importer.Import(ctx, req)
	require.NoError(t, err)

	const phone = "+12025550143"
	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana", Phones: []store.PersonCreateContact{{Value: phone}}})
	require.NoError(t, err)
	id, err := st.EnsureParticipantByPhone(ctx, phone, "Dana", "imessage")
	require.NoError(t, err)

	_, err = importer.Import(ctx, req)
	require.NoError(t, err)
	owner, err := st.PersonForParticipantsContext(ctx, []int64{id})
	require.NoError(t, err)
	require.NotNil(t, owner)
	assert.Equal(t, person.ID, owner.ID)
}

func TestImporterUnchangedRetryKeepsTheStoredMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	cacheCalls := 0
	importer := NewImporter(st, Hooks{
		RefreshCache: func(context.Context, string) error {
			cacheCalls++
			return nil
		},
	})

	first, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)
	var runsBefore int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runsBefore))

	sentinel := time.Date(2000, time.January, 2, 3, 4, 5, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages SET last_modified = ? WHERE id = ?
	`), sentinel, first.MessageID)
	require.NoError(err)
	var watermarkBefore string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT CAST(last_modified AS TEXT) FROM messages WHERE id = ?
	`), first.MessageID).Scan(&watermarkBefore))
	retry, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)
	assert.Equal(StatusUpdated, retry.Status)
	assert.Equal(first.MessageID, retry.MessageID)
	var runsAfter int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runsAfter))
	assert.Equal(runsBefore, runsAfter)

	var watermarkAfter string
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT CAST(last_modified AS TEXT) FROM messages WHERE id = ?
	`), first.MessageID).Scan(&watermarkAfter))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_id = ?
	`), first.SourceID).Scan(&count))
	assert.Equal(watermarkBefore, watermarkAfter, "an unchanged retry writes nothing")
	assert.Equal(1, count)

	assert.Equal(2, cacheCalls)
}

func TestImporterReplacementUpdatesTheSameMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})

	first, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)

	replacement := validRequest(t)
	replacement.Message.Title = "Example Project 1.2.1"
	replacement.Message.BodyMarkdown = ""
	replacement.Message.BodyHTML = "<p>Fixed the <b>gizmocrash</b>.</p>"
	updated, err := importer.Import(t.Context(), replacement)
	require.NoError(err)
	assert.Equal(StatusUpdated, updated.Status)
	assert.Equal(first.MessageID, updated.MessageID)

	var subject, bodyText string
	var bodyHTML sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.subject, mb.body_text, mb.body_html
		FROM messages m JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.id = ?
	`), first.MessageID).Scan(&subject, &bodyText, &bodyHTML))
	assert.Equal("Example Project 1.2.1", subject)
	assert.Equal("Fixed the gizmocrash.\n\nhttps://example.com/releases/1.2.0", bodyText)
	assert.Contains(bodyHTML.String, "<b>gizmocrash</b>")

	latest, err := st.GetLatestSync(first.SourceID)
	require.NoError(err)
	assert.Equal(int64(0), latest.MessagesAdded)
	assert.Equal(int64(1), latest.MessagesUpdated)
}

// Keyword search finds an imported message right after import, by its type
// as well as its words, and a search-index rebuild derives the same entry.
func TestImporterMakesMessagesSearchable(t *testing.T) {
	require := require.New(t)

	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	importer := NewImporter(st, Hooks{})

	req := validRequest(t)
	req.Message.URL = "https://changelog.example.net/1.2.0"
	req.Message.Sender.Name, req.Message.Sender.Phone = "Bobbert", "+12025550142"
	first, err := importer.Import(t.Context(), req)
	require.NoError(err)

	searchIDs := func(q *search.Query) []int64 {
		t.Helper()
		ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), q, 10)
		require.NoError(err)
		return ids
	}
	assertFound := func(stage string) {
		t.Helper()
		assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{TextTerms: []string{"widgetsync"}}), "%s: body", stage)
		assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{TextTerms: []string{"Project"}}), "%s: title", stage)
		// PostgreSQL indexes a URL's host as one lexeme, so its first label is
		// the URL word both backends match.
		assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{TextTerms: []string{"changelog"}}), "%s: url", stage)
		assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{
			TextTerms: []string{"widgetsync"}, MessageTypes: []string{"feed_item"},
		}), "%s: type filter", stage)
		for _, sender := range []string{"Bobbert", "+12025550142"} {
			assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{TextTerms: []string{sender}}), "%s: sender %s", stage, sender)
		}
		assert.Empty(t, searchIDs(&search.Query{
			TextTerms: []string{"widgetsync"}, MessageTypes: []string{"email"},
		}), "%s: other type", stage)
	}

	assertFound("after import")
	_, err = st.RebuildFTS(nil)
	require.NoError(err)
	assertFound("after rebuild")

	replacement := req
	replacement.Message.BodyMarkdown = "Now about gizmocrash."
	_, err = importer.Import(t.Context(), replacement)
	require.NoError(err)
	assert.Equal(t, []int64{first.MessageID}, searchIDs(&search.Query{TextTerms: []string{"gizmocrash"}}))
	assert.Empty(t, searchIDs(&search.Query{TextTerms: []string{"widgetsync"}}), "the replaced body leaves the index")
}

func TestImporterSenderSearchFollowsMessageType(t *testing.T) {
	for messageType, wantName := range map[string]int{
		"feed_item": 1, "email": 0, "calendar_event": 0, "meeting_transcript": 0,
	} {
		t.Run(messageType, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			req := validRequest(t)
			req.Message.MessageType = messageType
			req.Message.Sender = MessageImportSender{Name: "Bobbert", Email: "sender@example.org"}
			_, err := NewImporter(st, Hooks{}).Import(t.Context(), req)
			require.NoError(t, err)
			before, after := testutil.SearchAroundFTSRebuild(t, st, "Bobbert", "sender@example.org")
			assert.Len(t, before["Bobbert"], wantName)
			assert.Len(t, before["sender@example.org"], 1)
			assert.Equal(t, before, after)
		})
	}
}

func TestImporterScopesExternalIDsBySource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})

	feeds, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)
	other := validRequest(t)
	other.Source.Identifier = "bookmarks"
	bookmarks, err := importer.Import(t.Context(), other)
	require.NoError(err)

	assert.Equal(StatusCreated, bookmarks.Status)
	assert.NotEqual(feeds.SourceID, bookmarks.SourceID)
	assert.NotEqual(feeds.MessageID, bookmarks.MessageID)
}

func TestImporterResolvesSenders(t *testing.T) {
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})

	senderOf := func(t *testing.T, sourceIdentifier, externalID string, sender MessageImportSender) (int64, bool) {
		t.Helper()
		req := validRequest(t)
		req.Source.Identifier = sourceIdentifier
		req.Message.ExternalID = externalID
		req.Message.Sender = sender
		result, err := importer.Import(t.Context(), req)
		require.NoError(t, err)
		var senderID int64
		var isFromMe bool
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT sender_id, is_from_me FROM messages WHERE id = ?
		`), result.MessageID).Scan(&senderID, &isFromMe))
		return senderID, isFromMe
	}

	t.Run("one site is one sender across sources", func(t *testing.T) {
		first, _ := senderOf(t, "feeds", "u1", MessageImportSender{Name: "Site", URL: "https://site.example/"})
		second, _ := senderOf(t, "bookmarks", "u2", MessageImportSender{URL: "https://SITE.example/"})
		assert.Equal(t, first, second)
	})
	t.Run("an id names a sender only inside its source", func(t *testing.T) {
		first, _ := senderOf(t, "feeds", "i1", MessageImportSender{ID: "author-7", Name: "Author"})
		again, _ := senderOf(t, "feeds", "i2", MessageImportSender{ID: "author-7"})
		elsewhere, _ := senderOf(t, "bookmarks", "i3", MessageImportSender{ID: "author-7", Name: "Author"})
		assert.Equal(t, first, again)
		assert.NotEqual(t, first, elsewhere)
	})
	t.Run("a name names a sender only inside its source", func(t *testing.T) {
		first, _ := senderOf(t, "feeds", "n1", MessageImportSender{Name: "Release bot"})
		elsewhere, _ := senderOf(t, "bookmarks", "n2", MessageImportSender{Name: "Release bot"})
		assert.NotEqual(t, first, elsewhere)
	})
	t.Run("an email joins that address's participant", func(t *testing.T) {
		existing, err := st.EnsureParticipantContext(t.Context(), "author@example.com", "Author", "example.com")
		require.NoError(t, err)
		sender, fromMe := senderOf(t, "feeds", "e1", MessageImportSender{Email: "Author@example.com", ID: "author-9"})
		assert.Equal(t, existing, sender)
		assert.False(t, fromMe)
	})
	t.Run("the account email marks a message as sent by the owner", func(t *testing.T) {
		_, fromMe := senderOf(t, "feeds", "e2", MessageImportSender{Email: "user@example.com"})
		assert.True(t, fromMe)
	})
	t.Run("a name fills an email participant that has none", func(t *testing.T) {
		require := require.New(t)
		existing, err := st.EnsureParticipantContext(t.Context(), "unnamed@example.com", "", "example.com")
		require.NoError(err)
		sender, _ := senderOf(t, "feeds", "e3", MessageImportSender{Email: "unnamed@example.com", Name: "Named"})
		require.Equal(existing, sender)
		var name string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(display_name, '') FROM participants WHERE id = ?
		`), existing).Scan(&name))
		require.Equal("Named", name)
	})
	t.Run("a URL too long to index whole is still one sender", func(t *testing.T) {
		// Incompressible, so PostgreSQL can't fit it in an index entry.
		random := make([]byte, 2400)
		_, err := rand.Read(random)
		require.NoError(t, err)
		longURL := "https://site.example/" + base64.RawURLEncoding.EncodeToString(random)
		first, _ := senderOf(t, "feeds", "l1", MessageImportSender{URL: longURL})
		second, _ := senderOf(t, "bookmarks", "l2", MessageImportSender{URL: longURL})
		assert.Equal(t, first, second)
	})
	t.Run("a phone joins that number's participant", func(t *testing.T) {
		existing, err := st.EnsurePhoneParticipantContext(t.Context(), "+15550100123", "Texter")
		require.NoError(t, err)
		sender, _ := senderOf(t, "feeds", "p1", MessageImportSender{Phone: "+1 555 010 0123"})
		assert.Equal(t, existing, sender)
	})
}

// A sender name read from an imported message is that source's evidence. For a
// participant that also belongs to a room excluded from people features, the
// name stays eligible only while the source that supplied it exists.
func TestImporterSenderNameSupportGoesWithItsSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	participant, err := st.EnsureParticipantContext(t.Context(), "shared@example.com", "", "example.com")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))
	nameEligible := func() bool {
		var eligible bool
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
			store.FullParticipantNameWhere("p.id", "p.display_name")+`)`), participant).Scan(&eligible))
		return eligible
	}

	req := validRequest(t)
	req.Message.Sender = MessageImportSender{Email: "shared@example.com", Name: "Shared Sender"}
	result, err := NewImporter(st, Hooks{}).Import(t.Context(), req)
	require.NoError(err)
	assert.True(nameEligible(), "the importing source supports the name it supplied")

	var sourceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_id FROM messages WHERE id = ?`), result.MessageID).Scan(&sourceID))
	require.NoError(testutil.RemoveSource(st, sourceID))
	assert.False(nameEligible(), "deleting the source removes the name's only support")
}

func TestImporterMovesMessageBetweenConversations(t *testing.T) {
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	first, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(t, err)
	other := validRequest(t)
	other.Message.ExternalID = "entry-43"
	_, err = importer.Import(t.Context(), other)
	require.NoError(t, err)
	moved := validRequest(t)
	moved.Message.Conversation.ExternalID = "feed-8"
	_, err = importer.Import(t.Context(), moved)
	require.NoError(t, err)
	var oldCount, newCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = 'feed-7'
	`), first.SourceID).Scan(&oldCount))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = 'feed-8'
	`), first.SourceID).Scan(&newCount))
	assert.Equal(t, 1, oldCount)
	assert.Equal(t, 1, newCount)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE conversations SET message_count = 2 WHERE source_id = ? AND source_conversation_id = 'feed-7'
	`), first.SourceID)
	require.NoError(t, err)
	failedID, err := st.StartSyncContext(t.Context(), first.SourceID, SourceType)
	require.NoError(t, err)
	require.NoError(t, st.FailSyncContext(t.Context(), failedID, "interrupted"))
	_, err = importer.Import(t.Context(), moved)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = 'feed-7'
	`), first.SourceID).Scan(&oldCount))
	assert.Equal(t, 1, oldCount)
	latest, err := st.GetLatestSync(first.SourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), latest.MessagesProcessed)
	assert.Equal(t, int64(0), latest.MessagesAdded)
	assert.Equal(t, int64(0), latest.MessagesUpdated)
	other.Message.Conversation.ExternalID = "feed-8"
	_, err = importer.Import(t.Context(), other)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = 'feed-7'
	`), first.SourceID).Scan(&oldCount))
	assert.Equal(t, 0, oldCount)
}

func TestImporterReturnsValidationErrorsBeforeWriting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	sourceHookCalls := 0
	importer := NewImporter(st, Hooks{
		AfterSourceSetup: func() error {
			sourceHookCalls++
			return nil
		},
	})
	req := validRequest(t)
	req.Message.MessageType = "Feed Item"

	_, err := importer.Import(t.Context(), req)
	require.ErrorIs(err, ErrValidation)
	var sources int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM sources WHERE source_type = ?
	`), SourceType).Scan(&sources))
	assert.Equal(0, sources)
	assert.Equal(0, sourceHookCalls)
}

func TestImporterSucceedsWhenCacheRefreshFails(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{
		RefreshCache: func(context.Context, string) error { return errors.New("synthetic cache failure") },
	})

	result, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)
	assert.Equal(StatusCreated, result.Status)

	latest, err := st.GetLatestSync(result.SourceID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, latest.Status)
}

func TestImporterUnavailableWithoutStore(t *testing.T) {
	t.Parallel()
	_, err := NewImporter(nil, Hooks{}).Import(t.Context(), Request{})
	require.ErrorIs(t, err, ErrUnavailable)
}

// A phone number from an imported message is that source's evidence, like a
// name. It supports the number for a participant who also belongs to a room
// excluded from people features, until the source is deleted.
func TestImporterSenderPhoneSupportGoesWithItsSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	participant, err := st.EnsurePhoneParticipantContext(t.Context(), "+15550100199", "")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))
	phoneSupported := func() bool {
		var supported bool
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
			store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), participant).Scan(&supported))
		return supported
	}
	require.False(phoneSupported(), "a Cold room does not support the number")

	req := validRequest(t)
	req.Message.Sender = MessageImportSender{Phone: "+1 555 010 0199"}
	result, err := NewImporter(st, Hooks{}).Import(t.Context(), req)
	require.NoError(err)
	assert.True(phoneSupported(), "the importing source supports the number it supplied")

	var sourceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_id FROM messages WHERE id = ?`), result.MessageID).Scan(&sourceID))
	require.NoError(testutil.RemoveSource(st, sourceID))
	assert.False(phoneSupported(), "deleting the source removes the number's only support")
}

// The import supports only the number it supplied. An email-only sender whose
// participant also holds a number from a Cold room lends that number nothing.
func TestImporterEmailSenderDoesNotSupportAnotherPhone(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	participant, err := st.EnsurePhoneParticipantContext(t.Context(), "+15550100177", "")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))
	// A merge leaves one row with the Cold number and the imported address.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET email_address = ? WHERE id = ?`), "merged@example.com", participant)
	require.NoError(err)

	req := validRequest(t)
	req.Message.Sender = MessageImportSender{Email: "merged@example.com"}
	result, err := NewImporter(st, Hooks{}).Import(t.Context(), req)
	require.NoError(err)
	var sender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), result.MessageID).Scan(&sender))
	require.Equal(participant, sender, "the imported address resolves to the merged row")

	var supported bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
		store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), participant).Scan(&supported))
	assert.False(t, supported, "an email-only import must not support the Cold number")
}

// A service identifier can carry the number instead of a generic phone row.
// The import still supports the number it supplied.
func TestImporterPhoneSupportIgnoresWhichIdentifierCarriesIt(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	participant, err := st.EnsureParticipantByPhone(t.Context(), "+15550100188", "", "whatsapp")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))

	req := validRequest(t)
	req.Message.Sender = MessageImportSender{Phone: "+1 555 010 0188"}
	_, err = NewImporter(st, Hooks{}).Import(t.Context(), req)
	require.NoError(err)
	var phoneRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM participant_identifiers WHERE participant_id = ? AND identifier_type = 'phone'`), participant).Scan(&phoneRows))
	require.Zero(phoneRows, "the service identifier keeps the number")

	var supported bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
		store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), participant).Scan(&supported))
	assert.True(t, supported, "the importing source supports the number it supplied")
}

// Phone numbers imported before senders carried source evidence gain it on
// upgrade. An unchanged retry stores nothing, so the upgrade must supply it.
func TestUpgradeRestoresSenderEvidenceForEarlierImports(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})

	phoneRequest := validRequest(t)
	phoneRequest.Message.ExternalID = "phone-sender"
	phoneRequest.Message.Sender = MessageImportSender{Phone: "+1 555 010 0166"}
	phoneImport, err := importer.Import(t.Context(), phoneRequest)
	require.NoError(err)
	var sender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), phoneImport.MessageID).Scan(&sender))
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, sender, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))
	phoneSupported := func() bool {
		var supported bool
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
			store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), sender).Scan(&supported))
		return supported
	}
	require.True(phoneSupported())

	// An archive from before this evidence existed: the messages, no support.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM participant_contact_observations WHERE source_id = ?`), phoneImport.SourceID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = 'message_import_sender_evidence_v1'`)
	require.NoError(err)
	_, err = importer.Import(t.Context(), phoneRequest)
	require.NoError(err)
	require.False(phoneSupported(), "an unchanged retry restores nothing")

	type storedMessage struct{ sentAt, modified, body, snippet string }
	stored := func() []storedMessage {
		rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT CAST(m.sent_at AS TEXT), CAST(m.last_modified AS TEXT),
			COALESCE(b.body_text, ''), COALESCE(m.snippet, '')
			FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_id = ? ORDER BY m.id`), phoneImport.SourceID)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		var out []storedMessage
		for rows.Next() {
			var row storedMessage
			require.NoError(rows.Scan(&row.sentAt, &row.modified, &row.body, &row.snippet))
			out = append(out, row)
		}
		require.NoError(rows.Err())
		return out
	}
	before := stored()
	require.NoError(st.InitSchemaContext(t.Context()))
	assert.True(phoneSupported(), "the upgrade restores the number the import supplied")
	assert.Equal(before, stored(), "the upgrade leaves the messages as they were")
}

func TestWriterSenderIdentifierType(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "github", "owner")
	require.NoError(t, err)
	participant, err := st.EnsureParticipantByIdentifierContext(t.Context(), "github", "author", "Author")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentityContext(t.Context(), source.ID, "author", "github"))
	message := validRequest(t).Message
	message.Sender = MessageImportSender{ID: "author", Name: "Author"}
	result, err := NewWriter(st, source, WithSenderIdentifierType("github")).Write(t.Context(), message)
	require.NoError(t, err)
	var sender int64
	var fromMe bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id, is_from_me FROM messages WHERE id = ?`), result.MessageID).Scan(&sender, &fromMe))
	assert.Equal(t, participant, sender)
	assert.True(t, fromMe)
}

func TestWriterReusesSlashlessSender(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "feeds", "owner")
	require.NoError(t, err)
	participant, err := st.EnsureParticipantByIdentifierContext(t.Context(), SenderIdentifierType, "url:https://example.org?x=/", "")
	require.NoError(t, err)
	message := validRequest(t).Message
	message.Sender = MessageImportSender{URL: "https://EXAMPLE.org/?x=/", Name: "Author"}
	result, err := NewWriter(st, source).Write(t.Context(), message)
	require.NoError(t, err)
	var sender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), result.MessageID).Scan(&sender))
	assert.Equal(t, participant, sender)
	var name string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), sender).Scan(&name))
	assert.Equal(t, "Author", name)
}
