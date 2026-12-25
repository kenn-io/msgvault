//go:build pgvector

package pgvector

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestVectorFilterMessageIDsBeforeRanking(t *testing.T) {
	f := seedThree(t)
	pure, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10,
		vector.Filter{MessageIDs: []int64{2}})
	require.NoError(t, err)
	require.Len(t, pure, 1)
	assert.Equal(t, int64(2), pure[0].MessageID)

	fused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms: []string{"quantum"}, QueryVec: unitVec(4, 0), Generation: f.gen,
		KPerSignal: 10, Limit: 10, RRFK: 60, Filter: vector.Filter{MessageIDs: []int64{2}},
	})
	require.NoError(t, err)
	require.Len(t, fused, 1)
	assert.Equal(t, int64(2), fused[0].MessageID)

	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	clauses := buildPGFilterClauses(t.Context(), vector.Filter{MessageIDs: []int64{7, 11}}, bind, nil)
	require.Len(t, clauses, 1)
	assert.Equal(t, "m.id = ANY($1::bigint[])", clauses[0])
	assert.Equal(t, []any{`{7,11}`}, args)

	tooMany := make([]int64, vector.MaxFilterMessageIDs+1)
	_, err = f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, vector.Filter{MessageIDs: tooMany})
	require.ErrorIs(t, err, vector.ErrFilterTooLarge)
	_, _, err = f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms: []string{"quantum"}, Generation: f.gen, KPerSignal: 10, Limit: 10,
		Filter: vector.Filter{MessageIDs: tooMany},
	})
	require.ErrorIs(t, err, vector.ErrFilterTooLarge)
}

// TestVectorFilterListIDsBeforeRanking catches semantic and fused candidate
// queries admitting messages whose List-Id does not satisfy every literal term.
func TestVectorFilterListIDsBeforeRanking(t *testing.T) {
	f := seedThree(t)
	_, err := f.db.ExecContext(f.ctx, `UPDATE messages SET list_id = CASE id
		WHEN 1 THEN '<Announce.Shared.example.org>'
		WHEN 2 THEN '<ÉCOLE.example.org>'
		WHEN 3 THEN '<Ops%_Team\Archive.example.org>'
	END WHERE id IN (1, 2, 3)`)
	require.NoError(t, err, "seed list ids")

	filter := vector.Filter{ListIDSubstrings: []string{"ANNOUNCE", "shared"}}
	pure, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, filter)
	require.NoError(t, err)
	require.Len(t, pure, 1)
	assert.Equal(t, int64(1), pure[0].MessageID)

	fused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: filter,
	})
	require.NoError(t, err)
	require.Len(t, fused, 1)
	assert.Equal(t, int64(1), fused[0].MessageID)

	exactFilter := vector.Filter{ListID: "<école.example.org>"}
	exact, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, exactFilter)
	require.NoError(t, err)
	require.Len(t, exact, 1)
	assert.Equal(t, int64(2), exact[0].MessageID)

	exactFused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: exactFilter,
	})
	require.NoError(t, err)
	require.Len(t, exactFused, 1)
	assert.Equal(t, int64(2), exactFused[0].MessageID)

	exactGroups := vector.Filter{ListIDExactGroups: [][]string{
		{"<Announce.Shared.example.org>", "<ÉCOLE.example.org>"},
		{"<ANNOUNCE.SHARED.EXAMPLE.ORG>", "<missing.example.org>"},
	}}
	groupHits, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, exactGroups)
	require.NoError(t, err)
	require.Len(t, groupHits, 1)
	assert.Equal(t, int64(1), groupHits[0].MessageID)

	groupFused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: exactGroups,
	})
	require.NoError(t, err)
	require.Len(t, groupFused, 1)
	assert.Equal(t, int64(1), groupFused[0].MessageID)

	literal, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10,
		vector.Filter{ListIDSubstrings: []string{"ops%_team"}})
	require.NoError(t, err)
	require.Len(t, literal, 1)
	assert.Equal(t, int64(3), literal[0].MessageID)

	backslash, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10,
		vector.Filter{ListIDSubstrings: []string{"ops%_team\\archive"}})
	require.NoError(t, err)
	require.Len(t, backslash, 1)
	assert.Equal(t, int64(3), backslash[0].MessageID)
	backslashFused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60,
		Filter: vector.Filter{ListIDSubstrings: []string{"ops%_team\\archive"}},
	})
	require.NoError(t, err)
	require.Len(t, backslashFused, 1)
	assert.Equal(t, int64(3), backslashFused[0].MessageID)

	unicodeFilter := vector.Filter{ListIDSubstrings: []string{"école"}}
	unicode, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, unicodeFilter)
	require.NoError(t, err)
	require.Len(t, unicode, 1)
	assert.Equal(t, int64(2), unicode[0].MessageID)

	unicodeFused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: unicodeFilter,
	})
	require.NoError(t, err)
	require.Len(t, unicodeFused, 1)
	assert.Equal(t, int64(2), unicodeFused[0].MessageID)
}

