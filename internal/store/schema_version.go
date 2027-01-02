package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// SchemaVersion identifies a completed InitSchemaContext. Increment it for any
// main archive schema change, including indexes, or required data migration.
// Runtime-only consumers require an exact match and never run migrations.
// TestSchemaVersionContract catches most missed bumps. API, cache and optional
// vector backend versions are independent.
const SchemaVersion = 93

// TextFoldVersion identifies the text folding behind the stored folded copies:
// the metadata FTS indexes, the people directory, and filename suggestions.
// Raise it, with SchemaVersion, whenever textmatch.Fold changes its results.
const TextFoldVersion = 4

// SchemaVersionContext reads the stored completion marker without migrating.
// A missing marker identifies a legacy archive and returns zero.
func (s *Store) SchemaVersionContext(ctx context.Context) (int, error) {
	var exists bool
	query := "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'archive_metadata')"
	if s.IsPostgreSQL() {
		query = "SELECT to_regclass('archive_metadata') IS NOT NULL"
	}
	if err := s.db.QueryRowContext(ctx, query).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM archive_metadata WHERE key = 'schema_version'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(value)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("invalid archive schema version %q", value)
	}
	return version, nil
}

// ValidateSchemaContext performs read-only readiness checks. Only setup runs
// InitSchemaContext; callers with a runtime role must never try to repair here.
func (s *Store) ValidateSchemaContext(ctx context.Context) error {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return err
	}
	if version != SchemaVersion {
		return fmt.Errorf("archive schema version %d does not match %d; run setup with the matching release", version, SchemaVersion)
	}
	return s.validateArchiveUIDContext(ctx)
}

// InitSchemaUnlessCurrentContext prepares an archive for writes. Current
// archives validate identity, repair account identity keys, reconcile SQLite
// FTS capability, and reconcile system seeds and the default collection
// without running full schema DDL or index builds. Concurrent index retries
// wait for the full initializer on upgrade, msgvault migrate, or setup. Other
// archives run the full initializer.
func (s *Store) InitSchemaUnlessCurrentContext(ctx context.Context) error {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return err
	}
	if version == SchemaVersion {
		return s.initCurrentSchemaContext(ctx, nil)
	}
	return s.InitSchemaContext(ctx)
}

func (s *Store) initCurrentSchemaContext(ctx context.Context, deferred *[]func(context.Context) error) error {
	if err := s.validateArchiveUIDContext(ctx); err != nil {
		return err
	}
	if err := s.ensureAccountIdentityAddressKeys(ctx); err != nil {
		return err
	}
	if err := s.reconcileSQLiteFTSCapabilityContext(ctx, deferred); err != nil {
		return err
	}
	if err := s.EnsureSeededAttributeDefinitionsContext(ctx); err != nil {
		return fmt.Errorf("ensure seeded attribute definitions: %w", err)
	}
	if err := s.EnsureSeededRelationshipTypesContext(ctx); err != nil {
		return err
	}
	return s.EnsureDefaultCollectionContext(ctx)
}

func (s *Store) ensureSQLiteFTSSchemaContext(ctx context.Context) (bool, error) {
	ftsFile := s.dialect.SchemaFTS()
	if ftsFile == "" {
		return s.FTS5Available(), nil
	}
	ftsSchema, err := schemaFS.ReadFile(ftsFile)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", ftsFile, err)
	}
	if _, err := s.db.ExecContext(ctx, string(ftsSchema)); err != nil {
		if !s.dialect.IsNoSuchModuleError(err) {
			return false, fmt.Errorf("init FTS schema: %w", err)
		}
	}
	available, err := s.dialect.FTSAvailable(ctx, ReadDBContext(ctx, s.db.DB))
	if err != nil {
		return false, fmt.Errorf("probe FTS availability: %w", err)
	}
	return available, nil
}

const (
	ftsRebuildRequiredMetadataKey = "fts_rebuild_required"
	ftsIndexingVersionMetadataKey = "fts_indexing_version"
)

func (s *Store) sqliteFTSIndexingVersionContext(ctx context.Context) (int, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, ftsIndexingVersionMetadataKey).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(val)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid FTS indexing version %q", val)
	}
	return v, nil
}

