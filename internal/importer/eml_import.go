package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/eml"
	"go.kenn.io/msgvault/internal/maildir"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

const defaultMaxEMLMessageBytes int64 = 128 << 20

// EMLImportOptions configures an import from a tree of .mailbox directories.
type EMLImportOptions struct {
	SourceType         string
	Identifier         string
	NoResume           bool
	CheckpointInterval int
	AttachmentsDir     string
	// RemoteImages is nil unless remote image archiving was explicitly enabled.
	RemoteImages    *remoteimage.Fetcher
	RelayedSenders  []mime.RelayedSenderRule
	MaxMessageBytes int64
	// IngestFunc overrides message ingestion for focused importer tests.
	// Nil uses IngestRawMessage.
	IngestFunc func(
		ctx context.Context, st *store.Store,
		sourceID int64, identifier, attachmentsDir string,
		labelIDs []int64, sourceMsgID, rawHash string,
		raw []byte, fallbackDate time.Time,
		log *slog.Logger,
	) error
	Logger *slog.Logger
}

// EMLImportSummary reports the result of a directory tree import.
type EMLImportSummary struct {
	SourceID          int64
	WasResumed        bool
	Duration          time.Duration
	MailboxesTotal    int
	MailboxesImported int
	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	MessagesSkipped   int64
	Errors            int64
	HardErrors        bool
	Failures          []string
}

type emlCheckpoint struct {
	RootDir      string          `json:"root_dir"`
	MailboxIndex int             `json:"mailbox_index"`
	MailboxPath  string          `json:"mailbox_path,omitempty"`
	LastFile     string          `json:"last_file,omitempty"`
	FailedFiles  map[string]bool `json:"failed_files,omitempty"`
}

// Checkpoint JSON and database text must be valid UTF-8, but filenames need not
// be. encodePath quotes only invalid text. Stored paths are absolute, so they
// never otherwise start with a quote, and valid paths are saved unchanged.
func encodePath(path string) string {
	if utf8.ValidString(path) {
		return path
	}
	return strconv.Quote(path)
}

func decodePath(stored string) string {
	if strings.HasPrefix(stored, `"`) {
		if path, err := strconv.Unquote(stored); err == nil {
			return path
		}
	}
	return stored
}

func (c emlCheckpoint) mapPaths(convert func(string) string) emlCheckpoint {
	c.RootDir, c.MailboxPath, c.LastFile = convert(c.RootDir), convert(c.MailboxPath), convert(c.LastFile)
	if c.FailedFiles != nil {
		failed := make(map[string]bool, len(c.FailedFiles))
		for path, value := range c.FailedFiles {
			failed[convert(path)] = value
		}
		c.FailedFiles = failed
	}
	return c
}

// MarshalJSON escapes paths that JSON cannot represent.
func (c emlCheckpoint) MarshalJSON() ([]byte, error) {
	type plain emlCheckpoint
	return json.Marshal(plain(c.mapPaths(encodePath)), json.Deterministic(true))
}

// UnmarshalJSON restores the filesystem paths escaped by MarshalJSON.
func (c *emlCheckpoint) UnmarshalJSON(data []byte) error {
	type plain emlCheckpoint
	if err := json.Unmarshal(data, (*plain)(c)); err != nil {
		return err
	}
	*c = c.mapPaths(decodePath)
	return nil
}

func listDirectoryFailures(ctx context.Context, st *store.Store, sourceID int64, format string) ([]store.SyncRunItem, error) {
	items, err := st.ListUnresolvedDirectoryImportErrors(ctx, sourceID, format)
	for i := range items {
		items[i].SourceMessageID = decodePath(items[i].SourceMessageID)
	}
	return items, err
}

// ImportEMLDir imports raw RFC 5322 messages from MailMate-style .mailbox
// directories. Exact raw bytes provide the stable, source-scoped dedup key.
func ImportEMLDir(
	ctx context.Context,
	st *store.Store,
	root string,
	opts EMLImportOptions,
) (*EMLImportSummary, error) {
	return importRawDirectory(ctx, st, root, opts, rawDirectoryLayout{
		sourceType: "eml",
		discover: func(root string) ([]directoryMailbox, error) {
			boxes, err := eml.DiscoverMailboxes(root)
			result := make([]directoryMailbox, len(boxes))
			for i, box := range boxes {
				result[i] = directoryMailbox(box)
			}
			return result, err
		},
		read: readEMLFile,
	})
}

