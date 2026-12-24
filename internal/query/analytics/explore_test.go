package analytics

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestExploreDayGroupsHeatLevelsRequireCompletePage(t *testing.T) {
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	for day := 1; day <= 4; day++ {
		for range day {
			b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: time.Date(2026, 7, day, 12, 0, 0, 0, time.UTC)})
		}
	}
	engine := buildEngine(b)

	for _, tc := range []struct {
		name     string
		page     query.PageSpec
		groupKey string
		rows     int
		total    int64
		levelled bool
	}{
		{"limited", query.PageSpec{Limit: 1}, "", 1, 4, false},
		{"unpaged", query.PageSpec{}, "", 4, 4, true},
		{"keyed", query.PageSpec{}, "2026-07-04", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			result, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "day", Page: tc.page, GroupKey: tc.groupKey})
			require.NoError(err)
			require.Len(result.Rows, tc.rows)
			assert.Equal(tc.total, result.TotalCount)
			for _, row := range result.Rows {
				if !tc.levelled {
					assert.Empty(row.Level)
				} else if row.Key == "2026-07-04" {
					assert.Equal(identityindex.HeatFourthQuartile, row.Level)
				} else {
					assert.NotEmpty(row.Level)
				}
			}
		})
	}
}

func TestExploreSentOnlyExcludesDraftsBeforePagination(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("owner@example.com", "gmail")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(source, owner)
	alice := b.AddParticipant("alice@example.net", "example.net", "Alice")
	bob := b.AddParticipant("bob@example.org", "example.org", "Bob")
	july1 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	received := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Received", SentAt: july1})
	b.AddFrom(received, bob, "Bob")
	b.AddTo(received, owner, "Owner")
	bobDraft := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Bob draft", SentAt: july1.AddDate(0, 0, 19), IsFromMe: true})
	b.AddFrom(bobDraft, owner, "Owner")
	b.AddTo(bobDraft, bob, "Bob")
	aliceDraft := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Alice draft", SentAt: july1.AddDate(0, 0, 20), IsFromMe: true})
	b.AddFrom(aliceDraft, owner, "Owner")
	b.AddTo(aliceDraft, alice, "Alice")
	b.UnsentMessages = fmt.Sprintf("(SELECT unnest([%d::BIGINT, %d::BIGINT]) AS message_id)", bobDraft, aliceDraft)
	engine := buildEngine(b)

	for _, tc := range []struct {
		name     string
		context  query.Context
		sentOnly bool
		count    int64
		firstID  int64
	}{
		{"draft_only_contact", query.Context{ParticipantIDs: []int64{alice}}, true, 0, 0},
		{"mixed_contact", query.Context{ParticipantIDs: []int64{bob}}, true, 1, received},
		{"explore", query.Context{}, false, 3, aliceDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			page, err := engine.Explore(t.Context(), query.ExploreRequest{
				Context: tc.context, SentOnly: tc.sentOnly, Page: query.PageSpec{Limit: 1},
			})
			require.NoError(err)
			assert.Equal(tc.count, page.TotalCount)
			if tc.count == 0 {
				assert.Empty(page.Rows)
				return
			}
			require.Len(page.Rows, 1)
			assert.Equal(&tc.firstID, page.Rows[0].AnchorMessageID)
		})
	}
}

func TestSharedChatClassificationSQL(t *testing.T) {
	t.Parallel()
	engine, err := Open(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, engine.Close())
	})

	tests := []struct {
		name             string
		messageType      string
		conversationType string
		want             bool
	}{
		{name: "email thread", messageType: "email", conversationType: "email_thread", want: false},
		{name: "known text type", messageType: "iMessage", conversationType: "email_thread", want: true},
		{name: "Gmail chat", messageType: "google_chat", conversationType: "chat", want: true},
		{name: "fallback chat type", messageType: "", conversationType: "group_chat", want: true},
		{name: "fallback outside chat", messageType: "text", conversationType: "email_thread", want: false},
		{name: "unknown type in chat", messageType: "unknown", conversationType: "direct_chat", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			var sqlResult bool
			err := engine.DB().QueryRowContext(
				t.Context(),
				"SELECT "+identityindex.IsChatSQL("message_type", "conversation_type")+
					" FROM (VALUES (?::VARCHAR, ?::VARCHAR)) AS input(message_type, conversation_type)",
				test.messageType,
				test.conversationType,
			).Scan(&sqlResult)
			requirements.NoError(err)
			assertions.Equal(test.want, identityindex.IsChat(test.messageType, test.conversationType))
			assertions.Equal(test.want, query.IsChatEntry(test.messageType, test.conversationType))
			assertions.Equal(test.want, sqlResult)
		})
	}
}

func TestExploreKeepsSemanticMatchStateConstantPerLogicalRow(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSourceWithType("+15550000000", query.MessageTypeIMessage)
	const conversationID = int64(700)
	first := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, ConversationID: conversationID, MessageType: query.MessageTypeIMessage,
		ConversationType: "direct_chat", SentAt: time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC),
	})
	second := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, ConversationID: conversationID, MessageType: query.MessageTypeIMessage,
		ConversationType: "direct_chat", SentAt: time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC),
	})
	b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, ConversationID: conversationID, MessageType: query.MessageTypeIMessage,
		ConversationType: "direct_chat", SentAt: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC),
	})
	engine := buildEngine(b)
	generation := int64(7)

	tests := []struct {
		name          string
		search        query.SearchSpec
		wantStrongest *int64
	}{
		{name: "no search"},
		{
			name:   "full text",
			search: query.SearchSpec{Mode: query.SearchFullText, Query: "alpha", CandidateMessageIDs: []int64{first, second}, LexicalIndexRevision: "fts5:test"},
		},
		{
			name:          "semantic strongest is not chronological anchor",
			search:        query.SearchSpec{Mode: query.SearchSemantic, Query: "alpha", CandidateMessageIDs: []int64{first, second}, VectorGeneration: &generation},
			wantStrongest: &first,
		},
		{
			name:          "semantic strongest follows candidate order",
			search:        query.SearchSpec{Mode: query.SearchSemantic, Query: "alpha", CandidateMessageIDs: []int64{second, first}, VectorGeneration: &generation},
			wantStrongest: &second,
		},
		{
			name: "hybrid strongest is not chronological anchor",
			search: query.SearchSpec{
				Mode: query.SearchHybrid, Query: "alpha", CandidateMessageIDs: []int64{first, second},
				LexicalIndexRevision: "fts5:test", VectorGeneration: &generation,
			},
			wantStrongest: &first,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := engine.Explore(t.Context(), query.ExploreRequest{Search: tt.search})
			requirements.NoError(err)
			requirements.Len(result.Rows, 1)
			assertExploreBoundedStrongestMatch(t, result.Rows[0], tt.wantStrongest)
		})
	}
}

func TestExploreKindFilterUsesConversationFallback(t *testing.T) {
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	email := b.AddMessage(parquettest.MessageOpt{Subject: "Legacy email", LegacyEmptyMessageType: true})
	chat := b.AddMessage(parquettest.MessageOpt{
		Snippet: "Legacy group chat", LegacyEmptyMessageType: true,
		ConversationID: 700, ConversationType: "group_chat",
	})
	engine := buildEngine(b)

	groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Dimension: "kind", Page: query.PageSpec{Limit: 10},
	})
	require.NoError(t, err)
	keys := make([]string, len(groups.Rows))
	for i, row := range groups.Rows {
		keys[i] = row.Key
	}
	assert.ElementsMatch(t, []string{"email", "conversation"}, keys)

	for _, tc := range []struct {
		name  string
		kinds []query.EntryKind
		ids   []int64
	}{
		{"email", []query.EntryKind{query.EntryEmail}, []int64{email}},
		{"conversation", []query.EntryKind{query.EntryConversation}, []int64{chat}},
		{"both", []query.EntryKind{query.EntryEmail, query.EntryConversation}, []int64{email, chat}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fast, singlePass := runExploreBothPaths(t, engine, query.ExploreRequest{
				Context: query.Context{Kinds: tc.kinds}, Page: query.PageSpec{Limit: 10},
			})
			assert.Equal(t, singlePass, fast)
			ids := make([]int64, len(fast.Rows))
			for i, row := range fast.Rows {
				require.NotNil(t, row.AnchorMessageID)
				ids[i] = *row.AnchorMessageID
			}
			assert.ElementsMatch(t, tc.ids, ids)
		})
	}
}

