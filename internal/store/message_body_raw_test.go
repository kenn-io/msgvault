package store_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageBodyTextBatch(t *testing.T) {
	f := storetest.New(t)
	ids, want := createBatchBodies(f)
	texts := make(map[int64]string)
	err := f.Store.ScanMessageBodyTextBatch(t.Context(), ids, func(id int64, text string) {
		texts[id] = text
	})
	require.NoError(t, err)
	assert.Equal(t, want, texts)
}

func createBatchBodies(f *storetest.Fixture) ([]int64, map[int64]string) {
	f.T.Helper()
	ids := f.CreateMessages(502) // Cross the 500-ID query boundary.
	want := make(map[int64]string)
	for _, id := range ids[1:] {
		want[id] = fmt.Sprintf(" body %d ", id)
		require.NoError(f.T, f.Store.UpsertMessageBody(id, sql.NullString{String: want[id], Valid: true}, sql.NullString{}))
	}
	require.NoError(f.T, f.Store.UpsertMessageBody(ids[0], sql.NullString{}, sql.NullString{}))
	return ids, want
}

func TestGetMessageBodyAndRawContext_BlankPlainTextUsesHTML(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	id := f.CreateMessage("blank-plain")
	require.NoError(f.Store.UpsertMessageBody(id,
		sql.NullString{String: " \r\n", Valid: true},
		sql.NullString{String: "<p>Visible <b>text</b></p>", Valid: true}))
	require.NoError(f.Store.UpsertMessageRaw(id, []byte("raw")))

	body, raw, err := f.Store.GetMessageBodyAndRawContext(t.Context(), id)

	require.NoError(err)
	assert.Equal(t, "Visible text", body)
	assert.Equal(t, []byte("raw"), raw)
}
