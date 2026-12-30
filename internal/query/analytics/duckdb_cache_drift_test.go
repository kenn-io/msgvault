package analytics

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestNewMailSurvivesPublicationDuringList(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	require.NoError(t, err)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	build := func(subject string, sent time.Time) string {
		t.Helper()
		id := b.AddMessage(parquettest.MessageOpt{Subject: subject, SentAt: sent})
		m := b.Messages[len(b.Messages)-1]
		_, err := st.DB().ExecContext(ctx, "INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES (?,?,?,'email')", m.ConversationID, source.ID, m.SourceMessageID)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, "INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,sent_at) VALUES (?,?,?,?,'email',?,?)", id, source.ID, m.SourceMessageID, m.ConversationID, subject, sent)
		require.NoError(t, err)
		dir, cleanup := b.Build()
		t.Cleanup(cleanup)
		state, err := cachepub.ReadCacheSyncState(dir)
		require.NoError(t, err)
		state.LastMessageID = id
		parquettest.WritePolicyCacheState(t, dir, state)
		return dir
	}
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	dir := build("Old", now)
	engine, err := Open(ctx, dir, path, st.DB())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	next := build("New", now.Add(time.Hour))
	page, err := engine.Explore(ctx, query.ExploreRequest{})
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)

	// Opening the live snapshot happens after reading the page's watermark
	// but before checking the published cache for duplicate keys.
	retired := filepath.Join(t.TempDir(), "retired")
	engine.live.SetFTSSearchReady(func() bool {
		return assert.NoError(t, os.Rename(dir, retired)) && assert.NoError(t, os.Rename(next, dir))
	})
	_, err = engine.AddNewMail(ctx, page, 2, nil)
	require.NoError(t, err)
	require.Len(t, page.Rows, 2)
	assert.Equal(t, "New", page.Rows[0].Title)
}

func bobExchangeFixture(t *testing.T) (*parquettest.Builder, int64) {
	t.Helper()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSource("me@example.test")
	me := b.AddParticipant("me@example.test", "example.test", "Me")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob")
	received := b.AddMessage(parquettest.MessageOpt{Subject: "Hello from Bob", SentAt: time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)})
	b.AddFrom(received, bob, "Bob")
	b.AddTo(received, me, "Me")
	sent := b.AddMessage(parquettest.MessageOpt{Subject: "Reply to Bob", SentAt: time.Date(2024, 1, 16, 10, 0, 0, 0, time.UTC), IsFromMe: true})
	b.AddFrom(sent, me, "Me")
	b.AddTo(sent, bob, "Bob")
	b.AddOwnerParticipant(sourceID, me)

	return b, sent
}