// TestExploreMessageTypeEmailIncludesLegacyRows pins the legacy-row rule for
// the explore context filter: rows imported before message_type existed carry
// an empty value and count as email (see emailOnlyFilterMsg,
// store.IsEmailMessageType), so an "email" filter must include them while
// non-email filters must not.
func TestExploreMessageTypeEmailIncludesLegacyRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("owner@example.com")
	base := time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)
	legacyEmail := b.AddMessage(parquettest.MessageOpt{
		Subject: "legacy email", LegacyEmptyMessageType: true, SentAt: base,
	})
	typedEmail := b.AddMessage(parquettest.MessageOpt{
		Subject: "typed email", MessageType: "email", SentAt: base.Add(time.Hour),
	})
	sms := b.AddMessage(parquettest.MessageOpt{
		Snippet: "sms text", MessageType: query.MessageTypeSMS,
		ConversationType: "direct_chat", SentAt: base.Add(2 * time.Hour),
	})
	engine := buildEngine(b)

	anchorIDs := func(response *query.ExploreResponse) []int64 {
		ids := make([]int64, 0, len(response.Rows))
		for _, row := range response.Rows {
			require.NotNil(row.AnchorMessageID, "row %s must carry an anchor", row.Key)
			ids = append(ids, *row.AnchorMessageID)
		}
		return ids
	}

	emailFast, emailLegacyPath := runExploreBothPaths(t, engine, query.ExploreRequest{
		Context: query.Context{MessageTypes: []string{"email"}}, Page: query.PageSpec{Limit: 50},
	})
	assert.Equal(emailLegacyPath, emailFast)
	assert.Equal(int64(2), emailFast.TotalCount)
	assert.ElementsMatch([]int64{legacyEmail, typedEmail}, anchorIDs(emailFast))

	smsFast, smsLegacyPath := runExploreBothPaths(t, engine, query.ExploreRequest{
		Context: query.Context{MessageTypes: []string{query.MessageTypeSMS}}, Page: query.PageSpec{Limit: 50},
	})
	assert.Equal(smsLegacyPath, smsFast)
	assert.Equal(int64(1), smsFast.TotalCount)
	assert.ElementsMatch([]int64{sms}, anchorIDs(smsFast))
}

func TestExploreCoverageStreamsExactLiveMessagesInOneScan(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	selected := b.AddSource("selected@example.com")
	other := b.AddSource("other@example.com")
	deletedAt := time.Date(2026, 7, 19, 8, 0, 0, 0, time.UTC)

	const liveCount = 600
	for range liveCount {
		b.AddMessage(parquettest.MessageOpt{SourceID: selected, MessageType: "email"})
	}
	b.AddMessage(parquettest.MessageOpt{SourceID: selected, MessageType: "email", InternalDeletedAt: &deletedAt})
	b.AddMessage(parquettest.MessageOpt{SourceID: selected, MessageType: "email", DeletedFromSourceAt: &deletedAt})
	b.AddMessage(parquettest.MessageOpt{SourceID: other, MessageType: "email"})
	engine := buildEngine(b)

	var got []int64
	batchCalls := 0
	result, err := engine.ExploreCoverage(t.Context(), query.ExploreCoverageRequest{
		Context:   query.Context{SourceIDs: []int64{selected}},
		BatchSize: 128,
	}, func(messageIDs []int64) error {
		batchCalls++
		assert.LessOrEqual(len(messageIDs), 128)
		got = append(got, messageIDs...)
		return nil
	})
	require.NoError(err)

	assert.Greater(batchCalls, 1)
	assert.Equal(int64(liveCount), result.EligibleCount)
	assert.NotEmpty(result.CacheRevision)
	require.Len(got, liveCount)
	for i, id := range got {
		assert.Equal(int64(i+1), id)
	}
}

func TestExploreCoverageStopsVisitingAfterCancellationBetweenBatches(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("selected@example.com")
	for range 5 {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email"})
	}
	engine := buildEngine(b)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	visitCalls := 0
	_, err := engine.ExploreCoverage(ctx, query.ExploreCoverageRequest{BatchSize: 2},
		func([]int64) error {
			visitCalls++
			cancel()
			return nil
		})
	require.ErrorIs(err, context.Canceled)
	assert.Equal(1, visitCalls)
}

func TestExploreCoverageStopsOnVisitError(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("selected@example.com")
	for range 5 {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email"})
	}
	engine := buildEngine(b)

	visitErr := errors.New("intersection backend failed")
	visitCalls := 0
	_, err := engine.ExploreCoverage(t.Context(), query.ExploreCoverageRequest{BatchSize: 2},
		func([]int64) error {
			visitCalls++
			return visitErr
		})
	require.ErrorIs(err, visitErr)
	require.Equal(1, visitCalls)
}

func TestExploreCoverageHonorsCancellation(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("selected@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: source})
	engine := buildEngine(b)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := engine.ExploreCoverage(ctx, query.ExploreCoverageRequest{BatchSize: 10}, func([]int64) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
}

func assertExploreBoundedStrongestMatch(t *testing.T, row query.EntryRow, want *int64) {
	t.Helper()
	assertions := assert.New(t)
	rowType := reflect.TypeFor[query.EntryRow]()
	_, hasArchiveSizedIDs := rowType.FieldByName("MatchedMessageIDs")
	assertions.False(hasArchiveSizedIDs, "logical rows must not retain every constituent message ID")
	assertions.Equal(want, row.StrongestMatchedMessageID)
}

func TestExploreLogicalRowUnitsAndStableArchiveOrdering(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	gmail := b.AddSourceWithType("archive-a@example.com", "gmail")
	maildir := b.AddSourceWithType("archive-b@example.com", "imap")
	chat := b.AddSourceWithType("+15550000000", "imessage")
	calendar := b.AddSourceWithType("calendar@example.com", "google_calendar")
	meeting := b.AddSourceWithType("meetings@example.com", "granola")
	other := b.AddSourceWithType("items@example.com", "durable_source")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob")
	phone := b.AddPhoneParticipant("+15550000001", "Test Contact")

	equalTime := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	firstEmail := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, Subject: "Archive A", SentAt: equalTime, MessageType: "email"})
	b.AddFrom(firstEmail, alice, "Alice")
	secondEmail := b.AddMessage(parquettest.MessageOpt{SourceID: maildir, Subject: "Archive B", SentAt: equalTime, MessageType: "email"})
	b.AddFrom(secondEmail, bob, "Bob")
	b.AddAttachment(secondEmail, 42, "agenda.pdf")

	const chatConversationID = int64(900)
	const chatMessages = 50
	for i := range chatMessages {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: chat, ConversationID: chatConversationID,
			ConversationType: "direct_chat", ConversationTitle: "Synthetic chat",
			MessageType: "imessage", SenderID: &phone,
			SentAt: equalTime.Add(-time.Duration(i+1) * time.Second),
		})
		b.AddFrom(messageID, phone, "Test Contact")
	}

	event := b.AddMessage(parquettest.MessageOpt{SourceID: calendar, MessageType: "calendar_event", ConversationType: "calendar", Subject: "Planning", SentAt: equalTime.Add(-time.Hour)})
	b.AddFrom(event, alice, "Alice")
	note := b.AddMessage(parquettest.MessageOpt{SourceID: meeting, MessageType: "meeting_transcript", ConversationType: "meeting", Subject: "Weekly notes", SentAt: equalTime.Add(-2 * time.Hour)})
	b.AddFrom(note, bob, "Bob")
	item := b.AddMessage(parquettest.MessageOpt{SourceID: other, MessageType: "bookmark", ConversationType: "items", Subject: "Durable item", SentAt: equalTime.Add(-3 * time.Hour)})
	b.AddFrom(item, alice, "Alice")
	deletedAt := equalTime.Add(-4 * time.Hour)
	deleted := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, MessageType: "email", Subject: "Deleted at source", SentAt: deletedAt, DeletedFromSourceAt: &deletedAt})
	b.AddFrom(deleted, alice, "Alice")

	engine := buildEngine(b)
	response, err := engine.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 20}})
	require.NoError(err)
	require.Len(response.Rows, 7)
	assert.NotEmpty(response.CacheRevision)
	assert.Equal([]query.EntryKind{
		query.EntryEmail, query.EntryEmail, query.EntryConversation, query.EntryEvent, query.EntryMeeting, query.EntryItem, query.EntryEmail,
	}, entryKinds(response.Rows))
	assert.Equal("Archive A", response.Rows[0].Title)
	assert.Equal("Archive B", response.Rows[1].Title)
	assert.NotEqual(response.Rows[0].Key, response.Rows[1].Key, "equal timestamps across archives need distinct stable keys")
	assert.Equal(int64(chatMessages), response.Rows[2].MessageCount)
	assert.True(response.Rows[1].HasAttachments)
	assert.Equal(int64(1), response.Rows[1].AttachmentCount)
	assert.True(response.Rows[6].DeletedFromSource)
}

