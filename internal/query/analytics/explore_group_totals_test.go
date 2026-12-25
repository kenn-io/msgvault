package analytics

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestExploreGroupTotalsMatchLiveGroups(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	gmail := b.AddSourceWithType("owner@example.test", "gmail")
	beeper := b.AddSourceWithType("chat@example.test", "beeper")
	alice := b.AddParticipant("alice@alpha.test", "alpha.test", "Alice")
	alias := b.AddParticipant("alice@beta.test", "beta.test", "Alias")
	draftPerson := b.AddParticipant("draft@delta.test", "delta.test", "Draft")
	roster := b.AddParticipant("roster@gamma.test", "gamma.test", "Roster")
	b.LinkCluster(alice, alias)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	list := "<list@example.test>"
	mail := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, SenderID: &alice, SizeEstimate: 100, SentAt: at, ListID: &list})
	b.AddTo(mail, alias, "")
	b.AddAttachment(mail, 20, "mail.txt")
	chat := b.AddMessage(parquettest.MessageOpt{SourceID: beeper, ConversationID: 500, MessageType: "beeper", SenderID: &alias, SizeEstimate: 10, SentAt: at.Add(time.Hour)})
	b.AddAttachment(chat, 30, "chat.txt")
	b.AddMessage(parquettest.MessageOpt{SourceID: beeper, ConversationID: 500, MessageType: "beeper", SenderID: &alice, SizeEstimate: 20, SentAt: at.Add(2 * time.Hour)})
	b.AddConversationParticipant(500, roster)
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, SenderID: &draftPerson, SentAt: at.Add(3 * time.Hour)})
	b.UnsentMessages = "(SELECT " + strconv.FormatInt(draft, 10) + "::BIGINT AS message_id)"
	invite := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, MessageType: "calendar_event", SenderID: &alice, ArchiveOnly: true, SentAt: at.Add(4 * time.Hour)})
	b.AddTo(invite, draftPerson, "")
	engine := buildEngine(b)
	before := at.Add(-time.Hour)
	for _, dimension := range []string{"participant", "domain"} {
		for _, field := range []string{"key", "count", "estimated_bytes", "latest_at"} {
			for _, offset := range []int{0, 1} {
				request := query.ExploreGroupRequest{Dimension: dimension, Sort: query.SortSpec{Field: field, Direction: "desc"}, Page: query.PageSpec{Limit: 2, Offset: offset}}
				got, err := engine.ExploreGroups(t.Context(), request)
				require.NoError(t, err)
				request.Explore.Context.After = &before
				want, err := engine.ExploreGroups(t.Context(), request)
				require.NoError(t, err)
				assert.Equal(t, want, got, "%s %s offset %d", dimension, field, offset)
			}
		}
	}
	for _, context := range []query.Context{
		{MailingLists: []string{list}},
		{AdditionalMailingListGroups: [][]string{{list}}},
	} {
		request := query.ExploreGroupRequest{Dimension: "participant", Explore: query.ExploreRequest{Context: context}}
		filtered, err := engine.ExploreGroups(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, filtered.Rows, 1)
		assert.EqualValues(t, 1, filtered.Rows[0].Count)
	}
}

func TestExploreGroupTotalsNullMessageSize(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "gmail")
	person := b.AddParticipant("alice@example.test", "example.test", "Alice")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &person, SentAt: at})
	b.AddAttachment(message, 100, "attachment.txt")

	pb := parquettest.NewTableBuilder(t)
	pb.RelationshipIndex = true
	b.AddMessageTables(pb)
	values := b.Messages[0].SQLValues()
	values[7] = "NULL::BIGINT"
	pb.Tables[0].Values = parquettest.FormatMessageFixture(t, parquettest.MessagesColumns, values)
	b.AddAuxiliaryTables(pb)
	b.AddAttachmentsTable(pb)
	dir, cleanup := pb.Build()
	t.Cleanup(cleanup)
	engine, err := Open(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })

	before := at.Add(-time.Hour)
	for _, dimension := range []string{"participant", "domain"} {
		request := query.ExploreGroupRequest{Dimension: dimension}
		cached, err := engine.ExploreGroups(t.Context(), request)
		require.NoError(t, err)
		request.Explore.Context.After = &before
		live, err := engine.ExploreGroups(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, live.Rows, 1)
		assert.Zero(t, live.Rows[0].EstimatedBytes)
		assert.Equal(t, live, cached)
	}
}