// TestDuckDBEngine_AnalyticalEndpointsFollowCommittedCacheSchemaSwap is the
// regression test for view-based analytical endpoints (Explore, Relationships,
// People, timelines) retaining stale view definitions after a live cache
// publication. Unlike the drift tests above, the swap here is COMMITTED — the
// dataset fingerprint and watermarks are republished, so the ready-cache read
// lock admits the query — and the same engine instance must re-register its
// Parquet views against the new schema instead of failing with
// "Column ... in REPLACE list not found in FROM clause".
func TestDuckDBEngine_AnalyticalEndpointsFollowCommittedCacheSchemaSwap(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	b, _ := bobExchangeFixture(t)

	analyticsDir, cleanup := b.Build()
	t.Cleanup(cleanup)

	engine, err := Open(t.Context(), analyticsDir, "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	ctx := t.Context()
	now := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)

	exploreBefore, err := engine.Explore(ctx, query.ExploreRequest{})
	require.NoError(err, "Explore before swap")
	require.Len(exploreBefore.Rows, 2)
	relBefore, err := engine.Relationships(ctx, query.RelationshipsRequest{Now: now, Limit: 10, ShowAll: true})
	require.NoError(err, "Relationships before swap")
	require.Len(relBefore.Rows, 1)
	require.True(engine.HasCol(parquetviews.DatasetMessages, "message_type"),
		"message_type should be detected as present in the initial schema")

	// A stale cache builder republishes the messages Parquet with the OLD
	// schema (no attachment_count/sender_id/message_type/is_from_me) and
	// commits the swap: new dataset fingerprint, advanced watermarks.
	const legacyMessagesCols = "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, deleted_from_source_at, year, month"
	msgPath := filepath.Join(analyticsDir, "messages", "year=2024", "data.parquet")
	parquettest.RewriteParquet(t, msgPath, legacyMessagesCols, `
		(1::BIGINT, 1::BIGINT, 'msg1', 200::BIGINT, 'Hello from Bob', 'Preview 1', TIMESTAMP '2024-01-15 10:00:00', 0::BIGINT, false, NULL::TIMESTAMP, 2024, 1),
		(2::BIGINT, 1::BIGINT, 'msg2', 201::BIGINT, 'Reply to Bob', 'Preview 2', TIMESTAMP '2024-01-16 10:00:00', 0::BIGINT, false, NULL::TIMESTAMP, 2024, 1)
	`)
	parquettest.RepublishCacheState(t, analyticsDir)

	exploreAfter, err := engine.Explore(ctx, query.ExploreRequest{})
	require.NoError(err, "Explore after committed schema swap must re-register views, not bind stale REPLACE lists")
	require.Len(exploreAfter.Rows, 2)
	assert.Equal(int64(2), exploreAfter.TotalCount)
	for _, row := range exploreAfter.Rows {
		assert.Equal(query.EntryEmail, row.Kind, "synthesized empty message_type classifies as email")
	}
	assert.NotEqual(exploreBefore.CacheRevision, exploreAfter.CacheRevision,
		"republication must produce a new committed cache revision")
	assert.False(engine.HasCol(parquetviews.DatasetMessages, "message_type"),
		"optional-column probe must reflect the swapped-in schema")

	relAfter, err := engine.Relationships(ctx, query.RelationshipsRequest{Now: now, Limit: 10, ShowAll: true})
	require.NoError(err, "Relationships after committed schema swap")
	require.Len(relAfter.Rows, 1)
	assert.Equal("Bob", relAfter.Rows[0].DisplayLabel)
	assert.Equal(exploreAfter.CacheRevision, relAfter.CacheRevision)
	assert.NotEqual(relBefore.CacheRevision, relAfter.CacheRevision,
		"relationship reads must report the newly committed revision")
}

func TestDuckDBEngine_ReloadsOwnerEventIDsAfterPublication(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("owner@example.test")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	person := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(source, owner)
	event := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "calendar_event"})
	b.AddFrom(event, person, "Person")
	b.AddTo(event, owner, "Owner")
	root, cleanup := b.Build()
	t.Cleanup(cleanup)
	engine, err := Open(t.Context(), root, "", nil)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(engine.Close()) })
	request := query.ExploreRequest{PersonInteractionsOnly: true, Context: query.Context{ParticipantIDs: []int64{person}}}
	before, err := engine.Explore(t.Context(), request)
	require.NoError(err)
	require.Len(before.Rows, 1)
	assert.Equal(event, *before.Rows[0].AnchorMessageID)

	activity := parquettest.FirstRequiredParquet(t, root, identityindex.DatasetActivity)
	_, err = engine.DB().ExecContext(t.Context(), "COPY (SELECT * REPLACE (false AS is_owner) FROM read_parquet('"+parquettest.EscapePath(activity)+"')) TO '"+parquettest.EscapePath(activity)+".tmp' (FORMAT PARQUET)")
	require.NoError(err)
	require.NoError(os.Rename(activity+".tmp", activity))
	owners := parquettest.FirstRequiredParquet(t, root, parquetviews.DatasetOwnerParticipants)
	_, err = engine.DB().ExecContext(t.Context(), "COPY (SELECT * FROM read_parquet('"+parquettest.EscapePath(owners)+"') WHERE false) TO '"+parquettest.EscapePath(owners)+".tmp' (FORMAT PARQUET)")
	require.NoError(err)
	require.NoError(os.Rename(owners+".tmp", owners))
	parquettest.RepublishCacheState(t, root)

	after, err := engine.Explore(t.Context(), request)
	require.NoError(err)
	assert.Empty(after.Rows, "republication removes events the owner no longer attended")
	assert.Equal(int64(0), after.TotalCount)
}

