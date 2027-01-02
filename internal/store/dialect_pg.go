package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // Register pgx driver for database/sql
	"go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store/dbschema"

	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/textfold"
)

// PostgreSQLDialect implements Dialect for PostgreSQL.
//
// The zero value is ready to use, and every method except ReadWatermarkBounds
// is stateless — callers outside Store that only want Rebind can go on
// constructing one per call. ReadWatermarkBounds remembers the last bound it
// computed while every backend in the database was visible to it, which is the
// floor it falls back to when pg_stat_activity starts redacting other roles'
// backends; the Store's single long-lived instance carries that across pages.
type PostgreSQLDialect struct {
	dbschema.PostgreSQLTriggers

	visibilityMu      sync.Mutex
	fullyVisibleAt    time.Time
	fullyVisibleBound time.Time
}

func (d *PostgreSQLDialect) DriverName() string { return postgresDriverName }

// Rebind converts ? placeholders to PostgreSQL $1, $2, ... numbered
// placeholders. Delegates to sqldialect so the query package's
// PostgreSQLQueryDialect.Rebind stays in lockstep.
func (d *PostgreSQLDialect) Rebind(query string) string {
	return sqldialect.RebindPostgreSQL(query)
}

func (d *PostgreSQLDialect) UnicodeLowerExpression(expr string) string {
	return "LOWER(" + expr + ")"
}

// FoldExpression calls the msgvault_fold SQL function installed at schema setup.
func (d *PostgreSQLDialect) FoldExpression(expr string) string {
	return "msgvault_fold(" + expr + ")"
}

const (
	pgApostropheTranslateFrom = `E'\u2019\u2018\u02bc\uff07'`
	pgApostropheTranslateTo   = `E'\x27\x27\x27\x27'`
)

var pgLatinAccentTranslation = sync.OnceValue(func() string {
	var from, to strings.Builder
	for _, span := range unicode.Latin.R16 {
		for r := rune(span.Lo); r <= rune(span.Hi); r += rune(span.Stride) {
			if folded := textfold.Fold(string(r)); folded != string(r) && utf8.RuneCountInString(folded) == 1 {
				from.WriteRune(r)
				to.WriteString(folded)
			}
		}
	}
	return "'" + from.String() + "', '" + to.String() + "'"
})

func postgresFoldFunctionSQL(encoding string, hasICU bool) string {
	var body string
	switch {
	case encoding != "UTF8":
		body = "lower(value)"
	case hasICU:
		body = `CASE WHEN octet_length(value) = char_length(value) THEN lower(value COLLATE "und-x-icu") COLLATE "default" ELSE translate(` + postgres.FoldBody("value") + ", " + pgApostropheTranslateFrom + ", " + pgApostropheTranslateTo + ") END"
	default:
		folded := "translate(regexp_replace(translate(lower(value), " + pgLatinAccentTranslation() + "), '([a-zß-ɏ])[\u0300-\u036f]+', E'\\\\1', 'g'), " + pgApostropheTranslateFrom + ", " + pgApostropheTranslateTo + ")"
		body = "CASE WHEN octet_length(value) = char_length(value) THEN lower(value) ELSE " + folded + " END"
	}
	return "CREATE OR REPLACE FUNCTION msgvault_fold(value text) RETURNS text LANGUAGE sql IMMUTABLE PARALLEL SAFE RETURN " + body
}

// EnsurePostgresFoldFunction installs msgvault_fold(text) on a PostgreSQL
// database, matching the database encoding and ICU support.
func EnsurePostgresFoldFunction(ctx context.Context, db *sql.DB) error {
	var encoding string
	var hasICU bool
	if err := db.QueryRowContext(ctx, `SELECT getdatabaseencoding(), EXISTS (SELECT 1 FROM pg_collation WHERE collname = 'und-x-icu')`).Scan(&encoding, &hasICU); err != nil {
		return fmt.Errorf("inspect PostgreSQL text folding support: %w", err)
	}
	if _, err := db.ExecContext(ctx, postgresFoldFunctionSQL(encoding, hasICU)); err != nil {
		return fmt.Errorf("install PostgreSQL msgvault_fold function: %w", err)
	}
	return nil
}

func (d *PostgreSQLDialect) BlobPrefixSQL(column string) string {
	return "SUBSTRING(" + column + " FROM 1 FOR ?)"
}

// Now returns the PostgreSQL expression for the current timestamp.
func (d *PostgreSQLDialect) Now() string { return "NOW()" }

// TimestampParam returns t unchanged (as UTC): PostgreSQL's TIMESTAMPTZ
// compares natively and needs no textual reformatting.
func (d *PostgreSQLDialect) TimestampParam(t time.Time) any { return t.UTC() }

// pgWatermarkBoundsQuery reads the change feed's clock and commit bound in one
// round trip.
//
// The bound is the oldest transaction start among the backends that hold a
// write lock on THIS database's `messages`, floored by this statement's own
// transaction start. Correctness rests on three facts about PostgreSQL:
//
//   - A statement that modifies rows takes ROW EXCLUSIVE on its target
//     relation, and holds it to end of transaction. It takes it before it
//     touches a row, so before the trigger evaluates clock_timestamp(). Any
//     transaction that has stamped a watermark is therefore in pg_locks here,
//     including one that reached `messages` only through the message_bodies
//     trigger — that trigger's UPDATE locks `messages` too.
//
//   - A backend publishes xact_start into shared memory when its transaction
//     begins, before any statement of that transaction can run. So a row
//     stamped by transaction X at instant S has X's xact_start visible here at
//     every instant after S, and xact_start <= S. Anything that could still
//     commit therefore sits at or above MIN(xact_start), and a page bounded
//     strictly below it cannot skip over it. Autocommit statements are covered:
//     PostgreSQL wraps each in an implicit transaction with its own xact_start.
//
//   - transaction_timestamp() closes the race in the other direction. A
//     transaction that takes the lock AFTER this read cannot appear in it, but
//     it also cannot stamp anything at or below this statement's own start.
//     clock_timestamp() would not do: it advances past the read and would leave
//     a sliver of time uncovered.
//
// The lock scope is what keeps the bound from being a database-wide stall
// signal. Filtering only on "is in a transaction" would let a connection that
// has nothing to do with `messages` — an idle-in-transaction reporting session,
// a batch writing some other table — freeze the feed for everyone. Read locks
// are excluded by mode for the same reason: a long-running SELECT on `messages`
// holds ACCESS SHARE and cannot produce a watermark. So is autovacuum, which
// takes SHARE UPDATE EXCLUSIVE and never rewrites the column. What remains are
// the modes a row write or a table rewrite actually holds.
//
// to_regclass rather than a cast so a database without the table yields NULL
// instead of an error; the COALESCE then degrades to this transaction's start
// rather than to NULL, which the keyset predicate would silently read as "no
// rows". The lock's relation OID is resolved through the session's search_path,
// so the bound is scoped to the schema this connection actually writes.
//
// THE QUERY MUST NOT FAIL OPEN. Every filter above narrows the set of
// transactions that hold the bound back, so a filter that stops matching does
// not raise an error — it silently returns the clock, which is the broken
// bound this whole mechanism exists to replace. Two ways that can happen are
// checked in Go rather than left to the SQL:
//
//   - to_regclass returns NULL if `messages` cannot be resolved on the
//     session's search_path. The query then joins against NULL, matches
//     nothing, and every uncommitted write becomes invisible to the bound. The
//     last two output columns exist so ReadWatermarkBounds can refuse instead.
//
//   - pg_stat_activity REDACTS xact_start, state and backend_type (they read
//     as NULL) for backends belonging to other roles, unless the reading role
//     is a superuser or a member of pg_read_all_stats — verified against
//     PostgreSQL 17. A redacted backend cannot hold the bound back, so a write
//     made by a different role could be lost exactly as it was before this
//     bound existed. The count of redacted backends THAT COULD BE HOLDING A
//     STAMP is returned so the bound can be capped at the last instant every
//     such backend was visible; see visibilityFloor. msgvault connects with one
//     role, so in an ordinary deployment the count is zero and nothing is
//     capped.
//
// The redaction count carries the same lock scope as the bound itself, and for
// the same reason. The two are halves of one partition: every backend in this
// database holding a write lock on `messages` is either visible, in which case
// the bound already accounts for it through its xact_start, or redacted, in
// which case it is counted here. A backend that is in neither set — a pooled
// connection sitting idle, a long SELECT holding ACCESS SHARE, autovacuum doing
// its routine SHARE UPDATE EXCLUSIVE work, a session writing some other table —
// cannot have stamped a watermark on `messages`, so it belongs in neither.
// Counting it anyway (which an unscoped count does) freezes the feed for
// everyone until that backend TERMINATES, which behind a connection pool is
// never; docs/api-server.md promises exactly the opposite.
//
// Each predicate in the count fails in a known direction:
//
//   - a.backend_type IS NULL is the redaction test. If a backend stops looking
//     redacted while its xact_start is still hidden it drops out of both halves
//     and the count fails OPEN. It cannot: the same privilege check nulls all
//     three columns together, so backend_type is visible exactly when
//     xact_start is.
//   - a.datname = current_database() and the l.relation / l.mode scope narrow
//     the count, so each of them fails OPEN if it stops matching. That is why
//     they are the SAME predicates the bound uses rather than a second,
//     independently-drifting spelling: a scope that narrowed here but not there
//     would leave a writer in neither half, which is silent row loss. pg_locks
//     is not redacted for other roles' backends (verified on PostgreSQL 17), so
//     the lock half of the join sees a foreign writer in full.
//   - No l.granted filter. An ungranted lock request cannot have stamped
//     anything yet, so filtering on it would be sound, but omitting it can only
//     over-count, and over-counting fails CLOSED — a visible stall rather than
//     a silent loss.
//
// One residual is known and not covered: a PREPARED transaction holds its locks
// with pg_locks.pid NULL, so the join drops it from both halves. It needs
// max_prepared_transactions > 0, which is off by default and which msgvault
// never uses. What that costs a consumer is written up with the feed's other
// exceptions in docs/api-server.md, rather than restated here.
const pgWriteLockModes = `('RowExclusiveLock', 'ShareRowExclusiveLock', ` +
	`'ExclusiveLock', 'AccessExclusiveLock')`

