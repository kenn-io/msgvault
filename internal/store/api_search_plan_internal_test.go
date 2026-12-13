//go:build cgo

package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestSearchFTSSelectsPageBeforeDetails(t *testing.T) {
	dbtest.SkipIfPostgres(t, "SQLite query plan")
	st := openTestStore(t)
	plan := st.buildMessageSearchSQL(t.Context(), search.Parse("project"), true)
	statement, args := messageSearchPageSQL(plan, 0, 50)
	explain := dbtest.ExplainQueryPlan(t, st.db.DB, statement, args...)
	sort := strings.Index(explain, "USE TEMP B-TREE FOR ORDER BY")
	require.GreaterOrEqual(t, sort, 0, explain)
	for _, lookup := range []string{"SEARCH p USING INTEGER PRIMARY KEY", "SEARCH c USING INTEGER PRIMARY KEY"} {
		position := strings.Index(explain, lookup)
		require.GreaterOrEqual(t, position, 0, explain)
		assert.Less(t, sort, position, explain)
	}
}

func TestCommonTextSearchFilteredPlans(t *testing.T) {
	dbtest.SkipIfPostgres(t, "SQLite query plan")
	st := openTestStore(t)
	account := search.Parse("meeting")
	account.AccountIDs = []int64{1}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		q    *search.Query
	}{
		{"account", t.Context(), account},
		{"before", t.Context(), search.Parse("meeting before:2014-07-01")},
		{"sender", t.Context(), search.Parse("meeting from:person@example.test")},
		{"scope", sourcescope.WithSourceIDs(t.Context(), []int64{1}), search.Parse("meeting")},
		{"incoming", sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{1: {"person@example.test"}}), search.Parse("meeting")},
		{"alternative", t.Context(), search.Parse("meeting OR invoice before:2014-07-01")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, candidates := range []bool{false, true} {
				plan := st.newestMessageSearchPlan(tc.ctx, tc.q, true, candidates)
				assert.Empty(t, plan.indexHint)
				statement := "SELECT m.id FROM messages m" + plan.indexHint + " " + plan.join + " WHERE " + plan.where + " ORDER BY " + plan.orderBy + " LIMIT 2"
				explained := dbtest.ExplainQueryPlan(t, st.db.DB, statement, plan.args...)
				t.Logf("candidates=%t: %s", candidates, explained)
			}
		})
	}
}

func TestCommonTextSearchThresholdAndDateIndexes(t *testing.T) {
	dbtest.SkipIfPostgres(t, "SQLite query plan")
	st := openTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "threshold@example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "threshold", "Threshold")
	require.NoError(t, err)
	var ids []int64
	for i := range 3 {
		id, err := st.UpsertMessage(&Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: fmt.Sprint(i), MessageType: "email", Subject: sql.NullString{String: "meeting", Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, st.UpsertFTS(id, "meeting", "", "", "", ""))
		} else {
			require.NoError(t, st.UpsertFTS(id, "update", "meeting", "", "", ""))
		}
		ids = append(ids, id)
	}
	q := search.Parse("meeting")
	for _, threshold := range []int{2, 3, 4} {
		messages, total, err := st.searchMessagesQueryWithThreshold(t.Context(), q, 0, 3, true, threshold)
		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, messages, 3)
		if threshold < 3 {
			assert.Equal(t, []int64{ids[2], ids[1], ids[0]}, []int64{messages[0].ID, messages[1].ID, messages[2].ID})
		} else {
			assert.Equal(t, ids[0], messages[0].ID)
		}
		got, capped, err := st.SearchMessageIDsQueryContext(t.Context(), q, threshold)
		require.NoError(t, err)
		assert.Equal(t, int64(min(3, threshold+1)), capped)
		if threshold < 3 {
			assert.Equal(t, []int64{ids[2], ids[1]}, got)
		} else {
			assert.ElementsMatch(t, ids, got)
		}
	}
	ctx, release, err := st.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	for _, threshold := range []int{2, 3} {
		messages, total, err := st.searchMessagesQueryWithThreshold(ctx, q, 0, 3, true, threshold)
		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, messages, 3)
		if threshold < 3 {
			assert.Equal(t, []int64{ids[2], ids[1], ids[0]}, []int64{messages[0].ID, messages[1].ID, messages[2].ID})
		} else {
			assert.Equal(t, ids[0], messages[0].ID)
		}
	}
	for _, candidates := range []bool{false, true} {
		plan := st.newestMessageSearchPlan(t.Context(), q, true, candidates)
		statement := "SELECT m.id FROM messages m" + plan.indexHint + " " + plan.join + " WHERE " + plan.where + " ORDER BY " + plan.orderBy + " LIMIT 2"
		explained := dbtest.ExplainQueryPlan(t, st.db.DB, statement, plan.args...)
		if candidates {
			assert.Contains(t, explained, "idx_messages_sent_at")
		} else {
			assert.Contains(t, explained, "idx_messages_live_sent_at")
		}
	}
}
