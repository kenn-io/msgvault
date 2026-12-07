package cmd

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/verification"
)

// messageRecordColumns are the record fields with their own column; extra
// keeps every record whole, with its trust and markup_only hints.
var messageRecordColumns = strings.Fields(`merchant order_number amount currency
	tracking_number carrier status starts_at ends_at origin destination confirmation_code`)

// mailRecordsRefresh says which committed records an incremental build keeps.
// A zero value re-extracts every message.
type mailRecordsRefresh struct {
	// Committed records for messages at or below this ID are kept unless the
	// message or its conversation changed at or after Since.
	KeepThrough int64
	Since       time.Time
}

// stageMailRecords stages the complete message_records dataset from the
// pinned snapshot: kept committed rows plus fresh extractions for new and
// changed email. Bodies are read one message at a time by primary key, and
// only when the HTML carries the JSON-LD marker within the extractor's limit.
func stageMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, analyticsDir string,
	refresh mailRecordsRefresh, through int64,
) error {
	db := snapshot.DuckDB()
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_message_records AS "+query.MessageRecordsSchemaSQL); err != nil {
		return fmt.Errorf("create message records: %w", err)
	}
	var bodies int
	if err := snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'message_bodies'`).Scan(&bodies); err != nil {
		return fmt.Errorf("inspect message bodies: %w", err)
	}
	if bodies == 0 {
		return nil
	}
	after := int64(0)
	var changed, reread []int64
	if refresh.KeepThrough > 0 {
		pattern := filepath.Join(analyticsDir, tableMessageRecords, "*.parquet")
		// Without committed records every message is extracted again.
		if files, err := filepath.Glob(pattern); err == nil && len(files) > 0 {
			since := refresh.Since.UTC().Format(time.DateTime)
			changedWhere := `m.id <= ? AND m.message_type = 'email' AND (datetime(m.last_modified) >= datetime(?)
				OR EXISTS (SELECT 1 FROM conversations c WHERE c.id = m.conversation_id
					AND datetime(c.updated_at) >= datetime(?)))`
			if err := queryIDs(ctx, snapshot, &changed, `SELECT m.id FROM messages m WHERE `+changedWhere,
				refresh.KeepThrough, since, since); err != nil {
				return fmt.Errorf("read changed message records: %w", err)
			}
			// Only changed messages whose body still carries JSON-LD can
			// produce records again; the rest just drop their old rows.
			if err := queryIDs(ctx, snapshot, &reread, `SELECT m.id FROM messages m WHERE `+changedWhere+`
				AND EXISTS (SELECT 1 FROM message_bodies b WHERE b.message_id = m.id
					AND instr(lower(b.body_html), 'application/ld+json') > 0)`,
				refresh.KeepThrough, since, since); err != nil {
				return fmt.Errorf("read changed message records: %w", err)
			}
			keep := fmt.Sprintf("INSERT INTO tmp_message_records SELECT * FROM read_parquet('%s') WHERE message_id <= %d",
				quoteCacheSQL(filepath.ToSlash(pattern)), refresh.KeepThrough)
			if len(changed) > 0 {
				list := make([]string, len(changed))
				for i, id := range changed {
					list[i] = strconv.FormatInt(id, 10)
				}
				keep += " AND message_id NOT IN (" + strings.Join(list, ",") + ")"
			}
			if _, err := db.ExecContext(ctx, keep); err != nil {
				return fmt.Errorf("keep committed message records: %w", err)
			}
			after = refresh.KeepThrough
		}
	}
	for _, id := range reread {
		if err := stageMessageRecords(ctx, snapshot, id); err != nil {
			return err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var ids []int64
		if err := queryIDs(ctx, snapshot, &ids, `SELECT m.id FROM messages m
			WHERE m.id > ? AND m.id <= ? AND m.message_type = 'email' AND `+exportableMessageWhere("m")+`
			AND EXISTS (SELECT 1 FROM message_bodies b WHERE b.message_id = m.id
				AND length(CAST(b.body_html AS BLOB)) <= ?
				AND instr(lower(b.body_html), 'application/ld+json') > 0)
			ORDER BY m.id LIMIT 128`, after, through, mailrecords.MaxHTMLBytes); err != nil {
			return fmt.Errorf("read message records candidates: %w", err)
		}
		if len(ids) == 0 {
			return nil
		}
		for _, id := range ids {
			if err := stageMessageRecords(ctx, snapshot, id); err != nil {
				return err
			}
		}
		after = ids[len(ids)-1]
	}
}

// queryIDs reads a whole ID list as one value, so no SQLite reader stays open
// while DuckDB writes on the same snapshot connection.
func queryIDs(ctx context.Context, snapshot *cacheSourceSnapshot, ids *[]int64, statement string, args ...any) error {
	var encoded string
	if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(id), '[]') FROM (`+statement+`)`,
		args...).Scan(&encoded); err != nil {
		return err
	}
	return json.Unmarshal([]byte(encoded), ids)
}