const pgContentCommitBoundSQL = `LEAST(transaction_timestamp(),
	             COALESCE((SELECT MIN(a.xact_start)
	                       FROM pg_stat_activity a
	                       JOIN pg_locks l ON l.pid = a.pid
	                       WHERE a.datname = current_database()
	                         AND a.xact_start IS NOT NULL
	                         AND l.relation = to_regclass('messages')
	                         AND l.mode IN ` + pgWriteLockModes + `),
	                      transaction_timestamp()))`

const pgRedactedMessageWritersSQL = `(SELECT count(*)
	          FROM pg_stat_activity a
	          JOIN pg_locks l ON l.pid = a.pid
	          WHERE a.datname = current_database()
	            AND a.backend_type IS NULL
	            AND l.relation = to_regclass('messages')
	            AND l.mode IN ` + pgWriteLockModes + `)`

const pgWatermarkBoundsQuery = `
	SELECT clock_timestamp(),
	       transaction_timestamp(),
	       ` + pgContentCommitBoundSQL + `,
	       to_regclass('messages') IS NOT NULL,
	       ` + pgRedactedMessageWritersSQL

// ReadWatermarkBounds implements Dialect. See pgWatermarkBoundsQuery for why
// the bound is what it is.
func (d *PostgreSQLDialect) ReadWatermarkBounds(
	ctx context.Context, db *sql.DB,
) (WatermarkBounds, error) {
	var now, statementStart, bound time.Time
	var messagesResolved bool
	var redacted int
	if err := db.QueryRowContext(ctx, pgWatermarkBoundsQuery).Scan(
		&now, &statementStart, &bound, &messagesResolved, &redacted,
	); err != nil {
		return WatermarkBounds{}, fmt.Errorf("read change-feed watermark bounds: %w", err)
	}
	if !messagesResolved {
		return WatermarkBounds{}, errors.New(
			"read change-feed watermark bounds: `messages` does not resolve on this " +
				"connection's search_path, so the bound cannot see which transactions " +
				"are still writing to it")
	}
	floored, err := d.visibilityFloor(bound.UTC(), statementStart.UTC(), redacted)
	if err != nil {
		return WatermarkBounds{}, err
	}
	return WatermarkBounds{Now: now.UTC(), CommitBound: floored}, nil
}

// visibilityFloor caps the bound at the last one computed while every backend
// in the database was visible.
//
// A bound that was safe once is safe forever — it asserts that everything
// stamped below it had already committed, and committed does not un-commit. So
// when pg_stat_activity starts redacting backends, falling back to the last
// bound taken with full visibility is sound: a backend this role cannot see
// belongs to another role, so it connected on a connection that did not exist
// when full visibility last held, and every stamp it makes is above that
// instant.
//
// The cost is the same one the whole design trades in: the feed stops
// advancing, visibly, instead of quietly resuming the old data loss. In an
// ordinary msgvault deployment redacted is zero on every call and this returns
// its argument unchanged.
//
// When there is no floor to fall back to — a process that has never once read
// the bound while every writer of `messages` was visible, which is what a
// server restarted during a foreign role's open write transaction looks like —
// there is no safe answer at all, and this REFUSES. Returning the unfloored
// bound instead would step the consumer's cursor over the invisible writer's
// stamped-but-uncommitted change and never come back to it: permanent row loss,
// reached by a filter matching nothing rather than by a decision. It is the
// same call ReadWatermarkBounds already makes when `messages` cannot be
// resolved, and it heals by itself the moment the foreign transaction ends.
func (d *PostgreSQLDialect) visibilityFloor(
	bound, statementStart time.Time, redacted int,
) (time.Time, error) {
	d.visibilityMu.Lock()
	defer d.visibilityMu.Unlock()
	if redacted == 0 {
		// Recorded only if this reading is NEWER than the one already held.
		// Concurrent pages read the bound at once and finish in whatever order
		// the pool gives them, so without the comparison a reading that started
		// first and finished last would overwrite a newer one and move the floor
		// backwards — and the next redacted reading would publish a
		// complete_through the feed had already passed. Each reading carries the
		// instant its own transaction started, which is when it was taken, so
		// that is what they are ordered by. A lower floor is never unsafe (a
		// bound safe once is safe forever, see below); it is just stale, and
		// making the published bound regress for no reason is not something to
		// leave to timing.
		if statementStart.After(d.fullyVisibleAt) {
			d.fullyVisibleBound = bound
			d.fullyVisibleAt = statementStart
		}
		return bound, nil
	}
	if bound.Before(d.fullyVisibleBound) {
		// The live bound is already the tighter of the two: a writer this role
		// CAN see is holding it below the floor, so there is nothing to cap.
		return bound, nil
	}
	if d.fullyVisibleAt.IsZero() {
		return time.Time{}, fmt.Errorf(
			"read change-feed watermark bounds: %d connection(s) belonging to another "+
				"PostgreSQL role are writing to `messages`, this role cannot see when "+
				"their transactions began, and no earlier reading was taken while every "+
				"writer was visible — so this page has no bound it can trust and serving "+
				"it would skip their changes. It clears on its own when those "+
				"transactions end; to stop it recurring, grant the role msgvault "+
				"connects as membership of pg_read_all_stats", redacted)
	}
	return d.fullyVisibleBound, nil
}

// BoolTrueExpr returns the bare column name. PostgreSQL has a real BOOLEAN
// type and rejects integer comparisons (`col = 1`) against boolean columns.
func (d *PostgreSQLDialect) BoolTrueExpr(col string) string { return col }

