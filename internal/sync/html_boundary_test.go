package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTMLBoundaryAcquisitionAndRepair(t *testing.T) {
	for _, contentType := range []string{"text/html", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			e := attachmentPersistenceEnv(t)
			raw := []byte(strings.Replace(string(testMIMEWithAttachment()), "Content-Type: text/plain", "Content-Type: "+contentType+"; boundary=unused", 1))
			e.Mock.AddMessage("boundary", raw, []string{"INBOX"})
			opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
			service := New(e.Mock, e.Store, opts)
			summary, err := service.Full(t.Context(), testEmail)
			require.NoError(err)
			assert.Zero(summary.Errors)
			source := e.CreateSource(t)
			result, err := service.RepairMessage(t.Context(), RepairRequest{Reference: "boundary", SourceID: source.ID})
			require.NoError(err, "strict repair must accept complete text with an unused boundary parameter")
			id := result.InternalID
			retained, err := e.Store.GetMessageRawContext(t.Context(), id)
			require.NoError(err)
			assert.Equal(raw, retained)
			assert.Empty(collectAudit(t, service, source.ID))

			// Invalid base64 loses attachment content and must still fail strict repair.
			e.Mock.Messages["boundary"].Raw = []byte(strings.Replace(string(raw), "SGVsbG8gV29ybGQh", "S", 1))
			result, err = service.RepairMessage(t.Context(), RepairRequest{Reference: "boundary", SourceID: source.ID})
			require.ErrorContains(err, "parsed message is incomplete")
			assert.Nil(result)
			retained, err = e.Store.GetMessageRawContext(t.Context(), id)
			require.NoError(err)
			assert.Equal(raw, retained)
		})
	}
}

func TestHTMLBoundaryMaterializationDebtConverges(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e := attachmentPersistenceEnv(t)
	raw := []byte(strings.Replace(string(testMIMEWithAttachment()), "Content-Type: text/plain", "Content-Type: text/html; boundary=unused", 1))
	e.Mock.AddMessage("boundary", raw, []string{"INBOX"})
	blocked := filepath.Join(e.TmpDir, "blocked")
	require.NoError(os.WriteFile(blocked, []byte("not a directory"), 0600))
	_, err := New(e.Mock, e.Store, &Options{AttachmentsDir: blocked}).Full(t.Context(), testEmail)
	require.NoError(err)
	source := e.CreateSource(t)
	debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	require.Len(debt, 1)
	ids, err := e.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"boundary"})
	require.NoError(err)
	e.Mock.GetMessageCalls = nil
	service := New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
	summary, err := service.Incremental(t.Context(), source)
	require.NoError(err)
	assert.Zero(summary.Errors)
	assert.Zero(summary.MessagesFound)
	assert.Zero(summary.MessagesAdded)
	assert.Empty(e.Mock.GetMessageCalls, "retained RAW must settle this debt without another fetch")
	retained, err := e.Store.GetMessageRawContext(t.Context(), ids["boundary"])
	require.NoError(err)
	assert.Equal(raw, retained)
	debt, err = e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	assert.Empty(debt)
	items, err := DiagnoseAcquisitionContext(t.Context(), e.Store, source.ID)
	require.NoError(err)
	require.Len(items, 1)
	assert.Equal(AcquisitionResolved, items[0].State)
}
