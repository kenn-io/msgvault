package analytics

import (
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
)

func TestDuckDBUnnamedParticipantsAcrossViews(t *testing.T) {
	for _, tc := range []struct {
		name, source, messageType, identifier, value string
		additionalLINE                               bool
	}{
		{"x", "x_archive", "x_dm", "x_user", "2", true},
		{"line", "line", "line", "line", "line-id", false},
		{"sms", "synctech_sms", "sms", "synctech_sms", "72345", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			b := parquettest.NewBuilder(t)
			source := b.AddSourceWithType("1", tc.source)
			participant := b.AddParticipant("", "", "")
			b.AddParticipantIdentifier(participant, tc.identifier, tc.value, tc.value, true)
			if tc.additionalLINE {
				b.AddParticipantIdentifier(participant, "line", "line-id", "line-id", false)
			}
			b.AddMessage(parquettest.MessageOpt{MessageType: tc.messageType, SourceID: source, SenderID: &participant, ConversationID: 701, ConversationType: "direct_chat"})
			explicit := b.AddMessage(parquettest.MessageOpt{MessageType: tc.messageType, SourceID: source, SenderID: &participant, ConversationID: 701, ConversationType: "direct_chat"})
			b.AddFrom(explicit, participant, "")
			b.AddConversationParticipant(701, participant)
			engine := buildEngine(b)
			messages, err := engine.ListConversationMessages(t.Context(), 701, query.TextFilter{})
			require.NoError(err)
			require.Len(messages, 2)
			for _, message := range messages {
				assert.Equal(tc.value, message.FromName)
			}
			groups, err := engine.TextAggregate(t.Context(), query.TextViewContactNames, query.TextAggregateOptions{})
			require.NoError(err)
			require.Len(groups, 1)
			assert.Equal(tc.value, groups[0].Key)
			conversations, err := engine.ListConversations(t.Context(), query.TextFilter{ContactName: groups[0].Key})
			require.NoError(err)
			require.Len(conversations, 1)
			assert.EqualValues(701, conversations[0].ConversationID)
			listed, err := engine.ListMessages(t.Context(), query.MessageFilter{})
			require.NoError(err)
			require.Len(listed, 2)
			for _, message := range listed {
				assert.Equal(tc.value, message.FromName)
			}
			q := search.Parse("")
			hits, err := engine.SearchFast(t.Context(), q, query.MessageFilter{}, 10, 0)
			require.NoError(err)
			require.Len(hits, 2)
			for _, hit := range hits {
				assert.Equal(tc.value, hit.FromName)
			}
			cached, err := engine.SearchFastWithStats(t.Context(), q, "", query.MessageFilter{}, query.ViewNoStats, 10, 0)
			require.NoError(err)
			require.Len(cached.Messages, 2)
			for _, hit := range cached.Messages {
				assert.Equal(tc.value, hit.FromName)
			}
			fast, legacy := runExploreBothPaths(t, engine, query.ExploreRequest{})
			for _, result := range []*query.ExploreResponse{fast, legacy} {
				require.Len(result.Rows, 1)
				assert.Contains(result.Rows[0].ParticipantLabels, tc.value)
			}
		})
	}
}

func TestDuckDBWithheldCaller(t *testing.T) {
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("1", "synctech_sms")
	participant := b.AddParticipant("", "", "")
	b.AddParticipantIdentifier(participant, "synctech_sms", "unknown-call:2", "", true)
	b.AddMessage(parquettest.MessageOpt{MessageType: "call", SourceID: source, SenderID: &participant, ConversationID: 701, ConversationType: "direct_chat"})
	messages, err := buildEngine(b).ListMessages(t.Context(), query.MessageFilter{})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.NotContains(t, messages[0].FromName, "unknown-call:")
}