func (s *Store) setSQLiteFTSIndexingVersionContext(ctx context.Context, version int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO archive_metadata (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		ftsIndexingVersionMetadataKey, strconv.Itoa(version),
	)
	return err
}

// upgradeSQLiteFTSUnspacedContext re-segments pre-existing SQLite FTS5 rows
// that contain unspaced scripts (CJK, Thai, Lao, Khmer, Myanmar) in committed
// batches so unicode61 indexes searchable clusters instead of whole sentences.
func (s *Store) upgradeSQLiteFTSUnspacedContext(ctx context.Context) error {
	if s.IsPostgreSQL() {
		return nil
	}
	version, err := s.sqliteFTSIndexingVersionContext(ctx)
	if err != nil {
		return fmt.Errorf("read FTS indexing version: %w", err)
	}
	if version >= CurrentFTSIndexingVersion {
		return nil
	}
	var minID, maxID int64
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MIN(id), 0), COALESCE(MAX(id), 0) FROM messages_fts_docsize`,
	).Scan(&minID, &maxID)
	if s.dialect.IsNoSuchTableError(err) {
		err = s.db.QueryRowContext(ctx,
			`SELECT COALESCE(MIN(rowid), 0), COALESCE(MAX(rowid), 0) FROM messages_fts`,
		).Scan(&minID, &maxID)
	}
	if err != nil {
		return fmt.Errorf("get FTS rowid range: %w", err)
	}
	const batchSize = 5000
	if maxID > 0 {
		updateSQL := fmt.Sprintf(`UPDATE messages_fts SET
			subject = %[1]s(subject),
			body = %[1]s(body),
			from_addr = %[1]s(from_addr),
			to_addr = %[1]s(to_addr),
			cc_addr = %[1]s(cc_addr)
			WHERE rowid >= ? AND rowid < ?
			  AND (%[2]s(subject) OR %[2]s(body) OR %[2]s(from_addr) OR %[2]s(to_addr) OR %[2]s(cc_addr))`,
			sqliteutil.FTSSegmentFunction, sqliteutil.FTSHasUnspacedFunction)
		for cursor := minID; cursor <= maxID; cursor += batchSize {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.withTxContext(ctx, func(tx *loggedTx) error {
				_, err := tx.ExecContext(ctx, updateSQL, cursor, cursor+batchSize)
				return err
			}); err != nil {
				return fmt.Errorf("upgrade SQLite FTS segmentation batch [%d, %d): %w", cursor, cursor+batchSize, err)
			}
		}
	}
	if err := s.setSQLiteFTSIndexingVersionContext(ctx, CurrentFTSIndexingVersion); err != nil {
		return fmt.Errorf("record FTS indexing version: %w", err)
	}
	return nil
}

func (s *Store) ftsRebuildRequiredContext(ctx context.Context) (bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, ftsRebuildRequiredMetadataKey).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return val == "1", nil
}

func (s *Store) setFTSRebuildRequiredContext(ctx context.Context, required bool) error {
	if required {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO archive_metadata (key, value) VALUES (?, '1') ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			ftsRebuildRequiredMetadataKey,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, ftsRebuildRequiredMetadataKey)
	return err
}

func (s *Store) sqliteFTSTableExistsContext(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'messages_fts')`).Scan(&exists)
	return exists, err
}

