package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
)

func TestDuckDBSearchFastPipeOR(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	b.AddSource("test@example.com")
	first := b.AddMessage(parquettest.MessageOpt{Subject: "alpha beta"})
	second := b.AddMessage(parquettest.MessageOpt{Subject: "gamma"})
	b.AddMessage(parquettest.MessageOpt{Subject: "alpha only"})
	other := b.AddSource("other@example.com")
	b.AddMessage(parquettest.MessageOpt{Subject: "gamma", SourceID: other})
	engine := BuildEngine(b)
	q := search.ParseOR("alpha beta | gamma")
	filter := MessageFilter{SourceIDs: []int64{1}, HideDeletedFromSource: true}
	rows, err := engine.SearchFast(t.Context(), q, filter, 50, 0)
	require.NoError(t, err)
	assertMessageIDs(t, rows, []int64{first, second})
	count, err := engine.SearchFastCount(t.Context(), q, filter)
	require.NoError(t, err)
	assert.Equal(t, int64(2), count)
}

func TestDuckDBSearchFast_RecipientMetadata(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("test@example.com")
	senderID := b.AddParticipant("sender@example.com", "example.com", "Sender")
	recipientID := b.AddParticipant("recipientneedle@example.com", "example.com", "Recipient Needle")
	messageID := b.AddMessage(parquettest.MessageOpt{Subject: "ordinary subject", Snippet: "ordinary preview"})
	b.AddFrom(messageID, senderID, "Sender")
	b.AddTo(messageID, recipientID, "Recipient Needle")
	engine := BuildEngine(b)

	q := &search.Query{TextTerms: []string{"recipientneedle"}}
	messages, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 50, 0)
	require.NoError(err, "SearchFast")
	require.Len(messages, 1, "recipient metadata hit")
	assert.Equal(messageID, messages[0].ID, "recipient metadata hit ID")

	count, err := engine.SearchFastCount(t.Context(), q, MessageFilter{})
	require.NoError(err, "SearchFastCount")
	assert.Equal(int64(len(messages)), count, "result/count agreement")
}

func TestDuckDBSearchFast_AllFromParticipantsMetadata(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("test@example.com")
	primaryFromID := b.AddParticipant("primary@example.com", "example.com", "Primary Sender")
	secondaryFromID := b.AddParticipant("secondaryneedle@example.com", "example.com", "Secondary Needle")
	messageID := b.AddMessage(parquettest.MessageOpt{Subject: "ordinary subject", Snippet: "ordinary preview"})
	b.AddFrom(messageID, primaryFromID, "Primary Sender")
	b.AddFrom(messageID, secondaryFromID, "Secondary Needle")
	engine := BuildEngine(b)

	q := &search.Query{TextTerms: []string{"secondaryneedle"}}
	messages, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 50, 0)
	require.NoError(err, "SearchFast")
	require.Len(messages, 1, "secondary from participant metadata hit")
	assert.Equal(messageID, messages[0].ID, "secondary from participant hit ID")

	count, err := engine.SearchFastCount(t.Context(), q, MessageFilter{})
	require.NoError(err, "SearchFastCount")
	assert.Equal(int64(len(messages)), count, "result/count agreement")
}

