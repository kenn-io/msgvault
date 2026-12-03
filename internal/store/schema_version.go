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
const SchemaVersion = 60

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

func (s *Store) ensureSQLiteFTSSchemaContext(ctx context.Context) error {
	ftsFile := s.dialect.SchemaFTS()
	if ftsFile == "" {
		return nil
	}
	ftsSchema, err := schemaFS.ReadFile(ftsFile)
	if err != nil {
		return fmt.Errorf("read %s: %w", ftsFile, err)
	}
	if _, err := s.db.ExecContext(ctx, string(ftsSchema)); err != nil {
		if !s.dialect.IsNoSuchModuleError(err) {
			return fmt.Errorf("init FTS schema: %w", err)
		}
	}
	available, err := s.dialect.FTSAvailable(ctx, ReadDBContext(ctx, s.db.DB))
	if err != nil {
		return fmt.Errorf("probe FTS availability: %w", err)
	}
	s.fts5Available = available
	return nil
}

// reconcileSQLiteFTSCapabilityContext reconciles FTS5 virtual tables and
// metadata trigram indexes on a current-version SQLite archive when reopening
// across builds with different FTS5 support. Steady-state restarts run only
// read-only probes. Removing stale triggers in a non-FTS5 build runs
// synchronously so live writes do not fail; when deferred is non-nil, full
// 3-table metadata FTS rebuilds append to deferred.
func (s *Store) reconcileSQLiteFTSCapabilityContext(ctx context.Context, deferred *[]func(context.Context) error) error {
	if s.IsPostgreSQL() {
		return nil
	}
	if !s.fts5Available {
		if err := s.ensureSQLiteFTSSchemaContext(ctx); err != nil {
			return err
		}
	}
	needsWork, err := s.metadataFTSNeedsWork(ctx, s.fts5Available)
	if err != nil {
		return fmt.Errorf("initialize metadata substring index: %w", err)
	}
	if !needsWork {
		return nil
	}
	if !s.fts5Available || deferred == nil {
		if err := s.ensureMetadataFTS(ctx, s.fts5Available); err != nil {
			return fmt.Errorf("initialize metadata substring index: %w", err)
		}
		return nil
	}
	*deferred = append(*deferred, func(ctx context.Context) error {
		if err := s.ensureMetadataFTS(ctx, true); err != nil {
			return fmt.Errorf("initialize metadata substring index: %w", err)
		}
		s.optimizeSQLiteBestEffort(ctx, "metadata FTS reconciliation", false)
		return nil
	})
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

// hasSQLTokens reports whether stmt contains any token outside whitespace and
// SQL comments, preventing comment-only fragments from being executed.
func hasSQLTokens(stmt string) bool {
	for i := 0; i < len(stmt); {
		c := stmt[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '-' && i+1 < len(stmt) && stmt[i+1] == '-' {
			i += 2
			for i < len(stmt) && stmt[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(stmt) && stmt[i+1] == '*' {
			i += 2
			for i+1 < len(stmt) && (stmt[i] != '*' || stmt[i+1] != '/') {
				i++
			}
			if i+1 < len(stmt) {
				i += 2
			} else {
				i = len(stmt)
			}
			continue
		}
		return true
	}
	return false
}

// isDeferrableCreateIndex reports whether stmt starts with a non-unique
// CREATE INDEX IF NOT EXISTS statement after stripping leading comments.
func isDeferrableCreateIndex(stmt string) bool {
	words := make([]string, 0, 5)
	for i := 0; i < len(stmt) && len(words) < 5; {
		c := stmt[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '-' && i+1 < len(stmt) && stmt[i+1] == '-' {
			i += 2
			for i < len(stmt) && stmt[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(stmt) && stmt[i+1] == '*' {
			i += 2
			for i+1 < len(stmt) && (stmt[i] != '*' || stmt[i+1] != '/') {
				i++
			}
			if i+1 < len(stmt) {
				i += 2
			} else {
				i = len(stmt)
			}
			continue
		}
		if !isSQLWordStart(c) {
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