func TestExploreFlattensTitleOnlyWhenFallenBackToSnippet(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	gmail := b.AddSourceWithType("archive-a@example.com", "gmail")
	when := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	withSubject := b.AddMessage(parquettest.MessageOpt{
		SourceID: gmail, Subject: "Re: 2 ** 3 == 8?", Snippet: "### Meeting notes\n- Action item", SentAt: when,
	})
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	b.AddFrom(withSubject, alice, "Alice")
	fallback := b.AddMessage(parquettest.MessageOpt{
		SourceID: gmail, Subject: "", Snippet: "### Meeting notes\n- Action item", SentAt: when.Add(-time.Minute),
	})
	b.AddFrom(fallback, alice, "Alice")

	engine := buildEngine(b)
	response, err := engine.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 20}})
	require.NoError(err)
	require.Len(response.Rows, 2)
	assert.Equal("Re: 2 ** 3 == 8?", response.Rows[0].Title, "a real subject with markdown-like characters must not be altered")
	assert.Equal("Meeting notes Action item", response.Rows[1].Title, "a title that fell back to the snippet is still flattened")
}

func TestExploreAppliesContextBeforeChatAggregation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	chat := b.AddSourceWithType("+15550000000", "sms")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@other.test", "other.test", "Bob")
	const conversationID = int64(901)
	for i := range 3 {
		sender := alice
		if i == 2 {
			sender = bob
		}
		id := b.AddMessage(parquettest.MessageOpt{SourceID: chat, ConversationID: conversationID, ConversationType: "group_chat", MessageType: "sms", SenderID: &sender})
		b.AddFrom(id, sender, "")
	}

	engine := buildEngine(b)
	response, err := engine.Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alice}}, Page: query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Equal(query.EntryConversation, response.Rows[0].Kind)
	assert.Equal(int64(2), response.Rows[0].MessageCount, "chat facts must be computed after context filtering")
}

func TestExploreIdentityDirectionSeparatesSenderAndRecipientWithinSource(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	sourceA := b.AddSource("archive-a@example.com")
	sourceB := b.AddSource("archive-b@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	sent := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "sent", SentAt: base})
	b.AddFrom(sent, otherID, "Other")
	b.AddFrom(sent, identityID, "Identity")
	b.AddTo(sent, otherID, "Other")
	received := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "received", SentAt: base.Add(-time.Hour)})
	b.AddFrom(received, otherID, "Other")
	b.AddTo(received, identityID, "Identity")
	otherSource := b.AddMessage(parquettest.MessageOpt{SourceID: sourceB, Subject: "other source", SentAt: base.Add(time.Hour)})
	b.AddFrom(otherSource, identityID, "Identity")

	engine := buildEngine(b)
	explore := func(direction query.IdentityDirection) *query.ExploreResponse {
		result, err := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{Identity: &query.IdentityPredicate{
				SourceID: sourceA, ParticipantIDs: []int64{identityID}, Direction: direction,
			}},
			Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err)
		return result
	}

	sender := explore(query.IdentityDirectionSender)
	requirements.Len(sender.Rows, 1)
	assertions.Equal("sent", sender.Rows[0].Title)
	assertions.Equal(sourceA, sender.Rows[0].SourceID)
	assertions.Equal(int64(1), sender.TotalCount)

	recipient := explore(query.IdentityDirectionRecipient)
	requirements.Len(recipient.Rows, 1)
	assertions.Equal("received", recipient.Rows[0].Title)
	assertions.Equal(sourceA, recipient.Rows[0].SourceID)
	assertions.Equal(int64(1), recipient.TotalCount)

	anyDirection := explore(query.IdentityDirectionAny)
	requirements.Len(anyDirection.Rows, 2)
	assertions.Equal([]string{"sent", "received"}, []string{anyDirection.Rows[0].Title, anyDirection.Rows[1].Title})
	for _, row := range anyDirection.Rows {
		assertions.Equal(sourceA, row.SourceID, "identity predicate must not leak to another source")
	}
}

func TestExploreIdentitySenderUsesDirectSenderOnlyWithoutFromRows(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	explicitFromID := b.AddParticipant("explicit@example.net", "example.net", "Explicit")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	multiFrom := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "multi from", SenderID: &explicitFromID, SentAt: base})
	b.AddFrom(multiFrom, explicitFromID, "Explicit")
	b.AddFrom(multiFrom, identityID, "Identity")
	directConflict := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "direct conflict", SenderID: &identityID, SentAt: base.Add(-time.Hour)})
	b.AddFrom(directConflict, explicitFromID, "Explicit")
	b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "direct fallback", SenderID: &identityID, SentAt: base.Add(-2 * time.Hour)})

	result, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionSender,
		}},
		Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal([]string{"multi from", "direct fallback"}, []string{result.Rows[0].Title, result.Rows[1].Title})
	assertions.Equal(int64(2), result.TotalCount)
}

func TestExploreIdentityPredicateAppliesBeforeChatAggregation(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("+15550000000", query.MessageTypeIMessage)
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	const conversationID = int64(812)

	sent := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversationID, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat", SenderID: &identityID})
	b.AddFrom(sent, identityID, "Identity")
	b.AddTo(sent, otherID, "Other")
	received := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversationID, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat", SenderID: &otherID})
	b.AddFrom(received, otherID, "Other")
	b.AddCc(received, identityID, "Identity")

	engine := buildEngine(b)
	for _, test := range []struct {
		direction query.IdentityDirection
		wantCount int64
	}{
		{direction: query.IdentityDirectionSender, wantCount: 1},
		{direction: query.IdentityDirectionRecipient, wantCount: 1},
		{direction: query.IdentityDirectionAny, wantCount: 2},
	} {
		result, err := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{Identity: &query.IdentityPredicate{
				SourceID: source, ParticipantIDs: []int64{identityID}, Direction: test.direction,
			}},
			Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err, test.direction)
		requirements.Len(result.Rows, 1, test.direction)
		assertions.Equal(query.EntryConversation, result.Rows[0].Kind, test.direction)
		assertions.Equal(test.wantCount, result.Rows[0].MessageCount, test.direction)
	}
}

func TestExploreIdentityPredicateValidatesSourceIDsParticipantsAndDirection(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	messageID := b.AddMessage(parquettest.MessageOpt{SourceID: source})
	b.AddFrom(messageID, identityID, "Identity")
	engine := buildEngine(b)

	tests := []struct {
		name      string
		context   query.Context
		wantError string
	}{
		{name: "missing source", context: query.Context{Identity: &query.IdentityPredicate{ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny}}, wantError: "source ID"},
		{name: "missing participant IDs", context: query.Context{Identity: &query.IdentityPredicate{SourceID: source, Direction: query.IdentityDirectionAny}}, wantError: "participant IDs"},
		{name: "match none with participant IDs", context: query.Context{Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, MatchNone: true, Direction: query.IdentityDirectionAny}}, wantError: "match-none"},
		{name: "zero participant ID", context: query.Context{Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{0}, Direction: query.IdentityDirectionAny}}, wantError: "participant ID"},
		{name: "invalid direction", context: query.Context{Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, Direction: "sideways"}}, wantError: "identity direction"},
		{name: "mismatched source", context: query.Context{SourceIDs: []int64{source + 1}, Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny}}, wantError: "source IDs"},
		{name: "multiple sources", context: query.Context{SourceIDs: []int64{source, source + 1}, Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny}}, wantError: "source IDs"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			_, err := engine.Explore(t.Context(), query.ExploreRequest{Context: test.context})
			requirements.Error(err)
			requirements.ErrorContains(err, test.wantError)
			assertions.ErrorIs(err, query.ErrInvalidExploreRequest)
		})
	}

	valid, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{
		Identity: &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny},
	}})
	requirements.NoError(err, "the source-pinned predicate is valid without a redundant SourceIDs field")
	assertions.Equal(int64(1), valid.TotalCount)

	matchingSource, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{
		SourceIDs: []int64{source},
		Identity:  &query.IdentityPredicate{SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny},
	}})
	requirements.NoError(err)
	assertions.Equal(int64(1), matchingSource.TotalCount)

	matchNone, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{
		Identity: &query.IdentityPredicate{SourceID: source, MatchNone: true, Direction: query.IdentityDirectionAny},
	}})
	requirements.NoError(err, "a confirmed identity without observed participants is a valid empty filter")
	assertions.Zero(matchNone.TotalCount)
	assertions.Empty(matchNone.Rows)
}

