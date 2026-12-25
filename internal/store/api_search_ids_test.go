package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSearchMessageIDsQueryScopeAndTotal(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	f := storetest.New(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, externalID := range []string{"older", "newer", "deleted"} {
		id := f.NewMessage().WithSourceMessageID(externalID).WithSubject("glacier").
			WithSentAt(day.Add(time.Duration(i)*24*time.Hour)).Create(t, f.Store)
		requirements.NoError(f.Store.UpsertFTS(id, "glacier", "", "", "", ""))
	}
	requirements.NoError(f.Store.MarkMessageDeleted(f.Source.ID, "deleted"))
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	requirements.NoError(err)
	conversation, err := f.Store.EnsureConversation(t.Context(), other.ID, "other", "Other thread")
	requirements.NoError(err)
	id := storetest.NewMessage(other.ID, conversation).WithSubject("glacier").
		WithSentAt(day.Add(3*24*time.Hour)).Create(t, f.Store)
	requirements.NoError(f.Store.UpsertFTS(id, "glacier", "", "", "", ""))

	for _, tc := range []struct {
		name  string
		query search.Query
		limit int
		ids   []int64
		total int64
	}{
		{"bounded newest pool", search.Query{TextTerms: []string{"glacier"}, DeletionScope: search.DeletionScopeAny}, 2, []int64{4, 3}, 3},
		{"active", search.Query{TextTerms: []string{"glacier"}}, 10, []int64{4, 2, 1}, 3},
		{"deleted", search.Query{TextTerms: []string{"glacier"}, DeletionScope: search.DeletionScopeDeleted}, 10, []int64{3}, 1},
		{"source before cap", search.Query{TextTerms: []string{"glacier"}, AccountIDs: []int64{f.Source.ID}}, 1, []int64{2}, 2},
		{"date before cap", search.Query{TextTerms: []string{"glacier"}, BeforeDate: new(day.Add(24 * time.Hour))}, 1, []int64{1}, 1},
		{"empty", search.Query{TextTerms: []string{"xylophone"}}, 10, []int64{}, 0},
		{"tokenless", search.Query{TextTerms: []string{"!!!"}}, 10, []int64{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &tc.query, tc.limit)
			require.NoError(t, err)
			if tc.name == "bounded newest pool" {
				assert.Equal(t, tc.ids, ids)
			} else {
				assert.ElementsMatch(t, tc.ids, ids)
			}
			assert.Equal(t, tc.total, total)
		})
	}
	t.Run("newest precedes relevance above the limit", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		subjectHit := f.NewMessage().WithSubject("alpine").WithSentAt(day).Create(t, f.Store)
		requirements.NoError(f.Store.UpsertFTS(subjectHit, "alpine", "", "", "", ""))
		bodyHit := f.NewMessage().WithSubject("update").WithSentAt(day.Add(24*time.Hour)).Create(t, f.Store)
		requirements.NoError(f.Store.UpsertFTS(bodyHit, "update", "alpine", "", "", ""))
		ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"alpine"}}, 1)
		requirements.NoError(err)
		assertions.Equal([]int64{bodyHit}, ids)
		assertions.Equal(int64(2), total)
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = f.Store.SearchMessageIDsQueryContext(ctx, &search.Query{TextTerms: []string{"glacier"}}, 10)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestSearchMessageIDsTimedBoundsSpareAllDayEvents(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	f := storetest.New(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	create := func(messageType, metadata string) int64 {
		id := f.NewMessage().WithSubject("glacier").WithSentAt(day).Create(t, f.Store)
		_, err := f.Store.DB().ExecContext(t.Context(),
			f.Store.Rebind("UPDATE messages SET message_type = ? WHERE id = ?"), messageType, id)
		requirements.NoError(err)
		if metadata != "" {
			requirements.NoError(f.Store.SetMessageMetadata(id, sql.NullString{String: metadata, Valid: true}))
		}
		requirements.NoError(f.Store.UpsertFTS(id, "glacier", "", "", "", ""))
		return id
	}
	allDay := create("calendar_event", `{"all_day":true}`)
	create("calendar_event", `{"all_day":false}`)
	create("calendar_event", "")
	create("email", `{"all_day":true}`)

	for _, q := range []search.Query{
		{TimedAfterDate: new(day.Add(time.Hour))},
		{TimedBeforeDate: new(day)},
	} {
		q.TextTerms = []string{"glacier"}
		ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &q, 1)
		requirements.NoError(err)
		assert.Equal(t, []int64{allDay}, ids)
		assert.Equal(t, int64(1), total)
	}
}