func TestBuildPGFilterClausesExactListID(t *testing.T) {
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	clauses := buildPGFilterClauses(t.Context(), vector.Filter{ListID: "<Dev@Example.Test>"}, bind, nil)

	require.Equal(t, []string{"LOWER(m.list_id) = LOWER($1)"}, clauses)
	assert.Equal(t, []any{"<Dev@Example.Test>"}, args)
}

func TestBuildPGFilterClausesMessageTypes(t *testing.T) {
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	clauses := buildPGFilterClauses(t.Context(), vector.Filter{MessageTypes: []string{"sms", "mms"}}, bind, nil)

	require.Len(t, clauses, 1)
	assert.Equal(t, "(m.message_type = ANY($1::text[]))", clauses[0])
	assert.Equal(t, []any{`{"sms","mms"}`}, args)
}

func TestBuildPGFilterClausesConversationIDs(t *testing.T) {
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	clauses := buildPGFilterClauses(t.Context(), vector.Filter{ConversationIDs: []int64{7, 11}}, bind, nil)

	require.Len(t, clauses, 1)
	assert.Equal(t, "m.conversation_id = ANY($1::bigint[])", clauses[0])
	assert.Equal(t, []any{`{7,11}`}, args)
}

func TestBuildPGFilterClausesLegacyEmail(t *testing.T) {
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	clauses := buildPGFilterClauses(t.Context(), vector.Filter{MessageTypes: []string{"email"}}, bind, nil)

	require.Len(t, clauses, 1)
	assert.Contains(t, clauses[0], "m.message_type IS NULL")
	assert.Contains(t, clauses[0], "m.message_type = ''")
	assert.Equal(t, []any{"email"}, args)
}

