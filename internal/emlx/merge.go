package emlx

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
)

// MergeResult keeps archived parts when local Apple Mail cache entries vanish.
type MergeResult struct {
	Raw          []byte
	ChangedParts int
	Incomplete   bool
	SourceParts  map[string]string
}

// MergeAttachments overlays attachment parts using the original layout.
// It never charges preserved bytes against a lower new-material budget. A part
// in preserve that the occurrence has not acknowledged keeps its archived
// bytes; the occurrence only records the content it holds, so a later change
// to its cache can replace the part. A cached file holding only the start of
// the archived content never replaces it, and is not recorded.
func MergeAttachments(
	original, restored, archived []byte, parts []RestorationPart, maxBytes int64,
	acknowledged map[string]string, preserve map[string]bool,
) (MergeResult, error) {
	result := MergeResult{Raw: archived, SourceParts: maps.Clone(acknowledged)}
	if len(archived) == 0 {
		result.Raw = original
	}
	if len(parts) == 0 {
		return result, nil
	}
	orig, origKeys, err := attachmentLayout(original)
	if err != nil {
		return result, err
	}
	fresh, freshKeys, err := attachmentLayout(restored)
	if err != nil {
		return result, err
	}
	old, oldKeys, err := attachmentLayout(result.Raw)
	if err != nil {
		return result, err
	}
	if len(orig) != len(fresh) || len(orig) != len(old) {
		return result, errors.New("incompatible EMLX attachment layout")
	}
	indices := make(map[string]int)
	for i := range orig {
		if origKeys[i] != "" {
			indices[origKeys[i]] = i
		}
		if origKeys[i] != freshKeys[i] || origKeys[i] != oldKeys[i] || stablePartKey(orig[i]) != stablePartKey(fresh[i]) || stablePartKey(orig[i]) != stablePartKey(old[i]) {
			return result, fmt.Errorf("incompatible EMLX part %d", i)
		}
	}
	chosen := append([][]byte(nil), old...)
	observed := make(map[string]bool)
	// Apply shrinking replacements first so their released space can admit additions.
	var candidates []int
	for _, part := range parts {
		i, ok := indices[part.Key]
		if !ok {
			return result, errors.New("invalid EMLX part key")
		}
		switch part.State {
		case RestorationSupplied:
			// A previously acknowledged source part cannot replay older bytes
			// over another occurrence's newer contribution to the archive.
			if part.ContentHash != "" && len(archived) > 0 && acknowledged[part.Key] == part.ContentHash {
				continue
			}
			if preserve[part.Key] && acknowledged[part.Key] == "" {
				observed[part.Key] = true
				continue
			}
			if !bytes.Equal(fresh[i], old[i]) && !cutShort(orig[i], fresh[i], old[i]) {
				candidates = append(candidates, i)
			}
		case RestorationError:
			result.Incomplete = true
		case RestorationMissing, RestorationSourceExcluded:
		default:
			return result, errors.New("invalid EMLX restoration state")
		}
	}
	size := len(result.Raw)
	for _, i := range candidates {
		if len(fresh[i]) <= len(old[i]) {
			size += len(fresh[i]) - len(old[i])
			chosen[i] = fresh[i]
			result.ChangedParts++
		}
	}
	for _, i := range candidates {
		if len(fresh[i]) <= len(old[i]) {
			continue
		}
		next := size + len(fresh[i]) - len(old[i])
		if int64(next) > maxBytes {
			result.Incomplete = true
			continue
		}
		size = next
		chosen[i] = fresh[i]
		result.ChangedParts++
	}
	for _, part := range parts {
		if part.State != RestorationSupplied || part.ContentHash == "" {
			continue
		}
		i := indices[part.Key]
		// Only selected bytes can become new contribution evidence. Rejected
		// replacements retain their previous acknowledgment and remain retryable.
		if bytes.Equal(chosen[i], fresh[i]) || observed[part.Key] {
			if result.SourceParts == nil {
				result.SourceParts = make(map[string]string)
			}
			result.SourceParts[part.Key] = part.ContentHash
		}
	}
	result.Raw = bytes.Join(chosen, nil)
	return result, nil
}

// cutShort reports whether the cached part holds only the start of the
// archived content. An empty file is complete when the email records size 0.
func cutShort(original, cached, archived []byte) bool {
	got, err := partContent(cached)
	if err != nil {
		return false
	}
	want, err := partContent(archived)
	if err != nil || len(got) >= len(want) || !bytes.HasPrefix(want, got) {
		return false
	}
	if len(got) > 0 {
		return true
	}
	// original shares archived's headers, so it splits whenever archived does.
	header, _, _ := readPart(original)
	for _, line := range header {
		if value, ok := strings.CutPrefix(line, applePlaceholderHeader); ok {
			return strings.TrimSpace(value) != "0"
		}
	}
	return true
}

// partContent returns a part's base64-decoded body.
func partContent(part []byte) ([]byte, error) {
	_, body, err := readPart(part)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(base64.NewDecoder(base64.StdEncoding, strings.NewReader(body)))
}

