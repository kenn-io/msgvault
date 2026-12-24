// Package export handles file export operations such as creating zip archives
// of email attachments.
package export

import (
	"archive/zip"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"go.kenn.io/msgvault/internal/fileutil"

	"go.kenn.io/msgvault/internal/query"
)

// ErrInvalidContentHash is returned when a content hash fails validation.
var ErrInvalidContentHash = errors.New("invalid content hash")

// ValidateContentHash validates that a content hash is a valid SHA-256 hex string.
// This prevents path traversal attacks by ensuring the hash contains only
// hexadecimal characters and is exactly 64 characters long.
func ValidateContentHash(hash string) error {
	// SHA-256 produces 32 bytes = 64 hex characters
	if len(hash) != 64 {
		return fmt.Errorf("%w: must be exactly 64 hex characters, got %d", ErrInvalidContentHash, len(hash))
	}

	// Verify all characters are valid hexadecimal
	_, err := hex.DecodeString(hash)
	if err != nil {
		return fmt.Errorf("%w: contains non-hexadecimal characters", ErrInvalidContentHash)
	}

	return nil
}

// ExportStats contains structured results of an attachment export operation.
type ExportStats struct {
	Count int
	Size  int64
	// Skipped counts links and invalid content hashes, which no ZIP export
	// can hold; each also has an entry in Errors.
	Skipped     int
	Errors      []string
	Warnings    []string // the ZIP was written but could not be marked as downloaded
	ZipPath     string
	WriteError  bool // true if a write error occurred
	RemoveError bool // true if the incomplete ZIP could not be removed
}

// AttachmentOpener opens attachment content by content hash.
type AttachmentOpener func(contentHash string) (io.ReadCloser, error)

// Attachments exports the given attachments into a zip file.
// It reads attachment content from attachmentsDir using content-hash based paths.
func Attachments(zipFilename, attachmentsDir string, attachments []query.AttachmentInfo) ExportStats {
	return AttachmentsWithOpener(zipFilename, attachments, looseOpener(attachmentsDir))
}

// AttachmentsWithOpener exports the given attachments into a new zip file
// using the supplied opener for attachment bytes. It never replaces an
// existing file: a taken zipFilename gets a numbered suffix, and ZipPath
// reports the name used.
func AttachmentsWithOpener(zipFilename string, attachments []query.AttachmentInfo, open AttachmentOpener) ExportStats {
	zipFile, zipFilename, err := CreateExclusiveFile(zipFilename, 0o600)
	if err != nil {
		return ExportStats{Errors: []string{fmt.Sprintf("failed to create zip file: %v", err)}}
	}

	zipWriter := zip.NewWriter(zipFile)

	var stats ExportStats
	var writeError bool

	usedNames := make(map[string]int)
	for _, att := range attachments {
		if att.URL != "" {
			stats.Skipped++
			stats.Errors = append(stats.Errors, fmt.Sprintf("%s: URL-backed attachment is available at %s", att.Filename, att.URL))
			continue
		}
		if err := ValidateContentHash(att.ContentHash); err != nil {
			stats.Skipped++
			stats.Errors = append(stats.Errors, fmt.Sprintf("%s: %v", att.Filename, err))
			continue
		}

		n, err := addAttachmentToZip(zipWriter, open, att, usedNames)
		if err != nil {
			stats.Errors = append(stats.Errors, fmt.Sprintf("%s: %v", att.Filename, err))
			if writeError = isWriteError(err); writeError {
				break
			}
			continue
		}

		stats.Count++
		stats.Size += n
	}

	if err := zipWriter.Close(); err != nil {
		stats.Errors = append(stats.Errors, fmt.Sprintf("zip finalization error: %v", err))
		writeError = true
	}
	if err := zipFile.Close(); err != nil {
		stats.Errors = append(stats.Errors, fmt.Sprintf("file close error: %v", err))
		writeError = true
	}

	if stats.Count == 0 || writeError {
		if err := os.Remove(zipFilename); err != nil && !errors.Is(err, os.ErrNotExist) {
			stats.RemoveError = true
			stats.Errors = append(stats.Errors, fmt.Sprintf("remove incomplete zip %s: %v", zipFilename, err))
		}
		stats.WriteError = writeError
		return stats
	}

	if err := MarkUntrusted(zipFilename); err != nil {
		stats.Warnings = append(stats.Warnings, UnmarkedWarning(filepath.Base(zipFilename), err))
	}
	stats.ZipPath = zipFilename
	if absolutePath, err := filepath.Abs(zipFilename); err == nil {
		stats.ZipPath = absolutePath
	}
	return stats
}

