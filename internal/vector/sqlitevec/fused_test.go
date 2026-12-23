//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

func TestFusedSearch_BothSignalsContribute(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
		3: unitVec(768, 2),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		FTSTerms:   []string{"meeting"},
		QueryVec:   unitVec(768, 1),
		Generation: gid,
		KPerSignal: 10,
		Limit:      5,
		RRFK:       60,
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	require.NotEmpty(hits)
	require.Equalf(int64(2), hits[0].MessageID, "expected msg 2 at top, got %+v", hits)
	assert.Falsef(math.IsNaN(hits[0].BM25Score), "top hit BM25Score should not be NaN: %+v", hits[0])
	assert.Falsef(math.IsNaN(hits[0].VectorScore), "top hit VectorScore should not be NaN: %+v", hits[0])
}

func TestFusedSearch_ReadyAcceleratorFusesBothSignals(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	generationID := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
		3: unitVec(768, 2),
	})
	installReadyFlatAccelerator(t, b, generationID, 768)
	require.NoError(t, b.ActivateGeneration(ctx, generationID, true))

	hits, metadata, err := b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms: []string{"meeting"}, QueryVec: unitVec(768, 1),
		Generation: generationID, KPerSignal: 2, Limit: 5, RRFK: 60,
	})
	require.NoError(t, err)
	require.NotEmpty(t, hits)
	assert.Equal(t, int64(2), hits[0].MessageID)
	assert.False(t, math.IsNaN(hits[0].BM25Score))
	assert.False(t, math.IsNaN(hits[0].VectorScore))
	assert.True(t, metadata.PoolSaturated, "the vector K+1 probe should report the capped pool")
	assert.Equal(t, acceleratorKind, metadata.Accelerator)
}

func TestFusedSearch_ReadyAcceleratorReportsUnderfilledWorkCeiling(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	vectors := make(map[int64][]float32, 80)
	for i := range 80 {
		vectors[int64(i+1)] = []float32{1, float32(i) / 100, 0, 0}
	}
	generationID := seedAndEmbed(t, b, vectors)
	installReadyFlatAccelerator(t, b, generationID, 4)
	b.annWorkCeiling = 32
	_, err := b.mainDB.ExecContext(t.Context(), `UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id <= 40`)
	require.NoError(t, err)

	hits, metadata, err := b.FusedSearch(ctx, vector.FusedRequest{
		QueryVec: unitVec(4, 0), Generation: generationID,
		KPerSignal: 5, Limit: 5, RRFK: 60,
	})
	require.NoError(t, err)
	assert.Empty(t, hits)
	assert.True(t, metadata.PoolSaturated)
	assert.False(t, metadata.CandidatePoolOmitted, "a work ceiling alone does not prove a K limit")
}

func TestFusedSearchReportsExactRetrievalPaths(t *testing.T) {
	for _, path := range []string{"exact", "exact-filter", "exact-fallback"} {
		t.Run(path, func(t *testing.T) {
			b, ctx := newFusedBackendForTest(t)
			gen := seedAndEmbed(t, b, map[int64][]float32{
				1: unitVec(4, 0), 2: unitVec(4, 1), 3: unitVec(4, 2),
			})
			req := vector.FusedRequest{
				FTSTerms: []string{"meeting"}, QueryVec: unitVec(4, 1),
				Generation: gen, KPerSignal: 2, Limit: 5, RRFK: 60,
			}
			if path != "exact" {
				installReadyFlatAccelerator(t, b, gen, 4)
			}
			if path == "exact-filter" {
				req.Filter.MessageIDs = []int64{1, 2, 3}
			}
			if path == "exact-fallback" {
				_, err := b.db.ExecContext(t.Context(), `DROP TABLE `+acceleratorTableName(gen))
				require.NoError(t, err)
				_, err = b.db.ExecContext(t.Context(), `CREATE TABLE `+acceleratorTableName(gen)+` (embedding BLOB)`)
				require.NoError(t, err)
			}

			hits, metadata, err := b.FusedSearch(ctx, req)
			require.NoError(t, err)
			require.NotEmpty(t, hits)
			assert.Equal(t, int64(2), hits[0].MessageID)
			assert.False(t, math.IsNaN(hits[0].BM25Score))
			assert.False(t, math.IsNaN(hits[0].VectorScore))
			assert.Equal(t, path, metadata.Accelerator)
			assert.True(t, metadata.PoolSaturated)
		})
	}
}

func TestFusedSearch_FTSOnly_VectorScoreIsNaN(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
		3: unitVec(768, 2),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		FTSTerms:   []string{"meeting"},
		QueryVec:   nil, // FTS-only
		Generation: gid,
		KPerSignal: 10,
		Limit:      5,
		RRFK:       60,
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	require.NotEmpty(hits)
	require.Equalf(int64(2), hits[0].MessageID, "expected msg 2 at top, got %+v", hits)
	assert.False(math.IsNaN(hits[0].BM25Score), "BM25Score should be present")
	assert.Truef(math.IsNaN(hits[0].VectorScore), "VectorScore should be NaN for FTS-only, got %v", hits[0].VectorScore)
}

func TestFusedSearch_VectorOnly_BM25ScoreIsNaN(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
		3: unitVec(768, 2),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		FTSTerms:   nil,
		QueryVec:   unitVec(768, 1),
		Generation: gid,
		KPerSignal: 10,
		Limit:      5,
		RRFK:       60,
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	require.NotEmpty(hits)
	require.Equalf(int64(2), hits[0].MessageID, "expected msg 2 at top, got %+v", hits)
	assert.Truef(math.IsNaN(hits[0].BM25Score), "BM25Score should be NaN for vector-only, got %v", hits[0].BM25Score)
	assert.False(math.IsNaN(hits[0].VectorScore), "VectorScore should be present")
}

func TestNormalizeFusedMainDSNHandlesNetURLWindowsPath(t *testing.T) {
	got, err := normalizeFusedMainDSN(
		`file://C:%5CUsers%5Crunner%5Carchive.db?cache=shared`,
	)

	require.NoError(t, err)
	assert.Equal(t, `file:///C:/Users/runner/archive.db?cache=shared`, got)
}