// TestExploreIdentityFilterPrefersEnvelopeAddressOverMergedParticipant models
// the post-merge archive: one surviving participant row backs mail sent
// through two different envelope addresses. Filtering on one alias must
// select only that alias's envelope rows, not everything the survivor
// participant touches.
func TestExploreIdentityFilterPrefersEnvelopeAddressOverMergedParticipant(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	survivorID := b.AddParticipant("alias-b@example.com", "example.com", "Survivor")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	sentViaA := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "sent via a", SentAt: base})
	b.AddRecipientWithEnvelope(sentViaA, survivorID, "from", "Survivor", "alias-a@example.com")
	b.AddTo(sentViaA, otherID, "Other")
	sentViaB := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "sent via b", SentAt: base.Add(-time.Hour)})
	b.AddRecipientWithEnvelope(sentViaB, survivorID, "from", "Survivor", "alias-b@example.com")
	receivedAtA := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "received at a", SentAt: base.Add(-2 * time.Hour)})
	b.AddFrom(receivedAtA, otherID, "Other")
	b.AddRecipientWithEnvelope(receivedAtA, survivorID, "to", "Survivor", "alias-a@example.com")
	receivedAtB := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "received at b", SentAt: base.Add(-3 * time.Hour)})
	b.AddFrom(receivedAtB, otherID, "Other")
	b.AddRecipientWithEnvelope(receivedAtB, survivorID, "cc", "Survivor", "alias-b@example.com")

	engine := buildEngine(b)
	explore := func(direction query.IdentityDirection, emailIdentifier string) *query.ExploreResponse {
		result, err := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{Identity: &query.IdentityPredicate{
				SourceID:        source,
				ParticipantIDs:  []int64{survivorID},
				EmailIdentifier: emailIdentifier,
				Direction:       direction,
			}},
			Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err)
		return result
	}

	sender := explore(query.IdentityDirectionSender, "alias-a@example.com")
	requirements.Len(sender.Rows, 1, "alias A sender filter must not match alias B's envelope")
	assertions.Equal("sent via a", sender.Rows[0].Title)

	recipient := explore(query.IdentityDirectionRecipient, "alias-a@example.com")
	requirements.Len(recipient.Rows, 1, "alias A recipient filter must not match alias B's envelope")
	assertions.Equal("received at a", recipient.Rows[0].Title)

	anyDirection := explore(query.IdentityDirectionAny, "ALIAS-A@EXAMPLE.COM")
	requirements.Len(anyDirection.Rows, 2, "envelope comparison stays case-insensitive for emails")
	assertions.Equal(int64(2), anyDirection.TotalCount)

	participantOnly := explore(query.IdentityDirectionAny, "")
	assertions.Equal(int64(4), participantOnly.TotalCount,
		"without an email identifier the participant rules stay in force")
}

// TestExploreIdentityFilterFallsBackToParticipantForRowsWithoutEnvelope locks
// in the legacy contract on the analytical path: recipient rows whose
// envelope snapshot is empty keep matching through the resolved participant
// IDs even when the filter carries an email identifier.
func TestExploreIdentityFilterFallsBackToParticipantForRowsWithoutEnvelope(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	legacySent := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "legacy sent", SentAt: base})
	b.AddFrom(legacySent, identityID, "Identity")
	unrelated := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "unrelated", SentAt: base.Add(-time.Hour)})
	b.AddFrom(unrelated, otherID, "Other")
	directChat := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "direct chat", SenderID: &identityID, SentAt: base.Add(-2 * time.Hour)})
	_ = directChat

	result, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID:        source,
			ParticipantIDs:  []int64{identityID},
			EmailIdentifier: "identity@example.com",
			Direction:       query.IdentityDirectionSender,
		}},
		Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal([]string{"legacy sent", "direct chat"},
		[]string{result.Rows[0].Title, result.Rows[1].Title},
		"empty-envelope rows and direct senders keep the participant fallback")
}

// TestExploreIdentitySenderSuppressesFallbackWhenAnyEnvelopeExists mirrors
// attribution's message-level rule on the analytical path: one populated From
// envelope makes the envelope authoritative for the whole message, so a
// coexisting legacy NULL From row must not select the message through the
// participant fallback when attribution stored it as not-from-me.
func TestExploreIdentitySenderSuppressesFallbackWhenAnyEnvelopeExists(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	mixed := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "mixed envelopes", SentAt: base})
	b.AddFrom(mixed, identityID, "Identity")
	b.AddRecipientWithEnvelope(mixed, identityID, "from", "Outside", "outside@example.net")
	legacy := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "legacy only", SentAt: base.Add(-time.Hour)})
	b.AddFrom(legacy, identityID, "Identity")

	result, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID:        source,
			ParticipantIDs:  []int64{identityID},
			EmailIdentifier: "identity@example.com",
			Direction:       query.IdentityDirectionSender,
		}},
		Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1,
		"a populated From envelope suppresses the sender participant fallback message-wide")
	assertions.Equal("legacy only", result.Rows[0].Title)
}

// TestExploreIdentityFilterMatchesEnvelopeWithoutParticipantEvidence covers
// the merge edge where no participant row carries the alias any more (the
// absorbed email vanished from every participant surface): the envelope
// snapshot alone must still select the alias's mail.
func TestExploreIdentityFilterMatchesEnvelopeWithoutParticipantEvidence(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	survivorID := b.AddParticipant("alias-b@example.com", "example.com", "Survivor")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	sentViaA := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "sent via a", SentAt: base})
	b.AddRecipientWithEnvelope(sentViaA, survivorID, "from", "Survivor", "alias-a@example.com")
	sentViaB := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "sent via b", SentAt: base.Add(-time.Hour)})
	b.AddRecipientWithEnvelope(sentViaB, survivorID, "from", "Survivor", "alias-b@example.com")
	directOnly := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "direct only", SenderID: &survivorID, SentAt: base.Add(-2 * time.Hour)})
	_ = directOnly

	result, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID:        source,
			EmailIdentifier: "alias-a@example.com",
			Direction:       query.IdentityDirectionAny,
		}},
		Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err, "an envelope-only email identity is a valid predicate without participant IDs")
	requirements.Len(result.Rows, 1)
	assertions.Equal("sent via a", result.Rows[0].Title,
		"only the alias's own envelope rows match; no participant fallback exists to widen the result")
}

// TestExploreIdentityFilterLegacyCacheWithoutEnvelopeColumnFallsBack proves a
// committed cache written before the envelope column existed keeps serving
// identity filters with the participant semantics instead of erroring.
func TestExploreIdentityFilterLegacyCacheWithoutEnvelopeColumnFallsBack(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.SetLegacyRecipientSchema()
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	sent := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "legacy cache sent", SentAt: base})
	b.AddFrom(sent, identityID, "Identity")
	unrelated := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "unrelated", SentAt: base.Add(-time.Hour)})
	b.AddFrom(unrelated, otherID, "Other")

	result, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID:        source,
			ParticipantIDs:  []int64{identityID},
			EmailIdentifier: "identity@example.com",
			Direction:       query.IdentityDirectionSender,
		}},
		Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err, "a pre-v17 cache without the envelope column must not error")
	requirements.Len(result.Rows, 1)
	assertions.Equal("legacy cache sent", result.Rows[0].Title)
}

