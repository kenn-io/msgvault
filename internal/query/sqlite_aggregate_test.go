package query

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestAggregations(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name    string
		aggName string
		view    ViewType
		want    []aggExpectation
	}

	tests := []testCase{
		{
			name:    "BySender",
			aggName: "AggregateBySender",
			view:    ViewSenders,
			want:    []aggExpectation{{"alice@example.com", 3}, {"bob@company.org", 2}},
		},
		{
			name:    "BySenderName",
			aggName: "AggregateBySenderName",
			view:    ViewSenderNames,
			// Per-message From-header names (message_recipients.display_name),
			// not the sticky participants.display_name ("Alice Smith").
			want: []aggExpectation{{"Alice", 3}, {"Bob", 2}},
		},
		{
			name:    "ByRecipient",
			aggName: "AggregateByRecipient",
			view:    ViewRecipients,
			want:    []aggExpectation{{"bob@company.org", 3}, {"alice@example.com", 2}, {"carol@example.com", 1}},
		},
		{
			name:    "ByDomain",
			aggName: "AggregateByDomain",
			view:    ViewDomains,
			want:    []aggExpectation{{"example.com", 3}, {"company.org", 2}},
		},
		{
			name:    "ByLabel",
			aggName: "AggregateByLabel",
			view:    ViewLabels,
			want:    []aggExpectation{{"INBOX", 5}, {"Work", 2}, {"IMPORTANT", 1}},
		},
		{
			name:    "ByRecipientName",
			aggName: "AggregateByRecipientName",
			view:    ViewRecipientNames,
			// Per-message display names, not sticky participants.display_name.
			want: []aggExpectation{{"Bob", 3}, {"Alice", 2}, {"Carol", 1}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			rows, err := env.Engine.Aggregate(env.Ctx, tc.view, DefaultAggregateOptions())
			require.NoError(t, err, tc.aggName)
			assertAggRows(t, rows, tc.want)
		})
	}
}

func TestAggregateByTime_AttachmentPlan(t *testing.T) {
	t.Parallel()
	t.Run("DateFilter", func(t *testing.T) {
		env := newTestEnv(t)
		opts := DefaultAggregateOptions()
		opts.After = new(time.Date(2024, 1, 16, 0, 0, 0, 0, time.UTC))
		opts.Before = new(time.Date(2024, 1, 17, 0, 0, 0, 0, time.UTC))

		plan := aggregatePlan(t, env, opts)
		assert.Contains(t, plan, "idx_attachments_message", plan)
		assert.NotContains(t, plan, "SCAN attachments", plan)
	})

	t.Run("Unfiltered", func(t *testing.T) {
		env := newTestEnv(t)
		plan := aggregatePlan(t, env, DefaultAggregateOptions())
		assert.Contains(t, plan, "SCAN attachments", plan)
	})
}

func aggregatePlan(t *testing.T, env *testEnv, opts AggregateOptions) string {
	t.Helper()
	conditions, args := optsToFilterConditions(env.Engine.dialect, opts, "m.")
	conditions = append(conditions, emailOnlyFilterM)
	dim, err := aggDimensionForView(t.Context(), env.Engine.dialect, ViewTime, opts.TimeGranularity)
	require.NoError(t, err)
	sort, err := sortClause(opts)
	require.NoError(t, err)
	sqlText := buildAggregateSQL(dim, "", conditions, sort)
	return dbtest.ExplainQueryPlan(t, env.DB, sqlText, append(args, 100)...)
}

func TestAggregateByLabel_AttachmentFields(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	// Message 2 has two attachments and both INBOX and IMPORTANT labels.
	for _, filtered := range []bool{false, true} {
		opts := DefaultAggregateOptions()
		if filtered {
			opts.After = new(time.Date(2024, 1, 16, 0, 0, 0, 0, time.UTC))
			opts.Before = new(time.Date(2024, 1, 17, 0, 0, 0, 0, time.UTC))
		}
		rows, err := env.Engine.Aggregate(env.Ctx, ViewLabels, opts)
		require.NoError(t, err)
		want := map[string][2]int64{
			"INBOX":     {35000, 3},
			"IMPORTANT": {15000, 2},
			"Work":      {20000, 1},
		}
		if filtered {
			want = map[string][2]int64{"INBOX": {15000, 2}, "IMPORTANT": {15000, 2}}
		}
		got := make(map[string][2]int64, len(rows))
		for _, row := range rows {
			got[row.Key] = [2]int64{row.AttachmentSize, row.AttachmentCount}
		}
		assert.Equal(t, want, got, "filtered=%t", filtered)
	}
}

func TestAggregateDefaultExcludesCalendarEvents(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	calendarSenderID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("calendar@example.com"),
		DisplayName: new("Calendar Sender"),
		Domain:      "example.com",
	})
	env.AddMessage(dbtest.MessageOpts{
		Subject:     "Calendar event",
		SentAt:      "2024-05-01 10:00:00",
		FromID:      calendarSenderID,
		MessageType: "calendar_event",
	})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, DefaultAggregateOptions())
	require.NoError(t, err, "Aggregate(ViewSenders)")
	assert.NotContains(t, aggRowMap(t, rows), "calendar@example.com",
		"default aggregates should exclude calendar events")

	opts := DefaultAggregateOptions()
	opts.SearchQuery = "message_type:calendar_event"
	rows, err = env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "Aggregate(ViewSenders, message_type:calendar_event)")
	assertAggRows(t, rows, []aggExpectation{{Key: "calendar@example.com", Count: 1}})
}

