package query

import (
	"database/sql"
	"fmt"
	"os"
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
			assert.Equal(t, tc.readsRecipients, strings.Contains(fmt.Sprintf("%+v", profile), "message_recipients"))
		})
	}
}

func TestMetadataSearchPageSenderProfile(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	ordinary := b.AddParticipant("ordinary@example.com", "example.com", "Ordinary Sender")
	needle := b.AddParticipant("needle@example.com", "example.com", "Needle Sender")
	var matchingID int64
	for i := range 20 {
		sender := ordinary
		if i == 0 {
			sender = needle
		}
		id := b.AddMessage(MessageOpt{HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "")
		if i == 0 {
			matchingID = id
		}
	}
	engine := b.BuildEngine()
	for _, input := range []string{"has:attachment", "needle"} {
		t.Run(input, func(t *testing.T) {
			var messages []MessageSummary
			profile, err := profileQuery(t, engine, func() error {
				var err error
				messages, err = engine.SearchFast(t.Context(), search.Parse(input), MessageFilter{}, 2, 0)
				return err
			})
			require.NoError(t, err)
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
			if input == "needle" {
				assert.Contains(t, fmt.Sprintf("%+v", profile), "message_recipients")
				require.Len(t, messages, 1)
				assert.Equal(t, matchingID, messages[0].ID)
				assert.Equal(t, "needle@example.com", messages[0].FromEmail)
			} else {
				// Sender aggregation should see only the selected page.
				assert.Equal(t, []int64{2}, senderGroups)
				assert.Len(t, messages, 2)
			}
		})
	}
}

func TestMetadataSearchNextPageAvoidsSenderRescan(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	label := b.AddLabel("inbox")
	for range 4 {
		id := b.AddMessage(MessageOpt{HasAttachments: true, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
		b.AddMessageLabel(id, label)
	}
	engine := b.BuildEngine()
	q := search.Parse("has:attachment")
	want, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 10, 0)
	require.NoError(t, err)
	require.Len(t, want, 4)
	first, err := engine.SearchFastWithStats(t.Context(), q, "has:attachment", MessageFilter{}, ViewNoStats, 2, 0)
	require.NoError(t, err)
	require.Equal(t, want[:2], first.Messages)
	first.Messages[1].Labels[0] = "changed"

	path := filepath.Join(t.TempDir(), "next-page.json")
	_, err = engine.db.ExecContext(t.Context(), "SET enable_profiling = 'json'")
	require.NoError(t, err)
	_, err = engine.db.ExecContext(t.Context(), "SET profiling_output = '"+escapePath(path)+"'")
	require.NoError(t, err)
	second, err := engine.SearchFastWithStats(t.Context(), q, "has:attachment", MessageFilter{}, ViewNoStats, 2, 1)
	require.NoError(t, err)
	assert.Equal(t, want[1:3], second.Messages)
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist, "the next page should be served without another query")
	_, err = engine.db.ExecContext(t.Context(), "PRAGMA disable_profiling")
	require.NoError(t, err)
}

func TestMetadataSearchPageSenders(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	email := b.AddParticipant("sender@example.com", "example.com", "Email Sender")
	other := b.AddParticipant("other@example.com", "example.com", "Other Sender")
	phone := b.AddPhoneParticipant("+12025550123", "Phone Sender")
	first := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	second := b.AddMessage(MessageOpt{Subject: "invoice", HasAttachments: true, SenderID: &phone})
	b.AddFrom(second, email, "Header Sender")
	b.AddFrom(second, other, "Other Sender")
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
				assert.Equal(t, listedSender.FromEmail, want.FromEmail)
				assert.Equal(t, listedSender.FromName, want.FromName)
				assert.Equal(t, listedSender.FromPhone, want.FromPhone)
				for _, view := range []ViewType{ViewNoStats, ViewSenders} {
					got, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, view, 1, i)
					require.NoError(t, err)
					assert.Equal(t, count, got.TotalCount)
					require.Equal(t, []MessageSummary{want}, got.Messages)
					if view == ViewSenders {
						require.NotNil(t, got.Stats)
						assert.Equal(t, count, got.Stats.MessageCount)
					} else {
						assert.Nil(t, got.Stats)
					}
				}
			}
			countOnly, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, ViewNoStats, 0, 0)
			require.NoError(t, err)
			assert.Empty(t, countOnly.Messages)
			assert.Equal(t, count, countOnly.TotalCount)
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
}

