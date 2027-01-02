package importer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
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
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

type MboxImportOptions struct {
	// Export identifies the original export when mboxPath is an extracted member.
	Export string
	// Member is mboxPath's path inside the Export ZIP.
	Member string
	// SourceType is the sources.source_type value (e.g. "mbox" or "hey").
	SourceType string

	// Identifier is the sources.identifier (e.g. "you@hey.com").
	Identifier string

	// Labels, if non-empty, are applied to all imported messages.
	Labels []string

	// NoResume forces a fresh import even if an active sync run exists for the source.
	NoResume bool

	// MoreFiles keeps the export resumable until its last member finishes.
	MoreFiles bool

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
	FinalOffset    int64
	Duration       time.Duration
	BytesProcessed int64

	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	MessagesSkipped   int64
	MessagesDeleted   int64
	LabelsUpdated     int64
	Errors            int64
	HardErrors        bool
}

type mboxCheckpoint struct {
	File   string `json:"file"`
	Export string `json:"export,omitempty"`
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
	ident := cpFile
	if opts.Export != "" {
		ident, err = filepath.Abs(opts.Export)
		if err != nil {
			return nil, fmt.Errorf("abs export path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(ident); err == nil {
			ident = resolved
		}
	}
	// Ensure / get the source.
	ownershipCtx := context.WithoutCancel(ctx)
	src, err := st.GetOrCreateSourceContext(ownershipCtx, opts.SourceType, opts.Identifier)
	if err != nil {
		return nil, fmt.Errorf("get/create source: %w", err)
	}
	summary.SourceID = src.ID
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
	rederive.Heal(ctx, log, st, src)

	// Resume from a recovered checkpoint, then create a new run under the
	// source ownership held for this import.
	var (
		syncID int64
		cp     store.Checkpoint
		active *store.SyncRun
	)

	active, err = st.GetLatestCheckpointedSyncByType(ctx, src.ID, "import-mbox")
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("check resumable sync: %w", err)
	}
	if !opts.NoResume {
		if active != nil {
			if active.CursorBefore.Valid && active.CursorBefore.String != "" {
				var mcp mboxCheckpoint
				if err := json.Unmarshal([]byte(active.CursorBefore.String), &mcp); err == nil {
					if resolved, err := filepath.EvalSymlinks(mcp.File); err == nil {
						mcp.File = resolved
					}
					if sameMboxExport(mcp, ident, cpFile) {
						summary.WasResumed = true
						log.Info("restarting mbox import from the beginning; archived mail will be skipped", "file", absPath)
					} else if active.Status == store.SyncStatusCancelled || active.WasAbandoned() {
						active = nil
					} else if mcp.File != "" {
						return nil, fmt.Errorf("active mbox import is for a different file (%q), not %q; rerun with --no-resume to start fresh", cmp.Or(mcp.Export, mcp.File), ident)
					}
				}
			}
		}
	}

	initialCheckpoint := cp
	validated := false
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
		// Record setup failures without superseding an unfinished import.
		if !validated {
			return nil
		}
		if err := saveMboxCheckpoint(ctx, st, syncID, cpFile, ident, &initialCheckpoint); err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("failed to save initial checkpoint", "error", err)
		}
		return nil
	}
	failSync := func(msg string) {
		err := startRun()
		if err == nil && ctx.Err() != nil {
			err = st.CancelSyncWithCheckpoint(ownershipCtx, syncID, &cp)
		} else if err == nil {
			err = st.FailSyncContext(context.WithoutCancel(ctx), syncID, msg)
		}
		if err != nil {
			log.Warn("failed to record sync end", "error", err)
		}
	}
	// Failures are named by their place in the file, so Sources can show
	// them, such as "export.zip › Inbox/mail.mbox, message 3".
	fileLabel := filepath.Base(ident)
	if ident != cpFile {
		fileLabel += " › " + cmp.Or(opts.Member, filepath.Base(cpFile))
	}
	// A ZIP member is named by its ZIP path and member path, since its
	// extracted path changes when the ZIP is replaced. Quoting keeps a file
	// whose name looks like a ZIP member apart from it.
	itemPrefix := "mbox:" + strconv.Quote(cpFile) + "#"
	if ident != cpFile {
		itemPrefix = "mbox-zip:" + strconv.Quote(ident) + strconv.Quote(cmp.Or(opts.Member, filepath.Base(cpFile))) + "#"
	}
	unresolvedBefore, err := st.ListUnresolvedSyncItemErrors(ownershipCtx, src.ID)
	if err != nil {
		return summary, fmt.Errorf("list unresolved mbox items: %w", err)
	}
	// While this file has failures, every archived message in it is
	// imported again, so a clean read proves the file complete.
	// unresolvedHere maps each failure in this file to its kind.
	unresolvedHere := make(map[string]string)
	// savingHere is keyed like the message, by its hash and MboxKeySuffix.
	type savingMarker struct{ id, kind string }
	savingHere := make(map[string]savingMarker)
	for _, item := range unresolvedBefore {
		if strings.HasPrefix(item.ErrorKind, "mbox_") && strings.HasSuffix(item.SourceMessageID, "#saving") {
			part := strings.TrimSuffix(item.SourceMessageID, "#saving")
			index := strings.LastIndex(part, "#")
			hash := part[index+1:]
			decoded, hashErr := hex.DecodeString(strings.TrimSuffix(hash, store.MboxKeySuffix))
			if index >= 0 && hashErr == nil && len(decoded) == sha256.Size {
				savingHere[hash] = savingMarker{item.SourceMessageID, item.ErrorKind}
			}
		}
		if mboxItemInFile(item.SourceMessageID, itemPrefix) {
			unresolvedHere[item.SourceMessageID] = item.ErrorKind
		}
	}
	retryFile := len(unresolvedHere) > 0
	recordItem := func(id, status, kind string, seq int64) error {
		if err := startRun(); err != nil {
			return err
		}
		if status == store.SyncRunItemStatusError {
			kind = failureKind(kind, unresolvedHere[id])
		}
		item := store.SyncRunItem{SyncRunID: syncID, SourceMessageID: id, Phase: "ingest", Status: status, ErrorKind: kind}
		if seq > 0 {
			item.ErrorMessage = fmt.Sprintf("%s, message %d", fileLabel, seq)
		}
		return st.RecordSyncRunItemContext(ownershipCtx, item)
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

	// Open the file.
	f, err := os.Open(absPath)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("open mbox: %w", err)
	}
	defer func() { _ = f.Close() }()

	if err := mbox.Validate(f, 8<<20); err != nil {
		failSync(err.Error())
		return summary, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("seek mbox: %w", err)
	}

	validated = true
	if active != nil {
		if err := startRun(); err != nil {
			return nil, err
		}
	}
	r := mbox.NewReaderWithMaxMessageBytes(f, opts.MaxMessageBytes)

	var lastCheckpointOffset int64
	checkpointBlocked := false
	hardErrors := false

	type pendingMboxMessage struct {
		Msg        *mbox.Message
		RawHash    string
		SavingKey  string
		SourceMsg  string
		NextOffset int64
		Seq        int64
	}

	var pending []pendingMboxMessage
	var pendingBytes int64
	headerLabelIDs := make(map[string]int64)

	var msgSeq, readSeq int64

	var runErr error

	stopCancelled := func() {
		summary.HardErrors = hardErrors
		summary.FinalOffset = lastCheckpointOffset
		summary.Duration = time.Since(start)
		if syncID == 0 && lastCheckpointOffset > 0 {
			if runErr = startRun(); runErr != nil {
				return
			}
		}
		if syncID != 0 {
			var err error
			cp.PageToken, err = mboxCheckpointToken(cpFile, ident)
			if err != nil {
				runErr = errors.Join(runErr, err)
				return
			}
			if err := st.CancelSyncWithCheckpoint(ownershipCtx, syncID, &cp); err != nil && !errors.Is(err, store.ErrSyncRunSuperseded) {
				runErr = errors.Join(runErr, fmt.Errorf("save cancellation checkpoint: %w", err))
			}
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

		lookupFailure := func(message string, err error) {
			if err != nil && !isImportCancellation(ctx, err) {
				cp.ErrorsCount++
				summary.Errors++
				log.Warn(message, "error", err)
			}
		}
		existingWithRaw, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, ids)
		batchOK := err == nil
		lookupFailure("existence check failed", err)
		if ctx.Err() != nil {
			stopCancelled()
			return true
		}

		existingAny, err := st.MessageExistsBatchContext(ctx, src.ID, ids)
		anyOK := err == nil
		lookupFailure("existence check failed (any)", err)
		if ctx.Err() != nil {
			stopCancelled()
			return true
		}

		batchHeaderLabels := make([][]string, len(pending))
		hasLabels := len(labelIDs) > 0
		for i, p := range pending {
			if groupFallback != "" {
				batchHeaderLabels[i] = mime.ParseGoogleGroupsHeaders(p.Msg.Raw, groupFallback).Labels
			} else {
				batchHeaderLabels[i] = mime.ParseGmailLabels(p.Msg.Raw)
			}
			hasLabels = hasLabels || len(batchHeaderLabels[i]) > 0
		}

		var existingLabels map[int64][]int64
		if hasLabels {
			messageIDs := make([]int64, 0, len(existingWithRaw))
			for _, id := range existingWithRaw {
				messageIDs = append(messageIDs, id)
			}
			existingLabels, err = st.MessageLabelIDsBatchContext(ctx, messageIDs)
			if err != nil && !isImportCancellation(ctx, err) {
				log.Warn("failed to load message labels", "error", err)
			}
		}

		resolveLabels := func(i int) ([]int64, error) {
			messageLabelIDs := append([]int64(nil), labelIDs...)
			var labelErr error
			for _, name := range batchHeaderLabels[i] {
				id, ok := headerLabelIDs[name]
				if !ok {
					id, labelErr = st.EnsureLabel(ctx, src.ID, name, name, "user")
					if labelErr != nil {
						break
					}
					headerLabelIDs[name] = id
				}
				if !slices.Contains(messageLabelIDs, id) {
					messageLabelIDs = append(messageLabelIDs, id)
				}
			}
			return messageLabelIDs, labelErr
		}

		// A batch commits all completion writes together, so it needs no saving
		// markers. Leave repairs and downloads on the resumable per-message path.
		var saved []bool
		if batchOK && anyOK && opts.IngestFunc == nil && opts.RemoteImages == nil {
			var batch []*store.MessagePersistData
			saved = make([]bool, len(pending))
			for i, p := range pending {
				if ctx.Err() != nil {
					break
				}
				_, exists := existingAny[p.SourceMsg]
				_, repair := savingHere[p.SavingKey]
				if exists || repair || mime.DeletedInThunderbird(p.Msg.Raw) {
					continue
				}
				labels, err := resolveLabels(i)
				if err != nil {
					continue
				}
				if runErr = startRun(); runErr != nil {
					return true
				}
				// Finish the current message and commit its files and thread before stopping.
				data, err := prepareMboxMessage(ownershipCtx, st, src.ID, opts, groupFallback, labels, p.SourceMsg, p.RawHash, p.Msg, log)
				if err != nil {
					continue
				}
				batch = append(batch, data)
				saved[i] = true
			}
			if len(batch) > 0 {
				if _, err := st.PersistMessagesContext(ownershipCtx, batch); err != nil {
					log.Warn("failed to save mbox batch; retrying individually", "error", err)
					clear(saved)
				} else {
					// Account for the whole commit even if cancellation raced it.
					n := int64(len(batch))
					cp.MessagesProcessed += n
					cp.MessagesAdded += n
					summary.MessagesProcessed += n
					summary.MessagesAdded += n
					for _, data := range batch {
						summary.BytesProcessed += int64(len(data.RawMIME))
					}
					if err := saveMboxCheckpoint(ctx, st, syncID, cpFile, ident, &cp); err != nil {
						cp.ErrorsCount++
						summary.Errors++
						log.Warn("failed to save checkpoint", "error", err)
					}
				}
			}
		}

		for i, p := range pending {
			if saved != nil && saved[i] {
				if !checkpointBlocked {
					lastCheckpointOffset = p.NextOffset
				}
				continue
			}
			if ctx.Err() != nil {
				stopCancelled()
				return true
			}
			cp.MessagesProcessed++
			summary.MessagesProcessed++
			summary.BytesProcessed += int64(len(p.Msg.Raw))
			exists, lookedUp := false, batchOK
			if batchOK {
				_, exists = existingWithRaw[p.SourceMsg]
			} else {
				one, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{p.SourceMsg})
				if err != nil {
					lookupFailure("existence check failed; attempting ingest anyway", err)
				} else {
					lookedUp = true
					_, exists = one[p.SourceMsg]
					// Merge into existingWithRaw so label update can find the message ID.
					if existingWithRaw == nil {
						existingWithRaw = make(map[string]int64)
					}
					maps.Copy(existingWithRaw, one)
				}
			}

			if lookedUp && !exists && mime.DeletedInThunderbird(p.Msg.Raw) {
				summary.MessagesDeleted++
				if marker, ok := savingHere[p.SavingKey]; ok {
					if err := recordItem(marker.id, store.SyncRunItemStatusResolved, "", p.Seq); err != nil {
						runErr = fmt.Errorf("resolve mbox saving item: %w", err)
						failSync(runErr.Error())
						return true
					}
					delete(savingHere, p.SavingKey)
				}
				if !checkpointBlocked {
					lastCheckpointOffset = p.NextOffset
				}
				continue
			}

			messageLabelIDs, labelErr := resolveLabels(i)
			if labelErr != nil {
				if errors.Is(labelErr, context.Canceled) && ctx.Err() != nil {
					stopCancelled()
					return true
				}
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("failed to store message header labels", "error", labelErr)
				if err := recordItem(itemPrefix+strconv.FormatInt(p.Seq, 10), store.SyncRunItemStatusError, "mbox_ingest", p.Seq); err != nil {
					runErr = fmt.Errorf("record mbox item: %w", err)
					failSync(runErr.Error())
					return true
				}
				checkpointBlocked, hardErrors = true, true
				continue
			}

			marker, needsRepair := savingHere[p.SavingKey]
			if exists && !retryFile && !needsRepair {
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
								cp.ErrorsCount++
								summary.Errors++
								log.Warn("failed to add labels to existing message",
									"source_message_id", p.SourceMsg, "error", err)
								if err := recordItem(itemPrefix+strconv.FormatInt(p.Seq, 10), store.SyncRunItemStatusError, "mbox_ingest", p.Seq); err != nil {
									runErr = fmt.Errorf("record mbox item: %w", err)
									failSync(runErr.Error())
									return true
								}
								checkpointBlocked, hardErrors = true, true
								continue
							}
							summary.LabelsUpdated++
						}
					}
				}

				// Track the processed offset for partial-file reporting.
				if !checkpointBlocked {
					lastCheckpointOffset = p.NextOffset
				}
				if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveMboxCheckpoint(ctx, st, syncID, cpFile, ident, &cp); err != nil {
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
					lookupFailure("existence check failed (any); counting as added", err)
				} else {
					_, alreadyExists = one[p.SourceMsg]
				}
			}

			if runErr = startRun(); runErr != nil {
				return true
			}
			markSaving := !exists || needsRepair
			if !needsRepair {
				marker.id = itemPrefix + strconv.FormatInt(p.Seq, 10) + "#" + p.SavingKey + "#saving"
			}
			kind := "mbox_ingest"
			if opts.AttachmentsDir != "" {
				kind += "+attachment"
				if opts.RemoteImages != nil {
					kind += "+remote_image"
				}
			}
			kind = failureKind(kind, marker.kind)
			if markSaving {
				if err := recordItem(marker.id, store.SyncRunItemStatusError, kind, p.Seq); err != nil {
					cp.ErrorsCount++
					summary.Errors++
					checkpointBlocked, hardErrors = true, true
					runErr = fmt.Errorf("record mbox saving item: %w", err)
					failSync(runErr.Error())
					return true
				}
			}
			var err error
			if exists && !needsRepair {
				// A retry keeps the labels the archived message already has.
				var current []int64
				current, err = st.MessageLabelIDsContext(ctx, existingWithRaw[p.SourceMsg])
				messageLabelIDs = slices.Concat(current, store.MissingLabelIDs(current, messageLabelIDs))
			}
			if err == nil {
				if exists && needsRepair {
					err = repairSavedMessage(ctx, st, src.ID, opts.AttachmentsDir, existingWithRaw[p.SourceMsg], p.Msg.Raw, log, opts.RemoteImages)
					if err == nil {
						err = st.AddMessageLabels(ctx, existingWithRaw[p.SourceMsg], messageLabelIDs)
					}
				} else {
					err = ingestFn(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir, messageLabelIDs, p.SourceMsg, p.RawHash, p.Msg, log)
				}
			}
			_, missingImages := errors.AsType[*remoteImageCompletionError](err)
			if markSaving && (err == nil || !needsRepair && OnlyErrorsOf(err, context.Canceled) && !missingImages) && settlesOnRetry(kind, opts.RemoteImages, opts.AttachmentsDir) {
				if recordErr := recordItem(marker.id, store.SyncRunItemStatusResolved, "", p.Seq); recordErr != nil {
					runErr = fmt.Errorf("resolve mbox saving item: %w", recordErr)
					failSync(runErr.Error())
					return true
				}
				delete(savingHere, p.SavingKey)
			}
			if err != nil {
				if errors.Is(err, context.Canceled) && ctx.Err() != nil && OnlyErrorsOf(err, context.Canceled) {
					if _, missingImages := errors.AsType[*remoteImageCompletionError](err); missingImages {
						if recordErr := recordItem(marker.id, store.SyncRunItemStatusError, failureKind(importErrorKind("mbox", err), kind), p.Seq); recordErr != nil {
							runErr = fmt.Errorf("record mbox item: %w", recordErr)
							failSync(runErr.Error())
							return true
						}
						checkpointBlocked = true
					}
					stopCancelled()
					return true
				}
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("failed to ingest message", "source_msg", p.SourceMsg, "next_offset", p.NextOffset, "error", err)
				if err := recordItem(marker.id, store.SyncRunItemStatusError, failureKind(importErrorKind("mbox", err), kind), p.Seq); err != nil {
					runErr = fmt.Errorf("record mbox item: %w", err)
					failSync(runErr.Error())
					return true
				}
				checkpointBlocked = true
				hardErrors = true
				continue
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
			}

			if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
				if err := saveMboxCheckpoint(ctx, st, syncID, cpFile, ident, &cp); err != nil {
					cp.ErrorsCount++
					summary.Errors++
					log.Warn("failed to save checkpoint", "error", err)
				}
			}
		}

		clear(pending)
		pending = pending[:0]
		pendingBytes = 0
		if ctx.Err() != nil {
			stopCancelled()
			return true
		}
		return false
	}

	for {
		if err := ctx.Err(); err != nil {
			stopCancelled()
			return summary, runErr
		}

		readSeq++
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
			kind := "mbox_read"
			if errors.Is(err, mbox.ErrMessageTooLarge) {
				kind = "mbox_too_large"
			}
			if err := recordItem(itemPrefix+strconv.FormatInt(readSeq, 10), store.SyncRunItemStatusError, kind, readSeq); err != nil {
				runErr = fmt.Errorf("record mbox item: %w", err)
				failSync(runErr.Error())
				return summary, runErr
			}
			continue
		}

		// Compute stable IDs:
		// - rawHash: sha256(raw MIME), used for thread fallback and dedup
		// - sourceMsgID: MboxMessageKey, or the key already stored for the
		//   same bytes, so reordered or extended exports skip known mail.
		msgSeq++
		h := sha256.New()
		_, _ = h.Write(msg.Raw)
		rawHash := hex.EncodeToString(h.Sum(nil))
		_, _ = h.Write([]byte(msg.Terminator))
		oldHash := hex.EncodeToString(h.Sum(nil))
		nextOffset := r.NextFromOffset()
		for _, p := range pending {
			if p.RawHash == rawHash || p.RawHash == oldHash {
				if flushPending() {
					return summary, runErr
				}
				break
			}
		}
		storedKey, err := st.MboxKeyByHash(ctx, src.ID, rawHash)
		_, oldSaving := savingHere[oldHash]
		if err == nil && (storedKey == "" || oldSaving) && oldHash != rawHash {
			var oldKey string
			oldKey, err = st.MboxKeyByHash(ctx, src.ID, oldHash)
			if store.MboxKeyCoversBlankLine(oldKey) {
				// An earlier version archived the entry's blank line. Restore it,
				// so a retry completes the archived message without changing it.
				storedKey, rawHash = oldKey, oldHash
				msg.Raw = append(msg.Raw, msg.Terminator...)
			}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				stopCancelled()
				return summary, runErr
			}
			cp.ErrorsCount++
			summary.Errors++
			checkpointBlocked, hardErrors = true, true
			log.Warn("failed to resolve mbox message ID", "error", err)
			continue
		}
		sourceMsgID := cmp.Or(storedKey, store.MboxMessageKey(rawHash, msgSeq))
		savingKey := rawHash
		if !store.MboxKeyCoversBlankLine(sourceMsgID) {
			savingKey += store.MboxKeySuffix
		}
		// An earlier version may have stopped before it saved this message. Rename
		// its marker before saving, so a later run finds it by the message's key
		// and another message with the old hash does not settle it.
		for _, hash := range []string{oldHash, rawHash} {
			old, ok := savingHere[hash]
			if !ok || hash == savingKey {
				continue
			}
			marker := savingMarker{strings.TrimSuffix(old.id, hash+"#saving") + savingKey + "#saving", old.kind}
			err := recordItem(marker.id, store.SyncRunItemStatusError, marker.kind, readSeq)
			if err == nil {
				err = recordItem(old.id, store.SyncRunItemStatusResolved, "", readSeq)
			}
			if err != nil {
				runErr = fmt.Errorf("rename mbox saving item: %w", err)
				failSync(runErr.Error())
				return summary, runErr
			}
			savingHere[savingKey] = marker
			delete(savingHere, hash)
		}
		pending = append(pending, pendingMboxMessage{
			Msg:        msg,
			RawHash:    rawHash,
			SavingKey:  savingKey,
			SourceMsg:  sourceMsgID,
			NextOffset: nextOffset,
			Seq:        readSeq,
		})
		pendingBytes += int64(len(msg.Raw))

		if len(pending) >= min(mailBatchSize, opts.CheckpointInterval) || pendingBytes >= mailBatchBytes {
			if flushPending() {
				return summary, runErr
			}
		}
	}

	if flushPending() {
		return summary, runErr
	}
	// A read of the whole file with no errors settles its earlier failures,
	// once the storage their missing content needs is on.
	if summary.Errors == 0 {
		for id, kind := range unresolvedHere {
			if !settlesOnRetry(kind, opts.RemoteImages, opts.AttachmentsDir) {
				continue
			}
			if err := recordItem(id, store.SyncRunItemStatusResolved, "", 0); err != nil {
				log.Warn("failed to resolve mbox item", "error", err)
			}
		}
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
	if err := saveMboxCheckpoint(ctx, st, syncID, cpFile, ident, &cp); err != nil {
		cp.ErrorsCount++
		summary.Errors++
		log.Warn("failed to save checkpoint", "error", err)
	}

	if hardErrors {
		if err := st.FailSyncContext(context.WithoutCancel(ctx), syncID, fmt.Sprintf("completed with %d errors", cp.ErrorsCount)); err != nil {
			return summary, fmt.Errorf("fail sync: %w", err)
		}
		return summary, nil
	}
	if opts.MoreFiles {
		if err := st.PauseSyncWithCheckpoint(ownershipCtx, syncID, &cp); err != nil {
			return summary, fmt.Errorf("pause sync: %w", err)
		}
		return summary, nil
	}

	finalMsg := fmt.Sprintf("offset:%d", r.Offset())
	if cp.ErrorsCount > 0 {
		finalMsg = fmt.Sprintf("offset:%d errors:%d", r.Offset(), cp.ErrorsCount)
	}
	if err := st.CompleteSyncContext(context.WithoutCancel(ctx), syncID, finalMsg); err != nil {
		return summary, fmt.Errorf("complete sync: %w", err)
	}

	return summary, nil
}

