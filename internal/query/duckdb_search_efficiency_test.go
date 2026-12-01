package query

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func searchSenderGroupRows(profile domainPopulationProfile) []int64 {
	var senderGroups []int64
	var visit func(domainPopulationProfile)
	visit = func(p domainPopulationProfile) {
		if strings.Contains(p.Type, "GROUP_BY") && strings.Contains(fmt.Sprint(p.ExtraInfo["Aggregates"]), `"first"`) {
			senderGroups = append(senderGroups, p.IntermediateRows)
		}
		for _, child := range p.Children {
			visit(child)
		}
	}
	visit(profile)
	return senderGroups
}

func TestMetadataSearchCachedPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	for range 4 {
		id := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
	}
	engine := b.BuildEngine()
	for _, input := range []string{"has:attachment", "invoice"} {
		t.Run(input, func(t *testing.T) {
			var result *SearchFastResult
			profile, err := profileQuery(t, engine, func() error {
				var err error
				result, err = engine.SearchFastWithStats(t.Context(), search.Parse(input), input, MessageFilter{}, ViewNoStats, 2, 0)
				return err
			})
			require.NoError(t, err)
			require.Len(t, result.Messages, 2)
			assert.Equal(t, []int64{2}, searchSenderGroupRows(profile))
			assert.Equal(t, "sender@example.com", result.Messages[0].FromEmail)
		})
	}
}

func TestMetadataSearchPageSenders(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	email := b.AddParticipant("sender@example.com", "example.com", "Email Sender")
	phone := b.AddPhoneParticipant("+12025550123", "Phone Sender")
	first := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	second := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	b.AddFrom(second, email, "Header Sender")
	engine := b.BuildEngine()
	listed, err := engine.ListMessages(t.Context(), MessageFilter{})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	senders := make(map[int64]MessageSummary, len(listed))
	for _, msg := range listed {
		senders[msg.ID] = msg
	}

	for _, tc := range []struct {
		input string
		ids   []int64
	}{
		{"has:attachment", []int64{second, first}},
		{"invoice", []int64{second, first}},
		{"Phone", []int64{first}},
		{"has:attachment | Phone", []int64{second, first}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			q := search.ParseOR(tc.input)
			for i, id := range tc.ids {
				want := senders[id]
				for _, view := range []ViewType{ViewNoStats, ViewSenders} {
					got, err := engine.SearchFastWithStats(t.Context(), q, tc.input, MessageFilter{}, view, 1, i)
					require.NoError(t, err)
					require.Len(t, got.Messages, 1)
					assert.Equal(t, int64(len(tc.ids)), got.TotalCount)
					if view == ViewSenders {
						require.NotNil(t, got.Stats)
						assert.Equal(t, int64(len(tc.ids)), got.Stats.MessageCount)
					}
					assert.Equal(t, id, got.Messages[0].ID)
					assert.Equal(t, want.FromEmail, got.Messages[0].FromEmail)
					assert.Equal(t, want.FromName, got.Messages[0].FromName)
					assert.Equal(t, want.FromPhone, got.Messages[0].FromPhone)
				}
			}
		})
	}
}