func TestFusedSearch_MainFileURIWithQuery(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	main, mainPath := openFusedMainDB(t)
	uriPath := filepath.ToSlash(mainPath)
	if filepath.VolumeName(mainPath) != "" && !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	mainDSN := (&url.URL{
		Scheme:   "file",
		Path:     uriPath,
		RawQuery: "cache=shared",
	}).String()
	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(t.TempDir(), "vectors.db"),
		MainPath:  mainDSN,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	generation := seedAndEmbed(t, b, map[int64][]float32{
		2: unitVec(768, 1),
	})
	require.NoError(b.ActivateGeneration(ctx, generation, true))
	hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms:   []string{"meeting"},
		Generation: generation,
		KPerSignal: 10,
		Limit:      5,
		RRFK:       60,
	})
	require.NoError(err, "FusedSearch through file URI")
	require.NotEmpty(hits)
	assert.Equal(t, int64(2), hits[0].MessageID)
}

// TestFusedSearch_AnnSaturation_VectorOnly proves ANN-side saturation
// is reported even when BM25 is silent. Regression for the bug where
// the returned saturated flag was derived solely from the BM25 pool
// — a vector-only query that maxed out KPerSignal would falsely
// report not-saturated.
func TestFusedSearch_AnnSaturation_VectorOnly(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	// Seed 5 vectors all close to axis 0, then query along axis 0.
	// With KPerSignal=2 the ANN CTE probes for 3 (= 2+1) — when the
	// extra slot is filled, saturation must be reported.
	vecs := map[int64][]float32{}
	for i := int64(1); i <= 5; i++ {
		vecs[i] = unitVec(768, 0)
	}
	gid := seedAndEmbed(t, b, vecs)
	require.NoError(t, b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		QueryVec:   unitVec(768, 0),
		Generation: gid,
		KPerSignal: 2,
		Limit:      10,
		RRFK:       60,
	}
	hits, metadata, err := b.FusedSearch(ctx, req)
	require.NoError(t, err, "FusedSearch")
	assert.Truef(t, metadata.PoolSaturated, "saturated for ANN pool of 5 with KPerSignal=2 should be true (hits=%d)", len(hits))
	assert.True(t, metadata.CandidatePoolOmitted)
}

// TestFusedSearch_AnnSaturation_BelowCap is the counter-test for
// TestFusedSearch_AnnSaturation_VectorOnly: with fewer matches than
// KPerSignal, saturation must NOT be reported.
func TestFusedSearch_AnnSaturation_BelowCap(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 0),
	})
	require.NoError(t, b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		QueryVec:   unitVec(768, 0),
		Generation: gid,
		KPerSignal: 5,
		Limit:      10,
		RRFK:       60,
	}
	_, metadata, err := b.FusedSearch(ctx, req)
	require.NoError(t, err, "FusedSearch")
	assert.False(t, metadata.PoolSaturated, "saturated for ANN pool of 2 with KPerSignal=5 should be false")
}

func TestFusedSearch_NoSignals_Errors(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
	})
	_, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		Generation: gid,
		KPerSignal: 10, Limit: 5, RRFK: 60,
	})
	assert.Error(t, err, "FusedSearch with no signals should error")
}

func TestFusedSearch_UnknownGeneration(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	_, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms:   []string{"meeting"},
		QueryVec:   unitVec(768, 0),
		Generation: vector.GenerationID(9999),
		KPerSignal: 10, Limit: 5, RRFK: 60,
	})
	assert.ErrorIs(t, err, vector.ErrUnknownGeneration)
}

// TestFusedSearch_BM25TopKRespectsRank seeds messages with varying
// BM25 rank for "meeting" and forces KPerSignal below the match
// count. The BM25 CTE must pick the top-ranked rows, not an
// arbitrary prefix. Without ORDER BY fts.rank before LIMIT, SQLite
// may return any K rows from the match set and silently lose the
// most-relevant messages from the fused signal.
func TestFusedSearch_BM25TopKRespectsRank(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	// Fresh main DB where we control the FTS content density so BM25
	// produces a known ranking. Message 5 gets the highest rank by
	// having "meeting" dense in a short doc; 4 is next; 1 is barely
	// a match. The rest are easy filler.
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	main := openFusedMainWithSchema(t, mainPath)

	docs := map[int64]string{
		1: "meeting",                                          // 1 occurrence, short doc
		2: "the agenda is ready for the meeting next week",    // 1 occurrence, longer
		3: "planning the meeting agenda for the next meeting", // 2 occurrences
		4: "meeting meeting meeting agenda",                   // 3 occurrences, short
		5: "meeting meeting meeting meeting",                  // 4 occurrences, shortest — top BM25
		6: "lunch and dinner plans",                           // no match
	}
	for id, body := range docs {
		_, err := main.ExecContext(ctx, `INSERT INTO messages (id) VALUES (?)`, id)
		require.NoErrorf(err, "insert msg %d", id)
		_, err = main.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			id, "", body)
		require.NoErrorf(err, "insert fts %d", id)
	}

	vecPath := filepath.Join(dir, "vectors.db")
	b, err := openFixtureBackend(ctx, Options{
		Path:      vecPath,
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open backend")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "m", 768, "")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	// Confirm the ground-truth BM25 ordering in the attached DB so
	// the assertion below reflects what FTS5 would produce without
	// any LIMIT. Rank is negated BM25 — more-negative is better.
	type ranked struct {
		id   int64
		rank float64
	}
	expected := func() []ranked {
		rows, err := main.QueryContext(ctx,
			`SELECT rowid, rank FROM messages_fts WHERE messages_fts MATCH 'meeting' ORDER BY rank`)
		require.NoError(err, "ground-truth rank query")
		defer func() { _ = rows.Close() }()
		var got []ranked
		for rows.Next() {
			var r ranked
			require.NoError(rows.Scan(&r.id, &r.rank), "scan")
			got = append(got, r)
		}
		require.NoError(rows.Err(), "iterate ground-truth rank rows")
		return got
	}()
	require.GreaterOrEqual(len(expected), 4, "ground-truth matches")

	// Request only the top 3 BM25 matches via the fused CTE. The
	// BM25 branch without ORDER BY would be free to pick any 3
	// matching rows, dropping higher-ranked ones.
	req := vector.FusedRequest{
		FTSTerms:   []string{"meeting"},
		Generation: gid,
		KPerSignal: 3,
		Limit:      10,
		RRFK:       60,
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	require.Len(hits, 3)
	got := map[int64]bool{}
	for _, h := range hits {
		got[h.MessageID] = true
	}
	wantTop := expected[:3]
	for _, w := range wantTop {
		if !got[w.id] {
			ids := []string{}
			for _, h := range hits {
				ids = append(ids, formatInt(h.MessageID))
			}
			assert.Failf(t, "missing top-rank id",
				"id %d absent from fused hits=[%s]; ground-truth top3 by BM25: %v",
				w.id, strings.Join(ids, ","), wantTop)
		}
	}
}

// openFusedMainWithSchema creates a main DB at path with the FTS
// schema used by FusedSearch. Cleanup is registered via t.Cleanup.
func openFusedMainWithSchema(t *testing.T, path string) *sql.DB {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	db, err := sql.Open("sqlite3", path+"?_synchronous=OFF")
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = db.Close() })
	// sent_at is DATETIME (text) to match the production schema.
	schema := `
	CREATE TABLE messages (
	    id INTEGER PRIMARY KEY,
	    subject TEXT,
	    list_id TEXT,
	    message_type TEXT DEFAULT 'email',
	    source_id INTEGER,
    sender_id INTEGER,
    has_attachments INTEGER DEFAULT 0,
    size_estimate INTEGER,
    sent_at DATETIME,
    deleted_at DATETIME,
    deleted_from_source_at DATETIME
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
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err, "schema")
	return db
}

func openFusedMainWithoutMessageType(t *testing.T, path string) *sql.DB {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	db, err := sql.Open("sqlite3", path+"?_synchronous=OFF")
	require.NoError(t, err, "open main")
	t.Cleanup(func() { _ = db.Close() })
	schema := `
	CREATE TABLE messages (
	    id INTEGER PRIMARY KEY,
	    subject TEXT,
	    list_id TEXT,
	    source_id INTEGER,
    sender_id INTEGER,
    has_attachments INTEGER DEFAULT 0,
    size_estimate INTEGER,
    sent_at DATETIME,
    deleted_at DATETIME,
    deleted_from_source_at DATETIME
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
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err, "schema")
	return db
}

