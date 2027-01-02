package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store/dbschema"
)

func (s *Store) migrateAttributeValueJSON(ctx context.Context) error {
	if !s.IsPostgreSQL() {
		return s.migrateAttributeValueJSONSQLite(ctx)
	}
	return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		for _, table := range []string{"person_attribute_values", "organization_attribute_values"} {
			var isJSONB bool
			if err := tx.QueryRowContext(ctx, `SELECT data_type = 'jsonb' FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ? AND column_name = 'value_json'`, table).Scan(&isJSONB); err != nil {
				return fmt.Errorf("inspect attribute JSON column: %w", err)
			}
			if isJSONB {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` ALTER COLUMN value_json TYPE JSON USING value_json::JSON`); err != nil {
					return fmt.Errorf("convert attribute JSON column: %w", err)
				}
			}
		}
		return nil
	})
}

func (s *Store) migrateAttributeValueJSONSQLite(ctx context.Context) error {
	return s.rebuildSQLiteTables(ctx, migrateAttributeValueJSONTables)
}

func (s *Store) rebuildSQLiteTables(ctx context.Context, rebuild func(context.Context, *sql.Tx) error) (err error) {
	if writableSnapshot(ctx, s.db.DB) != nil {
		return nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer func() {
		_, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`)
		err = errors.Join(err, restoreErr)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := rebuild(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateAttributeValueJSONTables(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"person_attribute_values", "organization_attribute_values"} {
		var definition string
		if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&definition); err != nil {
			return fmt.Errorf("inspect %s: %w", table, err)
		}
		if strings.Contains(definition, "value_json        TEXT") {
			continue
		}
		var sequence int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = ?), 0)`, table).Scan(&sequence); err != nil {
			return fmt.Errorf("inspect %s sequence: %w", table, err)
		}
		indexes, err := sqliteIndexDefinitions(ctx, tx, table)
		if err != nil {
			return fmt.Errorf("inspect %s indexes: %w", table, err)
		}
		columns, err := dbschema.SQLiteColumns(ctx, tx, "main", table)
		if err != nil {
			return err
		}
		start := strings.Index(definition, "(")
		if start < 0 || !strings.Contains(definition, "value_json        JSON") {
			return fmt.Errorf("unexpected schema for %s", table)
		}
		temp := table + "_json_upgrade"
		definition = "CREATE TABLE " + temp + " " + strings.Replace(definition[start:], "value_json        JSON", "value_json        TEXT", 1)
		columnList := strings.Join(dbschema.QuoteIdentifiers(columns), ", ")
		for _, statement := range []string{definition, `INSERT INTO ` + temp + ` (` + columnList + `) SELECT ` + columnList + ` FROM ` + table, `UPDATE ` + temp + ` SET value_json = CAST(value_json AS TEXT) WHERE value_json IS NOT NULL`, `DROP TABLE ` + table, `ALTER TABLE ` + temp + ` RENAME TO ` + table} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("rebuild %s: %w", table, err)
			}
		}
		if err := dbschema.AdvanceSQLiteSequence(ctx, tx, table, sequence); err != nil {
			return fmt.Errorf("restore %s sequence: %w", table, err)
		}
		for _, index := range indexes {
			if _, err := tx.ExecContext(ctx, index); err != nil {
				return fmt.Errorf("restore %s index: %w", table, err)
			}
		}
	}
	var violations int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_check('person_merge_review_candidates') WHERE parent = 'person_attribute_values'`).Scan(&violations); err != nil {
		return err
	}
	if violations != 0 {
		return errors.New("attribute JSON migration left dangling references")
	}
	return nil
}

func sqliteIndexDefinitions(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL`, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var indexes []string
	for rows.Next() {
		var sql string
		if err := rows.Scan(&sql); err != nil {
			return nil, err
		}
		indexes = append(indexes, sql)
	}
	return indexes, rows.Err()
}
