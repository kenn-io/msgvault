package storetest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func CreateJournalAttachment(
	t *testing.T,
	f *Fixture,
	messageID int64,
	partKey string,
	hashCharacter string,
) int64 {
	t.Helper()
	hash := strings.Repeat(hashCharacter, 64)
	require.NoError(t, f.Store.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "synthetic.pdf", MIMEType: "application/pdf", Size: 64,
		StoragePath: hash[:2] + "/" + hash, ContentHash: hash,
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
		SourcePartKey: partKey,
	}))
	var id int64
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT id FROM attachments WHERE message_id = ? AND source_part_key = ?`), messageID, partKey).Scan(&id))
	return id
}

func AttachmentChangeCount(t *testing.T, f *Fixture) int {
	t.Helper()
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachment_change_log`).Scan(&count))
	return count
}