func TestDuckDBEngine_ReloadsUnsentIDsAfterPublicationAndRetriesFailedRefresh(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"reloads after sent publication", "retries after unreadable activity is restored"} {
		t.Run(outcome, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			b, sent := bobExchangeFixture(t)
			b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", sent)
			root, cleanup := b.Build()
			t.Cleanup(cleanup)
			engine, err := Open(t.Context(), root, "", nil)
			require.NoError(err)
			t.Cleanup(func() { require.NoError(engine.Close()) })
			_, err = engine.DB().ExecContext(t.Context(), "SET enable_external_file_cache = false")
			require.NoError(err)
			after := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			request := query.PersonSearchRequest{Explore: query.ExploreRequest{Context: query.Context{After: &after}}, Query: "Bob"}
			people, err := engine.SearchPeople(t.Context(), request)
			require.NoError(err)
			require.Len(people.Rows, 1)
			assert.Equal(int64(1), people.Rows[0].ActivityCount)
			assert.Equal(time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC), people.Rows[0].LastAt)

			wantCount := int64(2)
			wantLast := time.Date(2024, 1, 16, 10, 0, 0, 0, time.UTC)
			if outcome == "reloads after sent publication" {
				_, err = identityindex.Build(t.Context(), engine.DB(), identityindex.BuildOptions{
					Mode: identityindex.ModeFull, StagedBaseRoot: root, OutputRoot: root,
				})
				require.NoError(err)
				parquettest.RepublishCacheState(t, root)
			} else {
				activity := parquettest.FirstRequiredParquet(t, root, identityindex.DatasetActivity)
				original, err := os.ReadFile(activity)
				require.NoError(err)
				unreadable := append([]byte(nil), original...)
				copy(unreadable[len(unreadable)-4:], "FAIL")
				require.NoError(os.WriteFile(activity, unreadable, 0o600))
				info, err := os.Stat(activity)
				require.NoError(err)
				parquettest.RepublishCacheState(t, root)
				messages, err := engine.ListMessages(t.Context(), query.MessageFilter{})
				require.NoError(err, "base messages remain available when contact refresh fails")
				assert.Len(messages, 2)
				_, err = engine.SearchPeople(t.Context(), request)
				require.Error(err, "contact reads must reject stale exclusions")
				require.ErrorContains(err, "load activity exclusion IDs", "surface the refresh failure instead of querying a missing exclusion table")
				_, err = engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{Explore: query.ExploreRequest{SentOnly: true}})
				require.ErrorContains(err, "load activity exclusion IDs", "SentOnly analysis must reject the prior exclusion set")
				_, err = engine.Explore(t.Context(), query.ExploreRequest{PersonInteractionsOnly: true})
				require.ErrorContains(err, "load activity exclusion IDs", "person interactions must reject the prior owner event set")
				_, err = engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: 2, Year: 2024})
				require.ErrorContains(err, "load activity exclusion IDs", "calendar must reject stale owners")
				_, err = engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: 2})
				require.ErrorContains(err, "load activity exclusion IDs", "timeline must reject stale owners")
				require.NoError(os.WriteFile(activity, original, 0o600))
				// Restore the bytes without a new marker or shard-stat change. A failed
				// contact refresh must retry even when the committed signature is unchanged.
				require.NoError(os.Chtimes(activity, info.ModTime(), info.ModTime()))
				wantCount = 1
				wantLast = time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
			}
			people, err = engine.SearchPeople(t.Context(), request)
			require.NoError(err, "contact reads recover on retry")
			require.Len(people.Rows, 1)
			assert.Equal(wantCount, people.Rows[0].ActivityCount)
			assert.Equal(wantLast, people.Rows[0].LastAt)
			messages, err := engine.ListMessages(t.Context(), query.MessageFilter{})
			require.NoError(err)
			assert.Len(messages, 2)
		})
	}
}