type directoryMailbox struct {
	Path  string
	Label string
	Files []string
}

type rawDirectoryLayout struct {
	sourceType string
	discover   func(string) ([]directoryMailbox, error)
	labels     func(string) []string
	read       func(string, int64) ([]byte, error)
}

// importRawDirectory owns the shared source lease, checkpoint, and ingestion
// lifecycle for directory-based raw MIME formats.
func importRawDirectory(ctx context.Context, st *store.Store, root string,
	opts EMLImportOptions, layout rawDirectoryLayout,
) (retSummary *EMLImportSummary, retErr error) {
	if opts.Identifier == "" {
		return nil, errors.New("identifier is required")
	}
	if opts.SourceType == "" {
		opts.SourceType = layout.sourceType
	}
	if opts.CheckpointInterval <= 0 {
		opts.CheckpointInterval = 200
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxEMLMessageBytes
	}
	ingestFn := opts.IngestFunc
	if ingestFn == nil {
		ingestFn = rawMessageIngester(opts.RemoteImages, opts.RelayedSenders)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	started := time.Now()
	mailboxes, err := layout.discover(root)
	discoveryErr := err
	if err != nil && !errors.Is(err, eml.ErrNoMailboxes) && !errors.Is(err, maildir.ErrNoMailboxes) {
		return nil, fmt.Errorf("discover directory mailboxes: %w", err)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve directory root: %w", err)
	}
	summary := &EMLImportSummary{MailboxesTotal: len(mailboxes)}

	// Setup and checkpoints ignore cancellation so an interrupted import
	// still reports a summary and leaves a resumable run.
	ownershipCtx := context.WithoutCancel(ctx)
	var source *store.Source
	if discoveryErr != nil {
		source, err = st.GetSourceByTypeAndIdentifier(ownershipCtx, opts.SourceType, opts.Identifier)
		if errors.Is(err, store.ErrSourceNotFound) {
			return nil, fmt.Errorf("discover directory mailboxes: %w", discoveryErr)
		}
		if err != nil {
			return nil, fmt.Errorf("find directory source: %w", err)
		}
	} else {
		source, err = st.GetOrCreateSource(opts.SourceType, opts.Identifier)
		if err != nil {
			return nil, fmt.Errorf("get or create directory source: %w", err)
		}
	}
	summary.SourceID = source.ID
	execution, err := st.AcquireSyncExecutionContext(ownershipCtx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("acquire sync execution: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, execution.Release())
	}()
	var (
		syncID     int64
		checkpoint store.Checkpoint
		saved      emlCheckpoint
	)
	if !opts.NoResume {
		resumable, err := st.GetLatestCheckpointedSyncByType(ownershipCtx, source.ID, "import-"+layout.sourceType)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return nil, fmt.Errorf("find resumable directory import: %w", err)
		}
		if resumable != nil {
			if err := json.Unmarshal([]byte(resumable.CursorBefore.String), &saved); err != nil {
				return nil, fmt.Errorf("decode directory checkpoint: %w", err)
			}
			if saved.RootDir != absRoot {
				return nil, fmt.Errorf(
					"saved directory import is for a different directory (%q), not %q; rerun with --no-resume to start fresh",
					saved.RootDir, absRoot,
				)
			}
			checkpoint.MessagesProcessed = resumable.MessagesProcessed
			checkpoint.MessagesAdded = resumable.MessagesAdded
			checkpoint.MessagesUpdated = resumable.MessagesUpdated
			summary.WasResumed = true
		}
	}
	if saved.FailedFiles == nil {
		saved.FailedFiles = make(map[string]bool)
	}
	rederive.Heal(ctx, slog.Default(), st, source)
	syncID, err = execution.StartSyncContext(ownershipCtx, "import-"+layout.sourceType, "")
	if err != nil {
		return nil, fmt.Errorf("start directory import: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)
	pending := make(map[string][]store.SyncRunItem)
	finalize := func() {
		summary.Duration = time.Since(started)
		summary.Errors = 0
		summary.Failures = nil
		for _, items := range pending {
			for _, item := range items {
				if !saved.FailedFiles[item.SourceMessageID] {
					continue
				}
				summary.Errors++
				summary.Failures = append(summary.Failures, encodePath(item.ErrorMessage))
			}
		}
		summary.HardErrors = summary.Errors > 0
		slices.Sort(summary.Failures)
	}
	defer func() {
		if retErr != nil {
			finalize()
			if retSummary == nil {
				retSummary = summary
			}
		}
	}()

	// A fatal return must not leave the run stuck as 'running'; intentional
	// cancellation keeps 'running' so the checkpoint stays resumable.
	failSync := func(msg string) {
		if fsErr := st.FailSync(syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}
	unresolved, err := listDirectoryFailures(ownershipCtx, st, source.ID, layout.sourceType)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("list unresolved directory messages: %w", err)
	}
	for _, item := range unresolved {
		key := directoryFileKey(layout.sourceType, item.SourceMessageID)
		pending[key] = append(pending[key], item)
	}
	if discoveryErr != nil && !summary.WasResumed && !hasFailureUnderRoot(absRoot, unresolved) {
		failSync(discoveryErr.Error())
		return nil, fmt.Errorf("discover directory mailboxes: %w", discoveryErr)
	}
	moved, err := movedDirectoryFailures(ownershipCtx, st, absRoot, layout.sourceType, unresolved)
	if err != nil {
		failSync(err.Error())
		return nil, err
	}
	recordItem := func(filename, phase, status, kind, message string) error {
		return st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: encodePath(filename), Phase: phase,
			Status: status, ErrorKind: kind, ErrorMessage: encodePath(message),
		})
	}
	var carried []store.SyncRunItem
	for path := range saved.FailedFiles {
		key := directoryFileKey(layout.sourceType, path)
		if slices.ContainsFunc(pending[key], func(item store.SyncRunItem) bool { return item.SourceMessageID == path }) {
			continue
		}
		failure := path + ": original error unavailable"
		item := store.SyncRunItem{SourceMessageID: path, ErrorMessage: failure}
		pending[key] = append(pending[key], item)
		carried = append(carried, item)
	}
	for _, item := range carried {
		if err := recordItem(item.SourceMessageID, "fetch", store.SyncRunItemStatusError, "directory_read_error", item.ErrorMessage); err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("record saved directory failure: %w", err)
		}
	}

	resolveAliases := func(filename, kind string) error {
		key := directoryFileKey(layout.sourceType, filename)
		remaining := pending[key][:0]
		for _, item := range pending[key] {
			_, err := os.Lstat(item.SourceMessageID)
			if item.SourceMessageID != filename && !errors.Is(err, fs.ErrNotExist) {
				remaining = append(remaining, item)
				continue
			}
			if kind != "renamed" || item.SourceMessageID != filename {
				if err := recordItem(item.SourceMessageID, "fetch", store.SyncRunItemStatusResolved, kind, kind); err != nil {
					return err
				}
			}
			delete(saved.FailedFiles, item.SourceMessageID)
		}
		if len(remaining) == 0 {
			delete(pending, key)
		} else {
			pending[key] = remaining
		}
		return nil
	}
	rememberFailure := func(filename, phase, kind, failure string) error {
		key := directoryFileKey(layout.sourceType, filename)
		if err := resolveAliases(filename, "renamed"); err != nil {
			return err
		}
		pending[key] = append(pending[key], store.SyncRunItem{SourceMessageID: filename, ErrorMessage: failure})
		saved.FailedFiles[filename] = true
		return recordItem(filename, phase, store.SyncRunItemStatusError, kind, failure)
	}
	lastBox := 0
	lastPath := ""
	if len(mailboxes) > 0 {
		lastPath = mailboxes[0].Path
	}
	lastFile := ""
	if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save initial directory checkpoint: %w", err)
	}

	checkpointBlocked := false
	flagLabelIDs := make(map[string]int64)
	for boxIndex, mailbox := range mailboxes {
		labelID, err := st.EnsureLabel(ownershipCtx, source.ID, mailbox.Label, mailbox.Label, "user")
		if err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("ensure directory label %q: %w", mailbox.Label, err)
		}

		for _, filename := range mailbox.Files {
			if err := ctx.Err(); err != nil {
				break
			}
			checkpoint.MessagesProcessed++
			summary.MessagesProcessed++
			raw, err := layout.read(filename, opts.MaxMessageBytes)
			if err != nil {
				failure := directoryReadFailure(filename, err)
				if recordErr := rememberFailure(filename, "fetch", "directory_read_error", failure); recordErr != nil {
					failSync(recordErr.Error())
					return nil, fmt.Errorf("record directory read failure: %w", recordErr)
				}
				checkpointBlocked = true
				if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("save failed directory message: %w", err)
				}
				log.Warn("failed to read directory message", "file", filename, "error", err)
				continue
			}

			labelIDs := []int64{labelID}
			if layout.labels != nil {
				for _, label := range layout.labels(filename) {
					id, ok := flagLabelIDs[label]
					if !ok {
						id, err = st.EnsureLabel(ctx, source.ID, label, label, "system")
						if err != nil {
							failSync(err.Error())
							return nil, fmt.Errorf("ensure message flag label: %w", err)
						}
						flagLabelIDs[label] = id
					}
					// A folder named like a flag (for example TRASH) shares
					// the flag's label row; listing it twice would violate
					// the message_labels primary key.
					if id != labelID {
						labelIDs = append(labelIDs, id)
					}
				}
			}
			hash := sha256.Sum256(raw)
			rawHash := hex.EncodeToString(hash[:])
			sourceMessageID := layout.sourceType + "-" + rawHash
			existing, err := st.MessageExistsWithRawBatchContext(ctx, source.ID, []string{sourceMessageID})
			if err != nil {
				failSync(err.Error())
				return nil, fmt.Errorf("check existing directory message: %w", err)
			}
			if messageID, ok := existing[sourceMessageID]; ok {
				if err := st.AddMessageLabels(ctx, messageID, labelIDs); err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("add directory label to existing message: %w", err)
				}
				summary.MessagesSkipped++
			} else {
				existingAny, err := st.MessageExistsBatchContext(ctx, source.ID, []string{sourceMessageID})
				if err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("check directory message metadata: %w", err)
				}
				_, updating := existingAny[sourceMessageID]
				if err := ingestFn(
					ctx, st, source.ID, opts.Identifier, opts.AttachmentsDir,
					labelIDs, sourceMessageID, rawHash, raw, time.Time{}, log,
				); err != nil {
					if ctx.Err() != nil {
						break
					}
					failure := fmt.Sprintf("%s: %v", filename, err)
					if recordErr := rememberFailure(filename, "ingest", "directory_ingest_error", failure); recordErr != nil {
						failSync(recordErr.Error())
						return nil, fmt.Errorf("record directory ingest failure: %w", recordErr)
					}
					checkpointBlocked = true
					if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
						failSync(err.Error())
						return nil, fmt.Errorf("save failed directory message: %w", err)
					}
					log.Warn("failed to ingest directory message", "file", filename, "error", err)
					continue
				}
				if updating {
					checkpoint.MessagesUpdated++
					summary.MessagesUpdated++
				} else {
					checkpoint.MessagesAdded++
					summary.MessagesAdded++
				}
			}

			if err := resolveAliases(filename, "acquired"); err != nil {
				failSync(err.Error())
				return nil, fmt.Errorf("resolve directory message failure: %w", err)
			}
			for _, old := range moved[directoryFileKey(layout.sourceType, filename)] {
				if err := resolveAliases(old, "acquired"); err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("resolve moved directory message: %w", err)
				}
			}
			if !checkpointBlocked {
				lastBox = boxIndex
				lastPath = mailbox.Path
				lastFile = filename
				if checkpoint.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
						failSync(err.Error())
						return nil, fmt.Errorf("save directory checkpoint: %w", err)
					}
				}
			}
		}
		if ctx.Err() != nil {
			break
		}
		summary.MailboxesImported++
	}

	if ctx.Err() == nil {
		if err := resolveMissingDirectoryFiles(absRoot, layout.sourceType, mailboxes, pending, saved.FailedFiles, recordItem); err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("resolve missing directory message: %w", err)
		}
	}
	finalize()
	if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save final directory checkpoint: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	return finishRawDirectory(st, syncID, summary)
}

