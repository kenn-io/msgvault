package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

func TestRepairMessageRejectsIncompleteMIME(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e := attachmentPersistenceEnv(t)
	raw := testMIMEWithAttachment()
	e.Mock.AddMessage("retained", raw, []string{"INBOX"})
	opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
	summary, err := New(e.Mock, e.Store, opts).Full(t.Context(), testEmail)
	require.NoError(err)
	require.Zero(summary.Errors)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"retained"})
	require.NoError(err)
	id := ids["retained"]
	before := attachmentSnapshot(t, e.Store, id)
	refs, err := e.Store.MessageMIMEAttachmentsContext(t.Context(), id)
	require.NoError(err)
	require.Len(refs, 1)
	path := filepath.Join(opts.AttachmentsDir, refs[0].StoragePath)
	bytesBefore, err := os.ReadFile(path)
	require.NoError(err)

	// enmime returns a partial result and nil error for invalid transfer data.
	bad := testemail.NewMessage().Subject("replacement subject").
		To("replacement@example.org").Body("replacement body").
		WithAttachment("new.bin", "application/octet-stream", []byte("new decoded bytes")).
		WithAttachment("broken.bin", "application/octet-stream", []byte("Hello World!")).Bytes()
	bad = []byte(strings.Replace(string(bad), "SGVsbG8gV29ybGQh", "S", 1))
	parsed, err := mime.Parse(bad)
	require.NoError(err)
	require.True(parsed.Incomplete)
	require.Len(parsed.Attachments, 2)
	require.NotEmpty(parsed.Attachments[0].Content)
	e.Mock.Messages["retained"].Raw = bad
	e.Mock.Messages["retained"].ThreadID = "replacement-thread"
	result, err := New(e.Mock, e.Store, opts).RepairMessage(t.Context(), RepairRequest{
		Reference: "retained", SourceID: source.ID,
	})
	require.ErrorContains(err, "incomplete")
	assert.Nil(result)
	assert.Equal(before, attachmentSnapshot(t, e.Store, id), "a rejected parse must preserve the entire stored snapshot")
	bytesAfter, err := os.ReadFile(path)
	require.NoError(err)
	assert.Equal(bytesBefore, bytesAfter)
	// Neither the successfully decoded new part nor the broken part may be published.
	hash := parsed.Attachments[0].ContentHash
	assert.NoFileExists(filepath.Join(opts.AttachmentsDir, hash[:2], hash))
	assert.NoFileExists(filepath.Join(opts.AttachmentsDir, "e3", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"))
	debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	assert.Empty(debt, "the rejected repair must leave the previously healthy acquisition untouched")
}

func TestAuditGmailMessagesIncompleteParsing(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e := attachmentPersistenceEnv(t)
	raw := []byte("From: sender@example.org\r\nTo: recipient@example.org\r\nSubject: partial\r\n" +
		"Content-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\nS")
	parsed, err := mime.Parse(raw)
	require.NoError(err)
	require.True(parsed.Incomplete)
	e.Mock.AddMessage("partial", raw, []string{"INBOX"})
	service := New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
	_, err = service.Full(t.Context(), testEmail)
	require.NoError(err)
	source := e.CreateSource(t)
	results := collectAudit(t, service, source.ID)
	require.Len(results, 1, "equal partial projections do not certify a complete parse")
	assert.Equal(AuditInconclusive, results[0].Status)
	assert.Equal(AuditInconclusive, results[0].Fields[AuditFieldRawMIME])
	assert.Contains(results[0].Error, "incomplete")

	// A demonstrated header mismatch must remain visible alongside parsing uncertainty.
	_, err = e.Store.DB().ExecContext(t.Context(), e.Store.Rebind(`UPDATE messages SET subject = 'different' WHERE source_id = ?`), source.ID)
	require.NoError(err)
	results = collectAudit(t, service, source.ID)
	require.Len(results, 1)
	assert.Equal(AuditMismatch, results[0].Status)
	assert.Equal(AuditMismatch, results[0].Fields[AuditFieldSubject])
	assert.Equal(AuditInconclusive, results[0].Fields[AuditFieldRawMIME])
}
