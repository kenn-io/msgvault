package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/store/personmerge"
)

// SQLiteTimestampLayout is the Go layout matching strftime('%Y-%m-%d %H:%M:%f').
const SQLiteTimestampLayout = "2006-01-02 15:04:05.000"

// SQLiteDialect implements Dialect for SQLite (the default backend).
//
// The zero value is ready to use, and every method except ReadWatermarkBounds
// is stateless — callers outside Store that only want Rebind or BuildFTSArg can
// go on constructing one per call. ReadWatermarkBounds remembers the newest
// instant it has proved the database had no write in flight, which the Store's
// single long-lived instance accumulates across pages.
type SQLiteDialect struct {
	dbschema.SQLiteTriggers

	quiescentMu         sync.Mutex
	quiescentAt         time.Time
	checkpointBusyLimit time.Duration // test seam; zero uses sqliteCheckpointBusyTimeout
}

func (d *SQLiteDialect) DriverName() string { return sqliteutil.DriverName() }

// Rebind is a no-op for SQLite — it uses ? placeholders natively.
func (d *SQLiteDialect) Rebind(query string) string { return query }

func (d *SQLiteDialect) UnicodeLowerExpression(expr string) string {
	return sqliteutil.UnicodeLowerFunction + "(" + expr + ")"
}

func (d *SQLiteDialect) FoldExpression(expr string) string {
	return sqliteutil.FoldFunction + "(" + expr + ")"
}

func (d *SQLiteDialect) BlobPrefixSQL(column string) string {
	return "SUBSTR(" + column + ", 1, ?)"
}

// Now returns the SQLite expression for the current UTC timestamp.
func (d *SQLiteDialect) Now() string { return "datetime('now')" }

// TimestampParam formats t to match ContentChangedNow's textual format.
// SQLite's driver otherwise serialises time.Time with a "+00:00" suffix,
// which sorts BELOW an equal stored value under lexical comparison and
// would silently drop every row sharing the cursor's instant.
func (d *SQLiteDialect) TimestampParam(t time.Time) any {
	if t.IsZero() {
		return "" // sorts below every stored timestamp: "from the beginning"
	}
	return t.UTC().Format(SQLiteTimestampLayout)
}

// sqliteQuiescentProbeTimeout is how long ReadWatermarkBounds waits for the
// SQLite write lock before giving up on advancing the bound for this page. It
// is deliberately short: a page that waits is a consumer that waits, and the
// fallback (the newest instant the database was already proved quiescent at)
// costs only freshness, never correctness. SQLite write transactions are
// normally sub-millisecond, so 250ms times out only against a writer that is
// genuinely holding the lock — which is exactly the case where waiting longer
// would not have helped either.
//
// The probe is a WRITE-lock acquisition, so polling the feed costs the database
// writer throughput in a way an ordinary read does not: measured on one machine
// against three concurrent writers, eight clients paging the feed in a tight
// loop cut writes to 15% of the unloaded rate, where eight clients running an
// equivalent plain SELECT left 49%. One consumer polling once a second is free;
// a consumer that polls as fast as it can is competing with the importer for
// the write lock. Poll on an interval. Drain a backlog by asking for a bigger
// page, or by paging straight on from the last row's cursor while a full page
// keeps coming back — not by shortening the interval, which buys nothing but
// lock contention.
const sqliteQuiescentProbeTimeout = 250 * time.Millisecond

// sqlitePassiveCheckpointTimeout bounds waiting for a pooled connection on a
// best-effort passive WAL checkpoint.
const sqlitePassiveCheckpointTimeout = time.Second

// sqliteCheckpointBusyTimeout caps one TRUNCATE WAL checkpoint attempt. The
// busy handler cannot always be interrupted promptly by sqlite3_interrupt, so
// the attempt must not inherit the connection's normal 30-second timeout, while
// waiting long enough for brief readers to finish.
const sqliteCheckpointBusyTimeout = 5 * time.Second

// errWALCheckpointBusy is returned when PRAGMA wal_checkpoint(TRUNCATE) reports
// busy != 0 because an active reader still pins an older WAL snapshot.
var errWALCheckpointBusy = errors.New("WAL checkpoint incomplete: database busy")

// ReadWatermarkBounds implements Dialect.
//
// SQLite has no pg_stat_activity: nothing exposes when another connection's
// write transaction began, or whether one is open at all. What it has instead
// is a single writer. Acquiring the write lock is therefore a proof rather than
// an observation — while this probe holds it, no other write transaction
// exists, so every content_changed_at stamp in the database has committed. The
// clock read inside that lock is a valid commit bound:
//
//   - A write that committed before the lock was acquired stamped itself
//     earlier still, so it is strictly below the reading (or equal to it, which
//     the page's strict `<` also excludes — a delay, not a loss).
//   - A write that starts after the probe releases the lock cannot be stamped
//     before it acquires the lock, which is after the reading.
//
// When the lock cannot be taken within sqliteQuiescentProbeTimeout, a writer is
// in flight and its start time is unknowable, so the bound falls back to the
// newest instant this dialect has already proved quiescent — the last probe
// that succeeded. That is always safe (any write in flight now began after it)
// and it is why the instant is remembered rather than recomputed: the fallback
// is the whole liveness story on SQLite. The feed then stops advancing until
// the writer finishes, and says so through the lag between CommitBound and Now.
// That lag is the age of the last successful probe, NOT the age of the writer
// in flight: probes run only when something reads the bound, so a writer that
// started a moment ago inherits the whole gap since the last quiet reading. It
// is an upper bound on the writer's age, which is the safe direction, but it is
// not a measurement of it — unlike PostgreSQL's, which reads xact_start.
//
// A fresh dialect that has never completed a probe reports the zero time, so
// the feed publishes nothing until it first sees the database idle. That is the
// honest answer — it has no evidence any stamp has committed — and it resolves
// on the first quiet moment.
//
// The probe holds the write lock for one clock read, and commits nothing, so it
// writes no WAL frames.
func (d *SQLiteDialect) ReadWatermarkBounds(
	ctx context.Context, db *sql.DB,
) (WatermarkBounds, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return WatermarkBounds{}, fmt.Errorf("read change-feed watermark bounds: %w", err)
	}
	defer func() { _ = conn.Close() }()

	return d.proveQuiescentInstant(func() (time.Time, bool, time.Time, error) {
		quiescent, proved, err := d.probeQuiescentInstant(ctx, conn)
		if err != nil {
			return time.Time{}, false, time.Time{}, err
		}
		// A successful probe already read the clock, under the write lock; that
		// reading is this call's server_time as much as a bare SELECT would be,
		// and reusing it keeps Now and CommitBound from disagreeing by a
		// millisecond for no reason. Only a probe that timed out needs the clock
		// separately.
		now := quiescent
		if !proved {
			if now, err = d.readClock(ctx, conn); err != nil {
				return time.Time{}, false, time.Time{}, err
			}
		}
		return quiescent, proved, now, nil
	})
}

