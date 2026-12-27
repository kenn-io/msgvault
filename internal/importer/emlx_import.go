package importer

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/emlx"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// EmlxImportOptions configures an Apple Mail .emlx directory import.
type EmlxImportOptions struct {
	// SourceType is the sources.source_type value.
	// Defaults to "apple-mail".
	SourceType string

	// Identifier is the sources.identifier (e.g. "you@gmail.com").
	Identifier string

	// NoResume ignores run progress; completed occurrence receipts remain usable.
	NoResume bool

	// FullReconcile invalidates this root before discovery and forces completion.
	FullReconcile bool

	// CheckpointInterval controls how often (in messages) to persist
	// progress. Defaults to 200.
	CheckpointInterval int

	// AttachmentsDir controls where attachments are written.
	// Empty means no disk storage.
	AttachmentsDir string
	// RemoteImages is nil unless remote image archiving was explicitly enabled.
	RemoteImages   *remoteimage.Fetcher
	RelayedSenders []mime.RelayedSenderRule

	// MaxMessageBytes limits the maximum .emlx file size to read.
	// Defaults to 128 MiB.
	MaxMessageBytes int64

	// IngestFunc overrides message ingestion (for tests). If nil,
	// the default IngestRawMessage is used.
	IngestFunc func(
		ctx context.Context, st *store.Store,
		sourceID int64, identifier, attachmentsDir string,
		labelIDs []int64, sourceMsgID, rawHash string,
		raw []byte, fallbackDate time.Time,
		log *slog.Logger,
	) error

	// Logger is optional; defaults to slog.Default().
	Logger *slog.Logger
}

// EmlxImportSummary reports the results of an emlx import.
type EmlxImportSummary struct {
	SourceID          int64
	WasResumed        bool
	Duration          time.Duration
	MailboxesTotal    int
	MailboxesImported int
	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	MessagesSkipped   int64
	FilesUnchanged    int64

	// PartialFiles counts *.partial.emlx files parsed. Their bodies are
	// complete; attachment parts are either restored from Apple Mail's
	// sibling Attachments/ directory or left uncached.
	PartialFiles int64

	// AttachmentsRestored counts attachment parts this run added to the
	// archive from the Attachments/ directory. Parts already archived by an
	// earlier run are not counted again.
	AttachmentsRestored int64

	// AttachmentsUnresolved counts empty placeholders as each file is read and merged.
	// Another copy of the message may fill them later in the run.
	AttachmentsUnresolved int64

	Errors     int64
	HardErrors bool
}

type emlxCheckpoint struct {
	Phase        string `json:"phase,omitempty"`
	ReplyAfterID int64  `json:"reply_after_id,omitzero"`
	RootDir      string `json:"root_dir"`
	MailboxIndex int    `json:"mailbox_index"`
	MailboxPath  string `json:"mailbox_path,omitempty"`
	LastFile     string `json:"last_file"`
}

const defaultMaxEmlxBytes int64 = 128 << 20 // 128 MiB

// ImportEmlxDir archives new/changed filesystem occurrences and cheaply revisits
// completed ones. Missing local cache entries never delete archived messages.
func ImportEmlxDir(
	ctx context.Context, st *store.Store, rootDir string, opts EmlxImportOptions,
) (*EmlxImportSummary, error) {
	io := defaultEmlxImportIO(opts)
	io.batch = opts.IngestFunc == nil && opts.RemoteImages == nil
	return importEmlxDir(ctx, st, rootDir, opts, io)
}

// emlxRun carries one invocation's progress across mailboxes.
type emlxRun struct {
	st                *store.Store
	syncID            int64
	absRoot           string
	opts              EmlxImportOptions
	log               *slog.Logger
	summary           *EmlxImportSummary
	cp                store.Checkpoint
	occurrences       *emlxOccurrenceImporter
	checkpointBlocked bool
	detailAttempts    int
	detailErr         error
	lastMbox          int
	lastPath          string
	lastFile          string
}

// reportSoft counts an error that leaves the run able to complete. Retryable
// files stay pending and are revisited on the next import.
func (r *emlxRun) reportSoft(msg string, err error) {
	r.summary.Errors++
	r.cp.ErrorsCount++
	r.log.Warn(msg, "error", err)
}

