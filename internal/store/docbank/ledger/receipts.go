package ledger

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

type DocbankAttachmentRef struct {
	Endpoint  string `json:"endpoint"`
	Folder    string `json:"folder"`
	NodeID    int64  `json:"node_id"`
	VersionID string `json:"version_id"`
	BlobHash  string `json:"blob_hash"`
}

// AttachmentContentHash recovers a missing hash from a trusted CAS path.
func AttachmentContentHash(contentHash, storagePath string) string {
	if contentHash == "" {
		contentHash, _ = dbcore.CASPathHash(storagePath)
	}
	return contentHash
}

// AttachmentReceiptHash keeps hashless pending rows out of receipt lookup.
func AttachmentReceiptHash(contentHash, storagePath, sourceAttachmentID string) string {
	_, receiptHash := AttachmentReadHashes(contentHash, storagePath, sourceAttachmentID)
	return receiptHash
}

// AttachmentReadHashes recovers a CAS hash once and restricts alias receipts to trusted providers.
func AttachmentReadHashes(contentHash, storagePath, sourceAttachmentID string) (string, string) {
	recoveredHash := AttachmentContentHash(contentHash, storagePath)
	if IsURLStoragePath(storagePath) {
		return recoveredHash, ""
	}
	trustedAlias := slices.ContainsFunc(docbankAliasProviders, func(provider string) bool {
		return strings.HasPrefix(sourceAttachmentID, provider+":")
	})
	if contentHash == "" && !trustedAlias {
		return recoveredHash, ""
	}
	return recoveredHash, recoveredHash
}

// IsURLStoragePath reports a remote storage path, matching the scheme case-insensitively.
func IsURLStoragePath(storagePath string) bool {
	lowerPath := strings.ToLower(storagePath)
	return strings.HasPrefix(lowerPath, "http://") || strings.HasPrefix(lowerPath, "https://")
}

// ReceiptChunk bounds the hashes in one receipt query below backend variable limits.
const ReceiptChunk = 512

type Reader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// LoadDocbankAttachmentRefs returns delivered receipts keyed by lowercase hash.
// Only destinations with a registered journal consumer, the active mirror, contribute.
func LoadDocbankAttachmentRefs(
	ctx context.Context, db Reader, rebind func(string) string, prefix string, hashes []string,
) (map[string][]DocbankAttachmentRef, error) {
	refs := make(map[string][]DocbankAttachmentRef)
	seen := make(map[string]bool, len(hashes))
	var unique []any
	for _, hash := range hashes {
		if hash = strings.ToLower(hash); hash != "" && !seen[hash] {
			seen[hash] = true
			unique = append(unique, hash)
		}
	}
	for chunk := range slices.Chunk(unique, ReceiptChunk) {
		query := fmt.Sprintf(`
			SELECT endpoint, folder, node_id, version_id, content_hash
			FROM %[1]sdocbank_attachment_deliveries d
			WHERE state = 'delivered'
			  AND EXISTS (
				SELECT 1 FROM %[1]sattachment_change_consumers c
				WHERE c.consumer_key = 'docbank-mirror:' || d.destination_key)
			  AND content_hash IN (?%[2]s)
			ORDER BY destination_key`, prefix, strings.Repeat(",?", len(chunk)-1))
		err := func() error {
			rows, err := db.QueryContext(ctx, rebind(query), chunk...)
			if err != nil {
				return fmt.Errorf("read attachment mirror receipts: %w", err)
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var r DocbankAttachmentRef
				if err := rows.Scan(&r.Endpoint, &r.Folder, &r.NodeID, &r.VersionID, &r.BlobHash); err != nil {
					return fmt.Errorf("scan attachment mirror receipt: %w", err)
				}
				refs[r.BlobHash] = append(refs[r.BlobHash], r)
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	return refs, nil
}