func TestExploreIdentityPredicateScopesCountsGroupsSelectionAndSearchCandidates(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	matchingFirst := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "matching first", SentAt: base})
	b.AddFrom(matchingFirst, identityID, "Identity")
	b.AddAttachment(matchingFirst, 10, "first.txt")
	matchingSecond := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "matching second", SentAt: base.Add(-time.Hour)})
	b.AddFrom(matchingSecond, identityID, "Identity")
	nonmatching := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "nonmatching", SentAt: base.Add(-2 * time.Hour)})
	b.AddFrom(nonmatching, otherID, "Other")
	b.AddAttachment(nonmatching, 20, "other.txt")
	engine := buildEngine(b)
	identityContext := query.Context{Identity: &query.IdentityPredicate{
		SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionSender,
	}}

	page, err := engine.Explore(t.Context(), query.ExploreRequest{Context: identityContext, Page: query.PageSpec{Limit: 1}})
	requirements.NoError(err)
	requirements.Len(page.Rows, 1)
	assertions.Equal("matching first", page.Rows[0].Title)
	assertions.Equal(int64(2), page.TotalCount)

	offset, err := engine.Explore(t.Context(), query.ExploreRequest{Context: identityContext, Page: query.PageSpec{Limit: 1, Offset: 1}})
	requirements.NoError(err)
	requirements.Len(offset.Rows, 1)
	assertions.Equal("matching second", offset.Rows[0].Title)
	assertions.Equal(int64(2), offset.TotalCount)

	grouped, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{Context: identityContext}, Dimension: "year",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(grouped.Rows, 1)
	assertions.Equal(int64(2), grouped.Rows[0].Count)

	selection, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{Context: identityContext},
	})
	requirements.NoError(err)
	assertions.Equal(int64(2), selection.Count)
	assertions.Equal(int64(1), selection.FileCount)

	exploreFiles, err := engine.ExploreFiles(t.Context(), query.ExploreFilesRequest{
		Explore: query.ExploreRequest{Context: identityContext}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(exploreFiles.Files, 1)
	assertions.Equal("first.txt", exploreFiles.Files[0].Filename)
	assertions.Equal(int64(1), exploreFiles.TotalCount)

	generation := int64(7)
	for _, test := range []struct {
		name   string
		search query.SearchSpec
	}{
		{name: "full text", search: query.SearchSpec{Mode: query.SearchFullText, Query: "match", CandidateMessageIDs: []int64{matchingFirst, nonmatching}, LexicalIndexRevision: "fts5:test"}},
		{name: "semantic", search: query.SearchSpec{Mode: query.SearchSemantic, Query: "match", CandidateMessageIDs: []int64{matchingFirst, nonmatching}, VectorGeneration: &generation}},
		{name: "hybrid", search: query.SearchSpec{Mode: query.SearchHybrid, Query: "match", CandidateMessageIDs: []int64{matchingFirst, nonmatching}, LexicalIndexRevision: "fts5:test", VectorGeneration: &generation}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, searchErr := engine.Explore(t.Context(), query.ExploreRequest{
				Context: identityContext, Search: test.search, Page: query.PageSpec{Limit: 10},
			})
			require.NoError(t, searchErr)
			require.Len(t, result.Rows, 1)
			assert.Equal(t, matchingFirst, *result.Rows[0].AnchorMessageID)
		})
	}

	matchCounts, err := engine.ExploreMatchCounts(t.Context(), query.ExploreMatchCountsRequest{
		Explore: query.ExploreRequest{Context: identityContext, Search: query.SearchSpec{
			Mode: query.SearchFullText, Query: "match", CandidateMessageIDs: []int64{matchingFirst, nonmatching}, LexicalIndexRevision: "fts5:test",
		}},
		RowKeys: []string{"source:1:message:msg1", "source:1:message:msg3"},
	})
	requirements.NoError(err)
	assertions.Equal(map[string]int64{"source:1:message:msg1": 1, "source:1:message:msg3": 0}, matchCounts.Counts)
	assertions.NotEqual(matchingSecond, nonmatching)
}

func TestExploreIdentityPredicateScopesRelationshipTimeline(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	sourceA := b.AddSource("archive-a@example.com")
	sourceB := b.AddSource("archive-b@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	counterpartID := b.AddParticipant("counterpart@example.org", "example.org", "Counterpart")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	matching := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "matching", SentAt: base})
	b.AddFrom(matching, identityID, "Identity")
	b.AddTo(matching, counterpartID, "Counterpart")
	nonmatching := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "nonmatching", SentAt: base.Add(-time.Hour)})
	b.AddFrom(nonmatching, otherID, "Other")
	b.AddTo(nonmatching, counterpartID, "Counterpart")
	otherSource := b.AddMessage(parquettest.MessageOpt{SourceID: sourceB, Subject: "other source", SentAt: base.Add(time.Hour)})
	b.AddFrom(otherSource, identityID, "Identity")
	b.AddTo(otherSource, counterpartID, "Counterpart")

	result, err := buildEngine(b).RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{
		CanonicalID: counterpartID,
		Context: query.Context{SourceIDs: []int64{sourceA}, Identity: &query.IdentityPredicate{
			SourceID: sourceA, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionSender,
		}},
		Limit: 10,
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal("matching", result.Rows[0].Title)
	assertions.Equal(sourceA, result.Rows[0].SourceID)
	assertions.Equal(int64(1), result.TotalCount)
}

func TestExploreIdentityPredicateScopesPeopleGrouping(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	counterpartID := b.AddParticipant("counterpart@example.org", "example.org", "Counterpart")

	matching := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "matching"})
	b.AddFrom(matching, identityID, "Identity")
	b.AddTo(matching, counterpartID, "Counterpart")
	nonmatching := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "nonmatching"})
	b.AddFrom(nonmatching, otherID, "Other")
	b.AddTo(nonmatching, counterpartID, "Counterpart")

	result, err := buildEngine(b).SearchPeople(t.Context(), query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID: source, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionSender,
		}}},
		Sort: query.SortSpec{Field: "activity_count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.ElementsMatch([]int64{identityID, counterpartID}, []int64{result.Rows[0].ID, result.Rows[1].ID})
	assertions.NotContains([]int64{result.Rows[0].ID, result.Rows[1].ID}, otherID)
	assertions.Equal(int64(2), result.TotalCount)
}

func TestExploreKeepsDurableCallsAsIndividualItemsInsideChatConversations(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	voice := b.AddSourceWithType("voice@example.com", "google_voice")
	caller := b.AddPhoneParticipant("+15550000002", "Test Caller")
	const conversationID = int64(902)
	for _, messageType := range []string{
		"google_voice_call",
		"google_voice_voicemail",
		"synctech_sms_call",
	} {
		b.AddMessage(parquettest.MessageOpt{
			SourceID: voice, ConversationID: conversationID,
			ConversationType: "direct_chat", MessageType: messageType,
			SenderID: &caller,
		})
	}

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 3, "durable call and voicemail records must not collapse into a chat row")
	for _, row := range response.Rows {
		assert.Equal(query.EntryItem, row.Kind)
		assert.Equal(int64(1), row.MessageCount)
	}
}

func TestExploreAggregatesRCSFragmentsIntoOneConversation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	rcsSource := b.AddSourceWithType("rcs@example.com", "synctech_sms")
	sender := b.AddPhoneParticipant("+15550000006", "RCS Contact")
	const conversationID = int64(904)
	for range 3 {
		b.AddMessage(parquettest.MessageOpt{
			SourceID: rcsSource, ConversationID: conversationID,
			ConversationType: "direct_chat", ConversationTitle: "RCS chat",
			MessageType: "rcs", SenderID: &sender,
		})
	}

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Equal(query.EntryConversation, response.Rows[0].Kind)
	assert.Equal(int64(3), response.Rows[0].MessageCount)
}

func TestExploreIncludesDirectSendersAndConversationMembership(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	beeper := b.AddSourceWithType("beeper@example.com", "beeper")
	alice := b.AddPhoneParticipant("+15550000003", "Alice")
	bob := b.AddPhoneParticipant("+15550000004", "Bob")
	carol := b.AddParticipant("carol@members.example", "members.example", "Carol")
	const conversationID = int64(903)
	for i := range 2 {
		sender := alice
		if i == 1 {
			sender = bob
		}
		b.AddMessage(parquettest.MessageOpt{
			SourceID: beeper, ConversationID: conversationID,
			ConversationType: "direct_chat", ConversationTitle: "Beeper chat",
			MessageType: "beeper", SenderID: &sender,
		})
	}
	b.AddConversationParticipant(conversationID, alice)
	b.AddConversationParticipant(conversationID, bob)
	b.AddConversationParticipant(conversationID, carol)

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Equal([]int64{alice, bob, carol}, response.Rows[0].ParticipantIDs)
	assert.Equal([]string{"Alice", "Bob", "Carol"}, response.Rows[0].ParticipantLabels)

	memberResponse, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{carol}},
	})
	require.NoError(err)
	require.Len(memberResponse.Rows, 1, "conversation membership must participate in person context")

	domainResponse, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{Domains: []string{"members.example"}},
	})
	require.NoError(err)
	require.Len(domainResponse.Rows, 1, "conversation membership domains must participate in domain context")
}