func TestSearchMessageIDsFTSDoesNotFallBack(t *testing.T) {
	f := storetest.New(t)
	id := f.NewMessage().WithSubject("parcel123456").Create(t, f.Store)
	require.NoError(t, f.Store.UpsertFTS(id, "parcel123456", "", "", "", ""))
	q := &search.Query{TextTerms: []string{"parcel123456"}}
	ids, total, err := f.Store.SearchMessageIDsFTSContext(t.Context(), q, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{id}, ids)
	assert.Equal(t, int64(1), total)
	if f.Store.IsPostgreSQL() {
		return
	}
	_, err = f.Store.DB().ExecContext(t.Context(), "DROP TABLE messages_fts")
	require.NoError(t, err)
	_, _, err = f.Store.SearchMessageIDsFTSContext(t.Context(), q, 10)
	require.Error(t, err)
	ids, _, err = f.Store.SearchMessageIDsQueryContext(t.Context(), q, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{id}, ids)
}

func TestRFC822MessageIDsContext(t *testing.T) {
	f := storetest.New(t)
	mail := f.NewMessage().Create(t, f.Store)
	chat := f.NewMessage().Create(t, f.Store)
	missing := f.NewMessage().Create(t, f.Store)
	archiveOnly := f.NewMessage().Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = '<mail@example.test>' WHERE id = ?`), mail)
	require.NoError(t, err)
	// This synthetic row tests the type filter even if a non-email has an ID.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'sms', rfc822_message_id = '<chat@example.test>' WHERE id = ?`), chat)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = '<archive@example.test>' WHERE id = ?`), archiveOnly)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO source_merge_archive_only_messages (message_id) VALUES (?)`), archiveOnly)
	require.NoError(t, err)
	ids, err := f.Store.RFC822MessageIDsContext(t.Context(), []int64{mail, chat, missing, archiveOnly})
	require.NoError(t, err)
	assert.Equal(t, map[int64]string{mail: "<mail@example.test>"}, ids)
}

func TestSearchMessageIDsQueryTiesAtCap(t *testing.T) {
	f := storetest.New(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	conversation, err := f.Store.EnsureConversation(t.Context(), other.ID, "other", "Other")
	require.NoError(t, err)
	for _, message := range []struct {
		source, conversation int64
		externalID           string
	}{
		{f.Source.ID, f.ConvID, "z"},
		{f.Source.ID, f.ConvID, "a"},
		{other.ID, conversation, "0"},
	} {
		id := storetest.NewMessage(message.source, message.conversation).WithSourceMessageID(message.externalID).WithSubject("glacier").WithSentAt(day).Create(t, f.Store)
		require.NoError(t, f.Store.UpsertFTS(id, "glacier", "", "", "", ""))
	}
	ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"glacier"}}, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Equal(t, []int64{2}, ids)
}

func TestSearchMessageIDsQueryExcludesRestrictedChatAboveCap(t *testing.T) {
	f := storetest.New(t)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 2 {
		id := f.NewMessage().WithSubject("glacier").WithSentAt(day.Add(time.Duration(i)*time.Hour)).Create(t, f.Store)
		require.NoError(t, f.Store.UpsertFTS(id, "glacier", "", "", "", ""))
	}
	chat, err := f.Store.GetOrCreateSource("slack", "chat@example.test")
	require.NoError(t, err)
	conversation, err := f.Store.EnsureConversation(t.Context(), chat.ID, "restricted", "Restricted")
	require.NoError(t, err)
	require.NoError(t, f.Store.SetConversationPolicyOverride(t.Context(), chat.ID, "restricted", conversationpolicy.Cold))
	id := storetest.NewMessage(chat.ID, conversation).WithSubject("glacier").WithSentAt(day.Add(2*time.Hour)).Create(t, f.Store)
	require.NoError(t, f.Store.UpsertFTS(id, "glacier", "", "", "", ""))
	ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"glacier"}}, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Equal(t, []int64{2}, ids)
}

func TestSearchMessagesFilenameLiteralFilters(t *testing.T) {
	require := require.New(t)

	f := storetest.New(t)
	id := f.NewMessage().WithSubject("Plan").Create(t, f.Store)
	other := f.NewMessage().WithSubject("Plan").Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,mime_type,size,storage_path,content_hash) VALUES (?,'Budget%_Plan.PDF','application/pdf',10,'synthetic',NULL),(?,'界.csv','text/csv',10,'synthetic',NULL),(?,'BudgetXXPlan.pdf','application/pdf',10,'synthetic',NULL),(?,'界.csv','text/csv',10,'synthetic',NULL)`), id, id, other, other)
	require.NoError(err)
	rows, _, err := f.Store.SearchMessagesQueryContext(t.Context(), search.Parse(`filename:budget%_ filename:界`), 0, 1)
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(t, id, rows[0].ID)
}
