package store

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store/dbschema"
)

// ensureCacheMessageRFC822Journal tracks changes to cached message fields.
func (s *Store) ensureCacheMessageRFC822Journal(ctx context.Context) error {
	if s.IsPostgreSQL() {
		return nil
	}
	columns := append([]string{
		"source_message_id", "rfc822_message_id", "subject", "snippet",
		"size_estimate", "has_attachments", "attachment_count", "hidden_text_present",
		"list_id", "is_from_me",
		"account_address", "account_path",
	}, dbschema.MessagesActivityColumns...)
	guardColumns := make([]string, 0, len(columns)-1)
	for _, column := range columns {
		if column != "metadata" {
			guardColumns = append(guardColumns, column)
		}
	}
	guards := []string{dbschema.ColumnValueGuard(guardColumns, "IS NOT")}
	// These metadata fields are the inputs to cached activity and ownership.
	for _, key := range []string{"all_day", "status", "imap_content_origin"} {
		guards = append(guards, fmt.Sprintf(`(CASE WHEN json_valid(OLD.metadata) THEN OLD.metadata ->> '%s' END) IS NOT (CASE WHEN json_valid(NEW.metadata) THEN NEW.metadata ->> '%s' END)`, key, key))
	}
	// A zero marker catches source-deleted inserts that live-ID checks omit.
	return s.runOnceMigration(ctx, "cache_message_source_attribution", 6, false,
		func(ctx context.Context) error {
			return s.withTxContext(ctx, func(tx *loggedTx) error {
				_, err := tx.ExecContext(ctx, fmt.Sprintf(`
					DROP TRIGGER IF EXISTS trg_cache_message_facts_update;
					CREATE TRIGGER trg_cache_message_facts_update
					AFTER UPDATE OF %s ON messages FOR EACH ROW
					WHEN %s BEGIN
						INSERT INTO cache_related_change_journal (dataset, message_id)
						VALUES ('message_facts', NEW.id);
					END;
					DROP TRIGGER IF EXISTS trg_cache_message_facts_insert;
					CREATE TRIGGER trg_cache_message_facts_insert
					AFTER INSERT ON messages FOR EACH ROW
					WHEN NEW.sent_at IS NOT NULL AND NEW.deleted_at IS NULL BEGIN
						INSERT INTO cache_related_change_journal (dataset, message_id)
						VALUES ('message_facts', CASE WHEN NEW.deleted_from_source_at IS NOT NULL THEN 0 ELSE NEW.id END);
					END;
					INSERT INTO cache_related_change_journal (dataset, message_id)
					VALUES ('message_facts', 0);
				`, strings.Join(columns, ", "), strings.Join(guards, " OR ")))
				if err != nil {
					return fmt.Errorf("install message facts cache journal: %w", err)
				}
				return nil
			})
		})
}
