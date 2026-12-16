package query_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type conversationEngine interface {
	query.CompositeConversationSearcher
	query.ConversationSearcher
	query.OriginalMessageReader
}

func conversationPage(t *testing.T, ctx context.Context, grouped conversationEngine, scope string, q *search.Query, offset int) *query.SearchFastResult {
	t.Helper()
	var page *query.SearchFastResult
	var err error
	switch scope {
	case "composite":
		page, err = grouped.SearchConversations(ctx, q, 2, offset)
	case "metadata":
		page, err = grouped.SearchFastConversations(ctx, q, query.MessageFilter{}, 2, offset)
	case "body":
		page, err = grouped.SearchBodyConversations(ctx, q, 2, offset)
	}
	require.NoError(t, err)
	return page
}

func TestConversationSearchPagesAllMatches(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	grouped, ok := engine.(conversationEngine)
	require.True(t, ok)
	var newest []int64
	for thread, count := range []int{9, 3, 1} {
		for i := range count {
			id := f.PersistEmail(storetest.EmailSpec{
				Thread: fmt.Sprintf("thread-%d", thread), Subject: "shared project", Body: "project details",
				SentAt: time.Unix(int64(1000-thread*100-i), 0).UTC(),
				From:   "author@example.com", To: []string{"reader@example.com"},
				Bcc: []string{"hidden@example.com"},
			})
			if i == 0 {
				newest = append(newest, id)
			}
			if i == 8 {
				cc := f.EnsureParticipant("copy@example.com", "", "example.com")
				require.NoError(t, f.Store.ReplaceMessageRecipients(id, "cc", []int64{cc}, []string{"Copy"}))
			}
		}
	}
	f.PersistEmail(storetest.EmailSpec{Thread: "thread-0", Subject: "other", Body: "unrelated",
		From: "other@example.com", SentAt: time.Unix(2000, 0).UTC()})
	// The visible To alias must survive a merge into the Bcc participant.
	reader := f.EnsureParticipant("reader@example.com", "", "example.com")
	hidden := f.EnsureParticipant("hidden@example.com", "", "example.com")
	// The single-message thread has only a visible name to fall back on.
	require.NoError(t, f.Store.ReplaceMessageRecipients(newest[2], "to", []int64{reader}, []string{"Reader"}))
	require.NoError(t, f.Store.MergeParticipants(reader, hidden))
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	q := search.Parse("project")
	for _, scope := range []string{"composite", "metadata", "body"} {
		t.Run(scope, func(t *testing.T) {
			var hits []query.ConversationHit
			for _, offset := range []int{0, 2, 4} {
				result := conversationPage(t, ctx, grouped, scope, q, offset)
				assert.Equal(t, offset == 0, result.HasMore)
				page := result.Conversations
				require.Len(t, page, max(0, min(2, 3-offset)))
				if scope == "body" {
					for _, hit := range page {
						require.NotEmpty(t, hit.BodyContextSnippets)
						assert.Contains(t, hit.BodyContextSnippets[0], "project")
					}
				}
				hits = append(hits, page...)
			}
			for i, hit := range hits {
				assert.Equal(t, newest[i], hit.ID)
				assert.Equal(t, []int64{9, 3, 1}[i], hit.MatchedCount)
				want := []string{"author@example.com", "reader@example.com"}
				switch i {
				case 0:
					want = append(want, "copy@example.com")
				case 2:
					want[1] = "Reader"
				}
				assert.Equal(t, want, hit.Participants)
				assert.Equal(t, "author@example.com", hit.FromEmail)
				assert.NotContains(t, hit.Participants, "hidden@example.com")
				assert.Empty(t, hit.Bcc)
				thread, err := grouped.ListThread(ctx, query.ThreadQuery{ID: hit.ID, All: true})
				require.NoError(t, err)
				assert.Equal(t, hit.ConversationID, thread.ConversationID)
			}
		})
	}
}

