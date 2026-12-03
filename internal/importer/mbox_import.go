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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

type MboxImportOptions struct {
	// SourceType is the sources.source_type value (e.g. "mbox" or "hey").
	SourceType string

	// Identifier is the sources.identifier (e.g. "you@hey.com").
	Identifier string

	// Labels, if non-empty, are applied to all imported messages.
	Labels []string

	// NoResume forces a fresh import even if an active sync run exists for the source.
	NoResume bool

	// CheckpointInterval controls how often (in messages) to persist progress.
	// If zero, a default of 200 is used.
	CheckpointInterval int

	// AttachmentsDir controls where attachments are written.
	// If empty, attachments are not written to disk (but messages are still imported).
	AttachmentsDir string
	// RemoteImages is nil unless remote image archiving was explicitly enabled.
	RemoteImages   *remoteimage.Fetcher
	RelayedSenders []mime.RelayedSenderRule

	// MaxMessageBytes limits the maximum size of a single message read from the MBOX.
	// If zero, a default of 128 MiB is used.
	MaxMessageBytes int64

	// IngestFunc allows callers (tests) to override message ingestion. If nil,
	// the default ingestRawEmail is used.
	IngestFunc func(ctx context.Context, st *store.Store, sourceID int64, identifier string, attachmentsDir string, labelIDs []int64, sourceMsgID string, rawHash string, msg *mbox.Message, log *slog.Logger) error

	// Logger is optional; defaults to slog.Default().
	Logger *slog.Logger
}

type MboxImportSummary struct {
	SourceID       int64
	WasResumed     bool
	ResumedOffset  int64
	FinalOffset    int64
	Duration       time.Duration
	BytesProcessed int64

	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	MessagesSkipped   int64
	LabelsUpdated     int64
	Errors            int64
	HardErrors        bool
}

type mboxCheckpoint struct {
	File   string `json:"file"`
	Offset int64  `json:"offset"`
	Seq    int64  `json:"seq,omitzero"`
}

const defaultMaxMboxMessageBytes int64 = 128 << 20 // 128 MiB

// sourceTypeMbox is the default sources.source_type for MBOX imports.
const sourceTypeMbox = "mbox"