func formatInt(n int64) string { return strconv.FormatInt(n, 10) }

// TestFusedSearch_PinnedPoolKeepsAttach regression-guards the pool
// pinning in openFusedConn. SQLite's ATTACH DATABASE is per-connection,
// so if the pool is allowed to open a second connection, any query
// that references vec.* tables on the unattached connection fails
// with "no such table". Two checks here:
//
//  1. The pool reports MaxOpenConnections == 1, which is the
//     compile-time-adjacent guarantee that the pin is still in
//     place.
//  2. A second query sent via the same *sql.DB still sees the
//     attached vec table — catching any future refactor that
//     unsets the pin in a way the stats check might miss.
func TestFusedSearch_PinnedPoolKeepsAttach(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{1: unitVec(768, 0)})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	conn, err := b.openFusedConn(ctx)
	require.NoError(err, "openFusedConn")
	defer func() { _ = conn.Close() }()

	assert.Equal(1, conn.Stats().MaxOpenConnections, "ATTACH is per-connection; pool must be pinned")

	// Hit vec.* repeatedly. If the pool ever hands out a fresh
	// connection mid-test, the ATTACH is gone and the query errors.
	for i := range 3 {
		var n int
		err := conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM vec.embeddings WHERE generation_id = ?`,
			int64(gid)).Scan(&n)
		require.NoErrorf(err, "query #%d (attach likely dropped)", i+1)
		assert.Equalf(1, n, "query #%d: count", i+1)
	}

	// Force a simulated "busy first connection" scenario: open a
	// transaction on the pool and then issue a second query. Under
	// the pin, the second query waits for the tx's connection. Under
	// an unpinned pool, the second query would get a fresh
	// connection without ATTACH and fail.
	tx, err := conn.BeginTx(ctx, nil)
	require.NoError(err, "BeginTx")
	// Send the second query with a short deadline so if the pool
	// were unpinned AND vec.* actually missing, we wouldn't hang.
	// With the pin it will timeout waiting for the tx's conn — which
	// is exactly the intended serialisation, not a failure.
	queryCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the open transaction holds the pinned connection
	defer cancel()
	// This is a serialisation probe, not a data read: we only inspect
	// secondErr to distinguish a deadlock-avoidance timeout from a
	// "no such table" pool-pin regression. The result set is never
	// iterated, so there are no per-row errors to surface; close it
	// immediately if the driver returned a handle.
	rows, secondErr := conn.QueryContext(queryCtx,
		`SELECT COUNT(*) FROM vec.embeddings`)
	if rows != nil {
		_ = rows.Err()
		_ = rows.Close() //nolint:sqlclosecheck // nil-guarded probe close; defer cannot guard a possibly-nil handle cleanly
	}
	// Finish the tx so the connection is released.
	_ = tx.Rollback()

	// Under the pin, we expect a context deadline error (the query
	// was queued waiting for the single connection). We do NOT
	// expect a "no such table: vec.embeddings" error.
	if secondErr != nil {
		assert.NotContainsf(secondErr.Error(), "no such table",
			"second query saw 'no such table' — pool is not pinned: %v", secondErr)
	}
}

// TestFusedSearch_AfterBeforeBoundaries_TextDate covers the regression
// where After/Before bounds were bound as integers but compared against
// the production text DATETIME column. Boundary semantics: After is
// inclusive (>=), Before is exclusive (<). We seed three messages with
// distinct text sent_at values and assert the bounds carve out exactly
// the expected subset.
func TestFusedSearch_AfterBeforeBoundaries_TextDate(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	main := openFusedMainWithSchema(t, mainPath)

	// Three messages spaced one day apart, indexed in messages_fts so
	// the BM25 branch has matches and the date filter is the
	// discriminator.
	type row struct {
		id     int64
		sentAt string
	}
	rows := []row{
		{1, "2026-01-01 00:00:00"},
		{2, "2026-01-15 12:00:00"},
		{3, "2026-02-01 00:00:00"},
	}
	for _, r := range rows {
		_, err := main.ExecContext(ctx,
			`INSERT INTO messages (id, sent_at) VALUES (?, ?)`,
			r.id, r.sentAt)
		require.NoErrorf(err, "insert msg %d", r.id)
		_, err = main.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			r.id, "", "topic")
		require.NoErrorf(err, "insert fts %d", r.id)
	}

	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(dir, "vectors.db"),
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "m", 768, "")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.ActivateGeneration(ctx, gid, true), "Activate")

	mid := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name   string
		filter vector.Filter
		want   []int64
	}{
		{
			name:   "after_inclusive_picks_boundary_and_later",
			filter: vector.Filter{After: &mid},
			want:   []int64{2, 3},
		},
		{
			name:   "before_exclusive_drops_boundary",
			filter: vector.Filter{Before: &end},
			want:   []int64{1, 2},
		},
		{
			name:   "after_and_before_carve_out_window",
			filter: vector.Filter{After: &mid, Before: &end},
			want:   []int64{2},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := vector.FusedRequest{
				FTSTerms:   []string{"topic"},
				Generation: gid,
				Filter:     c.filter,
				KPerSignal: 10,
				Limit:      10,
				RRFK:       60,
			}
			hits, _, err := b.FusedSearch(ctx, req)
			require.NoError(err, "FusedSearch")
			got := make(map[int64]bool, len(hits))
			for _, h := range hits {
				got[h.MessageID] = true
			}
			for _, id := range c.want {
				assert.Truef(t, got[id], "missing expected id %d (got %v)", id, got)
			}
			assert.Lenf(t, got, len(c.want), "got %d hits, want %d (got=%v want=%v)", len(got), len(c.want), got, c.want)
		})
	}
}

func TestFusedSearch_MessageTypeFilter(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	main := openFusedMainWithSchema(t, mainPath)

	rows := []struct {
		id          int64
		messageType any
	}{
		{1, "email"},
		{2, "sms"},
		{3, "sms"},
		{4, "mms"},
		{5, ""},
		{6, nil},
	}
	for _, r := range rows {
		_, err := main.ExecContext(ctx,
			`INSERT INTO messages (id, message_type) VALUES (?, ?)`,
			r.id, r.messageType)
		require.NoErrorf(err, "insert msg %d", r.id)
		_, err = main.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			r.id, "", "topic")
		require.NoErrorf(err, "insert fts %d", r.id)
	}

	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(dir, "vectors.db"),
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "m", 768, "")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.ActivateGeneration(ctx, gid, true), "Activate")

	hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms:   []string{"topic"},
		Generation: gid,
		Filter:     vector.Filter{MessageTypes: []string{"sms"}},
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(err, "FusedSearch")

	got := make(map[int64]bool, len(hits))
	for _, h := range hits {
		got[h.MessageID] = true
	}
	assert.Equal(t, map[int64]bool{2: true, 3: true}, got, "message_type=sms hits")

	hits, _, err = b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms:   []string{"topic"},
		Generation: gid,
		Filter:     vector.Filter{MessageTypes: []string{"email"}},
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(err, "FusedSearch legacy email")
	got = make(map[int64]bool, len(hits))
	for _, hit := range hits {
		got[hit.MessageID] = true
	}
	assert.Equal(t, map[int64]bool{1: true, 5: true, 6: true}, got,
		"message_type=email must include typed, legacy empty, and legacy NULL rows")
}

func TestFusedSearch_LegacySchemaWithoutMessageType(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	main := openFusedMainWithoutMessageType(t, mainPath)

	_, err := main.ExecContext(ctx, `INSERT INTO messages (id, subject) VALUES (?, ?)`, 1, "legacy topic")
	require.NoError(err, "insert message")
	_, err = main.ExecContext(ctx,
		`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
		1, "legacy topic", "topic body")
	require.NoError(err, "insert fts")

	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(dir, "vectors.db"),
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "m", 768, "")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.Upsert(ctx, gid, []vector.Chunk{
		{MessageID: 1, Vector: unitVec(768, 0)},
	}), "Upsert")
	require.NoError(b.ActivateGeneration(ctx, gid, true), "Activate")

	hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		FTSTerms:   []string{"topic"},
		Generation: gid,
		Filter:     vector.Filter{MessageTypes: []string{"email"}},
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(err, "FusedSearch")
	require.Len(hits, 1, "legacy schema should be treated as email")
	assert.Equal(t, int64(1), hits[0].MessageID, "legacy hit")
}

