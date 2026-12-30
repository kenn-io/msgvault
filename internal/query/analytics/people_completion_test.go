package analytics

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestPeopleCompletionRanksExactPrefixSubstringAndTypedSources(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine, exact, prefix, substring, when := newPeopleRankingFixture(t)

	response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{
		Query: "alice", Limit: 8,
	})
	require.NoError(err)
	require.Len(response.Rows, 4)
	assert.Equal([]query.PeopleCompletion{
		{ParticipantID: exact, DisplayLabel: "Alice", Kind: query.PeopleCompletionName,
			Value: "Alice", MatchValue: "alice", Source: "observed", LastAt: when},
		{ParticipantID: exact, DisplayLabel: "Alice", Kind: query.PeopleCompletionUsername,
			Value: "@alice", MatchValue: "alice", Source: "slack", LastAt: when},
		{ParticipantID: prefix, DisplayLabel: "Alice Example", Kind: query.PeopleCompletionName,
			Value: "Alice Example", MatchValue: "alice example", Source: "observed",
			LastAt: when.Add(time.Minute)},
		{ParticipantID: substring, DisplayLabel: "Malice Stone", Kind: query.PeopleCompletionName,
			Value: "Malice Stone", MatchValue: "malice stone", Source: "observed",
			LastAt: when.Add(2 * time.Minute)},
	}, response.Rows)
	assert.NotEmpty(response.CacheRevision)
}

func TestPeopleCompletionPreservesCaseAcrossLinkedAliases(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		primary string
		alias   string
	}{
		{name: "mixed case first", primary: "Alice", alias: "ALICE"},
		{name: "uppercase first", primary: "ALICE", alias: "Alice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			source := b.AddSourceWithType("archive@example.test", "gmail")
			primary := b.AddParticipant("primary@example.test", "example.test", test.primary)
			alias := b.AddParticipant("alias@example.test", "example.test", test.alias)
			b.LinkCluster(primary, alias)
			message := b.AddMessage(parquettest.MessageOpt{
				SourceID: source, SentAt: time.Date(2026, 8, 22, 9, 0, 0, 0, time.UTC),
			})
			b.AddFrom(message, primary, test.primary)
			b.AddTo(message, alias, test.alias)
			engine := buildEngine(b)

			response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{Query: "alice", Limit: 8})
			require.NoError(err)
			require.Len(response.Rows, 1)
			assert.Equal(primary, response.Rows[0].ParticipantID)
			assert.Equal(query.PeopleCompletionName, response.Rows[0].Kind)
			assert.Equal("observed", response.Rows[0].Source)
			assert.Equal("Alice", response.Rows[0].Value)
		})
	}
}

func TestPeopleCompletionMatchesPhoneDigitsAcrossLinkedAliases(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "sms")
	primary := b.AddParticipant("alice@example.test", "example.test", "Alice Example")
	alias := b.AddPhoneParticipant("+12025550123", "")
	b.LinkCluster(primary, alias)
	message := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 200, Subject: "phone fixture",
		SentAt: time.Date(2026, 8, 22, 10, 0, 0, 0, time.UTC), MessageType: "sms",
	})
	b.AddFrom(message, alias, "")
	engine := buildEngine(b)

	response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{
		Query: "(202) 555-0123", Limit: 8,
	})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, query.PeopleCompletion{
		ParticipantID: primary, DisplayLabel: "Alice Example", Kind: query.PeopleCompletionPhone,
		Value: "+12025550123", MatchValue: "+12025550123", Source: "observed",
		LastAt: time.Date(2026, 8, 22, 10, 0, 0, 0, time.UTC),
	}, response.Rows[0])
}

func TestPeopleCompletionMatchesAtPrefixedUsername(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "slack")
	participantID := b.AddParticipant("alice@example.test", "example.test", "Alice")
	b.AddParticipantIdentifier(participantID, "slack", "alice", "@alice", true)
	when := time.Date(2026, 8, 22, 11, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 201, Subject: "username fixture", SentAt: when,
	})
	b.AddFrom(message, participantID, "")
	engine := buildEngine(b)

	response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{
		Query: "@alice", Limit: 8,
	})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, query.PeopleCompletion{
		ParticipantID: participantID, DisplayLabel: "Alice", Kind: query.PeopleCompletionUsername,
		Value: "@alice", MatchValue: "alice", Source: "slack", LastAt: when,
	}, response.Rows[0])
}

func TestPeopleCompletionValidatesQueryAndLimit(t *testing.T) {
	t.Parallel()
	engine := buildEngine(parquettest.NewBuilder(t))

	tests := []query.PeopleCompletionRequest{
		{Query: "   ", Limit: 8},
		{Query: strings.Repeat("x", 257), Limit: 8},
		{Query: "alice", Limit: -1},
		{Query: "alice", Limit: 21},
	}
	for _, request := range tests {
		_, err := engine.CompletePeople(t.Context(), request)
		assert.ErrorIs(t, err, query.ErrInvalidExploreRequest, request)
	}
}

func TestPeopleCompletionUsesTemperatureBeforeRecencyForEqualTextMatches(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "gmail")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	hotID := b.AddParticipant("hot@example.test", "example.test", "Alex Hot")
	coldID := b.AddParticipant("cold@example.test", "example.test", "Alex Cold")
	b.AddOwnerParticipant(sourceID, ownerID)
	for index := range 4 {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, MessageType: "email", IsFromMe: true,
			SentAt: time.Date(2026, time.January, 1+index, 12, 0, 0, 0, time.UTC),
		})
		b.AddFrom(messageID, ownerID, "Owner")
		b.AddTo(messageID, hotID, "Alex Hot")
	}
	newerColdMessage := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, MessageType: "email", IsFromMe: true,
		SentAt: time.Date(2026, time.February, 1, 12, 0, 0, 0, time.UTC),
	})
	b.AddFrom(newerColdMessage, ownerID, "Owner")
	b.AddTo(newerColdMessage, coldID, "Alex Cold")
	engine := buildEngine(b)

	response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{
		Query: "alex", Limit: 8,
	})
	require.NoError(err)
	require.Len(response.Rows, 2)
	assert.Equal(hotID, response.Rows[0].ParticipantID,
		"temperature breaks equal-quality matches before newer activity")
	assert.Equal(coldID, response.Rows[1].ParticipantID)
}

func TestPeopleCompletionFoldsAccents(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "gmail")
	person := b.AddParticipant("person@example.test", "example.test", "Zoë")
	b.AddFrom(b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: time.Now()}), person, "Zoë")
	b.AddParticipantIdentifier(person, "slack", "jose", "@jose", true)
	b.AddParticipantIdentifier(person, "telegram", "josé", "@josé", true)
	engine := buildEngine(b)
	response, err := engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{Query: "zóe"})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, "Zoë", response.Rows[0].Value)
	row := response.Rows[0]
	rank, matches := query.PeopleCompletionMatchRank(row.Kind, "zoe", row.MatchValue)
	assert.True(t, matches)
	assert.Zero(t, rank)
	response, err = engine.CompletePeople(t.Context(), query.PeopleCompletionRequest{Query: "jos"})
	require.NoError(t, err)
	require.Len(t, response.Rows, 2)
	assert.ElementsMatch(t, []string{"jose", "josé"}, []string{response.Rows[0].MatchValue, response.Rows[1].MatchValue})
}
