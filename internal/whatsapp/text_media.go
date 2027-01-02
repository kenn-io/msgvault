package whatsapp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
)

const (
	textMediaLimit               = 100 << 20
	maxLocalizedMarkerLabelRunes = 64
)

var (
	textAttached          = regexp.MustCompile(`^<\s*attached:\s*(.+?)\s*>$`)
	textLocalizedAttached = regexp.MustCompile(`^<\s*([^<>:：/\\]+?)\s*[:：]\s*(.+?)\s*>$`)
	textOmitted           = regexp.MustCompile(`\x{200e}[\p{L} ]{2,40} omitted(?: \x{200e}<This message was edited>)?$`)
)

// importTextMedia archives the files one message refers to. blobs is nil if the
// import has no attachment directory, and then no recorded file can be found.
func importTextMedia(ctx context.Context, st *store.Store, blobs *attachmentstore.Store, root *os.Root, messageID int64, body string, opts TextOptions, summary *TextSummary) error {
	var existing map[string]string // Content hashes by source part key.
	loadExisting := func() (map[string]string, error) {
		if existing != nil {
			return existing, nil
		}
		refs, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
		if err != nil {
			return nil, err
		}
		existing = make(map[string]string, len(refs))
		for _, a := range refs {
			existing[a.SourcePartKey] = a.ContentHash
		}
		return existing, nil
	}

	for line := range strings.SplitSeq(body, "\n") {
		trimmedLine := strings.TrimSpace(line)
		marker := strings.TrimSpace(strings.Trim(trimmedLine, "\u200e\u200f"))
		if strings.EqualFold(marker, "<Media omitted>") || textOmitted.MatchString(trimmedLine) {
			summary.MediaOmitted++
			continue
		}
		marker = stripTextEditedSuffix(marker)
		marker = trimIPhoneMarkerPrefix(marker)

		ref, explicit := matchEnglishTextMediaMarker(marker)
		if !explicit {
			candidate := extractLocalizedTextMediaCandidate(marker)
			if candidate != "" && candidate != "." && validTextExportPath(candidate) {
				if st != nil {
					recordedMap, err := loadExisting()
					if err != nil {
						return err
					}
					if recordedMap["whatsapp_txt:"+textHash(candidate)] != "" {
						ref = candidate
					}
				}
				if ref == "" && root != nil {
					if _, err := root.Lstat(candidate); err == nil {
						ref = candidate
					}
				}
			}
		}
		if ref == "" {
			if strings.HasPrefix(marker, "<") && (strings.Contains(marker, "attached") || strings.Contains(marker, "omitted")) {
				summary.MediaSkipped++
			}
			continue
		}
		report := func(err error) {
			summary.failures = append(summary.failures, store.ImportError{Name: ref, Err: err})
		}
		// Export paths are portable relative names; deny Windows drives/backslashes
		// as well as POSIX traversal, before opening anything under the supplied root.
		if !validTextExportPath(ref) {
			report(errors.New("invalid export path"))
			summary.MediaSkipped++
			continue
		}
		recordedMap, err := loadExisting()
		if err != nil {
			return err
		}
		key := "whatsapp_txt:" + textHash(ref)
		recorded := recordedMap[key]
		if recorded != "" && blobs != nil {
			readable, err := textMediaReadable(ctx, blobs, recorded)
			if err != nil {
				return err
			}
			if readable {
				summary.MediaStored++
				continue
			}
		}
		if root == nil {
			summary.MediaMissing++
			continue
		}
		info, err := root.Stat(ref)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				summary.MediaMissing++
			} else {
				report(err)
				summary.MediaSkipped++
			}
			continue
		}
		if !info.Mode().IsRegular() {
			report(fileutil.ErrNotRegularFile)
			summary.MediaSkipped++
			continue
		}
		if info.Size() > textMediaLimit {
			report(errors.New("exceeds 100 MiB"))
			summary.MediaOversized++
			continue
		}
		f, err := root.Open(ref)
		if err != nil {
			report(err)
			summary.MediaSkipped++
			continue
		}
		info, err = f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			report(cmp.Or(err, fileutil.ErrNotRegularFile))
			summary.MediaSkipped++
			continue
		}
		if recorded != "" {
			restored, err := restoreTextMedia(ctx, st, opts.AttachmentsDir, f, recorded)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
			if restored {
				summary.MediaStored++
			} else {
				report(errors.New("differs from the archived file, which is missing"))
				summary.MediaMissing++
			}
			continue
		}
		storage, hash, size, err := export.StoreAttachmentStream(ctx, opts.AttachmentsDir, f, textMediaLimit)
		closeErr := f.Close()
		if errors.Is(err, export.ErrAttachmentTooLarge) {
			report(errors.New("exceeds 100 MiB"))
			summary.MediaOversized++
			continue
		}
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		mimeType := mime.TypeByExtension(path.Ext(ref))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		if err := st.UpsertAttachmentRecordWithStats(ctx, messageID, store.AttachmentWrite{
			Filename: path.Base(ref), MIMEType: mimeType, StoragePath: storage, ContentHash: hash, Size: size,
			Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: key,
		}, true); err != nil {
			return err
		}
		existing[key] = hash
		summary.MediaStored++
	}
	return nil
}

