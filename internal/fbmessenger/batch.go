package fbmessenger

import (
	"context"
	"fmt"
	"os"

	"go.kenn.io/msgvault/internal/store"
)

// defaultBatchSize is the most messages written in one transaction. SQLite has
// one writer, so a larger batch would keep other syncs waiting longer.
const defaultBatchSize = 50

// pendingMessage is one message ready to write. Its participants are resolved
// and its attachment files are stored, so writing it touches only the database.
type pendingMessage struct {
	data        *store.MessagePersistData
	attachments []pendingAttachment
	reactions   []store.ReactionRef
}

// pendingAttachment is one attachment row to write. contentHash is set when
// the file could be hashed, even if storing it failed.
type pendingAttachment struct {
	write        store.AttachmentWrite
	contentHash  string
	existingHash string
}

// stored reports whether the attachment's file is in the attachment store.
func (a pendingAttachment) stored() bool { return a.write.StoragePath != "" }

// writeMessages writes each message with its labels, attachments, and
// reactions. All of them commit in one transaction or none do.
func writeMessages(ctx context.Context, st *store.Store, sourceID int64, labelIDs []int64, batch []pendingMessage) error {
	data := make([]*store.MessagePersistData, len(batch))
	for i := range batch {
		data[i] = batch[i].data
	}
	return st.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
		ids, err := st.PersistMessagesContext(ctx, data)
		if err != nil {
			return err
		}
		for i, messageID := range ids {
			if err := st.AddMessageLabels(ctx, messageID, labelIDs); err != nil {
				return fmt.Errorf("link labels: %w", err)
			}
			for _, att := range batch[i].attachments {
				if err := writeAttachment(ctx, st, messageID, att); err != nil {
					return err
				}
			}
			for _, r := range batch[i].reactions {
				if err := st.UpsertReaction(ctx, messageID, r.ParticipantID, r.Type, r.Value, r.CreatedAt); err != nil {
					return fmt.Errorf("upsert reaction: %w", err)
				}
			}
		}
		return nil
	})
}

// writeAttachment upserts one attachment row and removes the placeholder rows
// it replaces. An attachment whose file is not stored now keeps the row an
// earlier import stored for it.
func writeAttachment(ctx context.Context, st *store.Store, messageID int64, att pendingAttachment) error {
	placeholderHash := att.write.SourcePartKey
	keep := false
	if att.stored() {
		if err := st.DeleteUnstoredAttachmentByHashContext(ctx, messageID, att.contentHash); err != nil {
			return fmt.Errorf("delete failed stored attachment: %w", err)
		}
	} else {
		var err error
		if keep, err = hasStoredAttachment(ctx, st, messageID, att.existingHash, placeholderHash); err != nil {
			return fmt.Errorf("check stored attachment: %w", err)
		}
	}
	if !keep {
		if err := st.UpsertAttachmentRecord(ctx, messageID, att.write); err != nil {
			return fmt.Errorf("upsert attachment: %w", err)
		}
	}
	if err := st.DeleteLegacyHashlessAttachmentsContext(ctx, messageID); err != nil {
		return fmt.Errorf("delete legacy hashless attachment: %w", err)
	}
	var err error
	switch {
	case keep || att.stored():
		err = st.DeleteUnstoredAttachmentByHashContext(ctx, messageID, placeholderHash)
	case att.contentHash != "":
		err = st.DeleteUnstoredAttachmentByHashContext(ctx, messageID, att.contentHash)
	default:
		err = st.DeleteUnstoredAttachmentByMetadataContext(ctx, messageID, att.write.Filename, att.write.MIMEType)
	}
	if err != nil {
		return fmt.Errorf("delete replaced attachment placeholder: %w", err)
	}
	return nil
}

// prepareAttachments stores the message's attachment files and builds their
// rows.
func prepareAttachments(ctx context.Context, exportRoot *os.Root, absRoot string, attachments []Attachment, attachmentsDir string) []pendingAttachment {
	prepared := make([]pendingAttachment, len(attachments))
	for i, att := range attachments {
		storagePath, contentHash, size := handleAttachment(ctx, exportRoot, absRoot, att, attachmentsDir)
		partKey := fbAttachmentHash(att, i)
		role, roleSource := store.AttachmentRoleStandalone, store.AttachmentRoleSourceImporterSemantics
		if att.Kind == "sticker" {
			role, roleSource = store.AttachmentRoleSticker, store.AttachmentRoleSourceProviderExplicit
		}
		p := pendingAttachment{
			contentHash:  contentHash,
			existingHash: contentHash,
			write: store.AttachmentWrite{
				Filename: att.Filename, MIMEType: att.MimeType, StoragePath: storagePath,
				ContentHash: partKey, Size: int64(size), SourceAttachmentID: att.URI,
				MediaType: att.Kind, Role: role, RoleSource: roleSource,
				SourcePartKey: partKey,
			},
		}
		if p.stored() {
			p.write.ContentHash = contentHash
		} else if contentHash == "" {
			p.existingHash = hashAttachmentSource(exportRoot, absRoot, att)
		}
		prepared[i] = p
	}
	return prepared
}
