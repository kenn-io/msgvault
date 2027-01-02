// Package deletion provides safe, staged email deletion from Gmail.
package deletion

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

// Digest returns the canonical SHA-256 fingerprint of the complete serialized
// manifest state used for execution confirmation.
func (m *Manifest) Digest() (string, error) {
	if err := m.ValidateVersion(); err != nil {
		return "", err
	}
	data, err := json.Marshal(m, json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true))
	if err != nil {
		return "", fmt.Errorf("marshal manifest digest: %w", err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

const sourceTypeIMAP = "imap"

// Status represents the state of a deletion batch.
type Status string

const (
	StatusPending    Status = "pending"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
)

// Method represents how messages are deleted.
type Method string

const (
	MethodTrash  Method = "trash"  // Move to Gmail trash (30-day recovery)
	MethodDelete Method = "delete" // Permanent deletion
)

// ErrManifestNotFound reports a manifest ID with no file in any status
// directory. Callers use errors.Is to map it to HTTP 404.
var ErrManifestNotFound = errors.New("manifest not found")

// Filters specifies criteria for selecting messages.
type Filters struct {
	Senders       []string `json:"senders,omitempty"`
	SenderDomains []string `json:"sender_domains,omitempty"`
	Recipients    []string `json:"recipients,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	ListIDs       []string `json:"list_ids,omitempty"`
	After         string   `json:"after,omitempty"`  // ISO date
	Before        string   `json:"before,omitempty"` // ISO date
	Account       string   `json:"account,omitempty"`
}

// Summary contains statistics about messages to be deleted.
type Summary struct {
	MessageCount   int           `json:"message_count"`
	TotalSizeBytes int64         `json:"total_size_bytes"`
	DateRange      [2]string     `json:"date_range"` // [earliest, latest]
	Accounts       []string      `json:"accounts"`
	TopSenders     []SenderCount `json:"top_senders"`
}

// SenderCount represents a sender and their message count.
type SenderCount struct {
	Sender string `json:"sender"`
	Count  int    `json:"count"`
}

// Execution tracks progress of a deletion operation.
type Execution struct {
	StartedAt          time.Time  `json:"started_at"`
	CompletedAt        *time.Time `json:"completed_at,omitempty"`
	Method             Method     `json:"method"`
	Succeeded          int        `json:"succeeded"`
	Failed             int        `json:"failed"`
	FailedIDs          []string   `json:"failed_ids,omitempty"`
	TombstoneIDs       []string   `json:"tombstone_ids,omitempty"`
	LastProcessedIndex int        `json:"last_processed_index"` // For resumability
}

// SourceReference is the durable identity of the one source a deletion batch
// targets. Type and Identifier are portable across archives; ID is a local
// snapshot used for diagnostics and fast-path validation.
type SourceReference struct {
	ID         int64  `json:"id"`
	Type       string `json:"type"`
	Identifier string `json:"identifier"`
}

// Manifest represents a deletion batch.
type Manifest struct {
	Version     int              `json:"version"`
	ID          string           `json:"id"`
	CreatedAt   time.Time        `json:"created_at"`
	CreatedBy   string           `json:"created_by"` // "tui", "cli", "api"
	Description string           `json:"description"`
	Filters     Filters          `json:"filters"`
	Summary     *Summary         `json:"summary,omitzero" nullable:"false"`
	GmailIDs    []string         `json:"gmail_ids"`
	Status      Status           `json:"status"`
	Execution   *Execution       `json:"execution,omitzero" nullable:"false"`
	Source      *SourceReference `json:"source,omitzero" nullable:"false"`
	// RawFilter records the serialized staging criteria for provenance. Filters
	// cannot represent every request field (search query, sender_name,
	// recipient_name, source_id), so API and all-match TUI staging preserve the
	// complete input here. It remains absent for explicit TUI/CLI selections.
	RawFilter jsontext.Value `json:"raw_filter,omitzero"`
	// MailboxUIDValidity records, for an IMAP batch, the UIDVALIDITY each
	// mailbox had when the batch was staged. Execution refuses a mailbox the
	// server has renumbered since, because GmailIDs then name other messages.
	// The daemon sets it when it saves the batch.
	MailboxUIDValidity map[string]uint32 `json:"mailbox_uidvalidity,omitzero" hidden:"true"`
}

// BindMailboxes records the synced UIDVALIDITY of every mailbox in an IMAP
// batch and discards any value the caller supplied. Other sources need none.
func (m *Manifest) BindMailboxes(ctx context.Context, st *store.Store) error {
	m.MailboxUIDValidity = nil
	if m.Source == nil || m.Source.Type != sourceTypeIMAP {
		return nil
	}
	mailboxes, err := st.IMAPUIDValidityForMessagesContext(ctx, m.Source.ID, m.GmailIDs)
	if err != nil {
		return fmt.Errorf("record mailbox state for deletion batch: %w", err)
	}
	m.MailboxUIDValidity = mailboxes
	return nil
}

// NewManifestForSource creates a source-bound version-2 manifest.
func NewManifestForSource(description string, gmailIDs []string, source SourceReference) *Manifest {
	manifest := NewManifest(description, gmailIDs)
	manifest.Version = 2
	manifest.Source = &source
	return manifest
}

// ValidateVersion enforces the manifest-version/source contract.
func (m *Manifest) ValidateVersion() error {
	switch m.Version {
	case 1:
		if m.Source != nil {
			return errors.New("version 1 manifest must not contain a source reference")
		}
		return nil
	case 2:
		if m.Source == nil || m.Source.ID <= 0 || strings.TrimSpace(m.Source.Type) == "" || strings.TrimSpace(m.Source.Identifier) == "" {
			return errors.New("version 2 manifest requires a complete source reference")
		}
		return nil
	default:
		return fmt.Errorf("unsupported manifest version %d", m.Version)
	}
}

// NewManifest creates a new deletion manifest.
func NewManifest(description string, gmailIDs []string) *Manifest {
	return &Manifest{
		Version:     1,
		ID:          generateID(description),
		CreatedAt:   time.Now(),
		CreatedBy:   "cli",
		Description: description,
		GmailIDs:    gmailIDs,
		Status:      StatusPending,
	}
}

// generateID creates a manifest ID from timestamp and description.
func generateID(description string) string {
	ts := time.Now().Format("20060102-150405")
	// Sanitize description for filename
	sanitized := sanitizeForFilename(description)
	if sanitized == "" {
		sanitized = "batch"
	}
	if len(sanitized) > 20 {
		sanitized = sanitized[:20]
	}
	// Random suffix keeps IDs unique when two batches with the same
	// description are created within the same second (e.g. rapid API
	// staging requests); without it SaveManifest would silently
	// overwrite the earlier manifest file.
	return fmt.Sprintf("%s-%s-%s", ts, sanitized, randomIDSuffix())
}

func randomIDSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand is effectively infallible; fall back to clock
		// bits rather than failing manifest creation.
		return fmt.Sprintf("%016x", uint64(time.Now().UnixNano()))
	}
	return hex.EncodeToString(b[:])
}

// ValidateManifestID rejects IDs that are unsafe to turn into a filename.
// Generated IDs (see generateID/sanitizeForFilename) only ever contain
// ASCII letters, digits, '-' and '_'. Restricting to that alphabet
// inherently blocks path traversal: '.', '/', '\\' and any absolute or
// "../" component fall outside it, so a client-supplied ID cannot escape
// the deletions directory when joined into a path.
func ValidateManifestID(id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("manifest ID is required")
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r == '-', r == '_':
			// allowed
		default:
			return fmt.Errorf(
				"manifest ID %q contains an invalid character %q; "+
					"only letters, digits, '-' and '_' are allowed", id, r)
		}
	}
	return nil
}

// sanitizeForFilename removes characters unsafe for filenames.
func sanitizeForFilename(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_':
			return r
		case r == ' ' || r == '.':
			return '-'
		default:
			return -1
		}
	}, s)
}

// LoadManifest reads a manifest from a JSON file.
func LoadManifest(path string) (*Manifest, error) {
	journal, err := os.ReadFile(journalPath(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// codeql[go/path-injection] -- manifest paths are explicit local CLI
	// inputs from the privileged user, not a security boundary.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if err := m.ValidateVersion(); err != nil {
		return nil, err
	}

	applyJournal(&m, journal)
	return &m, nil
}

// Save writes the manifest to a JSON file.
func (m *Manifest) Save(path string) error {
	if err := m.ValidateVersion(); err != nil {
		return err
	}
	// Ensure parent directory exists
	//
	// codeql[go/path-injection] -- manifest paths are explicit local CLI
	// inputs from the privileged user, not a security boundary.
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}

	data, err := json.Marshal(m, jsontext.WithIndent("  "), json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true))
	if err != nil {
		return err
	}

	return fileutil.SecureWriteFile(path, data, 0600)
}

// Retryable reports whether the last attempt finished with messages to retry.
func (m *Manifest) Retryable() bool {
	return m.Status == StatusFailed && m.Execution != nil && len(m.Execution.FailedIDs) > 0
}

// StatusLabel describes the outcome without changing the stored status.
func (m *Manifest) StatusLabel() string {
	if m.Status != StatusFailed || m.Execution == nil || m.Execution.Succeeded+m.Execution.Failed == 0 {
		return string(m.Status)
	}
	label := "failed"
	if m.Execution.Succeeded > 0 {
		label = "partly failed"
	}
	return fmt.Sprintf("%s (%d deleted, %d failed)", label, m.Execution.Succeeded, m.Execution.Failed)
}

// FormatSummary returns a human-readable summary of the deletion.
func (m *Manifest) FormatSummary() string {
	var sb strings.Builder

	fmt.Fprintf(&sb, "Deletion Batch: %s\n", m.ID)
	fmt.Fprintf(&sb, "Status: %s\n", m.StatusLabel())
	fmt.Fprintf(&sb, "Created: %s\n", m.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(&sb, "Description: %s\n", m.Description)
	fmt.Fprintf(&sb, "Messages: %d\n", len(m.GmailIDs))

	if m.Summary != nil {
		fmt.Fprintf(&sb, "Total Size: %s\n", export.FormatBytesLong(m.Summary.TotalSizeBytes))
		if len(m.Summary.DateRange) == 2 && m.Summary.DateRange[0] != "" {
			fmt.Fprintf(&sb, "Date Range: %s to %s\n", m.Summary.DateRange[0], m.Summary.DateRange[1])
		}
		if len(m.Summary.TopSenders) > 0 {
			fmt.Fprintf(&sb, "\nTop Senders:\n")
			for i, s := range m.Summary.TopSenders {
				if i >= 10 {
					break
				}
				fmt.Fprintf(&sb, "  %s: %d messages\n", s.Sender, s.Count)
			}
		}
	}

	if m.Execution != nil {
		fmt.Fprintf(&sb, "\nExecution:\n")
		fmt.Fprintf(&sb, "  Method: %s\n", m.Execution.Method)
		fmt.Fprintf(&sb, "  Succeeded: %d\n", m.Execution.Succeeded)
		fmt.Fprintf(&sb, "  Failed: %d\n", m.Execution.Failed)
		if m.Execution.CompletedAt != nil && (m.Status == StatusFailed || m.Status == StatusCompleted) {
			fmt.Fprintf(&sb, "  Completed: %s\n", m.Execution.CompletedAt.Format(time.RFC3339))
		}
	}

	return sb.String()
}

// statusDirMap provides an explicit mapping from Status to on-disk directory name.
// This decouples the Status constant values (which may be used for display or JSON)
// from the filesystem directory names.
var statusDirMap = map[Status]string{
	StatusPending:    "pending",
	StatusInProgress: "in_progress",
	StatusCompleted:  "completed",
	StatusFailed:     "failed",
	StatusCancelled:  "cancelled",
}

// persistedStatuses lists all statuses that have on-disk directories.
var persistedStatuses = []Status{
	StatusPending, StatusInProgress, StatusCompleted, StatusFailed, StatusCancelled,
}

// IsValidStatus reports whether s is a persisted manifest status.
func IsValidStatus(s Status) bool { return isPersistedStatus(s) }

// PersistedStatuses returns all statuses that have on-disk directories.
func PersistedStatuses() []Status { return slices.Clone(persistedStatuses) }

// Manager handles deletion manifest files.
type Manager struct {
	baseDir string // ~/.msgvault/deletions
	logger  *log.Logger
}

// NewManager creates a deletion manager.
func NewManager(baseDir string) (*Manager, error) {
	return NewManagerWithLogger(baseDir, nil)
}

// NewManagerWithLogger sends manifest diagnostics to the caller's logger.
func NewManagerWithLogger(baseDir string, logger *slog.Logger) (*Manager, error) {
	m := &Manager{baseDir: baseDir, logger: log.Default()}
	if logger != nil {
		// Match the level used by log.Printf when slog is the process logger.
		m.logger = slog.NewLogLogger(logger.Handler(), slog.LevelInfo)
	}

	for _, status := range persistedStatuses {
		if err := os.MkdirAll(m.dirForStatus(status), 0755); err != nil {
			return nil, fmt.Errorf("create dir for %s: %w", status, err)
		}
	}
	if err := os.MkdirAll(m.locksDir(), 0700); err != nil {
		return nil, fmt.Errorf("create deletion locks dir: %w", err)
	}

	return m, nil
}

// locksDir holds per-manifest lock files. It sits beside the status
// directories (never inside one) so a manifest's lock path is stable across
// the pending -> in_progress -> cancelled/completed renames: unlike the
// manifest file, the lock is never moved, so checkpoint writes and cancels
// keyed by ID always contend on the same file. It is not a persisted status
// directory, so it is never listed or scanned as manifests.
func (m *Manager) locksDir() string {
	return filepath.Join(m.baseDir, "locks")
}

// manifestLockPath returns the stable per-manifest lock file path.
func (m *Manager) manifestLockPath(id string) string {
	return filepath.Join(m.locksDir(), id+".lock")
}

// acquireManifestLock takes the exclusive cross-process lock guarding a single
// manifest's status transitions and checkpoint writes. The caller MUST release
// it. Only one lock is ever held per manifest and it is always acquired then
// released within a single method, so there is no lock ordering to deadlock on.
func (m *Manager) acquireManifestLock(id string) (*flock.Flock, error) {
	if err := ValidateManifestID(id); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.locksDir(), 0700); err != nil {
		return nil, fmt.Errorf("create deletion locks dir: %w", err)
	}
	lock := flock.New(m.manifestLockPath(id), flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("lock manifest %s: %w", id, err)
	}
	return lock, nil
}

// writeManifestAtomic serializes manifest and atomically replaces path through
// SecureReplaceFile. Readers see complete contents, and a symlink or junction at
// path is refused. Callers must hold the per-manifest lock and verify the
// destination's presence under that lock to avoid resurrecting a moved manifest.
func (m *Manager) writeManifestAtomic(manifest *Manifest, path string) error {
	data, err := json.Marshal(manifest, jsontext.WithIndent("  "), json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true))
	if err != nil {
		return err
	}
	if err := fileutil.SecureReplaceFile(path, data, 0o600); err != nil {
		return fmt.Errorf("publish manifest: %w", err)
	}
	if err := os.Remove(journalPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.logger.Printf("WARNING: published manifest %s but could not remove checkpoint journal: %v",
			manifest.ID, err)
	}
	return nil
}

// WriteInProgressCheckpoint appends progress under the cancellation lock.
func (m *Manager) WriteInProgressCheckpoint(manifest *Manifest, id string, failedFrom int) error {
	return m.writeInProgress(id, func(path string) error {
		return appendCheckpoint(manifest, path, failedFrom)
	})
}

// WriteInProgressManifest publishes the full terminal state under the cancellation lock.
func (m *Manager) WriteInProgressManifest(manifest *Manifest, id string) error {
	return m.writeInProgress(id, func(path string) error {
		return m.writeManifestAtomic(manifest, path)
	})
}

func (m *Manager) writeInProgress(id string, write func(string) error) error {
	lock, err := m.acquireManifestLock(id)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	path := filepath.Join(m.dirForStatus(StatusInProgress), id+".json")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrManifestCancelled
		}
		return fmt.Errorf("stat in-progress manifest %s: %w", id, err)
	}
	return write(path)
}

// FinalizeInProgress atomically claims in_progress/<id>.json into a terminal
// status (completed or failed) under the per-manifest lock. Holding the lock
// stops a concurrent cancel from interleaving between the cancellation check
// and the rename, so exactly one of finalize and cancel wins. It returns
// ErrManifestCancelled when a durable cancelled/ marker is present or the
// in_progress file has already been moved away. After the rename it also
// removes any stale pending/<id>.json left by a crash in
// claimPendingManifest's publish/remove window, so the terminal record is the
// manifest's only file and a later ClaimManifest cannot re-execute it.
func (m *Manager) FinalizeInProgress(id string, target Status) error {
	if err := ValidateManifestID(id); err != nil {
		return err
	}
	switch target {
	case StatusCompleted, StatusFailed:
		// allowed terminal states
	default:
		return fmt.Errorf("cannot finalize to status %s", target)
	}
	lock, err := m.acquireManifestLock(id)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	if _, err := os.Stat(filepath.Join(m.dirForStatus(StatusCancelled), id+".json")); err == nil {
		return ErrManifestCancelled
	}
	fromPath := filepath.Join(m.dirForStatus(StatusInProgress), id+".json")
	toPath := filepath.Join(m.dirForStatus(target), id+".json")
	if err := atomicfile.Replace(fromPath, toPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrManifestCancelled
		}
		return fmt.Errorf("finalize manifest %s: %w", id, err)
	}
	pendingPath := filepath.Join(m.dirForStatus(StatusPending), id+".json")
	if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.logger.Printf("WARNING: finalized manifest %s but could not remove stale pending copy: %v",
			id, err)
	}
	return nil
}

// ClaimManifest atomically transitions a pending manifest into in_progress/
// (or resumes one already there) for execution, holding the per-manifest
// lock for the entire operation. This replaces the old "load manifest, check
// its inline Status, MoveManifest, mutate the returned struct in memory"
// sequence, which had two gaps: the unlocked MoveManifest rename could
// interleave with a concurrent cancelManifestLocked, and the initialized
// in_progress state (Status=InProgress + Execution) existed only in memory
// until the first checkpoint — a crash before that checkpoint left
// in_progress/<id>.json still serialized with "status": "pending", pointing
// a resume at a pending/ file that no longer exists.
//
// The manifest's directory location is authoritative here, exactly as in
// FinalizeInProgress and GetManifestWithStatus, not its serialized Status
// field (which can be stale after a crash):
//
//   - in_progress/<id>.json present: this is a resume. Its Execution is left
//     untouched if already set (it records real checkpoint progress —
//     LastProcessedIndex, Succeeded, Failed); it is only initialized when nil.
//   - completed/ or failed/ outranks any stale pending copy. Only failed
//     records with outstanding IDs can resume, using their saved progress.
//   - pending/<id>.json present (and no in_progress or terminal file): this
//     is a fresh claim. The manifest is fully initialized in memory (Status +
//     Execution) and that initialized state is published to
//     in_progress/<id>.json via the same atomic temp+rename writeManifestAtomic
//     uses for checkpoints BEFORE pending/<id>.json is removed. A crash
//     between the write and the removal leaves an authoritative, fully
//     initialized in_progress file plus a stale pending file: a later
//     ClaimManifest or resume reads in_progress first and never revisits
//     pending/, and FinalizeInProgress removes the stale copy on completion.
//   - none present: a durable cancelled/ marker (checked first, like
//     FinalizeInProgress) yields ErrManifestCancelled; otherwise the manifest
//     does not exist.
//
// Holding the lock for the whole check-then-act sequence serializes claims
// against cancelManifestLocked: either the claim completes first (the file is
// in in_progress/ when cancel runs, so cancel moves it to cancelled/) or the
// cancel wins first (claim observes the cancelled/ marker and returns
// ErrManifestCancelled). Only one manifest's lock is ever held at a time, so
// there is no lock-ordering cycle to deadlock on.
func (m *Manager) ClaimManifest(id string, method Method) (*Manifest, error) {
	return m.ClaimManifestWithDigest(id, method, "", nil)
}

// ClaimManifestWithDigest claims a manifest only if its complete persisted
// state still matches the state confirmed by the caller.
func (m *Manager) ClaimManifestWithDigest(id string, method Method, expectedDigest string, source *SourceReference) (*Manifest, error) {
	if err := ValidateManifestID(id); err != nil {
		return nil, err
	}
	lock, err := m.acquireManifestLock(id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()

	cancelledPath := filepath.Join(m.dirForStatus(StatusCancelled), id+".json")
	if _, err := os.Stat(cancelledPath); err == nil {
		return nil, ErrManifestCancelled
	}

	inProgressPath := filepath.Join(m.dirForStatus(StatusInProgress), id+".json")
	manifest, err := LoadManifest(inProgressPath)
	switch {
	case err == nil:
		if err := requireManifestDigest(manifest, expectedDigest); err != nil {
			return nil, err
		}
		return m.resumeClaimedManifest(manifest, inProgressPath, method, source)
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("load in-progress manifest %s: %w", id, err)
	}

	pendingPath := filepath.Join(m.dirForStatus(StatusPending), id+".json")
	for _, status := range []Status{StatusCompleted, StatusFailed} {
		if _, err := os.Stat(filepath.Join(m.dirForStatus(status), id+".json")); err != nil {
			continue
		}
		if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			m.logger.Printf("WARNING: manifest %s is %s but stale pending copy could not be removed: %v",
				id, status, err)
		}
		if status == StatusFailed {
			failed, err := LoadManifest(filepath.Join(m.FailedDir(), id+".json"))
			if err != nil {
				return nil, err
			}
			if failed.Retryable() {
				if err := requireManifestDigest(failed, expectedDigest); err != nil {
					return nil, err
				}
				if err := m.MoveManifest(id, StatusFailed, StatusInProgress); err != nil {
					return nil, err
				}
				return m.resumeClaimedManifest(failed, inProgressPath, method, source)
			}
		}
		return nil, fmt.Errorf("manifest %s is %s, cannot execute", id, status)
	}

	manifest, err = LoadManifest(pendingPath)
	switch {
	case err == nil:
		if err := requireManifestDigest(manifest, expectedDigest); err != nil {
			return nil, err
		}
		return m.claimPendingManifest(manifest, pendingPath, inProgressPath, method, source)
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("load pending manifest %s: %w", id, err)
	}

	return nil, fmt.Errorf("manifest %s not found", id)
}

func requireManifestDigest(manifest *Manifest, expected string) error {
	if expected == "" {
		return nil
	}
	actual, err := manifest.Digest()
	if err != nil {
		return err
	}
	if actual != expected {
		return errors.New("staged deletion manifest changed since confirmation")
	}
	return nil
}

// Bind legacy batches under the claim lock, after checking the confirmed digest.
func (m *Manifest) bindLegacySource(source *SourceReference) bool {
	if m.Version != 1 || source == nil {
		return false
	}
	m.Version, m.Source = 2, source
	return true
}

// resumeClaimedManifest handles the ClaimManifest resume branch: the manifest
// is already in in_progress/. An existing Execution is left untouched so
// checkpoint progress is never lost; it is only initialized when nil, e.g. a
// manifest whose file was moved into in_progress/ without ever going through
// ClaimManifest (the exact crash-before-checkpoint scenario this fix closes).
// The inline Status field is corrected to InProgress and, if either it or a
// freshly-initialized Execution changed, republished so the on-disk record
// matches what is returned in memory.
func (m *Manager) resumeClaimedManifest(manifest *Manifest, inProgressPath string, method Method, source *SourceReference) (*Manifest, error) {
	if manifest.Status == StatusCompleted || manifest.Status == StatusFailed {
		// Republishing as in_progress would make superseded records apply again.
		path := journalPath(inProgressPath)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("cannot resume %s: %w", manifest.ID, err)
		}
		if err := atomicfile.SyncDir(filepath.Dir(path)); err != nil {
			return nil, fmt.Errorf("cannot resume %s: %w", manifest.ID, err)
		}
	}
	needsWrite := manifest.bindLegacySource(source) || manifest.Status != StatusInProgress
	if manifest.Execution != nil && manifest.Execution.CompletedAt != nil {
		manifest.Execution.CompletedAt = nil
		needsWrite = true
	}
	if manifest.Execution == nil {
		manifest.Execution = &Execution{StartedAt: time.Now(), Method: method}
		needsWrite = true
	}
	manifest.Status = StatusInProgress
	if needsWrite {
		if err := m.writeManifestAtomic(manifest, inProgressPath); err != nil {
			return nil, fmt.Errorf("persist resumed execution for %s: %w", manifest.ID, err)
		}
	}
	return manifest, nil
}

// claimPendingManifest handles the ClaimManifest fresh-claim branch: the
// manifest is initialized and published to in_progress/<id>.json before
// pending/<id>.json is removed, so a crash between the two leaves the
// authoritative initialized in_progress file in place and only a stale
// pending file behind. The stale copy is inert: a later claim/resume never
// looks at pending/ once in_progress/ has a file, FinalizeInProgress removes
// it when the execution reaches a terminal status, and ClaimManifest refuses
// (and removes) a pending copy shadowed by a terminal record.
func (m *Manager) claimPendingManifest(
	manifest *Manifest, pendingPath, inProgressPath string, method Method, source *SourceReference,
) (*Manifest, error) {
	manifest.bindLegacySource(source)
	manifest.Status, manifest.Execution = StatusInProgress, &Execution{StartedAt: time.Now(), Method: method}
	if err := m.writeManifestAtomic(manifest, inProgressPath); err != nil {
		return nil, fmt.Errorf("claim manifest %s into in_progress: %w", manifest.ID, err)
	}
	if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.logger.Printf("WARNING: claimed manifest %s but could not remove stale pending file: %v",
			manifest.ID, err)
	}
	return manifest, nil
}

// dirForStatus returns the directory path for a given status.
// Uses explicit mapping to decouple Status values from directory names.
func (m *Manager) dirForStatus(s Status) string {
	dirName, ok := statusDirMap[s]
	if !ok {
		panic(fmt.Sprintf("unknown persisted status %q", s))
	}
	return filepath.Join(m.baseDir, dirName)
}

// PendingDir returns the path to the pending directory.
func (m *Manager) PendingDir() string { return m.dirForStatus(StatusPending) }

// InProgressDir returns the path to the in_progress directory.
func (m *Manager) InProgressDir() string { return m.dirForStatus(StatusInProgress) }

// InProgressManifestExists reports whether the manifest's file is still present
// in the in_progress/ directory.
//
// Deletions execute in a separate CLI process while the daemon serves cancel
// requests; the two coordinate only through manifest files on disk. A cancel
// moves in_progress/<id>.json to cancelled/<id>.json, so its absence here is
// the executor's cross-process signal that the deletion was cancelled and must
// stop without recreating the file. Any stat error (including permission
// errors) is treated as "gone" so the executor errs toward stopping rather
// than continuing to delete.
func (m *Manager) InProgressManifestExists(id string) bool {
	if err := ValidateManifestID(id); err != nil {
		return false
	}
	path := filepath.Join(m.dirForStatus(StatusInProgress), id+".json")
	_, err := os.Stat(path)
	return err == nil
}

// ManifestCancelled reports whether the manifest has a file in the cancelled/
// directory.
//
// A daemon cancel moves in_progress/<id>.json to cancelled/<id>.json and leaves
// it there (CancelManifest re-saves the inline status in place at the cancelled
// path). This makes cancelled/<id>.json a durable cancellation marker that a
// resurrecting checkpoint write cannot erase: even if a stale in-place write had
// somehow recreated in_progress/<id>.json, the cancelled/ copy remains. The
// executor treats this as authoritative cancellation in addition to the absence
// of the in_progress/ file. Any stat error (including permission errors) is
// treated as "not cancelled" here; the in_progress-absence check is the primary
// stop signal and this is the durable belt-and-suspenders marker.
func (m *Manager) ManifestCancelled(id string) bool {
	if err := ValidateManifestID(id); err != nil {
		return false
	}
	path := filepath.Join(m.dirForStatus(StatusCancelled), id+".json")
	_, err := os.Stat(path)
	return err == nil
}

// CompletedDir returns the path to the completed directory.
func (m *Manager) CompletedDir() string { return m.dirForStatus(StatusCompleted) }

// FailedDir returns the path to the failed directory.
func (m *Manager) FailedDir() string { return m.dirForStatus(StatusFailed) }

// ListPending returns all pending deletion manifests.
func (m *Manager) ListPending() ([]*Manifest, error) {
	return m.listManifests(StatusPending)
}

// ListInProgress returns all in-progress deletion manifests.
func (m *Manager) ListInProgress() ([]*Manifest, error) {
	return m.listManifests(StatusInProgress)
}

// ListCompleted returns all completed deletion manifests.
func (m *Manager) ListCompleted() ([]*Manifest, error) {
	return m.listManifests(StatusCompleted)
}

// ListFailed returns all failed deletion manifests.
func (m *Manager) ListFailed() ([]*Manifest, error) {
	return m.listManifests(StatusFailed)
}

// ListCancelled returns all cancelled deletion manifests.
func (m *Manager) ListCancelled() ([]*Manifest, error) {
	return m.listManifests(StatusCancelled)
}

// ListByStatus returns all manifests currently in the directory for the
// given status, with each Manifest.Status normalized to the
// directory-derived status (the directory is authoritative).
func (m *Manager) ListByStatus(status Status) ([]*Manifest, error) {
	if !isPersistedStatus(status) {
		return nil, fmt.Errorf("invalid manifest status %q", status)
	}
	manifests, err := m.listManifests(status)
	if err != nil {
		return nil, err
	}
	for _, manifest := range manifests {
		manifest.Status = status
	}
	return manifests, nil
}

func (m *Manager) listManifests(status Status) ([]*Manifest, error) {
	if !isPersistedStatus(status) {
		return nil, fmt.Errorf("invalid manifest status %q", status)
	}
	dir := m.dirForStatus(status)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var manifests []*Manifest
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if err := ValidateManifestID(id); err != nil {
			m.logger.Printf("WARNING: skipping invalid manifest filename %s: %v", e.Name(), err)
			continue
		}

		path := filepath.Join(dir, e.Name())
		manifest, err := LoadManifest(path)
		if err != nil {
			m.logger.Printf("WARNING: skipping invalid manifest %s: %v", path, err)
			continue
		}
		manifests = append(manifests, manifest)
	}

	// Sort by created time, newest first
	sort.Slice(manifests, func(i, j int) bool {
		return manifests[i].CreatedAt.After(manifests[j].CreatedAt)
	})

	return manifests, nil
}

// manifestLookupOrder is the directory search order for by-ID lookups.
// in_progress/ is checked before pending/ because a crash in
// claimPendingManifest's publish/remove window can leave a stale pending copy
// alongside the authoritative initialized in_progress record; the in_progress
// copy carries the real execution state (method, checkpoint progress) and
// must win so callers plan against it rather than the stale copy.
var manifestLookupOrder = []Status{
	StatusInProgress, StatusPending, StatusCompleted, StatusFailed, StatusCancelled,
}

// GetManifest loads a manifest by ID from any status directory.
func (m *Manager) GetManifest(id string) (*Manifest, string, error) {
	if strings.TrimSpace(id) == "" {
		return nil, "", errors.New("batch ID is required")
	}
	if err := ValidateManifestID(id); err != nil {
		return nil, "", err
	}
	filename := id + ".json"
	for _, status := range manifestLookupOrder {
		dir := m.dirForStatus(status)
		path := filepath.Join(dir, filename)
		if manifest, err := LoadManifest(path); err == nil {
			return manifest, path, nil
		}
	}

	return nil, "", fmt.Errorf("manifest %s not found", id)
}

// GetManifestWithStatus returns the manifest and its directory-derived
// status. The directory is authoritative over the inline Status field
// (a crash between rename and inline rewrite can leave them disagreeing).
func (m *Manager) GetManifestWithStatus(id string) (*Manifest, Status, error) {
	if strings.TrimSpace(id) == "" {
		return nil, "", errors.New("batch ID is required")
	}
	if err := ValidateManifestID(id); err != nil {
		return nil, "", err
	}
	filename := id + ".json"
	for _, status := range manifestLookupOrder {
		path := filepath.Join(m.dirForStatus(status), filename)
		manifest, err := LoadManifest(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// A file that exists but cannot be loaded (corrupt JSON,
			// permissions) is a real failure, not a missing manifest —
			// callers map ErrManifestNotFound to HTTP 404.
			return nil, "", fmt.Errorf("load manifest %s: %w", id, err)
		}
		return manifest, status, nil
	}
	return nil, "", fmt.Errorf("manifest %s: %w", id, ErrManifestNotFound)
}

// SaveManifest saves a manifest to the appropriate directory based on status.
func (m *Manager) SaveManifest(manifest *Manifest) error {
	if err := ValidateManifestID(manifest.ID); err != nil {
		return err
	}
	status := manifest.Status
	if !isPersistedStatus(status) {
		status = StatusPending
	}
	dir := m.dirForStatus(status)
	path := filepath.Join(dir, manifest.ID+".json")
	return manifest.Save(path)
}

// isPersistedStatus returns true if the status has a known on-disk directory.
func isPersistedStatus(s Status) bool {
	return slices.Contains(persistedStatuses, s)
}

// MoveManifest moves a manifest from one status directory to another.
func (m *Manager) MoveManifest(id string, fromStatus, toStatus Status) error {
	if err := ValidateManifestID(id); err != nil {
		return err
	}
	switch fromStatus {
	case StatusPending, StatusInProgress, StatusFailed:
		// allowed
	default:
		return fmt.Errorf("cannot move from status %s", fromStatus)
	}

	switch toStatus {
	case StatusInProgress, StatusCompleted, StatusFailed, StatusCancelled:
		// allowed
	default:
		return fmt.Errorf("cannot move to status %s", toStatus)
	}

	fromPath := filepath.Join(m.dirForStatus(fromStatus), id+".json")
	toPath := filepath.Join(m.dirForStatus(toStatus), id+".json")
	return atomicfile.Replace(fromPath, toPath)
}

// CancelManifest moves a pending, failed, or in-progress manifest to the
// cancelled directory and updates its inline Status field. Returns
// an error if the manifest is not found in pending, failed, or in_progress.
//
// Order: rename first (atomic on same fs), then rewrite inline Status
// at the new location. The directory is authoritative per spec, so a
// crash between rename and status rewrite leaves a manifest in
// cancelled/ with a stale Status=pending field — readers still see
// it as cancelled and the inline field self-heals on the next save.
// The reverse order risks the worst outcome: a manifest in pending/
// with Status=cancelled, which contradicts the authoritative dir.
//
// Note: Manifest.String() prints the inline Status field. A concurrent
// reader that rendered a manifest between the rename and the inline
// rewrite would see the pre-cancel status. Acceptable because callers
// re-read after a successful CancelManifest return.
func (m *Manager) CancelManifest(id string) error {
	if err := ValidateManifestID(id); err != nil {
		return err
	}
	lock, err := m.acquireManifestLock(id)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	return m.cancelManifestLocked(id)
}

// cancelManifestLocked performs the cancel rename and inline-status rewrite
// while the caller holds the per-manifest lock. Serializing with
// WriteInProgressCheckpoint and FinalizeInProgress through that lock guarantees
// the rename cannot interleave a checkpoint's atomic write, so cancelled/<id>.json
// always ends up as a fully valid manifest and in_progress/<id>.json is never
// left torn or resurrected.
//
// in_progress/ is checked before pending/: a crash in claimPendingManifest's
// publish/remove window leaves a stale pending copy alongside the
// authoritative initialized in_progress file (see ClaimManifest). Cancelling
// the in_progress record and removing the stale copy keeps the manifest a
// single on-disk file — cancelling the pending copy instead would orphan the
// in_progress file, so lookups would keep reporting the batch as in progress.
func (m *Manager) cancelManifestLocked(id string) error {
	for _, fromStatus := range []Status{StatusInProgress, StatusFailed, StatusPending} {
		fromPath := filepath.Join(m.dirForStatus(fromStatus), id+".json")
		if _, err := os.Stat(fromPath); os.IsNotExist(err) {
			continue
		}
		if err := m.MoveManifest(id, fromStatus, StatusCancelled); err != nil {
			return fmt.Errorf("move manifest %s to cancelled: %w", id, err)
		}
		if fromStatus != StatusPending {
			pendingPath := filepath.Join(m.dirForStatus(StatusPending), id+".json")
			if err := os.Remove(pendingPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				m.logger.Printf("WARNING: cancelled manifest %s but could not remove stale pending copy: %v",
					id, err)
			}
		}
		toPath := filepath.Join(m.dirForStatus(StatusCancelled), id+".json")
		manifest, err := LoadManifest(toPath)
		if err != nil {
			return fmt.Errorf("reload manifest %s after move: %w", id, err)
		}
		manifest.Status = StatusCancelled
		if err := m.writeManifestAtomic(manifest, toPath); err != nil {
			return fmt.Errorf("update inline status for %s: %w", id, err)
		}
		return nil
	}
	return fmt.Errorf("manifest %s not found in pending, failed, or in_progress", id)
}

// CreateManifest creates and saves a new manifest.
func (m *Manager) CreateManifest(description string, gmailIDs []string, filters Filters) (*Manifest, error) {
	manifest := NewManifest(description, gmailIDs)
	manifest.Filters = filters

	if err := m.SaveManifest(manifest); err != nil {
		return nil, err
	}

	return manifest, nil
}