func TestConversationSearchFilteredBcc(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	grouped, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(conversationEngine)
	require.True(t, ok)

	// Neither the Bcc aliases nor the independent To evidence match "project".
	f.PersistEmail(storetest.EmailSpec{From: "other@example.com", Subject: "unrelated",
		Bcc: []string{"hidden@example.com", "private@example.com", "public@example.com"}})
	f.PersistEmail(storetest.EmailSpec{Thread: "other", From: "other@example.com", To: []string{"public@example.com"}})
	named := f.PersistEmail(storetest.EmailSpec{From: "author@example.com", Subject: "project", Body: "project",
		SentAt: time.Unix(200, 0).UTC()})
	explicit := f.PersistEmail(storetest.EmailSpec{Thread: "second", From: "author@example.com",
		Subject: "project", Body: "project", SentAt: time.Unix(100, 0).UTC()})
	mergeNamed := func(role, name, email, alias string) {
		t.Helper()
		id := f.EnsureParticipant(email, "", "example.com")
		merged := f.EnsureParticipant(alias, "", "example.com")
		require.NoError(t, f.Store.ReplaceMessageRecipientsContext(ctx, named, role, []int64{id}, []string{name}))
		require.NoError(t, f.Store.MergeParticipantsContext(ctx, id, merged))
	}
	mergeNamed("from", "Author", "author@example.com", "hidden@example.com")
	mergeNamed("to", "Reader", "reader@example.com", "private@example.com")
	mergeNamed("cc", "Copy", "copy@example.com", "public@example.com")
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)

	q := search.Parse("project")
	for _, scope := range []string{"composite", "metadata", "body"} {
		t.Run(scope, func(t *testing.T) {
			page := conversationPage(t, ctx, grouped, scope, q, 0)
			require.Len(t, page.Conversations, 2)
			first, second := page.Conversations[0], page.Conversations[1]
			assert.Equal(t, named, first.ID)
			assert.Equal(t, int64(1), first.MatchedCount)
			assert.Equal(t, []string{"Author", "Reader", "public@example.com"}, first.Participants)
			assert.Empty(t, first.FromEmail)
			assert.Equal(t, "Author", first.FromName)
			assert.Equal(t, explicit, second.ID)
			assert.Equal(t, []string{"author@example.com"}, second.Participants)
			assert.Equal(t, "author@example.com", second.FromEmail)
			assert.NotContains(t, second.FromName, "hidden@example.com")
		})
	}

	// Unrelated To evidence may qualify an address only for readers who can see it.
	scoped := sourcescope.WithSourceIDs(ctx, []int64{f.Source.ID})
	outside, err := f.Store.GetOrCreateSourceContext(ctx, "gmail", "outside@example.com")
	require.NoError(t, err)
	other := storetest.Fixture{T: t, Store: f.Store, Source: outside}
	other.PersistEmail(storetest.EmailSpec{From: "other@example.com", To: []string{"hidden@example.com", "private@example.com"}})
	_, err = f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	both := sourcescope.WithSourceIDs(ctx, []int64{f.Source.ID, outside.ID})
	restricted := sourcescope.WithIncomingSenders(both, map[int64][]string{f.Source.ID: nil, outside.ID: {"allowed@example.com"}})
	for _, scope := range []string{"composite", "metadata", "body"} {
		for _, reader := range []context.Context{scoped, restricted} {
			page := conversationPage(t, reader, grouped, scope, q, 0)
			require.Len(t, page.Conversations, 2)
			assert.Equal(t, []string{"Author", "Reader", "public@example.com"}, page.Conversations[0].Participants)
			out, err := json.Marshal(page)
			require.NoError(t, err)
			assert.NotContains(t, string(out), "hidden@example.com")
			assert.NotContains(t, string(out), "private@example.com")
		}
		owner := conversationPage(t, ctx, grouped, scope, q, 0)
		require.Len(t, owner.Conversations, 2)
		assert.Equal(t, []string{"hidden@example.com", "private@example.com", "public@example.com"}, owner.Conversations[0].Participants)
		assert.Equal(t, "hidden@example.com", owner.Conversations[0].FromEmail)
	}
}

func TestConversationSearchBccEvidence(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	grouped, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(conversationEngine)
	require.True(t, ok)

	// A reverse merge retains the public sender address but copies the Bcc name.
	const secret = "secret@example.com"
	hidden := f.EnsureParticipant(secret, secret, "example.com")
	f.PersistEmail(storetest.EmailSpec{Thread: "hidden", From: "other@example.com",
		Bcc: []string{secret, "dedup@example.com"}})
	id := f.PersistEmail(storetest.EmailSpec{From: "author@example.com", Subject: "project launch details", Body: "project launch details",
		Bcc: []string{"public@example.com"}})
	author := f.EnsureParticipant("author@example.com", "", "example.com")
	require.NoError(t, f.Store.MergeParticipantsContext(ctx, hidden, author))

	// Only the Cc address has independent live To evidence. The matching
	// Bcc must neither hide that address nor supply a label of its own.
	public := f.EnsureParticipant("public@example.com", "", "example.com")
	require.NoError(t, f.Store.ReplaceMessageRecipientsContext(ctx, id, "cc", []int64{public}, nil))
	reader := f.EnsureParticipant("reader@example.com", "", "example.com")
	require.NoError(t, f.Store.ReplaceMessageRecipientsContext(ctx, id, "to", []int64{reader}, []string{"Reader"}))
	dedup := f.EnsureParticipant("dedup@example.com", "", "example.com")
	require.NoError(t, f.Store.MergeParticipantsContext(ctx, reader, dedup))
	f.PersistEmail(storetest.EmailSpec{Thread: "visible", From: "other@example.com", To: []string{"public@example.com"}})
	loser := f.PersistEmail(storetest.EmailSpec{Thread: "duplicate", From: "other@example.com", To: []string{"dedup@example.com"}})
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind("UPDATE messages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?"), loser)
	require.NoError(t, err)
	_, err = f.Store.BackfillFTS(nil)
	require.NoError(t, err)

	for _, scope := range []string{"composite", "metadata", "body"} {
		t.Run(scope, func(t *testing.T) {
			page := conversationPage(t, ctx, grouped, scope, search.Parse("project launch details"), 0)
			require.Len(t, page.Conversations, 1)
			hit := page.Conversations[0]
			assert.Equal(t, "author@example.com", hit.FromEmail)
			assert.Equal(t, []string{"author@example.com", "Reader", "public@example.com"}, hit.Participants)
			out, err := json.Marshal(page)
			require.NoError(t, err)
			assert.NotContains(t, string(out), secret)
			assert.NotContains(t, string(out), "dedup@example.com")
		})
	}
}

