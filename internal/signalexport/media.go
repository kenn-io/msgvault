package signalexport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf16"

	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/contentverify"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
)

const maxMedia int64 = 256 << 20

// verifiedMedia opens contained regular files; long text is bounded and
// verified in memory. Ordinary media is verified while streaming to storage.
func verifiedMedia(ctx context.Context, r *reader, p *filePointer, limit int64, long bool) (io.ReadCloser, []byte, string, error) {
	if p == nil || len(p.Locator.Hash) != 32 {
		return nil, nil, "invalid_hash", nil
	}
	hash := hex.EncodeToString(p.Locator.Hash)
	name, reason := r.mediaName(hash)
	if reason != "" {
		return nil, nil, reason, nil
	}
	rel := "files/" + hash[:2] + "/" + name
	info, err := r.root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, "unsafe_or_nonregular", nil //nolint:nilerr // Unavailable export media is counted and retried instead of failing the import.
	}
	if info.Size() > limit {
		return nil, nil, "oversized", nil
	}
	f, err := r.root.Open(rel)
	if err != nil {
		return nil, nil, "missing_or_unsafe", nil //nolint:nilerr // Unavailable export media is counted and retried instead of failing the import.
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, "unsafe_or_nonregular", nil //nolint:nilerr // Unavailable export media is counted and retried instead of failing the import.
	}
	if info.Size() > limit {
		_ = f.Close()
		return nil, nil, "oversized", nil
	}
	if !long {
		src, err := contentverify.NewReadCloser(f, hash)
		if err != nil {
			_ = f.Close()
			return nil, nil, "invalid_hash", nil //nolint:nilerr // Invalid export media is counted and retried instead of failing the import.
		}
		return src, nil, "", nil
	}
	data, err := io.ReadAll(io.LimitReader(&export.ContextReader{Context: ctx, Reader: f}, limit+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, nil, "", fmt.Errorf("read Signal media %s: %w", rel, err)
	}
	if int64(len(data)) > limit {
		return nil, nil, "oversized", nil
	}
	if err := contentverify.VerifyBytes(data, hash); err != nil {
		return nil, nil, "hash_mismatch", nil //nolint:nilerr // Corrupt export media is counted and retried instead of failing the import.
	}
	return io.NopCloser(bytes.NewReader(data)), data, "", nil
}

type mediaResult struct {
	body             string
	writes           []store.AttachmentWrite
	mediaChanged     bool
	repairedLongText string
	longTextRepaired bool
	mentionRepaired  string
	mentionsRepaired bool
}

const objectReplacementRune = '\uFFFC'

type normalizedMention struct {
	start int
	aci   string
}

func extractExportMentions(ranges []bodyRange) []normalizedMention {
	var mentions []normalizedMention
	for _, br := range ranges {
		if aci := parseSignalUUID(br.MentionACI); aci != "" && (br.Length == 0 || br.Length == 1) {
			mentions = append(mentions, normalizedMention{start: br.Start, aci: aci})
		}
	}
	slices.SortFunc(mentions, func(a, b normalizedMention) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		return cmp.Compare(a.aci, b.aci)
	})
	return mentions
}

func hasExportMentions(ranges []bodyRange) bool {
	return len(extractExportMentions(ranges)) > 0
}

func mentionIdentitiesEqual(a, b []bodyRange) bool {
	return slices.Equal(extractExportMentions(a), extractExportMentions(b))
}

func readVerifiedLongText(ctx context.Context, st *store.Store, r *reader, attachmentsDir string, prev store.AttachmentRef, slotPtr *filePointer) ([]byte, bool, error) {
	if attachmentsDir != "" && prev.ContentHash != "" {
		if blobs, err := attachmentstore.New(packcatalog.New(st), attachmentsDir); err == nil {
			reader, _, openErr := blobs.OpenStream(ctx, prev.ContentHash)
			if openErr == nil {
				data, readErr := io.ReadAll(io.LimitReader(&export.ContextReader{Context: ctx, Reader: reader}, maxRecord+1))
				readErr = errors.Join(readErr, reader.Close())
				_ = blobs.Close()
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				if readErr == nil && int64(len(data)) <= maxRecord && contentverify.VerifyBytes(data, prev.ContentHash) == nil {
					return data, true, nil
				}
			} else {
				_ = blobs.Close()
			}
		}
		if prev.StoragePath != "" {
			if resolved, err := attachmentstore.ResolveRecordedPath(attachmentsDir, prev.StoragePath); err == nil {
				f, openErr := os.Open(resolved)
				if openErr == nil {
					data, readErr := io.ReadAll(io.LimitReader(&export.ContextReader{Context: ctx, Reader: f}, maxRecord+1))
					readErr = errors.Join(readErr, f.Close())
					if ctx.Err() != nil {
						return nil, false, ctx.Err()
					}
					if readErr == nil && int64(len(data)) <= maxRecord && contentverify.VerifyBytes(data, prev.ContentHash) == nil {
						return data, true, nil
					}
				}
			}
		}
	}
	ptr := slotPtr
	if ptr == nil || hex.EncodeToString(ptr.Locator.Hash) != prev.ContentHash {
		if rawHash, err := hex.DecodeString(prev.ContentHash); err == nil && len(rawHash) == 32 {
			ptr = &filePointer{}
			ptr.Locator.Hash = rawHash
		}
	}
	if ptr != nil {
		src, data, reason, err := verifiedMedia(ctx, r, ptr, maxRecord, true)
		if err != nil {
			return nil, false, err
		}
		if src != nil {
			_ = src.Close()
			if reason == "" {
				return data, true, nil
			}
		}
	}
	return nil, false, nil
}