func TestMetadataSearchColdDirectSender(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	sender := b.AddParticipant("cold@example.com", "example.com", "Cold Sender")
	cold := b.AddMessage(MessageOpt{Subject: "cold report", HasAttachments: true, SenderID: &sender})
	b.AddMessage(MessageOpt{Subject: "full report", HasAttachments: true})
	dir, cleanup := b.Build()
	t.Cleanup(cleanup)
	files, err := filepath.Glob(filepath.Join(dir, "messages", "*", "*.parquet"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	replacement := filepath.Join(t.TempDir(), "messages.parquet")
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("COPY (SELECT *, CASE WHEN id = %d THEN 'cold' ELSE 'full' END AS conversation_tier FROM read_parquet('%s')) TO '%s' (FORMAT PARQUET)", cold, escapePath(files[0]), escapePath(replacement)))
	require.NoError(t, err)
	require.NoError(t, os.Rename(replacement, files[0]))
	republishCacheStateForTest(t, dir)
	engine, err := NewDuckDBEngine(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })

	for _, input := range []string{"has:attachment include:cold", "cold include:cold"} {
		q := search.ParseOR(input)
		want, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
		require.NoError(t, err)
		require.NotEmpty(t, want)
		got, err := engine.SearchFastWithStats(t.Context(), q, input, MessageFilter{}, ViewNoStats, 100, 0)
		require.NoError(t, err)
		assert.Equal(t, want, got.Messages)
		assert.Equal(t, "cold@example.com", got.Messages[len(got.Messages)-1].FromEmail)
		assert.Equal(t, "Cold Sender", got.Messages[len(got.Messages)-1].FromName)
	}
}

func TestMetadataSearchFilteredPagesAndSenderStats(t *testing.T) {
	t.Parallel()
	b := NewTestDataBuilder(t)
	source := b.AddSource("first@example.com")
	otherSource := b.AddSource("second@example.com")
	first := b.AddParticipant("first@example.com", "example.com", "First")
	second := b.AddParticipant("second@example.com", "example.com", "Second")
	label := b.AddLabel("Work")
	for i := range 18 {
		messageSource := source
		if i >= 12 {
			messageSource = otherSource
		}
		id := b.AddMessage(MessageOpt{SourceID: messageSource, Subject: "invoice", SizeEstimate: 100})
		b.AddFrom(id, second, "Second")
		b.AddFrom(id, first, "Zeta")
		b.AddFrom(id, first, "First")
		b.AddMessageLabel(id, label)
		b.AddAttachment(id, 200, "invoice.pdf")
	}
	engine := b.BuildEngine()
	filter := MessageFilter{SourceID: &source}
	listed, err := engine.ListMessages(t.Context(), MessageFilter{SourceID: &source, Sorting: MessageSorting{Field: MessageSortByDate, Direction: SortDesc}})
	require.NoError(t, err)
	require.Len(t, listed, 12)
	view, err := engine.QuerySQL(t.Context(), "SELECT id, from_email, from_name FROM v_messages WHERE source_id = 1 ORDER BY sent_at DESC, id DESC")
	require.NoError(t, err)
	require.Len(t, view.Rows, 12)
	for i, msg := range listed {
		assert.Equal(t, msg.ID, view.Rows[i][0])
		assert.Equal(t, msg.FromEmail, view.Rows[i][1])
		assert.Equal(t, msg.FromName, view.Rows[i][2])
	}
	for _, input := range []string{"has:attachment", "invoice"} {
		t.Run(input, func(t *testing.T) {
			q := search.Parse(input)
			page, err := engine.SearchFast(t.Context(), q, filter, 3, 5)
			require.NoError(t, err)
			require.Len(t, page, 3)
			for i, msg := range page {
				assert.Equal(t, listed[i+5].ID, msg.ID)
				assert.Equal(t, listed[i+5].FromEmail, msg.FromEmail)
				assert.Equal(t, listed[i+5].FromName, msg.FromName)
				assert.Equal(t, listed[i+5].FromPhone, msg.FromPhone)
			}
			result, err := engine.SearchFastWithStats(t.Context(), q, input, filter, ViewSenders, 3, 5)
			require.NoError(t, err)
			assert.Equal(t, page, result.Messages)
			assert.Equal(t, int64(12), result.TotalCount)
			require.NotNil(t, result.Stats)
			assert.Equal(t, &TotalStats{MessageCount: 12, ActiveMessageCount: 12, TotalSize: 1200, AttachmentCount: 12, AttachmentSize: 2400, LabelCount: 1, AccountCount: 1}, result.Stats)
		})
	}
}
