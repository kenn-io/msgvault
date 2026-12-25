package hybrid

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
)

func newFilterTestDB(t *testing.T) *sql.DB {
	t.Helper()
	require := require.New(t)
	db := testutil.NewSQLiteTestStore(t).DB()
	participants := []string{
		"alice@example.com",
		"bob@example.com",
		"carol@other.com",
		"dave.work@example.com",
	}
	for _, p := range participants {
		domain := p[strings.LastIndex(p, "@")+1:]
		_, err := db.ExecContext(t.Context(), `INSERT INTO participants (email_address, domain) VALUES (?, ?)`, p, domain)
		require.NoError(err, "insert participant")
	}
	for _, l := range []string{"INBOX", "Work", "Archive"} {
		_, err := db.ExecContext(t.Context(), `INSERT INTO labels (name) VALUES (?)`, l)
		require.NoError(err, "insert label")
	}
	return db
}

func TestBuildFilterExactUnicodeLabel(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	labels := f.EnsureLabels(map[string]string{"a": "école", "b": "école notes"}, "user")
	filter, err := BuildFilter(t.Context(), f.Store.DB(), f.Store.Rebind, &search.Query{ExactLabels: []string{"École"}})
	require.NoError(t, err)
	assert.Equal(t, [][]int64{{labels["a"]}}, filter.LabelGroups)
}