// proveQuiescentInstant runs one probe and folds its result into the remembered
// proof, and it holds quiescentMu across BOTH — which is the whole point.
//
// The probe proves its instant under the database's write lock, so concurrent
// pages prove instants in a definite order; but two of them can return from the
// probe in one order and reach this state in the other, storing an older proof
// over a newer one. Nothing unsafe follows — an instant proved quiescent stays
// proved — but the published complete_through would regress, which a consumer
// is entitled to never see. Taking this lock before the probe makes the order
// proofs are stored in the order they were proved in: the write lock and this
// mutex are then acquired in the same sequence.
//
// Serialising costs nothing real. The probe's own work is already serialised by
// the write lock it takes, so a caller that waits here is a caller that would
// have waited on the database instead — and waiting here does not hold a
// database lock while it does.
func (d *SQLiteDialect) proveQuiescentInstant(
	probe func() (quiescent time.Time, proved bool, now time.Time, err error),
) (WatermarkBounds, error) {
	d.quiescentMu.Lock()
	defer d.quiescentMu.Unlock()

	quiescent, proved, now, err := probe()
	if err != nil {
		return WatermarkBounds{}, err
	}
	if proved {
		// The MOST RECENT proof, not the greatest one. They differ only if the
		// database clock steps backwards, and there the greatest is the wrong
		// answer: it would stand above stamps taken after the step, which may
		// still be in flight.
		d.quiescentAt = quiescent
	}
	bound := d.quiescentAt
	if bound.After(now) {
		// Only reachable if the database clock stepped backwards between two
		// probes, which breaks the watermark itself and is outside what this
		// bound can repair (docs/api-server.md says so). Hold the published
		// invariant — CommitBound is never after Now — rather than emit a pair
		// that contradicts the contract on top of it.
		bound = now
	}
	return WatermarkBounds{Now: now, CommitBound: bound}, nil
}

// probeQuiescentInstant takes the SQLite write lock, reads the clock under it,
// and releases it. The second return is false when a writer held the lock for
// longer than the probe was willing to wait — not an error, just no new
// evidence.
func (d *SQLiteDialect) probeQuiescentInstant(
	ctx context.Context, conn *sql.Conn,
) (time.Time, bool, error) {
	restore, err := d.narrowBusyTimeout(ctx, conn, sqliteQuiescentProbeTimeout, "change-feed watermark probe")
	if err != nil {
		return time.Time{}, false, err
	}
	defer restore()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		if d.IsBusyError(err) {
			return time.Time{}, false, nil
		}
		if isSQLiteError(err, "readonly") {
			// A read-only handle can never take the write lock, so it can never
			// establish the bound — and it cannot assume there is no writer
			// either, because another process may hold the same file open for
			// writing. Say so instead of serving a feed that silently returns
			// nothing.
			return time.Time{}, false, fmt.Errorf(
				"read change-feed watermark bounds: the content-change feed needs a "+
					"writable database handle to establish how far writes have "+
					"committed: %w", err)
		}
		return time.Time{}, false, fmt.Errorf("read change-feed watermark bounds: %w", err)
	}

	committed := false
	defer rollbackManualUnlessDone(ctx, conn, &committed)
	stamp, err := d.readClock(ctx, conn)
	if err != nil {
		return time.Time{}, false, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return time.Time{}, false, fmt.Errorf("release change-feed watermark probe: %w", err)
	}
	committed = true
	return stamp, true, nil
}

// narrowBusyTimeout narrows this connection's busy timeout to limit,
// returning a function that puts the connection's own value back. The
// connection returns to the pool afterwards, so leaving the short timeout on
// it would silently shorten every unrelated statement that later borrows it.
func (d *SQLiteDialect) narrowBusyTimeout(ctx context.Context, conn *sql.Conn, limit time.Duration, purpose string) (func(), error) {
	var configured int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&configured); err != nil {
		return nil, fmt.Errorf("read busy timeout for %s: %w", purpose, err)
	}
	set := func(c context.Context, ms int64) error {
		_, err := conn.ExecContext(c, fmt.Sprintf("PRAGMA busy_timeout = %d", ms))
		return err
	}
	// Narrow, never widen: a store configured to give up on a busy database
	// sooner than this means it, and the probe has a safe fallback either way.
	if err := set(ctx, min(configured, limit.Milliseconds())); err != nil {
		return nil, fmt.Errorf("set busy timeout for %s: %w", purpose, err)
	}
	return func() {
		// WithoutCancel: the connection must be handed back with its own
		// timeout even when the caller's context has already expired.
		if err := set(context.WithoutCancel(ctx), configured); err != nil {
			// This is a connection-local setting, on a connection already in
			// hand, run on a context that cannot be cancelled — so it fails
			// only when the connection itself is no longer usable, and then the
			// statements that would inherit the probe's timeout cannot run on
			// it either. Retiring the connection here is possible (conn.Raw
			// returning driver.ErrBadConn discards one rather than pooling it),
			// but it closes the *sql.Conn the caller still holds and may still
			// use. So report rather than act: if the connection does see
			// further use, every statement that borrows it gives up on a busy
			// database after the probe's timeout rather than the configured
			// one, and a "database is locked" from an unrelated query is
			// otherwise unexplainable.
			slog.Warn(purpose+" could not restore the connection's busy timeout",
				slog.Int64("configured_ms", configured),
				slog.Int64("left_at_ms", min(configured, limit.Milliseconds())),
				slog.Any("error", err))
		}
	}, nil
}

// readClock reads the database clock in exactly the format the triggers stamp,
// so the reading and the watermarks it bounds are comparable.
func (d *SQLiteDialect) readClock(ctx context.Context, conn *sql.Conn) (time.Time, error) {
	var stamp nullableTimestamp
	if err := conn.QueryRowContext(ctx, "SELECT "+d.ContentChangedNow()).Scan(&stamp); err != nil {
		return time.Time{}, fmt.Errorf("read database clock: %w", err)
	}
	if !stamp.Valid {
		return time.Time{}, errors.New("read database clock: no value returned")
	}
	return stamp.Time.UTC(), nil
}

// InsertOrIgnore is a no-op for SQLite — the syntax is native.
func (d *SQLiteDialect) InsertOrIgnore(sql string) string { return sql }

