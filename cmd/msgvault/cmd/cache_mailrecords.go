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
	// message or its conversation changed at or after Since, or a body edit
	// was journaled after JournalAfter. The journal also covers edits that
	// committed after the previous build's snapshot with an older timestamp.
	KeepThrough  int64
	Since        time.Time
	JournalAfter int64
}

// Check the cheap envelope marker first. Decode the envelope only for a
// single message, so a nested provider field cannot create a record.
const messageRecordCandidate = `(instr(m.metadata, '"imported_records"') > 0 OR
	(COALESCE(m.message_type, '') IN ('', 'email') AND EXISTS (
		SELECT 1 FROM message_bodies b WHERE b.message_id = m.id
			AND length(CAST(b.body_html AS BLOB)) <= ?
			AND instr(lower(b.body_html), 'application/ld+json') > 0)))`

// stageMailRecords stages the complete message_records dataset from the
// pinned snapshot: kept committed rows plus fresh extractions for new and
// changed messages. Bodies are read one message at a time by primary key.
// It reports whether the staged rows can differ from the committed dataset.
func stageMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, analyticsDir string,
	refresh mailRecordsRefresh, through int64,
) (changedAny bool, err error) {
	db := snapshot.DuckDB()
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_message_records AS "+query.MessageRecordsSchemaSQL); err != nil {
		return false, fmt.Errorf("create message records: %w", err)
	}
	var bodies int
	if err := snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'message_bodies'`).Scan(&bodies); err != nil {
		return false, fmt.Errorf("inspect message bodies: %w", err)
	}
	if bodies == 0 {
		return false, nil
	}
	after := int64(0)
	changedAny = true
	var changed, reread []int64
	if refresh.KeepThrough > 0 {
		pattern := filepath.Join(analyticsDir, tableMessageRecords, "*.parquet")
		// Without committed records every message is extracted again.
		if files, err := filepath.Glob(pattern); err == nil && len(files) > 0 {
			since := refresh.Since.UTC().Format(time.DateTime)
			journaled := ""
			var journal int
			if err := snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
				WHERE type = 'table' AND name = 'cache_related_change_journal'`).Scan(&journal); err != nil {
				return false, fmt.Errorf("inspect related-change journal: %w", err)
			}
			if journal > 0 {
				journaled = fmt.Sprintf(` OR m.id IN (SELECT message_id FROM cache_related_change_journal
					WHERE dataset = 'message_records' AND seq > %d)`, refresh.JournalAfter)
			}
			retitled, err := retitledConversations(ctx, snapshot, analyticsDir)
			if err != nil {
				return false, err
			}
			changedWhere := `m.id <= ? AND (datetime(m.last_modified) >= datetime(?)
				OR m.conversation_id IN (SELECT value FROM json_each(?))` + journaled + `)`
			if err := queryIDs(ctx, snapshot, &changed, `SELECT m.id FROM messages m WHERE `+changedWhere,
				refresh.KeepThrough, since, retitled); err != nil {
				return false, fmt.Errorf("read changed message records: %w", err)
			}
			// Withdrawn records drop out even if there is no longer any
			// evidence to read on the changed message.
			if err := queryIDs(ctx, snapshot, &reread, `SELECT m.id FROM messages m WHERE `+changedWhere+`
				AND `+messageRecordCandidate, refresh.KeepThrough, since, retitled, mailrecords.MaxHTMLBytes); err != nil {
				return false, fmt.Errorf("read changed message records: %w", err)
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
				return false, fmt.Errorf("keep committed message records: %w", err)
			}
			after = refresh.KeepThrough
			changedAny = len(changed) > 0
		}
	}
	for _, id := range reread {
		if err := stageMessageRecords(ctx, snapshot, id); err != nil {
			return false, err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var ids []int64
		if err := queryIDs(ctx, snapshot, &ids, `SELECT m.id FROM messages m
			WHERE m.id > ? AND m.id <= ? AND `+exportableMessageWhere("m")+` AND `+messageRecordCandidate+`
			ORDER BY m.id LIMIT 128`, after, through, mailrecords.MaxHTMLBytes); err != nil {
			return false, fmt.Errorf("read message records candidates: %w", err)
		}
		if len(ids) == 0 {
			return changedAny, nil
		}
		changedAny = true
		for _, id := range ids {
			if err := stageMessageRecords(ctx, snapshot, id); err != nil {
				return false, err
			}
		}
		after = ids[len(ids)-1]
	}
}