// FormatExportResult formats ExportStats into a human-readable string for display.
func FormatExportResult(stats ExportStats) string {
	if stats.WriteError {
		msg := "Export failed due to write errors."
		if !stats.RemoveError {
			msg += " Zip file removed."
		}
		if len(stats.Errors) > 0 {
			msg += "\n\nErrors:\n" + strings.Join(stats.Errors, "\n")
		}
		return msg
	}

	if stats.Count == 0 {
		msg := "No attachments exported."
		if len(stats.Errors) > 0 {
			msg += "\n\nErrors:\n" + strings.Join(stats.Errors, "\n")
		}
		return msg
	}

	result := fmt.Sprintf("Exported %d attachment(s) (%s)\n\nSaved to:\n%s",
		stats.Count, FormatBytesLong(stats.Size), stats.ZipPath)
	if len(stats.Errors) > 0 {
		result += "\n\nErrors:\n" + strings.Join(stats.Errors, "\n")
	}
	if len(stats.Warnings) > 0 {
		result += "\n\nWarnings:\n" + strings.Join(stats.Warnings, "\n")
	}
	return result
}

type zipWriteError struct {
	err error
}

func (e *zipWriteError) Error() string { return e.err.Error() }
func (e *zipWriteError) Unwrap() error { return e.err }

func isWriteError(err error) bool {
	var zwe *zipWriteError
	return errors.As(err, &zwe)
}

func addAttachmentToZip(zw *zip.Writer, open AttachmentOpener, att query.AttachmentInfo, usedNames map[string]int) (int64, error) {
	srcFile, err := open(att.ContentHash)
	if err != nil {
		return 0, err
	}

	filename := resolveUniqueFilename(att.Filename, att.ContentHash, usedNames)

	w, err := zw.Create(filename)
	if err != nil {
		return 0, &zipWriteError{fmt.Errorf("zip write error: %w", errors.Join(err, srcFile.Close()))}
	}

	n, copyErr := io.Copy(w, srcFile)
	err = errors.Join(copyErr, srcFile.Close())
	if err != nil {
		return 0, &zipWriteError{fmt.Errorf("zip write error: %w", err)}
	}
	// Reject only short reads when a positive recorded size is known.
	if att.Size > 0 && n < att.Size {
		return 0, &zipWriteError{fmt.Errorf("zip write error: expected %d bytes, read %d", att.Size, n)}
	}

	return n, nil
}

// AttachmentFilename returns a name for writing an attachment into a directory,
// or its content hash when the original name cannot be used. It shortens a name
// that is too long for most file systems, keeping its extension. A leading dot
// becomes an underscore: the sender picks the name, and a hidden file such as
// .zshenv or .npmrc can change how other programs run. Different names can
// become the same, so the caller must resolve conflicts.
func AttachmentFilename(original, contentHash string) string {
	filename := shortenFilename(SanitizeFilename(filepath.Base(original)))
	if filename == "" || filename == "." || filename == ".." || !filepath.IsLocal(filename) {
		return contentHash
	}
	if rest, hidden := strings.CutPrefix(filename, "."); hidden {
		return "_" + rest
	}
	return filename
}

