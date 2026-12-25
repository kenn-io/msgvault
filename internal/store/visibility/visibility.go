// Package visibility checks saved archive references against deduplication state.
package visibility

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packdb"
)

// ErrMessageHidden is returned for an internal ID whose row is a hidden
// duplicate. It wraps ErrMessageNotFound; code that retries a missing number as
// a provider message ID must check it first, or it can open another message.
var ErrMessageHidden = fmt.Errorf("%w: hidden as a duplicate; if deduplication hid it, restore it with 'msgvault deduplicate --undo <batch-id>'", store.ErrMessageNotFound)

// Archive is implemented by the store and the daemon's store adapter.
// Lightweight API test doubles may have no archive.
type Archive interface {
	DB() *sql.DB
	Rebind(query string) string
}

var _ Archive = (*store.Store)(nil)

// CheckMessage gates detail and cached reads because the store retains
// hidden messages for undo.
func CheckMessage(ctx context.Context, source any, id int64) error {
	reader, ok := source.(Archive)
	if !ok {
		return nil
	}
	visible, err := messageVisible(ctx, reader, id)
	if err != nil {
		return err
	}
	if !visible {
		return store.ErrMessageNotFound
	}
	return nil
}

// messageVisible reports whether message id exists and is not hidden.
// Callers check it before serving cached content or calling GetMessage, which
// still reads hidden rows for recovery.
func messageVisible(ctx context.Context, s Archive, id int64) (bool, error) {
	var visible bool
	err := store.ReadDBContext(ctx, s.DB()).QueryRowContext(ctx, s.Rebind(
		`SELECT EXISTS (SELECT 1 FROM messages WHERE id = ? AND `+store.LiveMessagesWhere("", false)+`)`), id,
	).Scan(&visible)
	return visible, err
}

// AttachmentBlobHidden reports whether every reference to a blob is
// on a dedup-hidden message. With no references, owner recovery still depends
// on the blob reader. Maintenance and undo retain access to hidden bytes.
func AttachmentBlobHidden(ctx context.Context, source any, hash string) (bool, error) {
	s, ok := source.(Archive)
	if !ok {
		return false, nil
	}
	hash, err := packdb.NormalizeBlobHash(hash)
	if err != nil {
		return false, err
	}
	path := hash[:2] + "/" + hash
	var hidden bool
	err = store.ReadDBContext(ctx, s.DB()).QueryRowContext(ctx, s.Rebind(`
		SELECT COUNT(*) > 0 AND COUNT(*) FILTER (WHERE `+store.LiveMessagesWhere("m", false)+`) = 0
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE LOWER(a.content_hash) = ? OR LOWER(a.thumbnail_hash) = ?
		   OR (COALESCE(a.content_hash, '') = '' AND a.storage_path = ?)`),
		hash, hash, path).Scan(&hidden)
	return hidden, err
}