func TestConversationSearchNewestInstantAndScope(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	grouped, ok := engine.(conversationEngine)
	require.True(t, ok)
	when := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	add := func(thread, key string, at time.Time) int64 {
		cid, err := f.Store.EnsureConversation(ctx, f.Source.ID, thread, thread)
		require.NoError(t, err)
		m := storetest.NewMessage(f.Source.ID, cid).WithSourceMessageID(key).WithSubject("shared")
		if key != "null" {
			m.WithSentAt(at)
		}
		return m.Create(t, f.Store)
	}
	add("one", "earlier", when.Add(-time.Hour).In(time.FixedZone("east", 7200)))
	add("one", "tie", when)
	winner := add("one", "winner", when.In(time.FixedZone("west", -7200)))
	deleted := add("one", "deleted", when.Add(time.Hour))
	nullID := add("two", "null", time.Time{})
	zeroID := add("three", "zero", time.Time{})
	require.NoError(t, f.Store.MarkMessageDeletedContext(ctx, f.Source.ID, "deleted"))
	q := search.Parse("subject:shared")
	q.DeletionScope = search.DeletionScopeActive
	result, err := grouped.SearchConversations(ctx, q, 10, 0)
	require.NoError(t, err)
	hits := result.Conversations
	require.Len(t, hits, 3)
	assert.Equal(t, winner, hits[0].ID)
	assert.Equal(t, int64(3), hits[0].MatchedCount)
	assert.Equal(t, zeroID, hits[1].ID)
	assert.Equal(t, nullID, hits[2].ID)
	q.DeletionScope = search.DeletionScopeAny
	result, err = grouped.SearchConversations(ctx, q, 1, 0)
	require.NoError(t, err)
	hits = result.Conversations
	require.Len(t, hits, 1)
	assert.Equal(t, deleted, hits[0].ID)
	assert.Equal(t, int64(4), hits[0].MatchedCount)
	_, err = grouped.ListThread(ctx, query.ThreadQuery{ID: deleted, All: true})
	require.NoError(t, err)
	meta, err := grouped.SearchFastConversations(ctx, q, query.MessageFilter{HideDeletedFromSource: true}, 1, 0)
	require.NoError(t, err)
	require.Len(t, meta.Conversations, 1)
	assert.Equal(t, winner, meta.Conversations[0].ID)
}

func TestConversationSearchRankAndNewestDate(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	grouped, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(conversationEngine)
	require.True(t, ok)
	add := func(thread, subject, body string, at int64) int64 {
		return f.PersistEmail(storetest.EmailSpec{Thread: thread, Subject: subject, Body: body, From: "writer@example.org", SentAt: time.Unix(at, 0).UTC()})
	}
	best := add("first", "Budget proposal", "budget budget budget breakdown", 100)
	other := add("second", "Budget", "budget outline", 200)
	newest := add("first", "Reply", "budget received", 300)
	add("tie", "Travel", "travel details", 10)
	bodyWinner := add("tie", "Reply", "travel details", 20)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	q := search.Parse("budget")
	for _, searchPage := range []func(context.Context, *search.Query, int, int) (*query.SearchFastResult, error){grouped.SearchConversations, grouped.SearchBodyConversations} {
		result, err := searchPage(t.Context(), q, 1, 0)
		require.NoError(t, err)
		require.Len(t, result.Conversations, 1)
		hit := result.Conversations[0]
		assert.Equal(t, best, hit.ID)
		assert.Equal(t, "Budget proposal", hit.Subject)
		assert.Equal(t, int64(2), hit.MatchedCount)
		assert.Equal(t, int64(100), hit.SentAt.Unix())
		assert.Equal(t, int64(300), hit.NewestMatchAt.Unix())
		assert.True(t, result.HasMore)
		next, err := searchPage(t.Context(), q, 1, 1)
		require.NoError(t, err)
		require.Len(t, next.Conversations, 1)
		assert.Equal(t, other, next.Conversations[0].ID)
		assert.False(t, next.HasMore)
	}
	result, err := grouped.SearchConversations(t.Context(), search.ParseOR("budget | from:writer@example.org"), 1, 0)
	require.NoError(t, err)
	require.Len(t, result.Conversations, 1)
	assert.Equal(t, newest, result.Conversations[0].ID)
	// A subject hit must not break a tie between identical body matches.
	result, err = grouped.SearchBodyConversations(t.Context(), search.Parse("travel"), 1, 0)
	require.NoError(t, err)
	require.Len(t, result.Conversations, 1)
	assert.Equal(t, bodyWinner, result.Conversations[0].ID)
}