func TestApplyMessageFilterPreservesExactTUIScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	db := newFilterTestDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO labels (name) VALUES (?)`, "Work Notes")
	require.NoError(err)
	sourceID := int64(7)
	conversationID := int64(42)
	filter := vector.Filter{}

	err = ApplyMessageFilter(t.Context(), db, nil, &filter, query.MessageFilter{
		SourceID:            &sourceID,
		ConversationID:      &conversationID,
		Sender:              "alice@example.com",
		Recipient:           "bob@example.com",
		Domain:              "example.com",
		Label:               "work",
		MessageType:         "email",
		TimeRange:           query.TimeRange{Period: "2025"},
		WithAttachmentsOnly: true,
	})
	require.NoError(err)

	assert.Equal([]int64{7}, filter.SourceIDs)
	assert.Equal([]int64{42}, filter.ConversationIDs)
	assert.Equal([]string{"alice@example.com"}, filter.SenderTerms)
	require.Len(filter.RecipientAnyGroups, 1)
	assert.Equal([]int64{2}, filter.RecipientAnyGroups[0])
	assert.Equal("example.com", filter.SenderDomain)
	_, err = db.ExecContext(t.Context(), `UPDATE participants SET phone_number = '+12025550199' WHERE id = 1`)
	require.NoError(err)
	var phone vector.Filter
	require.NoError(ApplyMessageFilter(t.Context(), db, nil, &phone, query.MessageFilter{Sender: "+12025550199"}))
	assert.Equal([][]int64{{1}}, phone.SenderExactGroups)
	require.Len(filter.LabelGroups, 1)
	assert.Equal([]int64{2}, filter.LabelGroups[0], "label equality is case-insensitive")
	assert.Equal([]string{"email"}, filter.MessageTypes)
	if assert.NotNil(filter.HasAttachment) {
		assert.True(*filter.HasAttachment)
	}
	if assert.NotNil(filter.After) {
		assert.Equal(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), *filter.After)
	}
	if assert.NotNil(filter.Before) {
		assert.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), *filter.Before)
	}
}

func TestApplyMessageFilterIntersectsExistingScope(t *testing.T) {
	assert := assert.New(t)
	db := newFilterTestDB(t)
	sourceID := int64(7)
	conversationID := int64(7)
	filter := vector.Filter{
		SourceIDs:       []int64{8},
		ConversationIDs: []int64{8},
		MessageTypes:    []string{"sms"},
	}

	err := ApplyMessageFilter(t.Context(), db, nil, &filter, query.MessageFilter{
		SourceID:       &sourceID,
		ConversationID: &conversationID,
		MessageType:    "email",
	})
	require.NoError(t, err)

	assert.Equal([]int64{noMatchSentinel}, filter.SourceIDs)
	assert.Equal([]int64{noMatchSentinel}, filter.ConversationIDs)
	assert.Equal([]string{"__msgvault_no_matching_message_type__"}, filter.MessageTypes)
}

func TestApplyMessageFilterListIDIsNotDropped(t *testing.T) {
	db := newFilterTestDB(t)
	filter := vector.Filter{}

	err := ApplyMessageFilter(t.Context(), db, nil, &filter, query.MessageFilter{
		ListID: "<Dev@Example.Test>",
	})

	require.NoError(t, err)
	assert.False(t, filter.IsEmpty(), "the exact List-ID must restrict hybrid candidates")
	assert.Equal(t, "<Dev@Example.Test>", filter.ListID)
}

func TestApplyMessageFilterRejectsInvalidTimePeriod(t *testing.T) {
	db := newFilterTestDB(t)
	filter := vector.Filter{}

	err := ApplyMessageFilter(t.Context(), db, nil, &filter, query.MessageFilter{
		TimeRange: query.TimeRange{Period: "this-week"},
	})

	require.Error(t, err)
	require.ErrorContains(t, err, "invalid time_period")
	require.ErrorContains(t, err, "YYYY, YYYY-MM, or YYYY-MM-DD")
}

func TestBuildFilter_ExactRecipient(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)
	_, err := db.ExecContext(ctx, "INSERT INTO participants (email_address) VALUES ('malice@example.com'), ('alice@example.com.au')")
	require.NoError(t, err)
	f, err := BuildFilter(ctx, db, nil, search.Parse(`to:"Alice <alice@example.com>" -cc:"Alice <alice@example.com>"`))
	require.NoError(t, err)
	require.Len(t, f.ToGroups, 1)
	assert.Len(t, f.ToGroups[0], 1)
	assert.Equal(t, f.ToGroups, f.Exclude.CcGroups)
}

// Recipient terms resolve to matching participant IDs.
func TestBuildFilter_RecipientAddressesResolveViaSubstring(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	for _, email := range []string{"wei.wu@example.org", "x.wei.wu@example.org", "bob@wei.wu", "bob@mail.wei.wu", "bob@wei.wu.com"} {
		_, err := db.ExecContext(ctx, "INSERT INTO participants (email_address) VALUES (?)", email)
		require.NoError(err)
	}
	dotted, err := BuildFilter(ctx, db, nil, search.Parse("to:wei.wu -cc:wei.wu"))
	require.NoError(err)
	require.Len(dotted.ToGroups, 1)
	assert.Len(dotted.ToGroups[0], 2)
	assert.Equal(dotted.ToGroups, dotted.Exclude.CcGroups)
	domain, err := BuildFilter(ctx, db, nil, search.Parse("to:@wei.wu -cc:@wei.wu"))
	require.NoError(err)
	require.Len(domain.ToGroups, 1)
	assert.Len(domain.ToGroups[0], 1)
	assert.Equal(domain.ToGroups, domain.Exclude.CcGroups)
	q := search.Parse(`to:alice cc:other.com`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")

	// to:alice → one group with one id.
	require.Len(f.ToGroups, 1, "ToGroups should have one group")
	assert.Lenf(f.ToGroups[0], 1, "want one group with one id (alice); got %v", f.ToGroups)
	// cc:other.com → one group with one id (carol).
	require.Len(f.CcGroups, 1, "CcGroups should have one group")
	assert.Lenf(f.CcGroups[0], 1, "want one group with one id (carol); got %v", f.CcGroups)

	_, err = db.ExecContext(t.Context(), "INSERT INTO participants (email_address) VALUES ('ann@example.com'),('joann@example.com'),('ann@example.com.example')")
	require.NoError(err)
	f, err = BuildFilter(t.Context(), db, nil, search.Parse("to:ANN@example.com cc:ann@example.com bcc:ann@example.com -to:ann@example.com"))
	require.NoError(err)
	for _, groups := range [][][]int64{f.ToGroups, f.CcGroups, f.BccGroups, f.Exclude.ToGroups} {
		assert.Equal([][]int64{{10}}, groups)
	}
}

// TestBuildFilter_SizeAndSubjectAndDate confirms that larger:/smaller:,
// subject:, and date bounds flow through to the Filter struct unchanged.
func TestBuildFilter_SizeAndSubjectAndDate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`larger:1M smaller:10M subject:quarterly subject:"offsite plan" after:2025-01-01 before:2025-06-01`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")
	if assert.NotNil(f.LargerThan, "LargerThan") {
		assert.Equal(int64(1024*1024), *f.LargerThan)
	}
	if assert.NotNil(f.SmallerThan, "SmallerThan") {
		assert.Equal(int64(10*1024*1024), *f.SmallerThan)
	}
	require.Len(f.SubjectSubstrings, 2)
	assert.Equal("quarterly", f.SubjectSubstrings[0])
	assert.Equal("offsite plan", f.SubjectSubstrings[1])
	assert.NotNil(f.After, "After should be parsed")
	assert.NotNil(f.Before, "Before should be parsed")
}

func TestBuildFilter_MessageType(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)

	f, err := BuildFilter(ctx, db, nil, search.Parse(`message_type=sms message_type:mms lunch`))
	require.NoError(t, err, "BuildFilter")

	assert.Equal(t, []string{"sms", "mms"}, f.MessageTypes, "MessageTypes")
}

// TestBuildFilter_ListIDs catches hybrid search dropping repeated list:
// operators before they reach the candidate backend.
func TestBuildFilter_ListIDs(t *testing.T) {
	db := newFilterTestDB(t)

	f, err := BuildFilter(t.Context(), db, nil, search.Parse(`list:announce list-id:shared`))
	require.NoError(t, err, "BuildFilter")
	assert.Equal(t, []string{"announce", "shared"}, f.ListIDSubstrings)
}

func TestBuildFilter_SourceIDs(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)
	q := search.Parse(`lunch`)
	q.AccountIDs = []int64{17, 23}

	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(t, err, "BuildFilter")

	assert.Equal(t, []int64{17, 23}, f.SourceIDs, "SourceIDs")
}

func TestBuildFilter_ConversationIDs(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)
	q := search.Parse(`conversation_id:17 conversation_id:23 lunch`)

	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(t, err, "BuildFilter")

	assert.Equal(t, []int64{17, 23}, f.ConversationIDs)
}

func TestBuildFilter_ExplicitEmptyConversationIDsMatchNothing(t *testing.T) {
	db := newFilterTestDB(t)
	q := &search.Query{ConversationIDs: []int64{}}

	f, err := BuildFilter(t.Context(), db, nil, q)

	require.NoError(t, err, "BuildFilter")
	assert.Equal(t, []int64{noMatchSentinel}, f.ConversationIDs)
}

// TestBuildFilter_LabelsAndAttachments checks the label: and
// has:attachment operators.
func TestBuildFilter_LabelsAndAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`label:Work has:attachment`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")
	require.Len(f.LabelGroups, 1, "LabelGroups should have one group")
	assert.Lenf(f.LabelGroups[0], 1, "want one group with one id (Work); got %v", f.LabelGroups)
	if assert.NotNil(f.HasAttachment, "HasAttachment") {
		assert.True(*f.HasAttachment)
	}
}

// A label merged from a view selects that label exactly, while a typed
// label: operator still matches label names by substring.
func TestBuildFilter_MergedLabelIsExact(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	db := newFilterTestDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO labels (name) VALUES (?)`, "Workshop")
	require.NoError(err)

	merged := query.MergeFilterIntoQuery(&search.Query{}, query.MessageFilter{Label: "work"})
	f, err := BuildFilter(t.Context(), db, nil, merged)
	require.NoError(err, "BuildFilter merged")
	assert.Equal([][]int64{{2}}, f.LabelGroups, "merged label matches Work only")

	f, err = BuildFilter(t.Context(), db, nil, search.Parse("label:Work"))
	require.NoError(err, "BuildFilter typed")
	require.Len(f.LabelGroups, 1)
	assert.ElementsMatch([]int64{2, 4}, f.LabelGroups[0], "typed label matches Work and Workshop")
}

