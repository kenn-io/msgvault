package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"math"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/store/dbschema"
)

func (s *Store) migrateSourceIDs(ctx context.Context) error {
	return s.rebuildSQLiteTables(ctx, migrateSourceIDTable)
}

func migrateSourceIDTable(ctx context.Context, tx *sql.Tx) error {
	var definition string
	if err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='sources'").Scan(&definition); err != nil {
		return err
	}
	if strings.Contains(strings.ToUpper(definition), "AUTOINCREMENT") {
		return nil
	}
	start := strings.Index(definition, "(")
	key := regexp.MustCompile(`(?i)\bid\s+INTEGER\s+PRIMARY\s+KEY\b`)
	if start < 0 || !key.MatchString(definition[start:]) {
		return errors.New("unexpected sources schema")
	}
	indexes, err := sqliteIndexDefinitions(ctx, tx, "sources")
	if err != nil {
		return err
	}
	columns, err := dbschema.SQLiteColumns(ctx, tx, "main", "sources")
	if err != nil {
		return err
	}
	names := strings.Join(dbschema.QuoteIdentifiers(columns), ", ")
	statements := []string{
		"CREATE TABLE sources_upgrade " + key.ReplaceAllString(definition[start:], "$0 AUTOINCREMENT"),
		"INSERT INTO sources_upgrade (" + names + ") SELECT " + names + " FROM sources",
		"DROP TABLE sources",
		"ALTER TABLE sources_upgrade RENAME TO sources",
	}
	for _, statement := range append(statements, indexes...) {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}

	// Removed accounts may survive only in saved views. Ignore oversized
	// filter values so a hand-written view can't exhaust SQLite's row IDs.
	rows, err := tx.QueryContext(ctx, "SELECT canonical_state FROM saved_views")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ceiling int64
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var state SavedViewStateEnvelope
		if json.Unmarshal(raw, &state) != nil {
			continue
		}
		for _, filter := range state.Filters {
			for _, id := range migrationSourceIDs(filter) {
				if id <= math.MaxInt32 {
					ceiling = max(ceiling, id)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return dbschema.AdvanceSQLiteSequence(ctx, tx, "sources", ceiling)
}

// A scope can still match individual conversations after a source is removed.
// Reserve its source IDs without treating them as required accounts.
func migrationSourceIDs(filter SavedViewFilter) []int64 {
	if SavedViewFilterDimension(filter.Field) != explorecatalog.FilterConversationScope {
		return filter.SourceIDs()
	}
	scope, err := explorecatalog.ParseConversationScope(filter.Values)
	if err != nil {
		return nil
	}
	var ids []int64
	for _, value := range scope {
		if value.IsSource {
			ids = append(ids, value.ID)
		}
	}
	return ids
}
