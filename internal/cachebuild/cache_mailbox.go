package cachebuild

import (
	"fmt"

	"go.kenn.io/msgvault/internal/store"
)

// mailboxStateSelectSQL projects provider mailbox state for messages after
// the given ID. An incremental build appends only new messages' state: every
// change to an older message's state is journaled, and the related repair
// then replaces the whole dataset from after 0.
func (s *cacheSourceSnapshot) mailboxStateSelectSQL(prefix string, after int64) string {
	if !s.hasMailboxObservations {
		return "SELECT CAST(NULL AS BIGINT) AS message_id,CAST(NULL AS VARCHAR) AS inbox_state,CAST(NULL AS VARCHAR) AS read_state WHERE FALSE"
	}
	projection := store.MailboxStateSelectSQL(prefix)
	if after <= 0 {
		return projection
	}
	return fmt.Sprintf("SELECT * FROM (%s) state WHERE message_id > %d", projection, after)
}

func (s *cacheSourceSnapshot) mailboxStateExportSQL(after, through int64) string {
	projection := s.mailboxStateSelectSQL("sqlite_db.", after)
	if s.csvSnapshot {
		projection = "SELECT * FROM sqlite_db.mailbox_state"
	}
	export := fmt.Sprintf("SELECT CAST(message_id AS BIGINT) AS message_id,inbox_state,read_state FROM (%s) state WHERE message_id<=%d", projection, through)
	if after > 0 {
		return export
	}
	// A full export always holds one placeholder row, so the dataset stays
	// readable when no message has provider state. Appended shards add none.
	return export + " UNION ALL SELECT 0, 'unknown', 'unknown'"
}