// RFC822CanonicalIDExpr strips one clean angle-bracket pair from a stored
// Message-ID. PostgreSQL TEXT cannot contain embedded NUL bytes, so its native
// character-oriented LENGTH and SUBSTR semantics are sufficient.
func (d *PostgreSQLDialect) RFC822CanonicalIDExpr(col string) string {
	return fmt.Sprintf(`CASE
		WHEN LENGTH(%[1]s) > 2
		 AND SUBSTR(%[1]s, 1, 1) = '<'
		 AND SUBSTR(%[1]s, LENGTH(%[1]s), 1) = '>'
		 AND SUBSTR(%[1]s, 2, 1) NOT IN ('<', '>', ' ')
		 AND SUBSTR(%[1]s, LENGTH(%[1]s) - 1, 1) NOT IN ('<', '>', ' ')
			THEN SUBSTR(%[1]s, 2, LENGTH(%[1]s) - 2)
			ELSE %[1]s
	END`, col)
}

// RFC822CanonicalIDIndexDefinition defines the composite expression index over
// canonical Message-ID and source. A bare CASE is not valid PostgreSQL index
// syntax, so the expression has its required extra parenthesis pair. The
// functions in the expression are immutable and therefore indexable.
func (d *PostgreSQLDialect) RFC822CanonicalIDIndexDefinition() string {
	return fmt.Sprintf(
		"ON messages((%s), source_id)",
		d.RFC822CanonicalIDExpr("rfc822_message_id"),
	)
}

// JSONBindExpr returns "?::JSONB" — PG won't implicit-cast text to JSONB,
// so a bare placeholder bound to a Go string raises a column-type
// mismatch on the sources.sync_config write path.
func (d *PostgreSQLDialect) JSONBindExpr() string { return "?::JSONB" }

func (d *PostgreSQLDialect) JSONTextBindExpr() string { return "?::JSON" }

func (d *PostgreSQLDialect) JSONIsDistinctExpr(col string) string {
	return col + " IS DISTINCT FROM ?::JSONB"
}

// BuildFTSArg builds unordered candidates whose final pieces match prefixes.
func (d *PostgreSQLDialect) BuildFTSArg(terms []string) string {
	return sqldialect.TSQuery(terms, "", " & ")
}

// FTSExcludeClause returns NULL-safe NOT predicates for each excluded text term.
func (d *PostgreSQLDialect) FTSExcludeClause(terms []string) (string, []any) {
	var args []any
	clauses := sqldialect.PostgreSQLSearchExcludeClauses(terms, false, func(v any) string {
		args = append(args, v)
		return "?"
	})
	if len(clauses) == 0 {
		return "", nil
	}
	return strings.Join(clauses, " AND "), args
}

// InsertOrIgnore rewrites INSERT OR IGNORE INTO to INSERT INTO and appends
// " ON CONFLICT DO NOTHING" for complete statements. A statement is treated
// as a prefix (caller will append VALUES tuples + InsertOrIgnoreSuffix) only
// when it ends with the bare "VALUES" keyword; otherwise the rewrite assumes
// the input is a complete statement (VALUES-tuple, INSERT...SELECT, etc.)
// and appends the conflict clause.
func (d *PostgreSQLDialect) InsertOrIgnore(sql string) string {
	s := strings.Replace(sql, "INSERT OR IGNORE INTO", "INSERT INTO", 1)
	trimmed := strings.TrimRight(s, " \t\n\r")
	if strings.HasSuffix(strings.ToUpper(trimmed), "VALUES") {
		return s
	}
	return trimmed + " ON CONFLICT DO NOTHING"
}

// InsertOrIgnorePrefix strips "OR IGNORE" from a chunked insert prefix —
// PostgreSQL's conflict clause is appended by InsertOrIgnoreSuffix instead.
// The input must end with "VALUES " (prefix form used by insertInChunks).
func (d *PostgreSQLDialect) InsertOrIgnorePrefix(sql string) string {
	return strings.Replace(sql, "INSERT OR IGNORE INTO", "INSERT INTO", 1)
}

// InsertOrIgnoreSuffix returns the PostgreSQL suffix for conflict-ignoring batch inserts.
func (d *PostgreSQLDialect) InsertOrIgnoreSuffix() string {
	return " ON CONFLICT DO NOTHING"
}

// maxFTSBodyChars bounds the message-body text fed to to_tsvector. PostgreSQL
// imposes a hard 1MB (1048575 bytes) limit on a single tsvector value and
// errors with SQLSTATE 54000 ("string is too long for tsvector") when a
// document exceeds it.
//
// IMPORTANT — this is a HEURISTIC, not a guarantee. PostgreSQL's tsvector limit
// is on the packed lexeme+position bytes, NOT on the character count of the
// input. A character cap therefore CANNOT bound the resulting tsvector size for
// adversarial or multibyte input: a body of ~600000 distinct 2-byte multibyte
// tokens packs ~1.2MB of lexeme bytes and still trips SQLSTATE 54000 (verified
// empirically). The 600000-char cap makes the error unlikely for typical
// (mostly-ASCII, repetitive) bodies, but does not make it impossible.
//
// Dense tokens can still exceed the limit. Atomic message persistence, email
// repair and backfill mark recognized overflows unsearchable; direct indexing
// entries propagate the error.
const maxFTSBodyChars = 600000

// maxFTSBodyBytes bounds each input before PostgreSQL builds the vector.
const maxFTSBodyBytes = 700000

// truncateBytesRuneSafe returns s truncated to at most maxFTSBodyBytes bytes
// without splitting a multibyte UTF-8 rune. If s already fits it is returned
// unchanged.

// FTSUpsert updates the tsvector column on messages for a single message.
// PostgreSQL stores the FTS index inline on `messages.search_fts`, so there
// is no separate virtual table — the operation is an UPDATE, not an INSERT.
//
// All five inputs are bounded by bytes and characters in Go. Dense distinct
// tokens can still exceed PostgreSQL limits; upsertFTSOrUnsearchable handles
// that case.
func (d *PostgreSQLDialect) FTSUpsert(q querier, doc FTSDoc) error {
	if !doc.voiceLoaded {
		if err := q.QueryRow(`SELECT `+voiceSearchSQL(true, "$1"), doc.MessageID).Scan(&doc.voice); err != nil {
			return err
		}
	}
	vector, args := pgFTSVector(doc)
	_, err := q.Exec(
		`UPDATE messages SET search_fts = v.vector, search_fts_fields = $8::text[],
			indexing_version = `+strconv.Itoa(CurrentFTSIndexingVersion)+`
		FROM (SELECT `+vector+` AS vector) v WHERE id = $1`,
		args...,
	)
	return err
}

// FTSMatches compares the stored tsvector with the one FTSUpsert would write.
func (d *PostgreSQLDialect) FTSMatches(q querier, doc FTSDoc) (bool, error) {
	if !doc.voiceLoaded {
		if err := q.QueryRow(`SELECT `+voiceSearchSQL(true, "$1"), doc.MessageID).Scan(&doc.voice); err != nil {
			return false, err
		}
	}
	vector, args := pgFTSVector(doc)
	var matches bool
	err := q.QueryRow(
		`SELECT COALESCE(search_fts = v.vector
			AND search_fts_fields IS NOT DISTINCT FROM $8::text[]
			AND indexing_version = `+strconv.Itoa(CurrentFTSIndexingVersion)+`, FALSE)
		FROM messages, (SELECT `+vector+` AS vector) v WHERE id = $1`,
		args...,
	).Scan(&matches)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return matches, err
}

// pgFTSVector returns the bounded tsvector expression for doc and its
// arguments, with $1 bound to doc.MessageID. The punctuation lexeme inserts
// a position between fields and cannot appear in a normalized search term.
func pgFTSVector(doc FTSDoc) (string, []any) {
	doc, fields := preparePostgresFTSDoc(doc)
	vector := pgFTSVectorFields("$2", "$3", "$4", "$5", "$6", "$7")
	return vector, []any{doc.MessageID, doc.Subject, doc.Body, doc.FromAddr, doc.ToAddrs, doc.CcAddrs, doc.voice, fields}
}