// matchesRepairableMentionBody reports whether archived equals rawText with
// each mention placeholder rendered as either the raw U+FFFC placeholder,
// "@Signal user", "@<phone>", or its current resolved "@<name>". This accepts
// partially resolved bodies (for example one resolved mention plus one
// "@Signal user" placeholder) while rejecting tampered or unrelated text.
func matchesRepairableMentionBody(archived, rawText string, ranges []bodyRange, r *reader) bool {
	mentions := extractExportMentions(ranges)
	if len(mentions) == 0 || !strings.ContainsRune(rawText, objectReplacementRune) {
		return archived == rawText
	}
	rest := archived
	next := 0
	offset := 0
	for _, ch := range rawText {
		for next < len(mentions) && mentions[next].start < offset {
			next++
		}
		if ch == objectReplacementRune && next < len(mentions) && mentions[next].start == offset {
			var candidates []string
			if r != nil {
				if p, ok := r.peersByACI[mentions[next].aci]; ok {
					if name := cmp.Or(p.name, p.phone); name != "" {
						candidates = append(candidates, "@"+name)
					}
					if p.phone != "" && p.phone != p.name {
						candidates = append(candidates, "@"+p.phone)
					}
				}
			}
			candidates = append(candidates, "@Signal user", string(objectReplacementRune))
			matched := false
			for _, cand := range candidates {
				if after, ok := strings.CutPrefix(rest, cand); ok {
					rest = after
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
			next++
		} else {
			runeStr := string(ch)
			after, ok := strings.CutPrefix(rest, runeStr)
			if !ok {
				return false
			}
			rest = after
		}
		offset += utf16.RuneLen(ch)
	}
	return rest == ""
}

// applyExportMentions replaces U+FFFC mention placeholders at UTF-16 offsets
// with "@name" using the export's recipient list.
func applyExportMentions(body string, ranges []bodyRange, r *reader) string {
	if body == "" || len(ranges) == 0 || !strings.ContainsRune(body, objectReplacementRune) {
		return body
	}
	mentions := extractExportMentions(ranges)
	if len(mentions) == 0 {
		return body
	}
	var b strings.Builder
	next := 0
	offset := 0
	for _, ch := range body {
		for next < len(mentions) && mentions[next].start < offset {
			next++
		}
		if ch == objectReplacementRune && next < len(mentions) && mentions[next].start == offset {
			name := "Signal user"
			if r != nil {
				if p, ok := r.peersByACI[mentions[next].aci]; ok {
					name = cmp.Or(p.name, p.phone, "Signal user")
				}
			}
			b.WriteByte('@')
			b.WriteString(name)
			next++
		} else {
			b.WriteRune(ch)
		}
		offset += utf16.RuneLen(ch)
	}
	return b.String()
}

func mediaWrites(ctx context.Context, st *store.Store, r *reader, messageID int64, m *standardMessage, opts ImportOptions, s *ImportSummary) (mediaResult, error) {
	var res mediaResult
	var ranges []bodyRange
	if m.Text != nil {
		ranges = m.Text.Ranges
		res.body = applyExportMentions(m.Text.Body, ranges, r)
	}
	mediaSlots, err := export.LoadMediaSlots(ctx, st, messageID)
	if err != nil {
		return mediaResult{}, err
	}
	type slot struct {
		key  string
		p    *filePointer
		long bool
	}
	var slots []slot
	var oldLongText *filePointer
	var savedRanges []bodyRange
	var savedTextBody string
	var hasSavedSnapshot bool
	var archivedBody string
	var archivedLoaded bool
	loadArchivedBody := func() (string, error) {
		if !archivedLoaded {
			var err error
			archivedBody, err = st.GetMessageBodyText(ctx, messageID)
			if err != nil {
				return "", err
			}
			archivedLoaded = true
		}
		return archivedBody, nil
	}
	if messageID == 0 {
		slots = make([]slot, 0, len(m.Attachments)+1)
		for i, a := range m.Attachments {
			slots = append(slots, slot{key: fmt.Sprintf("attachment:%d", i), p: a.Pointer})
		}
		if m.LongText != nil {
			slots = append(slots, slot{key: "long_text", p: m.LongText, long: true})
		}
	} else {
		// Replays repair missing slots strictly against the saved snapshot's
		// original attachment hashes and mention ranges, and report later changes.
		hasExistingMedia := len(mediaSlots.Existing) > 0
		needSaved := hasExistingMedia || len(m.Attachments) > 0 || m.LongText != nil || hasExportMentions(ranges) ||
			(m.Text != nil && strings.ContainsRune(m.Text.Body, objectReplacementRune))
		if !needSaved {
			archived, err := loadArchivedBody()
			if err != nil {
				return mediaResult{}, err
			}
			if strings.ContainsRune(archived, objectReplacementRune) || strings.Contains(archived, "@Signal user") {
				needSaved = true
			}
		}
		if needSaved {
			raw, err := st.GetMessageRawContext(ctx, messageID)
			if err != nil {
				return mediaResult{}, fmt.Errorf("read saved attachment details: %w", err)
			}
			var old chatItem
			if err := json.Unmarshal(raw, &old); err != nil {
				return mediaResult{}, fmt.Errorf("read saved attachment details: %w", err)
			}
			if old.Standard != nil {
				hasSavedSnapshot = true
				if old.Standard.Text != nil {
					savedRanges = old.Standard.Text.Ranges
					savedTextBody = old.Standard.Text.Body
				}
				res.mediaChanged = attachmentsChanged(old.Standard, m) || !mentionIdentitiesEqual(savedRanges, ranges)
				oldLongText = old.Standard.LongText
				claimed := map[int]bool{}
				for i, a := range old.Standard.Attachments {
					p := a.Pointer
					if p == nil || len(p.Locator.Hash) == 0 {
						p = matchingSavedPointer(a, old.Standard.Attachments, m, claimed)
					}
					slots = append(slots, slot{key: fmt.Sprintf("attachment:%d", i), p: p})
				}
				if old.Standard.LongText != nil {
					p := old.Standard.LongText
					if len(p.Locator.Hash) == 0 {
						p = nil
						if m.LongText != nil && len(old.Standard.LongText.Locator.Key) > 0 && bytes.Equal(old.Standard.LongText.Locator.Key, m.LongText.Locator.Key) {
							p = m.LongText
						}
					}
					slots = append(slots, slot{key: "long_text", p: p, long: true})
				}
			}
		}
	}

	hasStoredLongText := false
	for _, slot := range slots {
		if !mediaSlots.Pending(slot.key) {
			if slot.long && messageID != 0 {
				if prev := mediaSlots.Existing[slot.key]; prev.ContentHash != "" {
					hasStoredLongText = true
					archived, err := loadArchivedBody()
					if err != nil {
						return mediaResult{}, err
					}
					sameHash := m.LongText != nil && (hex.EncodeToString(m.LongText.Locator.Hash) == prev.ContentHash ||
						(len(m.LongText.Locator.Hash) == 0 && oldLongText != nil && len(oldLongText.Locator.Key) > 0 && bytes.Equal(oldLongText.Locator.Key, m.LongText.Locator.Key)))
					if !sameHash {
						res.mediaChanged = true
					}
					if !hasExportMentions(savedRanges) {
						if contentverify.VerifyBytes([]byte(archived), prev.ContentHash) != nil {
							res.mediaChanged = true
						}
						res.body = archived
					} else {
						origBytes, ok, err := readVerifiedLongText(ctx, st, r, opts.AttachmentsDir, prev, slot.p)
						if err != nil {
							return mediaResult{}, err
						}
						if ok {
							rawText := string(origBytes)
							expected := applyExportMentions(rawText, savedRanges, r)
							switch {
							case archived == expected:
								res.body = archived
							case expected != archived && matchesRepairableMentionBody(archived, rawText, savedRanges, r):
								res.mentionRepaired = expected
								res.mentionsRepaired = true
								res.body = expected
							default:
								res.mediaChanged = true
								res.body = archived
							}
						} else {
							res.body = archived
						}
					}
				}
			}
			continue
		}
		limit := maxMedia
		if slot.long {
			limit = maxRecord
		}
		src, data, reason, err := verifiedMedia(ctx, r, slot.p, limit, slot.long)
		if err != nil {
			return mediaResult{}, err
		}
		write := store.AttachmentWrite{
			SourcePartKey: slot.key,
			Filename:      "attachment",
			MIMEType:      "application/octet-stream",
			Role:          store.AttachmentRoleStandalone,
			RoleSource:    store.AttachmentRoleSourceImporterSemantics,
		}
		if slot.p != nil {
			if name := path.Base(strings.ReplaceAll(slot.p.FileName, "\\", "/")); name != "" && name != "." && name != "/" {
				write.Filename = name
			}
			if slot.p.ContentType != "" {
				write.MIMEType = slot.p.ContentType
			}
		}
		if src != nil {
			write.StoragePath, write.ContentHash, write.Size, err = export.StoreAttachmentStream(ctx, opts.AttachmentsDir, src, limit)
			err = errors.Join(err, src.Close())
			switch {
			case ctx.Err() != nil:
				return mediaResult{}, ctx.Err()
			case errors.Is(err, contentverify.ErrMismatch):
				reason = "hash_mismatch"
			case errors.Is(err, export.ErrAttachmentTooLarge):
				reason = "changed_file"
			case err != nil:
				return mediaResult{}, fmt.Errorf("read or store Signal media %s: %w", hex.EncodeToString(slot.p.Locator.Hash), err)
			}
			if reason != "" {
				write.StoragePath, write.ContentHash, write.Size = "", "", 0
			} else if slot.long {
				if messageID == 0 {
					res.body = applyExportMentions(string(data), ranges, r)
				} else {
					res.repairedLongText = applyExportMentions(string(data), savedRanges, r)
					res.longTextRepaired = true
				}
			}
		}
		if reason != "" {
			s.AttachmentsMissing++
			s.MediaMissing[reason]++
			if slot.long {
				s.Omitted["incomplete_long_text"]++
			}
			if !mediaSlots.Keep(write) {
				continue
			}
		} else {
			s.AttachmentsStored++
		}
		res.writes = append(res.writes, write)
	}
	if messageID != 0 && hasSavedSnapshot && !hasStoredLongText && !res.longTextRepaired && hasExportMentions(savedRanges) {
		archived, err := loadArchivedBody()
		if err != nil {
			return mediaResult{}, err
		}
		expected := applyExportMentions(savedTextBody, savedRanges, r)
		if expected != archived && matchesRepairableMentionBody(archived, savedTextBody, savedRanges, r) {
			res.mentionRepaired = expected
			res.mentionsRepaired = true
		}
	}
	return res, nil
}

func attachmentsChanged(old, current *standardMessage) bool {
	if len(old.Attachments) != len(current.Attachments) || (old.LongText == nil) != (current.LongText == nil) {
		return true
	}
	for i := range old.Attachments {
		if ok, _ := sameAttachmentIdentity(old.Attachments[i], current.Attachments[i]); !ok {
			return true
		}
	}
	if old.LongText != nil {
		if ok, _ := samePointerIdentity(old.LongText, current.LongText); !ok {
			return true
		}
	}
	return false
}

// matchingSavedPointer fills a hashless saved attachment only from a unique,
// unclaimed attachment in current sharing the same ClientUUID or locator key.
func matchingSavedPointer(old messageAttachment, originals []messageAttachment, m *standardMessage, claimed map[int]bool) *filePointer {
	for _, idFn := range []func(messageAttachment) []byte{
		func(a messageAttachment) []byte { return a.ClientUUID },
		func(a messageAttachment) []byte {
			if a.Pointer == nil {
				return nil
			}
			return a.Pointer.Locator.Key
		},
	} {
		val := idFn(old)
		if len(val) == 0 {
			continue
		}
		origCount := 0
		for _, a := range originals {
			if bytes.Equal(val, idFn(a)) {
				origCount++
			}
		}
		if origCount != 1 {
			continue
		}
		match, count := -1, 0
		for i, a := range m.Attachments {
			if a.Pointer != nil && bytes.Equal(val, idFn(a)) {
				match, count = i, count+1
			}
		}
		if count == 1 && !claimed[match] && compatibleSavedAttachment(old, m.Attachments[match]) {
			claimed[match] = true
			return m.Attachments[match].Pointer
		}
	}
	return nil
}

func compatibleSavedAttachment(old, candidate messageAttachment) bool {
	if len(old.ClientUUID) > 0 && len(candidate.ClientUUID) > 0 && !bytes.Equal(old.ClientUUID, candidate.ClientUUID) {
		return false
	}
	if old.Pointer != nil && candidate.Pointer != nil {
		if ok, _ := samePointerIdentity(old.Pointer, candidate.Pointer); !ok {
			return false
		}
	}
	return true
}
