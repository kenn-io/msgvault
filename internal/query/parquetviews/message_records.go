package parquetviews

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/duckdbutil"
)

// MessageRecordsSchemaSQL is the message_records Parquet shape. The archive
// stores no extracted records; the cache builder and cache fixtures share it.
const MessageRecordsSchemaSQL = `SELECT
	NULL::BIGINT AS message_id, NULL::VARCHAR AS kind, NULL::VARCHAR AS basis,
	NULL::VARCHAR AS merchant, NULL::VARCHAR AS order_number,
	NULL::DECIMAL(22,4) AS amount, NULL::VARCHAR AS currency,
	NULL::VARCHAR AS tracking_number, NULL::VARCHAR AS carrier,
	NULL::VARCHAR AS status, NULL::TIMESTAMPTZ AS starts_at,
	NULL::TIMESTAMPTZ AS ends_at, NULL::VARCHAR AS origin,
	NULL::VARCHAR AS destination, NULL::VARCHAR AS confirmation_code,
	NULL::INTEGER AS dropped, NULL::VARCHAR AS extractor_version,
	NULL::JSON AS extra WHERE FALSE`

// createMessageRecordsView exposes records only for messages the messages
// view shows, so conversation policy applies to them as well. A directory
// without records files reads as an empty view.
func createMessageRecordsView(ctx context.Context, db *sql.DB, analyticsDir string) error {
	pattern := filepath.Join(analyticsDir, DatasetMessageRecords, "*.parquet")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return fmt.Errorf("find message records: %w", err)
	}
	source := "(" + MessageRecordsSchemaSQL + ")"
	if len(files) > 0 {
		source = "read_parquet('" + strings.ReplaceAll(filepath.ToSlash(pattern), "'", "''") + "')"
	}
	if _, err := (duckdbutil.DB{DB: db}).ExecContext(ctx, `CREATE OR REPLACE VIEW message_records AS
		SELECT * FROM `+source+`
		WHERE message_id IN (SELECT id FROM messages)`); err != nil {
		return fmt.Errorf("create message records view: %w", err)
	}
	return nil
}
