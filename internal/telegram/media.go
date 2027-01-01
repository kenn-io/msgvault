package telegram

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

func isMediaWarning(value string) bool {
	switch value {
	case "(File unavailable, please try again later)",
		"(File exceeds maximum size. Change data exporting settings to download.)",
		"(File not included. Change data exporting settings to download.)":
		return true
	}
	return false
}

// isRenumberedDesktopPhoto reports whether two Telegram Desktop photo filenames
// differ only by Desktop's per-export photo counter (photo_<N>@<timestamp>.<ext>).
func isRenumberedDesktopPhoto(slotKey, priorName, incomingName string) bool {
	if slotKey != "photo" {
		return false
	}
	if !strings.HasPrefix(priorName, "photo_") || !strings.HasPrefix(incomingName, "photo_") {
		return false
	}
	_, priorSuffix, ok1 := strings.Cut(priorName, "@")
	_, incomingSuffix, ok2 := strings.Cut(incomingName, "@")
	return ok1 && ok2 && priorSuffix != "" && priorSuffix == incomingSuffix
}

// mediaWrites prepares fixed slots before the message transaction. Existing
// slots with bytes are left intact, newly introduced media slots on current
// edits are accepted, and conflicting slots from an unversioned/obsolete export
// are skipped so a corrected export can fill them later.
func mediaWrites(ctx context.Context, st *store.Store, messageID int64, m *Message, priorRaw []byte, opts ImportOptions, summary *ImportSummary) ([]store.AttachmentWrite, error) {
	if m.Photo == "" && m.File == "" && m.Thumbnail == "" && m.ContactVCard == "" {
		if m.PendingMedia != nil && messageID == 0 {
			return pendingMediaWrites(m.PendingMedia, summary), nil
		}
		return nil, nil
	}
	var existingBySlot map[string]store.AttachmentRef
	var prior priorMessageMeta
	var hasPrior bool
	if messageID != 0 {
		refs, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
		if err != nil {
			return nil, err
		}
		existingBySlot = make(map[string]store.AttachmentRef, len(refs))
		for _, ref := range refs {
			existingBySlot[ref.SourcePartKey] = ref
		}
		if len(priorRaw) > 0 && json.Unmarshal(priorRaw, &prior) == nil {
			hasPrior = true
		}
	}
	isNewerEdit := m.newerThan(priorRaw)
	incomingET := editTime(m.EditedUnixtime)
	priorET := editTime(prior.EditedUnixtime)
	sameLocalEdit := m.Edited != "" && m.Edited == prior.Edited && (incomingET == 0 || priorET == 0 || incomingET == priorET)
	var writes []store.AttachmentWrite
	for _, slot := range []struct{ key, path string }{{"photo", m.Photo}, {"file", m.File}, {"thumbnail", m.Thumbnail}, {"contact_vcard", m.ContactVCard}} {
		if slot.path == "" {
			continue
		}
		var hasSlot bool
		if messageID != 0 {
			var ref store.AttachmentRef
			ref, hasSlot = existingBySlot[slot.key]
			if hasSlot && ref.ContentHash != "" {
				// Preserve already-archived bytes.
				continue
			}
			if !hasSlot {
				// Only introduce a new slot on an existing message when it
				// belongs to a current edit (or was already declared in the
				// saved raw payload of this revision).
				if !m.edited() && (!hasPrior || prior.slotPath(slot.key) != slot.path) {
					continue
				}
			} else if hasPrior && m.edited() && prior.edited() {
				// Never let an uncomparable local-only edit fill a timestamped
				// edit's missing slot, and across uncomparable edits reject
				// differently named files (comparing against both the archived
				// raw path and the missing slot's recorded filename so a second
				// replay cannot bypass the guard after raw JSON updates).
				if priorET > 0 && incomingET == 0 && !sameLocalEdit {
					continue
				}
				if !isNewerEdit && (incomingET == 0 || priorET == 0) && !isMediaWarning(slot.path) && filepath.IsLocal(slot.path) {
					incomingName := filepath.Base(slot.path)
					if slot.key == "file" && m.FileName != "" {
						incomingName = m.FileName
					}
					if ref.Filename != "" && ref.Filename != slot.key && ref.Filename != incomingName &&
						!isRenumberedDesktopPhoto(slot.key, ref.Filename, incomingName) {
						continue
					}
					if !sameLocalEdit {
						priorPath := prior.slotPath(slot.key)
						if priorPath != "" && filepath.IsLocal(priorPath) && !isMediaWarning(priorPath) &&
							filepath.Base(priorPath) != filepath.Base(slot.path) &&
							!isRenumberedDesktopPhoto(slot.key, filepath.Base(priorPath), filepath.Base(slot.path)) {
							continue
						}
					}
				}
			}
		}
		write := store.AttachmentWrite{SourcePartKey: slot.key, MediaType: m.MediaType, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics}
		if write.MediaType == "" {
			write.MediaType = slot.key
		}
		if slot.key == "thumbnail" {
			write.MediaType, write.Role, write.RoleSource = "thumbnail", store.AttachmentRoleThumbnail, store.AttachmentRoleSourceProviderExplicit
		} else if m.MediaType == "sticker" {
			write.Role, write.RoleSource = store.AttachmentRoleSticker, store.AttachmentRoleSourceProviderExplicit
		}
		invalidPath := !filepath.IsLocal(slot.path)
		if invalidPath && opts.Logger != nil {
			opts.Logger.Warn("telegram: media path must be local to the export; recording missing media", "slot", slot.key, "path", slot.path)
		}
		if isMediaWarning(slot.path) || invalidPath {
			summary.AttachmentsMissing++
			if messageID == 0 || !hasSlot {
				write.Filename = slot.key
				if slot.key == "file" && m.FileName != "" {
					write.Filename = m.FileName
				}
				writes = append(writes, write)
			}
			continue
		}
		write.Filename = filepath.Base(slot.path)
		if slot.key == "file" {
			if m.FileName != "" {
				write.Filename = m.FileName
			}
			write.MIMEType = m.MimeType
		}
		if write.MIMEType == "" {
			write.MIMEType = mime.TypeByExtension(strings.ToLower(filepath.Ext(write.Filename)))
		}
		if write.MIMEType == "" {
			write.MIMEType = "application/octet-stream"
		}
		if opts.AttachmentsDir != "" {
			source := filepath.Join(opts.RootDir, slot.path)
			file, _, err := fileutil.OpenRegularInDir(opts.RootDir, slot.path)
			if err == nil {
				write.StoragePath, write.ContentHash, write.Size, err = export.StoreAttachmentStream(ctx, opts.AttachmentsDir, file, 0)
				err = errors.Join(err, file.Close())
				pathErr, sourceError := errors.AsType[*os.PathError](err)
				if err != nil && (!sourceError || pathErr.Path != file.Name()) {
					return nil, fmt.Errorf("telegram: store media %q: %w", slot.path, err)
				}
			}
			if err != nil {
				if opts.Logger != nil {
					opts.Logger.Warn("telegram: cannot open media source; recording missing media", "slot", slot.key, "path", source, "error", err)
				}
				write.StoragePath, write.ContentHash, write.Size = "", "", 0
			}
		}
		if write.ContentHash == "" {
			summary.AttachmentsMissing++
			if messageID != 0 && hasSlot {
				continue
			}
		} else {
			summary.AttachmentsStored++
		}
		writes = append(writes, write)
	}
	return writes, nil
}

func pendingMediaWrites(pm *PendingMedia, summary *ImportSummary) []store.AttachmentWrite {
	summary.AttachmentsMissing++
	return []store.AttachmentWrite{PendingMediaWrite(pm)}
}

func PendingMediaWrite(pm *PendingMedia) store.AttachmentWrite {
	slot := pm.Slot
	if slot == "" {
		slot = "file"
	}
	mediaType := pm.MediaType
	if mediaType == "" {
		mediaType = slot
	}
	filename := pm.Filename
	if filename == "" {
		filename = slot
	}
	mimeType := pm.MIMEType
	if mimeType == "" {
		mimeType = mime.TypeByExtension(strings.ToLower(filepath.Ext(filename)))
	}
	write := store.AttachmentWrite{
		SourcePartKey: slot,
		Filename:      filename,
		MIMEType:      mimeType,
		MediaType:     mediaType,
		Role:          store.AttachmentRoleStandalone,
		RoleSource:    store.AttachmentRoleSourceImporterSemantics,
		State:         pm.State,
		SkipReason:    pm.SkipReason,
	}
	if mediaType == "sticker" {
		write.Role, write.RoleSource = store.AttachmentRoleSticker, store.AttachmentRoleSourceProviderExplicit
	}
	return write
}