func resolveUniqueFilename(original, contentHash string, usedNames map[string]int) string {
	filename := AttachmentFilename(original, contentHash)

	// Key by case-folded name so entries that differ only in case do not
	// replace each other when extracted on a case-insensitive volume.
	// cases.Caser is not safe for concurrent use, so keep it local.
	fold := cases.Fold()
	baseKey := fold.String(filename)
	count := usedNames[baseKey]
	for {
		candidate := filename
		if count > 0 {
			ext := filepath.Ext(filename)
			base := filename[:len(filename)-len(ext)]
			candidate = fmt.Sprintf("%s_%d%s", base, count+1, ext)
		}
		key := fold.String(candidate)
		if _, exists := usedNames[key]; !exists {
			usedNames[key] = 1
			usedNames[baseKey] = count + 1
			return candidate
		}
		count++
	}
}

// SanitizeFilename replaces characters that are invalid in filenames, and
// control and text-direction characters, which can make a file manager show a
// different extension from the real one.
func SanitizeFilename(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) || unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return '_'
		}
		return r
	}, s)
}

// maxAttachmentNameBytes leaves room below the usual 255-byte limit for the
// numeric suffix that resolves a conflict.
const maxAttachmentNameBytes = 240

// shortenFilename shortens a name that is too long for most file systems, and
// keeps its extension.
func shortenFilename(name string) string {
	if len(name) <= maxAttachmentNameBytes {
		return name
	}
	ext := filepath.Ext(name)
	if len(ext) > 20 {
		ext = "" // a dot inside the text, not a file type
	}
	end := maxAttachmentNameBytes - len(ext)
	for !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end] + ext
}

// StoragePath returns the content-addressed file path for an attachment:
// attachmentsDir/<hash[:2]>/<hash>. Returns an error if the content hash
// is invalid (prevents panics from short/empty strings).
func StoragePath(attachmentsDir, contentHash string) (string, error) {
	if err := ValidateContentHash(contentHash); err != nil {
		return "", err
	}
	rel := filepath.Join(contentHash[:2], contentHash)
	// ValidateContentHash already restricts the hash to hex, but keep an
	// explicit traversal guard on the joined path (also the barrier CodeQL's
	// path-injection query recognizes).
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("attachment content hash %q escapes attachments dir", contentHash)
	}
	return filepath.Join(attachmentsDir, rel), nil
}

// ExportedFile represents a single file written to a directory.
type ExportedFile struct {
	Path string // absolute path of the written file
	Size int64
}

// DirExportResult contains the results of exporting attachments to a directory.
type DirExportResult struct {
	Files []ExportedFile
	// Skipped counts links and invalid content hashes, which no export can
	// write; each also has an entry in Errors.
	Skipped int
	Errors  []string
	// Warnings lists files that were written but could not be marked as
	// downloaded, for example on a filesystem without extended attributes.
	Warnings []string
}

// UnmarkedWarning describes a file that was saved but could not be marked as downloaded.
func UnmarkedWarning(name string, err error) string {
	return fmt.Sprintf("%s: could not mark the file as downloaded: %v", name, err)
}

// TotalSize returns the sum of all exported file sizes.
func (r DirExportResult) TotalSize() int64 {
	var total int64
	for _, f := range r.Files {
		total += f.Size
	}
	return total
}

// AttachmentsToDirWithOpener exports attachments as individual files into
// outputDir using the supplied opener for attachment bytes.
func AttachmentsToDirWithOpener(outputDir string, attachments []query.AttachmentInfo, open AttachmentOpener) DirExportResult {
	var result DirExportResult
	usedNames := make(map[string]int)

	for _, att := range attachments {
		if att.URL != "" {
			result.Skipped++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: URL-backed attachment is available at %s", att.Filename, att.URL))
			continue
		}
		if err := ValidateContentHash(att.ContentHash); err != nil {
			result.Skipped++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", att.Filename, err))
			continue
		}

		filename := resolveUniqueFilename(att.Filename, att.ContentHash, usedNames)
		exported, err := exportAttachmentToFile(outputDir, open, att.ContentHash, filename, att.Size)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", att.Filename, err))
			continue
		}
		if err := MarkUntrusted(exported.Path); err != nil {
			result.Warnings = append(result.Warnings, UnmarkedWarning(filepath.Base(exported.Path), err))
		}
		result.Files = append(result.Files, exported)
	}
	return result
}

