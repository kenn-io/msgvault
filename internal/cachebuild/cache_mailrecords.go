package cachebuild

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/verification"
)

// messageRecordColumns are the record fields with their own column; extra
// keeps every record whole, with its trust and markup_only hints.
var messageRecordColumns = strings.Fields(`merchant order_number amount currency
	tracking_number carrier status starts_at ends_at origin destination confirmation_code`)

// StageMessageRecordsHook is a deterministic test seam invoked whenever
// stageMessageRecords reads a message body to extract records.
var StageMessageRecordsHook func(messageID int64)

// mailRecordsRefresh says which committed records an incremental build keeps.
// A zero value re-extracts every message.
type mailRecordsRefresh struct {
	// Committed records for messages at or below this ID are kept unless the
	// message or its conversation changed at or after Since, or a body or
	// attachment edit was journaled after JournalAfter. The journal also
	// covers edits that committed after the previous build's snapshot with an
	// older timestamp.
	KeepThrough  int64
	Since        time.Time
	JournalAfter int64
	// Reason explains why the caller requested full extraction when KeepThrough is 0.
	Reason string
	// ShowProgress prints a progress line before reading any message bodies.
	ShowProgress bool
}

// Check the cheap envelope marker first. Decode the envelope only for a
// single message, so a nested provider field cannot create a record.
const messageRecordCandidate = `(instr(COALESCE(m.metadata, ''), '"imported_records"') > 0 OR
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
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_message_records AS "+parquetviews.MessageRecordsSchemaSQL); err != nil {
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
	if through <= 0 {
		return true, nil
	}
	after := int64(0)
	changedAny = true
	fullReason := refresh.Reason
	var changed, reread []int64
	if refresh.KeepThrough > 0 {
		files, globErr := duckdbutil.ListParquetFiles(filepath.Join(analyticsDir, tableMessageRecords), false)
		if globErr != nil {
			return false, fmt.Errorf("list committed message records: %w", globErr)
		}
		// Without committed records every message is extracted again.
		if len(files) == 0 {
			fullReason = "no committed message_records files"
		} else {
			var journal int
			if err := snapshot.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
				WHERE type = 'table' AND name = 'cache_related_change_journal'`).Scan(&journal); err != nil {
				return false, fmt.Errorf("inspect related-change journal: %w", err)
			}
			fullInvalidated := false
			if journal > 0 {
				if err := snapshot.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cache_related_change_journal
					WHERE dataset IN ('message_records', 'attachments') AND message_id = 0 AND seq > ?)`,
					refresh.JournalAfter).Scan(&fullInvalidated); err != nil {
					return false, fmt.Errorf("inspect message-records invalidation: %w", err)
				}
			}
			if fullInvalidated {
				fullReason = "journal requested full message_records refresh"
			} else {
				since := refresh.Since.UTC().Format(time.DateTime)
				journaled := ""
				recordJournaled := ""
				if journal > 0 {
					journaled = fmt.Sprintf(` OR m.id IN (SELECT message_id FROM cache_related_change_journal
						WHERE dataset IN ('message_records', 'attachments') AND message_id > 0 AND seq > %d)`, refresh.JournalAfter)
					recordJournaled = fmt.Sprintf(` OR m.id IN (SELECT message_id FROM cache_related_change_journal
						WHERE dataset = 'message_records' AND message_id > 0 AND seq > %d)`, refresh.JournalAfter)
				}
				retitled, err := retitledConversations(ctx, snapshot, analyticsDir)
				if err != nil {
					return false, err
				}
				// Skip attachment-only changes on unrelated non-email chat messages, while
				// still tracking emails, messages carrying imported_records, and messages
				// with explicit message_records journal entries (including withdrawals).
				changedWhere := `m.id <= ? AND (COALESCE(m.message_type, '') IN ('', 'email')
					OR instr(COALESCE(m.metadata, ''), '"imported_records"') > 0 OR m.conversation_id IN (SELECT value FROM json_each(?))` + recordJournaled + `)
					AND (datetime(m.last_modified) >= datetime(?)
					OR m.conversation_id IN (SELECT value FROM json_each(?))` + journaled + `)`
				if err := queryIDs(ctx, snapshot, &changed, `SELECT m.id FROM messages m WHERE `+changedWhere,
					refresh.KeepThrough, retitled, since, retitled); err != nil {
					return false, fmt.Errorf("read changed message records: %w", err)
				}
				if journal > 0 {
					factChanged, err := changedMailFactIDs(ctx, snapshot, analyticsDir, refresh.KeepThrough, refresh.JournalAfter)
					if err != nil {
						return false, err
					}
					if len(factChanged) > 0 {
						changed = append(changed, factChanged...)
						slices.Sort(changed)
						changed = slices.Compact(changed)
					}
				}
				if len(changed) > 0 {
					changedJSON, err := json.Marshal(changed)
					if err != nil {
						return false, fmt.Errorf("encode changed message record IDs: %w", err)
					}
					// Only changed exportable candidates can produce records again;
					// the rest just drop their old rows.
					if err := queryIDs(ctx, snapshot, &reread, `SELECT m.id FROM messages m
						WHERE m.id IN (SELECT value FROM json_each(?)) AND `+exportableMessageWhere("m")+`
						AND `+messageRecordCandidate,
						string(changedJSON), mailrecords.MaxHTMLBytes); err != nil {
						return false, fmt.Errorf("read changed message records: %w", err)
					}
				}
				keep := fmt.Sprintf("INSERT INTO tmp_message_records SELECT * FROM read_parquet('%s', hive_partitioning=false) WHERE message_id <= %d",
					quoteCacheSQL(duckdbutil.ParquetGlob(analyticsDir, tableMessageRecords, "*.parquet")), refresh.KeepThrough)
				if len(changed) > 0 {
					if err := stageChangedMailRecordIDs(ctx, db, changed); err != nil {
						return false, err
					}
					keep += " AND message_id NOT IN (SELECT message_id FROM tmp_changed_mail_records)"
				}
				if _, err := db.ExecContext(ctx, keep); err != nil {
					return false, fmt.Errorf("keep committed message records: %w", err)
				}
				if len(changed) > 0 {
					if _, err := db.ExecContext(ctx, "DROP TABLE tmp_changed_mail_records"); err != nil {
						return false, fmt.Errorf("drop changed message records temp table: %w", err)
					}
				}
				after = refresh.KeepThrough
				changedAny = len(changed) > 0
				fullReason = ""
			}
		}
	}
	if after == 0 {
		if fullReason == "" {
			fullReason = "full extraction requested"
		}
		slog.InfoContext(ctx, "re-extracting all message_records", "reason", fullReason)
	}
	stageStart := time.Now()
	if refresh.ShowProgress {
		if after == 0 {
			fmt.Printf("  %-25s (full: %s)", "message_records scan...", fullReason)
		} else {
			fmt.Printf("  %-25s", "message_records scan...")
		}
		defer func() {
			if err != nil {
				fmt.Println()
				return
			}
			fmt.Printf(" done (%s)\n", time.Since(stageStart).Round(time.Millisecond))
		}()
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

func stageChangedMailRecordIDs(ctx context.Context, db sqlRunner, ids []int64) error {
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_changed_mail_records (message_id BIGINT)"); err != nil {
		return fmt.Errorf("create changed message records temp table: %w", err)
	}
	values := make([]string, 0, 1000)
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO tmp_changed_mail_records VALUES "+strings.Join(values, ",")); err != nil {
			return fmt.Errorf("populate changed message records temp table: %w", err)
		}
		values = values[:0]
		return nil
	}
	for _, id := range ids {
		values = append(values, "("+strconv.FormatInt(id, 10)+")")
		if len(values) == 1000 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// changedMailFactIDs inspects email messages with journaled message_facts
// entries and returns only those whose record-relevant fields (exportability,
// email type, subject, snippet, or conversation_id) differ from committed
// messages Parquet shards. This catches edits written before the previous
// build's snapshot that committed afterward with an older last_modified
// timestamp, without re-extracting bodies for unrelated metadata updates such
// as account attribution or is_from_me refreshes.
func changedMailFactIDs(
	ctx context.Context,
	snapshot *cacheSourceSnapshot,
	analyticsDir string,
	keepThrough, journalAfter int64,
) ([]int64, error) {
	rows, err := snapshot.QueryContext(ctx, `SELECT m.id,
		CASE WHEN `+exportableMessageWhere("m")+` THEN 1 ELSE 0 END,
		COALESCE(m.subject, ''), COALESCE(m.snippet, ''), m.conversation_id
		FROM messages m
		WHERE m.id <= ? AND COALESCE(m.message_type, '') IN ('', 'email')
		  AND m.id IN (SELECT message_id FROM cache_related_change_journal
			WHERE dataset = 'message_facts' AND message_id > 0 AND seq > ?)`,
		keepThrough, journalAfter)
	if err != nil {
		return nil, fmt.Errorf("read journaled message_facts candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type factRow struct {
		id             int64
		exportable     bool
		subject        string
		snippet        string
		conversationID sql.NullInt64
	}
	var candidates []factRow
	for rows.Next() {
		var r factRow
		var exp int
		if err := rows.Scan(&r.id, &exp, &r.subject, &r.snippet, &r.conversationID); err != nil {
			return nil, fmt.Errorf("scan journaled message_facts candidate: %w", err)
		}
		r.exportable = exp != 0
		r.subject = textutil.SanitizeUTF8(r.subject)
		r.snippet = textutil.SanitizeUTF8(r.snippet)
		candidates = append(candidates, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate journaled message_facts candidates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close journaled message_facts candidates: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	files, err := duckdbutil.ListParquetFiles(filepath.Join(analyticsDir, TableMessages), true)
	if err != nil {
		return nil, fmt.Errorf("list committed messages for mail records check: %w", err)
	}
	if len(files) == 0 {
		ids := make([]int64, len(candidates))
		for i, c := range candidates {
			ids[i] = c.id
		}
		return ids, nil
	}

	db := snapshot.DuckDB()
	if _, err := db.ExecContext(ctx, `CREATE TEMP TABLE tmp_mail_fact_checks (
		id BIGINT,
		exportable BOOLEAN,
		subject VARCHAR,
		snippet VARCHAR,
		conversation_id BIGINT
	)`); err != nil {
		return nil, fmt.Errorf("create mail fact checks temp table: %w", err)
	}
	defer func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS tmp_mail_fact_checks") }()

	const batchSize = 500
	for start := 0; start < len(candidates); start += batchSize {
		batch := candidates[start:min(start+batchSize, len(candidates))]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)*5)
		for i, c := range batch {
			placeholders[i] = "(?, ?, ?, ?, ?)"
			var conv any
			if c.conversationID.Valid {
				conv = c.conversationID.Int64
			}
			args = append(args, c.id, c.exportable, c.subject, c.snippet, conv)
		}
		if _, err := db.ExecContext(ctx,
			"INSERT INTO tmp_mail_fact_checks VALUES "+strings.Join(placeholders, ","),
			args...,
		); err != nil {
			return nil, fmt.Errorf("populate mail fact checks temp table: %w", err)
		}
	}

	parquetPattern := quoteCacheSQL(duckdbutil.ParquetGlob(analyticsDir, TableMessages, "**", "*.parquet"))
	diffRows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT s.id
		FROM tmp_mail_fact_checks s
		LEFT JOIN read_parquet('%s', hive_partitioning=false) c ON c.id = s.id
		WHERE (NOT s.exportable AND c.id IS NOT NULL)
		   OR (s.exportable AND (
		       c.id IS NULL
		       OR COALESCE(c.message_type, '') NOT IN ('', 'email')
		       OR COALESCE(c.subject, '') <> s.subject
		       OR COALESCE(c.snippet, '') <> s.snippet
		       OR c.conversation_id IS DISTINCT FROM s.conversation_id
		   ))
	`, parquetPattern))
	if err != nil {
		return nil, fmt.Errorf("compare journaled message_facts against committed cache: %w", err)
	}
	defer func() { _ = diffRows.Close() }()
	var changed []int64
	for diffRows.Next() {
		var id int64
		if err := diffRows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan changed mail fact id: %w", err)
		}
		changed = append(changed, id)
	}
	if err := diffRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate changed mail fact ids: %w", err)
	}
	if err := diffRows.Close(); err != nil {
		return nil, fmt.Errorf("close changed mail fact ids: %w", err)
	}
	return changed, nil
}