func TestExploreReturnsSearchIndexProvenance(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	messageID := b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, Subject: "Needle"})
	engine := buildEngine(b)
	generation := int64(17)

	tests := []struct {
		name        string
		search      query.SearchSpec
		wantLexical string
		wantVector  *int64
	}{
		{name: "none", search: query.SearchSpec{}},
		{
			name: "full text",
			search: query.SearchSpec{
				Mode: query.SearchFullText, Query: "needle", CandidateMessageIDs: []int64{messageID},
				LexicalIndexRevision: "fts5:23",
			},
			wantLexical: "fts5:23",
		},
		{
			name: "semantic",
			search: query.SearchSpec{
				Mode: query.SearchSemantic, Query: "needle", CandidateMessageIDs: []int64{messageID},
				VectorGeneration: &generation,
			},
			wantVector: &generation,
		},
		{
			name: "hybrid",
			search: query.SearchSpec{
				Mode: query.SearchHybrid, Query: "needle", CandidateMessageIDs: []int64{messageID},
				LexicalIndexRevision: "fts5:23", VectorGeneration: &generation,
			},
			wantLexical: "fts5:23", wantVector: &generation,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, err := engine.Explore(t.Context(), query.ExploreRequest{Search: tt.search})
			require.NoError(err)
			assert.Equal(tt.wantLexical, response.SearchProvenance.LexicalIndexRevision)
			assert.Equal(tt.wantVector, response.SearchProvenance.VectorGeneration)
		})
	}
}

func TestExploreRejectsModeInapplicableSearchFields(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	messageID := b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, Subject: "Needle"})
	engine := buildEngine(b)
	generation := int64(17)

	tests := []struct {
		name   string
		search query.SearchSpec
	}{
		{name: "none query", search: query.SearchSpec{Query: "needle"}},
		{name: "none explicit empty candidates", search: query.SearchSpec{CandidateMessageIDs: []int64{}}},
		{name: "none nonempty candidates", search: query.SearchSpec{CandidateMessageIDs: []int64{messageID}}},
		{name: "none lexical revision", search: query.SearchSpec{LexicalIndexRevision: "fts5:23"}},
		{name: "none vector generation", search: query.SearchSpec{VectorGeneration: &generation}},
		{
			name: "full text vector generation",
			search: query.SearchSpec{
				Mode: query.SearchFullText, Query: "needle", CandidateMessageIDs: []int64{messageID},
				LexicalIndexRevision: "fts5:23", VectorGeneration: &generation,
			},
		},
		{
			name: "semantic lexical revision",
			search: query.SearchSpec{
				Mode: query.SearchSemantic, Query: "needle", CandidateMessageIDs: []int64{messageID},
				LexicalIndexRevision: "fts5:23", VectorGeneration: &generation,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := engine.Explore(t.Context(), query.ExploreRequest{Search: tt.search})
			require.ErrorIs(t, err, query.ErrInvalidExploreRequest)
		})
	}
}

func TestExploreEmptyAnalyticsDirReturnsTypedAbsentCache(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	_, err := (&Engine{DuckDBEngine: &query.DuckDBEngine{}}).Explore(t.Context(), query.ExploreRequest{})
	require.Error(err)
	require.ErrorIs(err, cachepub.ErrCacheUnavailable)
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(err, &unavailable)
	assert.Equal(cachepub.CacheAbsent, unavailable.Readiness)
}

func TestExploreRejectsUnresolvedSearchCandidatesAndProvenance(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, Subject: "Needle"})
	engine := buildEngine(b)
	generation := int64(23)

	tests := []struct {
		name   string
		search query.SearchSpec
	}{
		{
			name: "full text candidates unresolved",
			search: query.SearchSpec{Mode: query.SearchFullText,
				LexicalIndexRevision: "fts5:24"},
		},
		{
			name: "full text lexical revision unresolved",
			search: query.SearchSpec{Mode: query.SearchFullText,
				CandidateMessageIDs: []int64{}},
		},
		{
			name: "semantic candidates unresolved",
			search: query.SearchSpec{Mode: query.SearchSemantic,
				VectorGeneration: &generation},
		},
		{
			name: "semantic generation unresolved",
			search: query.SearchSpec{Mode: query.SearchSemantic,
				CandidateMessageIDs: []int64{}},
		},
		{
			name: "hybrid candidates unresolved",
			search: query.SearchSpec{Mode: query.SearchHybrid,
				LexicalIndexRevision: "fts5:24", VectorGeneration: &generation},
		},
		{
			name: "hybrid lexical revision unresolved",
			search: query.SearchSpec{Mode: query.SearchHybrid,
				CandidateMessageIDs: []int64{}, VectorGeneration: &generation},
		},
		{
			name: "hybrid generation unresolved",
			search: query.SearchSpec{Mode: query.SearchHybrid,
				CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:24"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := engine.Explore(t.Context(), query.ExploreRequest{Search: tt.search})
			require.ErrorIs(t, err, query.ErrInvalidExploreRequest)
		})
	}
}

func TestExploreResolvedEmptySearchCandidatesReturnNoRows(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, Subject: "Needle"})
	engine := buildEngine(b)
	generation := int64(23)

	searches := []query.SearchSpec{
		{Mode: query.SearchFullText, CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:24"},
		{Mode: query.SearchSemantic, CandidateMessageIDs: []int64{}, VectorGeneration: &generation},
		{Mode: query.SearchHybrid, CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:24", VectorGeneration: &generation},
	}
	for _, search := range searches {
		response, err := engine.Explore(t.Context(), query.ExploreRequest{Search: search})
		require.NoError(t, err)
		assert.Empty(t, response.Rows)
		assert.Zero(t, response.TotalCount)
	}
}

func TestExploreRejectsUnsupportedPresentationAndSort(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID})
	engine := buildEngine(b)

	tests := []struct {
		name    string
		request query.ExploreRequest
	}{
		{name: "timeline presentation", request: query.ExploreRequest{Presentation: query.PresentationTimeline}},
		{name: "unknown direction", request: query.ExploreRequest{Sort: []query.SortSpec{{Field: "sent_at", Direction: "sideways"}}}},
		{name: "unsupported field", request: query.ExploreRequest{Sort: []query.SortSpec{{Field: "message_count", Direction: "desc"}}}},
		{name: "multiple sorts", request: query.ExploreRequest{Sort: []query.SortSpec{{Field: "sent_at", Direction: "desc"}, {Field: "source_id", Direction: "asc"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := engine.Explore(t.Context(), tt.request)
			require.ErrorIs(t, err, query.ErrInvalidExploreRequest)
		})
	}
}

func TestExploreAcceptsExplicitTableDateDescending(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID})

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Presentation: query.Presentation("table"),
		Sort:         []query.SortSpec{{Field: "sent_at", Direction: "desc"}},
	})
	require.NoError(t, err)
	assert.Len(t, response.Rows, 1)
}

func TestExplorePreservesTotalCountBeyondLastPage(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	sourceID := b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{SourceID: sourceID, Subject: "Only row"})
	engine := buildEngine(b)

	response, err := engine.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 1, Offset: 10}})
	require.NoError(t, err)
	assert.Empty(t, response.Rows)
	assert.Equal(t, int64(1), response.TotalCount)
}

func entryKinds(rows []query.EntryRow) []query.EntryKind {
	kinds := make([]query.EntryKind, len(rows))
	for i := range rows {
		kinds[i] = rows[i].Kind
	}
	return kinds
}

// TestExploreCounterpartParticipantIDExcludesOwnerAndRooms verifies
// counterpart_participant_id is the smallest eligible non-owner participant.
// The owner and room have lower IDs than either person and remain in the entry.
func TestExploreCounterpartParticipantIDExcludesOwnerAndRooms(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	srcID := b.AddSource("owner@example.com")
	ownerID := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(srcID, ownerID)
	room := b.AddParticipant("room@resource.calendar.google.com", "resource.calendar.google.com", "Room")
	counterpartA := b.AddParticipant("alice@example.com", "example.com", "Alice")
	counterpartB := b.AddParticipant("bob@example.com", "example.com", "Bob")

	msgID := b.AddMessage(parquettest.MessageOpt{SourceID: srcID, IsFromMe: true})
	b.AddFrom(msgID, ownerID, "Owner")
	b.AddTo(msgID, room, "Room")
	b.AddTo(msgID, counterpartA, "Alice")
	b.AddTo(msgID, counterpartB, "Bob")

	fast, legacy := runExploreBothPaths(t, buildEngine(b), query.ExploreRequest{})
	for _, response := range []*query.ExploreResponse{fast, legacy} {
		require.Len(response.Rows, 1)
		require.NotNil(response.Rows[0].CounterpartParticipantID)
		assert.Equal(min(counterpartA, counterpartB), *response.Rows[0].CounterpartParticipantID)
		assert.Empty(response.Rows[0].CounterpartLabel)
		assert.Contains(response.Rows[0].ParticipantIDs, room)
	}
}

