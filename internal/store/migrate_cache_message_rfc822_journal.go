package store

import (
	"context"
	"fmt"
	"strings"
)

// ensureCacheMessageRFC822Journal tracks changes to cached message fields.
func (s *Store) ensureCacheMessageRFC822Journal(ctx context.Context) error {
	if s.IsPostgreSQL() {
		return nil
	}
	columns := []string{
		"source_id", "source_message_id", "rfc822_message_id", "conversation_id",
		"subject", "snippet", "sent_at", "size_estimate", "has_attachments",
		"attachment_count", "hidden_text_present", "deleted_at", "deleted_from_source_at",
		"sender_id", "message_type", "list_id", "is_from_me", "source_is_from_me",
		"account_address", "account_path",
	}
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
					INSERT INTO cache_related_change_journal (dataset, message_id)
					VALUES ('message_facts', 0);
				`, strings.Join(columns, ", "), columnValueGuard(columns, "IS NOT")))
				if err != nil {
					return fmt.Errorf("install message facts cache journal: %w", err)
				}
				return nil
			})
		})
}
