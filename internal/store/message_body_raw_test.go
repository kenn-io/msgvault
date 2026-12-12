package store_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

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
