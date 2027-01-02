package messageimport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

// fileLine is one line of an import-messages file: an import API request
// and, optionally, local files to attach to its message.
type fileLine struct {
	Request

	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a local file to store with an imported message. Only the
// import-messages command accepts it; the HTTP API reads no local paths.
type Attachment struct {
	// Path names the file inside the attachments root: relative to it, or
	// absolute and within it.
	Path     string `json:"path"`
	Filename string `json:"filename,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	// ID names the file within its message, such as a provider file ID, so a
	// re-import updates the same attachment. It defaults to the content hash.
	ID string `json:"id,omitempty"`
}

// attachmentFiles is where a batch reads attachment files from and where it
// stores them. root confines every read to dir, symlinks included.
type attachmentFiles struct {
	storeDir string
	dir      string
	root     *os.Root
}

func openAttachmentFiles(opts FileOptions) (*attachmentFiles, error) {
	files := &attachmentFiles{storeDir: opts.AttachmentsDir}
	if opts.AttachmentsRoot == "" {
		return files, nil
	}
	dir, err := filepath.Abs(opts.AttachmentsRoot)
	if err != nil {
		return nil, fmt.Errorf("attachments root: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open attachments root: %w", err)
	}
	files.dir, files.root = dir, root
	return files, nil
}

func (f *attachmentFiles) Close() {
	if f != nil && f.root != nil {
		_ = f.root.Close()
	}
}

// attachmentRel returns path relative to the attachments root dir, or false
// when it lies outside it. dir is absolute.
func attachmentRel(dir, path string) (string, bool) {
	if dir == "" {
		return "", false
	}
	rel := path
	if filepath.IsAbs(path) {
		var err error
		if rel, err = filepath.Rel(dir, path); err != nil {
			return "", false
		}
	}
	return rel, filepath.IsLocal(rel)
}

// validateAttachments rejects an attachment with no file to read, one
// outside the attachments root dir, or one with text the archive cannot
// store, so its line is reported and skipped like any other invalid line.
func validateAttachments(files []Attachment, dir string) error {
	for index, file := range files {
		if strings.TrimSpace(file.Path) == "" {
			return apiimport.ValidationError("attachments[%d].path is required", index)
		}
		if _, ok := attachmentRel(dir, file.Path); !ok {
			return apiimport.ValidationError("attachments[%d].path must be inside the attachments root", index)
		}
		for field, value := range map[string]string{"filename": file.Filename, "mime_type": file.MIMEType} {
			if err := apiimport.ValidateText(fmt.Sprintf("attachments[%d].%s", index, field), value); err != nil {
				return err
			}
		}
		// The id becomes part of a unique key; bound it like a message's.
		if err := apiimport.ValidateBoundedOptional(fmt.Sprintf("attachments[%d].id", index), file.ID, maxExternalIDChars); err != nil {
			return err
		}
	}
	return nil
}

// ErrAttachmentUnreadable marks a local file that could not be opened. The
// archive is unchanged.
var ErrAttachmentUnreadable = errors.New("attachment file not stored")

// attachFile stores one file from the attachments root content-addressed,
// as the export importers do, and records it on an archived message. It
// reports whether it wrote a row: a file already recorded with the same
// content, name and type is left alone. The file is opened through the
// root, so a symlink cannot lead outside it.
func attachFile(ctx context.Context, st *store.Store, files *attachmentFiles, messageID int64, file Attachment) (bool, error) {
	if files == nil || files.storeDir == "" {
		return false, errors.New("attachments need an attachment store directory")
	}
	rel, ok := attachmentRel(files.dir, file.Path)
	if !ok || files.root == nil {
		return false, fmt.Errorf("%w: %s is outside the attachments root", ErrAttachmentUnreadable, file.Path)
	}
	// Check the type before opening: opening a FIFO with no writer blocks
	// and cannot be cancelled. Stat follows a symlink, within the root.
	if info, err := fileutil.StatInRoot(files.root, rel); err != nil {
		return false, fmt.Errorf("%w: %w", ErrAttachmentUnreadable, err)
	} else if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s is not a regular file", ErrAttachmentUnreadable, file.Path)
	}
	source, err := files.root.Open(rel)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrAttachmentUnreadable, err)
	}
	defer func() { _ = source.Close() }()
	if info, err := source.Stat(); err != nil || !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s is not a regular file", ErrAttachmentUnreadable, file.Path)
	}
	stored, err := storeSource(ctx, files.storeDir, source, file.Path)
	if err != nil {
		return false, err
	}
	storagePath, hash, size := stored.path, stored.hash, stored.size
	name := file.Filename
	if name == "" {
		name = filepath.Base(file.Path)
	}
	mimeType := attachmentMIMEType(file.MIMEType, name)
	id := file.ID
	if id == "" {
		id = hash
	}
	key := attachmentKeyPrefix + id
	existing, err := st.MessageProviderAttachments(ctx, messageID, attachmentKeyPrefix)
	if err != nil {
		return false, fmt.Errorf("lookup attachments: %w", err)
	}
	// Rewriting an identical row would only invalidate caches.
	if row, ok := existing[key]; ok && row.ContentHash == hash && row.Filename == name && row.MimeType == mimeType {
		return false, nil
	}
	if err := st.UpsertAttachmentRecordWithStats(ctx, messageID, store.AttachmentWrite{
		Filename: name, MIMEType: mimeType, StoragePath: storagePath, ContentHash: hash, Size: size,
		SourceAttachmentID: key, SourcePartKey: key, MediaType: attachmentMediaType(mimeType),
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
		State: attachmentpolicy.StateStored,
	}, true); err != nil {
		return false, fmt.Errorf("record attachment %s: %w", file.Path, err)
	}
	return true, nil
}

// storeSource stores an attachment file's bytes content-addressed. A file
// that opens but cannot be read is ErrAttachmentUnreadable, skipped like one
// that cannot be opened; a failure to store, or a stop request, is not.
func storeSource(ctx context.Context, storeDir string, source io.Reader, path string) (storedFile, error) {
	reader := &sourceReader{r: source}
	storagePath, hash, size, err := export.StoreAttachmentStream(ctx, storeDir, reader, 0)
	if err == nil {
		return storedFile{path: storagePath, hash: hash, size: size}, nil
	}
	if reader.err != nil && ctx.Err() == nil {
		return storedFile{}, fmt.Errorf("%w: read %s: %w", ErrAttachmentUnreadable, path, reader.err)
	}
	return storedFile{}, fmt.Errorf("store attachment %s: %w", path, err)
}

// storedFile is an attachment's copy in the archive's store.
type storedFile struct {
	path string
	hash string
	size int64
}

// sourceReader remembers a read error from the attachment file, so it can be
// told apart from a failure to write the archive's copy.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// attachmentKeyPrefix namespaces import attachments in
// attachments.source_attachment_id.
const attachmentKeyPrefix = SourceType + ":"

// attachmentMIMEType is the given type, else the type of the file name's
// extension, without parameters.
func attachmentMIMEType(given, name string) string {
	for _, candidate := range []string{given, mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))} {
		if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(candidate)); err == nil && strings.Contains(mediaType, "/") {
			return mediaType
		}
	}
	return "application/octet-stream"
}

// attachmentMediaType maps a MIME type to attachments.media_type as the
// Slack, Discord and iMazing importers do.
func attachmentMediaType(mimeType string) string {
	for _, kind := range []string{"image", "video", "audio"} {
		if strings.HasPrefix(mimeType, kind+"/") {
			return kind
		}
	}
	return "document"
}