func preparePostgresFTSDoc(doc FTSDoc) (FTSDoc, []string) {
	prepare := func(s string) string {
		s = textcut.PrefixBytes(s, maxFTSBodyBytes)
		s = textcut.PrefixRunes(s, maxFTSBodyChars)
		s = sqldialect.CanonicalFTSText(s)
		return textcut.PrefixBytes(s, maxFTSBodyBytes)
	}
	doc.Subject = prepare(doc.Subject)
	doc.Body = prepare(doc.Body)
	doc.FromAddr = prepare(doc.FromAddr)
	doc.ToAddrs = prepare(doc.ToAddrs)
	doc.CcAddrs = prepare(doc.CcAddrs)
	doc.voice = prepare(doc.voice)
	// Reaching 256 occurrences of even a single-byte token separated by spaces
	// requires at least 511 bytes across the indexed fields.
	if len(doc.Subject)+len(doc.FromAddr)+len(doc.ToAddrs)+len(doc.CcAddrs)+len(doc.Body)+len(doc.voice) < 511 {
		return doc, nil
	}
	fields := []string{doc.Subject, doc.FromAddr, doc.ToAddrs, doc.CcAddrs, doc.Body, doc.voice}
	counts := make(map[string]int)
	positions := 5 // Separator lexemes between the six fields.
	saturated := false
	for _, field := range fields {
		for token := range strings.FieldsSeq(field) {
			positions++
			counts[token]++
			// Stay one position below PostgreSQL's 256-position cap per lexeme.
			if positions > 16000 || counts[token] > 255 {
				saturated = true
				break
			}
		}
		if saturated {
			break
		}
	}
	if !saturated {
		return doc, nil
	}
	return doc, fields
}

func pgFTSVectorFields(subject, body, sender, to, cc, voice string) string {
	return `setweight(to_tsvector('simple', COALESCE(` + subject + `, '')), 'A') || '''!'':1'::tsvector ||
			setweight(to_tsvector('simple', COALESCE(` + sender + `, '')), 'B') || '''!'':1'::tsvector ||
			setweight(to_tsvector('simple', COALESCE(` + to + `, '')), 'C') || '''!'':1'::tsvector ||
			setweight(to_tsvector('simple', COALESCE(` + cc + `, '')), 'C') || '''!'':1'::tsvector ||
			setweight(to_tsvector('simple', COALESCE(` + body + `, '')), 'D') || '''!'':1'::tsvector ||
			setweight(to_tsvector('simple', COALESCE(` + voice + `, '')), 'C')`
}

// FTSSearchClause returns SQL fragments for tsvector full-text search.
// PostgreSQL stores the tsvector on the messages table — no JOIN needed.
// Rank uses BuildFTSArg's candidate query, binding the argument a second time.
func (d *PostgreSQLDialect) FTSSearchClause(rowIDs bool, terms []string) (join, where, orderBy string, orderArgCount int) {
	return "",
		sqldialect.PostgreSQLSearchPredicate("?", terms),
		"-ts_rank(ARRAY[0.1, 0.1, 0.4, 1.0]::real[], m.search_fts, to_tsquery('simple', ?))",
		1
}

// FTSDeleteSQL returns the SQL to clear tsvector data for messages belonging to a source.
func (d *PostgreSQLDialect) FTSDeleteSQL() string {
	return `UPDATE messages SET search_fts = NULL, search_fts_fields = NULL WHERE source_id = $1`
}

func (d *PostgreSQLDialect) InvalidateFTSForMessage(q querier, messageID int64) error {
	_, err := q.Exec(
		"UPDATE messages SET search_fts = NULL, search_fts_fields = NULL, indexing_version = NULL WHERE id = $1",
		messageID,
	)
	return err
}

// FTSBackfillBatchSQL selects the rows to normalize and index in Go.
func (d *PostgreSQLDialect) FTSBackfillBatchSQL() string {
	return `SELECT id FROM messages WHERE id >= ? AND id < ?`
}

func (d *PostgreSQLDialect) FTSBackfillMissingBatchSQL(_ context.Context, _ *sql.DB) (string, error) {
	return d.FTSBackfillBatchSQL() + " AND " + postgresFTSStalePredicate(""), nil
}

func postgresFTSStalePredicate(prefix string) string {
	return fmt.Sprintf("(%ssearch_fts IS NULL OR %sindexing_version IS DISTINCT FROM %d)", prefix, prefix, CurrentFTSIndexingVersion)
}

// FTSAvailable reports whether tsvector search is available.
// PostgreSQL always supports tsvector — check that the column exists.
func (d *PostgreSQLDialect) FTSAvailable(ctx context.Context, db SQLReader) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, postgresColumnExistsSQL("messages", "search_fts")).Scan(&count)
	if err != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return err == nil && count > 0, nil
}

func postgresFTSNeedsBackfillSQL() string {
	return "SELECT EXISTS (SELECT 1 FROM messages WHERE " + postgresFTSStalePredicate("") + ")"
}

// FTSNeedsBackfill reports whether the tsvector column needs population or
// uses a different field-weight layout. It finds missing vectors and differing
// versions, so interrupted backfills remain visible.
//
// Uses EXISTS rather than COUNT(*): a GIN index on search_fts cannot serve an
// `IS NULL` predicate, so COUNT(*) was a full sequential scan of every message
// on each startup. EXISTS short-circuits at the first NULL row. The versioned
// partial btree index created by EnsureFTSIndex makes even the false
// case index-served and self-pruning as backfill completes.
func (d *PostgreSQLDialect) FTSNeedsBackfill(db *sql.DB) bool {
	needs, _ := d.FTSNeedsBackfillContext(context.Background(), db)
	return needs
}
func (d *PostgreSQLDialect) FTSNeedsBackfillContext(ctx context.Context, db *sql.DB) (bool, error) {
	var exists bool
	if err := ReadDBContext(ctx, db).QueryRowContext(ctx,
		postgresFTSNeedsBackfillSQL(),
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("probe FTS completeness: %w", err)
	}
	return exists, nil
}

// FTSNeedsBackfillQuick uses the same exact EXISTS probe as FTSNeedsBackfill:
// the versioned stale-row index makes it as cheap as any approximation would
// be, while QueryRowContext lets foreground callers cancel connection waits.
func (d *PostgreSQLDialect) FTSNeedsBackfillQuick(ctx context.Context, db *sql.DB) bool {
	var exists bool
	if err := db.QueryRowContext(
		ctx,
		postgresFTSNeedsBackfillSQL(),
	).Scan(&exists); err != nil {
		return false
	}
	return exists
}

// SchemaFTS returns "" for PostgreSQL — the tsvector column is part of the
// main schema_pg.sql, not a separate file.
func (d *PostgreSQLDialect) SchemaFTS() string {
	return ""
}

// FTSRebuildSchema clears every tsvector and recreates the GIN index
// so the caller's backfill can repopulate from scratch. The DROP +
// CREATE INDEX pair is the PG analogue of SQLite's DROP-and-recreate
// of the messages_fts virtual table; it covers a malformed index just
// as the SQLite path covers a malformed shadow table.
//
// Runs on the querier so RebuildFTS can route it through the maintenance
// transaction: the full-table reset of search fields and
// GIN rebuild over a populated table can exceed the pool-wide 30s
// statement_timeout on a large archive (finding S1).
func (d *PostgreSQLDialect) FTSRebuildSchema(ctx context.Context, q contextQuerier) error {
	if _, err := q.ExecContext(ctx, "DROP INDEX IF EXISTS messages_search_fts_idx"); err != nil {
		return fmt.Errorf("drop messages_search_fts_idx: %w", err)
	}
	if _, err := q.ExecContext(ctx, "UPDATE messages SET search_fts = NULL, search_fts_fields = NULL"); err != nil {
		return fmt.Errorf("clear search_fts: %w", err)
	}
	if _, err := q.ExecContext(ctx,
		"CREATE INDEX IF NOT EXISTS messages_search_fts_idx ON messages USING GIN (search_fts)",
	); err != nil {
		return fmt.Errorf("create messages_search_fts_idx: %w", err)
	}
	return nil
}