// stageMessageRecords extracts one message's records when it is still
// exportable and its HTML fits the extractor's limit.
func stageMessageRecords(ctx context.Context, snapshot *cacheSourceSnapshot, id int64) error {
	var content verification.Content
	var filenames string
	var eligible bool
	if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(m.subject, ''), COALESCE(m.snippet, ''),
			COALESCE((SELECT c.title FROM conversations c WHERE c.id = m.conversation_id), ''),
			COALESCE(b.body_text, ''), COALESCE(b.body_html, ''),
			(SELECT COALESCE(json_group_array(COALESCE(a.filename, '')), '[]') FROM attachments a WHERE a.message_id = m.id),
			`+exportableMessageWhere("m")+` AND length(CAST(b.body_html AS BLOB)) <= ?
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.id = ?`, mailrecords.MaxHTMLBytes, id).Scan(&content.Subject, &content.Snippet, &content.Title,
		&content.Text, &content.HTML, &filenames, &eligible); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // A changed message can lose its body row.
		}
		return fmt.Errorf("read message records content %d: %w", id, err)
	}
	if !eligible {
		return nil
	}
	// Damaged filename bytes still count toward the verification check.
	if err := json.Unmarshal([]byte(filenames), &content.Filenames, jsontext.AllowInvalidUTF8(true)); err != nil {
		return fmt.Errorf("decode message records attachments %d: %w", id, err)
	}
	// Never project values from a sign-in code or credential link; this is
	// the check the MCP record reader and the daemon's masking apply.
	if verification.Is(content) {
		return nil
	}
	result := mailrecords.Extract(mailrecords.Input{Text: content.Text, HTML: content.HTML})
	for _, record := range result.Records {
		extra, err := json.Marshal(record, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("encode message record %d: %w", id, err)
		}
		args := []any{id, mailrecords.Kind(record.Type), "jsonld"}
		for _, name := range messageRecordColumns {
			args = append(args, messageRecordValue(record.Fields[name].Value))
		}
		args = append(args, record.Dropped, mailrecords.ExtractorVersion, string(extra))
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		if _, err := snapshot.DuckDB().ExecContext(ctx, "INSERT INTO tmp_message_records VALUES ("+placeholders+")", args...); err != nil {
			return fmt.Errorf("stage message record %d: %w", id, err)
		}
	}
	return nil
}

// messageRecordValue passes typed decimals as text for DuckDB to cast, and
// dates as instants, so a date-only value is UTC midnight on every computer.
func messageRecordValue(value any) any {
	switch v := value.(type) {
	case jsontext.Value:
		return string(v)
	case string:
		if at, err := time.Parse(time.RFC3339, v); err == nil {
			return at.UTC()
		}
		if at, err := time.Parse(time.DateOnly, v); err == nil {
			return at
		}
	}
	return value
}

func exportMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, root string) error {
	return copyParquet(ctx, snapshot.DuckDB(), filepath.Join(root, tableMessageRecords),
		tableMessageRecords+".parquet", "SELECT * FROM tmp_message_records ORDER BY message_id")
}
