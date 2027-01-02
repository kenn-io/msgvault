package hex

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/hex/evidence"
)

const maxEvidenceBytes = 16 << 20

type Reader struct{ root *os.Root }

// MissingMeetingsDirError identifies a configured folder that the recorder
// can name in watch diagnostics without exposing unrelated scan errors.
type MissingMeetingsDirError struct{ path string }

func (e *MissingMeetingsDirError) Error() string {
	return "Hex meetings_dir does not exist: " + e.path
}

func (e *MissingMeetingsDirError) Unwrap() error { return os.ErrNotExist }

// Open tolerates a missing default folder until Hex creates it on first use.
func Open(ctx context.Context, path string, required bool) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if errors.Is(err, os.ErrNotExist) {
		if required {
			return nil, &MissingMeetingsDirError{path: path}
		}
		return &Reader{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open Hex meetings: %w", err)
	}
	return &Reader{root: root}, nil
}
func (r *Reader) Close() error {
	if r.root == nil {
		return nil
	}
	return r.root.Close()
}

type Scan struct {
	Meetings []Meeting
	Deferred int64
	Warnings int64
	// Issues names each meeting a warning touched, at most once per problem.
	Issues []Issue
}

// ListMeetings ignores bad folders and reports their count. Held and unreadable
// locks defer the whole folder. No lock file or recovery output is created.
func (r *Reader) ListMeetings(ctx context.Context) (Scan, error) {
	var out Scan
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if r.root == nil {
		return out, nil
	}
	dir, err := r.root.Open(".")
	if err != nil {
		return out, err
	}
	defer func() { _ = dir.Close() }()
	folders, err := dir.ReadDir(-1)
	if err != nil {
		return out, err
	}
	// Deterministic order matters for --limit and repeatable scans.
	slices.SortFunc(folders, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, folder := range folders {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !folder.IsDir() || folder.Type()&os.ModeSymlink != 0 || strings.HasPrefix(folder.Name(), ".") {
			continue
		}
		id := folder.Name()
		lockPath := filepath.Join(r.root.Name(), id, "active.lock")
		if info, err := r.root.Lstat(filepath.Join(id, "active.lock")); err == nil {
			if !info.Mode().IsRegular() {
				out.Deferred++
				continue
			}
			lock := flock.New(lockPath, flock.SetFlag(os.O_RDONLY))
			ok, lockErr := lock.TryRLock()
			if lockErr != nil || !ok {
				_ = lock.Close()
				out.Deferred++
				continue
			}
			_ = lock.Unlock()
			_ = lock.Close()
		} else if !errors.Is(err, os.ErrNotExist) {
			out.Deferred++
			continue
		}
		data, err := r.read(filepath.Join(id, "manifest.json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, pendingErr := r.root.Lstat(filepath.Join(id, "import.pending")); pendingErr == nil {
					out.Deferred++
					continue
				}
			}
			out.Warnings++
			out.Issues = append(out.Issues, Issue{id, ProblemMetadataUnreadable})
			continue
		}
		var manifest Manifest
		if json.Unmarshal(data, &manifest) != nil || manifest.ID != id {
			out.Warnings++
			out.Issues = append(out.Issues, Issue{id, ProblemMetadataUnreadable})
			continue
		}
		inferred := manifest.TitleSource == ""
		manifest.ResolveTitleSource(time.Local)
		m := Meeting{Manifest: manifest, TranscriptState: "missing", TitleSourceInferred: inferred}
		var notesErr error
		m.NotesFile, notesErr = readNotesFile(data)
		if notesErr != nil {
			out.Warnings++
			out.Issues = append(out.Issues, Issue{id, ProblemNotesFileUnreadable})
		}
		data, err = r.read(filepath.Join(id, "transcript.ndjson"))
		if errors.Is(err, os.ErrNotExist) {
			data, err = r.read(filepath.Join(id, "transcript.rolling.ndjson"))
			m.TranscriptState = "rolling"
		} else {
			m.TranscriptState = "final"
		}
		if errors.Is(err, os.ErrNotExist) {
			m.TranscriptState = "missing"
		} else if err != nil {
			out.Warnings++
			out.Issues = append(out.Issues, Issue{id, ProblemTranscriptUnreadable})
			continue
		} else {
			var warnings int64
			m.Entries, m.TranscriptPartial, warnings = decodeTranscript(data, m.TranscriptState == "rolling")
			out.Warnings += warnings
			if warnings > 0 {
				out.Issues = append(out.Issues, Issue{id, ProblemTranscriptPartial})
			}
			if m.TranscriptState == "rolling" && len(m.Entries) == 0 {
				m.TranscriptState = "missing"
			}
		}

		finalPublished := m.TranscriptState == "final"
		switch {
		// Only an intact final transcript shows that Hex finished; one with
		// unreadable lines leaves the recorded status to say what happened.
		case finalPublished && !m.TranscriptPartial && (m.Manifest.Status == "transcribing" || m.Manifest.Status == "interrupted" || m.Manifest.Status == "failed"):
			m.Manifest.Status = "complete"
		case !finalPublished && m.Manifest.Status == "complete":
			m.Manifest.Status = "interrupted"
		case m.Manifest.Status == "starting" || m.Manifest.Status == "recording" || m.Manifest.Status == "transcribing":
			m.Manifest.Status = "interrupted"
		}
		if err := evidence.Meeting(m).Validate(); err != nil {
			out.Warnings++
			out.Issues = append(out.Issues, Issue{id, ProblemMetadataUnreadable})
			continue
		}
		slices.SortStableFunc(m.Entries, func(a, b Entry) int {
			if a.StartMS < b.StartMS {
				return -1
			}
			if a.StartMS > b.StartMS {
				return 1
			}
			return 0
		})
		out.Meetings = append(out.Meetings, m)
	}
	return out, nil
}
func (r *Reader) read(path string) ([]byte, error) {
	if _, err := fileutil.StatInRoot(r.root, path); err != nil {
		return nil, err
	}
	f, err := r.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxEvidenceBytes+1))
	if len(b) > maxEvidenceBytes {
		return nil, errors.New("hex evidence exceeds 16 MiB")
	}
	return b, err
}

