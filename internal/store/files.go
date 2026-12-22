package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// FileMetadata is the transactional authority for one attachment row and its
// containing archive identities. StoragePath is retained only for local blobs;
// URL-backed rows expose URL and deliberately clear content-hash authority.
// SourceID, SourceMessageID, MessageType, and ConversationType carry the
// facts that determine the containing item's canonical explore entry key.
type FileMetadata struct {
	ID               int64
	MessageID        int64
	ConversationID   int64
	SourceID         int64
	SourceMessageID  string
	MessageType      string
	ConversationType string
	Filename         string
	MimeType         string
	Size             int64
	ContentHash      string
	StoragePath      string
	URL              string
	AttachmentRole   AttachmentRole
	RoleSource       AttachmentRoleSource
	SourcePartKey    string
	Docbank          []DocbankAttachmentRef
	ContentID        string
	receiptHash      string
}

// AttachmentBlobHiddenContext reports whether every reference to a blob is
// on a dedup-hidden message. With no references, owner recovery still depends
// on the blob reader. Maintenance and undo retain access to hidden bytes.
func (s *Store) AttachmentBlobHiddenContext(ctx context.Context, hash string) (bool, error) {
	hash, err := normalizeBlobHash(hash)
	if err != nil {
		return false, err
	}
	path := hash[:2] + "/" + hash
	var hidden bool
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) > 0 AND COUNT(*) FILTER (WHERE `+LiveMessagesWhere("m", false)+`) = 0
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE LOWER(a.content_hash) = ? OR LOWER(a.thumbnail_hash) = ?
		   OR (COALESCE(a.content_hash, '') = '' AND a.storage_path = ?)`,
		hash, hash, path).Scan(&hidden)
	return hidden, err
}

func (s *Store) GetFileMetadata(ctx context.Context, id int64) (*FileMetadata, error) {
	files, err := s.GetFileMetadataBatch(ctx, []int64{id})
	if err != nil {
		return nil, err
	}
	file, ok := files[id]
	if !ok {
		return nil, nil //nolint:nilnil // not-found is a normal metadata lookup result
	}
	refs, err := LoadDocbankAttachmentRefs(ctx, ReadDBContext(ctx, s.db.DB), s.Rebind, "", []string{file.receiptHash})
	if err != nil {
		return nil, err
	}
	file.Docbank = refs[strings.ToLower(file.receiptHash)]
	return &file, nil
}

// GetFileMetadataBatch resolves one bounded page without delivery receipts.
// Attachments on dedup-hidden messages (deleted_at IS NOT NULL) are
// omitted so known-ID lookups cannot resolve rows the archive hides;
// source-deleted messages stay visible, matching archive views.
func (s *Store) GetFileMetadataBatch(ctx context.Context, ids []int64) (map[int64]FileMetadata, error) {
	result := make(map[int64]FileMetadata, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, errors.New("file ID must be positive")
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	placeholders := make([]string, len(unique))
	args := make([]any, len(unique))
	for i, id := range unique {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT a.id, a.message_id, m.conversation_id,
			m.source_id, COALESCE(m.source_message_id, ''),
			COALESCE(m.message_type, ''), COALESCE(c.conversation_type, ''),
			COALESCE(a.filename, ''), COALESCE(a.mime_type, ''), COALESCE(a.size, 0),
			COALESCE(a.content_hash, ''), COALESCE(a.storage_path, ''),
			a.attachment_role, a.role_source,
			COALESCE(a.source_part_key, ''), COALESCE(a.content_id, ''), COALESCE(a.source_attachment_id, '')
		FROM attachments a
		JOIN messages m ON m.id = a.message_id
		JOIN conversations c ON c.id = m.conversation_id
		WHERE a.id IN (`+strings.Join(placeholders, ",")+`)
		  AND `+LiveMessagesWhere("m", false)+`
		ORDER BY a.id`), args...)
	if err != nil {
		return nil, fmt.Errorf("get file metadata batch: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var file FileMetadata
		var sourceAttachmentID string
		if err := rows.Scan(&file.ID, &file.MessageID, &file.ConversationID,
			&file.SourceID, &file.SourceMessageID, &file.MessageType, &file.ConversationType,
			&file.Filename, &file.MimeType, &file.Size, &file.ContentHash, &file.StoragePath,
			&file.AttachmentRole, &file.RoleSource, &file.SourcePartKey, &file.ContentID, &sourceAttachmentID); err != nil {
			return nil, fmt.Errorf("scan file metadata: %w", err)
		}
		normalizeFileMetadataStorage(&file, sourceAttachmentID)
		result[file.ID] = file
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate file metadata: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return result, nil
}

func normalizeFileMetadataStorage(file *FileMetadata, sourceAttachmentID string) {
	file.ContentHash, file.receiptHash = AttachmentReadHashes(file.ContentHash, file.StoragePath, sourceAttachmentID)
	if IsURLStoragePath(file.StoragePath) {
		file.URL = file.StoragePath
		file.StoragePath = ""
		file.ContentHash = ""
	}
}
