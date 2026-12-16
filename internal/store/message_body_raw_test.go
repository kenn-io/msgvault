package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageBodyTextBatch(t *testing.T) {
	f := storetest.New(t)
	first, second, empty := f.CreateMessage("first"), f.CreateMessage("second"), f.CreateMessage("empty")
	require.NoError(t, f.Store.UpsertMessageBody(first, sql.NullString{String: " first ", Valid: true}, sql.NullString{}))
	require.NoError(t, f.Store.UpsertMessageBody(second, sql.NullString{String: "second", Valid: true}, sql.NullString{}))
	require.NoError(t, f.Store.UpsertMessageBody(empty, sql.NullString{}, sql.NullString{}))

	texts := make(map[int64]string)
	err := f.Store.ScanMessageBodyTextBatch(t.Context(), []int64{second, empty, first}, func(id int64, text string) {
		texts[id] = text
	})
	require.NoError(t, err)
	assert.Equal(t, map[int64]string{first: " first ", second: "second"}, texts)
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