// retitledConversations returns, as a JSON array, the conversations whose
// title differs from the committed cache. Titles feed the credential check,
// and comparing them catches renames whatever their timestamps say.
func retitledConversations(ctx context.Context, snapshot *cacheSourceSnapshot, analyticsDir string) (string, error) {
	pattern := filepath.Join(analyticsDir, tableConversations, "*.parquet")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return "", fmt.Errorf("list committed conversations: %w", err)
	}
	if len(files) == 0 {
		return "[]", nil
	}
	var committedJSON, currentJSON string
	if err := snapshot.DuckDB().QueryRowContext(ctx, `SELECT COALESCE(CAST(json_group_object(id, titles) AS VARCHAR), '{}')
		FROM (SELECT CAST(id AS VARCHAR) AS id, list(DISTINCT title) AS titles
			FROM read_parquet('`+quoteCacheSQL(filepath.ToSlash(pattern))+`') GROUP BY id)`).Scan(&committedJSON); err != nil {
		return "", fmt.Errorf("read committed conversation titles: %w", err)
	}
	if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(json_group_object(id, COALESCE(title, '')), '{}')
		FROM conversations`).Scan(&currentJSON); err != nil {
		return "", fmt.Errorf("read conversation titles: %w", err)
	}
	var committed map[string][]string
	var current map[string]string
	if err := json.Unmarshal([]byte(committedJSON), &committed, jsontext.AllowInvalidUTF8(true)); err != nil {
		return "", fmt.Errorf("decode committed conversation titles: %w", err)
	}
	if err := json.Unmarshal([]byte(currentJSON), &current, jsontext.AllowInvalidUTF8(true)); err != nil {
		return "", fmt.Errorf("decode conversation titles: %w", err)
	}
	retitled := []string{}
	for id, titles := range committed {
		if title, ok := current[id]; ok && (len(titles) != 1 || titles[0] != title) {
			retitled = append(retitled, id)
		}
	}
	return "[" + strings.Join(retitled, ",") + "]", nil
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
	var filenames, metadata, messageType string
	var eligible bool
	if err := snapshot.QueryRowContext(ctx, `SELECT COALESCE(m.subject, ''), COALESCE(m.snippet, ''),
			COALESCE((SELECT c.title FROM conversations c WHERE c.id = m.conversation_id), ''),
			COALESCE(b.body_text, ''), COALESCE(b.body_html, ''), COALESCE(m.metadata, ''), COALESCE(m.message_type, ''),
			(SELECT COALESCE(json_group_array(COALESCE(a.filename, '')), '[]') FROM attachments a WHERE a.message_id = m.id),
			`+exportableMessageWhere("m")+` AND COALESCE(length(CAST(b.body_html AS BLOB)), 0) <= ?
		FROM messages m LEFT JOIN message_bodies b ON b.message_id = m.id
		WHERE m.id = ?`, mailrecords.MaxHTMLBytes, id).Scan(&content.Subject, &content.Snippet, &content.Title,
		&content.Text, &content.HTML, &metadata, &messageType, &filenames, &eligible); err != nil {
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
	imported := mailrecords.ImportedFromMetadata(metadata)
	if len(imported) == 0 && messageType != "" && messageType != "email" {
		return nil
	}
	result := mailrecords.Extract(mailrecords.Input{Text: content.Text, HTML: content.HTML, Imported: imported})
	for _, record := range result.Records {
		extra, err := json.Marshal(record, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("encode message record %d: %w", id, err)
		}
		basis := record.Source
		if basis == "json_ld" {
			basis = "jsonld"
		}
		args := []any{id, mailrecords.Kind(record.Type), basis}
		for _, name := range messageRecordColumns {
			args = append(args, messageRecordValue(name, record.Fields[name].Value))
		}
		args = append(args, record.Dropped, result.ExtractorVersion, string(extra))
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		if _, err := snapshot.DuckDB().ExecContext(ctx, "INSERT INTO tmp_message_records VALUES ("+placeholders+")", args...); err != nil {
			return fmt.Errorf("stage message record %d: %w", id, err)
		}
	}
	return nil
}

// messageRecordValue passes typed decimals as text for DuckDB to cast. The
// timestamp columns become instants, so a date-only value is UTC midnight on
// every computer; other text, such as a date-shaped order number, is kept.
func messageRecordValue(column string, value any) any {
	switch v := value.(type) {
	case jsontext.Value:
		return string(v)
	case string:
		if column != "starts_at" && column != "ends_at" {
			return v
		}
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