// reportHard counts an archive failure that fails the run.
func (r *emlxRun) reportHard(msg string, err error) {
	r.reportSoft(msg, err)
	r.summary.HardErrors = true
}

func (r *emlxRun) saveCheckpoint() error {
	return saveEmlxCheckpoint(r.st, r.syncID, r.absRoot, r.lastMbox, r.lastPath, r.lastFile, &r.cp)
}

func importEmlxDir(
	ctx context.Context, st *store.Store, rootDir string, opts EmlxImportOptions, io emlxImportIO,
) (retSummary *EmlxImportSummary, retErr error) {
	if opts.SourceType == "" {
		opts.SourceType = "apple-mail"
	}
	if opts.Identifier == "" {
		return nil, errors.New("identifier is required")
	}
	if opts.CheckpointInterval <= 0 {
		opts.CheckpointInterval = 200
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxEmlxBytes
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	start := time.Now()
	summary := &EmlxImportSummary{}
	defer func() { summary.Duration = time.Since(start) }()
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("abs path: %w", err)
	}
	src, err := st.GetOrCreateSource(opts.SourceType, opts.Identifier)
	if err != nil {
		return nil, fmt.Errorf("get/create source: %w", err)
	}
	summary.SourceID = src.ID
	ownershipCtx := context.WithoutCancel(ctx)
	execution, err := st.AcquireSyncExecutionContext(ownershipCtx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("acquire sync execution: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	rederive.Heal(ctx, slog.Default(), st, src)
	run := &emlxRun{absRoot: absRoot, opts: opts, log: log, summary: summary}
	if !opts.NoResume && !opts.FullReconcile {
		if err := run.resumeCounters(ctx, st, src.ID); err != nil {
			return nil, err
		}
	}
	syncID, err := execution.StartSyncContext(ownershipCtx, "import-emlx", "")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	st = st.ScopedToSync(src.ID, syncID)
	run.st, run.syncID = st, syncID
	// Fatal returns must finish the started run; cancellation keeps its checkpoint
	// available for the next invocation.
	defer func() {
		if retErr == nil || errors.Is(retErr, context.Canceled) || errors.Is(retErr, context.DeadlineExceeded) {
			return
		}
		if err := st.FailSyncContext(ownershipCtx, syncID, retErr.Error()); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("fail sync: %w", err))
		}
	}()
	rootPrefix := emlxDigest(absRoot) + "/"
	if opts.FullReconcile {
		// Invalidation precedes even empty/failed discovery; no unvisited old
		// receipt can claim this reconciliation completed.
		if err := st.InvalidateEmlxRootContext(ctx, src.ID, rootPrefix); err != nil {
			return summary, fmt.Errorf("invalidate EMLX root: %w", err)
		}
	}
	mailboxes, err := emlx.DiscoverMailboxes(absRoot)
	if err != nil {
		if len(mailboxes) == 0 {
			return nil, fmt.Errorf("discover mailboxes: %w", err)
		}
		reportDiscoveryErrors(ctx, run, err)
	}
	summary.MailboxesTotal = len(mailboxes)
	run.occurrences = &emlxOccurrenceImporter{
		st: st, sourceID: src.ID, syncID: syncID, root: absRoot, prefix: rootPrefix,
		policy: emlxPolicy(st, opts), opts: opts, io: io, log: log,
	}
	for mboxIdx, mb := range mailboxes {
		if ctx.Err() != nil {
			break
		}
		run.importMailbox(ctx, src.ID, mboxIdx, mb)
	}
	return run.finish(ctx, src.ID)
}

// resumeCounters carries forward saved changes on the same root. Each run
// rechecks every file, so processed files and errors start at zero.
func (r *emlxRun) resumeCounters(ctx context.Context, st *store.Store, sourceID int64) error {
	active, err := st.GetLatestCheckpointedSyncByType(ctx, sourceID, "import-emlx")
	if errors.Is(err, store.ErrSyncRunNotFound) || active == nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check resumable sync: %w", err)
	}
	if !active.CursorBefore.Valid || active.CursorBefore.String == "" {
		return nil
	}
	var ecp emlxCheckpoint
	if err := json.Unmarshal([]byte(active.CursorBefore.String), &ecp); err != nil || ecp.RootDir != r.absRoot {
		return nil //nolint:nilerr // An unreadable or foreign checkpoint only means no counters to carry.
	}
	r.cp.MessagesAdded = active.MessagesAdded
	r.cp.MessagesUpdated = active.MessagesUpdated
	r.summary.WasResumed = true
	return nil
}

