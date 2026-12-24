package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/sqliteutil"
)

// These indexes deliberately exclude bodies and keep fields separate. Folding
// before case-sensitive tokenization uses the same Unicode rules as metadata
// LIKE predicates; the query engine still verifies every candidate with LIKE.
// Searches need only candidate rowids, so the indexes are contentless and
// store no second copy of the folded text.
// Version 3 folds accents in the participant and recipient indexes only.
const metadataFTSUnchangedIndexes = 1

var metadataFTSIndexes = []struct {
	table, index string
	columns      []string
}{
	{"messages", "messages_metadata_fts", []string{"subject", "snippet"}},
	{"participants", "participants_metadata_fts", []string{"email_address", "display_name", "phone_number"}},
	{"message_recipients", "recipients_metadata_fts", []string{"display_name", "email_address"}},
}

// metadataFTSReady reports whether all version-3 metadata FTS virtual tables
// and triggers exist and pass a lightweight MATCH probe.
func metadataFTSReady(ctx context.Context, q contextRowQuerier) (bool, error) {
	var version string
	err := q.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if version != "3" {
		return false, nil
	}
	for _, idx := range metadataFTSIndexes {
		for _, name := range []string{idx.index, idx.index + "_insert", idx.index + "_update", idx.index + "_delete"} {
			var count int
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name=?`, name).Scan(&count); err != nil {
				return false, err
			}
			if count != 1 {
				return false, nil
			}
		}
	}
	for _, idx := range metadataFTSIndexes {
		var id int64
		err := q.QueryRowContext(ctx, "SELECT rowid FROM "+idx.index+" WHERE "+idx.index+` MATCH '"msgvault-index-probe"' LIMIT 1`).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("probe %s: %w", idx.index, err)
		}
	}
	return true, nil
}

// metadataFTSNeedsWork reports whether ensureMetadataFTS must mutate triggers,
// virtual tables, or archive_metadata. It runs read-only queries so steady-state
// startups avoid write transactions and PrepareSchemaForDaemonContext can defer
// full rebuilds without blocking HTTP startup. Callers ensure SQLite backend.
func (s *Store) metadataFTSNeedsWork(ctx context.Context, available bool) (bool, error) {
	if available {
		ready, err := metadataFTSReady(ctx, s.db)
		return !ready, err
	}
	var version string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil {
		return true, nil
	}
	for _, idx := range metadataFTSIndexes {
		for _, event := range []string{"insert", "update", "delete"} {
			var count int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name=?`, idx.index+"_"+event).Scan(&count); err != nil {
				return false, err
			}
			if count > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// ensureMetadataFTS publishes readiness only after a complete backfill and
// trigger installation in one transaction. Missing objects force a rebuild.
// A no-FTS setup removes the triggers without opening unloaded virtual tables;
// a later capable setup rebuilds all writes made while indexing was disabled.
func (s *Store) ensureMetadataFTS(ctx context.Context, available bool) error {
	if s.IsPostgreSQL() {
		return nil
	}
	return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if available {
			ready, err := metadataFTSReady(ctx, tx)
			if err != nil {
				return err
			}
			if ready {
				return nil
			}
		}
		var version string
		err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		preserve := available && (version == "1" || version == "2")
		for _, idx := range metadataFTSIndexes[:metadataFTSUnchangedIndexes] {
			for _, name := range []string{idx.index, idx.index + "_insert", idx.index + "_update", idx.index + "_delete"} {
				var count int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name=?`, name).Scan(&count); err != nil {
					return err
				}
				preserve = preserve && count == 1
			}
		}
		if preserve {
			for _, idx := range metadataFTSIndexes[:metadataFTSUnchangedIndexes] {
				var id int64
				err := tx.QueryRowContext(ctx, "SELECT rowid FROM "+idx.index+" WHERE "+idx.index+` MATCH '"msgvault-index-probe"' LIMIT 1`).Scan(&id)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("probe %s: %w", idx.index, err)
				}
			}
		}
		indexes := metadataFTSIndexes
		if preserve {
			indexes = indexes[metadataFTSUnchangedIndexes:]
		}
		for _, idx := range indexes {
			for _, event := range []string{"insert", "update", "delete"} {
				if _, err := tx.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+idx.index+"_"+event); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='metadata_fts_version'`); err != nil {
			return err
		}
		if !available {
			return nil
		}
		for _, idx := range indexes {
			if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+idx.index); err != nil {
				return err
			}
			columns := strings.Join(idx.columns, ", ")
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE VIRTUAL TABLE %s USING fts5(%s, tokenize='trigram case_sensitive 1', detail=full, content='', contentless_delete=1)`, idx.index, columns)); err != nil {
				return err
			}
			fn := sqliteutil.FoldFunction
			if idx.table == "messages" {
				fn = sqliteutil.UnicodeLowerFunction
			}
			folded := func(prefix string) string {
				values := make([]string, len(idx.columns))
				for i, col := range idx.columns {
					values[i] = fn + "(COALESCE(" + prefix + col + ", ''))"
				}
				return strings.Join(values, ", ")
			}
			insert := func(prefix string) string {
				return fmt.Sprintf("INSERT INTO %s(rowid, %s) VALUES(%sid, %s);", idx.index, columns, prefix, folded(prefix))
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s(rowid, %s) SELECT id, %s FROM %s", idx.index, columns, folded(""), idx.table)); err != nil {
				return err
			}
			changed := []string{"old.id IS NOT new.id"}
			for _, col := range idx.columns {
				changed = append(changed, "old."+col+" IS NOT new."+col)
			}
			triggerSQL := fmt.Sprintf(`
    CREATE TRIGGER %s_insert AFTER INSERT ON %s BEGIN %s END;
    CREATE TRIGGER %s_delete AFTER DELETE ON %s BEGIN DELETE FROM %s WHERE rowid=old.id; END;
    CREATE TRIGGER %s_update AFTER UPDATE OF id, %s ON %s
    WHEN %s BEGIN DELETE FROM %s WHERE rowid=old.id; %s END;
   `, idx.index, idx.table, insert("new."), idx.index, idx.table, idx.index,
				idx.index, columns, idx.table, strings.Join(changed, " OR "), idx.index, insert("new."))
			if _, err := tx.ExecContext(ctx, triggerSQL); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('metadata_fts_version','3')`)
		return err
	})
}