// TestFusedSearch_SenderMatchesFromRecipientOnly confirms the sender
// filter on the fused (hybrid) path matches strictly against `from`
// recipient rows, mirroring internal/store/api.go:327-336. Messages
// whose only sender record is `messages.sender_id` do NOT match —
// allowing the sender_id shortcut would let repeated `from:` tokens
// be satisfied by a mix of sender_id and recipient rows, diverging
// from the SQLite FTS path.
func TestFusedSearch_SenderMatchesFromRecipientOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.db")
	main := openFusedMainWithSchema(t, mainPath)

	// msg 1: sender_id=100 but NO `from` recipient row → must NOT match.
	// msg 2: no sender_id, `from` recipient row pid=100 → matches.
	// msg 3: different `from` recipient (pid=999)       → must NOT match.
	_, err := main.ExecContext(ctx,
		`INSERT INTO messages (id, sender_id) VALUES (1, 100)`)
	require.NoError(err, "insert msg 1")
	_, err = main.ExecContext(ctx,
		`INSERT INTO messages (id) VALUES (2)`)
	require.NoError(err, "insert msg 2")
	_, err = main.ExecContext(ctx,
		`INSERT INTO message_recipients (message_id, recipient_type, participant_id)
		 VALUES (2, 'from', 100)`)
	require.NoError(err, "insert mr")
	_, err = main.ExecContext(ctx,
		`INSERT INTO messages (id) VALUES (3)`)
	require.NoError(err, "insert msg 3")
	_, err = main.ExecContext(ctx,
		`INSERT INTO message_recipients (message_id, recipient_type, participant_id)
		 VALUES (3, 'from', 999)`)
	require.NoError(err, "insert mr 3")
	for _, id := range []int64{1, 2, 3} {
		_, err := main.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			id, "", "topic")
		require.NoErrorf(err, "insert fts %d", id)
	}

	b, err := openFixtureBackend(ctx, Options{
		Path:      filepath.Join(dir, "vectors.db"),
		MainPath:  mainPath,
		Dimension: 768,
		MainDB:    main,
	})
	require.NoError(err, "Open")
	t.Cleanup(func() { _ = b.Close() })

	gid, err := b.CreateGeneration(ctx, "m", 768, "")
	require.NoError(err, "CreateGeneration")
	require.NoError(b.ActivateGeneration(ctx, gid, true), "Activate")

	req := vector.FusedRequest{
		FTSTerms:   []string{"topic"},
		Generation: gid,
		Filter:     vector.Filter{SenderGroups: [][]int64{{100}}},
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	got := make(map[int64]bool, len(hits))
	for _, h := range hits {
		got[h.MessageID] = true
	}
	assert.False(got[1], "msg 1 (sender_id=100 without `from` recipient row — must NOT match)")
	assert.True(got[2], "msg 2 (`from` recipient row pid=100)")
	assert.False(got[3], "msg 3 (`from` recipient pid=999, should be filtered out)")
}