func TestConversationSearchSenderOccurrence(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	// Slack can have a username on the message but no directory entry.
	sender, err := f.Store.EnsureParticipantByIdentifier("slack", "T001:U001", "")
	require.NoError(t, err)
	for range 2 {
		id := f.NewMessage().Create(t, f.Store)
		require.NoError(t, f.Store.ReplaceMessageRecipients(id, "from", []int64{sender}, []string{"Skyler"}))
	}
	grouped, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(query.ConversationSearcher)
	require.True(t, ok)
	page, err := grouped.SearchFastConversations(t.Context(), search.Parse("skyler"), query.MessageFilter{}, 1, 0)
	require.NoError(t, err)
	require.Len(t, page.Conversations, 1)
	assert.Equal(t, int64(2), page.Conversations[0].MatchedCount)
	assert.Equal(t, []string{"Skyler"}, page.Conversations[0].Participants)
}

type bodyUpdateDialect struct {
	query.Dialect

	afterReadiness func()
}

func (d bodyUpdateDialect) BuildFTSBodyTerm(terms []string) (string, string) {
	d.afterReadiness()
	return d.Dialect.BuildFTSBodyTerm(terms)
}

func TestConversationSearchBodyReadinessSnapshot(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{From: "writer@example.org", Body: "needle"})
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	var dialect query.Dialect = query.SQLiteQueryDialect{}
	if f.Store.IsPostgreSQL() {
		dialect = query.PostgreSQLQueryDialect{}
	}
	// A concurrent edit invalidates the index after the readiness probe.
	engine := query.NewEngineWithDialect(f.Store.DB(), bodyUpdateDialect{dialect, func() {
		require.NoError(t, f.Store.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "revised", Valid: true}, sql.NullString{}))
	}})
	page, err := engine.SearchBodyConversations(t.Context(), search.Parse("needle"), 1, 0)
	require.NoError(t, err)
	require.Len(t, page.Conversations, 1)
	assert.Equal(t, id, page.Conversations[0].ID)
	require.NotEmpty(t, page.Conversations[0].BodyContextSnippets)
	assert.Contains(t, page.Conversations[0].BodyContextSnippets[0], "needle")
}

func TestConversationSearchBodyProbeBudget(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	id := f.PersistBodySearchProbe()
	grouped, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(query.ConversationSearcher)
	require.True(t, ok)
	page, err := grouped.SearchBodyConversations(t.Context(), search.Parse("needle"), 1, 0)
	require.NoError(t, err)
	require.Len(t, page.Conversations, 1)
	assert.True(t, page.HasMore)
	hit := page.Conversations[0]
	assert.Equal(t, id, hit.ID)
	require.NotEmpty(t, hit.BodyContextSnippets)
	assert.Contains(t, hit.BodyContextSnippets[0], "needle")

	// The probe must fail excerpt extraction once it becomes a displayed hit.
	_, err = grouped.SearchBodyConversations(t.Context(), search.Parse("needle"), 1, 1)
	require.ErrorIs(t, err, query.ErrMessageBodySearchIndexStale)
}

func TestConversationSearchHonorsReadSnapshotDuringRethread(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	engine, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(query.CompositeConversationSearcher)
	require.True(t, ok)
	id := f.PersistEmail(storetest.EmailSpec{From: "author@example.org", Subject: "Proposal", SentAt: time.Unix(100, 0).UTC()})
	other, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "other", "Other")
	require.NoError(t, err)
	snapshot, release, err := f.Store.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	q := search.Parse("subject:Proposal")
	check := func(ctx context.Context, want int64) {
		t.Helper()
		result, err := engine.SearchConversations(ctx, q, 1, 0)
		require.NoError(t, err)
		require.Len(t, result.Conversations, 1)
		hit := result.Conversations[0]
		assert.Equal(t, id, hit.ID)
		assert.Equal(t, want, hit.ConversationID)
	}
	check(snapshot, f.ConvID)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET conversation_id=? WHERE id=?"), other, id)
	require.NoError(t, err)
	check(snapshot, f.ConvID)
	release()
	check(t.Context(), other)
}