func TestSubAggregateDefaultExcludesCalendarEvents(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	aliceID := env.MustLookupParticipant("alice@example.com")
	calendarRecipientID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("calendar-recipient@example.com"),
		DisplayName: new("Calendar Recipient"),
		Domain:      "example.com",
	})
	env.AddMessage(dbtest.MessageOpts{
		Subject:     "Calendar event",
		SentAt:      "2024-05-01 10:00:00",
		FromID:      aliceID,
		ToIDs:       []int64{calendarRecipientID},
		MessageType: "calendar_event",
	})

	rows, err := env.Engine.SubAggregate(env.Ctx,
		MessageFilter{Sender: "alice@example.com"}, ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate(default)")
	assert.NotContains(t, aggRowMap(t, rows), "calendar-recipient@example.com",
		"default subaggregates should exclude calendar events")

	rows, err = env.Engine.SubAggregate(env.Ctx,
		MessageFilter{Sender: "alice@example.com", MessageType: "calendar_event"},
		ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate(message_type:calendar_event)")
	assertAggRows(t, rows, []aggExpectation{{Key: "calendar-recipient@example.com", Count: 1}})
}

func TestAggregateExplicitEmailMessageTypeIncludesLegacyRows(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	legacySenderID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("legacy@example.com"),
		DisplayName: new("Legacy Sender"),
		Domain:      "example.com",
	})
	bobID := env.MustLookupParticipant("bob@company.org")
	legacyMessageID := env.AddMessage(dbtest.MessageOpts{
		Subject: "Legacy email",
		SentAt:  "2024-05-01 10:00:00",
		FromID:  legacySenderID,
		ToIDs:   []int64{bobID},
	})
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET message_type = '' WHERE id = ?`, legacyMessageID)
	require.NoError(t, err, "clear message_type")

	opts := DefaultAggregateOptions()
	opts.SearchQuery = "message_type:email"
	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "Aggregate(ViewSenders, message_type:email)")
	assertRowsContain(t, rows, []aggExpectation{{Key: "legacy@example.com", Count: 1}})

	rows, err = env.Engine.SubAggregate(env.Ctx,
		MessageFilter{Sender: "legacy@example.com", MessageType: "email"},
		ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate(MessageType=email)")
	assertAggRows(t, rows, []aggExpectation{{Key: "bob@company.org", Count: 1}})
}

func TestAggregateBySenderName_FallbackToEmail(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	noNameID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("noname@test.com"), DisplayName: nil, Domain: "test.com"})
	env.AddMessage(dbtest.MessageOpts{Subject: "No Name Test", SentAt: "2024-05-01 10:00:00", FromID: noNameID})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenderNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateBySenderName")

	assert.Len(t, rows, 3, "expected 3 sender names")

	assertRow(t, rows, "noname@test.com")
}

// TestAggregateBySenderName_FallbackToPhone covers phone-only iMessage/SMS
// participants without a contacts entry: display_name and email_address are
// both empty/NULL but phone_number is set. They must surface under the phone
// number, not vanish from the SenderNames aggregate.
func TestAggregateBySenderName_FallbackToPhone(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	phoneOnlyID := env.AddParticipant(dbtest.ParticipantOpts{
		Phone:       new("+15551234567"),
		DisplayName: new(""),
	})
	env.AddMessage(dbtest.MessageOpts{Subject: "SMS", SentAt: "2024-05-01 10:00:00", FromID: phoneOnlyID})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenderNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateBySenderName")

	assertRow(t, rows, "+15551234567")

	// Same fallback drives the SenderName filter.
	listed := env.MustListMessages(MessageFilter{SenderName: "+15551234567"})
	assert.Len(t, listed, 1, "ListMessages by phone-fallback name")
}

// TestAggregateByRecipientName_FallbackToPhone is the recipient-side analog.
func TestAggregateByRecipientName_FallbackToPhone(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	phoneOnlyID := env.AddParticipant(dbtest.ParticipantOpts{
		Phone:       new("+15557654321"),
		DisplayName: new(""),
	})
	senderID := env.MustLookupParticipant("alice@example.com")
	env.AddMessage(dbtest.MessageOpts{
		Subject: "Group", SentAt: "2024-05-01 10:00:00",
		FromID: senderID, ToIDs: []int64{phoneOnlyID},
	})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewRecipientNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateByRecipientName")

	assertRow(t, rows, "+15557654321")

	listed := env.MustListMessages(MessageFilter{RecipientName: "+15557654321"})
	assert.Len(t, listed, 1, "ListMessages by phone-fallback recipient name")
}

func TestAggregateBySenderName_EmptyStringFallback(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	env := newTestEnv(t)

	emptyID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("empty@test.com"), DisplayName: new(""), Domain: "test.com"})
	spacesID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("spaces@test.com"), DisplayName: new("   "), Domain: "test.com"})
	env.AddMessage(dbtest.MessageOpts{Subject: "Empty Name", SentAt: "2024-05-01 10:00:00", FromID: emptyID})
	env.AddMessage(dbtest.MessageOpts{Subject: "Spaces Name", SentAt: "2024-05-02 10:00:00", FromID: spacesID})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenderNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateBySenderName")

	if !assert.Len(rows, 4, "expected 4 sender names") {
		for _, r := range rows {
			t.Logf("  key=%q count=%d", r.Key, r.Count)
		}
	}

	for _, r := range rows {
		assert.NotEmpty(r.Key, "unexpected empty key")
		assert.NotEqual("   ", r.Key, "unexpected whitespace key")
	}
	assertRowsContain(t, rows, []aggExpectation{
		{"empty@test.com", 1},
		{"spaces@test.com", 1},
	})
}

// TestAggregateBySenderName_PerMessageNames verifies that the SenderNames
// aggregate groups by the actual per-message From-header display name
// (message_recipients.display_name), not the single sticky
// participants.display_name. A high-volume address (e.g. a mailing list)
// sends under many author names over time; crediting all of its traffic to
// one arbitrary stored name misrepresents the data (see break-test F4).
func TestAggregateBySenderName_PerMessageNames(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	env := newTestEnv(t)

	// One address with a single sticky participant name...
	listID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("git@apache.org"),
		DisplayName: new("amoeba (via GitHub)"),
		Domain:      "apache.org",
	})
	// ...but messages sent under two distinct per-message names.
	m1 := env.AddMessage(dbtest.MessageOpts{Subject: "PR 1", SentAt: "2024-06-01 10:00:00", FromID: listID})
	m2 := env.AddMessage(dbtest.MessageOpts{Subject: "PR 2", SentAt: "2024-06-02 10:00:00", FromID: listID})
	m3 := env.AddMessage(dbtest.MessageOpts{Subject: "PR 3", SentAt: "2024-06-03 10:00:00", FromID: listID})
	env.SetFromName(m1, "alice via GitHub")
	env.SetFromName(m2, "alice via GitHub")
	env.SetFromName(m3, "bob via GitHub")

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenderNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateBySenderName")

	counts := aggRowMap(t, rows)
	assert.Equal(int64(2), counts["alice via GitHub"], "per-message name count")
	assert.Equal(int64(1), counts["bob via GitHub"], "per-message name count")
	assert.NotContains(counts, "amoeba (via GitHub)",
		"sticky participant name must not absorb all of the address's traffic")

	// Drill-down by the per-message name must return exactly those messages.
	listed := env.MustListMessages(MessageFilter{SenderName: "alice via GitHub"})
	assert.Len(listed, 2, "ListMessages by per-message sender name")
}

// TestAggregateByRecipientName_PerMessageNames is the recipient-side analog of
// TestAggregateBySenderName_PerMessageNames.
func TestAggregateByRecipientName_PerMessageNames(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	env := newTestEnv(t)

	senderID := env.MustLookupParticipant("alice@example.com")
	listID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("list@apache.org"),
		DisplayName: new("Subscribed"),
		Domain:      "apache.org",
	})
	m1 := env.AddMessage(dbtest.MessageOpts{Subject: "R1", SentAt: "2024-06-01 10:00:00", FromID: senderID, ToIDs: []int64{listID}})
	m2 := env.AddMessage(dbtest.MessageOpts{Subject: "R2", SentAt: "2024-06-02 10:00:00", FromID: senderID, ToIDs: []int64{listID}})
	m3 := env.AddMessage(dbtest.MessageOpts{Subject: "R3", SentAt: "2024-06-03 10:00:00", FromID: senderID, ToIDs: []int64{listID}})
	env.SetRecipientName(m1, listID, "dev list")
	env.SetRecipientName(m2, listID, "dev list")
	env.SetRecipientName(m3, listID, "users list")

	rows, err := env.Engine.Aggregate(env.Ctx, ViewRecipientNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateByRecipientName")

	counts := aggRowMap(t, rows)
	assert.Equal(int64(2), counts["dev list"], "per-message name count")
	assert.Equal(int64(1), counts["users list"], "per-message name count")
	assert.NotContains(counts, "Subscribed",
		"sticky participant name must not absorb all of the address's traffic")

	listed := env.MustListMessages(MessageFilter{RecipientName: "dev list"})
	assert.Len(listed, 2, "ListMessages by per-message recipient name")
}

func TestAggregateByTime(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	opts := DefaultAggregateOptions()
	opts.TimeGranularity = TimeMonth

	rows, err := env.Engine.Aggregate(env.Ctx, ViewTime, opts)
	require.NoError(t, err, "AggregateByTime")

	assertAggRows(t, rows, []aggExpectation{
		{"2024-01", 2},
		{"2024-02", 2},
		{"2024-03", 1},
	})
}

// TestSQLiteEngine_ListsAggregateAndDrill catches a scalar list dimension
// being treated like a label join, which would multiply its counts or apply a
// substring drill predicate.
func TestSQLiteEngine_ListsAggregateAndDrill(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	env := newTestEnv(t)
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET list_id = CASE id
		WHEN 1 THEN '<dev_1@example.test>'
		WHEN 2 THEN '<DEV_1@EXAMPLE.TEST>'
		WHEN 3 THEN '<devA1@example.test>'
		WHEN 4 THEN ''
		ELSE NULL END`)
	require.NoError(err)

	rows, err := env.Engine.Aggregate(env.Ctx, ViewLists, DefaultAggregateOptions())
	require.NoError(err)
	assertAggregateCounts(t, rows, map[string]int64{
		"<DEV_1@EXAMPLE.TEST>": 2,
		"<devA1@example.test>": 1,
	})
	announceRow := requireAggregateRow(t, rows, "<DEV_1@EXAMPLE.TEST>")
	assert.Equal(int64(3000), announceRow.TotalSize)
	assert.Equal(int64(15000), announceRow.AttachmentSize)
	assert.Equal(int64(2), announceRow.AttachmentCount)
	assert.Equal(int64(2), announceRow.TotalUnique)

	filter := MessageFilter{ListID: "<DEV_1@EXAMPLE.TEST>"}
	messages, err := env.Engine.ListMessages(env.Ctx, filter)
	require.NoError(err)
	assert.Len(messages, 2)
	assert.ElementsMatch([]int64{1, 2}, []int64{messages[0].ID, messages[1].ID})

	labels, err := env.Engine.SubAggregate(env.Ctx, filter, ViewLabels, DefaultAggregateOptions())
	require.NoError(err)
	assertAggregateCounts(t, labels, map[string]int64{"INBOX": 2, "IMPORTANT": 1, "Work": 1})
}