// TestFusedSearch_RecipientFiltersMatchNoneSentinel guards the
// "operator present, resolved to zero IDs" semantics for to/cc/bcc.
// BuildFilter substitutes a negative sentinel id when a recipient
// token resolves to nothing; the fused query's IN clause must produce
// zero hits, NOT degrade to an unfiltered search. Without this guard,
// a typo'd to:nonexistent would broaden results instead of returning
// none.
func TestFusedSearch_RecipientFiltersMatchNoneSentinel(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
		3: unitVec(768, 2),
	})
	require.NoError(t, b.ActivateGeneration(ctx, gid, true), "Activate")

	const sentinel int64 = -1 // mirrors hybrid.noMatchSentinel
	cases := []struct {
		name   string
		filter vector.Filter
	}{
		{"ToGroups_sentinel", vector.Filter{ToGroups: [][]int64{{sentinel}}}},
		{"CcGroups_sentinel", vector.Filter{CcGroups: [][]int64{{sentinel}}}},
		{"BccGroups_sentinel", vector.Filter{BccGroups: [][]int64{{sentinel}}}},
		{"SenderGroups_sentinel", vector.Filter{SenderGroups: [][]int64{{sentinel}}}},
		{"LabelGroups_sentinel", vector.Filter{LabelGroups: [][]int64{{sentinel}}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := vector.FusedRequest{
				FTSTerms:   []string{"meeting"},
				QueryVec:   unitVec(768, 1),
				Generation: gid,
				Filter:     c.filter,
				KPerSignal: 10,
				Limit:      10,
				RRFK:       60,
			}
			hits, _, err := b.FusedSearch(ctx, req)
			require.NoError(t, err, "FusedSearch")
			assert.Empty(t, hits, "operator present + no match must return nothing")
		})
	}
}

// TestFusedSearch_SubjectBoost regresses the gap where applySubjectBoost
// was a no-op even though config + docs + request plumbing wired the
// feature end-to-end. With subject_boost > 1.0 and a non-empty
// SubjectTerms list, hits whose subject contains any of those terms
// (case-insensitive substring) must have RRFScore multiplied and
// SubjectBoosted=true; non-matching hits remain unchanged.
//
// Also asserts post-boost re-sort: a boosted hit must appear ABOVE a
// previously-higher-scored unboosted hit so the response order
// reflects the boost. Without re-sort, callers with limit=N could
// drop boosted hits from the page even though they technically scored
// higher.
func TestFusedSearch_SubjectBoost(t *testing.T) {
	require := require.New(t)
	b, ctx := newFusedBackendForTest(t)

	// Reset so we control subjects precisely.
	_, err := b.mainDB.ExecContext(ctx,
		`DELETE FROM messages; DELETE FROM messages_fts`)
	require.NoError(err, "reset")
	// Two messages:
	//   1: subject WITHOUT the boost term — base RRF stays as-is
	//   2: subject WITH the boost term  — RRF gets multiplied
	for _, r := range []struct {
		id      int64
		subject string
		body    string
	}{
		{1, "lunch plans", "want to grab lunch tomorrow"},
		{2, "Quarterly Planning Offsite", "agenda for next week"},
	} {
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT INTO messages (id, subject) VALUES (?, ?)`, r.id, r.subject)
		require.NoErrorf(err, "insert msg %d", r.id)
		_, err = b.mainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			r.id, r.subject, r.body)
		require.NoErrorf(err, "insert fts %d", r.id)
	}

	// Seed the vectors so msg 1 ranks ABOVE msg 2 in pure ANN order
	// (vec 1 is closer to the query than vec 2). Without the subject
	// boost, msg 1 wins; with the boost on msg 2, msg 2 should jump
	// to the top.
	queryVec := unitVec(768, 0)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),   // identical to query → distance ~0
		2: unitVec(768, 137), // distant
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	t.Run("boost_lifts_subject_match_above_higher_ann", func(t *testing.T) {
		assert := assert.New(t)
		req := vector.FusedRequest{
			QueryVec:     queryVec,
			Generation:   gid,
			KPerSignal:   10,
			Limit:        10,
			RRFK:         60,
			SubjectBoost: 5.0,
			SubjectTerms: []string{"quarterly"},
		}
		hits, _, err := b.FusedSearch(ctx, req)
		require.NoError(err, "FusedSearch")
		require.Len(hits, 2)
		assert.Equal(int64(2), hits[0].MessageID, "boosted subject must outrank closer ANN")
		assert.True(hits[0].SubjectBoosted, "hits[0].SubjectBoosted")
		assert.False(hits[1].SubjectBoosted, "msg 1 subject does not match")
	})

	t.Run("boost_disabled_when_factor_is_one", func(t *testing.T) {
		req := vector.FusedRequest{
			QueryVec:     queryVec,
			Generation:   gid,
			KPerSignal:   10,
			Limit:        10,
			RRFK:         60,
			SubjectBoost: 1.0, // explicitly disabled
			SubjectTerms: []string{"quarterly"},
		}
		hits, _, err := b.FusedSearch(ctx, req)
		require.NoError(err, "FusedSearch")
		for _, h := range hits {
			assert.Falsef(t, h.SubjectBoosted, "hit %d boosted with factor=1.0; want no boost applied", h.MessageID)
		}
	})

	t.Run("boost_skipped_when_terms_empty", func(t *testing.T) {
		req := vector.FusedRequest{
			QueryVec:     queryVec,
			Generation:   gid,
			KPerSignal:   10,
			Limit:        10,
			RRFK:         60,
			SubjectBoost: 5.0,
			SubjectTerms: nil,
		}
		hits, _, err := b.FusedSearch(ctx, req)
		require.NoError(err, "FusedSearch")
		for _, h := range hits {
			assert.Falsef(t, h.SubjectBoosted, "hit %d boosted with no terms; want no boost applied", h.MessageID)
		}
	})

	t.Run("term_match_is_case_insensitive_substring", func(t *testing.T) {
		assert := assert.New(t)
		// Subject is "Quarterly Planning Offsite"; lowercased term
		// "planning" is a substring.
		req := vector.FusedRequest{
			QueryVec:     queryVec,
			Generation:   gid,
			KPerSignal:   10,
			Limit:        10,
			RRFK:         60,
			SubjectBoost: 5.0,
			SubjectTerms: []string{"planning"},
		}
		hits, _, err := b.FusedSearch(ctx, req)
		require.NoError(err, "FusedSearch")
		require.NotEmpty(hits)
		assert.Equalf(int64(2), hits[0].MessageID, "expected msg 2 boosted at top, got %+v", hits)
		assert.True(hits[0].SubjectBoosted)
	})
}

// TestFusedSearch_EmptyFilteredSetReportsNotSaturated guards the
// invariant the comment in fused.go's scan loop documents: when a
// filter excludes every candidate from both signals, the result is
// empty, the pool-size correlated subqueries return 0, and saturation
// must report false (no overflow possible). Locks the contract so a
// future SQL rewrite that breaks the FULL OUTER JOIN identity has to
// update this test too.
func TestFusedSearch_EmptyFilteredSetReportsNotSaturated(t *testing.T) {
	require := require.New(t)
	b, ctx := newFusedBackendForTest(t)

	_, err := b.mainDB.ExecContext(ctx,
		`DELETE FROM messages; DELETE FROM messages_fts`)
	require.NoError(err, "reset")
	// Two messages with the same body. Both will match FTS, both will
	// match the vector query — but neither has the filter's required
	// HasAttachment=true, so the filtered CTE drops them and bm25/ann
	// derive nothing.
	_, err = b.mainDB.ExecContext(ctx,
		`INSERT INTO messages (id, subject, has_attachments) VALUES (1, 'a', 0), (2, 'b', 0)`)
	require.NoError(err, "insert msgs")
	for _, id := range []int64{1, 2} {
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			id, "x", "report ships next week")
		require.NoErrorf(err, "insert fts %d", id)
	}
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	yes := true
	hits, metadata, err := b.FusedSearch(ctx, vector.FusedRequest{
		QueryVec:   unitVec(768, 0),
		Generation: gid,
		FTSTerms:   []string{"report"},
		Filter:     vector.Filter{HasAttachment: &yes},
		KPerSignal: 1, Limit: 5, RRFK: 60,
	})
	require.NoError(err, "FusedSearch")
	require.Emptyf(hits, "want empty (filter excludes everything); got %+v", hits)
	assert.False(t, metadata.PoolSaturated, "saturation requires overflow, which is impossible when no rows pass the filter")
}

// TestFusedSearch_SubjectBoostOverFetchesBeyondLimit regresses the
// case where the subject boost was applied AFTER the SQL LIMIT, so
// any boost-eligible hit ranked just past the page was invisible.
// FusedSearch must over-fetch when boost is active so post-boost
// re-sort can promote the hit into the visible page.
func TestFusedSearch_SubjectBoostOverFetchesBeyondLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)

	_, err := b.mainDB.ExecContext(ctx,
		`DELETE FROM messages; DELETE FROM messages_fts`)
	require.NoError(err, "reset")

	// Seed 8 messages. ANN ranking by message_id (vec offset = id):
	//   1..7 have non-matching subjects ("alpha"…"golf").
	//   8    has the boost-eligible subject ("Quarterly review").
	// Without over-fetch and Limit=3, the SQL trims at top-3 = {1,2,3},
	// so msg 8 never reaches Go for boosting. With over-fetch, the
	// fetched candidate pool includes msg 8, the boost lifts it
	// (5x multiplier on its tiny RRF score), and trimming to 3 keeps
	// it on the page.
	subjects := []string{
		"alpha planning", "bravo planning", "charlie planning",
		"delta planning", "echo planning", "foxtrot planning",
		"golf planning", "Quarterly review",
	}
	for i, subj := range subjects {
		id := int64(i + 1)
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT INTO messages (id, subject) VALUES (?, ?)`, id, subj)
		require.NoErrorf(err, "insert msg %d", id)
		_, err = b.mainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			id, subj, "planning notes for the team")
		require.NoErrorf(err, "insert fts %d", id)
	}

	queryVec := unitVec(768, 0)
	vecs := make(map[int64][]float32, len(subjects))
	for i := range subjects {
		v := unitVec(768, 0)
		v[1] = float32(i+1) * 0.01 // closer ids → smaller distance
		vecs[int64(i+1)] = v
	}
	gid := seedAndEmbed(t, b, vecs)
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	req := vector.FusedRequest{
		QueryVec:     queryVec,
		Generation:   gid,
		FTSTerms:     []string{"planning"},
		KPerSignal:   20,
		Limit:        3,
		RRFK:         60,
		SubjectBoost: 5.0,
		SubjectTerms: []string{"quarterly"},
	}
	hits, _, err := b.FusedSearch(ctx, req)
	require.NoError(err, "FusedSearch")
	require.Len(hits, 3, "limit must hold after over-fetch trim")
	var foundBoosted bool
	for _, h := range hits {
		if h.MessageID == 8 {
			foundBoosted = true
			assert.True(h.SubjectBoosted, "msg 8 SubjectBoosted")
		}
	}
	assert.Truef(foundBoosted, "hits=%+v, want msg 8 (boost-eligible) in top-3 page", hits)
}