// BoolTrueExpr returns "col = 1" — SQLite stores booleans as 0/1 INTEGER.
func (d *SQLiteDialect) BoolTrueExpr(col string) string { return col + " = 1" }

// RFC822CanonicalIDExpr strips one clean angle-bracket pair from a stored
// Message-ID. Every CASE result remains a BLOB so SQLite compares and groups
// the complete byte string, including bytes after an embedded NUL. The
// one-byte guards are cast back to TEXT solely to compare with ASCII literals.
func (d *SQLiteDialect) RFC822CanonicalIDExpr(col string) string {
	blob := fmt.Sprintf("CAST(%s AS BLOB)", col)
	return fmt.Sprintf(`CASE
		WHEN LENGTH(%[1]s) > 2
		 AND CAST(SUBSTR(%[1]s, 1, 1) AS TEXT) = '<'
		 AND CAST(SUBSTR(%[1]s, LENGTH(%[1]s), 1) AS TEXT) = '>'
		 AND CAST(SUBSTR(%[1]s, 2, 1) AS TEXT) NOT IN ('<', '>', ' ')
		 AND CAST(SUBSTR(%[1]s, LENGTH(%[1]s) - 1, 1) AS TEXT) NOT IN ('<', '>', ' ')
			THEN SUBSTR(%[1]s, 2, LENGTH(%[1]s) - 2)
			ELSE %[1]s
	END`, blob)
}

// RFC822CanonicalIDIndexDefinition defines the composite expression/source
// index. SQLite groups BLOB bytes, so the indexed CASE results preserve bytes
// after embedded NUL. Canonical ID leads the index so GROUP BY streams in index
// order; source_id lets the production scope filter use the same index.
func (d *SQLiteDialect) RFC822CanonicalIDIndexDefinition() string {
	return fmt.Sprintf(
		"ON messages(%s, source_id)",
		d.RFC822CanonicalIDExpr("rfc822_message_id"),
	)
}

// JSONBindExpr is "?" on SQLite — JSON columns are plain TEXT.
func (d *SQLiteDialect) JSONBindExpr() string { return "?" }

func (d *SQLiteDialect) JSONTextBindExpr() string { return "?" }

func (d *SQLiteDialect) JSONIsDistinctExpr(col string) string { return col + " IS NOT ?" }

// BuildFTSArg formats search terms as an FTS5 MATCH argument: each
// term double-quote-escaped, suffixed with "*" for prefix match, and
// space-joined (FTS5 treats space as implicit AND). Embedded "*" is
// stripped first so user input cannot break the trailing prefix
// operator. Matches the shape produced by the query package's
// SQLiteQueryDialect.BuildFTSTerm so the API search path and the
// engine deep-search path return the same hits for the same input —
// searching "invo" must match "invoice" in both paths.
//
// Terms that would tokenize to nothing under the default FTS5
// tokenizer (no Unicode letter or digit — e.g. "!!!", "---", "") are
// dropped. If all terms drop, returns "" so the caller can
// short-circuit instead of dispatching a malformed FTS5 MATCH that
// errors at the driver. Mirrors the empty-fallback shape in
// PostgreSQLDialect.BuildFTSArg.
func (d *SQLiteDialect) BuildFTSArg(terms []string) string {
	return sqldialect.SQLiteFTSExpr(terms, " ")
}

// FTSExcludeClause excludes messages whose FTS5 row matches any excluded term.
func (d *SQLiteDialect) FTSExcludeClause(terms []string) (string, []any) {
	expr := sqldialect.SQLiteFTSExcludeExpr(terms)
	if expr == "" {
		return "", nil
	}
	return "m.id NOT IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)", []any{expr}
}

// hasFTSToken reports whether s contains at least one rune that the
// default FTS5 tokenizer (unicode61) would emit as part of a token —
// i.e., a Unicode letter or digit. Punctuation-only strings tokenize
// to nothing, so a MATCH built from them is a syntax error.
func hasFTSToken(s string) bool {
	return sqldialect.HasFTSToken(s)
}

// InsertOrIgnorePrefix is a no-op for SQLite — OR IGNORE stays in the prefix.
func (d *SQLiteDialect) InsertOrIgnorePrefix(sql string) string { return sql }

// InsertOrIgnoreSuffix returns "" for SQLite — OR IGNORE is in the statement prefix.
func (d *SQLiteDialect) InsertOrIgnoreSuffix() string { return "" }

// FTSUpsert inserts or replaces an FTS5 row. FTS5 requires rowid to be
// specified explicitly so the virtual table's rowid matches messages.id;
// the dialect owns this detail so callers don't pass messageID twice.
func (d *SQLiteDialect) FTSUpsert(q querier, doc FTSDoc) error {
	_, err := q.Exec(
		`INSERT OR REPLACE INTO messages_fts(rowid, message_id, subject, body, from_addr, to_addr, cc_addr)
		VALUES (?, ?, ?, ?, ?, ?, ? || COALESCE(char(10) || NULLIF(`+sqliteutil.FTSSegmentFunction+`(`+voiceSearchSQL(false, bigintParam)+`), ''), ''))`,
		doc.MessageID, doc.MessageID,
		sqldialect.SegmentSQLiteFTSText(doc.Subject),
		sqldialect.SegmentSQLiteFTSText(doc.Body),
		sqldialect.SegmentSQLiteFTSText(doc.FromAddr),
		sqldialect.SegmentSQLiteFTSText(doc.ToAddrs),
		sqldialect.SegmentSQLiteFTSText(doc.CcAddrs),
		doc.MessageID,
	)
	return err
}

// FTSMatches compares the stored FTS5 columns with doc.
func (d *SQLiteDialect) FTSMatches(q querier, doc FTSDoc) (bool, error) {
	var subject, body, fromAddr, toAddrs, ccAddrs, speech sql.NullString
	err := q.QueryRow(
		`SELECT subject, body, from_addr, to_addr, cc_addr, `+voiceSearchSQL(false, "messages_fts.rowid")+` FROM messages_fts WHERE rowid = ?`,
		doc.MessageID,
	).Scan(&subject, &body, &fromAddr, &toAddrs, &ccAddrs, &speech)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	voice := sqldialect.SegmentSQLiteFTSText(speech.String)
	if voice != "" {
		voice = "\n" + voice
	}
	return subject.String == sqldialect.SegmentSQLiteFTSText(doc.Subject) &&
		body.String == sqldialect.SegmentSQLiteFTSText(doc.Body) &&
		fromAddr.String == sqldialect.SegmentSQLiteFTSText(doc.FromAddr) &&
		toAddrs.String == sqldialect.SegmentSQLiteFTSText(doc.ToAddrs) &&
		ccAddrs.String == sqldialect.SegmentSQLiteFTSText(doc.CcAddrs)+voice, nil
}