func TestDuckDBSearchFast_DomainFilterTreatsWildcardsLiterally(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	b.AddSource("test@example.com")
	wantedSenderID := b.AddParticipant("sender@team_ops.example", "team_ops.example", "Wanted Sender")
	otherSenderID := b.AddParticipant("sender@teamXops.example", "teamXops.example", "Other Sender")
	wantedMessageID := b.AddMessage(parquettest.MessageOpt{Subject: "domain filter needle"})
	otherMessageID := b.AddMessage(parquettest.MessageOpt{Subject: "domain filter needle"})
	secondaryMatchMessageID := b.AddMessage(parquettest.MessageOpt{Subject: "domain filter needle"})
	b.AddFrom(wantedMessageID, wantedSenderID, "Wanted Sender")
	b.AddFrom(otherMessageID, otherSenderID, "Other Sender")
	b.AddFrom(secondaryMatchMessageID, otherSenderID, "Other Sender")
	b.AddFrom(secondaryMatchMessageID, wantedSenderID, "Wanted Sender")
	engine := BuildEngine(b)

	messages, err := engine.SearchFast(t.Context(), search.Parse("domain filter needle"), MessageFilter{
		Domain: "team_ops.example",
	}, 50, 0)
	require.NoError(t, err)
	gotIDs := make([]int64, len(messages))
	for i := range messages {
		gotIDs[i] = messages[i].ID
	}
	assert.ElementsMatch(t, []int64{wantedMessageID, secondaryMatchMessageID}, gotIDs)
}

func TestDuckDBSearchFast_AppliesCompleteViewFilter(t *testing.T) {
	t.Parallel()
	t.Run("sender name", func(t *testing.T) {
		engine := newParquetEngine(t)
		messages, err := engine.SearchFast(t.Context(), search.Parse("Preview"), MessageFilter{
			SenderName: "Alice",
		}, 50, 0)
		require.NoError(t, err)
		assertMessageIDs(t, messages, []int64{1, 2, 3})
	})

	t.Run("recipient name", func(t *testing.T) {
		engine := newParquetEngine(t)
		messages, err := engine.SearchFast(t.Context(), search.Parse("Preview"), MessageFilter{
			RecipientName: "Bob",
		}, 50, 0)
		require.NoError(t, err)
		assertMessageIDs(t, messages, []int64{1, 2, 3})
	})

	t.Run("empty sender", func(t *testing.T) {
		engine := newEmptyBucketsEngine(t)
		messages, err := engine.SearchFast(t.Context(), search.Parse("No"), MessageFilter{
			EmptyValueTargets: map[ViewType]bool{ViewSenders: true},
		}, 50, 0)
		require.NoError(t, err)
		assertMessageIDs(t, messages, []int64{3})
	})
}

