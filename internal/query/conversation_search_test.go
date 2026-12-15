package query_test

import (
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

func TestConversationSearchPagesAllMatches(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	grouped := engine.(query.ConversationSearcher)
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
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(t, err)
	q := search.Parse("project")
	for _, scope := range []string{"composite", "metadata", "body"} {
		t.Run(scope, func(t *testing.T) {
			var hits []query.ConversationHit
			for _, offset := range []int{0, 2, 4} {
				var page []query.ConversationHit
				switch scope {
				case "composite":
					got, err := grouped.SearchConversations(ctx, q, 2, offset)
					require.NoError(t, err)
					page = got
				case "metadata":
					got, err := grouped.SearchFastConversations(ctx, q, query.MessageFilter{}, 2, offset)
					require.NoError(t, err)
					page = got.Conversations
				case "body":
					got, err := grouped.SearchBodyConversations(ctx, q, 2, offset)
					require.NoError(t, err)
					page = got.Conversations
					for _, hit := range page {
						require.NotEmpty(t, hit.BodyContextSnippets)
						assert.Contains(t, hit.BodyContextSnippets[0], "project")
					}
				}
				require.Len(t, page, max(0, min(2, 3-offset)))
				hits = append(hits, page...)
			}
			for i, hit := range hits {
				assert.Equal(t, newest[i], hit.ID)
				assert.Equal(t, []int64{9, 3, 1}[i], hit.MatchedCount)
				want := []string{"author@example.com", "reader@example.com"}
				if i == 0 {
					want = append(want, "copy@example.com")
				}
				assert.Equal(t, want, hit.Participants)
				assert.Empty(t, hit.Bcc)
				thread, err := engine.(query.OriginalMessageReader).ListThread(ctx, query.ThreadQuery{MessageRef: query.MessageRef{ID: hit.ID}, All: true})
				require.NoError(t, err)
				assert.Equal(t, hit.ConversationID, thread.ConversationID)
			}
		})
	}
	scoped := sourcescope.WithSourceIDs(ctx, []int64{f.Source.ID + 1})
	none, err := grouped.SearchConversations(scoped, q, 2, 0)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestConversationSearchNewestInstantAndScope(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	grouped := engine.(query.ConversationSearcher)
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
	hits, err := grouped.SearchConversations(ctx, q, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 3)
	assert.Equal(t, winner, hits[0].ID)
	assert.Equal(t, int64(3), hits[0].MatchedCount)
	assert.Equal(t, zeroID, hits[1].ID)
	assert.Equal(t, nullID, hits[2].ID)
	q.DeletionScope = search.DeletionScopeAny
	hits, err = grouped.SearchConversations(ctx, q, 1, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, deleted, hits[0].ID)
	assert.Equal(t, int64(4), hits[0].MatchedCount)
	_, err = engine.(query.OriginalMessageReader).ListThread(ctx, query.ThreadQuery{MessageRef: query.MessageRef{ID: deleted}, All: true})
	require.NoError(t, err)
	meta, err := grouped.SearchFastConversations(ctx, q, query.MessageFilter{HideDeletedFromSource: true}, 1, 0)
	require.NoError(t, err)
	require.Len(t, meta.Conversations, 1)
	assert.Equal(t, winner, meta.Conversations[0].ID)
}