// FTSSearchClause returns SQL fragments for FTS5 full-text search.
//
// The bm25 weights approximate PostgreSQL's setweight field-priority
// preferences (subject heaviest, then sender, then body / other
// recipients) for typical email shapes. PostgreSQL assigns recipients
// weight C and body weight D so body-only search can distinguish them,
// then supplies explicit rank weights that keep C and D equivalent. This is a
// best-effort SQLite tuning, NOT a strict cross-backend parity guarantee.
//
// Weights are positional over every column declared in messages_fts —
// UNINDEXED columns count too even though they cannot match — so the
// leading 1.0 is the placeholder for `message_id UNINDEXED`. The
// remaining slots map to (subject, body, from_addr, to_addr, cc_addr).
// PostgreSQL applies setweight 'A'=1.0 to subject and 'B'=0.4 to sender,
// with explicit C/D rank weights of 0.1 for recipients/body — a 10:4:1 ratio,
// which bm25 reproduces as 10/1/4/1/1 across (subject, body, from, to,
// cc). Generated voice transcripts share cc_addr to keep body-only search
// scoped to source text. bm25 returns lower (more negative) scores for more relevant rows,
// so callers ORDER BY this expression ascending (the default).
//
// Known divergence: SQLite's bm25() applies Okapi BM25 document-length
// normalization while PostgreSQL's default ts_rank() does not, so very
// long subject-hit documents can still rank below short body-hit
// documents on SQLite while PG ranks them subject-first. See the
// docs-site search ranking page ("Where Ordering Can Diverge") and
// TestFTSRank_KnownDivergence for the expected-behavior pin and
// rationale.
func (d *SQLiteDialect) FTSSearchClause(rowIDs bool, _ []string) (join, where, orderBy string, orderArgCount int) {
	where = "messages_fts MATCH ?"
	if rowIDs {
		where = SQLiteFTSRowIDCondition(where)
	}
	return "JOIN messages_fts ON messages_fts.rowid = m.id",
		where,
		"bm25(messages_fts, 1.0, 10.0, 1.0, 4.0, 1.0, 1.0)",
		0
}

// SQLiteFTSRowIDCondition matches messages through the FTS index without an outer join.
func SQLiteFTSRowIDCondition(condition string) string {
	return "m.id IN (SELECT rowid FROM messages_fts WHERE " + condition + ")"
}

// FTSDeleteSQL returns the SQL to delete a message's FTS5 entry.
func (d *SQLiteDialect) FTSDeleteSQL() string {
	return `DELETE FROM messages_fts WHERE message_id IN (
		SELECT id FROM messages WHERE source_id = ?
	)`
}

func (d *SQLiteDialect) InvalidateFTSForMessage(q querier, messageID int64) error {
	_, err := q.Exec("DELETE FROM messages_fts WHERE rowid = ?", messageID)
	if d.IsNoSuchTableError(err) {
		// A missing FTS table cannot contain a stale searchable row. Preserve
		// the existing best-effort indexing contract so canonical message
		// persistence can continue and a later rebuild can recreate the index.
		return nil
	}
	return err
}

// FTSBackfillBatchSQL returns the SQL to backfill FTS5 for a range of message IDs.
// Parameters: fromID(?), toID(?)
func (d *SQLiteDialect) FTSBackfillBatchSQL() string {
	envelope := storedFTSEnvelopeSQL("GROUP_CONCAT")
	seg := func(expr string) string {
		return sqliteutil.FTSSegmentFunction + "(" + expr + ")"
	}
	return `INSERT OR REPLACE INTO messages_fts (rowid, message_id, subject, body, from_addr, to_addr, cc_addr)
		SELECT m.id, m.id, ` + seg(envelope.subject) + `, ` + seg("COALESCE(mb.body_text, '')") + `, ` +
		seg(envelope.fromAddr) + `, ` + seg(envelope.toAddrs) + `, ` +
		seg(envelope.ccAddrs+` || COALESCE(char(10) || NULLIF(`+voiceSearchSQL(false, "m.id")+`, ''), '')`) + `
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.id >= ? AND m.id < ?`
}

func (d *SQLiteDialect) FTSBackfillMissingBatchSQL(ctx context.Context, db *sql.DB) (string, error) {
	// Use indexed IDs without loading stored FTS text. columnsize=0 tables
	// have no docsize table and use the same fallback as completeness probes.
	var id int64
	err := db.QueryRowContext(ctx, "SELECT id FROM messages_fts_docsize LIMIT 0").Scan(&id)
	predicate := ` AND NOT EXISTS (SELECT 1 FROM messages_fts_docsize d WHERE d.id = m.id)`
	if d.IsNoSuchTableError(err) {
		predicate = ` AND NOT EXISTS (SELECT 1 FROM messages_fts f WHERE f.rowid = m.id)`
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("probe FTS indexed IDs: %w", err)
	}
	return d.FTSBackfillBatchSQL() + predicate, nil
}

// FTSAvailable probes for FTS5 by querying the virtual table.
// Checking sqlite_master alone is insufficient: a binary built without FTS5
// support will fail with "no such module: fts5" even if the table exists.
func (d *SQLiteDialect) FTSAvailable(ctx context.Context, db SQLReader) (bool, error) {
	var probe int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM messages_fts LIMIT 1").Scan(&probe)
	if err != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return err == nil || errors.Is(err, sql.ErrNoRows), nil
}

const sqliteFTSNeedsBackfillDocsizeSQL = `SELECT EXISTS (SELECT 1 FROM messages m WHERE NOT EXISTS (SELECT 1 FROM messages_fts_docsize d WHERE d.id = m.id))`
const sqliteFTSNeedsBackfillVirtualSQL = `SELECT EXISTS (SELECT 1 FROM messages m WHERE NOT EXISTS (SELECT 1 FROM messages_fts f WHERE f.rowid = m.id))`

// FTSNeedsBackfill reports whether any message lacks an FTS5 entry. Probe
// indexed row IDs through the docsize shadow table's integer primary key to
// avoid reading stored FTS content. columnsize=0 indices have no docsize table
// and fall back to the virtual table. Checking every message catches interior
// holes left when indexing fails during sync but later messages are indexed.
func (d *SQLiteDialect) FTSNeedsBackfill(db *sql.DB) bool {
	needs, _ := d.FTSNeedsBackfillContext(context.Background(), db)
	return needs
}
func (d *SQLiteDialect) FTSNeedsBackfillContext(ctx context.Context, db *sql.DB) (bool, error) {
	var exists bool
	err := ReadDBContext(ctx, db).QueryRowContext(ctx, sqliteFTSNeedsBackfillDocsizeSQL).Scan(&exists)
	if d.IsNoSuchTableError(err) {
		err = ReadDBContext(ctx, db).QueryRowContext(ctx, sqliteFTSNeedsBackfillVirtualSQL).Scan(&exists)
	}
	if err != nil {
		return false, fmt.Errorf("probe FTS completeness: %w", err)
	}
	return exists, nil
}

