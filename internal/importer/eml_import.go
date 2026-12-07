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
	// A missing root can still settle the failures recorded under it.
	if err != nil && !errors.Is(err, eml.ErrNoMailboxes) && !errors.Is(err, maildir.ErrNoMailboxes) && !errors.Is(err, fs.ErrNotExist) {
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
	// A file under this root that an earlier run failed stays unresolved
	// until an import of this root stores it or finds it gone. pending maps
	// each such file to its failure kind.
	unresolved, err := st.ListUnresolvedSyncItemErrors(ownershipCtx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("list unresolved directory messages: %w", err)
	}
	pending := make(map[string]string)
	// While an archived message under this root misses attachments or
	// images, every archived message is imported again, so a mail client
	// renaming the file can't hide the gap.
	retryArchived := false
	for _, item := range unresolved {
		rel, err := filepath.Rel(absRoot, item.SourceMessageID)
		if err == nil && filepath.IsAbs(item.SourceMessageID) && filepath.IsLocal(rel) && strings.HasPrefix(item.ErrorKind, "directory_") {
			pending[item.SourceMessageID] = item.ErrorKind
			retryArchived = retryArchived || missingContentKinds[item.ErrorKind]
		}
	}
	imagesOwed, err := owedImages(ownershipCtx, st, source.ID, opts.RemoteImages)
	if err != nil {
		return nil, err
	}
	// A root with no mail left can still settle its earlier failures.
	if discoveryErr != nil && !summary.WasResumed && len(pending) == 0 {
		return nil, fmt.Errorf("discover directory mailboxes: %w", discoveryErr)
	}
	rederive.Heal(ctx, slog.Default(), st, source)
	syncID, err = execution.StartSyncContext(ownershipCtx, "import-"+layout.sourceType, "")
	if err != nil {
		return nil, fmt.Errorf("start directory import: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)

	// A fatal return must not leave the run stuck as 'running'; intentional
	// cancellation keeps 'running' so the checkpoint stays resumable.
	failSync := func(msg string) {
		if fsErr := st.FailSync(syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}

	if saved.FailedFiles == nil {
		saved.FailedFiles = make(map[string]bool)
	}
	recordFile := func(filename, status, kind string) error {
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
				saved.FailedFiles[filename] = true
				kind := "directory_read_error"
				if errors.Is(err, errMessageTooLarge) {
					kind = "directory_too_large"
				}
				if err := recordFile(filename, store.SyncRunItemStatusError, kind); err != nil {
					return nil, err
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
			if messageID, ok := existing[sourceMessageID]; ok && pending[filename] == "" && !retryArchived {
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
				if ok {
					// A retry keeps the labels the archived message already has.
					current, err := st.MessageLabelIDsContext(ctx, messageID)
					if err != nil {
						failSync(err.Error())
						return nil, fmt.Errorf("load directory message labels: %w", err)
					}
					labelIDs = slices.Concat(current, store.MissingLabelIDs(current, labelIDs))
				}
				if err := ingestFn(
					ctx, st, source.ID, opts.Identifier, opts.AttachmentsDir,
					labelIDs, sourceMessageID, rawHash, raw, time.Time{}, log,
				); err != nil {
					saved.FailedFiles[filename] = true
					if err := recordFile(filename, store.SyncRunItemStatusError, importErrorKind("directory", err)); err != nil {
						return nil, err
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

			delete(saved.FailedFiles, filename)
			if pending[filename] != "" && !imagesOwed[filename] {
				if err := recordFile(filename, store.SyncRunItemStatusResolved, ""); err != nil {
					return nil, err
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

	// A failed file that is gone no longer counts as an error. Its renamed
	// copy, if any, was imported again above and recorded its own outcome,
	// unless image archiving is off and the copy still lacks its images.
	for filename := range saved.FailedFiles {
		if pending[filename] == "" {
			pending[filename] = "directory_failed"
		}
	}
	for filename := range pending {
		if imagesOwed[filename] {
			continue
		}
		if _, err := os.Lstat(filename); errors.Is(err, fs.ErrNotExist) && ctx.Err() == nil {
			delete(saved.FailedFiles, filename)
			if err := recordFile(filename, store.SyncRunItemStatusResolved, ""); err != nil {
				return nil, err
			}
		}
	}
	summary.Duration = time.Since(started)
	summary.Errors = int64(len(saved.FailedFiles))
	summary.HardErrors = summary.Errors > 0
	if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, saved.FailedFiles, &checkpoint); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save final directory checkpoint: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	return finishRawDirectory(st, syncID, summary)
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

var errMessageTooLarge = errors.New("message exceeds the size limit")

// missingContentKinds name failures where the message is archived without all its content.
var missingContentKinds = map[string]bool{"directory_attachment": true, "directory_remote_image": true}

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
		return nil, fmt.Errorf("%w: %d-byte limit", errMessageTooLarge, maxBytes)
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
