package emlx

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jhillyerd/enmime/v2/mediatype"

	"go.kenn.io/msgvault/internal/fileutil"
)

// applePlaceholderHeader marks an attachment part whose body Apple Mail did
// not write into the .partial.emlx. The attachment bytes live next to the
// Messages/ directory instead, under Attachments/<msg>/<part-index>/<name>.
const applePlaceholderHeader = "X-Apple-Content-Length:"

var filenameRe = regexp.MustCompile(`(?i)filename="?([^";]+)"?`)

// attachmentsDir returns Apple Mail's Attachments/<num> directory for the
// message at path, without checking whether the directory exists. It returns
// "" when path is not a Messages/<num>.partial.emlx file.
func attachmentsDir(path string) string {
	base := filepath.Base(path)
	if !IsPartial(base) {
		return ""
	}
	num := strings.TrimSuffix(base, ".partial.emlx")
	if _, err := strconv.Atoi(num); err != nil {
		return ""
	}
	msgDir := filepath.Dir(path)
	if filepath.Base(msgDir) != "Messages" {
		return ""
	}
	return filepath.Join(filepath.Dir(msgDir), "Attachments", num)
}

// RestoreAttachments fills attachment parts carrying an
// X-Apple-Content-Length placeholder with cached bodies beside messagePath.
// Parts whose file cannot be found are left as they are, and so are parts
// whose base64-encoded size would push the message past maxBytes. All other
// bytes, including each line's ending, are preserved.
func RestoreAttachments(raw []byte, messagePath string, maxBytes int64) ([]byte, int, error) {
	restored, n, _, err := restoreAttachments(raw, messagePath, maxBytes)
	return restored, n, err
}

// RestorationState says what happened to one cached attachment placeholder.
type RestorationState string

const (
	// RestorationSupplied: the cached file filled the placeholder.
	RestorationSupplied RestorationState = "supplied"
	// RestorationMissing: Apple Mail has no cached file for the part.
	RestorationMissing RestorationState = "missing"
	// RestorationError: the cached file exists but could not be read.
	RestorationError RestorationState = "error"
	// RestorationSourceExcluded: the part would exceed the byte limit.
	RestorationSourceExcluded RestorationState = "source-excluded"
)

// RestorationPart records why each supported placeholder was or was not filled.
type RestorationPart struct {
	Key         string
	State       RestorationState
	ContentHash string
	Err         error
}

func restoreAttachments(raw []byte, messagePath string, maxBytes int64) ([]byte, int, []RestorationPart, error) {
	return restoreSelectedAttachments(raw, messagePath, maxBytes, "")
}

// A nonempty selected key bounds restoration to one original part.
func restoreSelectedAttachments(raw []byte, messagePath string, maxBytes int64, selected string) ([]byte, int, []RestorationPart, error) {
	if !bytes.Contains(raw, []byte(applePlaceholderHeader)) {
		return raw, 0, nil, nil
	}
	attDir := attachmentsDir(messagePath)
	if attDir == "" {
		return raw, 0, nil, nil
	}
	remaining := maxBytes - int64(len(raw))

	chunks, keys, err := attachmentLayout(raw)
	if err != nil {
		return raw, 0, nil, nil //nolint:nilerr // Single-part messages have no numbered cache entries to restore.
	}
	restored := 0
	var restoreErr error
	var parts []RestorationPart
	for i, key := range keys {
		if key == "" || (selected != "" && selected != key) {
			continue
		}
		lines := strings.Split(string(chunks[i]), "\n")
		end := indexBlank(lines)
		if end < 0 || !hasPlaceholder(lines[1:end]) {
			continue
		}
		header := lines[1:end]
		prefix, cr := attachmentPrefix(lines[0], header)
		file, size, err := resolveAttachment(attDir, key, findFilename(header))
		budget := remaining + int64(len(chunks[i])-len(prefix))
		if i == len(chunks)-1 {
			budget++
		}
		cost := attachmentBodySize(size, cr)
		var content []byte
		if err == nil && file != "" && cost <= budget {
			content, err = readAttachment(attDir, file, budget)
			cost = attachmentBodySize(int64(len(content)), cr)
		}
		missing := file == "" || (len(content) == 0 && (size == 0 || cost <= budget) && headerValue(unfold(header), "X-Apple-Content-Length") != "0")
		if err != nil || missing || cost > budget {
			state := RestorationSourceExcluded
			if missing {
				state = RestorationMissing
			}
			if err != nil {
				state = RestorationError
			}
			parts = append(parts, RestorationPart{Key: key, State: state, Err: err})
			restoreErr = errors.Join(restoreErr, err)
			continue
		}
		remaining = budget - cost
		body := strings.Join(base64Lines(content), cr+"\n") + cr
		if i != len(chunks)-1 {
			body += "\n"
		}
		chunks[i] = []byte(prefix + body)
		sum := sha256.Sum256(content)
		parts = append(parts, RestorationPart{
			Key: key, State: RestorationSupplied, ContentHash: hex.EncodeToString(sum[:]),
		})
		restored++
	}
	return bytes.Join(chunks, nil), restored, parts, restoreErr
}