// reconcileSQLiteFTSCapabilityContext reconciles FTS5 virtual tables and
// metadata trigram indexes on a current-version SQLite archive when reopening
// across builds with different FTS5 support. Steady-state restarts run only
// read-only probes. Removing stale triggers in a non-FTS5 build runs
// synchronously so live writes do not fail, and records fts_rebuild_required
// when messages_fts is present so reopening on an FTS5 build rebuilds any rows
// modified while FTS5 was absent. When FTS5 support returns and messages_fts or
// metadata FTS needs reconciliation, FTS write maintenance turns on immediately
// while s.fts5SearchReady stays false until backfill or rebuild finishes so
// search keeps using the subject/snippet fallback and live writes keep
// messages_fts current across retries.
func (s *Store) reconcileSQLiteFTSCapabilityContext(ctx context.Context, deferred *[]func(context.Context) error) error {
	if s.IsPostgreSQL() {
		return nil
	}
	ftsCreatedNow := false
	available := s.FTS5Available()
	if !available {
		var err error
		available, err = s.ensureSQLiteFTSSchemaContext(ctx)
		if err != nil {
			return err
		}
		ftsCreatedNow = available
	}
	needsMetadata, err := s.metadataFTSNeedsWork(ctx, available)
	if err != nil {
		return fmt.Errorf("initialize metadata substring index: %w", err)
	}
	rebuildRequired, err := s.ftsRebuildRequiredContext(ctx)
	if err != nil {
		return fmt.Errorf("read FTS rebuild state: %w", err)
	}
	if !available {
		s.setFTS5Available(false)
		if !rebuildRequired {
			hasFTSTable, err := s.sqliteFTSTableExistsContext(ctx)
			if err != nil {
				return fmt.Errorf("check messages_fts presence: %w", err)
			}
			if hasFTSTable {
				if err := s.setFTSRebuildRequiredContext(ctx, true); err != nil {
					return fmt.Errorf("record FTS rebuild marker: %w", err)
				}
			}
		}
		if !needsMetadata {
			return nil
		}
		if err := s.ensureMetadataFTS(ctx, false); err != nil {
			return fmt.Errorf("initialize metadata substring index: %w", err)
		}
		return nil
	}
	// Enable write maintenance immediately so live updates and deletes keep
	// messages_fts current while backfill or rebuild is pending or retrying, and
	// defer the completeness scan plus backfill/rebuild so daemon startup stays
	// non-blocking.
	s.setFTS5Available(true)
	ftsVersion, err := s.sqliteFTSIndexingVersionContext(ctx)
	if err != nil {
		return fmt.Errorf("read FTS indexing version: %w", err)
	}
	needsFTSUpgrade := ftsVersion < CurrentFTSIndexingVersion
	if !ftsCreatedNow && !needsMetadata && !rebuildRequired && !needsFTSUpgrade {
		return nil
	}
	if ftsCreatedNow || needsMetadata || rebuildRequired {
		s.setFTSSearchReady(false)
	}
	reconcile := func(ctx context.Context) error {
		if rebuildRequired {
			s.setFTSSearchReady(false)
			if _, err := s.RebuildFTSContext(ctx, nil); err != nil {
				return fmt.Errorf("rebuild full-text search index: %w", err)
			}
			if err := s.setFTSRebuildRequiredContext(ctx, false); err != nil {
				return fmt.Errorf("clear FTS rebuild marker: %w", err)
			}
			rebuildRequired = false
			needsFTSUpgrade = false
		} else {
			if ftsCreatedNow || needsMetadata {
				needsFTSBackfill, err := s.dialect.FTSNeedsBackfillContext(ctx, s.db.DB)
				if err != nil {
					return fmt.Errorf("probe FTS backfill state: %w", err)
				}
				if needsFTSBackfill {
					if _, err := s.backfillFTSMissingContext(ctx, nil); err != nil {
						return fmt.Errorf("backfill full-text search index: %w", err)
					}
				}
			}
			if needsFTSUpgrade {
				if err := s.upgradeSQLiteFTSUnspacedContext(ctx); err != nil {
					return fmt.Errorf("upgrade full-text search segmentation: %w", err)
				}
				needsFTSUpgrade = false
			}
			s.setFTSSearchReady(true)
		}
		if needsMetadata {
			if err := s.ensureMetadataFTS(ctx, true); err != nil {
				return fmt.Errorf("initialize metadata substring index: %w", err)
			}
		}
		if deferred != nil {
			s.optimizeSQLiteBestEffort(ctx, "metadata FTS reconciliation", false)
		}
		return nil
	}
	if deferred == nil {
		return reconcile(ctx)
	}
	*deferred = append(*deferred, reconcile)
	return nil
}

