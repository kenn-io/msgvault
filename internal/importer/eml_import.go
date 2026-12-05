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
	"sort"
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
	NotImported       []DirectoryImportFailure
}

type DirectoryImportFailure struct {
	Path  string
	Cause string
}

type emlCheckpoint struct {
	RootDir      string `json:"root_dir"`
	MailboxIndex int    `json:"mailbox_index"`
	MailboxPath  string `json:"mailbox_path,omitempty"`
	LastFile     string `json:"last_file,omitempty"`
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
		if _, rootErr := os.Stat(root); !errors.Is(err, fs.ErrNotExist) || !errors.Is(rootErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("discover directory mailboxes: %w", err)
		}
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
	unresolved, err := st.ListUnresolvedDirectoryItemErrors(ownershipCtx, source.ID, "import-"+layout.sourceType)
	if err != nil {
		return nil, fmt.Errorf("list unresolved directory messages: %w", err)
	}
	pending := make(map[string]string)
	for _, item := range unresolved {
		if rel, err := filepath.Rel(absRoot, item.SourceMessageID); err == nil && filepath.IsLocal(rel) {
			pending[item.SourceMessageID] = item.ErrorKind
		}
	}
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
	recordItem := func(filename, phase, status, kind, message string) error {
		return st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: filename, Phase: phase,
			Status: status, ErrorKind: kind, ErrorMessage: message,
		})
	}
	resolveFailure := func(filename, kind string) error {
		if _, ok := pending[filename]; !ok {
			return nil
		}
		if err := recordItem(filename, "fetch", store.SyncRunItemStatusResolved, kind, kind); err != nil {
			return err
		}
		delete(pending, filename)
		return nil
	}
	rememberFailure := func(filename, phase, kind, failure string) error {
		pending[filename] = kind
		return recordItem(filename, phase, store.SyncRunItemStatusError, kind, failure)
	}
	lookupFailure := func(filename, operation string, cause error) error {
		failure := fmt.Errorf("%s %q: %w", operation, filename, cause)
		if err := rememberFailure(filename, "ingest", "directory_ingest_error", failure.Error()); err != nil {
			failSync(err.Error())
			return fmt.Errorf("record directory lookup failure: %w", err)
		}
		failSync(failure.Error())
		return failure
	}
	lastBox := 0
	lastPath := ""
	if len(mailboxes) > 0 {
		lastPath = mailboxes[0].Path
	}
	lastFile := ""
	if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, int64(len(pending)), &checkpoint); err != nil {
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
				failure := fmt.Sprintf("%s: %v", filename, err)
				kind := "directory_read_error"
				if errors.Is(err, errDirectoryMessageTooLarge) {
					kind = "directory_too_large"
				}
				if recordErr := rememberFailure(filename, "fetch", kind, failure); recordErr != nil {
					failSync(recordErr.Error())
					return nil, fmt.Errorf("record directory read failure: %w", recordErr)
				}
				checkpointBlocked = true
				if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, int64(len(pending)), &checkpoint); err != nil {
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
				if ctx.Err() != nil {
					break
				}
				return nil, lookupFailure(filename, "check existing directory message", err)
			}
			if messageID, ok := existing[sourceMessageID]; ok && pending[filename] == "" {
				if err := st.AddMessageLabels(ctx, messageID, labelIDs); err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("add directory label to existing message: %w", err)
				}
				summary.MessagesSkipped++
			} else {
				existingAny, err := st.MessageExistsBatchContext(ctx, source.ID, []string{sourceMessageID})
				if err != nil {
					if ctx.Err() != nil {
						break
					}
					return nil, lookupFailure(filename, "check directory message metadata", err)
				}
				messageID, updating := existingAny[sourceMessageID]
				if updating && pending[filename] != "" {
					archivedLabels, err := st.MessageLabelIDsContext(ctx, messageID)
					if err != nil {
						if ctx.Err() != nil {
							break
						}
						return nil, lookupFailure(filename, "load existing directory labels", err)
					}
					labelIDs = append(labelIDs, store.MissingLabelIDs(labelIDs, archivedLabels)...)
				}
				if err := ingestFn(
					ctx, st, source.ID, opts.Identifier, opts.AttachmentsDir,
					labelIDs, sourceMessageID, rawHash, raw, time.Time{}, log,
				); err != nil {
					if ctx.Err() != nil {
						if recordErr := rememberFailure(filename, "ingest", "directory_ingest_error", "ingestion interrupted"); recordErr != nil {
							return nil, fmt.Errorf("record interrupted directory ingestion: %w", recordErr)
						}
						break
					}
					failure := fmt.Sprintf("%s: %v", filename, err)
					if recordErr := rememberFailure(filename, "ingest", store.SyncItemErrorKind("directory_ingest_error", err), failure); recordErr != nil {
						failSync(recordErr.Error())
						return nil, fmt.Errorf("record directory ingest failure: %w", recordErr)
					}
					checkpointBlocked = true
					if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, int64(len(pending)), &checkpoint); err != nil {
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

			if err := resolveFailure(filename, "acquired"); err != nil {
				failSync(err.Error())
				return nil, fmt.Errorf("resolve directory message failure: %w", err)
			}
			if !checkpointBlocked {
				lastBox = boxIndex
				lastPath = mailbox.Path
				lastFile = filename
				if checkpoint.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, int64(len(pending)), &checkpoint); err != nil {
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
		for path := range pending {
			rel, err := filepath.Rel(absRoot, path)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				if err := resolveFailure(path, "source_gone"); err != nil {
					failSync(err.Error())
					return nil, fmt.Errorf("resolve missing directory message: %w", err)
				}
			}
		}
	}
	summary.Duration = time.Since(started)
	summary.Errors = int64(len(pending))
	summary.HardErrors = summary.Errors > 0
	for path, kind := range pending {
		cause := "couldn't save message"
		switch kind {
		case "directory_read_error":
			cause = "couldn't read file"
		case "directory_too_large":
			cause = "message exceeds the import size limit"
		case "directory_ingest_error:disk_full":
			cause = "disk full"
		case "directory_ingest_error:permission":
			cause = "permission denied"
		}
		summary.NotImported = append(summary.NotImported, DirectoryImportFailure{Path: path, Cause: cause})
	}
	sort.Slice(summary.NotImported, func(i, j int) bool { return summary.NotImported[i].Path < summary.NotImported[j].Path })
	if len(summary.NotImported) > 3 {
		summary.NotImported = summary.NotImported[:3]
	}
	if err := saveEMLCheckpoint(st, syncID, absRoot, lastBox, lastPath, lastFile, int64(len(pending)), &checkpoint); err != nil {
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

var errDirectoryMessageTooLarge = errors.New("message exceeds maximum size")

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
		return nil, fmt.Errorf("%w: %d-byte limit", errDirectoryMessageTooLarge, maxBytes)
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
	errorsCount int64,
	checkpoint *store.Checkpoint,
) error {
	checkpoint.ErrorsCount = errorsCount
	cursor, err := json.Marshal(emlCheckpoint{
		RootDir: root, MailboxIndex: mailboxIndex,
		MailboxPath: mailboxPath, LastFile: lastFile,
	}, json.Deterministic(true))
	if err != nil {
		return err
	}
	checkpoint.PageToken = string(cursor)
	return st.UpdateSyncCheckpoint(syncID, checkpoint)
}
