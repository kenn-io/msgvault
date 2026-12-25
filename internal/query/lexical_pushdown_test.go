package query_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

func TestApplyLexicalFilterPushdown(t *testing.T) {
	t.Parallel()
	rooms := []explorecatalog.ScopeValue{{ID: 101}, {ID: 102}}
	sources := []explorecatalog.ScopeValue{{ID: 1, IsSource: true}, {ID: 2, IsSource: true}}
	afterFilter := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	beforeFilter := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	afterQuery := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	beforeQuery := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		parsed    search.Query
		filters   query.Context
		matchable bool
		want      search.Query
	}{
		{
			name:      "source filter fills empty accounts",
			filters:   query.Context{SourceIDs: []int64{2, 3}},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2, 3}},
		},
		{
			name:      "source filter intersects in operator",
			parsed:    search.Query{AccountIDs: []int64{1, 2}},
			filters:   query.Context{SourceIDs: []int64{2, 3}},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2}},
		},
		{
			name:      "disjoint sources match nothing",
			parsed:    search.Query{AccountIDs: []int64{1}},
			filters:   query.Context{SourceIDs: []int64{2}},
			matchable: false,
			want:      search.Query{AccountIDs: []int64{}},
		},
		{
			name:      "scope preserves both query restrictions",
			parsed:    search.Query{AccountIDs: []int64{1, 2, 3}, ConversationIDs: []int64{103}},
			filters:   query.Context{SourceIDs: []int64{2, 3}, ConversationScope: append(sources, rooms...)},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2, 3}, ConversationIDs: []int64{103}, ConversationScope: append(sources, rooms...)},
		},
		{
			name:      "message type filter lowercases and intersects",
			parsed:    search.Query{MessageTypes: []string{"sms", "mms"}},
			filters:   query.Context{MessageTypes: []string{"SMS"}},
			matchable: true,
			want:      search.Query{MessageTypes: []string{"sms"}},
		},
		{
			name:      "disjoint message types match nothing",
			parsed:    search.Query{MessageTypes: []string{"email"}},
			filters:   query.Context{MessageTypes: []string{"sms"}},
			matchable: false,
			want:      search.Query{MessageTypes: []string{"email"}},
		},
		{
			name:      "date filters only tighten bounds",
			parsed:    search.Query{AfterDate: &afterQuery, BeforeDate: &beforeQuery},
			filters:   query.Context{After: &afterFilter, Before: &beforeFilter},
			matchable: true,
			want:      search.Query{AfterDate: &afterQuery, BeforeDate: &beforeQuery},
		},
		{
			name:      "date filters narrow open bounds",
			filters:   query.Context{After: &afterFilter, Before: &beforeFilter},
			matchable: true,
			want:      search.Query{AfterDate: &afterFilter, BeforeDate: &beforeFilter},
		},
		{
			name:   "mailing list filters preserve exact repeated groups",
			parsed: search.Query{ListIDs: []string{"target"}},
			filters: query.Context{
				MailingLists:                []string{"<target.example.test>", "<primary.example.test>"},
				AdditionalMailingListGroups: [][]string{{"<target.example.test>", "<secondary.example.test>"}},
			},
			matchable: true,
			want: search.Query{
				ListIDs: []string{"target"},
				ListIDExactGroups: [][]string{
					{"<target.example.test>", "<primary.example.test>"},
					{"<target.example.test>", "<secondary.example.test>"},
				},
			},
		},
		{
			name:      "participant and domain filters constrain candidates",
			filters:   query.Context{ParticipantIDs: []int64{5}, Domains: []string{"example.com", ""}, Deletion: query.DeletionDeleted},
			matchable: true,
			want:      search.Query{ParticipantGroups: [][]int64{{5}}, DomainGroups: [][]string{{"example.com", ""}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := tt.parsed
			matchable := query.ApplyLexicalFilterPushdown(&parsed, tt.filters)
			assert.Equal(t, tt.matchable, matchable)
			if matchable {
				assert.Equal(t, tt.want, parsed)
			}
		})
	}
}