// Use the delimiter's line ending for the new encoding header and body.
func attachmentPrefix(delimiter string, header []string) (string, string) {
	cr := ""
	if strings.HasSuffix(delimiter, "\r") {
		cr = "\r"
	}
	return delimiter + "\n" + strings.Join(attachmentHeaders(header, cr), "\n") + "\n" + cr + "\n", cr
}

func attachmentBodySize(size int64, cr string) int64 {
	if size == 0 {
		return int64(len(cr) + 1)
	}
	return encodedSize(size, len(cr)+1)
}

// attachmentHeaders replaces placeholder and encoding headers together with
// their folded continuations, preserving every other original header byte.
func attachmentHeaders(header []string, cr string) []string {
	return append(withoutEncodingHeaders(header), "Content-Transfer-Encoding: base64"+cr)
}

// withoutEncodingHeaders drops X-Apple-Content-Length and
// Content-Transfer-Encoding, including folded continuation lines.
func withoutEncodingHeaders(header []string) []string {
	var out []string
	drop := false
	for _, h := range header {
		if !strings.HasPrefix(h, " ") && !strings.HasPrefix(h, "\t") {
			name, _, _ := strings.Cut(h, ":")
			drop = strings.EqualFold(name, "X-Apple-Content-Length") ||
				strings.EqualFold(name, "Content-Transfer-Encoding")
		}
		if !drop {
			out = append(out, h)
		}
	}
	return out
}

// readAttachment reads at most maxBytes+1 bytes. The extra byte ensures that
// truncating an oversized file cannot make its encoded content fit the budget.
func readAttachment(attDir, path string, maxBytes int64) ([]byte, error) {
	mailbox := mailboxOf(attDir)
	rel, err := filepath.Rel(mailbox, path)
	if err != nil {
		return nil, err
	}
	f, _, err := fileutil.OpenRegularInDir(mailbox, rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes+1))
}

// delimiterLine returns line as compared against a MIME delimiter: without its
// CR or the transport padding (RFC 2046) a relay may have appended.
func delimiterLine(line string) string {
	return strings.TrimRight(strings.TrimSuffix(line, "\r"), " \t")
}

// indexBlank returns the index of the first empty line after lines[0].
// A line holding only the CR of a CRLF ending counts as empty.
func indexBlank(lines []string) int {
	for i := 1; i < len(lines); i++ {
		if lines[i] == "" || lines[i] == "\r" {
			return i
		}
	}
	return -1
}

// CountPlaceholders counts at most one placeholder per MIME part.
func CountPlaceholders(raw []byte) int64 {
	if !bytes.Contains(raw, []byte(applePlaceholderHeader)) {
		return 0
	}
	parts, keys, err := attachmentLayout(raw)
	if err != nil {
		for line := range strings.SplitSeq(string(raw), "\n") {
			if line == "" || line == "\r" {
				break
			}
			if strings.HasPrefix(line, applePlaceholderHeader) {
				return 1
			}
		}
		return 0
	}
	var count int64
	for i, key := range keys {
		if key != "" {
			header, _, _ := readPart(parts[i])
			if hasPlaceholder(header) {
				count++
			}
		}
	}
	return count
}

func hasPlaceholder(header []string) bool {
	for _, h := range header {
		if strings.HasPrefix(h, applePlaceholderHeader) {
			return true
		}
	}
	return false
}

// unfold joins folded header lines so regexps can match across continuations.
func unfold(header []string) string {
	var b strings.Builder
	for _, h := range header {
		if strings.HasPrefix(h, " ") || strings.HasPrefix(h, "\t") {
			b.WriteString(strings.TrimLeft(h, " \t"))
			continue
		}
		b.WriteString("\n")
		b.WriteString(h)
	}
	return b.String()
}

