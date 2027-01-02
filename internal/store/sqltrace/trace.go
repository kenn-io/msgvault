// Package sqltrace records SQL timing and redacted argument shapes.
package sqltrace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"
)

// Options controls SQL logging.
type Options struct {
	// SlowMs sets the Info threshold in milliseconds. At ten times
	// that duration, queries log at Warn. Zero selects 100 ms.
	SlowMs int64

	// FullTrace makes every query emit an Info-level log line
	// (not just Debug). Use with care — generates one line per
	// query, which is enormous volume for anything non-trivial.
	FullTrace bool

	// MaxStmtChars truncates logged SQL at this many characters.
	// Zero defaults to 2000 so a slow query's WHERE /
	// GROUP BY / ORDER BY is not cut mid-clause, which made runaway
	// queries hard to identify from serve.log.
	MaxStmtChars int
}

// sqlLogDefaultMaxChars is the default statement-truncation budget. Large
// enough that most real queries log in full; runaway queries are the ones we
// most need to read whole.
const sqlLogDefaultMaxChars = 2000

// requestIDContextKey carries the API request id into the SQL logger so a
// "sql slow" line can be correlated with the "http request" line that issued
// it. The API layer sets the id with WithRequestID.
type requestIDContextKey struct{}

// WithRequestID returns a context carrying id for SQL-log correlation. A
// no-op when id is empty so callers need not branch.
func WithRequestID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDContextKey{}, id)
}

// RequestIDFromContext returns the request id stashed by WithRequestID, or "".
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDContextKey{}).(string)
	return id
}

// Package-level atomic config so every database handle in the
// process reads the same settings without passing options through
// every store.Open call. Atomics avoid a mutex on the hot path —
// these values are read for every query.
var (
	sqlLogSlowMs   atomic.Int64
	sqlLogFull     atomic.Bool
	sqlLogMaxChars atomic.Int64
)

func init() {
	sqlLogSlowMs.Store(100)
	sqlLogMaxChars.Store(sqlLogDefaultMaxChars)
}

// Configure sets the process-wide SQL logging behaviour.
// Call this after slog.SetDefault but before opening a Store.
func Configure(opts Options) {
	opts = opts.withDefaults()
	sqlLogSlowMs.Store(opts.SlowMs)
	sqlLogFull.Store(opts.FullTrace)
	sqlLogMaxChars.Store(int64(opts.MaxStmtChars))
}

func (o Options) withDefaults() Options {
	if o.SlowMs == 0 {
		o.SlowMs = 100
	}
	if o.MaxStmtChars == 0 {
		o.MaxStmtChars = sqlLogDefaultMaxChars
	}
	return o
}

type traceKey struct{}

// Trace keeps a query's log destination and settings through row iteration.
type Trace struct {
	Logger *slog.Logger
	opts   Options
	reqID  string
}

// WithLogger scopes SQL output to one operation on a shared store.
func WithLogger(ctx context.Context, logger *slog.Logger, opts Options) context.Context {
	return context.WithValue(ctx, traceKey{}, Trace{Logger: logger, opts: opts.withDefaults()})
}

func FromContext(ctx context.Context) Trace {
	t, ok := ctx.Value(traceKey{}).(Trace)
	if !ok {
		t.Logger = slog.Default()
		t.opts = Options{SlowMs: sqlLogSlowMs.Load(), FullTrace: sqlLogFull.Load(), MaxStmtChars: int(sqlLogMaxChars.Load())}
	}
	t.reqID = RequestIDFromContext(ctx)
	return t
}

// Commit records the duration of a successfully committed transaction.
func (t Trace) Commit(elapsed time.Duration) {
	// A tx crossing the slow threshold is a diagnostic, not a problem —
	// bulk syncs routinely commit 100ms+ batches — so it logs at Info and
	// only escalates to Warn at 10x the threshold, where something is
	// genuinely wrong (lock contention, an unindexed cascade).
	ms := elapsed.Milliseconds()
	switch slowMs := t.opts.SlowMs; {
	case slowMs > 0 && ms >= 10*slowMs:
		t.Logger.Warn("sql tx slow", "duration_ms", ms)
	case slowMs > 0 && ms >= slowMs:
		t.Logger.Info("sql tx slow", "duration_ms", ms)
	default:
		t.Logger.Debug("sql tx commit", "duration_ms", ms)
	}
}