// readPart splits a part that starts with its boundary line into its header
// lines and body at the first blank line.
func readPart(part []byte) ([]string, string, error) {
	lines := strings.Split(string(part), "\n")
	end := indexBlank(lines, 1)
	if end < 0 {
		return nil, "", errors.New("missing EMLX part headers")
	}
	return lines[1:end], strings.Join(lines[end+1:], "\n"), nil
}

// PopulatedParts reports which parts of archived MIME already hold
// content rather than an Apple Mail placeholder.
func PopulatedParts(archived []byte) map[string]bool {
	parts, partsKeys, err := attachmentLayout(archived)
	if err != nil {
		return nil
	}
	populated := make(map[string]bool)
	for i, key := range partsKeys {
		if key == "" {
			continue
		}
		lines := strings.Split(string(parts[i]), "\n")
		if end := indexBlank(lines, 1); end >= 0 && !hasPlaceholder(lines[1:end]) {
			populated[key] = true
		}
	}
	return populated
}

// attachmentLayout keeps MIME framing as unkeyed chunks. Only leaves get
// Apple Mail paths, so replacing a leaf never rewrites its siblings or parents.
func attachmentLayout(raw []byte) (chunks [][]byte, keys []string, err error) {
	root, err := splitParts(raw)
	if err != nil {
		return nil, nil, err
	}
	add := func(part []byte, key string) {
		chunks = append(chunks, part)
		keys = append(keys, key)
	}
	var walk func([][]byte, string)
	walk = func(parts [][]byte, prefix string) {
		add(parts[0], "")
		for i := 1; i < len(parts)-1; i++ {
			part := parts[i]
			key := prefix + strconv.Itoa(i)
			// Skip the enclosing delimiter when parsing a child's headers.
			start := bytes.IndexByte(part, '\n') + 1
			if start > 0 {
				if children, err := splitParts(part[start:]); err == nil {
					children[0] = part[:start+len(children[0])]
					walk(children, key+".")
					continue
				}
			}
			add(part, key)
		}
		// An unclosed multipart has an empty trailer. Omit it so a leaf
		// is last exactly when its encoded body ends at message EOF.
		if trailer := parts[len(parts)-1]; len(trailer) != 0 {
			add(trailer, "")
		}
	}
	walk(root, "")
	return chunks, keys, nil
}

func isAttachedMessage(header []string) bool {
	fields := unfold(header)
	mediaType, _, _ := strings.Cut(headerValue(fields, "Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "message/rfc822") &&
		!strings.EqualFold(headerValue(fields, "Content-Transfer-Encoding"), "base64")
}

func headerValue(fields, field string) string {
	for line := range strings.SplitSeq(fields, "\n") {
		name, value, _ := strings.Cut(line, ":")
		if strings.EqualFold(name, field) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// splitParts keeps every original byte, including mixed line endings and the
// preamble/epilogue. Delimiters may carry MIME trailing whitespace;
// EOF after the final part is retained without inventing a closing delimiter.
func splitParts(raw []byte) ([][]byte, error) {
	lines := strings.Split(string(raw), "\n")
	allLines := lines
	hdr := indexBlank(lines, 0)
	if hdr < 0 {
		return nil, errors.New("missing EMLX MIME headers")
	}
	// Keep the attached email's envelope in the preamble. Its multipart
	// children use the enclosing message part's path.
	childStart := 0
	if !hasPlaceholder(lines[:hdr]) && isAttachedMessage(lines[:hdr]) {
		for _, line := range lines[:hdr+1] {
			childStart += len(line) + 1
		}
		lines = lines[hdr+1:]
		hdr = indexBlank(lines, 0)
		if hdr < 0 {
			return nil, errors.New("missing attached message headers")
		}
	}
	boundary := findBoundary(lines[:hdr])
	if boundary == "" && childStart > 0 {
		// The blank line before the attached email serves as its delimiter.
		start := bytes.LastIndexByte(raw[:childStart-1], '\n') + 1
		return [][]byte{raw[:start], raw[start:], nil}, nil
	}
	if boundary == "" {
		return nil, errors.New("missing EMLX multipart boundary")
	}
	open, closeB := "--"+boundary, "--"+boundary+"--"
	var starts []int
	offset := 0
	closed := false
	for _, line := range allLines {
		trimmed := delimiterLine(line)
		closing := trimmed == closeB
		if !closed && (trimmed == open || closing) {
			starts = append(starts, offset)
			if closing {
				closed = true
			}
		}
		offset += len(line) + 1
	}
	if len(starts) == 0 || (closed && len(starts) < 2) {
		return nil, errors.New("incomplete EMLX multipart layout")
	}
	out := [][]byte{raw[:starts[0]]}
	for i, start := range starts {
		end := len(raw)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		out = append(out, raw[start:end])
	}
	if !closed {
		// Keep the final real part at its original index. An empty trailer lets
		// the merge use the same part bounds without manufacturing source bytes.
		out = append(out, nil)
	}
	return out, nil
}

// stablePartKey identifies a part by its headers, ignoring the ones that
// restoration rewrites.
func stablePartKey(part []byte) string {
	lines := strings.Split(string(part), "\n")
	end := indexBlank(lines, 1)
	if end < 0 {
		return string(part)
	}
	return strings.Join(withoutEncodingHeaders(lines[:end]), "\n")
}
