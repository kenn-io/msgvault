package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/verification"
)

// messageRecordColumns are the record fields with their own column; extra
// keeps every record whole, with its trust and markup_only hints.
var messageRecordColumns = strings.Fields(`merchant order_number amount currency
	tracking_number carrier status starts_at ends_at origin destination confirmation_code`)

// stageMailRecords extracts records for exportable email in (after, through]
// from the pinned snapshot. Bodies are read one message at a time by primary
// key, and only when the HTML carries the JSON-LD marker within the extractor's
// size limit.
func stageMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, after, through int64) error {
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
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Read a batch of IDs as one value so no SQLite reader stays open
		// while DuckDB writes on the same snapshot connection.
		var encoded string
		if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(json_group_array(id), '[]') FROM (
			SELECT m.id FROM messages m
			WHERE m.id > ? AND m.id <= ? AND m.message_type = 'email' AND `+exportableMessageWhere("m")+`
			AND EXISTS (SELECT 1 FROM message_bodies b WHERE b.message_id = m.id
				AND length(CAST(b.body_html AS BLOB)) <= ?
				AND instr(lower(b.body_html), 'application/ld+json') > 0)
			ORDER BY m.id LIMIT 128)`, after, through, mailrecords.MaxHTMLBytes).Scan(&encoded); err != nil {
			return fmt.Errorf("read message records candidates: %w", err)
		}
		var ids []int64
		if err := json.Unmarshal([]byte(encoded), &ids); err != nil {
			return fmt.Errorf("decode message records candidates: %w", err)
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

func stageMessageRecords(ctx context.Context, snapshot *cacheSourceSnapshot, id int64) error {
	var content verification.Content
	var filenames string
	if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(m.subject, ''), COALESCE(m.snippet, ''),
			COALESCE((SELECT c.title FROM conversations c WHERE c.id = m.conversation_id), ''),
			COALESCE(b.body_text, ''), COALESCE(b.body_html, ''),
			(SELECT COALESCE(json_group_array(COALESCE(a.filename, '')), '[]') FROM attachments a WHERE a.message_id = m.id)
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.id = ?`, id).Scan(&content.Subject, &content.Snippet, &content.Title,
		&content.Text, &content.HTML, &filenames); err != nil {
		return fmt.Errorf("read message records content %d: %w", id, err)
	}
	if err := json.Unmarshal([]byte(filenames), &content.Filenames); err != nil {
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

// messageRecordValue passes typed decimals as text for DuckDB to cast.
func messageRecordValue(value any) any {
	if number, ok := value.(jsontext.Value); ok {
		return string(number)
	}
	return value
}

func exportMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, root string) error {
	return copyParquet(ctx, snapshot.DuckDB(), filepath.Join(root, tableMessageRecords),
		tableMessageRecords+".parquet", "SELECT * FROM tmp_message_records ORDER BY message_id")
}