func TestDuckDBSearchFast_UnscopedIncludesCachedMessageTypes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("test@example.com")

	messageTypes := []string{
		MessageTypeEmail,
		messageTypeMeetingTranscript,
		MessageTypeSMS,
		"whatsapp",
		"imessage",
		"teams",
	}
	wantIDs := make([]int64, 0, len(messageTypes))
	var wantSize int64
	for i, messageType := range messageTypes {
		size := int64((i + 1) * 100)
		wantIDs = append(wantIDs, b.AddMessage(parquettest.MessageOpt{
			Subject:      "cachewide needle " + messageType,
			MessageType:  messageType,
			SizeEstimate: size,
		}))
		wantSize += size
	}
	b.AddMessage(parquettest.MessageOpt{
		Subject:      "unrelated email",
		MessageType:  MessageTypeEmail,
		SizeEstimate: 9999,
	})
	b.SetEmptyAttachments()
	engine := BuildEngine(b)
	ctx := t.Context()

	q := search.Parse("cachewide needle")
	messages, err := engine.SearchFast(ctx, q, MessageFilter{}, 50, 0)
	require.NoError(err, "SearchFast")
	assertMessageIDs(t, messages, wantIDs)

	count, err := engine.SearchFastCount(ctx, q, MessageFilter{})
	require.NoError(err, "SearchFastCount")
	assert.Equal(int64(len(wantIDs)), count, "unscoped result/count agreement")

	result, err := engine.SearchFastWithStats(ctx, q, "cachewide needle", MessageFilter{}, ViewSenders, 50, 0)
	require.NoError(err, "SearchFastWithStats")
	assertMessageIDs(t, result.Messages, wantIDs)
	assert.Equal(int64(len(wantIDs)), result.TotalCount, "combined total count")
	require.NotNil(result.Stats, "combined stats")
	assert.Equal(int64(len(wantIDs)), result.Stats.MessageCount, "combined stats count")
	assert.Equal(wantSize, result.Stats.TotalSize, "combined stats size")

	queryScoped, err := engine.SearchFast(
		ctx,
		search.Parse("message_type:meeting_transcript cachewide needle"),
		MessageFilter{},
		50,
		0,
	)
	require.NoError(err, "SearchFast query-scoped")
	require.Len(queryScoped, 1, "query message type remains authoritative")
	assert.Equal(messageTypeMeetingTranscript, queryScoped[0].MessageType)
	explicitResult, err := engine.SearchFastWithStats(
		ctx,
		search.Parse("message_type:meeting_transcript cachewide needle"),
		"message_type:meeting_transcript cachewide needle",
		MessageFilter{},
		ViewSenders,
		50,
		0,
	)
	require.NoError(err, "SearchFastWithStats explicit scope after unscoped cache")
	require.Len(explicitResult.Messages, 1, "explicit cached message scope")
	assert.Equal(int64(1), explicitResult.TotalCount, "explicit cached count")
	require.NotNil(explicitResult.Stats, "explicit cached stats")
	assert.Equal(int64(1), explicitResult.Stats.MessageCount, "explicit cached stats count")

	filterScoped, err := engine.SearchFast(
		ctx,
		q,
		MessageFilter{MessageType: MessageTypeSMS},
		50,
		0,
	)
	require.NoError(err, "SearchFast filter-scoped")
	require.Len(filterScoped, 1, "filter message type remains authoritative")
	assert.Equal(MessageTypeSMS, filterScoped[0].MessageType)

	conflictingQuery := search.Parse("message_type:meeting_transcript cachewide needle")
	conflictingFilter := MessageFilter{MessageType: MessageTypeSMS}
	conflicting, err := engine.SearchFast(ctx, conflictingQuery, conflictingFilter, 50, 0)
	require.NoError(err, "SearchFast conflicting scopes")
	assert.Empty(conflicting, "conflicting explicit scopes")

	conflictingCount, err := engine.SearchFastCount(ctx, conflictingQuery, conflictingFilter)
	require.NoError(err, "SearchFastCount conflicting scopes")
	assert.Zero(conflictingCount, "conflicting explicit scope count")

	conflictingResult, err := engine.SearchFastWithStats(
		ctx,
		conflictingQuery,
		"message_type:meeting_transcript cachewide needle",
		conflictingFilter,
		ViewSenders,
		50,
		0,
	)
	require.NoError(err, "SearchFastWithStats conflicting scopes after explicit cache")
	assert.Empty(conflictingResult.Messages, "conflicting cached messages")
	assert.Zero(conflictingResult.TotalCount, "conflicting cached count")
	require.NotNil(conflictingResult.Stats, "conflicting cached stats")
	assert.Zero(conflictingResult.Stats.MessageCount, "conflicting cached stats count")
}

func TestDuckDBSearchMessageBodies_DelegatesToDirectSQLite(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)
	env.EnableFTS()
	engine := &DuckDBEngine{sqliteEngine: env.Engine}

	messages, err := engine.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"body 1"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "body-only hit")
	assert.Equal(int64(1), messages.Messages[0].ID, "body-only hit ID")
	require.NotEmpty(messages.Messages[0].BodyContextSnippets, "body-only hit context")
	assert.Contains(messages.Messages[0].BodyContextSnippets[0], "body 1")
}

func TestDuckDBSearchMessageBodies_RequiresDirectSQLite(t *testing.T) {
	t.Parallel()
	_, err := (&DuckDBEngine{}).SearchMessageBodies(t.Context(),
		&search.Query{TextTerms: []string{"needle"}}, 50, 0)
	require.Error(t, err, "missing direct SQLite engine")
	require.ErrorIs(t, err, ErrMessageBodySearchUnavailable)
	assert.Contains(t, err.Error(), "direct SQLite engine")
}
