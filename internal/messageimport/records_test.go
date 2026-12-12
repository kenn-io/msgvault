package messageimport

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportRecords(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	body := strings.Replace(validRequestJSON, `"metadata":`, `"records":[{"type":"ParcelDelivery","fields":{"carrier":"Example","tracking_number":"001"}}],"metadata":`, 1)
	req, err := DecodeRequest(strings.NewReader(body), MaxRequestBytes)
	require.NoError(t, err)
	first, err := importer.Import(ctx, req)
	require.NoError(t, err)
	raw, err := st.GetMessageRawContext(ctx, first.MessageID)
	require.NoError(t, err)
	var evidence ImportedMessage
	require.NoError(t, json.Unmarshal(raw, &evidence))
	assert.Equal(t, req.Message.Records, evidence.Records)
	msg, err := st.GetMessageContext(ctx, first.MessageID)
	require.NoError(t, err)
	assert.Equal(t, req.Message.Records, msg.ImportedRecords)
	req.Message.Records = []mailrecords.ImportedRecord{{Type: "ParcelDelivery", Fields: map[string]string{"private": "hidden"}}}
	_, err = importer.Import(ctx, req)
	require.ErrorIs(t, err, ErrValidation)
	assert.Contains(t, err.Error(), "message.records[0].fields")
	assert.NotContains(t, err.Error(), "private")
	assert.NotContains(t, err.Error(), "hidden")
	after, err := st.GetMessageRawContext(ctx, first.MessageID)
	require.NoError(t, err)
	assert.Equal(t, raw, after)
	_, err = DecodeRequest(strings.NewReader(strings.Replace(body, `"type":"ParcelDelivery"`, `"type":"ParcelDelivery","source":"json_ld"`, 1)), MaxRequestBytes)
	require.ErrorIs(t, err, ErrMalformedRequest)
}