// Query includes iteration time in the log for a successful query.
func Query(ctx context.Context, db interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, query string, args ...any) (*Rows, error) {
	trace := FromContext(ctx)
	start := time.Now()
	rows, err := db.QueryContext(ctx, query, args...) //nolint:rowserrcheck // caller owns rows.Err
	if err != nil {
		trace.Statement("query", query, args, err, time.Since(start))
		return nil, err
	}
	return &Rows{
		Rows:  rows,
		query: query,
		args:  args,
		trace: trace,
		start: start,
	}, nil
}

// Rows wraps *sql.Rows so the timing log emitted for a
// streaming query reflects total wall-clock time (prepare +
// scan), not just the time db.Query took to return. Without
// this wrapper, every duration_ms reported for a SELECT was
// effectively the cost of preparing the statement and reading
// the first row from the driver — typically sub-millisecond
// even when the full scan took hundreds of milliseconds.
//
// Rows embeds *sql.Rows so callers continue to use it
// like a raw *sql.Rows: Scan, Err, and Columns are satisfied
// by the embedded pointer. Next and Close are overridden:
//
//   - Next finalizes the timing log when iteration ends
//     (Next returns false), so duration_ms reflects scan
//     completion rather than whatever happens between the last
//     row and the deferred Close (count queries, batchPopulate,
//     etc).
//   - Close finalizes too, covering early returns where the
//     caller breaks out of the loop before exhausting rows.
//
// Both paths route through finalize, which is idempotent — only
// the first caller emits a log line.
type Rows struct {
	*sql.Rows

	query      string
	args       []any
	trace      Trace
	start      time.Time
	finalized  bool
	rowsErr    error
	rowsErrSet bool
}

// Next delegates to the embedded *sql.Rows but, on the first
// false return, runs the timing finalizer so duration_ms is
// captured at end-of-scan rather than at deferred Close. The
// caller's existing Close defer still fires; the finalizer
// guard makes that a no-op.
func (r *Rows) Next() bool {
	if r.Rows == nil {
		return false
	}
	if r.Rows.Next() {
		return true
	}
	r.rowsErr = r.Rows.Err()
	r.rowsErrSet = true
	r.finalize(r.rowsErr)
	return false
}

// Err returns the row error captured when iteration finished. Keeping that
// result avoids a second Rows.Err call racing the context-close goroutine.
func (r *Rows) Err() error {
	if r.rowsErrSet {
		return r.rowsErr
	}
	return r.Rows.Err()
}

// Close finalizes timing for the early-exit path (caller broke
// out of the Next loop) and always closes the underlying Rows.
// Repeated calls remain safe: finalize is idempotent and
// *sql.Rows.Close is documented to be safe to call multiple
// times.
func (r *Rows) Close() error {
	err := r.Rows.Close()
	if !r.rowsErrSet {
		r.rowsErr = r.Rows.Err()
		r.rowsErrSet = true
	}
	logErr := err
	if logErr == nil {
		logErr = r.rowsErr
	}
	r.finalize(logErr)
	return err
}

// finalize emits the timing log line exactly once. logErr comes from
// Rows.Close or Rows.Err so iteration failures are logged as "sql error"
// instead of as a successful query.
func (r *Rows) finalize(logErr error) {
	if r.finalized {
		return
	}
	r.finalized = true
	r.trace.Statement("query", r.query, r.args, logErr, time.Since(r.start))
}