// TestBuildFilter_EmptyQueryYieldsEmptyFilter covers the
// "no operators" path.
func TestBuildFilter_EmptyQueryYieldsEmptyFilter(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`lunch plans`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(t, err, "BuildFilter")
	assert.Truef(t, f.IsEmpty(), "filter not empty: %+v", f)
}

// Unknown labels must still constrain the search to no results.
func TestBuildFilter_NonexistentLabelReturnsSentinel(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`label:nonexistent-label-xyz`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")
	require.Lenf(f.LabelGroups, 1, "want one group with sentinel; got %v", f.LabelGroups)
	require.Len(f.LabelGroups[0], 1)
	assert.Negative(t, f.LabelGroups[0][0], "want negative sentinel id")
}

func TestBuildFilter_RepeatedSenderTokens(t *testing.T) {
	f, err := BuildFilter(t.Context(), newFilterTestDB(t), nil, search.Parse("from:alice from:bob"))
	require.NoError(t, err)
	assert.Equal(t, []string{"alice", "bob"}, f.SenderTerms)
	assert.False(t, f.IsEmpty())
}

// TestBuildFilter_RepeatedRecipientTokens_PerTokenGroups asserts that
// repeated to:/cc:/bcc: operators each become their own group. The
// backend AND-combines groups (OR within), so `to:alice to:bob`
// requires the message to have a `to` recipient matching alice AND a
// `to` recipient matching bob — preserving the SQLite path's per-token
// AND semantics for multi-valued recipient fields.
func TestBuildFilter_RepeatedRecipientTokens_PerTokenGroups(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`to:alice to:bob`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")
	require.Lenf(f.ToGroups, 2, "want 2 groups (one per to: token); got %v", f.ToGroups)
	for i, g := range f.ToGroups {
		assert.Lenf(g, 1, "ToGroups[%d]=%v, want exactly 1 id (alice/bob each match one participant)", i, g)
		if len(g) == 1 {
			assert.GreaterOrEqualf(g[0], int64(0), "ToGroups[%d]=%v should not contain negative sentinel", i, g)
		}
	}
}