// LegacyColumnMigrations returns the ALTER TABLE ADD COLUMN statements that
// bring older PostgreSQL databases up to the current schema. PostgreSQL has
// supported `ADD COLUMN IF NOT EXISTS` since 9.6, so each statement is
// idempotent on its own; IsDuplicateColumnError remains as a safety net.
// Types are translated from the SQLite list:
//
//	INTEGER (id ref) → BIGINT, INTEGER (counter) → INTEGER,
//	TEXT → TEXT, DATETIME → TIMESTAMPTZ, JSON → JSONB.
func (d *PostgreSQLDialect) LegacyColumnMigrations() []ColumnMigration {
	return []ColumnMigration{
		{`ALTER TABLE meeting_details ADD COLUMN IF NOT EXISTS link_key TEXT`, "meeting_details.link_key"},
		{`ALTER TABLE calendar_events ADD COLUMN IF NOT EXISTS ical_uid TEXT NOT NULL DEFAULT ''`, "calendar_events.ical_uid"},
		{`ALTER TABLE person_fact_decisions ADD COLUMN IF NOT EXISTS outcome TEXT`, "person_fact_decisions.outcome"},
		{`ALTER TABLE person_fact_evidence ADD COLUMN IF NOT EXISTS cited_message_id BIGINT`, "person_fact_evidence.cited_message_id"},
		{`ALTER TABLE carddav_sync_runs ADD COLUMN IF NOT EXISTS binding_conflicts BIGINT CHECK (binding_conflicts IS NULL OR binding_conflicts >= 0)`, "carddav_sync_runs.binding_conflicts"},
		{`ALTER TABLE person_participants ADD COLUMN IF NOT EXISTS match_owned BOOLEAN NOT NULL DEFAULT FALSE`, "person_participants.match_owned"},
		{`ALTER TABLE person_participants ADD COLUMN IF NOT EXISTS carddav_owned BOOLEAN NOT NULL DEFAULT FALSE`, "person_participants.carddav_owned"},
		{`ALTER TABLE carddav_resources ADD COLUMN IF NOT EXISTS owns_display_name BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_resources.owns_display_name"},
		{`ALTER TABLE carddav_resources ADD COLUMN IF NOT EXISTS locally_published BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_resources.locally_published"},
		{`ALTER TABLE person_match_judgment_cursor ADD COLUMN IF NOT EXISTS started_at_zero BOOLEAN NOT NULL DEFAULT FALSE`, "person_match_judgment_cursor.started_at_zero"},
		{`ALTER TABLE carddav_publications ADD COLUMN IF NOT EXISTS outgoing_envelope_metadata BYTEA`, "carddav_publications.outgoing_envelope_metadata"},
		{`ALTER TABLE carddav_publications ADD COLUMN IF NOT EXISTS approved_body_sha256 TEXT`, "carddav_publications.approved_body_sha256"},
		{`ALTER TABLE carddav_publications ADD COLUMN IF NOT EXISTS approved_inference_revision BIGINT`, "carddav_publications.approved_inference_revision"},
		{`ALTER TABLE carddav_publications ADD COLUMN IF NOT EXISTS approved_mutation_revision BIGINT`, "carddav_publications.approved_mutation_revision"},
		{`ALTER TABLE person_sweep_cursors ADD COLUMN IF NOT EXISTS backstop_upper_key TEXT NOT NULL DEFAULT ''`, "person_sweep_cursors.backstop_upper_key"},
		{`ALTER TABLE person_sweep_cursors ADD COLUMN IF NOT EXISTS backstop_after_key TEXT NOT NULL DEFAULT ''`, "person_sweep_cursors.backstop_after_key"},
		{`ALTER TABLE carddav_address_books ADD COLUMN IF NOT EXISTS chat_handles BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_address_books.chat_handles"},
		{`ALTER TABLE carddav_address_books ADD COLUMN IF NOT EXISTS publish_policy TEXT NOT NULL DEFAULT 'manual'`, "carddav_address_books.publish_policy"},
		{`ALTER TABLE carddav_address_books ADD COLUMN IF NOT EXISTS needs_full_reconcile BOOLEAN NOT NULL DEFAULT FALSE`, "carddav_address_books.needs_full_reconcile"},
		{`ALTER TABLE carddav_address_books ADD COLUMN IF NOT EXISTS sync_token TEXT NOT NULL DEFAULT ''`, "carddav_address_books.sync_token"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS review_revision BIGINT NOT NULL DEFAULT 1`, "carddav_conflicts.review_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS local_inference_revision BIGINT`, "carddav_conflicts.local_inference_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS approved_local_body_sha256 TEXT`, "carddav_conflicts.approved_local_body_sha256"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS approved_local_inference_revision BIGINT`, "carddav_conflicts.approved_local_inference_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS approved_conflict_revision BIGINT`, "carddav_conflicts.approved_conflict_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS local_envelope_metadata BYTEA`, "carddav_conflicts.local_envelope_metadata"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS local_mutation_intent BYTEA`, "carddav_conflicts.local_mutation_intent"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS pending_operation TEXT CHECK (pending_operation IN ('delete'))`, "carddav_conflicts.pending_operation"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS connection_generation BIGINT`, "carddav_conflicts.connection_generation"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS book_sync_revision BIGINT`, "carddav_conflicts.book_sync_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS previous_mapping_revision BIGINT`, "carddav_conflicts.previous_mapping_revision"},
		{`ALTER TABLE carddav_conflicts ADD COLUMN IF NOT EXISTS pending_started_at TIMESTAMPTZ`, "carddav_conflicts.pending_started_at"},
		{`ALTER TABLE sources ADD COLUMN IF NOT EXISTS sync_config JSONB`, "sync_config"},
		{`ALTER TABLE sync_runs ADD COLUMN IF NOT EXISTS sync_type TEXT NOT NULL DEFAULT ''`, "sync_runs.sync_type"},
		{`ALTER TABLE sync_runs ADD COLUMN IF NOT EXISTS request_fingerprint TEXT`, "sync_runs.request_fingerprint"},
		{`ALTER TABLE sync_runs ADD COLUMN IF NOT EXISTS operation_id TEXT`, "sync_runs.operation_id"},
		{`ALTER TABLE imap_folder_state ADD COLUMN IF NOT EXISTS highest_modseq NUMERIC(20, 0) NOT NULL DEFAULT 0`, "imap_folder_state.highest_modseq"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS rfc822_message_id TEXT`, "rfc822_message_id"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS list_id TEXT`, "list_id"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS hidden_text_present BOOLEAN NOT NULL DEFAULT FALSE`, "hidden_text_present"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS account_address TEXT`, "account_address"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS account_path TEXT`, "account_path"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS email_linkage_outcome TEXT`, "email_linkage_outcome"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS draft_authored BOOLEAN NOT NULL DEFAULT FALSE`, "draft_authored"},
		{`ALTER TABLE sources ADD COLUMN IF NOT EXISTS oauth_app TEXT`, "oauth_app"},
		{`ALTER TABLE participants ADD COLUMN IF NOT EXISTS phone_number TEXT`, "phone_number"},
		{`ALTER TABLE participants ADD COLUMN IF NOT EXISTS canonical_id TEXT`, "canonical_id"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS sender_id BIGINT REFERENCES participants(id)`, "sender_id"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS source_is_from_me BOOLEAN`, "source_is_from_me"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS identity_is_from_me BOOLEAN NOT NULL DEFAULT FALSE`, "identity_is_from_me"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS message_type TEXT NOT NULL DEFAULT 'email'`, "message_type"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS attachment_count INTEGER DEFAULT 0`, "attachment_count"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS deleted_from_source_at TIMESTAMPTZ`, "deleted_from_source_at"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ`, "deleted_at"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS delete_batch_id TEXT`, "delete_batch_id"},
		{`ALTER TABLE conversations ADD COLUMN IF NOT EXISTS title TEXT`, "title"},
		{`ALTER TABLE conversations ADD COLUMN IF NOT EXISTS conversation_type TEXT NOT NULL DEFAULT 'email_thread'`, "conversation_type"},
		{`ALTER TABLE labels ADD COLUMN IF NOT EXISTS system_role TEXT`, "labels.system_role"},
		{`ALTER TABLE account_identities ADD COLUMN IF NOT EXISTS address_key TEXT NOT NULL DEFAULT ''`, "account_identities.address_key"},
		{`ALTER TABLE participant_identifiers ADD COLUMN IF NOT EXISTS service_id BIGINT REFERENCES communication_services(id) ON DELETE SET NULL`, "pi_service_id"},
		{`ALTER TABLE participant_identifiers ADD COLUMN IF NOT EXISTS scope_kind TEXT`, "pi_scope_kind"},
		{`ALTER TABLE participant_identifiers ADD COLUMN IF NOT EXISTS scope_value TEXT`, "pi_scope_value"},
		{postgresParticipantLinkIdentityMatchCandidateMigration, "participant_links.identity_match_candidate_id"},
		{postgresIdentityMatchObservationConflictOriginMigration, identityMatchObservationConflictOriginMigrationDesc},
		{postgresIdentityMatchCandidateSourcesMigration, personmerge.IdentityMatchCandidateSourcesTableName},
		{postgresIdentityMatchEvidenceSourcesMigration, personmerge.IdentityMatchEvidenceSourcesTableName},
		{postgresIdentityMatchPreConflictStateMigration, "identity_match_candidates.pre_conflict_state"},
		{postgresIdentityMatchApplicationPendingMigration, "identity_match_candidates.application_pending"},
		{`ALTER TABLE embedding_changes ADD COLUMN IF NOT EXISTS old_message_type TEXT`, "embedding_changes.old_message_type"},
		{`ALTER TABLE embedding_changes ADD COLUMN IF NOT EXISTS new_message_type TEXT`, "embedding_changes.new_message_type"},
		{`ALTER TABLE embedding_change_clock ADD COLUMN IF NOT EXISTS enabled BOOLEAN NOT NULL DEFAULT FALSE`, "embedding_change_clock.enabled"},
		{`ALTER TABLE attribute_definitions ADD COLUMN IF NOT EXISTS is_sensitive BOOLEAN NOT NULL DEFAULT FALSE`, "attribute_definitions.is_sensitive"},
		// FTS tsvector column for legacy PG databases created before FTS
		// support. Inline in schema_pg.sql's CREATE TABLE (a no-op on a
		// pre-existing table), so without this an upgraded DB never gets the
		// column and FTS stays unavailable. Its GIN index is created
		// separately by EnsureFTSIndex AFTER this migration runs. [cr2-10]
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS search_fts TSVECTOR`, "search_fts"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS search_fts_fields TEXT[]`, "search_fts_fields"},
		// embed_gen: per-message vector-embedding watermark. NULL default
		// means every legacy row reads as "needs embedding", which is
		// correct — the scan-and-fill worker (and backstop) will embed and
		// stamp them. No backfill.
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS embed_gen BIGINT`, "embed_gen"},
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS embedding_revision BIGINT NOT NULL DEFAULT 0`, "embedding_revision"},
		// last_modified: row-level last-modified watermark, the embed
		// worker's optimistic-CAS token. Existing rows get the default
		// (CURRENT_TIMESTAMP at the time the column is added); the triggers
		// created by EnsureTriggers keep it current thereafter.
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS last_modified TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP`, "last_modified"},
		// content_changed_at: content-scoped change watermark. No default here
		// and none in schema_pg.sql, so on PostgreSQL the INSERT trigger is the
		// single writer for new rows, and the backfill seeds pre-existing rows
		// from last_modified. SQLite is not the same: a database created from
		// schema.sql stamps inserts from a column DEFAULT and gets no INSERT
		// trigger at all (SQLiteDialect.EnsureTriggers).
		{`ALTER TABLE messages ADD COLUMN IF NOT EXISTS content_changed_at TIMESTAMPTZ`, "content_changed_at"},
		// email_address: immutable envelope address for identity discovery.
		// Legacy rows stay NULL (unfillable without re-parsing raw MIME) and
		// discovery falls back to the participant's email for them.
		{`ALTER TABLE message_recipients ADD COLUMN IF NOT EXISTS email_address TEXT`, "message_recipients.email_address"},
		{`ALTER TABLE message_recipients ADD COLUMN IF NOT EXISTS is_relayed BOOLEAN NOT NULL DEFAULT FALSE`, "message_recipients.is_relayed"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS attachment_role TEXT NOT NULL DEFAULT 'unknown' CHECK (attachment_role IN ('standalone', 'inline', 'avatar', 'thumbnail', 'preview', 'sticker', 'ui_asset', 'unknown'))`, "attachments.attachment_role"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS role_source TEXT NOT NULL DEFAULT 'unknown' CHECK (role_source IN ('mime_disposition', 'provider_explicit', 'importer_semantics', 'legacy_api', 'raw_mime_repair', 'unknown'))`, "attachments.role_source"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS source_part_key TEXT CHECK (source_part_key IS NULL OR source_part_key != '')`, "attachments.source_part_key"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS content_id TEXT`, "attachments.content_id"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS attachment_state TEXT`, "attachments.attachment_state"},
		{`ALTER TABLE attachments ADD COLUMN IF NOT EXISTS attachment_skip_reason TEXT`, "attachments.attachment_skip_reason"},
		// vcard_projection_revision: the lock and change token native vCard
		// envelope commits serialize on. Existing rows take the same DEFAULT 1
		// as fresh ones; the absolute value never matters, only that a
		// projection write moves it, so no backfill is needed.
		{`ALTER TABLE persons ADD COLUMN IF NOT EXISTS vcard_projection_revision BIGINT NOT NULL DEFAULT 1`,
			"persons.vcard_projection_revision"},
		{`ALTER TABLE persons ADD COLUMN IF NOT EXISTS delivery_revision BIGINT NOT NULL DEFAULT 0`,
			"persons.delivery_revision"},
		{`ALTER TABLE persons ADD COLUMN IF NOT EXISTS display_name_source_name_id BIGINT`,
			"persons.display_name_source_name_id"},
		{`ALTER TABLE person_names ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_names.source_resource_uid"},
		{`ALTER TABLE person_contact_points ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_contact_points.source_resource_uid"},
		{`ALTER TABLE person_addresses ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_addresses.source_resource_uid"},
		{`ALTER TABLE person_dates ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_dates.source_resource_uid"},
		{`ALTER TABLE person_categories ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_categories.source_resource_uid"},
		{`ALTER TABLE person_media ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_media.source_resource_uid"},
		{`ALTER TABLE participant_contact_observations ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "participant_contact_observations.source_resource_uid"},
		{`ALTER TABLE organization_names ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_names.source_resource_uid"},
		{`ALTER TABLE organization_identifiers ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_identifiers.source_resource_uid"},
		{`ALTER TABLE organization_addresses ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_addresses.source_resource_uid"},
		{`ALTER TABLE organization_contact_points ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_contact_points.source_resource_uid"},
		{`ALTER TABLE organization_categories ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_categories.source_resource_uid"},
		{`ALTER TABLE organization_media ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "organization_media.source_resource_uid"},
		{`ALTER TABLE person_relationships ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_relationships.source_resource_uid"},
		{`ALTER TABLE person_relationship_reviews ADD COLUMN IF NOT EXISTS source_resource_uid TEXT`, "person_relationship_reviews.source_resource_uid"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN IF NOT EXISTS targets_json TEXT`, "person_enrichment_attempts.targets_json"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN IF NOT EXISTS provider_started_at TIMESTAMPTZ`, "person_enrichment_attempts.provider_started_at"},
		{`ALTER TABLE person_enrichment_attempts ADD COLUMN IF NOT EXISTS dispatch_authorized_at TIMESTAMPTZ`, "person_enrichment_attempts.dispatch_authorized_at"},
		{`ALTER TABLE person_enrichment_work ADD COLUMN IF NOT EXISTS has_fresh_trigger BOOLEAN NOT NULL DEFAULT FALSE`, "person_enrichment_work.has_fresh_trigger"},
		{`ALTER TABLE person_carddav_inference_state ADD COLUMN IF NOT EXISTS approved_vcard_version TEXT`, "person_carddav_inference_state.approved_vcard_version"},
	}
}

// EnsureFTSIndex creates the GIN index on messages.search_fts idempotently.
// It runs after LegacyColumnMigrations (which adds search_fts on legacy DBs),
// so the column is guaranteed present. The index is intentionally NOT in
// schema_pg.sql: that file runs before LegacyColumnMigrations, so a legacy
// table missing the column would fail the index there and roll back the
// immediate schema apply (cr2-10).
func (d *PostgreSQLDialect) EnsureFTSIndex(q querier) error {
	if _, err := q.Exec(
		"CREATE INDEX IF NOT EXISTS messages_search_fts_idx ON messages USING GIN (search_fts)",
	); err != nil {
		return fmt.Errorf("create messages_search_fts_idx: %w", err)
	}
	// Version the partial-index name as well as its predicate: IF NOT EXISTS
	// cannot alter the legacy NULL-only index on upgraded databases.
	staleIndexName := fmt.Sprintf("idx_messages_search_fts_stale_v%d", CurrentFTSIndexingVersion)
	if _, err := q.Exec(
		fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON messages (id) WHERE %s", staleIndexName, postgresFTSStalePredicate("")),
	); err != nil {
		return fmt.Errorf("create %s: %w", staleIndexName, err)
	}
	if _, err := q.Exec("DROP INDEX IF EXISTS idx_messages_search_fts_stale_v2"); err != nil {
		return fmt.Errorf("drop idx_messages_search_fts_stale_v2: %w", err)
	}
	return nil
}

// DatabaseSize queries pg_database_size() for the current database.
func (d *PostgreSQLDialect) DatabaseSize(
	ctx context.Context,
	db *sql.DB,
	_ string,
) (int64, error) {
	var size int64
	err := db.QueryRowContext(ctx, "SELECT pg_database_size(current_database())").Scan(&size)
	if err != nil {
		return 0, fmt.Errorf("pg_database_size: %w", err)
	}
	return size, nil
}

// InitConn performs PostgreSQL-specific connection initialization.
// Per-connection settings are applied through pgx RuntimeParams during open,
// so they affect every pooled connection.
func (d *PostgreSQLDialect) InitConn(db *sql.DB) error { return nil }

// SchemaFiles returns the schema files to execute during InitSchema.
// For PostgreSQL the full native schema is in schema_pg.sql.
func (d *PostgreSQLDialect) SchemaFiles() []string {
	return []string{"schema_pg.sql"}
}

// CheckpointWAL is a no-op for PostgreSQL (no WAL checkpoint needed).
func (d *PostgreSQLDialect) CheckpointWAL(db *sql.DB) error { return nil }

// CheckpointWALContext is a no-op for PostgreSQL.
func (d *PostgreSQLDialect) CheckpointWALContext(ctx context.Context, db *sql.DB) error { return nil }

// CheckpointWALPassive is a no-op for PostgreSQL.
func (d *PostgreSQLDialect) CheckpointWALPassive(ctx context.Context, db *sql.DB) error { return nil }

// SchemaStaleCheck returns the SQL to check whether migrations are needed.
// PostgreSQL uses information_schema instead of pragma_table_info.
func (d *PostgreSQLDialect) SchemaStaleCheck() string {
	return postgresColumnExistsSQL("messages", "embed_gen")
}

// IsDuplicateColumnError returns true if the error is a "column already exists" error.
// PostgreSQL SQLSTATE 42701 = duplicate_column.
func (d *PostgreSQLDialect) IsDuplicateColumnError(err error) bool {
	return isPgError(err, "42701")
}

// IsConflictError returns true if the error is a unique constraint violation.
// PostgreSQL SQLSTATE 23505 = unique_violation.
func (d *PostgreSQLDialect) IsConflictError(err error) bool {
	return isPgError(err, "23505")
}

// IsNoSuchTableError returns true if the error indicates a missing table.
// PostgreSQL SQLSTATE 42P01 = undefined_table.
func (d *PostgreSQLDialect) IsNoSuchTableError(err error) bool {
	return isPgError(err, "42P01")
}

// IsNoSuchModuleError always returns false for PostgreSQL (no module concept).
func (d *PostgreSQLDialect) IsNoSuchModuleError(err error) bool { return false }

// IsReturningError always returns false for PostgreSQL (RETURNING always supported).
func (d *PostgreSQLDialect) IsReturningError(err error) bool { return false }

// IsBusyError reports whether err indicates write contention that a bounded
// retry loop should treat as "retry later". The SQLSTATEs covered:
//
//   - 55P03 (lock_not_available): a NOWAIT request (or lock_timeout) could not
//     acquire a lock. We do not set lock_timeout here, so this fires for NOWAIT
//     callers; included for completeness.
//   - 40P01 (deadlock_detected): the deadlock detector aborted this transaction.
//   - 57014 (query_canceled): raised when statement_timeout fires. Under
//     contention a statement blocks on a lock until statement_timeout cancels
//     it, so 57014 is the common contention symptom on PostgreSQL. 57014 is
//     also raised by user/context cancellation; treating it as busy is
//     acceptable because every busy-retry loop here is bounded, so a genuine
//     cancel cannot spin indefinitely.
func (d *PostgreSQLDialect) IsBusyError(err error) bool {
	return isPgError(err, "55P03") || isPgError(err, "40P01") || isPgError(err, "57014")
}

// IsSerializationFailureError reports whether err is PostgreSQL's
// serialization_failure (SQLSTATE 40001). Under REPEATABLE READ a
// SELECT ... FOR UPDATE (or an UPDATE/DELETE) that targets a row another
// transaction updated and committed after this transaction's snapshot cannot
// be satisfied without either ignoring that commit or reading outside the
// snapshot, so PostgreSQL aborts with 40001 rather than choose. The condition
// it reports is exactly "the row I locked changed under me", which is why the
// vCard envelope commit can translate it into a projection conflict.
func (d *PostgreSQLDialect) IsSerializationFailureError(err error) bool {
	return isPgError(err, "40001")
}

// IsFTSValueTooLargeError reports whether err is PostgreSQL's
// program_limit_exceeded (SQLSTATE 54000), which to_tsvector raises as
// "string is too long for tsvector". This is the single FTS error the backfill
// may skip-and-continue on; all other errors abort.
func (d *PostgreSQLDialect) IsFTSValueTooLargeError(err error) bool {
	return isPgError(err, "54000")
}

// exclusiveLockTables is the table list BeginExclusive locks IN EXCLUSIVE
// MODE. It mirrors every INSERT/UPDATE/DELETE the sync/import pipeline emits
// (verified against internal/store/messages.go, internal/store/sync.go,
// internal/store/account_identities.go, internal/store/migrations.go, and
// internal/sync/*.go) PLUS every table reached by ON DELETE CASCADE when
// RemoveSourceSerialized deletes a source. The list also includes the
// identity candidate/evidence tables reached by explicit polymorphic endpoint
// cleanup before the source cascade.
//
// Invariant: every table with an ON DELETE CASCADE foreign-key chain to
// sources(id) MUST appear here, otherwise the cascade DELETE can race a
// concurrent writer to that table and reopen the very race the EXCLUSIVE
// lock exists to close. TestExclusiveLockTablesCoverCascade pins this by
// diffing the catalog against this list.
//
//   - source_import_items: written by UpsertSourceImportItem (internal/store/sync.go)
//     and cascade-reachable from sources — a real race before it was added here.
//   - sync_checkpoints: written during authoritative IMAP apply and
//     cascade-reachable from sources.
//   - imap_folder_state and imap_message_memberships: written after IMAP syncs
//     and cascade-reachable from sources.
//   - provider_mailbox_observations: written by provider syncs and
//     cascade-reachable from sources.
//
// collections is included (despite not being a direct sources cascade target)
// so a concurrent collection rename cannot race the collection_sources cascade.
var exclusiveLockTables = []string{
	// Scoped writes fence sync_runs first. Source-first sync transactions take
	// lockSyncMaintenanceGate before their source lock, so maintenance waits
	// here without holding tables those transactions still need.
	"sync_runs", "sources", "source_messaging_route_failures", "conversations", "conversation_policy", "participant_contact_observation_conversations", "conversation_policy_people_refresh", "conversation_policy_people_refresh_messages", "conversation_participants",
	"messages", "provider_mailbox_observations", "message_recipients", "message_labels", "message_bodies", "message_raw", "message_raw_history", "voice_transcripts", "email_calendar_pending",
	// Recording reconciliation and visual publication transactions take the
	// sync_runs gate before child writes (including FK checks on messages).
	// Publication commit writes publications then claims; generation cleanup
	// uses the reverse order, so table ordering alone cannot fence both safely.
	"recording_references",
	"message_delivery_addresses", "email_link_keys", "import_message_links",
	"meeting_link_decisions", "meeting_copy_survivors", "meeting_details", "meeting_action_items",
	"calendar_events", "calendar_event_attendees",
	"attachments", "labels", "participants", "participant_identifiers", "reactions", "reaction_source_events",
	// Ungated attachment updates invalidate publications through triggers.
	// Drain attachments before fencing those trigger writes.
	"visual_publications", "visual_work_claims", "message_code_checks",
	"matrix_encrypted_events", "matrix_megolm_claims", "matrix_pending_edits",
	"participant_contact_observations", personmerge.IdentityMatchCandidatesTableName, personmerge.IdentityMatchCandidateSourcesTableName,
	personmerge.IdentityMatchEvidenceTableName, personmerge.IdentityMatchEvidenceSourcesTableName,
	// persons and person_participants: MergeParticipants (reached from the
	// Beeper import path) repoints bindings and bumps person revisions, so
	// both belong to the sync/import write set this lock mirrors.
	"persons", "person_participants",
	"person_sweep_changes", "person_sweep_sync_publications",
	// Activity projection rows are written from and cascade with the sync
	// archive. The queue is trigger-written by every message/participant
	// mutation, so it belongs to the same exclusive write set.
	"activity_events", "activity_event_persons", "person_contact_state",
	"activity_projection_queue", "activity_projection_conversation_queue",
	// The chat member queue is trigger-written by message and recipient
	// mutations; the projection cascades with conversations and participants.
	"chat_members", "chat_members_dirty", "chat_anchors",
	// Per-source message counts are trigger-written by every message
	// mutation, and the counts row cascades with its source.
	"source_message_counts", "source_message_count_deltas",
	// Trigger-written when a message or recipient first links a participant to
	// a chat source; the row cascades with the participant.
	"chat_message_participants",
	"collections", "collection_sources", "account_identities", "applied_migrations",
	"source_merges", "source_settings", "delivery_source_policies", "source_merge_preserved_labels",
	// Source merge takes the identity row before any archive writes, matching
	// BeginExclusive. Subset copies write these markers only to new SQLite DBs.
	"source_merge_messages", "source_merge_archive_only_messages", "source_merge_conversations",
	"source_merge_attachments", "source_merge_preserved_attachments",
	"sync_operations",
	"source_import_items", "sync_run_items", "sync_checkpoints",
	"imap_folder_state", "imap_message_memberships", "imap_drafts", "gmail_drafts", "chat_drafts", "beeper_drafts",
	"loop_decisions", "loop_message_evidence", "message_commitments", "commitment_decisions",
	"meta_comment_replies",
}

// BeginExclusive opens a transaction on conn and locks every table the
// sync path writes to in EXCLUSIVE mode. SQLite's BEGIN EXCLUSIVE blocks
// all writers database-wide, so the PG counterpart must cover the full
// set of tables a sync touches — not just sync_runs — for callers like
// RemoveSourceSerialized to safely cascade-delete a source without
// racing a concurrent sync. EXCLUSIVE conflicts with the ROW EXCLUSIVE
// lock that INSERT/UPDATE/DELETE acquire; ACCESS SHARE (reads) is still
// permitted.
//
// The locked set lives in exclusiveLockTables. A SET LOCAL
// statement_timeout = 0 is issued first so a busy daemon's lock-wait
// (and the cascade DELETE / FTSDelete that RemoveSourceSerialized runs on
// this same connection afterwards) cannot be cancelled by the pool-wide
// 30s statement_timeout on a large archive (finding S1). SET LOCAL
// auto-resets at COMMIT/ROLLBACK, so it cannot leak to other pooled
// connections.
//
// Before LOCK TABLE, the transaction takes the identity-mutation row lock
// (the archive_metadata identity-revision row, mirroring
// lockIdentityMutationTx). Identity mutations acquire that row first and
// then write person tables BEFORE participants/messages (MergeParticipants
// repoints person bindings before repointing archive references), the
// opposite of this list's order — so without the shared row lock, a
// serialized source removal racing an importer-driven merge could deadlock:
// LOCK TABLE holds participants and waits on persons while the merge holds
// persons and waits on participants. Taking the row lock first serializes
// the two paths instead.
func (d *PostgreSQLDialect) BeginExclusive(ctx context.Context, conn *sql.Conn) error {
	return d.beginExclusive(ctx, conn, nil)
}

func (d *PostgreSQLDialect) beginExclusive(ctx context.Context, conn *sql.Conn, preFence func() error) error {
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	handedOff := false
	defer rollbackManualUnlessDone(ctx, conn, &handedOff)
	// Disable the pool's statement timeout before the fence: waiting behind a
	// long policy refresh must not time out source removal or channel purge.
	if _, err := conn.ExecContext(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return err
	}
	if preFence != nil {
		if err := preFence(); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx,
		"INSERT INTO archive_metadata (key, value) VALUES ($1, '0') ON CONFLICT DO NOTHING",
		identityRevisionKey); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		"UPDATE archive_metadata SET value = value WHERE key = $1",
		identityRevisionKey); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		"LOCK TABLE "+strings.Join(exclusiveLockTables, ", ")+" IN EXCLUSIVE MODE",
	); err != nil {
		return err
	}
	handedOff = true
	return nil
}

// BeginWriteSQL returns "BEGIN"; PostgreSQL relies on SelectForUpdate
// to row-lock the modified row inside the transaction.
func (d *PostgreSQLDialect) BeginWriteSQL() string { return "BEGIN" }

// SelectForUpdate returns " FOR UPDATE" so a SELECT inside a write
// transaction takes a row-level lock that serializes subsequent merges.
func (d *PostgreSQLDialect) SelectForUpdate() string { return " FOR UPDATE" }

// RowWriterLockSQL returns "": PostgreSQL row locks come from SelectForUpdate,
// and a self-assign UPDATE would make concurrent REPEATABLE READ lockers of
// the same row report a spurious serialization failure.
func (d *PostgreSQLDialect) RowWriterLockSQL(table, column string) string { return "" }

// MaintenanceTimeoutResetSQL disables the per-statement timeout for the
// current transaction. SET LOCAL auto-resets at tx end, so the pool-wide
// statement_timeout cannot leak away on other connections.
func (d *PostgreSQLDialect) MaintenanceTimeoutResetSQL() string {
	return "SET LOCAL statement_timeout = 0"
}

// isPgError checks if err is a pgconn.PgError with the given SQLSTATE code.
func isPgError(err error, code string) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code == code
	}
	return false
}

func postgresColumnExistsSQL(tableName, columnName string) string {
	return fmt.Sprintf(`SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = '%s'
		  AND column_name = '%s'`, tableName, columnName)
}
