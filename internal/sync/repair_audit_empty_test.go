package sync

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

func TestAuditGmailMessagesEmptyOccurrences(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e, source, id := syncEmptyMIMEAttachments(t)
	assert.Empty(collectAudit(t, e.Syncer, source.ID), "ordinary sync deliberately omits empty parts")
	before := attachmentSnapshot(t, e.Store, id)
	request := RepairRequest{Reference: "empty-parts", SourceID: source.ID}
	for range 2 {
		require.NoError(e.Syncer.RepairMessageAttachments(t.Context(), request))
		assert.Empty(collectAudit(t, e.Syncer, source.ID))
		assert.Equal(before, attachmentSnapshot(t, e.Store, id))
	}
	// An authoritative repair includes the empty parts; both representations are valid.
	for range 2 {
		_, err := e.Syncer.RepairMessage(t.Context(), request)
		require.NoError(err)
		refs, err := e.Store.MessageMIMEAttachmentsContext(t.Context(), id)
		require.NoError(err)
		require.Len(refs, 4, "distinct empty and identical nonempty parts keep their occurrence keys")
		assert.Empty(collectAudit(t, e.Syncer, source.ID))
	}
}

func TestAuditGmailMessagesEmptyOccurrenceConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, query  string
		wantStatus   AuditState
		wantHashes   AuditState
		wantPartKeys AuditState
		legacyEmpty  bool
	}{
		{name: "one empty part omitted", query: `DELETE FROM attachments WHERE message_id = ? AND source_part_key = 'mime:4'`},
		{name: "nonempty part missing", query: `DELETE FROM attachments WHERE message_id = ? AND source_part_key = 'mime:2'`, wantStatus: AuditMismatch},
		{name: "empty part has wrong hash", query: `UPDATE attachments SET content_hash = '` + strings.Repeat("a", 64) + `' WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditMismatch, wantPartKeys: AuditMatch},
		{name: "empty part has unknown hash", query: `UPDATE attachments SET content_hash = NULL WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditInconclusive, wantHashes: AuditInconclusive, wantPartKeys: AuditMatch},
		{name: "empty part has wrong key", query: `UPDATE attachments SET source_part_key = 'mime:unexpected' WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditMismatch},
		{name: "extra empty occurrence", query: `INSERT INTO attachments (message_id, content_hash, storage_path, source_part_key) SELECT message_id, content_hash, storage_path, 'mime:extra' FROM attachments WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditMismatch},
		{name: "legacy empty part", query: `UPDATE attachments SET source_part_key = NULL WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditInconclusive, wantHashes: AuditMatch, wantPartKeys: AuditInconclusive},
		{name: "both empty parts omitted", query: `DELETE FROM attachments WHERE message_id = ? AND source_part_key IN ('mime:4', 'mime:5')`},
		{name: "legacy deduplicated empty parts", query: `DELETE FROM attachments WHERE message_id = ? AND source_part_key = 'mime:5'`, legacyEmpty: true, wantStatus: AuditInconclusive, wantHashes: AuditMatch, wantPartKeys: AuditInconclusive},
		{name: "legacy empty part with unknown hash", query: `UPDATE attachments SET source_part_key = NULL, content_hash = NULL WHERE message_id = ? AND source_part_key = 'mime:4'`, wantStatus: AuditInconclusive, wantHashes: AuditInconclusive, wantPartKeys: AuditInconclusive},
		{name: "empty part has nonempty sibling hash", query: `UPDATE attachments SET content_hash = (SELECT content_hash FROM attachments WHERE message_id = ? AND source_part_key = 'mime:2') WHERE source_part_key = 'mime:4'`, wantStatus: AuditMismatch, wantPartKeys: AuditMatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			e, source, id := syncEmptyMIMEAttachments(t)
			_, err := e.Syncer.RepairMessage(t.Context(), RepairRequest{Reference: "empty-parts", SourceID: source.ID})
			require.NoError(err)
			_, err = e.Store.DB().ExecContext(t.Context(), e.Store.Rebind(tc.query), id)
			require.NoError(err)
			if tc.legacyEmpty {
				// Legacy rows are unique per hash, so identical empty parts share one row.
				_, err = e.Store.DB().ExecContext(t.Context(), e.Store.Rebind(`UPDATE attachments SET source_part_key = NULL WHERE message_id = ? AND source_part_key = 'mime:4'`), id)
				require.NoError(err)
			}
			before := attachmentSnapshot(t, e.Store, id)
			results := collectAudit(t, e.Syncer, source.ID)
			if tc.wantStatus == "" {
				assert.Empty(results)
			} else {
				require.Len(results, 1)
				assert.Equal(tc.wantStatus, results[0].Status)
				if tc.wantStatus == AuditMismatch {
					assert.Equal(AuditMismatch, results[0].Fields[AuditFieldAttachmentHashes])
				}
				if tc.wantHashes != "" {
					assert.Equal(tc.wantHashes, results[0].Fields[AuditFieldAttachmentHashes])
				}
				if tc.wantPartKeys != "" {
					assert.Equal(tc.wantPartKeys, results[0].Fields[AuditFieldAttachmentPartKeys])
				}
			}
			assert.Equal(before, attachmentSnapshot(t, e.Store, id), "audit must not rewrite empty or conflicting occurrences")
		})
	}
}

func TestAuditGmailMessagesDoesNotOmitApplePlaceholder(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e := attachmentPersistenceEnv(t)
	raw := testemail.NewMessage().WithAttachment("unavailable.bin", "application/octet-stream", nil).Bytes()
	raw = []byte(strings.Replace(string(raw), "Content-Disposition:", "X-Apple-Content-Length: 12\r\nContent-Disposition:", 1))
	parsed, err := mime.Parse(raw)
	require.NoError(err)
	require.Len(parsed.Attachments, 1)
	require.True(parsed.Attachments[0].IsApplePlaceholder)
	require.Empty(parsed.Attachments[0].Content)
	e.Mock.AddMessage("placeholder", raw, []string{"INBOX"})
	service := New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
	_, err = service.Full(t.Context(), testEmail)
	require.NoError(err)
	source := e.CreateSource(t)
	results := collectAudit(t, service, source.ID)
	require.Len(results, 1, "unavailable placeholder content is not an optional empty attachment")
	assert.Equal(AuditMismatch, results[0].Status)
	assert.Equal(AuditMismatch, results[0].Fields[AuditFieldAttachmentHashes])
}

func syncEmptyMIMEAttachments(t *testing.T) (*TestEnv, *store.Source, int64) {
	t.Helper()
	require := require.New(t)
	e := attachmentPersistenceEnv(t)
	raw := testemail.NewMessage().
		WithAttachment("one.bin", "application/octet-stream", []byte("same bytes")).
		WithAttachment("two.bin", "application/octet-stream", []byte("same bytes")).
		WithAttachment("empty-one.bin", "application/octet-stream", nil).
		WithAttachment("empty-two.bin", "application/octet-stream", nil).Bytes()
	e.Mock.AddMessage("empty-parts", raw, []string{"INBOX"})
	e.Syncer = New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
	summary, err := e.Syncer.Full(t.Context(), testEmail)
	require.NoError(err)
	require.Zero(summary.Errors)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(t.Context(), source.ID, []string{"empty-parts"})
	require.NoError(err)
	return e, source, ids["empty-parts"]
}