// TestBuildFilter_RepeatedRecipientTokens_OneEmptySentinelsThatGroup
// confirms that when one of several recipient tokens resolves to zero
// participants, only that group gets the sentinel — the other groups
// keep their real IDs. The backend's AND-of-groups means the sentinel
// group still poisons the entire field (its EXISTS clause cannot
// match), so the message set narrows to zero — same effect as the FTS
// path, but without conflating the two tokens at resolution time.
func TestBuildFilter_RepeatedRecipientTokens_OneEmptySentinelsThatGroup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	db := newFilterTestDB(t)

	q := search.Parse(`to:alice to:nobody@nowhere.invalid`)
	f, err := BuildFilter(ctx, db, nil, q)
	require.NoError(err, "BuildFilter")
	require.Lenf(f.ToGroups, 2, "want 2 groups; got %v", f.ToGroups)
	require.Len(f.ToGroups[0], 1)
	assert.GreaterOrEqualf(f.ToGroups[0][0], int64(0), "alice resolved")
	require.Len(f.ToGroups[1], 1)
	assert.Negativef(f.ToGroups[1][0], "want sentinel (nobody resolves empty)")
}

// TestBuildFilter_RepeatedLabelTokens_PerTokenGroups is the label-side
// counterpart of TestBuildFilter_RepeatedRecipientTokens_PerTokenGroups.
func TestBuildFilter_RepeatedLabelTokens_PerTokenGroups(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)

	t.Run("two real labels become two groups", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		q := search.Parse(`label:Work label:Archive`)
		f, err := BuildFilter(ctx, db, nil, q)
		require.NoError(err, "BuildFilter")
		require.Lenf(f.LabelGroups, 2, "want 2 groups; got %v", f.LabelGroups)
		for i, g := range f.LabelGroups {
			assert.Lenf(g, 1, "LabelGroups[%d]=%v, want one positive id", i, g)
			if len(g) == 1 {
				assert.GreaterOrEqualf(g[0], int64(0), "LabelGroups[%d]=%v, want positive id", i, g)
			}
		}
	})

	t.Run("one missing token sentinels only that group", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		q := search.Parse(`label:Work label:nonexistent-xyz`)
		f, err := BuildFilter(ctx, db, nil, q)
		require.NoError(err, "BuildFilter")
		require.Lenf(f.LabelGroups, 2, "want 2 groups; got %v", f.LabelGroups)
		require.Len(f.LabelGroups[0], 1)
		assert.GreaterOrEqualf(f.LabelGroups[0][0], int64(0), "Work resolved")
		require.Len(f.LabelGroups[1], 1)
		assert.Negativef(f.LabelGroups[1][0], "want sentinel")
	})
}

// TestBuildFilter_LabelsMatchCaseInsensitiveSubstring verifies the
// label resolution matches the SQLite path's semantics: a substring
// of the configured label name, case-folded. Previously
// resolveLabelIDs did exact-name IN (...) matching, which failed on
// the common `label:work` / stored-label `Work` mismatch and on
// partial names.
func TestBuildFilter_LabelsMatchCaseInsensitiveSubstring(t *testing.T) {
	ctx := t.Context()
	db := newFilterTestDB(t)

	cases := []struct {
		name       string
		query      string
		wantGroups int
		wantInOnly int // expected length of the single group
	}{
		{"lowercased exact", `label:work`, 1, 1}, // "Work"
		{"partial prefix", `label:arch`, 1, 1},   // "Archive"
		{"partial uppercase", `label:INB`, 1, 1}, // "INBOX"
		{"no match", `label:nowhere`, 1, 1},      // sentinel (no real matches)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := search.Parse(c.query)
			f, err := BuildFilter(ctx, db, nil, q)
			require.NoError(t, err, "BuildFilter")
			require.Lenf(t, f.LabelGroups, c.wantGroups,
				"query %q: LabelGroups %v", c.query, f.LabelGroups)
			assert.Lenf(t, f.LabelGroups[0], c.wantInOnly,
				"query %q: LabelGroups[0] %v", c.query, f.LabelGroups[0])
		})
	}
}