func TestBackendSearchStructuredFilters(t *testing.T) {
	b, ctx, db := newBackendForTest(t)
	gen := seedAndEmbed(t, b, db, map[int64][]float32{
		1: unitVec(4, 0),
		2: unitVec(4, 1),
		3: unitVec(4, 2),
	})

	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	_, err := db.ExecContext(ctx, `
		UPDATE messages
		   SET source_id = CASE id WHEN 1 THEN 10 WHEN 2 THEN 20 ELSE 30 END,
		       message_type = CASE id WHEN 1 THEN 'email' WHEN 2 THEN 'sms' ELSE 'mms' END,
		       has_attachments = (id = 2),
		       size_estimate = CASE id WHEN 1 THEN 100 WHEN 2 THEN 200 ELSE 300 END,
		       sent_at = CASE id
		           WHEN 1 THEN $1::timestamptz
		           WHEN 2 THEN $2::timestamptz
		           ELSE $3::timestamptz
		       END
		 WHERE id IN (1, 2, 3)`,
		base, base.Add(time.Hour), base.Add(2*time.Hour))
	require.NoError(t, err, "seed message filter columns")

	_, err = db.ExecContext(ctx, `
		INSERT INTO message_recipients (message_id, recipient_type, participant_id) VALUES
			(2, 'from', 100),
			(2, 'to', 200),
			(3, 'cc', 300),
			(2, 'bcc', 400)`)
	require.NoError(t, err, "seed recipient rows")

	_, err = db.ExecContext(ctx,
		`INSERT INTO message_labels (message_id, label_id) VALUES (2, 42), (3, 43)`)
	require.NoError(t, err, "seed label rows")

	yes := true
	after := base.Add(30 * time.Minute)
	before := base.Add(90 * time.Minute)
	largerThan := int64(150)
	smallerThan := int64(250)

	tests := []struct {
		name   string
		filter vector.Filter
		want   []int64
	}{
		{
			name:   "message type",
			filter: vector.Filter{MessageTypes: []string{"sms"}},
			want:   []int64{2},
		},
		{
			name:   "sender group",
			filter: vector.Filter{SenderGroups: [][]int64{{100}}},
			want:   []int64{2},
		},
		{
			name:   "to group",
			filter: vector.Filter{ToGroups: [][]int64{{200}}},
			want:   []int64{2},
		},
		{
			name:   "recipient any group",
			filter: vector.Filter{RecipientAnyGroups: [][]int64{{300}}},
			want:   []int64{3},
		},
		{
			name:   "exact sender group",
			filter: vector.Filter{SenderExactGroups: [][]int64{{100}}},
			want:   []int64{2},
		},
		{
			name:   "cc group",
			filter: vector.Filter{CcGroups: [][]int64{{300}}},
			want:   []int64{3},
		},
		{
			name:   "bcc group",
			filter: vector.Filter{BccGroups: [][]int64{{400}}},
			want:   []int64{2},
		},
		{
			name:   "label group",
			filter: vector.Filter{LabelGroups: [][]int64{{42}}},
			want:   []int64{2},
		},
		{
			name:   "has attachment",
			filter: vector.Filter{HasAttachment: &yes},
			want:   []int64{2},
		},
		{
			name:   "message type",
			filter: vector.Filter{MessageTypes: []string{"sms"}},
			want:   []int64{2},
		},
		{
			name:   "date range",
			filter: vector.Filter{After: &after, Before: &before},
			want:   []int64{2},
		},
		{
			name:   "size range",
			filter: vector.Filter{LargerThan: &largerThan, SmallerThan: &smallerThan},
			want:   []int64{2},
		},
		{
			name:   "message type",
			filter: vector.Filter{MessageTypes: []string{"sms"}},
			want:   []int64{2},
		},
		{
			name:   "no match sentinel",
			filter: vector.Filter{SenderGroups: [][]int64{{-1}}},
			want:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits, err := b.Search(ctx, gen, unitVec(4, 0), 10, tc.filter)
			require.NoError(t, err, "Search")
			got := hitMessageIDs(hits)
			// Search returns (nil, nil) for an empty result, but the
			// hitMessageIDs helper materializes a non-nil empty slice.
			// Treat nil and empty as equivalent (matching the sqlitevec
			// sentinel precedent, fused_test.go's assert.Empty) instead
			// of asserting strict nil-vs-empty equality.
			if len(tc.want) == 0 {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestBackendSearchMessageTypeFilter(t *testing.T) {
	b, ctx, db := newBackendForTest(t)
	gen := seedAndEmbed(t, b, db, map[int64][]float32{
		1: unitVec(4, 0),
		2: unitVec(4, 1),
		3: unitVec(4, 2),
	})
	_, err := db.ExecContext(ctx, `UPDATE messages SET message_type = CASE id WHEN 1 THEN 'email' ELSE 'sms' END`)
	require.NoError(t, err, "seed message_type")

	hits, err := b.Search(ctx, gen, unitVec(4, 0), 10, vector.Filter{MessageTypes: []string{"sms"}})
	require.NoError(t, err, "Search")
	assert.Equal(t, []int64{2, 3}, hitMessageIDs(hits))
}

func hitMessageIDs(hits []vector.Hit) []int64 {
	out := make([]int64, len(hits))
	for i, h := range hits {
		out[i] = h.MessageID
	}
	return out
}

func TestVectorFilenameFilterBeforeRanking(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := seedThree(t)
	_, err := f.db.ExecContext(f.ctx, `INSERT INTO attachments(message_id,filename) VALUES (2,'Budget%_Plan.PDF'),(2,'界.csv'),(1,'BudgetXXPlan.pdf'),(1,'界.csv')`)
	require.NoError(err)
	filter, err := hybrid.BuildFilter(f.ctx, f.db, (&store.PostgreSQLDialect{}).Rebind, search.Parse(`filename:budget%_ filename:界`))
	require.NoError(err)
	hits, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 1, filter)
	require.NoError(err)
	require.Len(hits, 1)
	assert.Equal(int64(2), hits[0].MessageID)
	fused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 1, RRFK: 60, Filter: filter})
	require.NoError(err)
	require.Len(fused, 1)
	assert.Equal(int64(2), fused[0].MessageID)

	lexical, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{FTSTerms: []string{"quantum"}, Generation: f.gen, KPerSignal: 10, Limit: 1, RRFK: 60, Filter: filter})
	require.NoError(err)
	assert.Empty(lexical, "filename filters apply to the lexical leg before fusion")
}