func TestExploreCounterpartCorrectOnSmallPages(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	a := b.AddParticipant("a@example.com", "example.com", "A")
	bID := b.AddParticipant("b@example.com", "example.com", "B")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "first", SentAt: base, IsFromMe: true, OwnerParticipantID: &a})
	b.AddFrom(first, a, "A")
	b.AddTo(first, bID, "B")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "second", SentAt: base.Add(time.Hour), IsFromMe: true, OwnerParticipantID: &bID})
	b.AddFrom(second, bID, "B")
	b.AddTo(second, a, "A")
	b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "unrelated", SentAt: base.Add(2 * time.Hour)})
	const conversation = int64(900)
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversation, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat", SentAt: base.Add(3 * time.Hour), SenderID: &a, IsFromMe: true, OwnerParticipantID: &a})
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversation, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat", SentAt: base.Add(4 * time.Hour), SenderID: &bID})
	b.AddConversationParticipant(conversation, a)
	b.AddConversationParticipant(conversation, bID)
	engine := buildEngine(b)
	want := []*int64{&bID, nil, &a, &bID}
	for _, page := range []query.PageSpec{{Limit: 10}, {Limit: 1}, {Limit: 1, Offset: 1}, {Limit: 1, Offset: 2}, {Limit: 1, Offset: 3}} {
		fast, legacy := runExploreBothPaths(t, engine, query.ExploreRequest{Page: page})
		assert.Equal(t, legacy, fast)
		end := min(page.Offset+page.Limit, len(want))
		require.Len(t, fast.Rows, end-page.Offset)
		for i, row := range fast.Rows {
			assert.Equal(t, want[page.Offset+i], row.CounterpartParticipantID)
		}
	}
}

// TestExploreCounterpartParticipantIDNilWhenOwnerOnly verifies an entry whose
// only participant is the owner (e.g. a self-addressed note) yields a nil
// counterpart rather than falling back to the owner's own ID.
func TestExploreCounterpartParticipantIDNilWhenOwnerOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	srcID := b.AddSource("owner@example.com")
	ownerID := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(srcID, ownerID)

	msgID := b.AddMessage(parquettest.MessageOpt{SourceID: srcID, IsFromMe: true})
	b.AddFrom(msgID, ownerID, "Owner")
	b.AddTo(msgID, ownerID, "Owner")

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Nil(t, response.Rows[0].CounterpartParticipantID)
}

// TestExploreCounterpartSkipsOwnerIdentityFromAnotherSource pins the
// person-level owner semantics for counterpart selection in a multi-source
// archive (see buildExploreSQL and the relationship index): an address confirmed
// as an owner identity on source A is never "the other side" of a source-B
// entry. The source-A identity has the smallest raw participant ID, so
// source-scoped owner filtering would regress to picking it. Cross-account
// self-mail with no third participant must yield a nil counterpart, not the
// owner's other address.
func TestExploreCounterpartSkipsOwnerIdentityFromAnotherSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	srcA := b.AddSource("owner@personal.example")
	srcB := b.AddSource("owner@work.example")
	personalID := b.AddParticipant("owner@personal.example", "personal.example", "Owner Personal")
	workID := b.AddParticipant("owner@work.example", "work.example", "Owner Work")
	b.AddOwnerParticipant(srcA, personalID)
	b.AddOwnerParticipant(srcB, workID)
	bobID := b.AddParticipant("bob@example.com", "example.com", "Bob")

	forwardID := b.AddMessage(parquettest.MessageOpt{SourceID: srcB, Subject: "Forwarded with Bob"})
	b.AddFrom(forwardID, personalID, "Owner Personal")
	b.AddTo(forwardID, workID, "Owner Work")
	b.AddTo(forwardID, bobID, "Bob")

	selfMailID := b.AddMessage(parquettest.MessageOpt{SourceID: srcB, Subject: "Note to self"})
	b.AddFrom(selfMailID, personalID, "Owner Personal")
	b.AddTo(selfMailID, workID, "Owner Work")

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{SourceIDs: []int64{srcB}},
	})
	require.NoError(err)
	require.Len(response.Rows, 2)

	counterpartsBySubject := make(map[string]*int64, len(response.Rows))
	for _, row := range response.Rows {
		counterpartsBySubject[row.Title] = row.CounterpartParticipantID
	}
	require.Contains(counterpartsBySubject, "Forwarded with Bob")
	require.NotNil(counterpartsBySubject["Forwarded with Bob"])
	assert.Equal(bobID, *counterpartsBySubject["Forwarded with Bob"],
		"the source-A owner identity must be skipped even though it has the smallest participant ID")
	require.Contains(counterpartsBySubject, "Note to self")
	assert.Nil(counterpartsBySubject["Note to self"],
		"cross-account self-mail has no counterpart")
}

// TestExploreCounterpartParticipantIDNilWhenOwnerUnknown verifies that when
// no owner_participants rows exist at all (the owner set is unknown), the
// column is nil rather than guessing the smallest participant ID overall —
// the exact heuristic this field replaces.
func TestExploreCounterpartParticipantIDNilWhenOwnerUnknown(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	srcID := b.AddSource("archive@example.com")
	senderID := b.AddParticipant("alice@example.com", "example.com", "Alice")
	recipientID := b.AddParticipant("bob@example.com", "example.com", "Bob")

	msgID := b.AddMessage(parquettest.MessageOpt{SourceID: srcID})
	b.AddFrom(msgID, senderID, "Alice")
	b.AddTo(msgID, recipientID, "Bob")

	response, err := buildEngine(b).Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	require.Len(response.Rows, 1)
	assert.Nil(t, response.Rows[0].CounterpartParticipantID)
}

// TestExploreCoverageParticipantFilterMatchesExploreAcrossClusters guards that
// the coverage population widens a participant filter across the whole identity
// cluster, so the coverage message-ID set for a canonical participant filter
// matches Explore's set for the same filter — both include alias-owned
// messages. Before the fix, coverage omitted alias-only messages and disagreed
// with Explore.
func TestExploreCoverageParticipantFilterMatchesExploreAcrossClusters(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	canonical := b.AddParticipant("alice@example.com", "example.com", "Alice")
	alias := b.AddParticipant("alice@work.example", "work.example", "Alice (Work)")
	b.LinkCluster(canonical, alias)

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	toCanonical := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when})
	b.AddTo(toCanonical, canonical, "Alice")
	toAliasFirst := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(time.Hour)})
	b.AddTo(toAliasFirst, alias, "Alice (Work)")
	toAliasSecond := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(2 * time.Hour)})
	b.AddTo(toAliasSecond, alias, "Alice (Work)")
	engine := buildEngine(b)
	ctx := t.Context()

	filter := query.Context{ParticipantIDs: []int64{canonical}}

	var coverageIDs []int64
	_, err := engine.ExploreCoverage(ctx, query.ExploreCoverageRequest{Context: filter, BatchSize: 10},
		func(messageIDs []int64) error {
			coverageIDs = append(coverageIDs, messageIDs...)
			return nil
		})
	require.NoError(err)
	assert.Equal([]int64{toCanonical, toAliasFirst, toAliasSecond}, coverageIDs,
		"coverage must include alias-owned messages under a canonical-ID filter")

	explored, err := engine.Explore(ctx, query.ExploreRequest{Context: filter, Page: query.PageSpec{Limit: 10}})
	require.NoError(err)
	exploreIDs := make([]int64, 0, len(explored.Rows))
	for _, row := range explored.Rows {
		require.NotNil(row.AnchorMessageID)
		exploreIDs = append(exploreIDs, *row.AnchorMessageID)
	}
	assert.ElementsMatch(coverageIDs, exploreIDs,
		"coverage and Explore must resolve the same message set for the same filter")
}