func findBoundary(header []string) string {
	return mediaParams(headerValue(unfold(header), "Content-Type"))["boundary"]
}

// mediaParams returns the parameters of a Content-Type value. A malformed
// media type such as "multipart mixed" must not hide a valid boundary.
func mediaParams(value string) map[string]string {
	_, params, _, err := mediatype.Parse(value)
	if err != nil {
		_, list, _ := strings.Cut(value, ";")
		_, params, _, err = mediatype.Parse("multipart/mixed;" + list)
	}
	if err != nil {
		return nil
	}
	return params
}

// findFilename returns the attachment's filename from the part header, or ""
// when there is none or when the value is not a plain file name. The header
// is sender-controlled, so anything with a path separator or a parent
// reference is rejected here rather than being joined onto a path later.
func findFilename(header []string) string {
	m := filenameRe.FindStringSubmatch(unfold(header))
	if m == nil {
		return ""
	}
	name := strings.TrimSpace(m[1])
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) || name != filepath.Base(name) {
		return ""
	}
	return name
}

// resolveAttachment returns the path and size of attDir/<partID>/<name>
// without reading it. When the exact name cannot be resolved but the part directory
// holds exactly one file besides Finder metadata, that file is used, since
// Apple Mail stores one file per part and may have decoded the name differently
// than the raw header spells it. name must already have passed findFilename's validation.
func resolveAttachment(attDir, partID, name string) (string, int64, error) {
	base := mailboxOf(attDir)
	mailbox, err := os.OpenRoot(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, nil
		}
		return "", 0, err
	}
	defer func() { _ = mailbox.Close() }()
	dir := filepath.Join(attDir, partID)
	rel := filepath.Join("Attachments", filepath.Base(attDir), partID)
	// Root refuses absolute links, also those that stay in the mailbox.
	resolved := func(name string) string {
		if target, ok := fileutil.ResolveInDir(base, name); ok {
			return target
		}
		return name
	}
	var nameErr error
	if name != "" {
		if fi, err := fileutil.StatInRoot(mailbox, resolved(filepath.Join(rel, name))); err == nil && fi.Mode().IsRegular() {
			return filepath.Join(dir, name), fi.Size(), nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, fileutil.ErrNotRegularFile) {
			// Encoded header names can be invalid on the local filesystem.
			// Try the cached filename before reporting this lookup failure.
			nameErr = err
		}
	}
	entries, err := fs.ReadDir(mailbox.FS(), filepath.ToSlash(resolved(rel)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, nil
		}
		return "", 0, fmt.Errorf("list cached attachments: %w", err)
	}
	var files []os.DirEntry
	for _, e := range entries {
		if !e.IsDir() && !isFinderMetadata(e.Name()) {
			files = append(files, e)
		}
	}
	if len(files) != 1 {
		return "", 0, nameErr
	}
	fi, err := fileutil.StatInRoot(mailbox, resolved(filepath.Join(rel, files[0].Name())))
	if errors.Is(err, fileutil.ErrNotRegularFile) {
		return "", 0, nil
	}
	if err != nil || !fi.Mode().IsRegular() {
		return "", 0, err
	}
	return filepath.Join(dir, files[0].Name()), fi.Size(), nil
}

// mailboxOf returns the folder that holds Messages and Attachments. Links in
// Attachments are followed only within it.
func mailboxOf(attDir string) string { return filepath.Dir(filepath.Dir(attDir)) }

// isFinderMetadata reports whether name is a file macOS writes beside documents:
// a .DS_Store or an AppleDouble "._" companion.
func isFinderMetadata(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._")
}

// encodedSize is the number of bytes size raw bytes occupy once base64-encoded
// in 76-character lines, each terminated by a newline of nlLen bytes.
func encodedSize(size int64, nlLen int) int64 {
	enc := int64(base64.StdEncoding.EncodedLen(int(size)))
	lines := enc / 76
	if enc%76 != 0 {
		lines++
	}
	return enc + lines*int64(nlLen)
}

// base64Lines encodes b as RFC 2045 base64 with 76-character lines.
func base64Lines(b []byte) []string {
	enc := base64.StdEncoding.EncodeToString(b)
	var lines []string
	for len(enc) > 76 {
		lines = append(lines, enc[:76])
		enc = enc[76:]
	}
	return append(lines, enc)
}