// ImportMbox imports a single MBOX file into the msgvault database.
//
// This is intended for services like HEY.com that provide an export in MBOX
// format but do not expose IMAP/POP. The importer stores the raw MIME,
// parsed bodies, participants, recipients, and (optionally) attachments.
func ImportMbox(
	ctx context.Context, st *store.Store, mboxPath string, opts MboxImportOptions,
) (retSummary *MboxImportSummary, retErr error) {
	if opts.SourceType == "" {
		opts.SourceType = sourceTypeMbox
	}
	if opts.Identifier == "" {
		return nil, errors.New("identifier is required")
	}
	if opts.CheckpointInterval <= 0 {
		opts.CheckpointInterval = 200
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxMboxMessageBytes
	}
	groupFallback := ""
	if opts.SourceType == "google-groups" {
		groupFallback = opts.Identifier
	}
	ingestFn := opts.IngestFunc
	if ingestFn == nil {
		ingestFn = mboxMessageIngester(opts.RemoteImages, groupFallback, opts.RelayedSenders)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	start := time.Now()
	summary := &MboxImportSummary{}

	absPath, err := filepath.Abs(mboxPath)
	if err != nil {
		return nil, fmt.Errorf("abs path: %w", err)
	}
	cpFile := absPath
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		cpFile = resolved
	}
	// Ensure / get the source.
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
	defer func() {
		retErr = errors.Join(retErr, execution.Release())
	}()
	if err := execution.RejectConflictingOperation(ownershipCtx); err != nil {
		return nil, fmt.Errorf("check sync operation: %w", err)
	}
	openItems, err := st.ListUnresolvedSyncItemErrors(ctx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("list unresolved import items: %w", err)
	}
	openErrors := make(map[string]bool, len(openItems))
	for _, item := range openItems {
		openErrors[item.SourceMessageID] = true
	}
	rederive.Heal(ctx, slog.Default(), st, src)

	// Resume from a recovered checkpoint, then create a new run under the
	// source ownership held for this import.
	var (
		syncID int64
		cp     store.Checkpoint
		offset int64
		seq    int64
		active *store.SyncRun
	)

	active, err = st.GetLatestCheckpointedSyncByType(ctx, src.ID, "import-mbox")
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("check resumable sync: %w", err)
	}
	if !opts.NoResume {
		if active != nil {
			cp.MessagesProcessed = active.MessagesProcessed
			cp.MessagesAdded = active.MessagesAdded
			cp.MessagesUpdated = active.MessagesUpdated
			cp.ErrorsCount = active.ErrorsCount
			if active.CursorBefore.Valid && active.CursorBefore.String != "" {
				var mcp mboxCheckpoint
				if err := json.Unmarshal([]byte(active.CursorBefore.String), &mcp); err == nil {
					sameFile := false
					if mcp.File == absPath || mcp.File == cpFile {
						sameFile = true
					} else if mcp.File != "" {
						if curInfo, err := os.Stat(absPath); err == nil {
							if cpInfo, err := os.Stat(mcp.File); err == nil && os.SameFile(curInfo, cpInfo) {
								sameFile = true
							}
						}
					}

					if sameFile && mcp.Offset > 0 {
						offset = mcp.Offset
						seq = mcp.Seq
						summary.WasResumed = true
						summary.ResumedOffset = offset
						log.Info("resuming mbox import", "file", absPath, "offset", offset, "processed", cp.MessagesProcessed)
					} else if mcp.File != "" && !sameFile {
						return nil, fmt.Errorf("active mbox import is for a different file (%q), not %q; rerun with --no-resume to start fresh", mcp.File, absPath)
					}
				}
			}
		}
	}

	initialCheckpoint := cp
	startRun := func() error {
		if syncID != 0 {
			return nil
		}
		var err error
		syncID, err = execution.StartSyncContext(ownershipCtx, "import-mbox", "")
		if err != nil {
			return fmt.Errorf("start sync: %w", err)
		}
		st = st.ScopedToSync(src.ID, syncID)
		if err := saveMboxCheckpoint(st, syncID, cpFile, offset, seq, &initialCheckpoint); err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("failed to save initial checkpoint", "error", err)
		}
		return nil
	}
	recordItem := func(id, status, message string) error {
		if err := startRun(); err != nil {
			return err
		}
		if err := st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: id, Phase: "ingest", Status: status,
			ErrorKind: "mbox_ingest", ErrorMessage: message,
		}); err != nil {
			return fmt.Errorf("record mbox item outcome: %w", err)
		}
		openErrors[id] = status == store.SyncRunItemStatusError
		return nil
	}
	failSync := func(msg string) {
		if err := startRun(); err != nil {
			log.Warn("failed to start sync", "error", err)
			return
		}
		if fsErr := st.FailSync(syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}
	if active != nil {
		if err := startRun(); err != nil {
			return nil, err
		}
	}

	// Ensure labels (once). Deduplicate to avoid PK violations.
	var labelIDs []int64
	seen := make(map[string]bool)
	for _, lbl := range opts.Labels {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" || seen[lbl] {
			continue
		}
		seen[lbl] = true
		labelID, err := st.EnsureLabel(ctx, src.ID, lbl, lbl, "user")
		if err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("ensure label %q: %w", lbl, err)
		}
		labelIDs = append(labelIDs, labelID)
	}

	// Open file and (if resuming) seek.
	f, err := os.Open(absPath)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("open mbox: %w", err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("stat mbox: %w", err)
	}
	if offset > fi.Size() {
		resumeErr := fmt.Errorf("resume offset %d is beyond end of file (size %d) for %q; rerun with --no-resume to start fresh", offset, fi.Size(), absPath)
		failSync(resumeErr.Error())
		return nil, resumeErr
	}
	if offset > 0 && offset == fi.Size() {
		log.Info("resume offset at end of file; no work to do", "file", absPath, "offset", offset, "size", fi.Size())
	}

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("seek mbox: %w", err)
		}
	}

	if offset == 0 && cp.MessagesProcessed == 0 {
		if err := mbox.Validate(f, 8<<20); err != nil {
			failSync(err.Error())
			return summary, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("seek mbox: %w", err)
		}
	}

	r := mbox.NewReaderWithMaxMessageBytes(f, opts.MaxMessageBytes)

	// If we resumed at a saved offset, the reader's logical Offset() should now be that.
	// However, if the offset lands in the middle of a line (corrupt checkpoint), the
	// reader will scan to the next separator.
	var lastCheckpointOffset = offset
	var lastCheckpointSeq = seq
	checkpointBlocked := false
	hardErrors := false

	type pendingMboxMessage struct {
		Msg        *mbox.Message
		RawHash    string
		SourceMsg  string
		ReadID     string
		Seq        int64
		NextOffset int64
	}

	const (
		existsCheckBatchSize  = 200
		existsCheckBatchBytes = 32 << 20 // 32 MiB
	)

	var pending []pendingMboxMessage
	var pendingBytes int64
	groupLabelIDs := make(map[string]int64)

	msgSeq := seq

	var runErr error

	stopCancelled := func() {
		summary.FinalOffset = lastCheckpointOffset
		summary.Duration = time.Since(start)
		if syncID == 0 && lastCheckpointOffset > offset {
			if runErr = startRun(); runErr != nil {
				return
			}
		}
		if err := saveMboxCheckpoint(st, syncID, cpFile, lastCheckpointOffset, lastCheckpointSeq, &cp); err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("failed to save checkpoint", "error", err)
		}
	}

	// flushPending writes the buffered batch and returns true when the
	// context was cancelled mid-flush so the caller can stop. Per-batch
	// errors are recorded on the summary and logged, never propagated.
	flushPending := func() bool {
		if len(pending) == 0 {
			return false
		}

		ids := make([]string, len(pending))
		for i, p := range pending {
			ids[i] = p.SourceMsg
		}

		existingWithRaw, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, ids)
		batchOK := err == nil
		if err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("existence check failed", "error", err)
		}

		existingAny, err := st.MessageExistsBatchContext(ctx, src.ID, ids)
		anyOK := err == nil
		if err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("existence check failed (any)", "error", err)
		}

		var existingLabels map[int64][]int64
		if len(labelIDs) > 0 || groupFallback != "" {
			messageIDs := make([]int64, 0, len(existingWithRaw))
			for _, id := range existingWithRaw {
				messageIDs = append(messageIDs, id)
			}
			existingLabels, err = st.MessageLabelIDsBatchContext(ctx, messageIDs)
			if err != nil {
				log.Warn("failed to load message labels", "error", err)
			}
		}

		for _, p := range pending {
			if ctx.Err() != nil {
				stopCancelled()
				return true
			}

			cp.MessagesProcessed++
			summary.MessagesProcessed++
			summary.BytesProcessed += int64(len(p.Msg.Raw))

			messageLabelIDs := append([]int64(nil), labelIDs...)
			var metadata mime.GoogleGroupsHeaders
			if groupFallback != "" {
				metadata = mime.ParseGoogleGroupsHeaders(p.Msg.Raw, groupFallback)
			}
			var labelErr error
			for _, name := range metadata.Labels {
				id, ok := groupLabelIDs[name]
				if !ok {
					id, labelErr = st.EnsureLabel(ctx, src.ID, name, name, "user")
					if labelErr != nil {
						break
					}
					groupLabelIDs[name] = id
				}
				if !slices.Contains(messageLabelIDs, id) {
					messageLabelIDs = append(messageLabelIDs, id)
				}
			}
			if labelErr != nil {
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("failed to store Google Groups labels", "error", labelErr)
				if runErr = recordItem(p.SourceMsg, store.SyncRunItemStatusError, labelErr.Error()); runErr != nil {
					return true
				}
				checkpointBlocked, hardErrors = true, true
				continue
			}

			exists := false
			if batchOK {
				_, exists = existingWithRaw[p.SourceMsg]
			} else {
				one, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{p.SourceMsg})
				if err != nil {
					cp.ErrorsCount++
					summary.Errors++
					log.Warn("existence check failed; attempting ingest anyway", "error", err)
				} else {
					_, exists = one[p.SourceMsg]
					// Merge into existingWithRaw so label update can find the message ID.
					if existingWithRaw == nil {
						existingWithRaw = make(map[string]int64)
					}
					maps.Copy(existingWithRaw, one)
				}
			}

			if exists {
				summary.MessagesSkipped++

				// Add labels to existing message (same pattern as emlx importer).
				if len(messageLabelIDs) > 0 {
					if msgID, ok := existingWithRaw[p.SourceMsg]; ok && msgID > 0 {
						if len(store.MissingLabelIDs(existingLabels[msgID], messageLabelIDs)) > 0 {
							if runErr = startRun(); runErr != nil {
								return true
							}
							if err := st.AddMessageLabels(ctx, msgID, messageLabelIDs); err != nil {
								// A cancelled label write must not move the offset
								// past this message; the next run retries it.
								if ctx.Err() != nil {
									stopCancelled()
									return true
								}
								log.Warn("failed to add labels to existing message",
									"source_message_id", p.SourceMsg, "error", err)
							} else {
								summary.LabelsUpdated++
							}
						}
					}
				}

				for _, id := range []string{p.SourceMsg, p.ReadID} {
					if openErrors[id] {
						if runErr = recordItem(id, store.SyncRunItemStatusResolved, ""); runErr != nil {
							return true
						}
					}
				}

				// Update checkpoint offset even when skipping so resumption progresses.
				if !checkpointBlocked {
					lastCheckpointOffset = p.NextOffset
					lastCheckpointSeq = p.Seq
				}
				if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveMboxCheckpoint(st, syncID, cpFile, lastCheckpointOffset, lastCheckpointSeq, &cp); err != nil {
						cp.ErrorsCount++
						summary.Errors++
						log.Warn("failed to save checkpoint", "error", err)
					}
				}
				continue
			}

			alreadyExists := false
			if anyOK {
				_, alreadyExists = existingAny[p.SourceMsg]
			} else {
				one, err := st.MessageExistsBatchContext(ctx, src.ID, []string{p.SourceMsg})
				if err != nil {
					cp.ErrorsCount++
					summary.Errors++
					log.Warn("existence check failed (any); counting as added", "error", err)
				} else {
					_, alreadyExists = one[p.SourceMsg]
				}
			}

			if runErr = startRun(); runErr != nil {
				return true
			}
			if err := ingestFn(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir, messageLabelIDs, p.SourceMsg, p.RawHash, p.Msg, log); err != nil {
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("failed to ingest message", "source_msg", p.SourceMsg, "next_offset", p.NextOffset, "error", err)
				if runErr = recordItem(p.SourceMsg, store.SyncRunItemStatusError, err.Error()); runErr != nil {
					return true
				}
				checkpointBlocked = true
				hardErrors = true
				continue
			}
			for _, id := range []string{p.SourceMsg, p.ReadID} {
				if openErrors[id] {
					if runErr = recordItem(id, store.SyncRunItemStatusResolved, ""); runErr != nil {
						return true
					}
				}
			}
			if alreadyExists {
				cp.MessagesUpdated++
				summary.MessagesUpdated++
			} else {
				cp.MessagesAdded++
				summary.MessagesAdded++
			}

			if !checkpointBlocked {
				lastCheckpointOffset = p.NextOffset
				lastCheckpointSeq = p.Seq
			}

			if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
				if err := saveMboxCheckpoint(st, syncID, cpFile, lastCheckpointOffset, lastCheckpointSeq, &cp); err != nil {
					cp.ErrorsCount++
					summary.Errors++
					log.Warn("failed to save checkpoint", "error", err)
				}
			}
		}

		clear(pending)
		pending = pending[:0]
		pendingBytes = 0
		return false
	}

	fileHash := sha256.Sum256([]byte(cpFile))
	for {
		if err := ctx.Err(); err != nil {
			stopCancelled()
			return summary, runErr
		}

		readID := fmt.Sprintf("mbox-read-%x-%d", fileHash, r.NextFromOffset())
		msg, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			nextOffset := r.NextFromOffset()
			if !checkpointBlocked && len(pending) == 0 {
				lastCheckpointOffset = nextOffset
			}
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("mbox read error", "error", err, "next_offset", nextOffset)
			if err := recordItem(readID, store.SyncRunItemStatusError, err.Error()); err != nil {
				failSync(err.Error())
				return summary, err
			}
			continue
		}

		// Compute stable IDs:
		// - rawHash: sha256(raw MIME), used for thread fallback and dedup
		// - sourceMsgID: based on stable message-level identity (rawHash + seq)
		//   so that re-importing the same mailbox after file changes (e.g. new
		//   export with appended messages) deduplicates unchanged messages.
		msgSeq++
		sum := sha256.Sum256(msg.Raw)
		rawHash := hex.EncodeToString(sum[:])
		nextOffset := r.NextFromOffset()
		sourceMsgID := fmt.Sprintf("mbox-%s-%d", rawHash, msgSeq)
		pending = append(pending, pendingMboxMessage{
			Msg:        msg,
			RawHash:    rawHash,
			SourceMsg:  sourceMsgID,
			ReadID:     readID,
			Seq:        msgSeq,
			NextOffset: nextOffset,
		})
		pendingBytes += int64(len(msg.Raw))

		if len(pending) >= existsCheckBatchSize || pendingBytes >= existsCheckBatchBytes {
			if flushPending() {
				if runErr != nil && syncID != 0 {
					failSync(runErr.Error())
				}
				return summary, runErr
			}
		}
	}

	if flushPending() {
		if runErr != nil && syncID != 0 {
			failSync(runErr.Error())
		}
		return summary, runErr
	}

	finalOffset := r.Offset()
	if checkpointBlocked {
		finalOffset = lastCheckpointOffset
	}
	summary.FinalOffset = finalOffset
	summary.Duration = time.Since(start)

	summary.HardErrors = hardErrors
	if (hardErrors || summary.Errors > 0) && syncID == 0 {
		if err := startRun(); err != nil {
			return summary, err
		}
	}
	if syncID == 0 {
		return summary, nil
	}

	// Final checkpoint and mark sync complete.
	if err := saveMboxCheckpoint(st, syncID, cpFile, finalOffset, lastCheckpointSeq, &cp); err != nil {
		cp.ErrorsCount++
		summary.Errors++
		log.Warn("failed to save checkpoint", "error", err)
	}

	if hardErrors {
		if err := st.FailSync(syncID, fmt.Sprintf("completed with %d errors", cp.ErrorsCount)); err != nil {
			return summary, fmt.Errorf("fail sync: %w", err)
		}
		return summary, nil
	}

	finalMsg := fmt.Sprintf("offset:%d", r.Offset())
	if cp.ErrorsCount > 0 {
		finalMsg = fmt.Sprintf("offset:%d errors:%d", r.Offset(), cp.ErrorsCount)
	}
	if err := st.CompleteSync(syncID, finalMsg); err != nil {
		return summary, fmt.Errorf("complete sync: %w", err)
	}

	return summary, nil
}