// retitledConversations returns, as a JSON array, the conversations whose
// title differs from the committed cache. Titles feed the credential check,
// and comparing them catches renames whatever their timestamps say.
func retitledConversations(ctx context.Context, snapshot *cacheSourceSnapshot, analyticsDir string) (string, error) {
	files, err := duckdbutil.ListParquetFiles(filepath.Join(analyticsDir, TableConversations), false)
	if err != nil {
		return "", fmt.Errorf("list committed conversations: %w", err)
	}
	if len(files) == 0 {
		return "[]", nil
	}
	var committedJSON, currentJSON string
	if err := snapshot.DuckDB().QueryRowContext(ctx, `SELECT COALESCE(CAST(json_group_object(id, titles) AS VARCHAR), '{}')
		FROM (SELECT CAST(id AS VARCHAR) AS id, list(DISTINCT title) AS titles
			FROM read_parquet('`+quoteCacheSQL(duckdbutil.ParquetGlob(analyticsDir, TableConversations, "*.parquet"))+`', hive_partitioning=false) GROUP BY id)`).Scan(&committedJSON); err != nil {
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
	if StageMessageRecordsHook != nil {
		StageMessageRecordsHook(id)
	}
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
	if mailrecords.WithholdsImported(content, imported) {
		return nil
	}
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

func exportMailRecords(ctx context.Context, snapshot *cacheSourceSnapshot, export cacheExport) error {
	return export.dataset(ctx, snapshot.DuckDB(), tableMessageRecords,
		tableMessageRecords+".parquet", `SELECT r.* FROM tmp_message_records r
		WHERE EXISTS (
			SELECT 1 FROM sqlite_db.messages m
			WHERE m.id = r.message_id
			  AND (r.basis = 'import' OR m.message_type IS NULL OR m.message_type IN ('', 'email'))
			  AND `+exportableMessageWhere("m")+`
		)
		ORDER BY r.message_id`)
}