func (r *emlxRun) nameFailure(ctx context.Context, id, message string) {
	if r.detailAttempts >= store.SyncRunItemErrorDisplayLimit {
		return
	}
	r.detailAttempts++
	// Keep the detail for a counted error even if the import was interrupted.
	err := r.st.RecordSyncRunItemContext(context.WithoutCancel(ctx), store.SyncRunItem{
		SyncRunID: r.syncID, Phase: "emlx", Status: store.SyncRunItemStatusError,
		SourceMessageID: textutil.SanitizeUTF8(id), ErrorKind: "emlx_file", ErrorMessage: textutil.SanitizeUTF8(message),
	})
	if err != nil && r.detailErr == nil {
		r.detailErr = fmt.Errorf("record EMLX error for %s: %w", textutil.SanitizeUTF8(message), err)
	}
}

func (r *emlxRun) nameFileFailure(ctx context.Context, file string, err error) {
	path, relErr := filepath.Rel(r.absRoot, file)
	if relErr != nil {
		path = file
	}
	r.nameFailure(ctx, file, path+": "+strings.TrimPrefix(err.Error(), "emlx: "))
}

func reportDiscoveryErrors(ctx context.Context, run *emlxRun, err error) {
	if errors.Is(err, os.ErrPermission) {
		run.log.Warn(fileutil.FullDiskAccessHint)
	}
	failures := []error{err}
	if discoveryErr, ok := errors.AsType[*emlx.DiscoveryError](err); ok {
		failures = discoveryErr.Errors
	}
	for _, e := range failures {
		run.reportSoft("partial mailbox discovery", e)
		run.nameFailure(ctx, e.Error(), e.Error())
	}
}

func (r *emlxRun) importMailbox(ctx context.Context, sourceID int64, mboxIdx int, mb emlx.Mailbox) {
	labelID, err := r.st.EnsureLabel(ctx, sourceID, mb.Label, mb.Label, "user")
	if err != nil {
		if ctx.Err() == nil {
			r.reportHard("failed to ensure label", fmt.Errorf("label %q: %w", mb.Label, err))
		}
		return
	}
	r.log.Info("importing mailbox", "label", mb.Label, "files", len(mb.Files), "index", mboxIdx)
	for start := 0; start < len(mb.Files) && ctx.Err() == nil; start += emlxChunkSize {
		files := mb.Files[start:min(start+emlxChunkSize, len(mb.Files))]
		chunk, err := r.occurrences.prefetch(ctx, files, mb.Label, labelID)
		if err != nil {
			if ctx.Err() == nil {
				r.reportHard("failed to read EMLX receipts", err)
				r.checkpointBlocked = true
			}
			continue
		}
		retryUntil := 0
		for i := 0; i < len(files); {
			if ctx.Err() != nil {
				break
			}
			if r.occurrences.io.batch && i >= retryUntil {
				saved, err := r.occurrences.saveNew(ctx, chunk, i)
				if err != nil && ctx.Err() == nil {
					r.log.Warn("failed to save EMLX batch; retrying individually", "error", err)
					// Retry each member of the rolled-back transaction just once.
					retryUntil = i + len(saved)
				} else if err == nil && len(saved) > 0 {
					for _, out := range saved {
						r.recordFile(ctx, mboxIdx, mb.Path, files[i], out, nil)
						i++
					}
					continue
				}
			}
			if ctx.Err() != nil {
				break
			}
			outcome, err := r.occurrences.process(ctx, chunk, i)
			if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				break
			}
			r.recordFile(ctx, mboxIdx, mb.Path, files[i], outcome, err)
			i++
		}
	}
	r.summary.MailboxesImported++
}

