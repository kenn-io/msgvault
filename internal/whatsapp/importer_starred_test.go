package whatsapp

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func searchSourceMessageIDs(t *testing.T, st *store.Store, q string) []string {
	t.Helper()
	results, err := query.NewSQLiteEngine(st.DB()).Search(t.Context(), search.Parse(q), 50, 0)
	require.NoError(t, err)
	ids := make([]string, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.SourceMessageID)
	}
	return ids
}

func messageLabelNames(t *testing.T, st *store.Store, messageID int64) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT l.name FROM labels l
		WHERE EXISTS (
			SELECT 1 FROM message_labels ml
			WHERE ml.label_id = l.id AND ml.message_id = ?
		)
		ORDER BY l.name
	`), messageID)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}

func TestImportStarredMessagesAreLabeledStarred(t *testing.T) {
	waDBPath := createGroupParticipantsImportFixture(t, func(db *sql.DB) {
		_, err := db.ExecContext(t.Context(), `
			INSERT INTO message VALUES
				(300, 10, 0, 'pickup-eastgate', 3, 1700000002000, 0, 'Pickup at Eastgate', 0, 0),
				(301, 10, 0, 'pickup-westgate', 3, 1700000003000, 0, 'Pickup at Westgate', 0, 1);
		`)
		require.NoError(t, err)
	})
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	opts.DisplayName = "Example User"

	summary, err := NewImporter(st, nil).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)
	require.Equal(t, int64(0), summary.Errors)

	assert.ElementsMatch(t, []string{"pickup-eastgate", "pickup-westgate"}, searchSourceMessageIDs(t, st, "Pickup"))
	assert.Equal(t, []string{"pickup-westgate"}, searchSourceMessageIDs(t, st, "Pickup label:STARRED"))

	var westgateID int64
	err = st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		summary.SourceID, "pickup-westgate",
	).Scan(&westgateID)
	require.NoError(t, err)

	// A label applied independently of the WhatsApp import survives reimport.
	directionsID, err := st.EnsureLabel(t.Context(), summary.SourceID, "Directions", "Directions", "user")
	require.NoError(t, err)
	require.NoError(t, st.LinkMessageLabel(t.Context(), westgateID, directionsID))

	_, err = NewImporter(st, nil).Import(t.Context(), waDBPath, opts)
	require.NoError(t, err)

	assert.Equal(t, []string{"Directions", "STARRED"}, messageLabelNames(t, st, westgateID))
	assert.Equal(t, []string{"pickup-westgate"}, searchSourceMessageIDs(t, st, "Pickup label:STARRED"))
	assert.Equal(t, []string{"pickup-westgate"}, searchSourceMessageIDs(t, st, "Pickup label:Directions"))
}