// FTSNeedsBackfillQuick compares maximum message and indexed row IDs. The
// docsize shadow table avoids stored-content reads; columnsize=0 indices fall
// back to the virtual table. This catches unindexed tails after imports or
// interrupted backfills but misses interior holes; FTSNeedsBackfill remains
// authoritative.
func (d *SQLiteDialect) FTSNeedsBackfillQuick(ctx context.Context, db *sql.DB) bool {
	var msgMax int64
	if err := db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(id), 0) FROM messages",
	).Scan(&msgMax); err != nil || msgMax == 0 {
		return false
	}
	var ftsMax int64
	err := db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(id), 0) FROM messages_fts_docsize",
	).Scan(&ftsMax)
	if d.IsNoSuchTableError(err) {
		err = db.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(rowid), 0) FROM messages_fts",
		).Scan(&ftsMax)
	}
	return err == nil && ftsMax < msgMax
}

// SchemaFTS returns the embedded filename containing FTS5 virtual table DDL.
func (d *SQLiteDialect) SchemaFTS() string {
	return "schema_sqlite.sql"
}

// FTSRebuildSchema drops and recreates the messages_fts virtual table. The
// DROP pathway discards FTS5 shadow tables in their entirety, which is the
// only reliable fix when those shadow tables are malformed — the `rebuild`
// pragma reads from them and `delete-all` is rejected on contentful tables.
//
// Runs on the querier so RebuildFTS can route it through the maintenance
// transaction (finding S1). SQLite DDL is transactional, so DROP/CREATE of
// the virtual table run fine inside the tx runMaintenance opens; SQLite has
// no statement_timeout, so the hatch is a plain transaction here.
func (d *SQLiteDialect) FTSRebuildSchema(ctx context.Context, q contextQuerier) error {
	if _, err := q.ExecContext(ctx, "DROP TABLE IF EXISTS messages_fts"); err != nil {
		return fmt.Errorf("drop messages_fts: %w", err)
	}
	schema, err := schemaFS.ReadFile("schema_sqlite.sql")
	if err != nil {
		return fmt.Errorf("read schema_sqlite.sql: %w", err)
	}
	if _, err := q.ExecContext(ctx, string(schema)); err != nil {
		if d.IsNoSuchModuleError(err) {
			return errors.New("cannot rebuild FTS: this msgvault binary was built without " +
				"FTS5 support (rebuild with `-tags fts5`)",
			)
		}
		return fmt.Errorf("create messages_fts: %w", err)
	}
	return nil
}

// EnsureFTSIndex is a no-op for SQLite: its messages_fts virtual table (and
// the index it implies) is created via the SchemaFTS file during InitSchema,
// not a post-migration step (cr2-10).
func (d *SQLiteDialect) EnsureFTSIndex(querier) error { return nil }