// Statement is the explicit form that lets callers add extra
// structured attributes (used by Exec to report rows_affected).
//
// For slow statements and errors we attach a redacted shape
// summary of the bound args (type + length, no raw values) so
// the query is debuggable without persisting subjects, body
// excerpts, addresses, tokens, or other potentially sensitive
// values. Ordinary statements get only nargs.
func (t Trace) Statement(
	kind, query string, args []any,
	err error, elapsed time.Duration, extra ...slog.Attr,
) {
	ms := elapsed.Milliseconds()
	slowMs := t.opts.SlowMs
	fullTrace := t.opts.FullTrace
	// Most statements reach only the Debug case below. Formatting them when
	// Debug is off costs measurable CPU for a line nobody sees.
	if err == nil && !fullTrace && (slowMs <= 0 || ms < slowMs) &&
		!t.Logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	stmt := normalizeStmt(query, t.opts.MaxStmtChars)

	// Base attributes that are on every line.
	attrs := []any{
		"kind", kind,
		"stmt", stmt,
		"nargs", len(args),
		"duration_ms", ms,
	}
	// request_id ties a slow/failed query back to the "http request" line
	// that issued it (empty for background/non-request queries).
	if t.reqID != "" {
		attrs = append(attrs, "request_id", t.reqID)
	}
	for _, a := range extra {
		attrs = append(attrs, a)
	}

	switch {
	case err != nil:
		attrs = append(attrs, "error", err.Error())
		if errors.Is(err, context.Canceled) || isBenignMigrationError(err) {
			t.Logger.Debug("sql benign error", attrs...)
		} else {
			attrs = append(attrs, "args_shape", formatArgsShape(args))
			t.Logger.Warn("sql error", attrs...)
		}
	// Slow statements are diagnostics: Info at the threshold (routine
	// during bulk writes), Warn only at 10x where something is genuinely
	// wrong. Both carry the redacted args shape for debuggability.
	case slowMs > 0 && ms >= 10*slowMs:
		attrs = append(attrs, "args_shape", formatArgsShape(args))
		t.Logger.Warn("sql slow", attrs...)
	case slowMs > 0 && ms >= slowMs:
		attrs = append(attrs, "args_shape", formatArgsShape(args))
		t.Logger.Info("sql slow", attrs...)
	case fullTrace:
		t.Logger.Info("sql", attrs...)
	default:
		// Debug level: only visible when the handler is at
		// Debug (e.g. --verbose).
		t.Logger.Debug("sql", attrs...)
	}
}

// formatArgsShape renders bound parameters as a redacted shape
// summary — type plus, where meaningful, length — without ever
// emitting the raw value. Strings, []byte, and nil are shaped;
// numerics and bools are shown as their type name only. Lets a
// slow/failing query be diagnosed (placeholder count, a NULL
// bind in the wrong slot, an unexpectedly huge string) without
// persisting addresses, subjects, tokens, or message bodies.
func formatArgsShape(args []any) string {
	if len(args) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(args) * 12)
	b.WriteByte('[')
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		switch v := a.(type) {
		case nil:
			b.WriteString("nil")
		case string:
			fmt.Fprintf(&b, "string(len=%d)", utf8.RuneCountInString(v))
		case []byte:
			fmt.Fprintf(&b, "bytes(len=%d)", len(v))
		default:
			fmt.Fprintf(&b, "%T", v)
		}
	}
	b.WriteByte(']')
	return b.String()
}

// isBenignMigrationError returns true for SQLite errors that the
// store layer intentionally tolerates: idempotent ALTER TABLE
// migrations that re-run on every InitSchema (duplicate column),
// and optional FTS5 module missing in builds without the fts5
// tag. Matching on error substrings is pragmatic because those
// messages are stable across go-sqlite3 versions.
func isBenignMigrationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "duplicate column name") ||
		strings.Contains(msg, "no such module: fts5")
}

// normalizeStmt collapses whitespace in a SQL statement and
// truncates it to maxChars (measured in runes, not bytes, so
// multi-byte UTF-8 in literals or comments is never split).
// When truncation is needed it keeps roughly the first 60% and
// last 40% of the budget joined by " ... ", so the WHERE /
// GROUP BY / ORDER BY tail — usually the part that
// distinguishes one logged query from another — survives.
// Intended for human log reading; not for reconstructing the
// exact SQL.
func normalizeStmt(q string, maxChars int) string {
	// Fast path: if there's no whitespace to collapse AND the
	// statement is within budget (by rune count), skip the
	// allocation. utf8.RuneCountInString is O(n) on the bytes
	// but no allocation, same as strings.ContainsAny.
	if !strings.ContainsAny(q, "\n\t") &&
		(maxChars <= 0 || utf8.RuneCountInString(q) <= maxChars) {
		return strings.TrimSpace(q)
	}

	var b strings.Builder
	b.Grow(len(q))
	prevSpace := false
	for _, r := range q {
		switch r {
		case ' ', '\t', '\n', '\r':
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	s := strings.TrimSpace(b.String())
	if maxChars <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	const sep = " ... "
	// Refuse the head+tail split if the budget can't carry both
	// ends meaningfully; fall back to head-only truncation.
	if maxChars <= len(sep)+8 {
		return textcut.PrefixRunes(s, maxChars) + "..."
	}
	budget := maxChars - len(sep)
	headLen := budget * 6 / 10
	tailLen := budget - headLen
	return textcut.PrefixRunes(s, headLen) + sep + string(runes[len(runes)-tailLen:])
}