// PrepareSchemaForDaemonContext installs the schema needed for runtime reads
// and writes, returning the remaining upgrade work for an existing archive.
// The returned function can be retried after an incomplete pass.
func (s *Store) PrepareSchemaForDaemonContext(ctx context.Context) (finish func(context.Context) error, err error) {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return nil, err
	}
	if version == SchemaVersion {
		var deferred []func(context.Context) error
		if err := s.initCurrentSchemaContext(ctx, &deferred); err != nil {
			return nil, err
		}
		if len(deferred) > 0 {
			finish = func(ctx context.Context) error {
				for _, work := range deferred {
					if err := work(ctx); err != nil {
						return err
					}
				}
				return nil
			}
		}
		return finish, nil
	}
	if version > SchemaVersion {
		return nil, s.InitSchemaContext(ctx)
	}
	if version == 0 {
		exists, err := dbcore.TableExists(ctx, s.Core(), "messages")
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, s.InitSchemaContext(ctx)
		}
	}
	// At daemon startup all connections still share the archive's settings.
	if !s.IsPostgreSQL() {
		var relax bool
		if err := s.db.QueryRowContext(ctx, `SELECT journal_mode = 'wal' AND synchronous = 2
			FROM pragma_journal_mode, pragma_synchronous`).Scan(&relax); err != nil {
			return nil, fmt.Errorf("read SQLite flush settings: %w", err)
		}
		if relax {
			// WAL keeps NORMAL commits in order. After power loss the next
			// start repeats any lost steps. The first FULL commit flushes them all.
			// Restore before serving mail, even if the upgrade was canceled.
			defer func() {
				err = errors.Join(err, s.setSQLiteSynchronous(context.WithoutCancel(ctx), "FULL"))
			}()
			if err := s.setSQLiteSynchronous(ctx, "NORMAL"); err != nil {
				return nil, err
			}
		}
	}
	var deferred []func(context.Context) error
	if err := s.initSchemaPhasesContext(ctx, &deferred); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		for _, work := range deferred {
			if err := work(ctx); err != nil {
				return err
			}
		}
		if !s.IsPostgreSQL() {
			s.optimizeSQLiteBestEffort(ctx, "schema initialization", false)
		}
		return nil
	}, nil
}

// setSQLiteSynchronous holds each open connection until it has set them all.
// Connections opened later use the archive's configured level.
func (s *Store) setSQLiteSynchronous(ctx context.Context, level string) error {
	for range s.db.Stats().OpenConnections {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = "+level); err != nil {
			return fmt.Errorf("set SQLite synchronous=%s: %w", level, err)
		}
	}
	return nil
}