func (r *emlxRun) recordFile(ctx context.Context, mboxIdx int, mboxPath, file string, outcome emlxOutcome, err error) {
	r.cp.MessagesProcessed++
	r.summary.MessagesProcessed++
	if err != nil {
		r.nameFileFailure(ctx, file, err)
		err = fmt.Errorf("occurrence %q: %w", file, err)
		if isEmlxRetryable(err) {
			r.reportSoft("EMLX file remains pending", err)
		} else {
			r.reportHard("failed to import EMLX file", err)
		}
		r.checkpointBlocked = true
	}
	r.summary.PartialFiles += outcome.partial
	r.summary.AttachmentsRestored += outcome.restored
	r.summary.AttachmentsUnresolved += outcome.unresolved
	switch outcome.kind {
	case emlxOutcomeUnchanged:
		r.summary.FilesUnchanged++
		r.summary.MessagesSkipped++
	case emlxOutcomeSkipped:
		r.summary.MessagesSkipped++
	case emlxOutcomeAdded:
		r.summary.MessagesAdded++
		r.cp.MessagesAdded++
	case emlxOutcomeUpdated:
		r.summary.MessagesUpdated++
		r.cp.MessagesUpdated++
	case emlxOutcomeNone:
	}
	if !r.checkpointBlocked {
		r.lastMbox, r.lastPath, r.lastFile = mboxIdx, mboxPath, file
	}
	if r.cp.MessagesProcessed%int64(r.opts.CheckpointInterval) == 0 {
		if err := r.saveCheckpoint(); err != nil {
			r.reportSoft("failed to save checkpoint", err)
		}
	}
}

// finish records the run's outcome. Soft errors still resolve replies and
// complete the run; hard errors fail it.
func (r *emlxRun) finish(ctx context.Context, sourceID int64) (*EmlxImportSummary, error) {
	if ctx.Err() != nil {
		if err := r.saveCheckpoint(); err != nil {
			r.log.Warn("checkpoint save failed", "error", err)
		}
		return r.summary, ctx.Err()
	}
	if err := r.saveCheckpoint(); err != nil {
		r.reportSoft("failed to save final checkpoint", err)
	}
	if r.detailErr != nil {
		return r.summary, r.detailErr
	}
	if r.summary.HardErrors {
		if err := r.st.FailSync(r.syncID, fmt.Sprintf("completed with %d errors", r.cp.ErrorsCount)); err != nil {
			return r.summary, fmt.Errorf("fail sync: %w", err)
		}
		return r.summary, nil
	}
	// Reply resolution restarts because new old-date parents can precede an old
	// reply cursor even when all historical occurrence content was skipped.
	saveReplies := func(after int64) error {
		return saveEmlxCheckpointPhase(r.st, r.syncID, r.absRoot, r.lastMbox, r.lastPath, r.lastFile,
			&r.cp, "email-replies", after)
	}
	if err := saveReplies(0); err != nil {
		return r.summary, err
	}
	if err := r.st.ResolveEmailReplyParentsContext(ctx, sourceID, 0, saveReplies); err != nil {
		return r.summary, fmt.Errorf("resolve email replies: %w", err)
	}
	final := fmt.Sprintf("mailboxes:%d messages:%d", r.summary.MailboxesImported, r.summary.MessagesAdded)
	if r.cp.ErrorsCount > 0 {
		final += fmt.Sprintf(" errors:%d", r.cp.ErrorsCount)
	}
	if err := r.st.CompleteSyncContext(ctx, r.syncID, final); err != nil {
		return r.summary, fmt.Errorf("complete sync: %w", err)
	}
	return r.summary, nil
}

func saveEmlxCheckpoint(
	st *store.Store, syncID int64,
	rootDir string, mboxIdx int, mboxPath string,
	lastFile string, cp *store.Checkpoint,
) error {
	return saveEmlxCheckpointPhase(st, syncID, rootDir, mboxIdx, mboxPath, lastFile, cp, "", 0)
}

func saveEmlxCheckpointPhase(st *store.Store, syncID int64,
	rootDir string, mboxIdx int, mboxPath, lastFile string, cp *store.Checkpoint,
	phase string, replyAfterID int64,
) error {
	b, err := json.Marshal(emlxCheckpoint{
		Phase:        phase,
		ReplyAfterID: replyAfterID,
		RootDir:      rootDir,
		MailboxIndex: mboxIdx,
		MailboxPath:  mboxPath,
		LastFile:     lastFile,
	}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal checkpoint: %w", err)
	}
	cp.PageToken = string(b)
	return st.UpdateSyncCheckpoint(syncID, cp)
}