// AttachmentsToDir exports attachments as individual files into outputDir,
// reading content from attachmentsDir's loose content-addressed files.
func AttachmentsToDir(outputDir, attachmentsDir string, attachments []query.AttachmentInfo) DirExportResult {
	return AttachmentsToDirWithOpener(outputDir, attachments, looseOpener(attachmentsDir))
}

// looseOpener opens loose <hash[:2]>/<hash> files under attachmentsDir.
func looseOpener(attachmentsDir string) AttachmentOpener {
	return func(contentHash string) (io.ReadCloser, error) {
		p, err := StoragePath(attachmentsDir, contentHash)
		if err != nil {
			return nil, err
		}
		return os.Open(p)
	}
}

// exportAttachmentToFile streams a single attachment from the opener to
// outputDir/filename. Uses O_EXCL to avoid overwriting; appends _1, _2, etc.
// on conflict.
func exportAttachmentToFile(outputDir string, open AttachmentOpener, contentHash, filename string, size int64) (ExportedFile, error) {
	if filename == "." || filename == ".." || !filepath.IsLocal(filename) {
		return ExportedFile{}, fmt.Errorf("invalid output filename %q", filename)
	}
	cleanOutputDir := filepath.Clean(outputDir)
	destPath := filepath.Join(cleanOutputDir, filename)
	rel, err := filepath.Rel(cleanOutputDir, destPath)
	if err != nil || !filepath.IsLocal(rel) {
		return ExportedFile{}, fmt.Errorf("output filename %q escapes output directory", filename)
	}

	src, err := open(contentHash)
	if err != nil {
		if os.IsNotExist(err) {
			return ExportedFile{}, fmt.Errorf("attachment file not found for hash %s", contentHash)
		}
		return ExportedFile{}, fmt.Errorf("open source: %w", err)
	}
	dst, finalPath, err := CreateExclusiveFile(destPath, 0600)
	if err != nil {
		return ExportedFile{}, fmt.Errorf("create output file: %w", errors.Join(err, src.Close()))
	}

	n, copyErr := io.Copy(dst, src)
	sourceCloseErr := src.Close()
	closeErr := dst.Close()
	var exportErr error
	// Reject only short reads when a positive recorded size is known.
	if err := errors.Join(copyErr, sourceCloseErr); err != nil {
		exportErr = fmt.Errorf("write: %w", err)
	} else if closeErr != nil {
		exportErr = fmt.Errorf("close: %w", closeErr)
	} else if size > 0 && n < size {
		exportErr = fmt.Errorf("expected %d bytes, read %d", size, n)
	}
	if exportErr != nil {
		if err := os.Remove(finalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			exportErr = errors.Join(exportErr, fmt.Errorf("remove incomplete file %s: %w", finalPath, err))
		}
		return ExportedFile{}, exportErr
	}

	return ExportedFile{Path: finalPath, Size: n}, nil
}

// CreateExclusiveFile atomically creates a file that doesn't already exist,
// trying path, path_1, path_2, etc. on conflict. Returns the open file and
// the path that was actually used. Uses O_CREATE|O_EXCL to avoid TOCTOU races.
func CreateExclusiveFile(p string, perm os.FileMode) (*os.File, string, error) {
	f, err := fileutil.SecureOpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err == nil {
		return f, p, nil
	}
	if !pathConflict(err) {
		return nil, "", err
	}
	ext := filepath.Ext(p)
	base := p[:len(p)-len(ext)]
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s_%d%s", base, i, ext)
		f, err = fileutil.SecureOpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return f, candidate, nil
		}
		if !pathConflict(err) {
			return nil, "", err
		}
	}
}

// pathConflict reports whether err indicates the path already exists as a
// file or directory.
func pathConflict(err error) bool {
	return os.IsExist(err) || errors.Is(err, syscall.EISDIR)
}

// FormatBytesLong formats bytes with full precision for export results.
func FormatBytesLong(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
