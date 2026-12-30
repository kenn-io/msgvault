package storetest

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// NewPostgresRecipientPlan creates a distribution with about four messages
// per recipient, leaving the tables unanalyzed for the first plan check.
func NewPostgresRecipientPlan(t *testing.T) *Fixture {
	t.Helper()
	if !store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("PostgreSQL query plan")
	}
	f := New(t)
	exec := func(q string) {
		_, err := f.Store.DB().ExecContext(t.Context(), q)
		require.NoError(t, err, q)
	}
	exec(`INSERT INTO participants (email_address) SELECT 'p'||i||'@example.org' FROM generate_series(1,200) i`)
	exec(`INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sent_at) SELECT c.source_id, c.id, 'm'||i, 'email', now() FROM conversations c, generate_series(1,799) i`)
	exec(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) SELECT m.id, p.id, 'to', p.email_address FROM messages m JOIN participants p ON p.email_address='p'||(1+m.id%200)||'@example.org'`)

	return f
}

// ExplainPostgres returns the text plan for a query with store placeholders.
func (f *Fixture) ExplainPostgres(query string, args ...any) string {
	f.T.Helper()
	r := require.New(f.T)
	s := f.Store
	rows, err := s.DB().QueryContext(f.T.Context(), s.Rebind("EXPLAIN "+query), args...)
	r.NoError(err)
	defer func() { r.NoError(rows.Close()) }()
	var lines []string
	for rows.Next() {
		var line string
		r.NoError(rows.Scan(&line))
		lines = append(lines, line)
	}
	r.NoError(rows.Err())
	return strings.Join(lines, "\n")
}