func hasFailureUnderRoot(root string, items []store.SyncRunItem) bool {
	for _, item := range items {
		rel, err := filepath.Rel(root, item.SourceMessageID)
		if err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func movedDirectoryFailures(ctx context.Context, st *store.Store, root, format string, items []store.SyncRunItem) (map[string][]string, error) {
	moved := make(map[string][]string)
	roots := make(map[int64]string)
	for _, item := range items {
		oldRoot, ok := roots[item.SyncRunID]
		if !ok {
			cursor, err := st.SyncRunCheckpointContext(ctx, item.SyncRunID)
			if err != nil {
				return nil, err
			}
			var checkpoint emlCheckpoint
			if cursor != "" {
				if err := json.Unmarshal([]byte(cursor), &checkpoint); err != nil {
					return nil, fmt.Errorf("decode directory checkpoint: %w", err)
				}
			}
			oldRoot = checkpoint.RootDir
			roots[item.SyncRunID] = oldRoot
		}
		if oldRoot == "" || oldRoot == root {
			continue
		}
		if _, err := os.Lstat(oldRoot); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		rel, err := filepath.Rel(oldRoot, item.SourceMessageID)
		if err == nil && filepath.IsLocal(rel) {
			key := directoryFileKey(format, filepath.Join(root, rel))
			moved[key] = append(moved[key], item.SourceMessageID)
		}
	}
	return moved, nil
}

func directoryReadFailure(filename string, err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Path == filename {
		return fmt.Sprintf("%s: %s: %v", filename, pathErr.Op, pathErr.Err)
	}
	return fmt.Sprintf("%s: %v", filename, err)
}

func resolveMissingDirectoryFiles(root, format string, mailboxes []directoryMailbox, pending map[string][]store.SyncRunItem, failedFiles map[string]bool, record func(string, string, string, string, string) error) error {
	discovered := make(map[string]bool)
	for _, mailbox := range mailboxes {
		for _, filename := range mailbox.Files {
			discovered[directoryFileKey(format, filename)] = true
		}
	}
	for key, items := range pending {
		if discovered[key] {
			continue
		}
		remaining := items[:0]
		for _, item := range items {
			rel, err := filepath.Rel(root, item.SourceMessageID)
			if err == nil && filepath.IsLocal(rel) {
				_, err = os.Lstat(item.SourceMessageID)
				if errors.Is(err, fs.ErrNotExist) {
					if err := record(item.SourceMessageID, "fetch", store.SyncRunItemStatusResolved, "source_gone", "source_gone"); err != nil {
						return err
					}
					delete(failedFiles, item.SourceMessageID)
					continue
				}
			}
			remaining = append(remaining, item)
		}
		if len(remaining) == 0 {
			delete(pending, key)
		} else {
			pending[key] = remaining
		}
	}
	return nil
}

func directoryFileKey(format, path string) string {
	if format != "maildir" {
		return path
	}
	dir := filepath.Dir(path)
	if base := filepath.Base(dir); base != "new" && base != "cur" {
		return path
	}
	name, _, _ := maildir.SplitInfo(filepath.Base(path))
	return filepath.Join(filepath.Dir(dir), name)
}

func finishRawDirectory(st *store.Store, syncID int64, summary *EMLImportSummary) (*EMLImportSummary, error) {
	if summary.HardErrors {
		if err := st.FailSync(syncID, fmt.Sprintf("completed with %d errors", summary.Errors)); err != nil {
			return nil, fmt.Errorf("fail directory import: %w", err)
		}
		return summary, nil
	}
	if err := st.CompleteSync(syncID, fmt.Sprintf("mailboxes:%d messages:%d", summary.MailboxesImported, summary.MessagesAdded)); err != nil {
		return nil, fmt.Errorf("complete directory import: %w", err)
	}
	return summary, nil
}

func readEMLFile(path string, maxBytes int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("message exceeds %d-byte limit", maxBytes)
	}
	return raw, nil
}

func saveEMLCheckpoint(
	st *store.Store,
	syncID int64,
	root string,
	mailboxIndex int,
	mailboxPath string,
	lastFile string,
	failedFiles map[string]bool,
	checkpoint *store.Checkpoint,
) error {
	checkpoint.ErrorsCount = int64(len(failedFiles))
	cursor, err := json.Marshal(emlCheckpoint{
		RootDir: root, MailboxIndex: mailboxIndex,
		MailboxPath: mailboxPath, LastFile: lastFile, FailedFiles: failedFiles,
	}, json.Deterministic(true))
	if err != nil {
		return err
	}
	checkpoint.PageToken = string(cursor)
	return st.UpdateSyncCheckpoint(syncID, checkpoint)
}