func TestBuildFilterUnicodeLabels(t *testing.T) {
	db := newFilterTestDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO labels (name) VALUES ('Été')`)
	require.NoError(t, err)
	f, err := BuildFilter(t.Context(), db, nil, search.Parse("label:et -label:ete"))
	require.NoError(t, err)
	assert.Equal(t, [][]int64{{4}}, f.LabelGroups)
	assert.Equal(t, [][]int64{{4}}, f.Exclude.LabelGroups)
}

func TestBuildFilterCarriesAccountScopes(t *testing.T) {
	assert := assert.New(t)
	f, err := BuildFilter(t.Context(), nil, nil, search.Parse("lunch account:a@example.org received:b@example.org"))
	require.NoError(t, err)
	assert.Equal([]search.AccountScope{
		{Addresses: []string{"a@example.org"}},
		{Addresses: []string{"b@example.org"}, Inbound: true},
	}, f.AccountScopes)

	require.NoError(t, ApplyMessageFilter(t.Context(), nil, nil, &f,
		query.MessageFilter{AccountScopes: []search.AccountScope{{Unattributed: true}}}))
	assert.Len(f.AccountScopes, 3, "structured scopes intersect with the query's")
	assert.True(f.AccountScopes[2].Unattributed)
}

func TestBuildFilterSourceScope(t *testing.T) {
	db := newFilterTestDB(t)
	engine := NewEngine(nil, db, nil, Config{})
	id := int64(2)
	for _, tc := range []struct {
		scope, want []int64
		filter      query.MessageFilter
	}{
		{nil, []int64{noMatchSentinel}, query.MessageFilter{}},
		{[]int64{1}, []int64{noMatchSentinel}, query.MessageFilter{SourceID: &id}},
		{[]int64{1}, []int64{1}, query.MessageFilter{}},
	} {
		got, err := engine.BuildFilter(sourcescope.WithSourceIDs(t.Context(), tc.scope), nil, tc.filter)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got.SourceIDs)
	}
}

func TestBuildFilterExclusions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	db := newFilterTestDB(t)

	q := search.Parse(`budget -sam -"weekly digest" -from:alice@example.com -to:bob@example.com -to:nobody@missing.org -label:Work -label:Nonexistent -has:attachment -subject:draft -filename:tmp.pdf -list:alerts.example.org -account:work@example.org -received:mask@example.org -message_type:sms -conversation_id:7 -after:2024-01-01 -before:2024-06-01 -larger:5M -smaller:100K`)
	require.NoError(q.Err())

	f, err := BuildFilter(t.Context(), db, nil, q)
	require.NoError(err)
	assert.False(f.IsEmpty())
	assert.Equal([]string{"sam", "weekly digest"}, f.Exclude.TextTerms)
	assert.Equal([]string{"alice@example.com"}, f.Exclude.SenderTerms)
	// Existing excluded recipient resolves to bob (id=2); missing excluded recipient is omitted (not noMatchSentinel).
	assert.Equal([][]int64{{2}}, f.Exclude.ToGroups)
	// Existing excluded label resolves to Work (id=2); missing excluded label is omitted.
	assert.Equal([][]int64{{2}}, f.Exclude.LabelGroups)
	assert.Equal([]string{"draft"}, f.Exclude.SubjectSubstrings)
	assert.Equal([]string{"tmp.pdf"}, f.Exclude.FilenameSubstrings)
	assert.Equal([]string{"alerts.example.org"}, f.Exclude.ListIDSubstrings)
	assert.Equal([]string{"work@example.org"}, f.Exclude.AccountAddrs)
	assert.Equal([]string{"mask@example.org"}, f.Exclude.ReceivedAddrs)
	assert.Equal([]string{"sms"}, f.Exclude.MessageTypes)
	assert.Equal([]int64{7}, f.Exclude.ConversationIDs)
	require.NotNil(f.Exclude.HasAttachment)
	assert.True(*f.Exclude.HasAttachment)
	require.NotNil(f.Exclude.After)
	require.NotNil(f.Exclude.Before)
	require.NotNil(f.Exclude.LargerThan)
	require.NotNil(f.Exclude.SmallerThan)
}