// mboxItemInFile reports whether an item ID names a message position in the file with prefix.
func mboxItemInFile(id, prefix string) bool {
	rest, ok := strings.CutPrefix(id, prefix)
	if !ok {
		return false
	}
	seq, err := strconv.ParseInt(rest, 10, 64)
	return err == nil && seq > 0
}

// member differs from ident only when it was extracted from a ZIP.
func sameMboxExport(checkpoint mboxCheckpoint, ident, member string) bool {
	if ident == member {
		if checkpoint.Export != "" {
			return false
		}
		if checkpoint.File == ident {
			return true
		}
		previous, err := os.Stat(checkpoint.File)
		if err != nil {
			return false
		}
		current, err := os.Stat(ident)
		return err == nil && os.SameFile(previous, current)
	}
	// The path matches a replaced ZIP; the content-keyed directory matches a moved one, including older checkpoints.
	return checkpoint.Export == ident || filepath.Dir(checkpoint.File) == filepath.Dir(member)
}

func saveMboxCheckpoint(ctx context.Context, st *store.Store, syncID int64, file, export string, cp *store.Checkpoint) error {
	if syncID == 0 {
		return nil
	}
	token, err := mboxCheckpointToken(file, export)
	if err != nil {
		return err
	}
	cp.PageToken = token
	return st.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, cp)
}