// textMediaReadable reports whether the archive holds a loose or packed file for hash.
func textMediaReadable(ctx context.Context, blobs *attachmentstore.Store, hash string) (bool, error) {
	reader, _, err := blobs.OpenStream(ctx, hash)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Close reports the unread content as unverified. Only its presence matters here.
	_ = reader.Close()
	return true, nil
}

// restoreTextMedia stores f again if it still holds the bytes recorded under hash.
func restoreTextMedia(ctx context.Context, st *store.Store, dir string, f *os.File, hash string) (bool, error) {
	digest := sha256.New()
	if _, err := io.Copy(digest, &export.ContextReader{Context: ctx, Reader: f}); err != nil {
		return false, err
	}
	if hex.EncodeToString(digest.Sum(nil)) != hash {
		return false, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	_, stored, _, err := export.StoreAttachmentStream(ctx, dir, f, textMediaLimit)
	if err != nil || stored != hash {
		return false, err
	}
	// An index entry for a lost pack would hide the restored loose file.
	return true, packcatalog.New(st).DeletePackIndexEntryContext(ctx, hash)
}

func validTextExportPath(ref string) bool {
	return fs.ValidPath(ref) && !strings.ContainsAny(ref, "\\:\x00")
}

// stripTextEditedSuffix removes a trailing WhatsApp edited-message marker when
// it follows an attachment marker.
func stripTextEditedSuffix(marker string) string {
	if stripped, ok := strings.CutSuffix(marker, " \u200e<This message was edited>"); ok {
		return strings.TrimRight(stripped, " \t\u200e\u200f")
	}
	if !strings.HasSuffix(marker, ">") {
		return marker
	}
	idx := strings.LastIndex(marker, " \u200e<")
	if rIdx := strings.LastIndex(marker, " \u200f<"); rIdx > idx {
		idx = rIdx
	}
	if idx < 0 {
		return marker
	}
	// Require a closing marker delimiter immediately before the note so
	// malformed lines like "Plan.pdf \u200e<attached 00000013-Plan.pdf>" stay intact.
	before := strings.TrimRight(marker[:idx], " \t\u200e\u200f")
	if !strings.HasSuffix(before, ">") && !strings.HasSuffix(before, ")") && !strings.HasSuffix(before, "）") {
		return marker
	}
	note := marker[idx+len(" \u200e<") : len(marker)-1]
	if note == "" || strings.ContainsAny(note, "<>:：") || utf8.RuneCountInString(note) > maxLocalizedMarkerLabelRunes {
		return marker
	}
	return before
}

// trimIPhoneMarkerPrefix strips the filename and page count that iPhone
// document exports place before an invisible U+200E/U+200F-prefixed marker.
func trimIPhoneMarkerPrefix(marker string) string {
	idx := strings.LastIndex(marker, "\u200e<")
	if rIdx := strings.LastIndex(marker, "\u200f<"); rIdx > idx {
		idx = rIdx
	}
	if idx >= 0 {
		return marker[idx+len("\u200e"):]
	}
	return marker
}

func matchEnglishTextMediaMarker(marker string) (string, bool) {
	if match := textAttached.FindStringSubmatch(marker); match != nil {
		return strings.TrimSpace(strings.Trim(match[1], "\u200e\u200f")), true
	}
	if name, ok := strings.CutSuffix(marker, " (file attached)"); ok {
		return strings.Trim(name, "\u200e\u200f"), true
	}
	return "", false
}

// extractLocalizedTextMediaCandidate parses non-English WhatsApp attachment
// shapes (<label: NAME>, NAME (label), NAME（label）) without hardcoding locale
// strings. Callers verify the candidate against the media directory or archive.
func extractLocalizedTextMediaCandidate(marker string) string {
	if match := textLocalizedAttached.FindStringSubmatch(marker); match != nil {
		label := strings.TrimSpace(strings.Trim(match[1], "\u200e\u200f"))
		if label != "" && utf8.RuneCountInString(label) <= maxLocalizedMarkerLabelRunes {
			return strings.TrimSpace(strings.Trim(match[2], "\u200e\u200f"))
		}
	}
	if name, ok := cutLocalizedParenSuffix(marker, "(", ")", true); ok {
		return name
	}
	if name, ok := cutLocalizedParenSuffix(marker, "（", "）", false); ok {
		return name
	}
	return ""
}

func cutLocalizedParenSuffix(marker, openDelim, closeDelim string, requireSpace bool) (string, bool) {
	trimmed, ok := strings.CutSuffix(marker, closeDelim)
	if !ok {
		return "", false
	}
	idx := strings.LastIndex(trimmed, openDelim)
	if idx <= 0 {
		return "", false
	}
	before := strings.TrimRight(trimmed[:idx], "\u200e\u200f")
	if requireSpace && !strings.HasSuffix(before, " ") && !strings.HasSuffix(before, "\t") {
		return "", false
	}
	label := strings.TrimSpace(strings.Trim(trimmed[idx+len(openDelim):], "\u200e\u200f"))
	if label == "" || strings.ContainsAny(label, "/\\<>()（）") || utf8.RuneCountInString(label) > maxLocalizedMarkerLabelRunes {
		return "", false
	}
	name := strings.TrimSpace(strings.Trim(before, "\u200e\u200f"))
	if name == "" {
		return "", false
	}
	return name, true
}