// TestSQLiteEngine_ListsUnicodeCaseFold catches SQLite's built-in LOWER being
// used for List-Id grouping or exact drill predicates. SQLite LOWER is ASCII
// only, so the two spellings must be folded by the registered Unicode helper.
func TestSQLiteEngine_ListsUnicodeCaseFold(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	env := newTestEnv(t)
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET list_id = CASE id
		WHEN 1 THEN '<ÉCOLE@example.test>'
		WHEN 2 THEN '<école@example.test>'
		ELSE NULL END`)
	require.NoError(err)

	rows, err := env.Engine.Aggregate(env.Ctx, ViewLists, DefaultAggregateOptions())
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(int64(2), rows[0].Count)

	messages, err := env.Engine.ListMessages(
		env.Ctx, MessageFilter{ListID: "<école@example.test>"})
	require.NoError(err)
	require.Len(messages, 2)
	assert.ElementsMatch([]int64{1, 2}, []int64{messages[0].ID, messages[1].ID})
}

func TestAggregateWithDateFilter(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	opts := DefaultAggregateOptions()
	after := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	opts.After = &after

	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "AggregateBySender with date filter")

	assertAggRows(t, rows, []aggExpectation{
		{"bob@company.org", 2},
		{"alice@example.com", 1},
	})
}

func TestSortingOptions(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	t.Run("SortBySizeDesc", func(t *testing.T) {
		opts := DefaultAggregateOptions()
		opts.SortField = SortBySize
		rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
		require.NoError(t, err, "AggregateBySender")
		assertAggRows(t, rows, []aggExpectation{
			{"alice@example.com", 3},
			{"bob@company.org", 2},
		})
	})

	t.Run("SortBySizeAsc", func(t *testing.T) {
		opts := DefaultAggregateOptions()
		opts.SortField = SortBySize
		opts.SortDirection = SortAsc
		rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
		require.NoError(t, err, "AggregateBySender")
		assertAggRows(t, rows, []aggExpectation{
			{"bob@company.org", 2},
			{"alice@example.com", 3},
		})
	})
}

func TestWithAttachmentsOnlyAggregate(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	opts := DefaultAggregateOptions()
	allRows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "AggregateBySender")

	assertRowsContain(t, allRows, []aggExpectation{
		{"alice@example.com", 3},
		{"bob@company.org", 2},
	})

	opts.WithAttachmentsOnly = true
	attRows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "AggregateBySender with attachment filter")

	assertRowsContain(t, attRows, []aggExpectation{
		{"alice@example.com", 1},
		{"bob@company.org", 1},
	})
}

// =============================================================================
// SubAggregate tests
// =============================================================================

func TestSubAggregates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		filter MessageFilter
		view   ViewType
		want   []aggExpectation
	}{
		{
			name:   "BySender",
			filter: MessageFilter{Recipient: "alice@example.com"},
			view:   ViewSenders,
			want:   []aggExpectation{{"bob@company.org", 2}},
		},
		{
			name:   "BySenderName",
			filter: MessageFilter{Recipient: "alice@example.com"},
			view:   ViewSenderNames,
			want:   []aggExpectation{{"Bob", 2}},
		},
		{
			name:   "ByRecipient",
			filter: MessageFilter{Sender: "alice@example.com"},
			view:   ViewRecipients,
			want:   []aggExpectation{{"bob@company.org", 3}, {"carol@example.com", 1}},
		},
		{
			name:   "ByLabel",
			filter: MessageFilter{Sender: "alice@example.com"},
			view:   ViewLabels,
			want:   []aggExpectation{{"INBOX", 3}, {"IMPORTANT", 1}, {"Work", 1}},
		},
		{
			name:   "ByRecipientName",
			filter: MessageFilter{Sender: "alice@example.com"},
			view:   ViewRecipientNames,
			want:   []aggExpectation{{"Bob", 3}, {"Carol", 1}},
		},
		{
			name:   "RecipientNameWithRecipient",
			filter: MessageFilter{Recipient: "bob@company.org", RecipientName: "Bob"},
			view:   ViewSenders,
			want:   []aggExpectation{{"alice@example.com", 3}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			results, err := env.Engine.SubAggregate(env.Ctx, tc.filter, tc.view, DefaultAggregateOptions())
			require.NoError(t, err, "SubAggregate")
			assertAggRows(t, results, tc.want)
		})
	}
}

func TestSQLiteEngine_SubAggregateSourceScopePrecedence(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	sourceOne := int64(1)
	sourceTwo := env.AddSource(dbtest.SourceOpts{Identifier: "scope@example.com"})
	senderID := env.AddParticipant(dbtest.ParticipantOpts{
		Email: new("scope-sender@example.com"), DisplayName: new("Scope Sender"), Domain: "example.com",
	})
	conversationID := env.AddConversation(dbtest.ConversationOpts{SourceID: sourceTwo, Title: "Scoped"})
	env.AddMessage(dbtest.MessageOpts{
		SourceID: sourceTwo, ConversationID: conversationID, FromID: senderID,
		Subject: "Scoped message", SentAt: "2024-06-01 10:00:00",
	})

	sourceTwoID := sourceTwo
	cases := []struct {
		name   string
		filter MessageFilter
		opts   AggregateOptions
		want   []aggExpectation
	}{
		{
			name:   "option multi overrides filter single",
			filter: MessageFilter{SourceID: &sourceOne, Sender: "scope-sender@example.com"},
			opts:   AggregateOptions{SourceIDs: []int64{sourceTwo}},
			want:   []aggExpectation{{"scope-sender@example.com", 1}},
		},
		{
			name:   "option single overrides filter multi",
			filter: MessageFilter{SourceIDs: []int64{sourceOne}, Sender: "scope-sender@example.com"},
			opts:   AggregateOptions{SourceID: &sourceTwoID},
			want:   []aggExpectation{{"scope-sender@example.com", 1}},
		},
		{
			name:   "option single overrides empty filter",
			filter: MessageFilter{SourceIDs: []int64{}, Sender: "scope-sender@example.com"},
			opts:   AggregateOptions{SourceID: &sourceTwoID},
			want:   []aggExpectation{{"scope-sender@example.com", 1}},
		},
		{
			name:   "explicit empty option overrides filter",
			filter: MessageFilter{SourceID: &sourceTwo, Sender: "scope-sender@example.com"},
			opts:   AggregateOptions{SourceIDs: []int64{}},
			want:   nil,
		},
		{
			name:   "filter remains when options are nil",
			filter: MessageFilter{SourceID: &sourceTwo, Sender: "scope-sender@example.com"},
			opts:   DefaultAggregateOptions(),
			want:   []aggExpectation{{"scope-sender@example.com", 1}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			filter := tc.filter
			opts := DefaultAggregateOptions()
			opts.SourceID = tc.opts.SourceID
			opts.SourceIDs = tc.opts.SourceIDs
			rows, err := env.Engine.SubAggregate(env.Ctx, filter, ViewSenders, opts)
			require.NoError(err, "SubAggregate")
			assertAggRows(t, rows, tc.want)
			if tc.filter.SourceID != nil {
				require.NotNil(filter.SourceID)
				assert.Equal(*tc.filter.SourceID, *filter.SourceID)
			}
			assert.Equal(tc.filter.SourceIDs, filter.SourceIDs)
		})
	}
}

func TestSubAggregate_MatchEmptySenderName(t *testing.T) {
	t.Parallel()
	env := newTestEnvWithEmptyBuckets(t)

	filter := MessageFilter{EmptyValueTargets: map[ViewType]bool{ViewSenderNames: true}}
	results, err := env.Engine.SubAggregate(env.Ctx, filter, ViewLabels, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate with MatchEmptySenderName")

	if !assert.Empty(t, results, "expected 0 label sub-aggregates for empty sender name") {
		for _, r := range results {
			t.Logf("  key=%q count=%d", r.Key, r.Count)
		}
	}
}

func TestSubAggregateIncludesDeletedMessages(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	filter := MessageFilter{Sender: "alice@example.com"}
	resultsBefore, err := env.Engine.SubAggregate(env.Ctx, filter, ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate before")

	env.MarkDeletedByID(1)

	resultsAfter, err := env.Engine.SubAggregate(env.Ctx, filter, ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "SubAggregate after")

	var totalBefore, totalAfter int64
	for _, r := range resultsBefore {
		totalBefore += r.Count
	}
	for _, r := range resultsAfter {
		totalAfter += r.Count
	}

	assert.Equal(t, totalBefore, totalAfter,
		"expected same message count (deleted included)")
}

func TestHideDeletedFromSourceAggregate(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)

	// Before deletion: all 5 messages visible
	opts := DefaultAggregateOptions()
	allRows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(err, "Aggregate")
	var totalBefore int64
	for _, r := range allRows {
		totalBefore += r.Count
	}
	require.Equal(int64(5), totalBefore, "expected 5 total messages before deletion")

	// Mark message 1 as deleted
	env.MarkDeletedByID(1)

	// Without HideDeletedFromSource: deleted messages still included
	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(err, "Aggregate (no hide)")
	var totalWithDeleted int64
	for _, r := range rows {
		totalWithDeleted += r.Count
	}
	assert.Equal(int64(5), totalWithDeleted, "expected 5 messages (deleted included)")

	// With HideDeletedFromSource: deleted messages excluded
	opts.HideDeletedFromSource = true
	rows, err = env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(err, "Aggregate (hide deleted)")
	var totalHidden int64
	for _, r := range rows {
		totalHidden += r.Count
	}
	assert.Equal(int64(4), totalHidden, "expected 4 messages (deleted hidden)")

	// SubAggregate with HideDeletedFromSource
	filter := MessageFilter{Sender: "alice@example.com", HideDeletedFromSource: true}
	subRows, err := env.Engine.SubAggregate(env.Ctx, filter, ViewRecipients, DefaultAggregateOptions())
	require.NoError(err, "SubAggregate (hide deleted)")
	var subTotal int64
	for _, r := range subRows {
		subTotal += r.Count
	}
	// alice has 3 messages, but message 1 is deleted, so 2 should remain
	assert.Equal(int64(2), subTotal, "expected 2 messages for alice (deleted hidden)")
}

func TestSubAggregateByTime(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	env := newTestEnv(t)

	filter := MessageFilter{Sender: "alice@example.com"}
	opts := DefaultAggregateOptions()
	opts.TimeGranularity = TimeMonth

	results, err := env.Engine.SubAggregate(env.Ctx, filter, ViewTime, opts)
	require.NoError(t, err, "SubAggregate")

	assert.Len(results, 2, "expected 2 time periods for alice@example.com's messages")

	for _, r := range results {
		assert.Len(r.Key, 7, "expected YYYY-MM format")
		if len(r.Key) >= 5 {
			assert.Equal(byte('-'), r.Key[4], "expected YYYY-MM format")
		}
	}
}

// =============================================================================
// RecipientName aggregate tests
// =============================================================================

func TestAggregateByRecipientName_FallbackToEmail(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	// Resolve participant IDs dynamically to avoid coupling to seed order.
	aliceID := env.MustLookupParticipant("alice@example.com")

	noNameID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("noname@test.com"), DisplayName: nil, Domain: "test.com"})
	env.AddMessage(dbtest.MessageOpts{Subject: "No Name Recipient", SentAt: "2024-05-01 10:00:00", FromID: aliceID, ToIDs: []int64{noNameID}})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewRecipientNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateByRecipientName")

	assertRow(t, rows, "noname@test.com")
}

func TestAggregateByRecipientName_EmptyStringFallback(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	// Resolve participant IDs dynamically to avoid coupling to seed order.
	aliceID := env.MustLookupParticipant("alice@example.com")

	emptyID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("empty@test.com"), DisplayName: new(""), Domain: "test.com"})
	spacesID := env.AddParticipant(dbtest.ParticipantOpts{Email: new("spaces@test.com"), DisplayName: new("   "), Domain: "test.com"})
	env.AddMessage(dbtest.MessageOpts{Subject: "Empty Rcpt Name", SentAt: "2024-05-01 10:00:00", FromID: aliceID, ToIDs: []int64{emptyID}})
	env.AddMessage(dbtest.MessageOpts{Subject: "Spaces Rcpt Name", SentAt: "2024-05-02 10:00:00", FromID: aliceID, CcIDs: []int64{spacesID}})

	rows, err := env.Engine.Aggregate(env.Ctx, ViewRecipientNames, DefaultAggregateOptions())
	require.NoError(t, err, "AggregateByRecipientName")

	assertRowsContain(t, rows, []aggExpectation{
		{"empty@test.com", 1},
		{"spaces@test.com", 1},
	})
}

// =============================================================================
// Invalid ViewType tests
// =============================================================================

// TestSQLiteEngine_Aggregate_InvalidViewType verifies that invalid ViewType values
// return a clear error from the Aggregate API.
func TestSQLiteEngine_Aggregate_InvalidViewType(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	tests := []struct {
		name     string
		viewType ViewType
	}{
		{name: "ViewTypeCount", viewType: ViewTypeCount},
		{name: "NegativeValue", viewType: ViewType(-1)},
		{name: "LargeValue", viewType: ViewType(999)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := env.Engine.Aggregate(env.Ctx, tt.viewType, DefaultAggregateOptions())
			require.ErrorContains(t, err, "unsupported view type")
		})
	}
}

// TestAggregateDeterministicOrderOnTies verifies that when aggregate values tie
// (e.g., two labels with equal counts), results are sorted deterministically by key ASC.
// This prevents flaky tests and non-deterministic UI ordering.
func TestAggregateDeterministicOrderOnTies(t *testing.T) {
	t.Parallel()
	dbtest.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")

	// Create minimal test data using helpers, explicitly threading IDs to avoid
	// implicit coupling to helper defaults or auto-increment assumptions.
	sourceID := tdb.AddSource(dbtest.SourceOpts{Identifier: "test@gmail.com", DisplayName: "Test Account"})
	convID := tdb.AddConversation(dbtest.ConversationOpts{SourceID: sourceID, Title: "Test Thread"})
	aliceID := tdb.AddParticipant(dbtest.ParticipantOpts{Email: new("alice@example.com"), DisplayName: new("Alice"), Domain: "example.com"})
	bobID := tdb.AddParticipant(dbtest.ParticipantOpts{Email: new("bob@example.com"), DisplayName: new("Bob"), Domain: "example.com"})

	// Create labels with names that would sort differently than insertion order
	// "Zebra" inserted first, "Apple" inserted second - both will have count=1
	zebraID := tdb.AddLabel(dbtest.LabelOpts{Name: "Zebra"})
	appleID := tdb.AddLabel(dbtest.LabelOpts{Name: "Apple"})

	// Add one message with both labels
	msgID := tdb.AddMessage(dbtest.MessageOpts{
		Subject:        "Test",
		SentAt:         "2024-01-01 10:00:00",
		FromID:         aliceID,
		ToIDs:          []int64{bobID},
		SourceID:       sourceID,
		ConversationID: convID,
	})
	tdb.AddMessageLabel(msgID, zebraID)
	tdb.AddMessageLabel(msgID, appleID)

	env := &testEnv{
		TestDB: tdb,
		Engine: NewSQLiteEngine(tdb.DB),
		Ctx:    t.Context(),
	}

	// Default sort is by count DESC. Both labels have count=1, so they should
	// be ordered by key ASC as secondary sort: Apple before Zebra.
	opts := DefaultAggregateOptions()
	rows, err := env.Engine.Aggregate(env.Ctx, ViewLabels, opts)
	require.NoError(t, err, "Aggregate")

	// Verify exact order: Apple (count=1) then Zebra (count=1)
	assertAggRows(t, rows, []aggExpectation{
		{"Apple", 1},
		{"Zebra", 1},
	})
}

// TestAggregateByLabel_WithSearchQuery verifies that label: search in the
// Labels aggregate view only shows matching labels (case-insensitive substring).
func TestAggregateByLabel_WithSearchQuery(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	tests := []struct {
		name       string
		query      string
		wantLabels []string
	}{
		{
			name:       "case_insensitive",
			query:      "label:work",
			wantLabels: []string{"Work"},
		},
		{
			name:       "substring",
			query:      "label:wor",
			wantLabels: []string{"Work"},
		},
		{
			name:       "multi_label_or",
			query:      "label:work label:important",
			wantLabels: []string{"Work", "IMPORTANT"},
		},
		{
			name:       "no_match",
			query:      "label:nonexistent",
			wantLabels: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := DefaultAggregateOptions()
			opts.SearchQuery = tt.query
			rows, err := env.Engine.Aggregate(
				env.Ctx, ViewLabels, opts,
			)
			require.NoError(t, err, "Aggregate")
			gotLabels := make([]string, 0, len(rows))
			for _, r := range rows {
				gotLabels = append(gotLabels, r.Key)
			}
			assert.ElementsMatch(t, tt.wantLabels, gotLabels)
		})
	}
}

func TestAggregateLabelSearchStatsMatchRepeatedFilterRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)
	searchQuery := "label:work label:important"

	rows, err := env.Engine.Aggregate(env.Ctx, ViewLabels,
		AggregateOptions{SearchQuery: searchQuery})
	require.NoError(err)
	assertAggRows(t, rows, []aggExpectation{{"Work", 2}, {"IMPORTANT", 1}})

	stats, err := env.Engine.GetTotalStats(env.Ctx, StatsOptions{
		SearchQuery: searchQuery,
		SearchScope: true,
		GroupBy:     ViewLabels,
	})
	require.NoError(err)
	assert.Equal(int64(3), stats.MessageCount)
}

func TestAggregateLabelSearchStatsCorrelateFilterAndText(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	needle := env.AddLabel(dbtest.LabelOpts{Name: "Needle"})
	env.AddMessageLabel(1, needle)
	workNeedle := env.AddLabel(dbtest.LabelOpts{Name: "Work Needle"})
	env.AddMessageLabel(2, workNeedle)
	searchQuery := "label:Work Needle"

	rows, err := env.Engine.Aggregate(env.Ctx, ViewLabels,
		AggregateOptions{SearchQuery: searchQuery})
	require.NoError(t, err)
	assertAggRows(t, rows, []aggExpectation{{"Work Needle", 1}})

	stats, err := env.Engine.GetTotalStats(env.Ctx, StatsOptions{
		SearchQuery: searchQuery,
		SearchScope: true,
		GroupBy:     ViewLabels,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.MessageCount)
}

// TestSubAggregate_WithSearchQuery verifies that SubAggregate applies
// SearchQuery to filter results (not silently dropped).
func TestSubAggregate_WithSearchQuery(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	// SubAggregate by Labels under sender alice, search "work"
	opts := DefaultAggregateOptions()
	opts.SearchQuery = "label:work"
	filter := MessageFilter{Sender: "alice@example.com"}
	rows, err := env.Engine.SubAggregate(
		env.Ctx, filter, ViewLabels, opts,
	)
	require.NoError(t, err, "SubAggregate")
	// Should return exactly the "Work" label, not all labels for alice
	require.Len(t, rows, 1, "expected 1 label row")
	assert.Equal(t, "Work", rows[0].Key)
}

func TestAggregateSearchMatchesDisplayedKeysAndStats(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		query   string
		wantKey string
		view    ViewType
		setup   func(*testEnv)
	}{
		{
			name:    "label",
			query:   "LabelOnly Needle",
			wantKey: "LabelOnly Needle",
			view:    ViewLabels,
			setup: func(env *testEnv) {
				labelID := env.AddLabel(dbtest.LabelOpts{Name: "LabelOnly Needle"})
				env.AddMessageLabel(1, labelID)
				env.AddMessageLabel(2, env.AddLabel(dbtest.LabelOpts{Name: "LabelOnly"}))
				env.AddMessageLabel(2, env.AddLabel(dbtest.LabelOpts{Name: "Needle"}))
			},
		},
		{
			name:    "sender name",
			query:   "SenderNameOnlyNeedle",
			wantKey: "SenderNameOnlyNeedle",
			view:    ViewSenderNames,
			setup: func(env *testEnv) {
				env.SetFromName(1, "SenderNameOnlyNeedle")
			},
		},
		{
			name:    "recipient name",
			query:   "RecipientNameOnlyNeedle",
			wantKey: "RecipientNameOnlyNeedle",
			view:    ViewRecipientNames,
			setup: func(env *testEnv) {
				env.SetRecipientName(1, env.MustLookupParticipant("bob@company.org"), "RecipientNameOnlyNeedle")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			env := newTestEnv(t)
			env.EnableFTS()
			tt.setup(env)
			filter := MessageFilter{MessageType: MessageTypeEmail}

			rows, err := env.Engine.SubAggregate(env.Ctx, filter, tt.view,
				AggregateOptions{SearchQuery: tt.query})
			require.NoError(err)
			require.Len(rows, 1)
			assert.Equal(tt.wantKey, rows[0].Key)
			assert.Equal(int64(1), rows[0].Count)

			stats, err := env.Engine.GetTotalStats(env.Ctx, StatsOptions{
				Filter:      &filter,
				SearchQuery: tt.query,
				SearchScope: true,
				GroupBy:     tt.view,
			})
			require.NoError(err)
			assert.Equal(int64(1), stats.MessageCount)
		})
	}
}

// TestEscapeSQLiteLike verifies that wildcard characters are escaped
// so they match literally in label search.
func TestEscapeSQLiteLike(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input, want string
	}{
		{"work", "work"},
		{"100%", `100\%`},
		{"in_box", `in\_box`},
		{`path\raw`, `path\\raw`},
		{`%_\`, `\%\_\\`},
	}
	for _, tt := range tests {
		got := escapeSQLiteLike(tt.input)
		assert.Equal(t, tt.want, got, "escapeSQLiteLike(%q)", tt.input)
	}
}

// TestAggregateBySender_RecipientFilterNoOvercount verifies that recipient
// EXISTS filters don't inflate counts when a message has multiple matching
// recipients. Message 1 has to:bob AND to:carol; a search matching both
// must still count message 1 once.
func TestAggregateBySender_RecipientFilterNoOvercount(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	opts := DefaultAggregateOptions()
	// Message 1 (from alice) has to:bob AND to:carol. Searching for
	// both terms exercises the multi-recipient path: with old JOIN-based
	// filters, message 1 would match both joins and be double-counted.
	opts.SearchQuery = "to:bob@company.org to:carol@example.com"
	rows, err := env.Engine.Aggregate(env.Ctx, ViewSenders, opts)
	require.NoError(t, err, "Aggregate")

	m := aggRowMap(t, rows)
	// to: terms use OR — messages 1,2,3 match (all have to:bob, msg 1
	// also has to:carol). With old JOIN filters, message 1 would produce
	// two joined rows (matching bob and carol), inflating to count 4.
	assert.Equal(t, int64(3), m["alice@example.com"], "alice count (no overcount)")
}

// TestSQLiteEngine_SubAggregate_InvalidViewType verifies that invalid ViewType values
// return a clear error from the SubAggregate API.
func TestSQLiteEngine_SubAggregate_InvalidViewType(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	tests := []struct {
		name     string
		viewType ViewType
	}{
		{name: "ViewTypeCount", viewType: ViewTypeCount},
		{name: "NegativeValue", viewType: ViewType(-1)},
		{name: "LargeValue", viewType: ViewType(999)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filter := MessageFilter{Sender: "alice@example.com"}
			_, err := env.Engine.SubAggregate(env.Ctx, filter, tt.viewType, DefaultAggregateOptions())
			require.ErrorContains(t, err, "unsupported view type")
		})
	}
}

func TestAggregateByRecipient_CountsMessageOnceAcrossRoles(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	senderID := env.MustLookupParticipant("alice@example.com")
	readerID := env.AddParticipant(dbtest.ParticipantOpts{
		Email:       new("reader@example.net"),
		DisplayName: new("Reader"),
		Domain:      "example.net",
	})
	env.AddMessage(dbtest.MessageOpts{
		Subject: "To only", SentAt: "2024-06-01 10:00:00", SizeEstimate: 500,
		FromID: senderID, ToIDs: []int64{readerID},
	})
	env.AddMessage(dbtest.MessageOpts{
		Subject: "To and Cc", SentAt: "2024-06-02 10:00:00", SizeEstimate: 500,
		FromID: senderID, ToIDs: []int64{readerID}, CcIDs: []int64{readerID},
	})

	listed := env.MustListMessages(MessageFilter{Recipient: "reader@example.net"})
	require.Len(t, listed, 2)

	rows, err := env.Engine.Aggregate(env.Ctx, ViewRecipients, DefaultAggregateOptions())
	require.NoError(t, err, "Aggregate(ViewRecipients)")
	var reader *AggregateRow
	for i := range rows {
		if rows[i].Key == "reader@example.net" {
			reader = &rows[i]
		}
	}
	require.NotNil(t, reader, "reader@example.net row")
	assert.Equal(t, int64(len(listed)), reader.Count)
	assert.Equal(t, int64(1000), reader.TotalSize)
}