// decodeTranscript retains complete entries and marks discarded input partial.
func decodeTranscript(data []byte, rolling bool) (entries []Entry, partial bool, warnings int64) {
	for line := range bytes.SplitAfterSeq(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var header struct {
			Covered *struct{} `json:"covered_ms"`
		}
		if rolling && line[len(line)-1] == '\n' && json.Unmarshal(line, &header) == nil && header.Covered != nil {
			continue
		}
		var entry Entry
		if line[len(line)-1] != '\n' || json.Unmarshal(line, &entry) != nil || !evidence.ValidEntry(entry) || strings.TrimSpace(entry.Text) == "" {
			warnings++
			continue
		}
		entries = append(entries, entry)
	}
	return entries, warnings > 0, warnings
}

// readNotesFile returns the text of the Separate notes file the manifest
// tracks, or nothing when there is none. A file deleted outside Hex is not a
// warning; anything else that stops the read is. The path comes from Hex's
// manifest, so only a regular `.notes.md` file it names is read.
func readNotesFile(manifest []byte) (string, error) {
	var tracked struct {
		Path    string `json:"notes_export_path"`
		Removed bool   `json:"notes_export_removed"`
	}
	if json.Unmarshal(manifest, &tracked) != nil || tracked.Removed || tracked.Path == "" {
		return "", nil
	}
	path := tracked.Path
	if !filepath.IsAbs(path) || !strings.HasSuffix(filepath.Base(path), ".notes.md") {
		return "", errors.New("hex notes file is not an absolute .notes.md path")
	}
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", errors.New("hex notes file is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	// The file opened must be the one checked, not a link swapped in since.
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) {
		return "", errors.New("hex notes file changed while being read")
	}
	b, err := io.ReadAll(io.LimitReader(f, evidence.MaxNotesFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > evidence.MaxNotesFileBytes {
		return "", errors.New("hex notes file exceeds 1 MiB")
	}
	if !utf8.Valid(b) {
		return "", errors.New("hex notes file is not UTF-8")
	}
	return strings.TrimSpace(string(b)), nil
}