func mboxCheckpointToken(file, export string) (string, error) {
	mcp := mboxCheckpoint{File: file}
	if export != file {
		mcp.Export = export
	}
	b, err := json.Marshal(mcp, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("marshal checkpoint: %w", err)
	}
	return string(b), nil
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
		identifier, threadID, fallbackDate := mboxMessageFields(msg, identifier, groupFallback)
		return ingestRawMessageWithCompletion(
			ctx, st, sourceID, identifier, attachmentsDir,
			labelIDs, sourceMsgID, rawHash,
			msg.Raw, fallbackDate, log, images, threadID, true, true, rules, sql.NullBool{}, false,
		)
	}
}

func mboxMessageFields(msg *mbox.Message, identifier, groupFallback string) (string, string, time.Time) {
	threadID := ""
	if groupFallback != "" {
		metadata := mime.ParseGoogleGroupsHeaders(msg.Raw, groupFallback)
		if metadata.ThreadID != "" {
			hash := sha256.Sum256([]byte(metadata.Group + "\x00" + metadata.ThreadID))
			threadID = "google-groups:" + hex.EncodeToString(hash[:])
		}
		identifier = ""
	}
	fallbackDate, _ := parseFromLineDate(msg.FromLine)
	return identifier, threadID, fallbackDate
}

func prepareMboxMessage(ctx context.Context, st *store.Store, sourceID int64, opts MboxImportOptions, groupFallback string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) (*store.MessagePersistData, error) {
	identifier, threadID, fallbackDate := mboxMessageFields(msg, opts.Identifier, groupFallback)
	return prepareMailSnapshot(ctx, st, sourceID, identifier, opts.AttachmentsDir, labelIDs, sourceMsgID, rawHash, msg.Raw, fallbackDate, log, threadID, opts.RelayedSenders)
}
