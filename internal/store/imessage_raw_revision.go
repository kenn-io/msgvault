package store

import "context"

const imessageRawRevisionKey = "imessage_raw_revision"

// ImessageRawRevisionContext returns a counter that SQLite triggers advance on
// every write that can change an archived iMessage payload or its ROWID.
// ok is false on PostgreSQL, which has no such triggers.
func (s *Store) ImessageRawRevisionContext(ctx context.Context) (revision int64, ok bool, err error) {
	if s.IsPostgreSQL() {
		return 0, false, nil
	}
	revision, err = readArchiveMetadataRevisionContext(ctx, s.db, imessageRawRevisionKey, "iMessage raw")
	if err != nil {
		return 0, false, err
	}
	return revision, true, nil
}
