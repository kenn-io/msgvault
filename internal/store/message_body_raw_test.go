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
	real := f.CreateMessages(4)
	// Cross the 500-ID query boundary with mostly nonexistent IDs.
	ids := make([]int64, 502)
	for i := range ids {
		ids[i] = real[3] + 1000 + int64(i)
	}
	for i, at := range []int{0, 499, 500, 501} {
		ids[at] = real[i]
	}
	want := make(map[int64]string)
	for _, id := range real[1:] {
		want[id] = fmt.Sprintf(" body %d ", id)
		require.NoError(f.T, f.Store.UpsertMessageBody(id, sql.NullString{String: want[id], Valid: true}, sql.NullString{}))
	}
	require.NoError(f.T, f.Store.UpsertMessageBody(real[0], sql.NullString{}, sql.NullString{}))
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
