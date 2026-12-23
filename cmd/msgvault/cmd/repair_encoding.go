package cmd

import (
	"compress/zlib"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

var repairEncodingCmd = &cobra.Command{
	Use:   "repair-encoding",
	Short: "Repair invalid UTF-8 encoding in message text fields",
	Long: `Scan for messages with invalid UTF-8 and repair them.

This command repairs invalid UTF-8 in:
- Subject
- Body text
- Body HTML
- Snippet
- Participant display names, email addresses, and domains
- Conversation titles and source IDs
- Label names and attachment filenames

For each invalid field, it:
1. Re-parses the raw MIME data to extract text with proper charset handling
2. If re-parsing fails, attempts charset detection (Windows-1252, Latin-1, etc.)
3. As a last resort, replaces invalid bytes with the replacement character

Invalid RFC 822 Message-ID values are reported and left unchanged because
replacing bytes could make distinct identifiers collide. Recover their
original values separately from a verified source. The analytics cache
exports invalid Message-IDs as NULL.

This is useful after a sync that may have produced invalid UTF-8 due to
charset detection issues in the MIME parser.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDaemonCLISubprocess() {
			return runRepairEncodingLocal(cmd)
		}
		return runRepairEncodingHTTP(cmd)
	},
}

func runRepairEncodingLocal(cmd *cobra.Command) (runErr error) {
	ctx := cmd.Context()
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger

	s, cleanup, err := openWritableStoreAndInitForInvocation(ctx, state)
	if err != nil {
		return err
	}
	defer cleanup()

	dbPath := cfg.DatabaseDSN()
	analyticsDir := cfg.AnalyticsDir()
	usesAnalyticsCache := dateRepairUsesAnalyticsCache(dbPath)
	unlockCache := func() error { return nil }
	if usesAnalyticsCache {
		releaseCacheLocks, err := cachebuild.LockCacheAndInvalidateSyncState(s, analyticsDir)
		if err != nil {
			return fmt.Errorf("protect analytics cache for encoding repair: %w", err)
		}
		released := false
		unlockCache = func() error {
			if released {
				return nil
			}
			released = true
			return cachebuild.WrapError(releaseCacheLocks(), "release analytics cache lock")
		}
		defer func() {
			runErr = errors.Join(runErr, unlockCache())
		}()
	}

	reembedNeededIDs, err := repairEncoding(ctx, s, logger)
	if err != nil {
		if len(reembedNeededIDs) > 0 {
			err = errors.Join(err, resetEmbeddingsAfterFailedRepair(ctx, s, reembedNeededIDs, cfg))
		}
		return err
	}

	// Reset embed_gen = NULL on repaired messages so the scan-and-fill
	// embed worker re-embeds them with the corrected text on its next
	// run (msgvault embeddings build / the serve daemon). This is the
	// scan-and-fill replacement for the old re-enqueue step: clearing
	// embed_gen makes the message read as "needs embedding" again.
	// No-op when vector search is disabled — the column is harmless.
	if len(reembedNeededIDs) > 0 {
		if err := repairResetEmbeddings(ctx, s, reembedNeededIDs, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
		}
	}

	var buildErr error
	if usesAnalyticsCache {
		_, buildErr = cachebuild.BuildLocked(
			ctx,
			dbPath,
			analyticsDir,
			true,
			false,
			cachebuild.AnalyticsBuilderOverrides(cfg.Analytics),
		)
	} else {
		_, buildErr = cachebuild.Build(
			ctx,
			dbPath,
			analyticsDir,
			true,
			cachebuild.AnalyticsBuilderOverrides(cfg.Analytics),
		)
	}
	if buildErr != nil {
		return fmt.Errorf("encoding repair completed, but analytics cache refresh failed: %w", buildErr)
	}
	fmt.Println("\nAnalytics cache rebuilt.")
	return nil
}

// repairResetAfterFailureTimeout bounds the embedding reset that runs after a
// failed or cancelled repair, which can wait on a remote PostgreSQL server.
const repairResetAfterFailureTimeout = time.Minute

// resetEmbeddingsAfterFailedRepair marks the messages from committed repair
// batches for re-embedding after a later batch or pass failed. It ignores the
// caller's cancellation: those repairs are already committed, and skipping the
// reset would leave their embeddings stale against the new text.
func resetEmbeddingsAfterFailedRepair(ctx context.Context, s *store.Store, reembedNeededIDs []int64, cfg *config.Config) error {
	ctx = context.WithoutCancel(ctx)
	if s.IsPostgreSQL() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, repairResetAfterFailureTimeout)
		defer cancel()
	}
	return repairResetEmbeddings(ctx, s, reembedNeededIDs, cfg)
}

// repairResetEmbeddings marks the repaired messages for re-embedding and lowers
// the scan-and-fill watermark so the next incremental embed run re-finds them.
//
// Ordering is load-bearing. The vector backend is opened FIRST, before
// s.ResetEmbedGen clears embed_gen. Opening a writable backend runs the
// one-time upgrade backfill as a side effect when its ledger is still unmarked;
// that backfill stamps embed_gen=active on every already-embedded message. If
// the reset ran first, a first-run backfill would re-stamp the just-NULLed
// (previously-embedded) repaired messages back to active, silently undoing the
// re-embed request. Opening first lets the backfill land and mark its ledger so
// the subsequent reset sticks.
//
// When vector search is disabled, openVectorBackendForRepair returns a nil
// backend and this still resets embed_gen (a harmless no-op on the main DB
// column) while the watermark step short-circuits.
func repairResetEmbeddings(ctx context.Context, s *store.Store, reembedNeededIDs []int64, cfg *config.Config) error {
	// 1. Open the vector backend up front. This triggers (and marks the
	//    ledger for) the one-time upgrade backfill BEFORE we clear embed_gen.
	//    nil backend + nil closeFn when vector search is disabled.
	backend, closeFn, err := openVectorBackendForRepair(ctx, s, cfg)
	if err != nil {
		return fmt.Errorf("failed to open vector backend for re-embedding: %w", err)
	}
	if closeFn != nil {
		defer func() { _ = closeFn() }()
	}

	// 2. Clear embed_gen on the repaired messages — now post-backfill, so the
	//    (already-marked) ledger cannot re-run and re-cover them.
	if err := s.ResetEmbedGen(ctx, reembedNeededIDs); err != nil {
		return fmt.Errorf("failed to mark %d repaired message(s) for re-embedding: %w",
			len(reembedNeededIDs), err)
	}
	fmt.Printf("Marked %d message(s) for re-embedding.\n", len(reembedNeededIDs))

	// 3. Lower the watermark below the smallest repaired id. Clearing embed_gen
	//    is not enough on its own: an incremental embed run resumes from the
	//    per-generation watermark and only scans ids ABOVE it, so a repaired
	//    message whose id sits below the current watermark would never be
	//    re-found (it would wait for a full-scan backstop, which the CLI
	//    defaults off and serve can have disabled). No-op (nil backend) when
	//    vector search is not configured.
	minID := reembedNeededIDs[0]
	for _, id := range reembedNeededIDs[1:] {
		if id < minID {
			minID = id
		}
	}
	if err := lowerEmbedWatermarkForRepair(ctx, backend, minID); err != nil {
		return fmt.Errorf("failed to lower embed watermark for repaired messages: %w", err)
	}
	return nil
}

// repairStats tracks repair statistics.
type repairStats struct {
	unrepairedIDs int
	subjects      int
	bodyTexts     int
	bodyHTMLs     int
	snippets      int
	displayNames  int
	labels        int
	filenames     int
	convTitles    int
	convSourceIDs int
	convPreviews  int
	emailAddrs    int
	domains       int
	skippedRows   int
}

func repairLogger(logger *slog.Logger) *slog.Logger {
	if logger != nil {
		return logger
	}
	return slog.New(slog.DiscardHandler)
}

// repairEncoding runs all repair passes over s and returns the IDs of
// messages whose embedding inputs (subject, body_text, or body_html)
// were modified. Callers reset embed_gen to NULL (via s.ResetEmbedGen) on
// those ids so the scan-and-fill worker re-embeds them and semantic search
// results don't stay stale against the repaired text. Snippet-only repairs
// are NOT included because the embedder doesn't read snippet. On error it
// still returns the IDs from repair batches that committed before the failure.
func repairEncoding(ctx context.Context, s *store.Store, logger *slog.Logger) (reembedNeededIDs []int64, err error) {
	logger = repairLogger(logger)
	stats := &repairStats{}

	// Repair message text fields
	reembedNeededIDs, err = repairMessageFields(ctx, s, stats, logger)
	if err != nil {
		return reembedNeededIDs, err
	}

	// Repair denormalized conversation previews after all message snippets so
	// each preview is derived once from the final message state. This also
	// catches previews stranded by a repair run from an older version.
	if err := repairConversationPreviews(ctx, s, stats, logger); err != nil {
		return reembedNeededIDs, err
	}

	// Repair display names in participants and message_recipients
	if err := repairDisplayNames(ctx, s, stats, logger); err != nil {
		return reembedNeededIDs, err
	}

	// Repair other string fields that could have encoding issues
	if err := repairOtherStrings(ctx, s, stats, logger); err != nil {
		return reembedNeededIDs, err
	}

	// Summary
	if stats.unrepairedIDs > 0 {
		fmt.Fprintf(os.Stderr, "Warning: %d RFC 822 Message-ID value(s) contain invalid UTF-8 and were left unchanged to avoid identifier collisions. Recover their original values separately from a verified source; the analytics cache exports them as NULL.\n", stats.unrepairedIDs)
	}
	total := stats.subjects + stats.bodyTexts + stats.bodyHTMLs + stats.snippets +
		stats.displayNames + stats.labels + stats.filenames + stats.convTitles +
		stats.convSourceIDs + stats.convPreviews + stats.emailAddrs + stats.domains
	if total == 0 {
		fmt.Println("No text fields needed repair.")
		return nil, nil
	}

	fmt.Println("\n=== Repair Summary ===")
	if stats.subjects > 0 {
		fmt.Printf("  Subjects:      %d\n", stats.subjects)
	}
	if stats.bodyTexts > 0 {
		fmt.Printf("  Body texts:    %d\n", stats.bodyTexts)
	}
	if stats.bodyHTMLs > 0 {
		fmt.Printf("  Body HTMLs:    %d\n", stats.bodyHTMLs)
	}
	if stats.snippets > 0 {
		fmt.Printf("  Snippets:      %d\n", stats.snippets)
	}
	if stats.displayNames > 0 {
		fmt.Printf("  Display names: %d\n", stats.displayNames)
	}
	if stats.labels > 0 {
		fmt.Printf("  Labels:        %d\n", stats.labels)
	}
	if stats.filenames > 0 {
		fmt.Printf("  Filenames:     %d\n", stats.filenames)
	}
	if stats.convTitles > 0 {
		fmt.Printf("  Conv titles:   %d\n", stats.convTitles)
	}
	if stats.convSourceIDs > 0 {
		fmt.Printf("  Conv src IDs:  %d\n", stats.convSourceIDs)
	}
	if stats.convPreviews > 0 {
		fmt.Printf("  Conv previews: %d\n", stats.convPreviews)
	}
	if stats.emailAddrs > 0 {
		fmt.Printf("  Email addrs:   %d\n", stats.emailAddrs)
	}
	if stats.domains > 0 {
		fmt.Printf("  Domains:       %d\n", stats.domains)
	}
	if stats.skippedRows > 0 {
		fmt.Printf("  Skipped rows:  %d (scan errors)\n", stats.skippedRows)
	}
	fmt.Printf("  Total fields:  %d\n", total)
	return reembedNeededIDs, nil
}

// repairEncodingBatchSize controls how many message repairs commit per transaction.
var repairEncodingBatchSize = 1000

func repairMessageFields(ctx context.Context, s *store.Store, stats *repairStats, logger *slog.Logger) (reembedNeededIDs []int64, err error) {
	logger = repairLogger(logger)
	fmt.Println("Scanning messages for invalid UTF-8...")

	db := s.DB()

	// Query all messages with their raw data
	rows, err := db.QueryContext(ctx, `
		SELECT m.id, m.message_type, m.subject, m.rfc822_message_id,
		       mb.body_text, mb.body_html, m.snippet,
		       mr.raw_data, mr.compression
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		LEFT JOIN message_raw mr ON mr.message_id = m.id
	`)
	if err != nil {
		return nil, fmt.Errorf("query messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type messageRepair struct {
		id                                       int64
		newSubject, newBody, newHTML, newSnippet sql.NullString
	}

	batchSize := repairEncodingBatchSize
	var repairs []messageRepair
	scanned := 0
	totalRepaired := 0

	// Helper to apply a batch of repairs
	applyBatch := func() error {
		if len(repairs) == 0 {
			return nil
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin transaction: %w", err)
		}

		// Only committed repairs need re-embedding, so this batch's IDs join
		// reembedNeededIDs after the commit succeeds.
		var batchReembedIDs []int64
		for _, r := range repairs {
			// Update messages table (subject, snippet)
			var msgUpdates []string
			var msgArgs []any
			if r.newHTML.Valid {
				msgUpdates = append(msgUpdates, "hidden_text_present = ?")
				msgArgs = append(msgArgs, mime.HTMLHasHiddenText(r.newHTML.String))
			}
			if r.newSubject.Valid {
				msgUpdates = append(msgUpdates, "subject = ?")
				msgArgs = append(msgArgs, r.newSubject.String)
			}
			if r.newSnippet.Valid {
				msgUpdates = append(msgUpdates, "snippet = ?")
				msgArgs = append(msgArgs, r.newSnippet.String)
			}
			if len(msgUpdates) > 0 {
				msgArgs = append(msgArgs, r.id)
				query := s.Rebind(fmt.Sprintf("UPDATE messages SET %s WHERE id = ?", strings.Join(msgUpdates, ", ")))
				if _, err := tx.ExecContext(ctx, query, msgArgs...); err != nil {
					if rbErr := tx.Rollback(); rbErr != nil {
						logger.Warn("rollback failed", "error", rbErr)
					}
					return fmt.Errorf("update message %d: %w", r.id, err)
				}
			}

			// Upsert message_bodies table (body_text, body_html)
			// Use INSERT ON CONFLICT to handle rows that may not exist yet
			if r.newBody.Valid || r.newHTML.Valid {
				var bodyText, bodyHTML any
				if r.newBody.Valid {
					bodyText = r.newBody.String
				}
				if r.newHTML.Valid {
					bodyHTML = r.newHTML.String
				}
				query := s.Rebind(`INSERT INTO message_bodies (message_id, body_text, body_html)
					VALUES (?, ?, ?)
					ON CONFLICT(message_id) DO UPDATE SET
						body_text = COALESCE(excluded.body_text, message_bodies.body_text),
						body_html = COALESCE(excluded.body_html, message_bodies.body_html)`)
				if _, err := tx.ExecContext(ctx, query, r.id, bodyText, bodyHTML); err != nil {
					if rbErr := tx.Rollback(); rbErr != nil {
						logger.Warn("rollback failed", "error", rbErr)
					}
					return fmt.Errorf("upsert message_bodies %d: %w", r.id, err)
				}
			}

			// Any change to fields that feed the embedder (subject,
			// body_text, body_html) invalidates prior embeddings, so we
			// reset embed_gen to NULL (via ResetEmbedGen) on these ids so
			// the scan-and-fill worker re-embeds them. Snippet is not
			// embedded, so snippet-only repairs are excluded.
			if r.newSubject.Valid || r.newBody.Valid || r.newHTML.Valid {
				batchReembedIDs = append(batchReembedIDs, r.id)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit: %w", err)
		}
		reembedNeededIDs = append(reembedNeededIDs, batchReembedIDs...)

		totalRepaired += len(repairs)
		repairs = repairs[:0] // Clear slice, keep capacity
		return nil
	}

	for rows.Next() {
		var id int64
		var messageType string
		var subject, messageID, bodyText, bodyHTML, snippet sql.NullString
		var rawData []byte
		var compression sql.NullString

		if err := rows.Scan(&id, &messageType, &subject, &messageID, &bodyText, &bodyHTML, &snippet, &rawData, &compression); err != nil {
			logger.Warn("skipping message row with scan error", "error", err)
			stats.skippedRows++
			continue
		}

		scanned++
		if scanned%100000 == 0 {
			fmt.Printf("Scanned %d messages...\n", scanned)
		}

		// Check each field for invalid UTF-8
		var repair messageRepair
		repair.id = id
		var parsed *mime.Message
		needsRepair := false

		// Message-ID is an identity key. Preserve its original bytes: both
		// charset decoding and replacement characters can create collisions.
		if messageID.Valid && !utf8.ValidString(messageID.String) {
			stats.unrepairedIDs++
		}

		// Subject
		if subject.Valid && !utf8.ValidString(subject.String) {
			if parsed == nil {
				parsed = tryParseMIME(rawData, compression)
			}
			if parsed != nil && utf8.ValidString(parsed.Subject) {
				repair.newSubject = sql.NullString{String: parsed.Subject, Valid: true}
			} else {
				repair.newSubject = sql.NullString{String: textutil.EnsureUTF8(subject.String), Valid: true}
			}
			needsRepair = true
			stats.subjects++
		}

		// Body text
		if bodyText.Valid && !utf8.ValidString(bodyText.String) {
			if parsed == nil {
				parsed = tryParseMIME(rawData, compression)
			}
			if parsed != nil && utf8.ValidString(parsed.GetBodyText()) {
				repair.newBody = sql.NullString{String: parsed.GetBodyText(), Valid: true}
			} else {
				repair.newBody = sql.NullString{String: textutil.EnsureUTF8(bodyText.String), Valid: true}
			}
			needsRepair = true
			stats.bodyTexts++
		}

		// Body HTML
		if bodyHTML.Valid && !utf8.ValidString(bodyHTML.String) {
			if parsed == nil {
				parsed = tryParseMIME(rawData, compression)
			}
			if parsed != nil && utf8.ValidString(parsed.BodyHTML) {
				repair.newHTML = sql.NullString{String: parsed.BodyHTML, Valid: true}
			} else {
				repair.newHTML = sql.NullString{String: textutil.EnsureUTF8(bodyHTML.String), Valid: true}
			}
			needsRepair = true
			stats.bodyHTMLs++
		}

		// Only the exact historical body[:200] signature can be reconstructed from
		// canonical body text. Every other case retains the generic repair.
		if snippet.Valid && !utf8.ValidString(snippet.String) {
			repairedSnippet := textutil.EnsureUTF8(snippet.String)
			if messageType == gcal.MessageTypeCalendarEvent &&
				len(snippet.String) == 200 &&
				bodyText.Valid && utf8.ValidString(bodyText.String) &&
				strings.HasPrefix(bodyText.String, snippet.String) {
				repairedSnippet = calsync.Snippet(bodyText.String)
			}
			repair.newSnippet = sql.NullString{String: repairedSnippet, Valid: true}
			needsRepair = true
			stats.snippets++
		}

		if needsRepair {
			repairs = append(repairs, repair)

			// Apply batch when full
			if len(repairs) >= batchSize {
				if err := applyBatch(); err != nil {
					return reembedNeededIDs, err
				}
			}
		}
	}

	if err := rows.Err(); err != nil {
		return reembedNeededIDs, fmt.Errorf("iterate messages: %w", err)
	}

	// Apply remaining repairs
	if err := applyBatch(); err != nil {
		return reembedNeededIDs, err
	}

	if totalRepaired > 0 {
		fmt.Printf("Repaired %d messages\n", totalRepaired)
	} else {
		fmt.Println("No message text fields needed repair")
	}
	return reembedNeededIDs, nil
}

const participantDisplayNameRepairSQL = "UPDATE participants SET display_name = ? WHERE id = ?"

func repairDisplayNames(ctx context.Context, s *store.Store, stats *repairStats, logger *slog.Logger) error {
	logger = repairLogger(logger)
	// Repair display names in both message_recipients and participants tables
	tables := []struct {
		name       string
		query      string
		updateStmt string
	}{
		{
			name:       "message_recipients",
			query:      "SELECT id, display_name FROM message_recipients WHERE display_name IS NOT NULL",
			updateStmt: "UPDATE message_recipients SET display_name = ? WHERE id = ?",
		},
		{
			name:       cachebuild.TableParticipants,
			query:      "SELECT id, display_name FROM participants WHERE display_name IS NOT NULL",
			updateStmt: participantDisplayNameRepairSQL,
		},
	}

	for _, table := range tables {
		fmt.Printf("Scanning %s display names for invalid UTF-8...\n", table.name)

		totalRepaired, err := repairDisplayNameTable(ctx, s, table.name, table.query, table.updateStmt, stats, logger)
		if err != nil {
			return err
		}

		if totalRepaired > 0 {
			fmt.Printf("Repaired %d %s display names\n", totalRepaired, table.name)
		}
	}

	return nil
}

// repairDisplayNameTable scans one display-name column for invalid UTF-8 and
// repairs offending rows in batches. Opening, scanning, and closing the read
// query all happen here so the deferred rows.Close() is scoped to this single
// query and cannot leak across the caller's table loop. It returns the number
// of rows repaired.
// stringRepair is a single id -> repaired-value update.
type stringRepair struct {
	id    int64
	value string
}

// applyStringRepairs writes one batch of repairs in a single transaction. It
// must run only after the read cursor that produced the repairs is closed: on
// a single-connection store, beginning a transaction while a SELECT cursor is
// still open deadlocks waiting for the connection the cursor holds.
const participantEmailRepairSQL = "UPDATE participants SET email_address = ? WHERE id = ?"

func applyStringRepairs(ctx context.Context, s *store.Store, updateStmt, tableName string, batch []stringRepair, logger *slog.Logger) error {
	if updateStmt == participantEmailRepairSQL {
		// The email is an ownership surface: the store applies the rewrite
		// and settles attribution plus the identity revisions in ONE
		// transaction, so a committed batch can never lack its refresh and a
		// failed batch rolls back and stays discoverable on rerun.
		repairs := make([]store.ParticipantEmailRepair, 0, len(batch))
		for _, repair := range batch {
			repairs = append(repairs, store.ParticipantEmailRepair{
				ParticipantID: repair.id,
				EmailAddress:  repair.value,
			})
		}
		return s.RepairParticipantEmailAddresses(ctx, repairs)
	}
	if updateStmt == participantDisplayNameRepairSQL {
		repairs := make([]store.ParticipantDisplayNameRepair, 0, len(batch))
		for _, repair := range batch {
			repairs = append(repairs, store.ParticipantDisplayNameRepair{
				ParticipantID: repair.id,
				DisplayName:   repair.value,
			})
		}
		return s.RepairParticipantDisplayNames(ctx, repairs)
	}
	tx, err := s.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}

	stmt, err := tx.PrepareContext(ctx, s.Rebind(updateStmt))
	if err != nil {
		if rbErr := tx.Rollback(); rbErr != nil {
			logger.Warn("rollback failed", "error", rbErr)
		}
		return fmt.Errorf("prepare update: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, r := range batch {
		if _, err := stmt.ExecContext(ctx, r.value, r.id); err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				logger.Warn("rollback failed", "error", rbErr)
			}
			return fmt.Errorf("update %s %d: %w", tableName, r.id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func repairDisplayNameTable(ctx context.Context, s *store.Store, tableName, query, updateStmt string, stats *repairStats, logger *slog.Logger) (int, error) {
	db := s.DB()

	// Read phase: collect repairs, then release the cursor before any write.
	// db.Begin must not run while the SELECT cursor is open or a
	// single-connection store deadlocks (see applyStringRepairs).
	var repairs []stringRepair
	scanned := 0
	if err := func() error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query %s: %w", tableName, err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				logger.Warn("skipping row with scan error", "table", tableName, "error", err)
				stats.skippedRows++
				continue
			}

			scanned++
			if scanned%100000 == 0 {
				fmt.Printf("Scanned %d %s display names...\n", scanned, tableName)
			}

			if !utf8.ValidString(name) {
				repairs = append(repairs, stringRepair{id: id, value: textutil.EnsureUTF8(name)})
				stats.displayNames++
			}
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("iterate %s: %w", tableName, err)
	}

	// Write phase: apply repairs in batches with the cursor released.
	batchSize := repairEncodingBatchSize
	totalRepaired := 0
	for start := 0; start < len(repairs); start += batchSize {
		end := min(start+batchSize, len(repairs))
		if err := applyStringRepairs(ctx, s, updateStmt, tableName, repairs[start:end], logger); err != nil {
			return totalRepaired, err
		}
		totalRepaired += end - start
	}

	return totalRepaired, nil
}

// repairConversationPreviews recomputes invalid denormalized previews from
// the final message state. The compare-and-set store update preserves a
// preview changed after this scan and makes a failed run safe to retry.
func repairConversationPreviews(ctx context.Context, s *store.Store, stats *repairStats, logger *slog.Logger) error {
	logger = repairLogger(logger)
	fmt.Println("Scanning conversations.last_message_preview for invalid UTF-8...")

	type previewRepair struct {
		id       int64
		expected string
	}
	repairs, err := func() ([]previewRepair, error) {
		rows, err := s.DB().QueryContext(ctx, `SELECT id, last_message_preview
			FROM conversations WHERE last_message_preview IS NOT NULL`)
		if err != nil {
			return nil, fmt.Errorf("query conversation previews: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var repairs []previewRepair
		for rows.Next() {
			var repair previewRepair
			if err := rows.Scan(&repair.id, &repair.expected); err != nil {
				logger.Warn("skipping row with scan error", "table", cachebuild.TableConversations,
					"column", "last_message_preview", "error", err)
				stats.skippedRows++
				continue
			}
			if !utf8.ValidString(repair.expected) {
				repairs = append(repairs, repair)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate conversation previews: %w", err)
		}
		return repairs, nil
	}()
	if err != nil {
		return err
	}

	repaired := 0
	for _, repair := range repairs {
		updated, err := s.RecomputeConversationPreviewIfMatches(ctx, repair.id, repair.expected)
		if err != nil {
			return err
		}
		if updated {
			stats.convPreviews++
			repaired++
		}
	}
	if repaired > 0 {
		fmt.Printf("Repaired %d conversations.last_message_preview values\n", repaired)
	}
	return nil
}

// repairOtherStrings repairs other string fields that could have encoding issues.
func repairOtherStrings(ctx context.Context, s *store.Store, stats *repairStats, logger *slog.Logger) error {
	logger = repairLogger(logger)
	// Tables and columns to repair
	tables := []struct {
		name       string
		column     string
		query      string
		updateStmt string
		counter    *int
	}{
		{
			name:       cachebuild.TableLabels,
			column:     "name",
			query:      "SELECT id, name FROM labels WHERE name IS NOT NULL",
			updateStmt: "UPDATE labels SET name = ? WHERE id = ?",
			counter:    &stats.labels,
		},
		{
			name:       cachebuild.TableAttachments,
			column:     "filename",
			query:      "SELECT id, filename FROM attachments WHERE filename IS NOT NULL",
			updateStmt: "UPDATE attachments SET filename = ? WHERE id = ?",
			counter:    &stats.filenames,
		},
		{
			name:       cachebuild.TableConversations,
			column:     "title",
			query:      "SELECT id, title FROM conversations WHERE title IS NOT NULL",
			updateStmt: "UPDATE conversations SET title = ? WHERE id = ?",
			counter:    &stats.convTitles,
		},
		{
			name:       cachebuild.TableConversations,
			column:     "source_conversation_id",
			query:      "SELECT id, source_conversation_id FROM conversations WHERE source_conversation_id IS NOT NULL",
			updateStmt: "UPDATE conversations SET source_conversation_id = ? WHERE id = ?",
			counter:    &stats.convSourceIDs,
		},
		{
			name:       cachebuild.TableParticipants,
			column:     "email_address",
			query:      "SELECT id, email_address FROM participants WHERE email_address IS NOT NULL",
			updateStmt: participantEmailRepairSQL,
			counter:    &stats.emailAddrs,
		},
		{
			name:       cachebuild.TableParticipants,
			column:     "domain",
			query:      "SELECT id, domain FROM participants WHERE domain IS NOT NULL",
			updateStmt: "UPDATE participants SET domain = ? WHERE id = ?",
			counter:    &stats.domains,
		},
	}

	for _, table := range tables {
		fmt.Printf("Scanning %s.%s for invalid UTF-8...\n", table.name, table.column)

		totalRepaired, err := repairOtherStringColumn(
			ctx,
			s, table.name, table.column, table.query, table.updateStmt,
			table.counter, stats, logger,
		)
		if err != nil {
			return err
		}

		if totalRepaired > 0 {
			fmt.Printf("Repaired %d %s.%s values\n", totalRepaired, table.name, table.column)
		}
	}

	return nil
}

// repairOtherStringColumn scans one text column for invalid UTF-8 and repairs
// offending rows in batches. Opening, scanning, and closing the read query all
// happen here so the deferred rows.Close() is scoped to this single query and
// cannot leak across the caller's table loop. counter is incremented once per
// repaired row. Ownership-bearing columns settle their derived state inside
// applyStringRepairs (see the participantEmailRepairSQL special case), so a
// committed batch never depends on later batches or a follow-up step.
// It returns the number of rows repaired.
func repairOtherStringColumn(ctx context.Context, s *store.Store, tableName, column, query, updateStmt string, counter *int, stats *repairStats, logger *slog.Logger) (int, error) {
	db := s.DB()

	// Read phase: collect repairs, then release the cursor before any write
	// (see applyStringRepairs for why a write can't run with the cursor open).
	var repairs []stringRepair
	scanned := 0
	if err := func() error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("query %s: %w", tableName, err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var id int64
			var value string
			if err := rows.Scan(&id, &value); err != nil {
				logger.Warn("skipping row with scan error", "table", tableName, "column", column, "error", err)
				stats.skippedRows++
				continue
			}

			scanned++
			if scanned%100000 == 0 {
				fmt.Printf("Scanned %d %s.%s...\n", scanned, tableName, column)
			}

			if !utf8.ValidString(value) {
				repairs = append(repairs, stringRepair{id: id, value: textutil.EnsureUTF8(value)})
				*counter++
			}
		}
		return rows.Err()
	}(); err != nil {
		return 0, fmt.Errorf("iterate %s: %w", tableName, err)
	}

	// Write phase: apply repairs in batches with the cursor released.
	batchSize := repairEncodingBatchSize
	totalRepaired := 0
	for start := 0; start < len(repairs); start += batchSize {
		end := min(start+batchSize, len(repairs))
		if err := applyStringRepairs(ctx, s, updateStmt, tableName, repairs[start:end], logger); err != nil {
			return totalRepaired, err
		}
		totalRepaired += end - start
	}

	return totalRepaired, nil
}

// tryParseMIME attempts to parse raw MIME data, returning nil on failure.
func tryParseMIME(rawData []byte, compression sql.NullString) *mime.Message {
	if len(rawData) == 0 {
		return nil
	}

	// Decompress if needed
	if compression.Valid && compression.String == "zlib" {
		r, err := zlib.NewReader(io.NopCloser(&byteReader{data: rawData}))
		if err != nil {
			return nil
		}
		rawData, err = io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			return nil
		}
	}

	parsed, err := mime.Parse(rawData)
	if err != nil {
		return nil
	}
	return parsed
}

// byteReader wraps a byte slice for use with zlib.NewReader.
type byteReader struct {
	data []byte
	pos  int
}

func (r *byteReader) Read(p []byte) (n int, err error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n = copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func init() {
	rootCmd.AddCommand(repairEncodingCmd)
}
