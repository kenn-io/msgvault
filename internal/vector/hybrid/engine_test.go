//go:build sqlite_vec

package hybrid

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

// engineFixture wires a real sqlitevec backend to an in-memory corpus.
type engineFixture struct {
	Engine      *Engine
	Backend     *sqlitevec.Backend
	MainDB      *sql.DB
	GenID       vector.GenerationID
	Fingerprint string
}

// fakeEmbedder returns a deterministic vector pointing along axis 0.
type fakeEmbedder struct {
	dim        int
	queryCalls []string
}

type metadataSearchBackend struct {
	vector.Backend

	hits []vector.Hit
	meta vector.SearchMetadata
}

func (b metadataSearchBackend) SearchWithMetadata(
	_ context.Context,
	_ vector.GenerationID,
	_ []float32,
	_ int,
	_ vector.Filter,
) ([]vector.Hit, vector.SearchMetadata, error) {
	return b.hits, b.meta, nil
}

func (f *fakeEmbedder) EmbedQuery(_ context.Context, text string) ([]float32, error) {
	f.queryCalls = append(f.queryCalls, text)
	v := make([]float32, f.dim)
	v[0] = 1.0
	return v, nil
}

func newEngineFixture(t *testing.T) *engineFixture {
	t.Helper()
	ctx := t.Context()

	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	mainDB, err := sql.Open("sqlite3", mainPath)
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = mainDB.Close() })

	// sent_at is DATETIME (text) to match the production schema.
	schema := `
CREATE TABLE messages (
    id INTEGER PRIMARY KEY,
    subject TEXT,
    message_type TEXT NOT NULL DEFAULT 'email',
    source_id INTEGER,
    sender_id INTEGER,
    has_attachments INTEGER DEFAULT 0,
    size_estimate INTEGER,
    sent_at DATETIME,
    deleted_at DATETIME,
    deleted_from_source_at DATETIME
);
CREATE TABLE message_bodies (
    message_id INTEGER PRIMARY KEY,
    body_text TEXT
);
CREATE VIRTUAL TABLE messages_fts USING fts5(subject, body, content='', contentless_delete=1);
CREATE TABLE message_labels (
    message_id INTEGER NOT NULL,
    label_id INTEGER NOT NULL,
    PRIMARY KEY (message_id, label_id)
);
CREATE TABLE message_recipients (
    id INTEGER PRIMARY KEY,
    message_id INTEGER NOT NULL,
    recipient_type TEXT NOT NULL,
    participant_id INTEGER NOT NULL
);`
	_, err = mainDB.ExecContext(t.Context(), schema)
	require.NoError(t, err, "schema")
	rows := []struct {
		id      int64
		subject string
		body    string
	}{
		{1, "meeting tomorrow", "Quarterly review at 10am. The annual plan. Zebra parcel 91234."},
		{2, "lunch plans", "Tacos near Ferry Building. The plan is annual. Budget."},
		{3, "travel itinerary", "Flight confirmation attached."},
	}
	for _, r := range rows {
		_, err := mainDB.ExecContext(
			t.Context(),
			`INSERT INTO messages (id, subject) VALUES (?, ?)`, r.id, r.subject)
		require.NoError(t, err, "insert msg")
		_, err = mainDB.ExecContext(
			t.Context(),
			`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`, r.id, r.body)
		require.NoError(t, err, "insert body")
		_, err = mainDB.ExecContext(
			t.Context(),
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`, r.id, r.subject, r.body)
		require.NoError(t, err, "insert fts")
	}

	vecPath := filepath.Join(dir, "vectors.db")
	b, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path:      vecPath,
		MainPath:  mainPath,
		Dimension: 4,
		MainDB:    mainDB,
	})
	require.NoError(t, err, "sqlitevec.Open")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "fake-model", 4, "")
	require.NoError(t, err, "CreateGeneration")
	chunks := []vector.Chunk{
		{MessageID: 1, Vector: unitVec(0), SourceCharLen: 50},
		{MessageID: 2, Vector: unitVec(1), SourceCharLen: 30},
		{MessageID: 3, Vector: unitVec(2), SourceCharLen: 40},
	}
	require.NoError(t, b.Upsert(ctx, gid, chunks), "Upsert")
	require.NoError(t, b.ActivateGeneration(ctx, gid, true), "Activate")

	fp := "fake-model:4"
	eng := NewEngine(b, mainDB, &fakeEmbedder{dim: 4}, Config{
		ExpectedFingerprint: fp,
		RRFK:                60,
		KPerSignal:          10,
		SubjectBoost:        1.0,
	})
	return &engineFixture{
		Engine:      eng,
		Backend:     b,
		MainDB:      mainDB,
		GenID:       gid,
		Fingerprint: fp,
	}
}

func unitVec(axis int) []float32 {
	const dim = 4
	v := make([]float32, dim)
	v[axis] = 1.0
	return v
}

func TestEngine_Hybrid_HappyPath(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := newEngineFixture(t)

	results, meta, err := f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeHybrid,
		FreeText: "meeting", Terms: search.Parse("meeting").TextTerms,
		Limit: 5,
	})
	require.NoError(err, "Search")
	require.NotEmpty(results, "empty results")
	assert.Equal(int64(1), results[0].MessageID, "top")
	assert.Equal(f.GenID, meta.Generation.ID, "meta.Generation.ID")
	assert.Equal(len(results), meta.ReturnedCount)
	assert.Equal("exact", meta.Accelerator)
}

func TestEngine_SearchUsesEmbedQuery(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	client := &fakeEmbedder{dim: 4}
	f.Engine.client = client

	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode: ModeVector, FreeText: "find this", Terms: search.Parse("find this").TextTerms, Limit: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"find this"}, client.queryCalls)

	_, err = f.Engine.EmbedQuery(ctx, "score this")
	require.NoError(t, err)
	assert.Equal(t, []string{"find this", "score this"}, client.queryCalls)
}

func TestEngine_VectorPoolSaturationComesFromBackendMetadata(t *testing.T) {
	f := newEngineFixture(t)
	f.Engine.backend = metadataSearchBackend{
		Backend: f.Backend,
		hits:    []vector.Hit{{MessageID: 1, Score: 0.9, Rank: 1}},
		meta:    vector.SearchMetadata{PoolSaturated: true, Accelerator: "vec1_ivf_opq"},
	}

	results, meta, err := f.Engine.Search(t.Context(), SearchRequest{
		Mode: ModeVector, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, meta.PoolSaturated,
		"an underfilled result can still be saturated when the backend hit its bounded work ceiling")
	assert.Equal(t, "vec1_ivf_opq", meta.Accelerator)
}

func TestEngine_ScopedIndexRequiresMatchingMessageTypeFilter(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	f.Engine.cfg.BuildScope = vector.NewBuildScope([]string{"sms", "mms"}, nil)

	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeVector,
		FreeText: "lunch", Terms: search.Parse("lunch").TextTerms,
		Limit: 5,
	})
	require.ErrorIs(t, err, vector.ErrIndexScopeMismatch)

	_, _, err = f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeVector,
		FreeText: "lunch", Terms: search.Parse("lunch").TextTerms,
		Limit:  5,
		Filter: vector.Filter{MessageTypes: []string{"email"}},
	})
	require.ErrorIs(t, err, vector.ErrIndexScopeMismatch)

	_, _, err = f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeVector,
		FreeText: "lunch", Terms: search.Parse("lunch").TextTerms,
		Limit:  5,
		Filter: vector.Filter{MessageTypes: []string{"sms"}},
	})
	require.NoError(t, err)
}

func TestFTSTermsSubjectBoost(t *testing.T) {
	terms, boost := ftsTerms(strings.Fields("there what was when will we have x é zebra"))
	assert.Equal(t, []string{"x", "é", "zebra"}, terms)
	assert.Equal(t, []string{"zebra"}, boost)
}

func TestFTSTerms(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"plain terms", "budget review", []string{"budget", "review"}},
		{"trailing question mark", "budget?", []string{"budget?"}},
		{"comma and question (issue #366)", "what's the budget, roughly?", []string{"what's", "budget,", "roughly?"}},
		{"punctuation-only dropped", "??? ,,, !!!", nil},
		{"empty", "", nil},
		{"mixed tokenless dropped", "--- budget ???", []string{"budget"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			terms, _ := ftsTerms(search.Parse(tc.in).TextTerms)
			assert.Equal(t, tc.want, terms)
		})
	}
}

// TestEngine_Hybrid_PunctuationQuery is the regression test for #366: a
// --mode hybrid query containing FTS5 metacharacters (",", "?", "(",
// ")", ":") used to reach `messages_fts MATCH` unescaped and crash the
// fused query with "fts5: syntax error near ...". The engine now
// filters parsed terms before the backend renders a MATCH expression,
// so these queries succeed — and a metacharacter-laden query still
// matches on its real terms via the BM25 branch.
func TestEngine_Hybrid_PunctuationQuery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := newEngineFixture(t)

	for _, q := range []string{
		"what's the budget, roughly?",
		"meeting, tomorrow?",
		"review (Q3): costs, etc.",
	} {
		_, _, err := f.Engine.Search(ctx, SearchRequest{
			Mode:     ModeHybrid,
			FreeText: q, Terms: search.Parse(q).TextTerms,
			Limit: 5,
		})
		require.NoErrorf(err, "hybrid search must not raise an FTS5 syntax error for %q", q)
	}

	// Punctuation is neutralized, not dropped: "meeting, tomorrow?"
	// must still surface the "meeting tomorrow" message (id 1) through
	// the BM25 branch.
	results, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeHybrid,
		FreeText: "meeting, tomorrow?", Terms: search.Parse("meeting, tomorrow?").TextTerms,
		Limit: 5,
	})
	require.NoError(err, "Search")
	require.NotEmpty(results, "expected hits for 'meeting, tomorrow?'")
	assert.False(math.IsNaN(results[0].BM25Score))
	assert.Equal(int64(1), results[0].MessageID, "top hit")
}

func TestEngine_Vector_HappyPath(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := newEngineFixture(t)

	results, meta, err := f.Engine.Search(ctx, SearchRequest{
		Mode:     ModeVector,
		FreeText: "anything", Terms: search.Parse("anything").TextTerms,
		Limit: 5,
	})
	require.NoError(err, "Search")
	require.NotEmpty(results, "empty results")
	assert.Equal(int64(1), results[0].MessageID, "top")
	// Vector-mode hits carry VectorScore and BM25Score=NaN — the
	// FusedHit contract treats NaN as "absent from this signal" so
	// generic rendering code can skip the BM25 column rather than
	// showing a spurious zero.
	for _, r := range results {
		assert.Truef(math.IsNaN(r.BM25Score), "msg %d: BM25Score=%v, want NaN for vector-only hits", r.MessageID, r.BM25Score)
		assert.Falsef(math.IsNaN(r.VectorScore), "msg %d: VectorScore=%v, want non-NaN", r.MessageID, r.VectorScore)
	}
	_ = meta
}

func TestEngine_StaleIndexRejected(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)

	badEng := NewEngine(f.Backend, f.MainDB, &fakeEmbedder{dim: 4}, Config{
		ExpectedFingerprint: "other-model:4",
		RRFK:                60,
		KPerSignal:          10,
		SubjectBoost:        1.0,
	})
	_, _, err := badEng.Search(ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 5,
	})
	assert.ErrorIs(t, err, vector.ErrIndexStale)
}

func TestEngine_FTSMode_Rejected(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode: ModeFTS, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 5,
	})
	assert.Error(t, err, "expected error for mode=fts")
}

func TestEngine_EmptyFreeText_Rejected(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "", Terms: search.Parse("").TextTerms, Limit: 5,
	})
	assert.Error(t, err, "expected error for empty FreeText")
}

func TestEngine_UnknownMode_Rejected(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode: "bogus", FreeText: "x", Terms: search.Parse("x").TextTerms, Limit: 5,
	})
	assert.Error(t, err, "expected error for unknown mode")
}

// TestEngine_PoolSaturated_WhenLimitBelowK verifies the fix for a
// bug where PoolSaturated was derived from len(hits) >= KPerSignal.
// When Limit < KPerSignal, the returned hit count could never hit
// that threshold, so the engine incorrectly reported an unsaturated
// pool even when the BM25 branch had more than K candidates.
func TestEngine_PoolSaturated_WhenLimitBelowK(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	f := newEngineFixture(t)

	// Seed a batch of FTS-matching messages well above KPerSignal=2.
	for i := int64(100); i < 110; i++ {
		_, err := f.MainDB.ExecContext(ctx,
			`INSERT INTO messages (id, subject) VALUES (?, ?)`, i, "meeting")
		require.NoErrorf(err, "insert msg %d", i)
		_, err = f.MainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			i, "meeting", "meeting meeting")
		require.NoErrorf(err, "insert fts %d", i)
		require.NoErrorf(f.Backend.Upsert(ctx, f.GenID, []vector.Chunk{{MessageID: i, Vector: unitVec(0), SourceCharLen: 10}}),
			"upsert msg %d", i)
	}

	tightEng := NewEngine(f.Backend, f.MainDB, &fakeEmbedder{dim: 4}, Config{
		ExpectedFingerprint: f.Fingerprint,
		RRFK:                60,
		KPerSignal:          2, // cap is 2, corpus has many matches
		SubjectBoost:        1.0,
	})

	results, meta, err := tightEng.Search(ctx, SearchRequest{
		Mode:     ModeHybrid,
		FreeText: "meeting", Terms: search.Parse("meeting").TextTerms,
		Limit: 1, // intentionally below KPerSignal
	})
	require.NoError(err, "Search")
	require.Len(results, 1, "Limit=1")
	assert.False(t, math.IsNaN(results[0].BM25Score))
	assert.True(t, meta.PoolSaturated, "PoolSaturated should be true despite Limit(1) < KPerSignal(2)")
}

// TestEngine_NoGenerations_ReturnsNotEnabled verifies the Search
// error path after the active generation is retired and no building
// one exists: callers expect ErrNotEnabled via ResolveActive, so the
// API layer can 503 with "vector_not_enabled" instead of a generic
// ErrNoActiveGeneration.
func TestEngine_NoGenerations_ReturnsNotEnabled(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	require.NoError(t, f.Backend.RetireGeneration(ctx, f.GenID, true), "Retire")
	_, _, err := f.Engine.Search(ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 5,
	})
	assert.ErrorIs(t, err, vector.ErrNotEnabled)
}

// TestEngine_EmbedTimeout_WrappedAsErrEmbeddingTimeout covers the
// HTTP timeout path: when the embed call returns
// context.DeadlineExceeded (request handler timeout fired before
// the embedder responded), Search must wrap the error with
// vector.ErrEmbeddingTimeout so the API/MCP error mappers can
// surface a 503 embedding_timeout instead of a generic 500.
func TestEngine_EmbedTimeout_WrappedAsErrEmbeddingTimeout(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	timingOutEng := NewEngine(f.Backend, f.MainDB, &timeoutEmbedder{}, Config{
		ExpectedFingerprint: f.Fingerprint,
		RRFK:                60,
		KPerSignal:          10,
	})

	_, _, err := timingOutEng.Search(ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 5,
	})
	require.ErrorIs(t, err, vector.ErrEmbeddingTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// timeoutEmbedder always reports the request context's deadline-exceeded
// — simulating an embedder that didn't respond before the HTTP handler
// timeout fired.
type timeoutEmbedder struct{}

func (timeoutEmbedder) EmbedQuery(_ context.Context, _ string) ([]float32, error) {
	return nil, context.DeadlineExceeded
}

// TestEngine_BuildingOnly_ReturnsBuilding covers the "no active yet,
// first build running" case. ResolveActiveForFingerprint must
// differentiate this from ErrNotEnabled so clients can distinguish
// "configure vector search" from "wait for build".
func TestEngine_BuildingOnly_ReturnsBuilding(t *testing.T) {
	ctx := t.Context()
	f := newEngineFixture(t)
	require.NoError(t, f.Backend.RetireGeneration(ctx, f.GenID, true), "Retire")
	// A new building generation must be present; CreateGeneration
	// writes one directly.
	_, err := f.Backend.CreateGeneration(ctx, "fake-model", 4, "")
	require.NoError(t, err, "CreateGeneration")
	_, _, err = f.Engine.Search(ctx, SearchRequest{
		Mode: ModeHybrid, FreeText: "meeting", Terms: search.Parse("meeting").TextTerms, Limit: 5,
	})
	assert.ErrorIs(t, err, vector.ErrIndexBuilding)
}

func TestEngineHybridQuotedPhrase(t *testing.T) {
	f := newEngineFixture(t)
	q := search.Parse(`"annual plan"`)
	hits, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: "annual plan", Terms: q.TextTerms, Limit: 5})
	require.NoError(t, err)
	require.Len(t, hits, 3)
	for _, hit := range hits {
		assert.Equal(t, hit.MessageID == 1, !math.IsNaN(hit.BM25Score))
	}
}

func TestEngineHybridSentences(t *testing.T) {
	f := newEngineFixture(t)
	for _, text := range []string{"is there a zebra?", "when does parcel 91234 arrive?"} {
		q := search.Parse(text)
		hits, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: strings.Join(q.TextTerms, " "), Terms: q.TextTerms, Limit: 5})
		require.NoError(t, err)
		require.NotEmpty(t, hits)
		assert.Equal(t, int64(1), hits[0].MessageID)
		for _, hit := range hits {
			assert.Equal(t, hit.MessageID == 1, !math.IsNaN(hit.BM25Score), text)
		}
	}
	terms, boost := ftsTerms([]string{"is", "a"})
	assert.Equal(t, []string{"is", "a"}, terms)
	assert.Empty(t, boost)
}

func TestLexicalQueryLongPaste(t *testing.T) {
	f := storetest.New(t)
	var words []string
	for i := range 1000 {
		words = append(words, fmt.Sprintf("word%d", i))
	}
	q := LexicalQuery(*search.Parse(strings.Join(words, " ")))
	_, _, err := f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
	require.NoError(t, err)
}

func TestEngineHybridMixedTerms(t *testing.T) {
	f := newEngineFixture(t)
	for _, text := range []string{"annual\tplan budget", `"annual plan" budget`} {
		q := search.Parse(text)
		hits, _, err := f.Engine.Search(t.Context(), SearchRequest{Mode: ModeHybrid, FreeText: text, Terms: q.TextTerms, Limit: 5})
		require.NoError(t, err)
		var ids []int64
		for _, hit := range hits {
			if !math.IsNaN(hit.BM25Score) {
				ids = append(ids, hit.MessageID)
			}
		}
		assert.ElementsMatch(t, []int64{1, 2}, ids, text)
	}
}