func saveMboxCheckpoint(st *store.Store, syncID int64, file string, offset int64, seq int64, cp *store.Checkpoint) error {
	if syncID == 0 {
		return nil
	}
	b, err := json.Marshal(mboxCheckpoint{File: file, Offset: offset, Seq: seq}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal checkpoint: %w", err)
	}
	cp.PageToken = string(b)
	return st.UpdateSyncCheckpoint(syncID, cp)
}

func parseFromLineDate(fromLine string) (time.Time, bool) {
	if t, ok := mbox.ParseFromSeparatorDateStrict(fromLine); ok {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func ingestRawEmail(
	ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string,
	labelIDs []int64, sourceMsgID, rawHash string,
	msg *mbox.Message, log *slog.Logger,
) error {
	return mboxMessageIngester(nil, "", nil)(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log)
}

func mboxMessageIngester(images *remoteimage.Fetcher, groupFallback string, rules []mime.RelayedSenderRule) func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
	return func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		threadID := ""
		if groupFallback != "" {
			metadata := mime.ParseGoogleGroupsHeaders(msg.Raw, groupFallback)
			if metadata.ThreadID != "" {
				hash := sha256.Sum256([]byte(metadata.Group + "\x00" + metadata.ThreadID))
				threadID = "google-groups:" + hex.EncodeToString(hash[:])
			}
			identifier = ""
		}
		var fallbackDate time.Time
		if t, ok := parseFromLineDate(msg.FromLine); ok {
			fallbackDate = t
		}
		return ingestRawMessage(
			ctx, st, sourceID, identifier, attachmentsDir,
			labelIDs, sourceMsgID, rawHash,
			msg.Raw, fallbackDate, log, images, threadID, rules,
		)
	}
}