// TestFusedSearch_SubjectBoostPromotesDeepRankHit regresses the
// stronger correctness claim: with a high enough boost factor, a
// boost-eligible hit ranked far past req.Limit (well beyond a small
// fixed multiple) still surfaces. Achieved by fetching the entire
// fused pool (capped naturally at 2 × KPerSignal) before re-ranking.
func TestFusedSearch_SubjectBoostPromotesDeepRankHit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)

	_, err := b.mainDB.ExecContext(ctx,
		`DELETE FROM messages; DELETE FROM messages_fts`)
	require.NoError(err, "reset")

	// Seed 30 messages all matching the FTS query "planning".
	// Messages 1..29 have unrelated subjects; message 30 is the only
	// one whose subject contains "quarterly". With Limit=3,
	// KPerSignal=30, and a 100x boost, the boost-eligible hit at
	// pre-boost rank ~30 must be promoted into the top-3.
	const total = 30
	const target int64 = 30
	for i := int64(1); i <= total; i++ {
		subj := fmt.Sprintf("update %d", i)
		if i == target {
			subj = "Quarterly review"
		}
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT INTO messages (id, subject) VALUES (?, ?)`, i, subj)
		require.NoErrorf(err, "insert msg %d", i)
		_, err = b.mainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			i, subj, "planning notes")
		require.NoErrorf(err, "insert fts %d", i)
	}

	queryVec := unitVec(768, 0)
	vecs := make(map[int64][]float32, total)
	for i := int64(1); i <= total; i++ {
		v := unitVec(768, 0)
		// Smaller IDs are closer to the query; the boost-eligible msg 30
		// sits at the worst rank, so a pre-boost top-3 strategy can never
		// see it without fetching the full pool.
		v[1] = float32(i) * 0.01
		vecs[i] = v
	}
	gid := seedAndEmbed(t, b, vecs)
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		QueryVec:     queryVec,
		Generation:   gid,
		FTSTerms:     []string{"planning"},
		KPerSignal:   total,
		Limit:        3,
		RRFK:         60,
		SubjectBoost: 100.0,
		SubjectTerms: []string{"quarterly"},
	})
	require.NoError(err, "FusedSearch")
	require.Len(hits, 3)
	var found bool
	for _, h := range hits {
		if h.MessageID == target {
			found = true
			assert.Truef(h.SubjectBoosted, "msg %d SubjectBoosted", target)
			break
		}
	}
	assert.Truef(found, "hits=%+v, want msg %d (deep-rank boost-eligible) in top page", hits, target)
}

// TestFusedSearch_NullSubjectExcludedBySubjectFilter pins down the
// intentional behavior in fused.go's filtered CTE: when a SubjectSubstrings
// filter is supplied, messages with NULL subject are dropped even if the
// body matches FTS. The same rule applies to the Search path in
// backend.go's collectFilterClauses (`m.subject LIKE ?` returns NULL on
// NULL subject, which SQLite treats as not-true). The test guards the
// shared semantics so a future change has to update both paths together
// instead of silently surfacing legacy NULL-subject imports for
// subject-only queries.
func TestFusedSearch_NullSubjectExcludedBySubjectFilter(t *testing.T) {
	require := require.New(t)
	b, ctx := newFusedBackendForTest(t)

	_, err := b.mainDB.ExecContext(ctx,
		`DELETE FROM messages; DELETE FROM messages_fts`)
	require.NoError(err, "reset")
	// Two messages with the same body. Msg 1 has NULL subject, msg 2
	// has a subject containing "report".
	_, err = b.mainDB.ExecContext(ctx,
		`INSERT INTO messages (id, subject) VALUES (1, NULL), (2, 'Quarterly report')`)
	require.NoError(err, "insert msgs")
	for _, id := range []int64{1, 2} {
		_, err := b.mainDB.ExecContext(ctx,
			`INSERT INTO messages_fts (rowid, subject, body) VALUES (?, ?, ?)`,
			id, "", "the quarterly report ships next week")
		require.NoErrorf(err, "insert fts %d", id)
	}

	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 1),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true), "ActivateGeneration")

	hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		QueryVec:   unitVec(768, 0),
		Generation: gid,
		FTSTerms:   []string{"report"},
		Filter:     vector.Filter{SubjectSubstrings: []string{"report"}},
		KPerSignal: 10, Limit: 10, RRFK: 60,
	})
	require.NoError(err, "FusedSearch")
	require.Lenf(hits, 1, "want only msg 2 (NULL subject must be excluded by subject filter); got %+v", hits)
	require.Equal(int64(2), hits[0].MessageID)

	// And confirm the same for Backend.Search (the non-fused path).
	searchHits, err := b.Search(ctx, gid, unitVec(768, 0), 10,
		vector.Filter{SubjectSubstrings: []string{"report"}})
	require.NoError(err, "Search")
	require.Lenf(searchHits, 1, "Search hits should only contain msg 2; got %+v", searchHits)
	require.Equal(int64(2), searchHits[0].MessageID)
}

func TestFusedSearch_DimensionMismatch(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
	})
	_, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		QueryVec:   unitVec(64, 0), // wrong dim
		Generation: gid,
		KPerSignal: 10, Limit: 5, RRFK: 60,
	})
	assert.ErrorIs(t, err, vector.ErrDimensionMismatch)
}

func TestKitFusionOrderingMissingLegsBoostAndFilters(t *testing.T) {
	b, ctx := newFusedBackendForTest(t)
	_, err := b.mainDB.ExecContext(ctx, `DELETE FROM messages; DELETE FROM messages_fts;
 INSERT INTO messages(id, subject) VALUES (3, 'ordinary'), (7, 'ordinary'), (9, 'Priority report');
 INSERT INTO messages_fts(rowid, subject, body) VALUES (3, 'ordinary', 'needle'), (7, 'ordinary', 'needle'), (9, 'Priority report', 'other');`)
	require.NoError(t, err)
	generation := seedAndEmbed(t, b, map[int64][]float32{
		3: {0.8, 0.6, 0, 0}, 7: {1, 0, 0, 0}, 9: {0, 0, 1, 0},
	})
	installReadyFlatAccelerator(t, b, generation, 4)
	request := vector.FusedRequest{Generation: generation, FTSTerms: []string{"needle"}, QueryVec: []float32{1, 0, 0, 0}, KPerSignal: 10, Limit: 10, RRFK: 60}
	hits, _, err := b.FusedSearch(ctx, request)
	require.NoError(t, err)
	require.Len(t, hits, 3)
	assert.Equal(t, []int64{3, 7, 9}, []int64{hits[0].MessageID, hits[1].MessageID, hits[2].MessageID})
	assert.InDelta(t, 1.0/61+1.0/62, hits[0].RRFScore, 1e-12)
	assert.InDelta(t, hits[0].RRFScore, hits[1].RRFScore, 0)
	assert.True(t, math.IsNaN(hits[2].BM25Score))
	assert.False(t, math.IsNaN(hits[2].VectorScore))

	request.SubjectBoost = 3
	request.SubjectTerms = []string{"priority"}
	request.Limit = 1
	hits, _, err = b.FusedSearch(ctx, request)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(9), hits[0].MessageID)
	assert.True(t, hits[0].SubjectBoosted)
	assert.InDelta(t, 3.0/63, hits[0].RRFScore, 1e-12)

	request.Filter.MessageIDs = []int64{7}
	hits, _, err = b.FusedSearch(ctx, request)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(7), hits[0].MessageID)
	assert.False(t, hits[0].SubjectBoosted)
	assert.InDelta(t, 2.0/61, hits[0].RRFScore, 1e-12)

	// An unindexed message contributes through the lexical leg alone.
	require.NoError(t, b.Delete(ctx, generation, []int64{7}))
	hits, _, err = b.FusedSearch(ctx, request)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, int64(7), hits[0].MessageID)
	assert.True(t, math.IsNaN(hits[0].VectorScore))
	assert.False(t, math.IsNaN(hits[0].BM25Score))
}

func TestFusedSearch_CandidatePoolOmission(t *testing.T) {
	for _, path := range []string{"cte", "accelerator"} {
		t.Run(path, func(t *testing.T) {
			b, ctx := newFusedBackendForTest(t)
			gen := seedAndEmbed(t, b, map[int64][]float32{1: {1, 0.3, 0, 0}, 2: {1, 0.5, 0, 0}, 3: {1, 0.1, 0, 0}, 4: {1, 0.2, 0, 0}, 5: {1, 0.4, 0, 0}})
			_, err := b.mainDB.ExecContext(t.Context(), `DELETE FROM messages_fts`)
			require.NoError(t, err)
			for id, rank := range map[int64]int{1: 1, 2: 2, 3: 3, 4: 5, 5: 4} {
				_, err := b.mainDB.ExecContext(t.Context(), `INSERT INTO messages_fts(rowid,subject,body) VALUES (?, '', ?)`, id, strings.Repeat("invoice ", 6-rank)+strings.Repeat("filler ", rank))
				require.NoError(t, err)
			}
			if path == "accelerator" {
				installReadyFlatAccelerator(t, b, gen, 4)
				b.exactFilterVectorThreshold = 1
			}

			for _, tc := range []struct {
				name       string
				ids        []int64
				deleted    bool
				unembedded bool
				term       string
				limit      int
				omitted    bool
				wantIDs    []int64
				wantScores []float64
			}{
				{"recovered_probes_later_omission", []int64{1, 2, 3, 4, 5}, false, false, "invoice", 10, true, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
				{"complete_union", []int64{1, 2, 3, 4}, false, false, "invoice", 10, false, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
				{"deleted_omission", []int64{1, 2, 3, 4, 5}, true, false, "invoice", 10, false, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
				{"page_inside_union", []int64{1, 2, 3, 4, 5}, false, false, "invoice", 1, false, []int64{1}, []float64{1.0 / 61}},
				{"empty_lexical_leg", []int64{1, 2, 3, 4, 5}, false, false, "missing", 10, true, []int64{3, 4}, []float64{1.0 / 61, 1.0 / 62}},
				{"unembedded_lexical_omission", nil, false, true, "invoice", 10, true, []int64{1, 3, 2, 4}, []float64{1.0 / 61, 1.0 / 61, 1.0 / 62, 1.0 / 62}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					assert, require := assert.New(t), require.New(t)
					_, err := b.mainDB.ExecContext(t.Context(), `UPDATE messages SET deleted_at = CASE WHEN ? THEN CURRENT_TIMESTAMP END WHERE id=5`, tc.deleted)
					require.NoError(err)
					if tc.unembedded {
						require.NoError(b.Delete(ctx, gen, []int64{5}))
					}
					req := vector.FusedRequest{Generation: gen, FTSTerms: []string{tc.term}, QueryVec: []float32{1, 0, 0, 0}, KPerSignal: 2, Limit: tc.limit, RRFK: 60, Filter: vector.Filter{MessageIDs: tc.ids}}
					hits, meta, err := b.FusedSearch(ctx, req)
					require.NoError(err)
					if path == "accelerator" {
						assert.Equal(acceleratorKind, meta.Accelerator)
					}
					assert.Equal(tc.omitted, meta.CandidatePoolOmitted)
					gotIDs := make([]int64, len(hits))
					for i, hit := range hits {
						gotIDs[i] = hit.MessageID
					}
					require.Equal(tc.wantIDs, gotIDs)
					for i, hit := range hits {
						assert.InDelta(tc.wantScores[i], hit.RRFScore, 1e-12)
						switch hit.MessageID {
						case 1, 2:
							assert.True(math.IsNaN(hit.VectorScore))
							assert.False(math.IsNaN(hit.BM25Score))
						case 3:
							assert.True(math.IsNaN(hit.BM25Score))
							assert.InDelta(0.9, hit.VectorScore, 1e-6)
						case 4:
							assert.True(math.IsNaN(hit.BM25Score))
							assert.InDelta(0.8, hit.VectorScore, 1e-6)
						}
					}
				})
			}
		})
	}
}

func TestFusedAndVectorSearchExclusions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	b, ctx := newFusedBackendForTest(t)
	gid := seedAndEmbed(t, b, map[int64][]float32{
		1: unitVec(768, 0),
		2: unitVec(768, 0),
		3: unitVec(768, 0),
	})
	require.NoError(b.ActivateGeneration(ctx, gid, true))

	// Populate subjects, attachments, labels, and FTS content for messages 1, 2, 3.
	_, err := b.mainDB.ExecContext(ctx, `
		UPDATE messages SET subject = 'Quarterly report', has_attachments = 1 WHERE id = 1;
		UPDATE messages SET subject = 'Quarterly draft', has_attachments = 0 WHERE id = 2;
		UPDATE messages SET subject = 'Quarterly final', has_attachments = 0 WHERE id = 3;
		INSERT INTO message_labels (message_id, label_id) VALUES (1, 10);
		DELETE FROM messages_fts;
		INSERT INTO messages_fts (rowid, subject, body) VALUES
			(1, 'Quarterly report', 'quarterly report from sam'),
			(2, 'Quarterly draft', 'quarterly draft notes'),
			(3, 'Quarterly final', 'quarterly final approved');
	`)
	require.NoError(err)

	cases := []struct {
		name    string
		excl    vector.FilterExclusions
		wantIDs []int64
	}{
		{"exclude_label", vector.FilterExclusions{LabelGroups: [][]int64{{10}}}, []int64{2, 3}},
		{"exclude_subject", vector.FilterExclusions{SubjectSubstrings: []string{"draft"}}, []int64{1, 3}},
		{"exclude_has_attachment", vector.FilterExclusions{HasAttachment: new(true)}, []int64{2, 3}},
		{"exclude_text_term", vector.FilterExclusions{TextTerms: []string{"sam"}}, []int64{2, 3}},
		{"exclude_combined", vector.FilterExclusions{TextTerms: []string{"sam"}, SubjectSubstrings: []string{"draft"}}, []int64{3}},
	}

	for _, tc := range cases {
		t.Run("vector/"+tc.name, func(t *testing.T) {
			hits, err := b.Search(ctx, gid, unitVec(768, 0), 10, vector.Filter{Exclude: tc.excl})
			require.NoError(err)
			got := make([]int64, len(hits))
			for i, h := range hits {
				got[i] = h.MessageID
			}
			assert.ElementsMatch(tc.wantIDs, got)
		})
		t.Run("fused/"+tc.name, func(t *testing.T) {
			hits, _, err := b.FusedSearch(ctx, vector.FusedRequest{
				FTSTerms:   []string{"quarterly"},
				QueryVec:   unitVec(768, 0),
				Generation: gid,
				KPerSignal: 10,
				Limit:      10,
				RRFK:       60,
				Filter:     vector.Filter{Exclude: tc.excl},
			})
			require.NoError(err)
			got := make([]int64, len(hits))
			for i, h := range hits {
				got[i] = h.MessageID
			}
			assert.ElementsMatch(tc.wantIDs, got)
		})
	}
}
