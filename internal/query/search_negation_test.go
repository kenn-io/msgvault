package query

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestSQLiteEngineSearchNegation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	env := newTestEnv(t)

	// Standard seed messages (from SeedStandardDataSet):
	//   1: from alice@example.com, to bob+carol, labels INBOX+Work (+SPAM), subject "Hello World", size 1000, has_attach=0, Jan 15
	//   2: from alice@example.com, to bob, labels INBOX+IMPORTANT, subject "Re: Hello", size 2000, has_attach=1, Jan 16
	//   3: from alice@example.com, to bob, labels INBOX, subject "Follow up", size 1500, has_attach=0, Feb 1
	//   4: from bob@company.org, to alice, labels INBOX+Work, subject "Question", size 3000, has_attach=1, Feb 15
	//   5: from bob@company.org, to alice, labels INBOX, subject "Final", size 500, has_attach=0, Mar 1
	_, err := env.DB.ExecContext(t.Context(), `
		INSERT INTO labels (id, source_id, source_label_id, name, label_type) VALUES (99, 1, 'SPAM', 'SPAM', 'system');
		INSERT INTO message_labels (message_id, label_id) VALUES (1, 99);
		UPDATE message_bodies SET body_text = CASE message_id
			WHEN 1 THEN 'quarterly update from sam about weekly digest'
			WHEN 2 THEN 'quarterly update about co-op schedule'
			WHEN 3 THEN 'quarterly follow up from alice'
			WHEN 4 THEN 'quarterly report for finance'
			WHEN 5 THEN 'final review notes'
		END;
		UPDATE messages SET snippet = CASE id
			WHEN 1 THEN 'quarterly update from sam'
			WHEN 2 THEN 'quarterly update co-op'
			WHEN 3 THEN 'quarterly follow up'
			WHEN 4 THEN 'quarterly report'
			WHEN 5 THEN 'final review'
		END;
	`)
	require.NoError(err)
	env.EnableFTS()

	t.Run("FTS Search", func(t *testing.T) {
		cases := []struct {
			query string
			want  []int64
		}{
			{"quarterly", []int64{1, 2, 3, 4}},
			{"quarterly -label:SPAM", []int64{2, 3, 4}},
			{"quarterly -label:Work", []int64{2, 3}},
			{"quarterly -from:alice@example.com", []int64{4}},
			{"quarterly -to:carol@example.com", []int64{2, 3, 4}},
			{"quarterly -sam", []int64{2, 3, 4}},
			{`quarterly -"weekly digest"`, []int64{2, 3, 4}},
			{"quarterly co-op", []int64{2}},
			{"quarterly -co-op", []int64{1, 3, 4}},
			{"quarterly -has:attachment", []int64{1, 3}},
			{"quarterly -subject:Question", []int64{1, 2, 3}},
			{"quarterly -before:2024-02-01", []int64{3, 4}},
			{"quarterly -after:2024-02-01", []int64{1, 2}},
			{"quarterly -before:2024-01-20 -before:2024-02-10", []int64{4}},
			{"quarterly -before:2024-02-10 -before:2024-01-20", []int64{4}},
			{"quarterly -after:2024-01-20 -after:2024-02-10", []int64{1, 2}},
			{"quarterly -after:2024-02-10 -after:2024-01-20", []int64{1, 2}},
			{"quarterly -larger:1800", []int64{1, 3}},
			{"quarterly -smaller:1800", []int64{2, 4}},
			{"quarterly -larger:1200 -larger:2500", []int64{1}},
			{"quarterly -larger:2500 -larger:1200", []int64{1}},
			{"quarterly -smaller:1200 -smaller:2500", []int64{4}},
			{"quarterly -smaller:2500 -smaller:1200", []int64{4}},
			{"-sam -label:Work", []int64{2, 3, 5}},
			{"-label:IMPORTANT -label:Work", []int64{3, 5}},
			{"hello - world", []int64{1}},
			{`quarterly -"!!!"`, []int64{1, 2, 3, 4}},
			{"from:alice@example.com -label:SPAM | from:bob@company.org -subject:Question", []int64{2, 3, 5}},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				q := search.ParseOR(tc.query)
				require.NoError(q.Err())
				got := env.MustSearch(q, 100, 0)
				assertMessageIDs(t, got, tc.want)
			})
		}
	})

	t.Run("SearchFast and SearchFastCount", func(t *testing.T) {
		cases := []struct {
			query string
			want  []int64
		}{
			{"quarterly -sam", []int64{2, 3, 4}},
			{"quarterly -label:SPAM", []int64{2, 3, 4}},
			{"-sam -from:bob@company.org", []int64{2, 3}},
			{"-has:attachment -label:Work", []int64{3, 5}},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				q := search.ParseOR(tc.query)
				require.NoError(q.Err())
				got, err := env.Engine.SearchFast(env.Ctx, q, MessageFilter{}, 100, 0)
				require.NoError(err)
				assertMessageIDs(t, got, tc.want)

				count, err := env.Engine.SearchFastCount(env.Ctx, q, MessageFilter{})
				require.NoError(err)
				assert.Equal(t, int64(len(tc.want)), count)
			})
		}
	})

	t.Run("SearchMessageBodies excludes negated body terms", func(t *testing.T) {
		// -label:Work removes msgs 1 and 4; -co-op independently removes msg 2, leaving only msg 3.
		q := search.Parse("quarterly -co-op -label:Work")
		require.NoError(q.Err())
		res, err := env.Engine.SearchMessageBodies(env.Ctx, q, 100, 0)
		require.NoError(err)
		assertMessageIDs(t, res.Messages, []int64{3})
	})

	t.Run("SearchMessageBodies excludes SQLite unicode61 emoji tokens", func(t *testing.T) {
		dbtest.SkipIfPostgres(t, "SQLite unicode61 emoji tokenization regression")
		_, err := env.DB.ExecContext(t.Context(), `
			UPDATE message_bodies SET body_text = CASE message_id
				WHEN 3 THEN '🫨 needle marker'
				WHEN 4 THEN 'needle only'
				ELSE body_text
			END;
		`)
		require.NoError(err)
		env.EnableFTS()

		q := search.Parse("needle -🫨")
		require.NoError(q.Err())
		res, err := env.Engine.SearchMessageBodies(env.Ctx, q, 100, 0)
		require.NoError(err)
		assertMessageIDs(t, res.Messages, []int64{4})

		// Separators that produce no unicode61 tokens remain harmless no-ops.
		for _, benign := range []string{"needle -!!!", "needle -©"} {
			qBenign := search.Parse(benign)
			require.NoError(qBenign.Err())
			resBenign, err := env.Engine.SearchMessageBodies(env.Ctx, qBenign, 100, 0)
			require.NoError(err)
			assertMessageIDs(t, resBenign.Messages, []int64{3, 4})
		}

		// Restore msg 3 and 4 bodies for subsequent subtests.
		_, err = env.DB.ExecContext(t.Context(), `
			UPDATE message_bodies SET body_text = CASE message_id
				WHEN 3 THEN 'quarterly follow up from alice'
				WHEN 4 THEN 'quarterly report for finance'
				ELSE body_text
			END;
		`)
		require.NoError(err)
		env.EnableFTS()
	})

	t.Run("Aggregate and GetTotalStats honor exclusions", func(t *testing.T) {
		// Check label and text exclusions independently so neither masks the other.
		for _, tc := range []struct {
			query string
			want  int64
		}{
			{"quarterly -label:SPAM", 3}, // msgs 2, 3, 4
			{"quarterly -co-op", 3},      // msgs 1, 3, 4
			{"quarterly -label:SPAM -co-op", 2},
		} {
			t.Run(tc.query, func(t *testing.T) {
				opts := DefaultAggregateOptions()
				opts.SearchQuery = tc.query
				rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
				require.NoError(err)
				var total int64
				for _, r := range rows {
					total += r.Count
				}
				assert.Equal(t, tc.want, total)

				stats, err := env.Engine.GetTotalStats(env.Ctx, StatsOptions{SearchQuery: opts.SearchQuery, GroupBy: ViewSenders})
				require.NoError(err)
				assert.Equal(t, tc.want, stats.MessageCount)
			})
		}
	})
}

