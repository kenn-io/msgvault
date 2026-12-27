package whatsapp

import (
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

	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

const textMediaLimit = 100 << 20

var textAttached = regexp.MustCompile(`^<\s*attached:\s*(.+?)\s*>$`)
var textOmitted = regexp.MustCompile(`\x{200e}[\p{L} ]{2,40} omitted(?: \x{200e}<This message was edited>)?$`)

// importTextMedia archives the files one message refers to. blobs is nil if the
// import has no attachment directory, and then no recorded file can be found.
func importTextMedia(ctx context.Context, st *store.Store, blobs *attachmentstore.Store, root *os.Root, messageID int64, body string, opts TextOptions, summary *TextSummary) error {
	var existing map[string]string // Content hashes by source part key.
	for line := range strings.SplitSeq(body, "\n") {
		marker := strings.TrimSpace(strings.TrimLeft(line, "\u200e\u200f"))
		if strings.EqualFold(marker, "<Media omitted>") || textOmitted.MatchString(strings.TrimSpace(line)) {
			summary.MediaOmitted++
			continue
		}
		// iPhone document lines put the file name and page count before the marker,
		// which U+200E sets apart from typed text.
		if i := strings.Index(marker, "\u200e<attached"); i >= 0 {
			marker = marker[i+len("\u200e"):]
		}
		marker = strings.TrimSuffix(marker, " \u200e<This message was edited>")
		ref := ""
		if match := textAttached.FindStringSubmatch(marker); match != nil {
			ref = strings.TrimSpace(match[1])
		} else if name, ok := strings.CutSuffix(marker, " (file attached)"); ok {
			ref = name
		}
		if ref == "" {
			if strings.HasPrefix(marker, "<") && (strings.Contains(marker, "attached") || strings.Contains(marker, "omitted")) {
				summary.MediaSkipped++
			}
			continue
		}
		report := func(err error) {
			summary.failures = append(summary.failures, store.ImportFailure{Name: ref, Err: err})
		}
		// Export paths are portable relative names; deny Windows drives/backslashes
		// as well as POSIX traversal, before opening anything under the supplied root.
		if !fs.ValidPath(ref) || strings.ContainsAny(ref, "\\:\x00") {
			report(errors.New("invalid export path"))
			summary.MediaSkipped++
			continue
		}
		if existing == nil {
			refs, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
			if err != nil {
				return err
			}
			existing = make(map[string]string, len(refs))
			for _, a := range refs {
				existing[a.SourcePartKey] = a.ContentHash
			}
		}
		key := "whatsapp_txt:" + textHash(ref)
		recorded := existing[key]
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
		if err == nil && !info.Mode().IsRegular() {
			err = fileutil.ErrNotRegularFile
		}
		if err != nil {
			_ = f.Close()
			report(err)
			summary.MediaSkipped++
			continue
		}
		if recorded != "" {
			restored, err := restoreTextMedia(ctx, st, opts.AttachmentsDir, f, recorded)
			if err := errors.Join(err, f.Close()); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				report(err)
				summary.MediaSkipped++
			} else if restored {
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
		if err := errors.Join(err, closeErr); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			report(err)
			summary.MediaSkipped++
			continue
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
	return true, st.DeletePackIndexEntryContext(ctx, hash)
}