func (s *Store) sqliteIndexExists(ctx context.Context, q contextRowQuerier, name string) (bool, error) {
	if s.IsPostgreSQL() {
		return false, nil
	}
	var exists bool
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`,
		name,
	).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// splitSchemaDDL separates non-unique CREATE INDEX IF NOT EXISTS statements
// from a schema script so an upgrading daemon can install tables, constraints,
// and triggers synchronously and defer index builds into background upgrade
// work. It respects SQL line/block comments, quoted literals/identifiers,
// PostgreSQL dollar-quoted function bodies, and SQLite trigger BEGIN...END
// blocks (including nested CASE...END expressions).
func splitSchemaDDL(sqlText string) (immediate, deferredIndexes []string) {
	n := len(sqlText)
	start := 0
	isTrigger := false
	headerWords := make([]string, 0, 4)
	beginDepth := 0
	caseDepth := 0

	resetStmt := func(nextStart int) {
		start = nextStart
		isTrigger = false
		headerWords = headerWords[:0]
		beginDepth = 0
		caseDepth = 0
	}

	flush := func(end int) {
		stmt := strings.TrimSpace(sqlText[start:end])
		if stmt == "" || !hasSQLTokens(stmt) {
			return
		}
		if isDeferrableCreateIndex(stmt) {
			deferredIndexes = append(deferredIndexes, stmt)
		} else {
			immediate = append(immediate, stmt)
		}
	}

	for i := 0; i < n; {
		c := sqlText[i]
		// Line comment: -- ... \n
		if c == '-' && i+1 < n && sqlText[i+1] == '-' {
			i += 2
			for i < n && sqlText[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment: /* ... */
		if c == '/' && i+1 < n && sqlText[i+1] == '*' {
			i += 2
			for i+1 < n && (sqlText[i] != '*' || sqlText[i+1] != '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// Single- or double-quoted literal/identifier.
		if c == '\'' || c == '"' {
			quote := c
			i++
			for i < n {
				if sqlText[i] == quote {
					i++
					if i < n && sqlText[i] == quote {
						i++
						continue
					}
					break
				}
				i++
			}
			continue
		}
		// PostgreSQL dollar-quoted block: $tag$ ... $tag$
		if c == '$' {
			if tag, ok := scanDollarQuoteTag(sqlText[i:]); ok {
				i += len(tag)
				if end := strings.Index(sqlText[i:], tag); end >= 0 {
					i += end + len(tag)
				} else {
					i = n
				}
				continue
			}
		}
		// Statement terminator outside trigger body.
		if c == ';' && beginDepth == 0 {
			flush(i)
			i++
			resetStmt(i)
			continue
		}
		// SQL identifier / keyword.
		if isSQLWordStart(c) {
			j := i + 1
			for j < n && isSQLWordPart(sqlText[j]) {
				j++
			}
			word := strings.ToUpper(sqlText[i:j])
			if len(headerWords) < 4 {
				headerWords = append(headerWords, word)
				if isCreateTriggerHeader(headerWords) {
					isTrigger = true
				}
			}
			if isTrigger {
				switch word {
				case "BEGIN":
					beginDepth++
				case "CASE":
					if beginDepth > 0 {
						caseDepth++
					}
				case "END":
					if caseDepth > 0 {
						caseDepth--
					} else if beginDepth > 0 {
						beginDepth--
					}
				}
			}
			i = j
			continue
		}
		i++
	}
	flush(n)
	return immediate, deferredIndexes
}

func scanDollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	if !isSQLWordStart(s[1]) {
		return "", false
	}
	for i := 2; i < len(s); i++ {
		if s[i] == '$' {
			return s[:i+1], true
		}
		if !isSQLWordPart(s[i]) {
			return "", false
		}
	}
	return "", false
}

func isSQLWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLWordPart(c byte) bool {
	return isSQLWordStart(c) || (c >= '0' && c <= '9')
}

func isCreateTriggerHeader(words []string) bool {
	if len(words) >= 2 && words[0] == "CREATE" && words[1] == "TRIGGER" {
		return true
	}
	if len(words) >= 3 && words[0] == "CREATE" && (words[1] == "TEMP" || words[1] == "TEMPORARY") && words[2] == "TRIGGER" {
		return true
	}
	return false
}

// skipSQLTrivia advances i past ASCII whitespace, line comments (-- ...), and
// block comments (/* ... */), returning the index of the next SQL token.
func skipSQLTrivia(s string, i int) int {
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '-' && i+1 < len(s) && s[i+1] == '-' {
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(s) && s[i+1] == '*' {
			i += 2
			for i+1 < len(s) && (s[i] != '*' || s[i+1] != '/') {
				i++
			}
			if i+1 < len(s) {
				i += 2
			} else {
				i = len(s)
			}
			continue
		}
		break
	}
	return i
}

// hasSQLTokens reports whether stmt contains any token outside whitespace and
// SQL comments, preventing comment-only fragments from being executed.
func hasSQLTokens(stmt string) bool {
	return skipSQLTrivia(stmt, 0) < len(stmt)
}

// isDeferrableCreateIndex reports whether stmt starts with a non-unique
// CREATE INDEX IF NOT EXISTS statement after stripping leading comments.
func isDeferrableCreateIndex(stmt string) bool {
	words := make([]string, 0, 5)
	for i := 0; i < len(stmt) && len(words) < 5; {
		i = skipSQLTrivia(stmt, i)
		if i >= len(stmt) || !isSQLWordStart(stmt[i]) {
			return false
		}
		j := i + 1
		for j < len(stmt) && isSQLWordPart(stmt[j]) {
			j++
		}
		words = append(words, strings.ToUpper(stmt[i:j]))
		i = j
	}
	return len(words) == 5 &&
		words[0] == "CREATE" &&
		words[1] == "INDEX" &&
		words[2] == "IF" &&
		words[3] == "NOT" &&
		words[4] == "EXISTS"
}

func (s *Store) validateArchiveUIDContext(ctx context.Context) error {
	uid, err := s.ArchiveUIDContext(ctx)
	if err != nil {
		return err
	}
	if uid == "" {
		return ErrArchiveIdentityCorrupt
	}
	return nil
}
