package query_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestQueryEngine_PostgresPortability exercises the three SQL shapes
// the external review flagged as failing on PostgreSQL:
//
//   - Aggregate uses `FROM ( … ) AS agg` (PG rejects unaliased derived
//     tables in FROM).
//   - GetDeletionTargetsByFilter avoids SELECT DISTINCT entirely (PG rejects
//     DISTINCT when ORDER BY references columns missing from SELECT).
//   - ListMessages sorts via expressions that textually match the
//     SELECT list (PG enforces this for SELECT DISTINCT).
//
// Runs against whichever backend testutil.NewTestStore picks up — on
// CI / dev machines that's SQLite; setting MSGVAULT_TEST_DB to a
// postgres:// DSN exercises the PG path that the bugs were specific
// to. The test never asserts on dialect-specific error text; a bug
// would surface as a generic Scan/Exec failure on PG.
func TestQueryEngine_PostgresPortability(t *testing.T) {
	t.Parallel()
	setupRequire := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "pgcompat@example.com")
	setupRequire.NoError(err, "GetOrCreateSource")

	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread 1")
	setupRequire.NoError(err, "EnsureConversation")

	aliceID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	setupRequire.NoError(err, "EnsureParticipant alice")
	bobID, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	setupRequire.NoError(err, "EnsureParticipant bob")

	labelID, err := st.EnsureLabel(t.Context(), src.ID, "Label_1", "Important", "user")
	setupRequire.NoError(err, "EnsureLabel")

	base := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := range 4 {
		mid, err := st.UpsertMessage(&store.Message{
			ConversationID:  convID,
			SourceID:        src.ID,
			SourceMessageID: gmailSourceID(i),
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: base.Add(time.Duration(i) * time.Hour), Valid: true},
			Subject:         sql.NullString{String: subjectFor(i), Valid: true},
			Snippet:         sql.NullString{String: "snippet", Valid: true},
			SizeEstimate:    int64(1000 + i*250),
		})
		setupRequire.NoError(err, "UpsertMessage")
		if i == 0 {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET has_attachments = ?, attachment_count = ? WHERE id = ?`), true, 2, mid)
			setupRequire.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), aliceID, mid)
			setupRequire.NoError(err)
		} else {
			setupRequire.NoError(st.ReplaceMessageRecipients(mid, "from", []int64{aliceID}, []string{"Alice"}), "ReplaceMessageRecipients from")
		}

		setupRequire.NoError(st.ReplaceMessageRecipients(mid, "to", []int64{bobID}, []string{"Bob"}),
			"ReplaceMessageRecipients to")

		setupRequire.NoError(st.ReplaceMessageLabels(mid, []int64{labelID}),
			"ReplaceMessageLabels")
	}

	eng := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()

	t.Run("attachment_count", func(t *testing.T) {
		result, err := eng.SearchFastWithStats(ctx, search.Parse("from:alice"), "from:alice", query.MessageFilter{}, query.ViewNoStats, 100, 0)
		require.NoError(t, err)
		require.Len(t, result.Messages, 4)
		counts := make(map[string]int)
		for _, message := range result.Messages {
			counts[message.SourceMessageID] = message.AttachmentCount
		}
		assert.Equal(t, 2, counts[gmailSourceID(0)])
		assert.Equal(t, 0, counts[gmailSourceID(1)])
	})

	t.Run("sender_search", func(t *testing.T) {
		rows, err := eng.Search(ctx, search.Parse("from:alice"), 100, 0)
		require.NoError(t, err)
		assert.Len(t, rows, 4)
	})

	t.Run("sender_name_label_page", func(t *testing.T) {
		msgs, err := eng.ListMessages(ctx, query.MessageFilter{
			Sender: "alice@example.com", SenderName: "Alice", Label: "Important",
			Sorting:    query.MessageSorting{Field: query.MessageSortByDate, Direction: query.SortDesc},
			Pagination: query.Pagination{Limit: 2, Offset: 1},
		})
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, []string{gmailSourceID(2), gmailSourceID(1)}, []string{msgs[0].SourceMessageID, msgs[1].SourceMessageID})
	})

	t.Run("pipe_or", func(t *testing.T) {
		require := require.New(t)
		rows, err := eng.Search(ctx, search.ParseOR("from:alice@example.com | subject:missing"), 50, 0)
		require.NoError(err)
		assert.Len(t, rows, 4)
	})

	// (1) Aggregate — must not error with "syntax error near ')'" on PG.
	t.Run("aggregate_senders", func(t *testing.T) {
		rows, err := eng.Aggregate(ctx, query.ViewSenders, query.AggregateOptions{
			SortField:     query.SortByCount,
			SortDirection: query.SortDesc,
			Limit:         50,
		})
		setupRequire.NoError(err, "Aggregate")
		setupRequire.NotEmpty(rows, "Aggregate returned no rows; expected at least the Alice sender bucket")
	})

	// (2) GetDeletionTargetsByFilter — must not error from a SELECT DISTINCT +
	// ORDER BY collision on PG. Use a label filter to exercise the
	// previously-multiplying join (now an EXISTS subquery).
	t.Run("gmail_ids_by_filter_label", func(t *testing.T) {
		targets, err := eng.GetDeletionTargetsByFilter(ctx, query.MessageFilter{
			SourceID: &src.ID,
			Label:    "Important",
			Sorting: query.MessageSorting{
				Field:     query.MessageSortByDate,
				Direction: query.SortDesc,
			},
		})

		setupRequire.NoError(err, "GetDeletionTargetsByFilter")
		ids := make([]string, len(targets))
		for i := range targets {
			ids[i] = targets[i].SourceMessageID
		}
		assert.Len(t, ids, 4, "label join must not multiply")
		// Confirm no duplicates after dropping DISTINCT — every message
		// row should appear exactly once because the label filter is an
		// EXISTS subquery, not a 1:N JOIN.
		seen := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			_, dup := seen[id]
			assert.False(t, dup, "duplicate id %q in result; EXISTS conversion broken", id)
			seen[id] = struct{}{}
		}
	})

	// (3) ListMessages sorted by size and subject — both previously
	// bound raw column references in ORDER BY that did not match the
	// COALESCE-wrapped expressions in the SELECT list. PG rejects that
	// combination under SELECT DISTINCT.
	for _, sort := range []struct {
		name  string
		field query.MessageSortField
	}{
		{"sort_by_size", query.MessageSortBySize},
		{"sort_by_subject", query.MessageSortBySubject},
		{"sort_by_date", query.MessageSortByDate},
	} {
		t.Run("list_messages_"+sort.name, func(t *testing.T) {
			msgs, err := eng.ListMessages(ctx, query.MessageFilter{
				SourceID: &src.ID,
				Sorting: query.MessageSorting{
					Field:     sort.field,
					Direction: query.SortDesc,
				},
				Pagination: query.Pagination{Limit: 50},
			})
			setupRequire.NoError(err, "ListMessages %s", sort.name)
			assert.Len(t, msgs, 4, "ListMessages %s", sort.name)
		})
	}
}

// TestQueryEngine_CaseInsensitiveSearch_Subject verifies that
// `subject:` terms passed through query.Engine.Search match
// case-insensitively on both SQLite and PostgreSQL. SQLite's LIKE is
// ASCII-case-insensitive by default; PostgreSQL's LIKE is
// case-sensitive, so an unwrapped `m.subject LIKE ?` would mis-miss
// rows that the equivalent store API path (which lowercases) returns.
// Bare-LIKE divergence was H3 in the codex review.
func TestQueryEngine_CaseInsensitiveSearch_Subject(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "case-search@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "case-thread", "case thread")
	require.NoError(err, "EnsureConversation")
	mid, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "case-msg-1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 7, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		Subject:         sql.NullString{String: "Quarterly Invoice", Valid: true},
		Snippet:         sql.NullString{String: "see attached", Valid: true},
		SizeEstimate:    1024,
	})
	require.NoError(err, "UpsertMessage")
	_ = mid

	eng := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()

	for _, term := range []string{"invoice", "INVOICE", "Invoice"} {
		got, err := eng.Search(ctx,
			&search.Query{SubjectTerms: []string{term}}, 50, 0)
		require.NoError(err, "Search subject=%q", term)
		assert.Len(t, got, 1, "subject:%q against stored subject %q", term, "Quarterly Invoice")
	}
}

// TestQueryEngine_MultiFromNoDuplication is the real regression guard for
// the from-side EXISTS conversion (dialect-parity-store-query-1). It builds
// ONE message that legitimately has TWO 'from' participants sharing both a
// domain and a display name — the exact shape that a plain 1:N
// message_recipients JOIN would multiply into two result rows once
// SELECT DISTINCT was dropped. It asserts that:
//
//   - ListMessages under filter.Domain returns exactly one row,
//   - ListMessages under filter.SenderName returns exactly one row, and
//   - SubAggregate (which shares buildFilterJoinsAndConditions) counts the
//     message once, not twice.
//
// Runs on whichever backend testutil.NewTestStore selects; setting
// MSGVAULT_TEST_DB to a postgres:// DSN exercises the PG path too, since
// NewPostgreSQLEngine wraps the same dialect-parameterized builder.
func TestQueryEngine_MultiFromNoDuplication(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "multifrom@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-mf", "Thread MF")
	require.NoError(err, "EnsureConversation")

	// Two distinct 'from' participants that share a domain AND a display
	// name. A single message will carry both as 'from' rows.
	const dupDomain = "dup.example"
	const dupName = "Dup Sender"
	from1, err := st.EnsureParticipant("first@"+dupDomain, dupName, dupDomain)
	require.NoError(err, "EnsureParticipant from1")
	from2, err := st.EnsureParticipant("second@"+dupDomain, dupName, dupDomain)
	require.NoError(err, "EnsureParticipant from2")
	// An unrelated message in another domain so aggregates have >1 bucket.
	otherFrom, err := st.EnsureParticipant("other@other.example", "Other", "other.example")
	require.NoError(err, "EnsureParticipant other")

	base := time.Date(2024, 7, 1, 9, 0, 0, 0, time.UTC)
	multiID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "gmail-multi-from",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: base, Valid: true},
		Subject:         sql.NullString{String: "multi from", Valid: true},
		Snippet:         sql.NullString{String: "snippet", Valid: true},
		SizeEstimate:    1234,
	})
	require.NoError(err, "UpsertMessage multi")
	// The crux: two 'from' rows on one message, both in dupDomain/dupName.
	require.NoError(st.ReplaceMessageRecipients(multiID, "from",
		[]int64{from1, from2}, []string{dupName, dupName}),
		"ReplaceMessageRecipients two from rows")

	otherID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "gmail-other-from",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: base.Add(time.Hour), Valid: true},
		Subject:         sql.NullString{String: "other from", Valid: true},
		Snippet:         sql.NullString{String: "snippet", Valid: true},
		SizeEstimate:    1000,
	})
	require.NoError(err, "UpsertMessage other")
	require.NoError(st.ReplaceMessageRecipients(otherID, "from",
		[]int64{otherFrom}, []string{"Other"}), "ReplaceMessageRecipients other")

	eng := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()

	t.Run("list_messages_domain", func(t *testing.T) {
		msgs, err := eng.ListMessages(ctx, query.MessageFilter{
			SourceID:   &src.ID,
			Domain:     dupDomain,
			Sorting:    query.MessageSorting{Field: query.MessageSortByDate, Direction: query.SortDesc},
			Pagination: query.Pagination{Limit: 50},
		})
		require.NoError(err, "ListMessages domain")
		assert.Len(t, msgs, 1, "multi-from message must appear exactly once under Domain filter")
		assert.Equal(t, multiID, msgs[0].ID, "the multi-from message")
	})

	t.Run("list_messages_sender_name", func(t *testing.T) {
		msgs, err := eng.ListMessages(ctx, query.MessageFilter{
			SourceID:   &src.ID,
			SenderName: dupName,
			Sorting:    query.MessageSorting{Field: query.MessageSortByDate, Direction: query.SortDesc},
			Pagination: query.Pagination{Limit: 50},
		})
		require.NoError(err, "ListMessages sender name")
		assert.Len(t, msgs, 1, "multi-from message must appear exactly once under SenderName filter")
		assert.Equal(t, multiID, msgs[0].ID, "the multi-from message")
	})

	// SubAggregate shares buildFilterJoinsAndConditions. Group by ViewTime
	// (one bucket per message's year — a single-valued grouping that does
	// not itself multiply) so the count isolates the Domain filter-join:
	// the multi-from message must be counted once, not once per 'from' row.
	t.Run("subaggregate_domain_count", func(t *testing.T) {
		rows, err := eng.SubAggregate(ctx,
			query.MessageFilter{SourceID: &src.ID, Domain: dupDomain},
			query.ViewTime,
			query.AggregateOptions{
				TimeGranularity: query.TimeYear,
				SortField:       query.SortByCount,
				SortDirection:   query.SortDesc,
				Limit:           50,
			},
		)
		require.NoError(err, "SubAggregate domain")
		var total int64
		for _, r := range rows {
			total += r.Count
		}
		assert.Equal(t, int64(1), total,
			"Domain sub-filter must count the multi-from message once, not per 'from' row")
	})
}

// TestQueryEngine_ListIDCaseInsensitiveParity runs on the selected test store;
// MSGVAULT_TEST_DB selects PostgreSQL, while the default SQLite path provides
// the same behavior check without requiring a local PostgreSQL service.
func TestQueryEngine_ListIDCaseInsensitiveParity(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "list-parity@example.test")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), src.ID, "list-parity-thread", "List parity")
	require.NoError(err)

	addMessage := func(sourceMessageID, listID string) int64 {
		messageID, upsertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        src.ID,
			SourceMessageID: sourceMessageID,
			MessageType:     "email",
			ListID:          sql.NullString{String: listID, Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 7, 1, 9, 0, 0, 0, time.UTC), Valid: true},
			Subject:         sql.NullString{String: sourceMessageID, Valid: true},
			SizeEstimate:    100,
		})
		require.NoError(upsertErr)
		return messageID
	}

	first := addMessage("list-lower", "<dev_1@example.test>")
	second := addMessage("list-upper", "<DEV_1@EXAMPLE.TEST>")
	addMessage("list-decoy", "<devA1@example.test>")

	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()
	filter := query.MessageFilter{ListID: "<DEV_1@EXAMPLE.TEST>"}

	rows, err := engine.Aggregate(ctx, query.ViewLists, query.DefaultAggregateOptions())
	require.NoError(err)
	require.Len(rows, 2)
	assert.Equal(t, int64(2), rows[0].Count)

	messages, err := engine.ListMessages(ctx, filter)
	require.NoError(err)
	require.Len(messages, 2)
	assert.ElementsMatch(t, []int64{first, second}, []int64{messages[0].ID, messages[1].ID})

	subRows, err := engine.SubAggregate(ctx, filter, query.ViewTime, query.AggregateOptions{
		TimeGranularity: query.TimeYear,
		SortField:       query.SortByCount,
		SortDirection:   query.SortDesc,
		Limit:           10,
	})
	require.NoError(err)
	require.Len(subRows, 1)
	assert.Equal(t, int64(2), subRows[0].Count)
}

// TestQueryEngine_ListIDFilterCaseOnly verifies that list: and -list: ignore
// case only, keeping accented and unaccented characters distinct.
func TestQueryEngine_ListIDFilterCaseOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "list-case-only@example.test")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), src.ID, "list-case-only-thread", "List case only")
	require.NoError(err)

	addMessage := func(sourceMessageID, listID string) int64 {
		messageID, upsertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        src.ID,
			SourceMessageID: sourceMessageID,
			MessageType:     "email",
			ListID:          sql.NullString{String: listID, Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 7, 1, 9, 0, 0, 0, time.UTC), Valid: true},
			Subject:         sql.NullString{String: sourceMessageID, Valid: true},
			SizeEstimate:    100,
		})
		require.NoError(upsertErr)
		return messageID
	}

	plain := addMessage("list-plain", "<cafe.first.example.org>")
	accented := addMessage("list-accented", "<CAFÉ.second.example.org>")

	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()

	for expr, want := range map[string][]int64{
		"list:café":  {accented},
		"-list:café": {plain},
		"list:cafe":  {plain},
		"-list:cafe": {accented},
	} {
		rows, searchErr := engine.SearchFast(ctx, search.Parse(expr), query.MessageFilter{}, 10, 0)
		require.NoError(searchErr, expr)
		got := make([]int64, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.ID)
		}
		assert.ElementsMatch(t, want, got, expr)
	}
}

// TestQueryEngine_FTSBodySearch is the regression guard for cf-4: on
// PostgreSQL, query.Engine.Search must take the tsvector FTS path
// (search_fts @@ to_tsquery), not the subject/snippet LIKE fallback. The bug
// was that hasFTSTable ran a hardcoded SQLite-only `SELECT 1 FROM messages_fts`
// probe even on PG, where that relation does not exist; the probe errored, FTS
// was cached as unavailable, and PG Search silently degraded to LIKE over
// subject/snippet only — so body-only terms returned zero rows.
//
// The discriminating term ("zorblax") lives ONLY in the body, never in the
// subject or snippet, so the LIKE fallback cannot match it. A passing result
// therefore proves the FTS path is engaged. Runs on whichever backend
// testutil.NewTestStore selects, so it doubles as a SQLite<->PG parity test:
// both backends must return the body-only hit.
func TestQueryEngine_FTSBodySearch(t *testing.T) {
	t.Parallel()
	assert :=
		assert.
			New(t)

	require := require.New(t)
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("full-text search index not available on this backend")
	}

	src, err := st.GetOrCreateSource("gmail", "fts-body@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "fts-thread", "fts thread")
	require.NoError(err, "EnsureConversation")

	const bodyOnlyTerm = "zorblax"
	mid, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "fts-body-msg-1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 8, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		// Neither subject nor snippet contains the discriminating term, so a
		// LIKE-over-subject/snippet fallback cannot match it.
		Subject:      sql.NullString{String: "Quarterly report", Valid: true},
		Snippet:      sql.NullString{String: "see attached summary", Valid: true},
		SizeEstimate: 2048,
	})
	require.NoError(err, "UpsertMessage")
	body := "The hidden keyword " + bodyOnlyTerm + " appears only in the message body."
	require.NoError(st.UpsertMessageBody(mid,
		sql.NullString{String: body, Valid: true},
		sql.NullString{}), "UpsertMessageBody")

	// Index the message for full-text search (search_fts on PG, messages_fts on SQLite).
	require.NoError(st.UpsertFTS(mid, "Quarterly report", body, "", "", ""), "UpsertFTS")

	eng := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := t.Context()

	// (1) Body-only TextTerms search must find the message — only the FTS path
	// can, since the term is absent from subject/snippet.
	got, err := eng.Search(ctx, &search.Query{TextTerms: []string{bodyOnlyTerm}}, 50, 0)
	require.NoError(err, "Search TextTerms=%q", bodyOnlyTerm)
	assert.Len(got, 1,
		"body-only term %q must be found via FTS (subject/snippet LIKE fallback would return 0)", bodyOnlyTerm)
	if len(got) == 1 {
		assert.Equal(mid, got[0].ID, "the indexed message")
	}

	// (2) Control: a subject term is found on both the FTS and LIKE paths.
	gotSubj, err := eng.Search(ctx, &search.Query{TextTerms: []string{"Quarterly"}}, 50, 0)
	require.NoError(err, "Search TextTerms=Quarterly")
	assert.Len(gotSubj, 1, "subject term must match")
}

// TestQueryDialect_HasFTSTableSQL_SchemaScoped pins cr2-8: the PG query
// dialect's FTS existence probe must be scoped to the connection's
// current_schema(), matching the store dialect. Without the scope, a
// schema-scoped connection whose own messages table lacks search_fts would
// falsely report FTS available because a SIBLING schema (or public) has a
// messages.search_fts column — then the actual search errors with
// "column m.search_fts does not exist".
//
// Two schemas are created: one WITH messages.search_fts, one WITHOUT. The
// connection's search_path is scoped to the one WITHOUT it; the probe must
// return 0 (FTS not available here) even though a sibling has the column.
func TestQueryDialect_HasFTSTableSQL_SchemaScoped(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	dbURL := os.Getenv("MSGVAULT_TEST_DB")
	if !strings.HasPrefix(dbURL, "postgres://") && !strings.HasPrefix(dbURL, "postgresql://") {
		t.Skip("cr2-8 schema-scoping test requires MSGVAULT_TEST_DB pointing at PostgreSQL")
	}

	buf := make([]byte, 8)
	_, err := rand.Read(buf)
	require.NoError(err, "random suffix")
	suffix := hex.EncodeToString(buf)
	hasSchema := "cr2_8_has_" + suffix
	noSchema := "cr2_8_no_" + suffix

	setupDB, err := sql.Open("pgx", dbURL)
	require.NoError(err, "open setup connection")
	defer func() { _ = setupDB.Close() }()
	for _, s := range []struct {
		name    string
		withFTS bool
	}{{hasSchema, true}, {noSchema, false}} {
		_, err := setupDB.ExecContext(t.Context(), "CREATE SCHEMA "+s.name)
		require.NoErrorf(err, "create schema %s", s.name)
		cols := "id BIGINT"
		if s.withFTS {
			cols += ", search_fts TSVECTOR"
		}
		_, err = setupDB.ExecContext(t.Context(), "CREATE TABLE "+s.name+".messages ("+cols+")")
		require.NoErrorf(err, "create messages in %s", s.name)
	}
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		_, _ = setupDB.ExecContext(context.WithoutCancel(t.Context()), "DROP SCHEMA "+hasSchema+" CASCADE")
		_, _ = setupDB.ExecContext(context.WithoutCancel(t.Context()), "DROP SCHEMA "+noSchema+" CASCADE")
	})

	// Connection scoped to the schema WITHOUT search_fts.
	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	scopedDB, err := sql.Open("pgx", dbURL+sep+"search_path="+noSchema)
	require.NoError(err, "open scoped connection")
	defer func() { _ = scopedDB.Close() }()

	var count int
	require.NoError(
		scopedDB.QueryRowContext(t.Context(), querydialect.PostgreSQL{}.HasFTSTableSQL()).Scan(&count),
		"run HasFTSTableSQL probe")

	assert.Equal(t, 0, count,
		"schema-scoped FTS probe must not count a sibling schema's messages.search_fts")
}

// TestQueryEngine_SearchDateRange_TimezoneStable pins cr2-9: the search
// date-range filter must bind time.Time directly rather than a naive,
// offset-less "2006-01-02 15:04:05" string. A formatted string compared to a
// PG TIMESTAMPTZ column is cast using the session TimeZone, so under a
// non-UTC session the UTC-midnight boundary shifts and excludes rows it
// should include. Binding time.Time lets pgx encode an explicit offset, which
// is timezone-stable.
//
// The message sits at 2024-03-15 02:00 UTC; the after-bound is 2024-03-15
// 00:00 UTC. Under America/Los_Angeles a naive '2024-03-15 00:00:00' would be
// read as 07:00 UTC and exclude the message. With time.Time binding it is
// included regardless of session TimeZone.
func TestQueryEngine_SearchDateRange_TimezoneStable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("cr2-9 timezone-stability is PostgreSQL-specific (SQLite has no session TimeZone for TIMESTAMPTZ casts)")
	}

	src, err := st.GetOrCreateSource("gmail", "tz-search@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "tz-thread", "tz thread")
	require.NoError(err, "EnsureConversation")

	mid, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "tz-msg-1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: time.Date(2024, 3, 15, 2, 0, 0, 0, time.UTC), Valid: true},
		Subject:         sql.NullString{String: "tz boundary", Valid: true},
		Snippet:         sql.NullString{String: "snippet", Valid: true},
		SizeEstimate:    1024,
	})
	require.NoError(err, "UpsertMessage")

	// Pin to a single connection so SET TIME ZONE (and the test schema's
	// search_path, applied per-connection by pgx) both stick for the search.
	db := st.DB()
	db.SetMaxOpenConns(1)
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.WithoutCancel(t.Context()), "SET TIME ZONE 'UTC'")
		db.SetMaxOpenConns(0)
	})

	after := time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)
	before := time.Date(2024, 3, 16, 0, 0, 0, 0, time.UTC)
	q := &search.Query{AfterDate: &after, BeforeDate: &before}

	eng := query.NewEngine(db, true)
	ctx := t.Context()

	for _, tz := range []string{"UTC", "America/Los_Angeles"} {
		_, err := db.ExecContext(ctx, "SET TIME ZONE '"+tz+"'")
		require.NoErrorf(err, "SET TIME ZONE %q", tz)
		got, err := eng.Search(ctx, q, 50, 0)
		require.NoErrorf(err, "Search under TZ=%q", tz)
		require.Lenf(got, 1,
			"date-range search must include the 02:00 UTC message under TZ=%q (timezone-stable bind)", tz)
		assert.Equalf(t, mid, got[0].ID, "the in-range message under TZ=%q", tz)
	}
}

func gmailSourceID(i int) string {
	return "gmail-msg-" + string(rune('a'+i))
}

func subjectFor(i int) string {
	switch i {
	case 0:
		return "alpha subject"
	case 1:
		return "beta subject"
	case 2:
		return "gamma subject"
	default:
		return "delta subject"
	}
}

func TestAggregatePipeOREmailDefault(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	eng := newPipeORAggregateEngine(t)
	runPipeORAggregateCases(t, eng)
	opts := query.DefaultAggregateOptions()
	opts.SearchQuery = pipeORAggregateCases[0].query
	rows, err := eng.Aggregate(t.Context(), query.ViewSenders, opts)
	require.NoError(err)
	require.Len(rows, 1)
	resolver, ok := eng.(query.DeletionTargetAggregateSearchResolver)
	require.True(ok)
	targets, err := resolver.GetDeletionTargetsByAggregateSearch(t.Context(), opts.SearchQuery, query.MessageFilter{}, query.ViewSenders, rows[0].Key)
	require.NoError(err)
	assert.Equal(t, rows[0].Count, int64(len(targets)))
}

func TestDuckDBAggregatePipeOREmailDefault(t *testing.T) {
	t.Parallel()
	runPipeORAggregateCases(t, newDuckDBPipeORAggregateEngine(t))
}

var pipeORAggregateRows = []struct{ subject, typ string }{
	{"invoice", "email"}, {"invoice", "sms"}, {"receipt", "sms"},
}

func newPipeORAggregateEngine(t *testing.T) query.Engine {
	t.Helper()
	setupRequire := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "analytics@example.com")
	setupRequire.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "analytics", "Analytics")
	setupRequire.NoError(err)
	sender, err := st.EnsureParticipant("sender@example.com", "Sender", "example.com")
	setupRequire.NoError(err)
	for i, row := range pipeORAggregateRows {
		id, err := st.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: conv, SourceMessageID: gmailSourceID(i),
			Subject: sql.NullString{String: row.subject, Valid: true}, MessageType: row.typ,
		})
		setupRequire.NoError(err)
		setupRequire.NoError(st.ReplaceMessageRecipients(id, "from", []int64{sender}, []string{"Sender"}))
	}
	_, err = st.BackfillFTS(nil)
	setupRequire.NoError(err)
	return query.NewEngine(st.DB(), st.IsPostgreSQL())
}

func newDuckDBPipeORAggregateEngine(t *testing.T) query.Engine {
	t.Helper()
	b := parquettest.NewBuilder(t)
	b.AddSource("analytics@example.com")
	sender := b.AddParticipant("sender@example.com", "example.com", "Sender")
	for _, row := range pipeORAggregateRows {
		id := b.AddMessage(parquettest.MessageOpt{Subject: row.subject, MessageType: row.typ})
		b.AddFrom(id, sender, "Sender")
	}
	return query.BuildEngine(b)
}

func runPipeORAggregateCases(t *testing.T, eng query.Engine) {
	t.Helper()
	for _, tc := range pipeORAggregateCases {
		t.Run(tc.query, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			opts := query.DefaultAggregateOptions()
			opts.SearchQuery = tc.query
			rows, err := eng.Aggregate(t.Context(), query.ViewSenders, opts)
			require.NoError(err)
			if tc.wantDefault == 0 {
				assert.Empty(rows)
			} else {
				require.Len(rows, 1)
				assert.Equal(tc.wantDefault, rows[0].Count)
			}
			rows, err = eng.SubAggregate(t.Context(), query.MessageFilter{}, query.ViewSenders, opts)
			require.NoError(err)
			if tc.wantDefault == 0 {
				assert.Empty(rows)
			} else {
				require.Len(rows, 1)
				assert.Equal(tc.wantDefault, rows[0].Count)
			}
			stats, err := eng.GetTotalStats(t.Context(), query.StatsOptions{SearchQuery: tc.query})
			require.NoError(err)
			assert.Equal(tc.wantDefault, stats.MessageCount)
			stats, err = eng.GetTotalStats(t.Context(), query.StatsOptions{SearchQuery: tc.query, SearchScope: true})
			require.NoError(err)
			assert.Equal(tc.wantAll, stats.MessageCount)
			stats, err = eng.GetTotalStats(t.Context(), query.StatsOptions{SearchQuery: tc.query, Filter: &query.MessageFilter{MessageType: "sms"}})
			require.NoError(err)
			assert.Equal(tc.wantSMS, stats.MessageCount)
		})
	}
}

var pipeORAggregateCases = []struct {
	query       string
	wantDefault int64
	wantAll     int64
	wantSMS     int64
}{
	{query: "invoice | message_type:sms subject:receipt", wantDefault: 2, wantAll: 3, wantSMS: 2},
	{query: "message_type:sms subject:receipt | invoice", wantDefault: 2, wantAll: 3, wantSMS: 2},
	{query: "invoice | account:missing@example.org", wantDefault: 1, wantAll: 2, wantSMS: 1},
	{query: "invoice | subject:receipt", wantDefault: 1, wantAll: 3, wantSMS: 2},
}

func TestAggregateByRecipientName_CountsMessageOncePerName(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	reader := f.EnsureParticipant("reader@example.net", "Reader", "example.net")
	other := f.EnsureParticipant("other@example.net", "Reader", "example.net")
	first := f.CreateMessage("to-only")
	second := f.CreateMessage("to-and-cc")
	require.NoError(t, f.Store.ReplaceMessageRecipients(first, "to", []int64{reader}, []string{"Reader"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(second, "to", []int64{reader}, []string{"Reader"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(second, "cc", []int64{reader, other}, []string{"Reader", "Reader"}))
	require.NoError(t, f.Store.UpsertAttachment(t.Context(), second, "file.txt", "text/plain", "file.txt", "", 75))

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	rows, err := engine.Aggregate(t.Context(), query.ViewRecipientNames, query.DefaultAggregateOptions())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "Reader", rows[0].Key)
	assert.Equal(t, int64(2), rows[0].Count)
	assert.Equal(t, int64(2000), rows[0].TotalSize)
	assert.Equal(t, int64(75), rows[0].AttachmentSize)
	assert.Equal(t, int64(1), rows[0].AttachmentCount)
}

func TestQueryEngineRelevancePages(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "rank@example.com")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "rank", "Plans")
	require.NoError(t, err)
	var ids []int64
	for i, subject := range []string{"Annual plan", "Update"} {
		id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: subject, MessageType: "email", Subject: sql.NullString{String: subject, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, i+1, 12, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, err)
		require.NoError(t, st.UpsertFTS(id, subject, []string{"details", "see the plan"}[i], "", "", ""))
		ids = append(ids, id)
	}
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	q := search.Parse("plan after:2025-01-01")
	q.SortRelevance = true
	for i, id := range ids {
		rows, err := engine.Search(t.Context(), q, 1, i)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, id, rows[0].ID)
	}
	if sqlite, ok := engine.(*query.SQLiteEngine); ok {
		var probes atomic.Int32
		sqlite.SetFTSSearchReady(func() bool { return probes.Add(1) > 1 })
		rows, err := engine.Search(t.Context(), q, 2, 0)
		require.NoError(t, err)
		assert.NotEmpty(t, rows)
	}
}

// TestQueryEngine_TextEnginePortability exercises the full TextEngine and
// snapshot surface across both SQLite and PostgreSQL (when MSGVAULT_TEST_DB is
// set): Beeper source display names, contacts without phone or email, time
// grouping, full-text search, conversation pagination, and snapshot revisions.
func TestQueryEngine_TextEnginePortability(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	st := testutil.NewTestStore(t)
	signalSrc, err := st.GetOrCreateSource("beeper", "signal-acct")
	req.NoError(err)
	req.NoError(st.UpdateSourceDisplayName(signalSrc.ID, "Beeper Signal"))

	waSrc, err := st.GetOrCreateSource("beeper", "whatsapp-acct")
	req.NoError(err)
	req.NoError(st.UpdateSourceDisplayName(waSrc.ID, "Beeper WhatsApp"))

	imsgSrc, err := st.GetOrCreateSource("imessage", "owner@chat.test")
	req.NoError(err)

	sigConv, err := st.EnsureConversationWithType(signalSrc.ID, "sig-room", "direct_chat", "Signal with Maya")
	req.NoError(err)
	waConv, err := st.EnsureConversationWithType(waSrc.ID, "wa-room", "direct_chat", "WhatsApp with Handle")
	req.NoError(err)
	imsgConv, err := st.EnsureConversationWithType(imsgSrc.ID, "imsg-room", "direct_chat", "Rehearsal")
	req.NoError(err)
	unnamedConv, err := st.EnsureConversationWithType(imsgSrc.ID, "unnamed-room", "direct_chat", "Unnamed Sender")
	req.NoError(err)

	// Participants covering phone, name-only (with real Beeper Full-room
	// observation), username-only (via participant_contact_observations), and
	// completely unnamed.
	var phonePID, unnamedPID int64
	req.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO participants (phone_number, display_name) VALUES (?, ?) RETURNING id
	`), "+15550000101", "Alice Phone").Scan(&phonePID))
	namedRes, err := st.ResolveConversationParticipantContext(ctx, sigConv, store.ConversationParticipantIdentity{
		IdentifierType:  "beeper",
		IdentifierValue: "beeper:sig:maya",
		DisplayName:     "Maya NameOnly",
	})
	req.NoError(err)
	namedPID := namedRes.ParticipantID

	userRes, err := st.ResolveConversationParticipantContext(ctx, waConv, store.ConversationParticipantIdentity{
		IdentifierType:  "beeper",
		IdentifierValue: "beeper:wa:handle",
	})
	req.NoError(err)
	userPID := userRes.ParticipantID
	var obsID int64
	req.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO participant_contact_observations (participant_id, source_id, address_kind, normalized_value, original_value, source)
		VALUES (?, ?, 'username', 'handle_zero', '@handle_zero', 'beeper') RETURNING id
	`), userPID, waSrc.ID).Scan(&obsID))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO participant_contact_observation_conversations (observation_id, conversation_id) VALUES (?, ?)
	`), obsID, waConv)
	req.NoError(err)

	req.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO participants (display_name) VALUES (NULL) RETURNING id
	`)).Scan(&unnamedPID))

	labelID, err := st.EnsureLabel(ctx, signalSrc.ID, "lbl-urgent", "Urgent", "user")
	req.NoError(err)

	jan := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	feb := time.Date(2026, 2, 16, 11, 0, 0, 0, time.UTC)

	m1, err := st.UpsertMessage(&store.Message{
		ConversationID:  sigConv,
		SourceID:        signalSrc.ID,
		SourceMessageID: "sig-1",
		MessageType:     "signal",
		SenderID:        sql.NullInt64{Int64: namedPID, Valid: true},
		SentAt:          sql.NullTime{Time: jan, Valid: true},
		Snippet:         sql.NullString{String: "Signal update with needleword", Valid: true},
		SizeEstimate:    120,
	})
	req.NoError(err)
	req.NoError(st.ReplaceMessageLabels(m1, []int64{labelID}))
	req.NoError(st.UpsertFTS(m1, "", "Signal update with needleword", "", "", ""))

	m2, err := st.UpsertMessage(&store.Message{
		ConversationID:  waConv,
		SourceID:        waSrc.ID,
		SourceMessageID: "wa-1",
		MessageType:     "whatsapp",
		SenderID:        sql.NullInt64{Int64: userPID, Valid: true},
		SentAt:          sql.NullTime{Time: feb, Valid: true},
		Snippet:         sql.NullString{String: "WhatsApp hello", Valid: true},
		SizeEstimate:    80,
	})
	req.NoError(err)
	req.NoError(st.UpsertFTS(m2, "", "WhatsApp hello", "", "", ""))

	m3, err := st.UpsertMessage(&store.Message{
		ConversationID:  imsgConv,
		SourceID:        imsgSrc.ID,
		SourceMessageID: "imsg-1",
		MessageType:     "imessage",
		SenderID:        sql.NullInt64{Int64: phonePID, Valid: true},
		SentAt:          sql.NullTime{Time: feb.Add(time.Hour), Valid: true},
		Subject:         sql.NullString{String: "Confirmed", Valid: true},
		Snippet:         sql.NullString{String: "Friday rehearsal", Valid: true},
		SizeEstimate:    60,
	})
	req.NoError(err)
	req.NoError(st.UpsertFTS(m3, "Confirmed", "Friday rehearsal", "", "", ""))

	m4, err := st.UpsertMessage(&store.Message{
		ConversationID:  unnamedConv,
		SourceID:        imsgSrc.ID,
		SourceMessageID: "imsg-2",
		MessageType:     "imessage",
		SenderID:        sql.NullInt64{Int64: unnamedPID, Valid: true},
		SentAt:          sql.NullTime{Time: feb.Add(2 * time.Hour), Valid: true},
		Snippet:         sql.NullString{String: "from unnamed participant", Valid: true},
		SizeEstimate:    40,
	})
	req.NoError(err)
	req.NoError(st.UpsertFTS(m4, "", "from unnamed participant", "", "", ""))

	eng := query.NewEngine(st.DB(), st.IsPostgreSQL())
	te, ok := eng.(query.TextEngine)
	req.True(ok, "engine must implement TextEngine")
	snapReader, ok := eng.(query.TextSnapshotReader)
	req.True(ok, "engine must implement TextSnapshotReader")
	snapshotter, ok := eng.(query.TextSnapshotter)
	req.True(ok, "engine must implement TextSnapshotter")

	// Conversations list and snapshot return Beeper display names and parsed timestamps.
	convs, err := te.ListConversations(ctx, query.TextFilter{})
	req.NoError(err)
	req.Len(convs, 4)
	sourceByConv := make(map[int64]string, len(convs))
	for _, c := range convs {
		sourceByConv[c.ConversationID] = c.SourceType
		assert.False(c.LastMessageAt.IsZero(), "conversation %d timestamp must parse", c.ConversationID)
	}
	assert.Equal("Beeper Signal", sourceByConv[sigConv])
	assert.Equal("Beeper WhatsApp", sourceByConv[waConv])
	assert.Equal("imessage", sourceByConv[imsgConv])

	snapConvs, convRev, err := snapReader.ListConversationsSnapshot(ctx, query.TextFilter{})
	req.NoError(err)
	req.Len(snapConvs, 4)
	assert.NotEmpty(convRev)

	// Sources aggregate distinguishes Beeper networks by display_name and drills cleanly.
	sources, err := te.TextAggregate(ctx, query.TextViewSources, query.TextAggregateOptions{})
	req.NoError(err)
	sourceCounts := make(map[string]int64, len(sources))
	for _, row := range sources {
		sourceCounts[row.Key] = row.Count
	}
	assert.Equal(map[string]int64{
		"Beeper Signal":   1,
		"Beeper WhatsApp": 1,
		"imessage":        2,
	}, sourceCounts)

	sigOnly, err := te.ListConversations(ctx, query.TextFilter{SourceType: "Beeper Signal"})
	req.NoError(err)
	req.Len(sigOnly, 1)
	assert.Equal(sigConv, sigOnly[0].ConversationID)

	// Contacts aggregate gives name-only and username-only senders their own rows
	// and never emits an empty/unnamed row.
	contacts, err := te.TextAggregate(ctx, query.TextViewContacts, query.TextAggregateOptions{})
	req.NoError(err)
	contactCounts := make(map[string]int64, len(contacts))
	for _, row := range contacts {
		assert.NotEmpty(row.Key, "Contacts view must never emit an unnamed row")
		contactCounts[row.Key] = row.Count
	}
	assert.Equal(map[string]int64{
		"+15550000101":  1,
		"Maya NameOnly": 1,
		"@handle_zero":  1,
	}, contactCounts)

	mayaConvs, err := te.ListConversations(ctx, query.TextFilter{ContactPhone: "Maya NameOnly"})
	req.NoError(err)
	req.Len(mayaConvs, 1)
	assert.Equal(sigConv, mayaConvs[0].ConversationID)

	handleConvs, err := te.ListConversations(ctx, query.TextFilter{ContactPhone: "@handle_zero"})
	req.NoError(err)
	req.Len(handleConvs, 1)
	assert.Equal(waConv, handleConvs[0].ConversationID)

	// Time, Labels, and ContactNames aggregates work on both SQLite and PostgreSQL.
	months, err := te.TextAggregate(ctx, query.TextViewTime, query.TextAggregateOptions{})
	req.NoError(err)
	monthCounts := make(map[string]int64, len(months))
	for _, row := range months {
		monthCounts[row.Key] = row.Count
	}
	assert.Equal(map[string]int64{"2026-01": 1, "2026-02": 3}, monthCounts)

	janConvs, err := te.ListConversations(ctx, query.TextFilter{TimeRange: query.TimeRange{Period: "2026-01"}})
	req.NoError(err)
	req.Len(janConvs, 1)
	assert.Equal(sigConv, janConvs[0].ConversationID)

	labels, err := te.TextAggregate(ctx, query.TextViewLabels, query.TextAggregateOptions{})
	req.NoError(err)
	req.Len(labels, 1)
	assert.Equal("Urgent", labels[0].Key)

	// Conversation timeline, snapshot, subject preservation, and in-conversation search.
	msgs, msgRev, err := snapReader.ListConversationMessagesSnapshot(ctx, imsgConv, query.TextFilter{})
	req.NoError(err)
	req.Len(msgs, 1)
	assert.Equal("Confirmed", msgs[0].Subject)
	assert.Equal("Friday rehearsal", msgs[0].Snippet)
	assert.NotEmpty(msgRev)

	revAgain, err := snapshotter.TextSnapshotRevision(ctx, query.TextSnapshotScope{ConversationID: &imsgConv})
	req.NoError(err)
	assert.NotEmpty(revAgain)

	inConvHits, err := te.ListConversationMessages(ctx, sigConv, query.TextFilter{SearchQuery: "needleword"})
	req.NoError(err)
	req.Len(inConvHits, 1)
	assert.Equal(m1, inConvHits[0].ID)

	// Global TextSearch and GetTextStats.
	globalHits, err := te.TextSearch(ctx, "needleword", nil, 10, 0)
	req.NoError(err)
	req.Len(globalHits, 1)
	assert.Equal(m1, globalHits[0].ID)

	stats, err := te.GetTextStats(ctx, query.TextStatsOptions{})
	req.NoError(err)
	assert.Equal(int64(4), stats.MessageCount)
	assert.Equal(int64(300), stats.TotalSize)
	assert.Equal(int64(1), stats.LabelCount)
}