func TestVectorSenderTermsBeforeRanking(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := seedThree(t)
	_, err := f.db.ExecContext(f.ctx, `CREATE TABLE participants(id BIGINT PRIMARY KEY,email_address TEXT,phone_number TEXT,display_name TEXT);
 ALTER TABLE message_recipients ADD COLUMN display_name TEXT;
 ALTER TABLE message_recipients ADD COLUMN email_address TEXT;
 INSERT INTO participants(id,email_address,phone_number,display_name) VALUES(1000,'alex@example.com',NULL,'Élodie Kim');
 CREATE TABLE persons(id BIGINT PRIMARY KEY,display_name TEXT);
 CREATE TABLE person_participants(participant_id BIGINT PRIMARY KEY,person_id BIGINT);
 INSERT INTO participants(id) VALUES(1001);
 INSERT INTO persons VALUES(1,'Ann Lee');
 INSERT INTO person_participants VALUES(1001,1);
 INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(3,1001,'from');
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name) VALUES(1,1000,'from','Álvaro Header'),(2,1000,'from','Other');`)
	require.NoError(err)
	filter := vector.Filter{SenderTerms: []string{"elodie", "alvaro"}}
	hits, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, filter)
	require.NoError(err)
	ids := make([]int64, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.MessageID)
	}
	assert.ElementsMatch([]int64{1}, ids)
	fused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 10, Limit: 10, RRFK: 60, Filter: filter})
	require.NoError(err)
	ids = ids[:0]
	for _, hit := range fused {
		ids = append(ids, hit.MessageID)
	}
	assert.ElementsMatch([]int64{1}, ids)

	// Saved names match without a policy store.
	saved, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 10, vector.Filter{SenderTerms: []string{"ann"}})
	require.NoError(err)
	require.Len(saved, 1)
	assert.Equal(int64(3), saved[0].MessageID)

	scoped, err := f.b.Search(sourcescope.WithSourceIDs(f.ctx, []int64{1}), f.gen, unitVec(4, 0), 10, vector.Filter{SenderTerms: []string{"ann"}})
	require.NoError(err)
	assert.Empty(scoped)
}

func TestVectorRelayedSenderDomain(t *testing.T) {
	b, ctx, db := newBackendForTest(t)
	gen := seedAndEmbed(t, b, db, map[int64][]float32{1: unitVec(4, 0), 2: unitVec(4, 0)})
	_, err := db.ExecContext(ctx, `CREATE TABLE participants(id BIGINT PRIMARY KEY,email_address TEXT,domain TEXT);
 ALTER TABLE message_recipients ADD COLUMN email_address TEXT;
 INSERT INTO participants VALUES(10,NULL,NULL),(11,'other@github.com','github.com');
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address,is_relayed) VALUES(1,10,'from','notifications@github.com',TRUE),(2,11,'from',NULL,FALSE)`)
	require.NoError(t, err)
	hits, err := b.Search(ctx, gen, unitVec(4, 0), 10, vector.Filter{SenderDomain: "GitHub.com"})
	require.NoError(t, err)
	var ids []int64
	for _, hit := range hits {
		ids = append(ids, hit.MessageID)
	}
	assert.ElementsMatch(t, []int64{1, 2}, ids)
}

func TestExactSenderExcludesRelayedEmail(t *testing.T) {
	b, ctx, db := newBackendForTest(t)
	gen := seedAndEmbed(t, b, db, map[int64][]float32{1: unitVec(4, 0), 2: unitVec(4, 0)})
	_, err := db.ExecContext(ctx, `UPDATE messages SET sender_id = 10, message_type = CASE id WHEN 1 THEN 'whatsapp' ELSE 'email' END;
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,is_relayed) VALUES(2,10,'from',TRUE)`)
	require.NoError(t, err)
	hits, err := b.Search(ctx, gen, unitVec(4, 0), 10, vector.Filter{SenderExactGroups: [][]int64{{10}}})
	require.NoError(t, err)
	if assert.Len(t, hits, 1) {
		assert.Equal(t, int64(1), hits[0].MessageID)
	}
}

func TestConversationScopeBeforeRanking(t *testing.T) {
	f := seedThree(t)
	_, err := f.db.ExecContext(f.ctx, `ALTER TABLE messages ADD COLUMN conversation_id BIGINT`)
	require.NoError(t, err)
	_, err = f.db.ExecContext(f.ctx, `UPDATE messages SET conversation_id=100+id`)
	require.NoError(t, err)
	filter := vector.Filter{ConversationScope: search.ConversationScope{{IsSource: true, ID: 20}, {ID: 103}}}
	hits, err := f.b.Search(f.ctx, f.gen, unitVec(4, 0), 2, filter)
	require.NoError(t, err)
	require.Len(t, hits, 2)
	assert.ElementsMatch(t, []int64{2, 3}, []int64{hits[0].MessageID, hits[1].MessageID})
	fused, _, err := f.b.FusedSearch(f.ctx, vector.FusedRequest{
		FTSTerms: []string{"quantum"}, QueryVec: unitVec(4, 0), Generation: f.gen, KPerSignal: 2, Limit: 2, RRFK: 60, Filter: filter,
	})
	require.NoError(t, err)
	require.Len(t, fused, 2)
	assert.ElementsMatch(t, []int64{2, 3}, []int64{fused[0].MessageID, fused[1].MessageID})
}
