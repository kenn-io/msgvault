package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
}

type emlCheckpoint struct {
	RootDir      string          `json:"root_dir"`
	MailboxIndex int             `json:"mailbox_index"`
	MailboxPath  string          `json:"mailbox_path,omitempty"`
	LastFile     string          `json:"last_file,omitempty"`
	FailedFiles  map[string]bool `json:"failed_files,omitempty"`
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
	read       func(string, int64) ([]byte, bool, error)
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
		ingestFn = strictRawMessageIngester(opts.RemoteImages, opts.RelayedSenders)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	started := time.Now()
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve directory root: %w", err)
	}
	// Absolute file paths name failures in Sources.
	mailboxes, err := layout.discover(absRoot)
	discoveryErr := err
	if err != nil && !errors.Is(err, eml.ErrNoMailboxes) && !errors.Is(err, maildir.ErrNoMailboxes) {
		return nil, fmt.Errorf("discover directory mailboxes: %w", err)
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
		source, err = st.GetOrCreateSourceContext(ownershipCtx, opts.SourceType, opts.Identifier)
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
	if discoveryErr != nil && !summary.WasResumed {
		return nil, fmt.Errorf("discover directory mailboxes: %w", discoveryErr)
	}
	// A file under this root that an earlier run failed stays unresolved
	// until an import reads and stores it cleanly. pending maps each such
	// file to its failure kind.
	unresolved, err := st.ListUnresolvedSyncItemErrors(ownershipCtx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("list unresolved directory messages: %w", err)
	}
	pending := make(map[string]string)
	for _, item := range unresolved {
		rel, err := filepath.Rel(absRoot, item.SourceMessageID)
		if err == nil && filepath.IsAbs(item.SourceMessageID) && filepath.IsLocal(rel) && strings.HasPrefix(item.ErrorKind, "directory_") {
			pending[item.SourceMessageID] = item.ErrorKind
		}
	}
	rederive.Heal(ctx, log, st, source)
	syncID, err = execution.StartSyncContext(ownershipCtx, "import-"+layout.sourceType, "")
	if err != nil {
		return nil, fmt.Errorf("start directory import: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)

	// A fatal return must not leave the run stuck as 'running'; intentional
	// cancellation keeps 'running' so the checkpoint stays resumable.
	failSync := func(msg string) {
		if fsErr := st.FailSyncContext(context.WithoutCancel(ctx), syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}

	if saved.FailedFiles == nil {
		saved.FailedFiles = make(map[string]bool)
	}
	recordFile := func(filename, status, kind string) error {
		if status == store.SyncRunItemStatusError {
			kind = failureKind(kind, pending[filename])
		}
		delete(pending, filename)
		if err := st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: filename, Phase: "ingest", Status: status, ErrorKind: kind}); err != nil {
			failSync(err.Error())
			return fmt.Errorf("record directory message outcome: %w", err)
		}
		return nil
	}
	lastBox := 0
	lastPath := ""
	if len(mailboxes) > 0 {
		lastPath = mailboxes[0].Path
	}
	lastFile := ""
	if err := saveEMLCheckpoint(ctx, st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save initial directory checkpoint: %w", err)
	}

	checkpointBlocked := false
	failFile := func(filename, kind, msg string) error {
		saved.FailedFiles[filename] = true
		if err := recordFile(filename, store.SyncRunItemStatusError, kind); err != nil {
			return err
		}
		checkpointBlocked = true
		if err := saveEMLCheckpoint(ctx, st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
			failSync(err.Error())
			return fmt.Errorf("%s: %w", msg, err)
		}
		return nil
	}
	saver := &directorySaver{
		st: st, opts: opts, ingest: ingestFn, log: log, sourceID: source.ID,
		sourceType: layout.sourceType, pending: pending, record: recordFile, failSync: failSync,
	}
	flagLabelIDs := make(map[string]int64)
	for boxIndex, mailbox := range mailboxes {
		labelID, err := st.EnsureLabel(ownershipCtx, source.ID, mailbox.Label, mailbox.Label, "user")
		if err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("ensure directory label %q: %w", mailbox.Label, err)
		}

		labelsFor := func(filename string) ([]int64, error) {
			var err error
			labelIDs := []int64{labelID}
			if layout.labels != nil {
				for _, label := range layout.labels(filename) {
					id, ok := flagLabelIDs[label]
					if !ok {
						id, err = st.EnsureLabel(ctx, source.ID, label, label, "system")
						if err != nil {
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
			return labelIDs, nil
		}
		var group []directoryFile
		for index, filename := range mailbox.Files {
			if len(group) == 0 {
				if ctx.Err() != nil {
					break
				}
				group = saver.readGroup(ctx, mailbox.Files[index:], layout, labelsFor)
			}
			if !group[0].committed && ctx.Err() != nil {
				break
			}
			file := group[0]
			group = group[1:]
			checkpoint.MessagesProcessed++
			summary.MessagesProcessed++
			if err := file.readErr; err != nil {
				kind := "directory_read_error"
				if errors.Is(err, errMessageTooLarge) {
					kind = "directory_too_large"
				}
				if err := failFile(filename, kind, "save failed directory message"); err != nil {
					return nil, err
				}
				log.Warn("failed to read directory message", "file", filename, "error", err)
				continue
			}

			var outcome directoryOutcome
			var fileErr error
			if !file.committed {
				if file.labelErr != nil {
					failSync(file.labelErr.Error())
					return nil, file.labelErr
				}
				outcome, fileErr, err = saver.save(ctx, filename, file.raw, file.transformed, file.labels)
			}
			if err != nil {
				return nil, err
			}
			if fileErr != nil {
				if err := failFile(filename, importErrorKind("directory", fileErr), "save failed directory message"); err != nil {
					return nil, err
				}
				log.Warn("failed to ingest directory message", "file", filename, "error", fileErr)
				continue
			}
			switch outcome {
			case directorySkipped:
				summary.MessagesSkipped++
			case directoryUpdated:
				checkpoint.MessagesUpdated++
				summary.MessagesUpdated++
			default:
				checkpoint.MessagesAdded++
				summary.MessagesAdded++
			}

			delete(saved.FailedFiles, filename)
			if kind := pending[filename]; kind != "" && settlesOnRetry(kind, opts.RemoteImages, opts.AttachmentsDir) {
				if err := recordFile(filename, store.SyncRunItemStatusResolved, ""); err != nil {
					return nil, err
				}
			}
			if !checkpointBlocked {
				lastBox = boxIndex
				lastPath = mailbox.Path
				lastFile = filename
				if checkpoint.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveEMLCheckpoint(ctx, st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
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

	summary.Duration = time.Since(started)
	summary.Errors = int64(len(saved.FailedFiles))
	summary.HardErrors = summary.Errors > 0
	if err := saveEMLCheckpoint(ctx, st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save final directory checkpoint: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	return finishRawDirectory(ctx, st, syncID, summary)
}

type directoryOutcome int

const (
	directoryAdded directoryOutcome = iota
	directoryUpdated
	directorySkipped
)

// directorySaver stores one directory file's message. A "<file>#saving"
// marker, recorded before the save and resolved after it, lets a later
// run repair a message an interruption left without its attachments.
type directorySaver struct {
	st         *store.Store
	opts       EMLImportOptions
	ingest     func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error
	log        *slog.Logger
	sourceID   int64
	sourceType string
	pending    map[string]string
	record     func(id, status, kind string) error
	failSync   func(string)
}

type directoryFile struct {
	committed         bool
	transformed       bool
	raw               []byte
	labels            []int64
	readErr, labelErr error
}

// directorySourceMessageID computes the source_message_id and rawHash for a
// directory file. Transformed files (such as decompressed Dovecot Maildir
// messages) use a domain-separated hash so mark-missing does not assume the
// stored MIME matches the on-disk file byte-for-byte.
func directorySourceMessageID(sourceType string, raw []byte, transformed bool) (string, string) {
	sum := sha256.Sum256(raw)
	rawHash := hex.EncodeToString(sum[:])
	if !transformed {
		return sourceType + "-" + rawHash, rawHash
	}
	h := sha256.New()
	_, _ = h.Write([]byte("maildir-decompressed:"))
	_, _ = h.Write(raw)
	return sourceType + "-" + hex.EncodeToString(h.Sum(nil)), rawHash
}

// readGroup keeps the input for individual retries if a batch fails.
// Existing messages and interrupted files use the original repair path.
func (d *directorySaver) readGroup(ctx context.Context, names []string, layout rawDirectoryLayout, labelsFor func(string) ([]int64, error)) []directoryFile {
	n := min(len(names), mailBatchSize, d.opts.CheckpointInterval)
	if d.opts.IngestFunc != nil || d.opts.RemoteImages != nil {
		n = 1
	}
	var files []directoryFile
	var batch []*store.MessagePersistData
	seen := make(map[string]bool)
	for i, size := 0, 0; i < n && size < mailBatchBytes; i++ {
		name := names[i]
		var file directoryFile
		file.raw, file.transformed, file.readErr = layout.read(name, d.opts.MaxMessageBytes)
		if file.readErr == nil {
			file.labels, file.labelErr = labelsFor(name)
		}
		files = append(files, file)
		if file.readErr != nil || file.labelErr != nil || ctx.Err() != nil || d.pending[name] != "" || d.pending[name+"#saving"] != "" || n == 1 {
			break
		}
		id, rawHash := directorySourceMessageID(d.sourceType, file.raw, file.transformed)
		existing, err := d.st.MessageExistsBatchContext(ctx, d.sourceID, []string{id})
		if _, archived := existing[id]; err != nil || archived || seen[id] {
			break
		}
		size += len(file.raw)
		seen[id] = true
		data, err := prepareMailSnapshot(ctx, d.st, d.sourceID, d.opts.Identifier, d.opts.AttachmentsDir, file.labels, id, rawHash, file.raw, time.Time{}, d.log, "", d.opts.RelayedSenders)
		if err != nil {
			break
		}
		batch = append(batch, data)
	}
	if len(batch) > 0 {
		if _, err := d.st.PersistMessagesContext(ctx, batch); err == nil {
			for i := range batch {
				files[i].committed = true
			}
		} else if ctx.Err() == nil {
			d.log.Warn("failed to save directory batch; retrying individually", "error", err)
		}
	}
	return files
}

// save returns a failure of this file as fileErr and a fatal one as err.
func (d *directorySaver) save(ctx context.Context, filename string, raw []byte, transformed bool, labelIDs []int64) (outcome directoryOutcome, fileErr, err error) {
	sourceMessageID, rawHash := directorySourceMessageID(d.sourceType, raw, transformed)
	fatal := func(what string, err error) (directoryOutcome, error, error) {
		d.failSync(err.Error())
		return outcome, nil, fmt.Errorf("%s: %w", what, err)
	}
	existing, err := d.st.MessageExistsWithRawBatchContext(ctx, d.sourceID, []string{sourceMessageID})
	if err != nil {
		return fatal("check existing directory message", err)
	}
	messageID, ok := existing[sourceMessageID]
	markerID := filename + "#saving"
	previous, hasMarker := d.pending[markerID]
	repair := ok && hasMarker
	if ok && d.pending[filename] == "" && !repair {
		if err := d.st.AddMessageLabels(ctx, messageID, labelIDs); err != nil {
			return fatal("add directory label to existing message", err)
		}
		return directorySkipped, nil, nil
	}
	existingAny, err := d.st.MessageExistsBatchContext(ctx, d.sourceID, []string{sourceMessageID})
	if err != nil {
		return fatal("check directory message metadata", err)
	}
	if _, updating := existingAny[sourceMessageID]; updating {
		outcome = directoryUpdated
	}
	if ok && !repair {
		// A retry keeps the labels the archived message already has.
		current, err := d.st.MessageLabelIDsContext(ctx, messageID)
		if err != nil {
			return fatal("load directory message labels", err)
		}
		labelIDs = slices.Concat(current, store.MissingLabelIDs(current, labelIDs))
	}
	kind := "directory_ingest_error"
	if d.opts.AttachmentsDir != "" {
		kind += "+attachment"
		if d.opts.RemoteImages != nil {
			kind += "+remote_image"
		}
	}
	markSaving := !ok || repair
	if markSaving {
		if err := d.record(markerID, store.SyncRunItemStatusError, failureKind(kind, previous)); err != nil {
			return outcome, nil, err
		}
	}
	if repair {
		fileErr = repairSavedMessage(ctx, d.st, d.sourceID, d.opts.AttachmentsDir, messageID, raw, d.log, d.opts.RemoteImages)
		if fileErr == nil {
			fileErr = d.st.AddMessageLabels(ctx, messageID, labelIDs)
		}
	} else {
		fileErr = d.ingest(ctx, d.st, d.sourceID, d.opts.Identifier, d.opts.AttachmentsDir, labelIDs, sourceMessageID, rawHash, raw, time.Time{}, d.log)
	}
	if fileErr != nil {
		return outcome, fileErr, nil
	}
	if markSaving && settlesOnRetry(failureKind(kind, previous), d.opts.RemoteImages, d.opts.AttachmentsDir) {
		if err := d.record(markerID, store.SyncRunItemStatusResolved, ""); err != nil {
			return outcome, nil, err
		}
	}
	return outcome, nil, nil
}

func finishRawDirectory(ctx context.Context, st *store.Store, syncID int64, summary *EMLImportSummary) (*EMLImportSummary, error) {
	if summary.HardErrors {
		if err := st.FailSyncContext(context.WithoutCancel(ctx), syncID, fmt.Sprintf("completed with %d errors", summary.Errors)); err != nil {
			return nil, fmt.Errorf("fail directory import: %w", err)
		}
		return summary, nil
	}
	if err := st.CompleteSyncContext(context.WithoutCancel(ctx), syncID, fmt.Sprintf("mailboxes:%d messages:%d", summary.MailboxesImported, summary.MessagesAdded)); err != nil {
		return nil, fmt.Errorf("complete directory import: %w", err)
	}
	return summary, nil
}

var errMessageTooLarge = errors.New("message exceeds the size limit")

func readEMLFile(path string, maxBytes int64) ([]byte, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	raw, err := readBoundedRawMessage(file, maxBytes)
	return raw, false, err
}

func readBoundedRawMessage(r io.Reader, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%w: %d-byte limit", errMessageTooLarge, maxBytes)
	}
	return raw, nil
}

func saveEMLCheckpoint(
	ctx context.Context, st *store.Store,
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
	return st.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, checkpoint)
}
