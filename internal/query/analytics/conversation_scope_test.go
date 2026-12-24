package analytics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestConversationScopeCountsAgreeAcrossEngines(t *testing.T) {
	t.Parallel()
	fixture := liveExploreFixture(t)
	scope, err := explorecatalog.ParseConversationScope([]string{"source:1", "conversation:900", "conversation:99999"})
	require.NoError(t, err)
	for _, engine := range []query.EntryExplorer{fixture.live, fixture.cache} {
		var counts []query.SavedViewScopeCount
		request := query.ExploreRequest{
			Context: query.Context{ConversationScope: scope}, Page: query.PageSpec{Limit: 1},
			CollectScopeCounts: func(got []query.SavedViewScopeCount) { counts = got },
		}
		page, err := engine.Explore(t.Context(), request)
		require.NoError(t, err)
		assert.Equal(t, int64(4), page.TotalCount)
		assert.Len(t, page.Rows, 1)
		assert.Equal(t, []query.SavedViewScopeCount{
			{Value: "source:1", Count: 3}, {Value: "conversation:900", Count: 1}, {Value: "conversation:99999"},
		}, counts)

		request.Context.SourceIDs = []int64{2}
		page, err = engine.Explore(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
		assert.Equal(t, int64(1), page.TotalCount)
		assert.Equal(t, []query.SavedViewScopeCount{
			{Value: "source:1"}, {Value: "conversation:900", Count: 1}, {Value: "conversation:99999"},
		}, counts)

		request.Context = query.Context{ConversationScope: scope[:1]}
		page, err = engine.Explore(t.Context(), request)
		require.NoError(t, err)
		assert.Equal(t, int64(3), page.TotalCount)
		assert.Equal(t, []query.SavedViewScopeCount{{Value: "source:1", Count: 3}}, counts)
	}
}

func TestConversationScopeNarrowsIdentityActivity(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("owner@example.com")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	b.AddOwnerParticipant(source, owner)
	now := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	for _, room := range []int64{901, 902} {
		id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: room, IsFromMe: true, SentAt: now})
		b.AddFrom(id, owner, "Owner")
		b.AddTo(id, person, "Person")
	}
	engine := buildEngine(b)
	scope, err := explorecatalog.ParseConversationScope([]string{"conversation:901"})
	require.NoError(t, err)
	for _, filters := range []query.Context{
		{ConversationScope: scope},
		{ConversationScope: scope, SourceIDs: []int64{source}},
		{ConversationScope: scope, ParticipantIDs: []int64{person}},
	} {
		people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
			Explore: query.ExploreRequest{Context: filters}, Page: query.PageSpec{Limit: 10},
		})
		require.NoError(t, err)
		require.NotEmpty(t, people.Rows)
		for _, row := range people.Rows {
			assert.Equal(t, int64(1), row.ActivityCount)
		}
		relationships, err := engine.Relationships(t.Context(), query.RelationshipsRequest{
			Context: filters, ShowAll: true, Limit: 10, Now: now,
		})
		require.NoError(t, err)
		require.Len(t, relationships.Rows, 1)
		assert.Equal(t, person, relationships.Rows[0].CanonicalID)
		assert.Equal(t, int64(1), relationships.Rows[0].Signals.SentCount)
	}
}