// TestExploreAdditionalParticipantGroupsIntersectRatherThanUnion proves that
// drilling a co-participant group (B) under an existing participant filter
// (A) narrows to entries involving BOTH A and B, instead of widening to
// every entry that involves either.
func TestExploreAdditionalParticipantGroupsIntersectRatherThanUnion(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob")
	carol := b.AddParticipant("carol@example.com", "example.com", "Carol")

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	onlyAlice := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when})
	b.AddFrom(onlyAlice, alice, "Alice")
	b.AddTo(onlyAlice, carol, "Carol")
	onlyBob := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(time.Hour)})
	b.AddFrom(onlyBob, bob, "Bob")
	b.AddTo(onlyBob, carol, "Carol")
	both := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(2 * time.Hour)})
	b.AddFrom(both, alice, "Alice")
	b.AddTo(both, bob, "Bob")
	engine := buildEngine(b)
	ctx := t.Context()

	response, err := engine.Explore(ctx, query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alice}, AdditionalParticipantGroups: [][]int64{{bob}}},
		Page:    query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	require.Len(response.Rows, 1, "only the entry involving both Alice and Bob must match the conjunction")
	require.NotNil(response.Rows[0].AnchorMessageID)
	assert.Equal(both, *response.Rows[0].AnchorMessageID)
	assert.Equal(int64(1), response.TotalCount)

	aliceOnly, err := engine.Explore(ctx, query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alice}}, Page: query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	assert.Len(aliceOnly.Rows, 2, "sanity check: the base Alice filter alone matches both Alice entries")
}

// TestExploreAdditionalDomainGroupsIntersectRatherThanUnion is the domain
// analogue of TestExploreAdditionalParticipantGroupsIntersectRatherThanUnion.
func TestExploreAdditionalDomainGroupsIntersectRatherThanUnion(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@domain-a.example", "domain-a.example", "Alice")
	bob := b.AddParticipant("bob@domain-b.example", "domain-b.example", "Bob")
	carol := b.AddParticipant("carol@domain-c.example", "domain-c.example", "Carol")

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	onlyA := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when})
	b.AddFrom(onlyA, alice, "Alice")
	b.AddTo(onlyA, carol, "Carol")
	onlyB := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(time.Hour)})
	b.AddFrom(onlyB, bob, "Bob")
	b.AddTo(onlyB, carol, "Carol")
	both := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(2 * time.Hour)})
	b.AddFrom(both, alice, "Alice")
	b.AddTo(both, bob, "Bob")
	engine := buildEngine(b)
	ctx := t.Context()

	response, err := engine.Explore(ctx, query.ExploreRequest{
		Context: query.Context{
			Domains:                []string{"DOMAIN-A.EXAMPLE", "absent.example"},
			AdditionalDomainGroups: [][]string{{"DOMAIN-B.EXAMPLE", "missing.example"}},
		},
		Page: query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	require.Len(response.Rows, 1, "only the entry touching both domains must match the conjunction")
	require.NotNil(response.Rows[0].AnchorMessageID)
	assert.Equal(both, *response.Rows[0].AnchorMessageID)
}

// TestExploreAdditionalParticipantGroupExpandsThroughIdentityClusters proves
// that a conjunctive drill-down group is identity-cluster expanded exactly
// like the primary participant filter: a non-canonical alias in the
// additional group still matches entries recorded under its canonical
// identity.
func TestExploreAdditionalParticipantGroupExpandsThroughIdentityClusters(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bobCanonical := b.AddParticipant("bob@example.com", "example.com", "Bob")
	bobAlias := b.AddParticipant("bob@work.example", "work.example", "Bob (Work)")
	b.LinkCluster(bobCanonical, bobAlias)
	carol := b.AddParticipant("carol@example.com", "example.com", "Carol")

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	onlyAlice := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when})
	b.AddFrom(onlyAlice, alice, "Alice")
	b.AddTo(onlyAlice, carol, "Carol")
	// This entry involves Bob's CANONICAL identity, never the alias.
	aliceAndBobCanonical := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: when.Add(time.Hour)})
	b.AddFrom(aliceAndBobCanonical, alice, "Alice")
	b.AddTo(aliceAndBobCanonical, bobCanonical, "Bob")
	engine := buildEngine(b)
	ctx := t.Context()

	// Filtering by Alice AND the alias must still match the entry recorded
	// against Bob's canonical identity.
	response, err := engine.Explore(ctx, query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alice}, AdditionalParticipantGroups: [][]int64{{bobAlias}}},
		Page:    query.PageSpec{Limit: 10},
	})
	require.NoError(err)
	require.Len(response.Rows, 1, "the additional group must widen the alias to its whole identity cluster")
	require.NotNil(response.Rows[0].AnchorMessageID)
	assert.Equal(aliceAndBobCanonical, *response.Rows[0].AnchorMessageID)
}

func TestExploreSenderLabelsUseEnvelopeAndDirectSender(t *testing.T) {
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob")
	first := b.AddMessage(parquettest.MessageOpt{})
	b.AddFrom(first, alice, "Personal Alias")
	preferred := b.AddMessage(parquettest.MessageOpt{SenderID: &bob})
	b.AddFrom(preferred, alice, "Alice")
	direct := b.AddMessage(parquettest.MessageOpt{SenderID: &alice})
	phoneSender := b.AddPhoneParticipant("+12025550123", "")
	phone := b.AddMessage(parquettest.MessageOpt{SenderID: &phoneSender})
	emailSender := b.AddParticipant("sender@example.com", "example.com", "")
	email := b.AddMessage(parquettest.MessageOpt{SenderID: &emailSender})
	deletedAt := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
	deleted := b.AddMessage(parquettest.MessageOpt{SenderID: &alice, DeletedFromSourceAt: &deletedAt})
	unknown := b.AddMessage(parquettest.MessageOpt{})
	chatSource := b.AddSourceWithType("+12025550100", "imessage")
	chat := b.AddMessage(parquettest.MessageOpt{SourceID: chatSource, SenderID: &alice, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat"})
	labels := map[int64]string{first: "Personal Alias", preferred: "Alice", direct: "Alice", phone: "+12025550123", email: "sender@example.com", deleted: "Alice", unknown: "", chat: "Alice"}
	engine := buildEngine(b)
	assert := assert.New(t)
	fast, legacy := runExploreBothPaths(t, engine, query.ExploreRequest{Context: query.Context{Deletion: query.DeletionAny}, Page: query.PageSpec{Limit: 20}})
	assert.Equal(legacy, fast)
	actual := make(map[int64]string)
	for _, row := range fast.Rows {
		actual[*row.AnchorMessageID] = row.SenderLabel
		switch *row.AnchorMessageID {
		case first, preferred, direct, chat, deleted:
			assert.Equal(&alice, row.SenderParticipantID)
		case unknown:
			assert.Nil(row.SenderParticipantID)
		}
	}
	assert.Equal(labels, actual)
}

func TestPageSenderLabelsAggregationIsBounded(t *testing.T) {
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	recipient := b.AddParticipant("recipient@example.com", "example.com", "Recipient")
	for range 200 {
		id := b.AddMessage(parquettest.MessageOpt{})
		b.AddFrom(id, sender, "Sender")
		b.AddTo(id, recipient, "Recipient")
		b.AddAttachment(id, 10, "example.pdf")
	}
	e := buildEngine(b)
	for _, variant := range []struct {
		name   string
		legacy bool
		person bool
	}{
		{name: "explore/fast"},
		{name: "explore/legacy", legacy: true},
		{name: "files/fast"},
		{name: "files/legacy", legacy: true},
		{name: "files/person/fast", person: true},
		{name: "files/person/legacy", legacy: true, person: true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			e.exploreFastPathDisabled = variant.legacy
			profile, err := profileQuery(t, e, func() error {
				if strings.HasPrefix(variant.name, "explore/") {
					_, err := e.Explore(t.Context(), query.ExploreRequest{Page: query.PageSpec{Limit: 1, Offset: 100}})
					return err
				}
				request := query.FileSearchRequest{Page: query.PageSpec{Limit: 1, Offset: 100}}
				if variant.person {
					request.Person = &query.PersonFileScope{ParticipantIDs: []int64{recipient}, Directions: []query.PersonFileDirection{query.PersonFileToPerson}}
				}
				_, err := e.SearchFiles(t.Context(), request)
				return err
			})
			require.NoError(err)
			matched := 0
			var inspect func(domainPopulationProfile)
			inspect = func(operator domainPopulationProfile) {
				if strings.Contains(strings.ToLower(strings.ReplaceAll(fmt.Sprint(operator.ExtraInfo["Aggregates"]), `"`, "")), "first(") {
					matched++
					assert.LessOrEqual(operator.IntermediateRows, int64(1), "sender aggregation must be limited to the requested page")
				}
				for _, child := range operator.Children {
					inspect(child)
				}
			}
			inspect(profile)
			require.Positive(matched, "profile must include sender aggregation")
		})
	}
}