func TestDuckDBEngineSearchNegation(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	b := NewTestDataBuilder(t)
	b.AddSource("owner@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@example.org", "example.org", "Bob")
	spamLbl := b.AddLabel("SPAM")
	inboxLbl := b.AddLabel("INBOX")

	m1 := b.AddMessage(MessageOpt{
		Subject:        "Quarterly report",
		Snippet:        "quarterly report from sam",
		MessageType:    "email",
		SentAt:         time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC),
		SizeEstimate:   5000,
		HasAttachments: true,
	})
	m2 := b.AddMessage(MessageOpt{
		Subject:        "Quarterly co-op plan",
		Snippet:        "quarterly co-op update",
		MessageType:    "email",
		SentAt:         time.Date(2024, 2, 15, 10, 0, 0, 0, time.UTC),
		SizeEstimate:   1500,
		HasAttachments: false,
	})
	m3 := b.AddMessage(MessageOpt{
		Subject:        "",
		Snippet:        "quarterly sms ping",
		MessageType:    "sms",
		SentAt:         time.Date(2024, 3, 15, 10, 0, 0, 0, time.UTC),
		SizeEstimate:   300,
		HasAttachments: false,
	})
	b.AddFrom(m1, alice, "Alice")
	b.AddTo(m1, bob, "Bob")
	b.AddMessageLabel(m1, spamLbl)
	b.AddMessageLabel(m1, inboxLbl)

	b.AddFrom(m2, bob, "Bob")
	b.AddTo(m2, alice, "Alice")
	b.AddMessageLabel(m2, inboxLbl)

	b.AddFrom(m3, bob, "Bob")
	b.AddTo(m3, alice, "Alice")

	engine := b.BuildEngine()

	cases := []struct {
		query string
		want  []int64
	}{
		{"quarterly", []int64{m1, m2, m3}},
		{"quarterly -label:SPAM", []int64{m2, m3}},
		{"quarterly -from:alice@example.com", []int64{m2, m3}},
		{"quarterly -to:bob@example.org", []int64{m2, m3}},
		{"quarterly -sam", []int64{m2, m3}},
		{"-sam", []int64{m2, m3}},
		{"quarterly -has:attachment", []int64{m2, m3}},
		{"quarterly -subject:report", []int64{m2, m3}},
		{"quarterly -message_type:sms", []int64{m1, m2}},
		{"quarterly -message_type:email", []int64{m3}},
		{"quarterly -before:2024-02-01", []int64{m2, m3}},
		{"quarterly -larger:2000", []int64{m2, m3}},
		{"quarterly -label:SPAM -message_type:sms", []int64{m2}},
	}

	for _, tc := range cases {
		t.Run("parquet/"+tc.query, func(t *testing.T) {
			q := search.ParseOR(tc.query)
			require.NoError(q.Err())

			got, err := engine.SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
			require.NoError(err)
			assertMessageIDs(t, got, tc.want)

			count, err := engine.SearchFastCount(t.Context(), q, MessageFilter{})
			require.NoError(err)
			assert.Equal(t, int64(len(tc.want)), count)

			withStats, err := engine.SearchFastWithStats(t.Context(), q, tc.query, MessageFilter{}, ViewSenders, 100, 0)
			require.NoError(err)
			assertMessageIDs(t, withStats.Messages, tc.want)
			assert.Equal(t, int64(len(tc.want)), withStats.TotalCount)
		})
	}

	t.Run("parquet/aggregate_and_stats", func(t *testing.T) {
		// Check label exclusion and text exclusion separately so removing either
		// path from buildAggregateSearchConditions or buildStatsSearchConditions fails.
		for _, tc := range []struct {
			query   string
			wantKey string
			wantCnt int64
		}{
			{"quarterly -label:SPAM", "bob@example.org", 1}, // m1 excluded by label, m3 is sms -> m2 (bob)
			{"quarterly -sam", "bob@example.org", 1},        // m1 excluded by text, m3 is sms -> m2 (bob)
			{"quarterly -co-op", "alice@example.com", 1},    // m2 excluded by text, m3 is sms -> m1 (alice)
		} {
			t.Run(tc.query, func(t *testing.T) {
				opts := DefaultAggregateOptions()
				opts.SearchQuery = tc.query
				rows, err := engine.Aggregate(t.Context(), ViewSenders, opts)
				require.NoError(err)
				require.Len(rows, 1)
				assert.Equal(t, tc.wantKey, rows[0].Key)
				assert.Equal(t, tc.wantCnt, rows[0].Count)

				stats, err := engine.GetTotalStats(t.Context(), StatsOptions{SearchQuery: tc.query, GroupBy: ViewSenders})
				require.NoError(err)
				assert.Equal(t, tc.wantCnt, stats.MessageCount)
			})
		}

		// -message_type:email opts out of the email-only default and finds the SMS message (m3).
		nonEmailOpts := DefaultAggregateOptions()
		nonEmailOpts.SearchQuery = "-message_type:email"
		nonEmailRows, err := engine.Aggregate(t.Context(), ViewSenders, nonEmailOpts)
		require.NoError(err)
		require.Len(nonEmailRows, 1)
		assert.Equal(t, int64(1), nonEmailRows[0].Count)
	})

	t.Run("parquet/recipient_stats_parity", func(t *testing.T) {
		rb := NewTestDataBuilder(t)
		rb.AddSource("owner@example.com")
		carol := rb.AddParticipant("carol@example.net", "example.net", "Carol")
		rAlice := rb.AddParticipant("alice@example.com", "example.com", "Alice")
		rBob := rb.AddParticipant("bob@example.org", "example.org", "Bob")

		// Addressed to both Alice and Bob, with neutral sender/subject/snippet.
		bothMsg := rb.AddMessage(MessageOpt{
			Subject:      "Status update",
			Snippet:      "weekly numbers",
			MessageType:  "email",
			SentAt:       time.Date(2024, 4, 1, 10, 0, 0, 0, time.UTC),
			SizeEstimate: 1200,
		})
		rb.AddFrom(bothMsg, carol, "Carol")
		rb.AddTo(bothMsg, rAlice, "Alice")
		rb.AddTo(bothMsg, rBob, "Bob")

		// Addressed only to Alice.
		aliceOnlyMsg := rb.AddMessage(MessageOpt{
			Subject:      "Private note",
			Snippet:      "budget draft",
			MessageType:  "email",
			SentAt:       time.Date(2024, 4, 2, 10, 0, 0, 0, time.UTC),
			SizeEstimate: 800,
		})
		rb.AddFrom(aliceOnlyMsg, carol, "Carol")
		rb.AddTo(aliceOnlyMsg, rAlice, "Alice")

		rEngine := rb.BuildEngine()

		for _, tc := range []struct {
			name    string
			view    ViewType
			query   string
			wantKey string
		}{
			{"recipients_-alice", ViewRecipients, "-alice", "bob@example.org"},
			{"recipient_names_-alice", ViewRecipientNames, "-alice", "Bob"},
			{"recipients_bob_-alice", ViewRecipients, "bob -alice", "bob@example.org"},
			{"recipient_names_bob_-alice", ViewRecipientNames, "bob -alice", "Bob"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				opts := DefaultAggregateOptions()
				opts.SearchQuery = tc.query
				rows, err := rEngine.Aggregate(t.Context(), tc.view, opts)
				require.NoError(err)
				require.Len(rows, 1)
				assert.Equal(t, tc.wantKey, rows[0].Key)
				assert.Equal(t, int64(1), rows[0].Count)
				assert.Equal(t, int64(1200), rows[0].TotalSize)

				stats, err := rEngine.GetTotalStats(t.Context(), StatsOptions{
					SearchQuery: tc.query,
					GroupBy:     tc.view,
				})
				require.NoError(err)
				assert.Equal(t, int64(1), stats.MessageCount)
				assert.Equal(t, int64(1200), stats.TotalSize)
			})
		}

		// Positive and excluded term matching the same recipient must match zero rows and zero stats.
		for _, view := range []ViewType{ViewRecipients, ViewRecipientNames} {
			opts := DefaultAggregateOptions()
			opts.SearchQuery = "alice -alice"
			rows, err := rEngine.Aggregate(t.Context(), view, opts)
			require.NoError(err)
			assert.Empty(t, rows)

			stats, err := rEngine.GetTotalStats(t.Context(), StatsOptions{
				SearchQuery: "alice -alice",
				GroupBy:     view,
			})
			require.NoError(err)
			assert.Equal(t, int64(0), stats.MessageCount)
		}
	})

	t.Run("sqlite_scan_fallback", func(t *testing.T) {
		dbtest.SkipIfPostgres(t, "DuckDB sqlite_scan fallback requires SQLite")
		dbPath, db := seedMessageDetailSenderFixture(t)
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO conversation_policy(conversation_id, effective_tier) VALUES (1, 'full');
			INSERT INTO labels (id, source_id, source_label_id, name, label_type) VALUES (99, 1, 'SPAM', 'SPAM', 'system');
			INSERT INTO message_labels (message_id, label_id) VALUES (1, 99);
		`)
		require.NoError(err)
		require.NoError(db.Close())
		fallback, err := NewDuckDBEngine(t.Context(), "", dbPath, nil)
		require.NoError(err)
		t.Cleanup(func() { _ = fallback.Close() })
		if !fallback.hasSQLite() {
			t.Skip("DuckDB sqlite_scanner extension unavailable")
		}

		for _, tc := range []struct {
			query string
			want  []int64
		}{
			{"-label:SPAM", []int64{2, 3, 4}},
			{`-subject:"Sender only"`, []int64{2, 3, 4}},
			{"-Explicit", []int64{1, 3, 4}},
		} {
			q := search.Parse(tc.query)
			require.NoError(q.Err())
			got, err := fallback.Search(t.Context(), q, 100, 0)
			require.NoError(err, tc.query)
			assertMessageIDs(t, got, tc.want)
		}
	})
}
