package query

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func TestMetadataSearchDuckDBLazyStats(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine := newParquetEngine(t)
	q := search.Parse("after:2024-01-01")
	without, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 2, 0)
	require.NoError(err)
	require.Len(without.Messages, 2)
	assert.Nil(without.Stats)
	assert.Nil(engine.searchCacheStats, "no aggregates should be computed")
	with, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewSenders, 2, 0)
	require.NoError(err)
	require.NotNil(with.Stats)
	assert.Equal(without.Messages, with.Messages)
	assert.Equal(without.TotalCount, with.TotalCount)
	assert.Equal(with.TotalCount, with.Stats.MessageCount)
	without, err = engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 2, 0)
	require.NoError(err)
	assert.Nil(without.Stats, "cached stats must not leak into stats-free responses")
	countOnly, err := engine.SearchFastWithStats(t.Context(), q, "after:2024-01-01", MessageFilter{}, ViewNoStats, 0, 0)
	require.NoError(err)
	assert.Empty(countOnly.Messages)
	assert.Equal(with.TotalCount, countOnly.TotalCount)
}

func TestMetadataSearchCountProfile(t *testing.T) {
	t.Parallel()
	engine := newParquetEngine(t)
	for _, tc := range []struct {
		input           string
		readsRecipients bool
	}{
		{"has:attachment", false},
		{"invoice", true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			profile, err := profileQuery(t, engine, func() error {
				_, err := engine.SearchFastCount(t.Context(), search.Parse(tc.input), MessageFilter{})
				return err
			})
			require.NoError(t, err)
			var readsRecipients bool
			var visit func(domainPopulationProfile)
			visit = func(p domainPopulationProfile) {
				if filename, ok := p.ExtraInfo["Filename(s)"].(string); p.Type == "TABLE_SCAN" && ok && filepath.Base(filepath.Dir(filename)) == "message_recipients" {
					readsRecipients = true
				}
				for _, child := range p.Children {
					visit(child)
				}
			}
			visit(profile)
			assert.Equal(t, tc.readsRecipients, readsRecipients)
		})
	}
}

func TestMetadataSearchPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	for range 20 {
		id := b.AddMessage(MessageOpt{HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
	}
	engine := b.BuildEngine()
	var messages []MessageSummary
	profile, err := profileQuery(t, engine, func() error {
		var err error
		messages, err = engine.SearchFast(t.Context(), search.Parse("has:attachment"), MessageFilter{}, 2, 0)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, searchSenderGroupRows(profile))
	assert.Len(t, messages, 2)
}

func TestMetadataSearchTextPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("needle@example.com", "example.com", "Needle Sender")
	other := b.AddParticipant("needle-two@example.com", "example.com", "Needle Two")
	var ids []int64
	for i := range 6 {
		current, name := sender, "Needle Sender"
		if i == 5 {
			current, name = other, "Needle Two"
		}
		id := b.AddMessage(MessageOpt{Subject: "ordinary", SenderID: &current})
		b.AddFrom(id, current, name)
		ids = append(ids, id)
	}
	engine := b.BuildEngine()
	var messages []MessageSummary
	profile, err := profileQuery(t, engine, func() error {
		var err error
		messages, err = engine.SearchFast(t.Context(), search.Parse("needle"), MessageFilter{}, 2, 0)
		return err
	})
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, ids[5], messages[0].ID)
	assert.Equal(t, ids[4], messages[1].ID)
	assert.Equal(t, "needle-two@example.com", messages[0].FromEmail)
	assert.Equal(t, "Needle Two", messages[0].FromName)
	assert.Equal(t, "needle@example.com", messages[1].FromEmail)
	assert.Equal(t, "Needle Sender", messages[1].FromName)
	assert.ElementsMatch(t, []int64{6, 2}, searchSenderGroupRows(profile))
}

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

	for _, input := range []string{"has:attachment", "invoice", "Phone", "has:attachment | Phone"} {
		t.Run(input, func(t *testing.T) {
			q := search.ParseOR(input)
			all, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
			require.NoError(t, err)
			require.NotEmpty(t, all)
			count, err := engine.SearchFastCount(t.Context(), q, MessageFilter{})
			require.NoError(t, err)
			assert.Equal(t, int64(len(all)), count)
			for i, want := range all {
				require.Contains(t, senders, want.ID)
				listedSender := senders[want.ID]
				assert.Equal(t, want.FromEmail, listedSender.FromEmail)
				assert.Equal(t, want.FromName, listedSender.FromName)
				assert.Equal(t, want.FromPhone, listedSender.FromPhone)
				for _, view := range []ViewType{ViewNoStats, ViewSenders} {
					got, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, view, 1, i)
					require.NoError(t, err)
					require.Equal(t, []MessageSummary{want}, got.Messages)
				}
			}
			if input == "has:attachment" {
				require.Len(t, all, 2)
				assert.Equal(t, second, all[0].ID)
				assert.Equal(t, "sender@example.com", all[0].FromEmail)
				assert.Equal(t, "Header Sender", all[0].FromName)
				assert.Equal(t, first, all[1].ID)
				assert.Equal(t, "+12025550123", all[1].FromPhone)
				assert.Equal(t, "Phone Sender", all[1].FromName)
			}
		})
	}
	t.Run("filtered offset", func(t *testing.T) {
		b := NewTestDataBuilder(t)
		source := b.AddSource("first@example.com")
		otherSource := b.AddSource("second@example.com")
		sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
		for i := range 18 {
			messageSource := source
			if i >= 12 {
				messageSource = otherSource
			}
			id := b.AddMessage(MessageOpt{SourceID: messageSource})
			b.AddFrom(id, sender, "Sender")
			b.AddAttachment(id, 200, "invoice.pdf")
		}
		engine := b.BuildEngine()
		filter := MessageFilter{SourceID: &source}
		listed, err := engine.ListMessages(t.Context(), MessageFilter{SourceID: &source, Sorting: MessageSorting{Field: MessageSortByDate, Direction: SortDesc}})
		require.NoError(t, err)
		require.Len(t, listed, 12)
		q := search.Parse("has:attachment")
		page, err := engine.SearchFast(t.Context(), q, filter, 3, 5)
		require.NoError(t, err)
		require.Len(t, page, 3)
		for i, msg := range page {
			assert.Equal(t, listed[i+5].ID, msg.ID)
			assert.Equal(t, listed[i+5].FromEmail, msg.FromEmail)
			assert.Equal(t, listed[i+5].FromName, msg.FromName)
			assert.Equal(t, listed[i+5].FromPhone, msg.FromPhone)
		}
		result, err := engine.SearchFastWithStats(t.Context(), q, "has:attachment", filter, ViewSenders, 3, 5)
		require.NoError(t, err)
		assert.Equal(t, page, result.Messages)
	})
}