// LegacyColumnMigrations returns the ALTER TABLE ADD COLUMN statements that
// bring older SQLite databases up to the current schema. IsDuplicateColumnError
// silences these when the column already exists (idempotent migrations).
func (d *SQLiteDialect) LegacyColumnMigrations() []ColumnMigration {
	return []ColumnMigration{
		{`ALTER TABLE meeting_details ADD COLUMN link_key TEXT`, "meeting_details.link_key"},
		{`ALTER TABLE calendar_events ADD COLUMN ical_uid TEXT NOT NULL DEFAULT ''`, "calendar_events.ical_uid"},
		{`ALTER TABLE person_fact_decisions ADD COLUMN outcome TEXT`, "person_fact_decisions.outcome"},
		{`ALTER TABLE person_fact_evidence ADD COLUMN cited_message_id INTEGER`, "person_fact_evidence.cited_message_id"},
		{`ALTER TABLE carddav_sync_runs ADD COLUMN binding_conflicts INTEGER CHECK (binding_conflicts IS NULL OR binding_conflicts >= 0)`, "carddav_sync_runs.binding_conflicts"},
		{`ALTER TABLE person_participants ADD COLUMN match_owned BOOLEAN NOT NULL DEFAULT FALSE`, "person_participants.match_owned"},
		{`ALTER TABLE person_participants ADD COLUMN carddav_owned BOOLEAN NOT NULL DEFAULT FALSE`, "person_participants.carddav_owned"},
		{`ALTER TABLE carddav_resources ADD COLUMN owns_display_name BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_resources.owns_display_name"},
		{`ALTER TABLE carddav_resources ADD COLUMN locally_published BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_resources.locally_published"},
		{`ALTER TABLE person_match_judgment_cursor ADD COLUMN started_at_zero BOOLEAN NOT NULL DEFAULT FALSE`, "person_match_judgment_cursor.started_at_zero"},
		{`ALTER TABLE carddav_publications ADD COLUMN outgoing_envelope_metadata BLOB`, "carddav_publications.outgoing_envelope_metadata"},
		{`ALTER TABLE carddav_publications ADD COLUMN approved_body_sha256 TEXT`, "carddav_publications.approved_body_sha256"},
		{`ALTER TABLE carddav_publications ADD COLUMN approved_inference_revision INTEGER`, "carddav_publications.approved_inference_revision"},
		{`ALTER TABLE carddav_publications ADD COLUMN approved_mutation_revision INTEGER`, "carddav_publications.approved_mutation_revision"},
		{`ALTER TABLE person_sweep_cursors ADD COLUMN backstop_upper_key TEXT NOT NULL DEFAULT ''`, "person_sweep_cursors.backstop_upper_key"},
		{`ALTER TABLE person_sweep_cursors ADD COLUMN backstop_after_key TEXT NOT NULL DEFAULT ''`, "person_sweep_cursors.backstop_after_key"},
		{`ALTER TABLE carddav_address_books ADD COLUMN chat_handles BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_address_books.chat_handles"},
		{`ALTER TABLE carddav_address_books ADD COLUMN publish_policy TEXT NOT NULL DEFAULT 'manual'`, "carddav_address_books.publish_policy"},
		{`ALTER TABLE carddav_address_books ADD COLUMN needs_full_reconcile BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_address_books.needs_full_reconcile"},
		{`ALTER TABLE carddav_address_books ADD COLUMN sync_token TEXT NOT NULL DEFAULT ''`, "carddav_address_books.sync_token"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN review_revision INTEGER NOT NULL DEFAULT 1`, "carddav_conflicts.review_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN local_inference_revision INTEGER`, "carddav_conflicts.local_inference_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN approved_local_body_sha256 TEXT`, "carddav_conflicts.approved_local_body_sha256"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN approved_local_inference_revision INTEGER`, "carddav_conflicts.approved_local_inference_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN approved_conflict_revision INTEGER`, "carddav_conflicts.approved_conflict_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN local_envelope_metadata BLOB`, "carddav_conflicts.local_envelope_metadata"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN local_mutation_intent BLOB`, "carddav_conflicts.local_mutation_intent"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN pending_operation TEXT CHECK (pending_operation IN ('delete'))`, "carddav_conflicts.pending_operation"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN connection_generation INTEGER`, "carddav_conflicts.connection_generation"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN book_sync_revision INTEGER`, "carddav_conflicts.book_sync_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN previous_mapping_revision INTEGER`, "carddav_conflicts.previous_mapping_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN pending_started_at DATETIME`, "carddav_conflicts.pending_started_at"},
		{`ALTER TABLE sources ADD COLUMN sync_config JSON`, "sync_config"},
		{`ALTER TABLE sync_runs ADD COLUMN sync_type TEXT NOT NULL DEFAULT ''`, "sync_runs.sync_type"},
		{`ALTER TABLE sync_runs ADD COLUMN request_fingerprint TEXT`, "sync_runs.request_fingerprint"},
		{`ALTER TABLE sync_runs ADD COLUMN operation_id TEXT`, "sync_runs.operation_id"},
		{`ALTER TABLE imap_folder_state ADD COLUMN highest_modseq TEXT NOT NULL DEFAULT '0'`, "imap_folder_state.highest_modseq"},
		{`ALTER TABLE messages ADD COLUMN rfc822_message_id TEXT`, "rfc822_message_id"},
		{`ALTER TABLE messages ADD COLUMN list_id TEXT`, "list_id"},
		{`ALTER TABLE messages ADD COLUMN hidden_text_present BOOLEAN NOT NULL DEFAULT 0`, "hidden_text_present"},
		{`ALTER TABLE messages ADD COLUMN account_address TEXT`, "account_address"},
		{`ALTER TABLE messages ADD COLUMN account_path TEXT`, "account_path"},
		{`ALTER TABLE messages ADD COLUMN email_linkage_outcome TEXT`, "email_linkage_outcome"},
		{`ALTER TABLE messages ADD COLUMN draft_authored BOOLEAN NOT NULL DEFAULT FALSE`, "draft_authored"},
		{`ALTER TABLE sources ADD COLUMN oauth_app TEXT`, "oauth_app"},
		{`ALTER TABLE participants ADD COLUMN phone_number TEXT`, "phone_number"},
		{`ALTER TABLE participants ADD COLUMN canonical_id TEXT`, "canonical_id"},
		{`ALTER TABLE messages ADD COLUMN sender_id INTEGER REFERENCES participants(id)`, "sender_id"},
		{`ALTER TABLE messages ADD COLUMN source_is_from_me BOOLEAN`, "source_is_from_me"},
		{`ALTER TABLE messages ADD COLUMN identity_is_from_me BOOLEAN NOT NULL DEFAULT FALSE`, "identity_is_from_me"},
		{`ALTER TABLE messages ADD COLUMN message_type TEXT NOT NULL DEFAULT 'email'`, "message_type"},
		{`ALTER TABLE messages ADD COLUMN attachment_count INTEGER DEFAULT 0`, "attachment_count"},
		{`ALTER TABLE messages ADD COLUMN deleted_from_source_at DATETIME`, "deleted_from_source_at"},
		{`ALTER TABLE messages ADD COLUMN deleted_at DATETIME`, "deleted_at"},
		{`ALTER TABLE messages ADD COLUMN delete_batch_id TEXT`, "delete_batch_id"},
		{`ALTER TABLE conversations ADD COLUMN title TEXT`, "title"},
		{`ALTER TABLE conversations ADD COLUMN conversation_type TEXT NOT NULL DEFAULT 'email_thread'`, "conversation_type"},
		{`ALTER TABLE labels ADD COLUMN system_role TEXT`, "labels.system_role"},
		{`ALTER TABLE account_identities ADD COLUMN address_key TEXT NOT NULL DEFAULT ''`, "account_identities.address_key"},
		{`ALTER TABLE participant_identifiers ADD COLUMN service_id INTEGER REFERENCES communication_services(id) ON DELETE SET NULL`, "pi_service_id"},
		{`ALTER TABLE participant_identifiers ADD COLUMN scope_kind TEXT`, "pi_scope_kind"},
		{`ALTER TABLE participant_identifiers ADD COLUMN scope_value TEXT`, "pi_scope_value"},
		{sqliteParticipantLinkIdentityMatchCandidateMigration, "participant_links.identity_match_candidate_id"},
		{sqliteIdentityMatchObservationConflictOriginMigration, identityMatchObservationConflictOriginMigrationDesc},
		{sqliteIdentityMatchCandidateSourcesMigration, personmerge.IdentityMatchCandidateSourcesTableName},
		{sqliteIdentityMatchEvidenceSourcesMigration, personmerge.IdentityMatchEvidenceSourcesTableName},
		{sqliteIdentityMatchPreConflictStateMigration, "identity_match_candidates.pre_conflict_state"},
		{sqliteIdentityMatchApplicationPendingMigration, "identity_match_candidates.application_pending"},
		{`ALTER TABLE embedding_changes ADD COLUMN old_message_type TEXT`, "embedding_changes.old_message_type"},
		{`ALTER TABLE embedding_changes ADD COLUMN new_message_type TEXT`, "embedding_changes.new_message_type"},
		{`ALTER TABLE embedding_change_clock ADD COLUMN enabled BOOLEAN NOT NULL DEFAULT FALSE`, "embedding_change_clock.enabled"},
		{`ALTER TABLE attribute_definitions ADD COLUMN is_sensitive BOOLEAN NOT NULL DEFAULT FALSE`, "attribute_definitions.is_sensitive"},
		// embed_gen: per-message vector-embedding watermark. NULL default
		// means every legacy row reads as "needs embedding", which is
		// correct — the scan-and-fill worker (and backstop) will embed and
		// stamp them. No backfill.
		{`ALTER TABLE messages ADD COLUMN embed_gen INTEGER`, "embed_gen"},
		{`ALTER TABLE messages ADD COLUMN embedding_revision INTEGER NOT NULL DEFAULT 0`, "embedding_revision"},
		// last_modified: row-level last-modified watermark, the embed
		// worker's optimistic-CAS token. SQLite rejects a non-constant
		// DEFAULT in ADD COLUMN ("Cannot add a column with non-constant
		// default"), so the column is added with no default (existing rows
		// get NULL) and InitSchema's backfillLastModified follows up with a
		// one-shot `UPDATE ... SET last_modified = CURRENT_TIMESTAMP WHERE
		// last_modified IS NULL` so the CAS token is a comparable value
		// (NULL would never match `last_modified = ?`). Fresh DBs keep the
		// CREATE TABLE default in schema.sql, which IS allowed.
		{`ALTER TABLE messages ADD COLUMN last_modified DATETIME`, "last_modified"},
		// content_changed_at: content-scoped change watermark. No default here,
		// because SQLite rejects a non-constant DEFAULT in ADD COLUMN; fresh
		// databases DO carry one (schema.sql), and on this upgrade path the
		// INSERT trigger stamps new rows instead. InitSchema's backfill seeds
		// pre-existing rows from last_modified, a better starting point than
		// "now", which would make an existing archive look like every message
		// changed at upgrade time.
		{`ALTER TABLE messages ADD COLUMN content_changed_at DATETIME`, "content_changed_at"},
		// email_address: immutable envelope address for identity discovery.
		// Legacy rows stay NULL (unfillable without re-parsing raw MIME) and
		// discovery falls back to the participant's email for them.
		{`ALTER TABLE message_recipients ADD COLUMN email_address TEXT`, "message_recipients.email_address"},
		{`ALTER TABLE message_recipients ADD COLUMN is_relayed BOOLEAN NOT NULL DEFAULT FALSE`, "message_recipients.is_relayed"},
		{`ALTER TABLE attachments ADD COLUMN attachment_role TEXT NOT NULL DEFAULT 'unknown' CHECK (attachment_role IN ('standalone', 'inline', 'avatar', 'thumbnail', 'preview', 'sticker', 'ui_asset', 'unknown'))`, "attachments.attachment_role"},
		{`ALTER TABLE attachments ADD COLUMN role_source TEXT NOT NULL DEFAULT 'unknown' CHECK (role_source IN ('mime_disposition', 'provider_explicit', 'importer_semantics', 'legacy_api', 'raw_mime_repair', 'unknown'))`, "attachments.role_source"},
		{`ALTER TABLE attachments ADD COLUMN source_part_key TEXT CHECK (source_part_key IS NULL OR source_part_key != '')`, "attachments.source_part_key"},
		{`ALTER TABLE attachments ADD COLUMN content_id TEXT`, "attachments.content_id"},
		{`ALTER TABLE attachments ADD COLUMN attachment_state TEXT`, "attachments.attachment_state"},
		{`ALTER TABLE attachments ADD COLUMN attachment_skip_reason TEXT`, "attachments.attachment_skip_reason"},
		// vcard_projection_revision: the lock and change token native vCard
		// envelope commits serialize on. Existing rows start at 1 like fresh
		// ones; the absolute value never matters, only that a projection
		// write moves it, so no backfill is needed.
		{`ALTER TABLE persons ADD COLUMN vcard_projection_revision INTEGER NOT NULL DEFAULT 1`,
			"persons.vcard_projection_revision"},
		{`ALTER TABLE persons ADD COLUMN delivery_revision INTEGER NOT NULL DEFAULT 0`,
			"persons.delivery_revision"},
		{`ALTER TABLE persons ADD COLUMN display_name_source_name_id INTEGER`,
			"persons.display_name_source_name_id"},
		{`ALTER TABLE person_names ADD COLUMN source_resource_uid TEXT`, "person_names.source_resource_uid"},
		{`ALTER TABLE person_contact_points ADD COLUMN source_resource_uid TEXT`, "person_contact_points.source_resource_uid"},
		{`ALTER TABLE person_addresses ADD COLUMN source_resource_uid TEXT`, "person_addresses.source_resource_uid"},
		{`ALTER TABLE person_dates ADD COLUMN source_resource_uid TEXT`, "person_dates.source_resource_uid"},
		{`ALTER TABLE person_categories ADD COLUMN source_resource_uid TEXT`, "person_categories.source_resource_uid"},
		{`ALTER TABLE person_media ADD COLUMN source_resource_uid TEXT`, "person_media.source_resource_uid"},
		{`ALTER TABLE participant_contact_observations ADD COLUMN source_resource_uid TEXT`, "participant_contact_observations.source_resource_uid"},
		{`ALTER TABLE organization_names ADD COLUMN source_resource_uid TEXT`, "organization_names.source_resource_uid"},
		{`ALTER TABLE organization_identifiers ADD COLUMN source_resource_uid TEXT`, "organization_identifiers.source_resource_uid"},
		{`ALTER TABLE organization_addresses ADD COLUMN source_resource_uid TEXT`, "organization_addresses.source_resource_uid"},
		{`ALTER TABLE organization_contact_points ADD COLUMN source_resource_uid TEXT`, "organization_contact_points.source_resource_uid"},
		{`ALTER TABLE organization_categories ADD COLUMN source_resource_uid TEXT`, "organization_categories.source_resource_uid"},
		{`ALTER TABLE organization_media ADD COLUMN source_resource_uid TEXT`, "organization_media.source_resource_uid"},
		{`ALTER TABLE person_relationships ADD COLUMN source_resource_uid TEXT`, "person_relationships.source_resource_uid"},
		{`ALTER TABLE person_relationship_reviews ADD COLUMN source_resource_uid TEXT`, "person_relationship_reviews.source_resource_uid"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN targets_json TEXT`, "person_enrichment_attempts.targets_json"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN provider_started_at DATETIME`, "person_enrichment_attempts.provider_started_at"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN dispatch_authorized_at DATETIME`, "person_enrichment_attempts.dispatch_authorized_at"},
		{`ALTER TABLE person_enrichment_work ADD COLUMN has_fresh_trigger BOOLEAN NOT NULL DEFAULT FALSE`, "person_enrichment_work.has_fresh_trigger"},
		{`ALTER TABLE person_carddav_inference_state ADD COLUMN approved_vcard_version TEXT`, "person_carddav_inference_state.approved_vcard_version"},
	}
}

// DatabaseSize returns SQLite's logical main-database allocation:
// PRAGMA page_count multiplied by PRAGMA page_size. The query sees committed
// pages that still reside in WAL, while deliberately excluding WAL framing and
// SHM sidecar overhead. In-memory databases retain the historical 0 result.
func (d *SQLiteDialect) DatabaseSize(
	ctx context.Context,
	db *sql.DB,
	dbPath string,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if dbPath == "" || dbPath == ":memory:" || strings.Contains(dbPath, ":memory:") {
		return 0, nil
	}

	var pageCount int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("query SQLite page count: %w", err)
	}
	var pageSize int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("query SQLite page size: %w", err)
	}
	return pageCount * pageSize, nil
}

// InitConn is a no-op for SQLite — PRAGMAs are set via DSN parameters.
func (d *SQLiteDialect) InitConn(db *sql.DB) error { return nil }

// SchemaFiles returns the schema files to execute during InitSchema.
func (d *SQLiteDialect) SchemaFiles() []string {
	return []string{"schema.sql"}
}

// CheckpointWALPassive checkpoints in PASSIVE mode, which never waits on
// readers or writers. ctx also bounds waiting for a pooled connection, and
// frames it could not copy are reported as an error.
func (d *SQLiteDialect) CheckpointWALPassive(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, sqlitePassiveCheckpointTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire SQLite connection for passive WAL checkpoint: %w", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Warn("SQLite passive WAL checkpoint could not release connection", "error", err)
		}
	}()
	var busy, log, checkpointed int
	err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &log, &checkpointed)
	if err != nil {
		return fmt.Errorf("run SQLite passive WAL checkpoint: %w", err)
	}
	if log >= 0 && checkpointed < log {
		return fmt.Errorf("WAL checkpoint incomplete (log=%d, checkpointed=%d)", log, checkpointed)
	}
	return nil
}

// CheckpointWAL forces a WAL checkpoint using TRUNCATE mode.
func (d *SQLiteDialect) CheckpointWAL(db *sql.DB) error {
	return d.CheckpointWALContext(context.Background(), db)
}

// CheckpointWALContext forces a WAL checkpoint using TRUNCATE mode and honors
// ctx while waiting for SQLite's busy handler and while stepping the PRAGMA.
func (d *SQLiteDialect) CheckpointWALContext(ctx context.Context, db *sql.DB) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire SQLite connection for WAL checkpoint: %w", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Warn("SQLite WAL checkpoint could not release connection", "error", err)
		}
	}()
	var configuredBusyTimeout int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&configuredBusyTimeout); err != nil {
		return fmt.Errorf("read SQLite busy timeout for WAL checkpoint: %w", err)
	}
	limit := d.checkpointBusyLimit
	if limit <= 0 {
		limit = sqliteCheckpointBusyTimeout
	}
	busyTimeout := min(configuredBusyTimeout, limit.Milliseconds())
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline).Milliseconds()
		busyTimeout = min(busyTimeout, max(remaining, int64(0)))
	}
	// Restore this pooled connection even if the checkpoint or its context
	// fails, or a later unrelated query would inherit the shortened timeout.
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx),
			fmt.Sprintf("PRAGMA busy_timeout = %d", configuredBusyTimeout)); err != nil {
			slog.Warn("SQLite WAL checkpoint could not restore connection busy timeout",
				"configured_ms", configuredBusyTimeout, "error", err)
		}
	}()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", busyTimeout)); err != nil {
		return fmt.Errorf("bound SQLite busy timeout for WAL checkpoint: %w", err)
	}
	var busy, log, checkpointed int
	err = conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed)
	if err != nil {
		return err
	}
	if busy != 0 {
		return fmt.Errorf(
			"%w (log=%d, checkpointed=%d)", errWALCheckpointBusy, log, checkpointed,
		)
	}
	return nil
}

// SchemaStaleCheck returns the SQL to check whether the most recent migration column exists.
func (d *SQLiteDialect) SchemaStaleCheck() string {
	return "SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = 'embed_gen'"
}

// IsDuplicateColumnError returns true if the error is "duplicate column name" from ALTER TABLE.
func (d *SQLiteDialect) IsDuplicateColumnError(err error) bool {
	return isSQLiteError(err, "duplicate column name")
}

// IsConflictError returns true if the error is a UNIQUE constraint violation.
func (d *SQLiteDialect) IsConflictError(err error) bool {
	return isSQLiteError(err, "UNIQUE constraint failed")
}

// IsNoSuchTableError returns true if the error indicates a missing table.
func (d *SQLiteDialect) IsNoSuchTableError(err error) bool {
	return isSQLiteError(err, "no such table")
}

// IsNoSuchModuleError returns true if the error indicates a missing module (e.g., fts5).
func (d *SQLiteDialect) IsNoSuchModuleError(err error) bool {
	return isSQLiteError(err, "no such module: fts5")
}

// IsReturningError returns true if the error indicates RETURNING is not supported.
func (d *SQLiteDialect) IsReturningError(err error) bool {
	return isSQLiteError(err, "RETURNING")
}

// BeginExclusive opens a SQLite "BEGIN EXCLUSIVE" transaction on conn.
// In WAL mode this blocks concurrent writers while readers can proceed.
func (d *SQLiteDialect) BeginExclusive(ctx context.Context, conn *sql.Conn) error {
	_, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE")
	return err
}

// BeginWriteSQL returns "BEGIN IMMEDIATE" so the transaction reserves
// the SQLite writer lock at BEGIN, removing the snapshot-isolation race
// that lets two deferred transactions both read the pre-update value.
func (d *SQLiteDialect) BeginWriteSQL() string { return "BEGIN IMMEDIATE" }

// SelectForUpdate returns "" — SQLite has no FOR UPDATE; serialization
// comes from BEGIN IMMEDIATE.
func (d *SQLiteDialect) SelectForUpdate() string { return "" }

// RowWriterLockSQL returns a self-assign UPDATE on the row, which is how a
// deferred SQLite transaction reserves the writer lock before it reads.
func (d *SQLiteDialect) RowWriterLockSQL(table, column string) string {
	return "UPDATE " + table + " SET " + column + " = " + column + " WHERE id = ?"
}

// MaintenanceTimeoutResetSQL returns "" — SQLite has no statement_timeout,
// so Store.runMaintenance issues no reset statement and SQLite's
// transactional behavior is unchanged.
func (d *SQLiteDialect) MaintenanceTimeoutResetSQL() string { return "" }

// IsSerializationFailureError always returns false for SQLite. Only one write
// transaction runs at a time, so a locked row can never have been changed and
// committed by another transaction while this one held its snapshot — the
// condition PostgreSQL reports as SQLSTATE 40001 does not arise.
func (d *SQLiteDialect) IsSerializationFailureError(err error) bool { return false }

// IsFTSValueTooLargeError always returns false for SQLite: FTS5 has no
// per-value size limit analogous to PostgreSQL's tsvector "string is too long"
// (SQLSTATE 54000), so the backfill never has a row to skip on SQLite.
func (d *SQLiteDialect) IsFTSValueTooLargeError(err error) bool { return false }
