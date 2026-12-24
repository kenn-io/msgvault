package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Keep references to conversations pointed at the replacement table while
// SQLite renames the original. Copy explicit IDs to seed sqlite_sequence.
func (s *Store) migrateConversationIDs(ctx context.Context) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF; PRAGMA legacy_alter_table = ON"); err != nil {
		return err
	}
	defer func() {
		// Restore connection settings even if the upgrade was canceled.
		_, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA legacy_alter_table = OFF; PRAGMA foreign_keys = ON")
		err = errors.Join(err, restoreErr)
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var ddl string
	err = tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='conversations'").Scan(&ddl)
	if errors.Is(err, sql.ErrNoRows) || strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
		return nil
	}
	if err != nil {
		return err
	}
	key := "INTEGER PRIMARY KEY"
	pos := strings.Index(strings.ToUpper(ddl), key)
	if pos < 0 {
		return fmt.Errorf("unexpected conversations primary key")
	}
	pos += len(key)
	ddl = ddl[:pos] + " AUTOINCREMENT" + ddl[pos:]
	rows, err := tx.QueryContext(ctx, "SELECT sql FROM sqlite_master WHERE tbl_name='conversations' AND type IN ('index','trigger') AND sql IS NOT NULL")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	statements := []string{
		"ALTER TABLE conversations RENAME TO conversations_old",
		ddl,
		"INSERT INTO conversations SELECT * FROM conversations_old",
		"DROP TABLE conversations_old",
	}
	for rows.Next() {
		var statement string
		if err := rows.Scan(&statement); err != nil {
			return err
		}
		statements = append(statements, statement)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}
