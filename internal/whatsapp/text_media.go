package whatsapp

import (
	"context"
	"errors"
	"io/fs"
	"mime"
	"os"
	"path"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

var textAttached = regexp.MustCompile(`^<\s*attached:\s*(.+?)\s*>$`)
var textOmitted = regexp.MustCompile(`\x{200e}[\p{L} ]{2,40} omitted(?: \x{200e}<This message was edited>)?$`)

func importTextMedia(ctx context.Context, st *store.Store, root *os.Root, messageID int64, body string, opts TextOptions, summary *TextSummary) error {
	var existing map[string]bool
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
		// Export paths are portable relative names; deny Windows drives/backslashes
		// as well as POSIX traversal, before opening anything under the supplied root.
		if !fs.ValidPath(ref) || strings.ContainsAny(ref, "\\:\x00") {
			summary.MediaSkipped++
			continue
		}
		if existing == nil {
			refs, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
			if err != nil {
				return err
			}
			existing = make(map[string]bool, len(refs))
			for _, a := range refs {
				if a.ContentHash != "" {
					existing[a.SourcePartKey] = true
				}
			}
		}
		key := "whatsapp_txt:" + textHash(ref)
		if existing[key] {
			summary.MediaStored++
			continue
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
				summary.MediaSkipped++
			}
			continue
		}
		if !info.Mode().IsRegular() {
			summary.MediaSkipped++
			continue
		}
		const limit = 100 << 20
		if info.Size() > limit {
			summary.MediaOversized++
			continue
		}
		f, err := root.Open(ref)
		if err != nil {
			summary.MediaSkipped++
			continue
		}
		info, err = f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			summary.MediaSkipped++
			continue
		}
		storage, hash, size, err := export.StoreAttachmentStream(ctx, opts.AttachmentsDir, f, limit)
		closeErr := f.Close()
		if errors.Is(err, export.ErrAttachmentTooLarge) {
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
		existing[key] = true
		summary.MediaStored++
	}
	return nil
}
