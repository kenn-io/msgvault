package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// SchemaVersion identifies a completed InitSchemaContext. Increment it for any
// main archive schema change, including indexes, or required data migration.
// Runtime-only consumers require an exact match and never run migrations.
// TestSchemaVersionContract catches most missed bumps. API, cache and optional
// vector backend versions are independent.
const SchemaVersion = 89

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

const ftsRebuildRequiredMetadataKey = "fts_rebuild_required"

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
	if !ftsCreatedNow && !needsMetadata && !rebuildRequired {
		return nil
	}
	s.setFTSSearchReady(false)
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
		} else {
			needsFTSBackfill, err := s.dialect.FTSNeedsBackfillContext(ctx, s.db.DB)
			if err != nil {
				return fmt.Errorf("probe FTS backfill state: %w", err)
			}
			if needsFTSBackfill {
				if _, err := s.backfillFTSMissingContext(ctx, nil); err != nil {
					return fmt.Errorf("backfill full-text search index: %w", err)
				}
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
func (s *Store) PrepareSchemaForDaemonContext(ctx context.Context) (func(context.Context) error, error) {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return nil, err
	}
	if version == SchemaVersion {
		var deferred []func(context.Context) error
		if err := s.initCurrentSchemaContext(ctx, &deferred); err != nil {
			return nil, err
		}
		var finish func(context.Context) error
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
		exists, err := s.tableExistsContext(ctx, "messages")
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, s.InitSchemaContext(ctx)
		}
	}
	var journalMode string
	if !s.IsPostgreSQL() {
		if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			return nil, err
		}
	}
	var deferred []func(context.Context) error
	// NORMAL keeps WAL commits in order without flushing every step. After
	// power loss the next start repeats any lost steps. The daemon doesn't
	// save mail until FULL is restored, so its first commit flushes them too.
	const normal, full = 1, 2
	if journalMode == "wal" {
		err = s.setSQLiteSynchronous(ctx, full, normal)
	}
	if err == nil {
		err = s.initSchemaPhasesContext(ctx, &deferred)
	}
	if journalMode == "wal" {
		// Restore even if cancellation interrupted the first pool sweep.
		if restoreErr := s.setSQLiteSynchronous(context.WithoutCancel(ctx), normal, full); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore SQLite synchronous=FULL: %w", restoreErr))
		}
	}
	if err != nil {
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

// Hold each connection until we've visited the whole pool. Connections
// opened later start at FULL, and test connections at OFF stay there.
func (s *Store) setSQLiteSynchronous(ctx context.Context, from, to int) error {
	for held := 0; held < s.db.Stats().OpenConnections; held++ {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		var level int
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&level); err != nil {
			return err
		}
		if level == from {
			if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = "+strconv.Itoa(to)); err != nil {
				return err
			}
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
