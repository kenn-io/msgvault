package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func addLocalMailKindLabelForTest(t *testing.T, st *store.Store, messageID int64, kind string) {
	t.Helper()
	var labelID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO labels (source_id, name, label_type)
		VALUES (NULL, ?, 'auto') RETURNING id`), "mv:kind/"+kind).Scan(&labelID))
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_labels (message_id, label_id) VALUES (?, ?)`), messageID, labelID)
	require.NoError(t, err)
}

func assertLocalMailKindLabel(t *testing.T, st *store.Store, id int64) {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT count(*) FROM message_labels ml JOIN labels l ON l.id=ml.label_id WHERE ml.message_id=? AND l.source_id IS NULL AND l.label_type='auto' AND l.name='mv:kind/receipt'`), id).Scan(&count))
	require.Equal(t, 1, count)
}
