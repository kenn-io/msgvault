package importer

import (
	"cmp"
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
	// Export identifies the original export when mboxPath is an extracted member.
	Export string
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
	openItems, err := st.ListUnresolvedDirectoryItemErrors(ctx, src.ID, "import-mbox")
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
					} else if mcp.File != "" {
						return nil, fmt.Errorf("active mbox import is for a different file (%q), not %q; rerun with --no-resume to start fresh", cmp.Or(mcp.Export, mcp.File), ident)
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
		if err := saveMboxCheckpoint(st, syncID, cpFile, ident, &initialCheckpoint); err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("failed to save initial checkpoint", "error", err)
		}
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
	recordItem := func(id, status, message string) error {
		if err := startRun(); err != nil {
			return err
		}
		// Preserve the item outcome even if the import was interrupted while reading or ingesting it.
		if err := st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: id, Phase: "ingest", Status: status,
			ErrorKind: "mbox_ingest", ErrorMessage: message,
		}); err != nil {
			failSync(err.Error())
			return fmt.Errorf("record mbox item outcome: %w", err)
		}
		openErrors[id] = status == store.SyncRunItemStatusError
		return nil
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

	r := mbox.NewReaderWithMaxMessageBytes(f, opts.MaxMessageBytes)

	var lastCheckpointOffset int64
	checkpointBlocked := false
	hardErrors := false

	type pendingMboxMessage struct {
		Msg        *mbox.Message
		RawHash    string
		SourceMsg  string
		NextOffset int64
	}

	const (
		existsCheckBatchSize  = 200
		existsCheckBatchBytes = 32 << 20 // 32 MiB
	)

	var pending []pendingMboxMessage
	var pendingBytes int64
	groupLabelIDs := make(map[string]int64)

	var msgSeq int64

	var runErr error

	stopCancelled := func() {
		summary.FinalOffset = lastCheckpointOffset
		summary.Duration = time.Since(start)
		if syncID == 0 && lastCheckpointOffset > 0 {
			if runErr = startRun(); runErr != nil {
				return
			}
		}
		if err := saveMboxCheckpoint(st, syncID, cpFile, ident, &cp); err != nil {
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
				if runErr = recordItem("mbox-"+p.RawHash, store.SyncRunItemStatusError, labelErr.Error()); runErr != nil {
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

			if exists && !openErrors["mbox-"+p.RawHash] {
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

				// Track the processed offset for partial-file reporting.
				if !checkpointBlocked {
					lastCheckpointOffset = p.NextOffset
				}
				if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					if err := saveMboxCheckpoint(st, syncID, cpFile, ident, &cp); err != nil {
						cp.ErrorsCount++
						summary.Errors++
						log.Warn("failed to save checkpoint", "error", err)
					}
				}
				continue
			}

			alreadyExists := false
			var existingID int64
			if anyOK {
				existingID, alreadyExists = existingAny[p.SourceMsg]
			} else {
				one, err := st.MessageExistsBatchContext(ctx, src.ID, []string{p.SourceMsg})
				if err != nil {
					if openErrors["mbox-"+p.RawHash] {
						if ctx.Err() != nil {
							stopCancelled()
							return true
						}
						runErr = fmt.Errorf("find message for retry: %w", err)
						failSync(runErr.Error())
						return true
					}
					cp.ErrorsCount++
					summary.Errors++
					log.Warn("existence check failed (any); counting as added", "error", err)
				} else {
					existingID, alreadyExists = one[p.SourceMsg]
				}
			}

			if alreadyExists && openErrors["mbox-"+p.RawHash] {
				archivedLabels, err := st.MessageLabelIDsContext(ctx, existingID)
				if err != nil {
					cp.ErrorsCount++
					summary.Errors++
					if runErr = recordItem("mbox-"+p.RawHash, store.SyncRunItemStatusError, fmt.Sprintf("load labels for retry: %v", err)); runErr != nil {
						return true
					}
					checkpointBlocked, hardErrors = true, true
					continue
				}
				messageLabelIDs = append(messageLabelIDs, store.MissingLabelIDs(messageLabelIDs, archivedLabels)...)
			}
			if runErr = startRun(); runErr != nil {
				return true
			}
			if err := ingestFn(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir, messageLabelIDs, p.SourceMsg, p.RawHash, p.Msg, log); err != nil {
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("failed to ingest message", "source_msg", p.SourceMsg, "next_offset", p.NextOffset, "error", err)
				if runErr = recordItem("mbox-"+p.RawHash, store.SyncRunItemStatusError, err.Error()); runErr != nil {
					return true
				}
				checkpointBlocked = true
				hardErrors = true
				continue
			}
			if id := "mbox-" + p.RawHash; openErrors[id] {
				if runErr = recordItem(id, store.SyncRunItemStatusResolved, ""); runErr != nil {
					return true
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
			}

			if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
				if err := saveMboxCheckpoint(st, syncID, cpFile, ident, &cp); err != nil {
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

	readErrors := newMboxReadErrors(ident, cpFile, openErrors, recordItem)
	var readSeq int64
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
			location := fmt.Sprintf("%s, message %d", ident, readSeq)
			if ident != cpFile {
				location = fmt.Sprintf("%s, member %s, message %d", ident, filepath.Base(cpFile), readSeq)
			}
			if err := readErrors.record(readSeq, fmt.Sprintf("%s: %v", location, err)); err != nil {
				return summary, err
			}
			continue
		}

		// Compute stable IDs:
		// - rawHash: sha256(raw MIME), used for thread fallback and dedup
		// - sourceMsgID: mbox-{rawHash}-{seq}, or the key already stored for
		//   the same bytes, so reordered or extended exports skip known mail.
		msgSeq++
		sum := sha256.Sum256(msg.Raw)
		rawHash := hex.EncodeToString(sum[:])
		nextOffset := r.NextFromOffset()
		sourceMsgID := store.MboxMessageKey(rawHash, msgSeq)
		for _, p := range pending {
			if p.RawHash == rawHash {
				if flushPending() {
					return summary, runErr
				}
				break
			}
		}
		storedKey, err := st.MboxKeyByHash(ctx, src.ID, rawHash)
		if err != nil {
			cp.ErrorsCount++
			summary.Errors++
			checkpointBlocked, hardErrors = true, true
			log.Warn("failed to resolve mbox message ID", "error", err)
			if err := recordItem("mbox-"+rawHash, store.SyncRunItemStatusError, fmt.Sprintf("resolve mbox message ID: %v", err)); err != nil {
				return summary, err
			}
			continue
		}
		if storedKey != "" {
			sourceMsgID = storedKey
		}
		pending = append(pending, pendingMboxMessage{
			Msg:        msg,
			RawHash:    rawHash,
			SourceMsg:  sourceMsgID,
			NextOffset: nextOffset,
		})
		pendingBytes += int64(len(msg.Raw))

		if len(pending) >= existsCheckBatchSize || pendingBytes >= existsCheckBatchBytes {
			if flushPending() {
				return summary, runErr
			}
		}
	}

	if flushPending() {
		return summary, runErr
	}
	if ctx.Err() != nil {
		stopCancelled()
		return summary, runErr
	}
	// Only a complete reread can retire errors whose old positions disappeared.
	if err := readErrors.finish(); err != nil {
		return summary, err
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
	if err := saveMboxCheckpoint(st, syncID, cpFile, ident, &cp); err != nil {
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
	if err := st.CompleteSync(syncID, finalMsg); err != nil {
		return summary, fmt.Errorf("complete sync: %w", err)
	}

	return summary, nil
}

type mboxReadErrors struct {
	prefix     string
	prior      map[string]bool
	recordItem func(string, string, string) error
}

func newMboxReadErrors(export, member string, open map[string]bool, record func(string, string, string) error) *mboxReadErrors {
	// A replaced export keeps its path; a moved ZIP keeps its extracted member.
	pathHash := sha256.Sum256([]byte(export))
	cacheHash := sha256.Sum256([]byte(member))
	memberHash := sha256.Sum256([]byte(filepath.Base(member)))
	path := hex.EncodeToString(pathHash[:])
	cache := hex.EncodeToString(cacheHash[:])
	name := hex.EncodeToString(memberHash[:])
	r := &mboxReadErrors{prefix: fmt.Sprintf("mbox-read-%s-%s-%s-", path, cache, name), prior: make(map[string]bool), recordItem: record}
	for id, unresolved := range open {
		parts := strings.Split(id, "-")
		if unresolved && len(parts) == 6 && parts[0] == "mbox" && parts[1] == "read" && parts[4] == name && (parts[2] == path || parts[3] == cache) {
			r.prior[id] = true
		}
	}
	return r
}

func (r *mboxReadErrors) record(seq int64, message string) error {
	id := fmt.Sprintf("%s%d", r.prefix, seq)
	if err := r.recordItem(id, store.SyncRunItemStatusError, message); err != nil {
		return err
	}
	delete(r.prior, id)
	// Move the failure to the current identities before the next retry.
	for old := range r.prior {
		if strings.HasSuffix(old, fmt.Sprintf("-%d", seq)) {
			if err := r.recordItem(old, store.SyncRunItemStatusResolved, ""); err != nil {
				return err
			}
			delete(r.prior, old)
		}
	}
	return nil
}

func (r *mboxReadErrors) finish() error {
	for id := range r.prior {
		if err := r.recordItem(id, store.SyncRunItemStatusResolved, ""); err != nil {
			return err
		}
	}
	return nil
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

func saveMboxCheckpoint(st *store.Store, syncID int64, file, export string, cp *store.Checkpoint) error {
	if syncID == 0 {
		return nil
	}
	mcp := mboxCheckpoint{File: file}
	if export != file {
		mcp.Export = export
	}
	b, err := json.Marshal(mcp, json.Deterministic(true))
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
