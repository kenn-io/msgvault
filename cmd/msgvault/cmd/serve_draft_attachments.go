package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// forwardDraftAttachmentWrites carries retained catalog rows onto a replacement draft.
func (a *storeAPIAdapter) forwardDraftAttachmentWrites(ctx context.Context, currentMessageID int64, replacement imaplib.ReplyDraft) ([]store.AttachmentWrite, error) {
	if !imaplib.IsGeneratedForward(replacement.Raw) && (replacement.Parsed == nil || len(replacement.Parsed.Attachments) == 0) {
		return nil, nil
	}
	refs, err := a.store.MessageMIMEAttachmentsContext(ctx, currentMessageID)
	if err != nil {
		return nil, err
	}
	return prepareIMAPDraftAttachmentWrites(ctx, replacement.Parsed, refs)
}

// matchForwardAttachmentRef prefers the first unused keyed row with the part's
// metadata, then a keyless legacy row. Part keys are not compared: a forward
// numbers its parts differently from the message its rows came from.
func matchForwardAttachmentRef(part msgmime.Attachment, refs []store.AttachmentRef, used []bool) int {
	named, legacy := -1, -1
	for i, ref := range refs {
		if !strings.EqualFold(ref.ContentHash, part.ContentHash) {
			continue
		}
		if ref.SourcePartKey != "" {
			// Keyed rows record one occurrence each, with its own Content-ID.
			if !used[i] && ref.Filename == part.Filename && matchesStoredContentID(ref.ContentID, part.ContentID) {
				return i
			}
			continue
		}
		// Keyless legacy rows are unique per hash, keep only the first part's
		// metadata and may lack a Content-ID, so one may back several identical parts.
		if named < 0 && ref.Filename == part.Filename && (ref.ContentID == "" || matchesStoredContentID(ref.ContentID, part.ContentID)) {
			named = i
		}
		if legacy < 0 {
			legacy = i
		}
	}
	if named >= 0 {
		return named
	}
	return legacy
}

// matchesStoredContentID also accepts the URL-decoded form that older versions
// stored, so mail archived by them can still be forwarded.
func matchesStoredContentID(stored, contentID string) bool {
	if stored == contentID {
		return true
	}
	decoded, err := url.QueryUnescape(contentID)
	return err == nil && stored == decoded
}

// prepareIMAPDraftAttachmentWrites binds generated MIME occurrences to the
// catalog references that already own their bytes. A hash by itself never
// creates a new catalog reference.
func prepareIMAPDraftAttachmentWrites(ctx context.Context, parsed *msgmime.Message, refs []store.AttachmentRef) ([]store.AttachmentWrite, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parsed == nil {
		return nil, errors.New("parse generated draft before preparing attachments")
	}
	writes := make([]store.AttachmentWrite, 0, len(parsed.Attachments))
	used := make([]bool, len(refs))
	for _, part := range parsed.Attachments {
		if part.Size == 0 {
			continue // sync stores no row for an empty part
		}
		refIndex := matchForwardAttachmentRef(part, refs, used)
		if refIndex < 0 {
			return nil, fmt.Errorf("generated attachment %q (%s) has no retained catalog reference", part.Filename, part.PartKey)
		}
		ref := refs[refIndex]
		used[refIndex] = true
		if ref.State != "" && ref.State != attachmentpolicy.StateStored {
			return nil, fmt.Errorf("attachment %q is %s", ref.Filename, ref.State)
		}
		writes = append(writes, attachmentWriteFromRef(part, ref))
	}
	return writes, nil
}

func isStoredAttachmentRef(ref store.AttachmentRef) bool {
	return ref.StoragePath != "" &&
		(ref.State == "" || ref.State == attachmentpolicy.StateStored) &&
		ref.SkipReason == ""
}

func attachmentWriteFromRef(part msgmime.Attachment, ref store.AttachmentRef) store.AttachmentWrite {
	role, roleSource := store.AttachmentRoleFromMIME(part.Disposition, part.IsInline, part.ContentID)
	return store.AttachmentWrite{
		Filename:      part.Filename,
		MIMEType:      part.ContentType,
		StoragePath:   ref.StoragePath,
		ContentHash:   strings.ToLower(ref.ContentHash),
		Size:          int64(part.Size),
		MediaType:     ref.MediaType,
		Width:         ref.Width,
		Height:        ref.Height,
		DurationMS:    ref.DurationMS,
		Metadata:      ref.Metadata,
		Role:          role,
		RoleSource:    roleSource,
		SourcePartKey: part.PartKey,
		ContentID:     part.ContentID,
		State:         ref.State,
		SkipReason:    ref.SkipReason,
	}
}
