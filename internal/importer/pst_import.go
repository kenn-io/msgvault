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

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"go.kenn.io/msgvault/internal/mime"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// PstImportOptions configures a PST import operation.
type PstImportOptions struct {
	// SourceType is the sources.source_type value. Defaults to "pst".
	SourceType string

	// Identifier is the email address for this source (required).
	Identifier string

	// SkipFolders is a list of folder names to skip (case-insensitive).
	// E.g. []string{"Deleted Items", "Junk Email", "Trash"}.
	SkipFolders []string

	// NoResume forces a fresh import even if an active sync run exists.
	NoResume bool

	// CheckpointInterval controls how often (in messages) to save progress.
	// Defaults to 200.
	CheckpointInterval int

	// AttachmentsDir controls where attachment files are written.
	// Empty string disables disk storage (messages still imported).
	AttachmentsDir string
	// RemoteImages is nil unless remote image archiving was explicitly enabled.
	RemoteImages   *remoteimage.Fetcher
	RelayedSenders []mime.RelayedSenderRule

	// MaxMessageBytes limits the total byte size (body + attachments) read
	// per message. Defaults to 128 MiB.
	MaxMessageBytes int64

	// IngestFunc allows tests to override message ingestion.
	IngestFunc func(
		ctx context.Context, st *store.Store,
		sourceID int64, identifier, attachmentsDir string,
		labelIDs []int64, sourceMsgID, rawHash string,
		raw []byte, fallbackDate time.Time,
		log *slog.Logger,
	) error

	// Logger defaults to slog.Default().
	Logger *slog.Logger
}

// PstImportSummary reports the results of a PST import.
type PstImportSummary struct {
	SourceID   int64
	WasResumed bool
	Duration   time.Duration

	FoldersTotal    int
	FoldersImported int

	MessagesProcessed int64
	MessagesAdded     int64
	MessagesUpdated   int64
	MessagesSkipped   int64
	Errors            int64
	HardErrors        bool
	// NotImported names each message, attachment set, or folder this archive
	// still leaves out, with the reason.
	NotImported []string
	// NeedsAttachments and NeedsImages say some of them miss attachments or
	// remote images, which a retry saves only with attachment storage on, and
	// for images, remote image archiving on too.
	NeedsAttachments bool
	NeedsImages      bool
}

// noteNeeds records the content an omission of the given kind still needs.
func (s *PstImportSummary) noteNeeds(kind string) {
	s.NeedsAttachments = s.NeedsAttachments || strings.Contains(kind, "attachment")
	s.NeedsImages = s.NeedsImages || strings.Contains(kind, "remote_image")
}

// noteFailedCheck records that the archive's messages couldn't be checked.
func (s *PstImportSummary) noteFailedCheck(archive string) {
	s.Errors++
	s.NotImported = append(s.NotImported, archive+": couldn't check what's already archived")
}

// pstCheckpoint tracks resume state for PST imports. ArchiveID is the
// content-based fingerprint from pstArchiveFingerprint and is the
// authoritative identity check during resume — path/inode comparisons
// can match a replaced file (same path, same inode after copy-over)
// whose bytes have changed, which would silently skip messages at the
// resumed offset.
type pstCheckpoint struct {
	File        string `json:"file"`
	ArchiveID   string `json:"archive_id,omitempty"`
	FolderIndex int    `json:"folder_index"`
	FolderPath  string `json:"folder_path"`
	MsgIndex    int64  `json:"msg_index"`
}

const defaultMaxPstMessageBytes int64 = 128 << 20 // 128 MiB

// ImportPst imports all email messages from a PST file into the msgvault database.
//
// Folder structure is preserved as labels. Non-email items (calendar, contacts,
// tasks) are skipped automatically. The import is resumable: if interrupted,
// rerunning with the same arguments continues from where it left off.
func ImportPst(
	ctx context.Context, st *store.Store, pstPath string, opts PstImportOptions,
) (retSummary *PstImportSummary, retErr error) {
	return importPstWithBatchSize(ctx, st, pstPath, opts, mailBatchSize)
}

func importPstWithBatchSize(
	ctx context.Context, st *store.Store, pstPath string, opts PstImportOptions, batchSize int,
) (retSummary *PstImportSummary, retErr error) {
	if opts.SourceType == "" {
		opts.SourceType = "pst"
	}
	if opts.Identifier == "" {
		return nil, errors.New("identifier is required")
	}
	if opts.CheckpointInterval <= 0 {
		opts.CheckpointInterval = 200
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxPstMessageBytes
	}

	ingestFn := opts.IngestFunc
	if ingestFn == nil {
		ingestFn = pstMessageIngester(opts.RemoteImages, opts.RelayedSenders)
	}

	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	start := time.Now()
	summary := &PstImportSummary{}

	absPath, err := filepath.Abs(pstPath)
	if err != nil {
		return nil, fmt.Errorf("abs path: %w", err)
	}
	cpFile := absPath
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		cpFile = resolved
	}

	// Per-archive fingerprint namespaces source_message_id so importing
	// multiple PST files into the same source can't collide on EntryIDs
	// (PST EntryIDs are only unique within a single archive). Derived from
	// the PST header bytes so the fingerprint is stable across re-imports of
	// the same file regardless of path, preserving idempotence.
	archiveID, err := pstArchiveFingerprint(absPath)
	if err != nil {
		return nil, fmt.Errorf("fingerprint pst: %w", err)
	}

	// Build skip-folder set (case-insensitive).
	skipFolders := make(map[string]bool, len(opts.SkipFolders))
	for _, f := range opts.SkipFolders {
		skipFolders[strings.ToLower(f)] = true
	}

	// Get or create source.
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
	rederive.Heal(ctx, slog.Default(), st, src)

	// Set display name to the PST filename so it appears in list-accounts / get_stats.
	pstBase := filepath.Base(absPath)
	if !src.DisplayName.Valid || src.DisplayName.String == "" {
		if err := st.UpdateSourceDisplayNameContext(ctx, src.ID, pstBase); err == nil {
			src.DisplayName.Valid = true
			src.DisplayName.String = pstBase
		} else if !isImportCancellation(ctx, err) {
			log.Warn("failed to set source display name", "error", err)
		}
	}

	// Resume or start sync.
	var (
		syncID int64
		cp     store.Checkpoint
		resume pstCheckpoint
	)

	if !opts.NoResume {
		active, err := st.GetLatestCheckpointedSyncByType(ctx, src.ID, "import-pst")
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return nil, fmt.Errorf("check resumable sync: %w", err)
		}
		if active != nil {
			cp.MessagesProcessed = active.MessagesProcessed
			cp.MessagesAdded = active.MessagesAdded
			cp.MessagesUpdated = active.MessagesUpdated
			cp.ErrorsCount = active.ErrorsCount
			if active.CursorBefore.Valid && active.CursorBefore.String != "" {
				var saved pstCheckpoint
				if err := json.Unmarshal([]byte(active.CursorBefore.String), &saved); err == nil {
					sameFile := saved.File == absPath || saved.File == cpFile
					if !sameFile && saved.File != "" {
						if curInfo, err := os.Stat(absPath); err == nil { // #nosec G703 -- The local CLI caller selects the PST file to import.
							if cpInfo, err := os.Stat(saved.File); err == nil && os.SameFile(curInfo, cpInfo) {
								sameFile = true
							}
						}
					}
					// If the checkpoint records an ArchiveID and it
					// differs from the current file's fingerprint, the
					// PST at this path has been replaced (e.g.,
					// re-exported from the mail client). Path/inode
					// equality is not sufficient — a copy-over can keep
					// the same path and inode while the byte content
					// changes, which would otherwise resume at an offset
					// that points into different messages and silently
					// skip everything before it. Treat as a user-
					// initiated restart: drop the offsets, log loudly,
					// and re-import from the beginning.
					archiveChanged := saved.ArchiveID != "" && saved.ArchiveID != archiveID
					if sameFile && archiveChanged {
						log.Warn("pst archive fingerprint changed since last checkpoint; restarting from the beginning",
							"file", absPath,
							"saved_archive_id", saved.ArchiveID,
							"current_archive_id", archiveID,
						)
						summary.WasResumed = false
					} else if sameFile {
						resume = saved
						cp.PageToken = active.CursorBefore.String
						summary.WasResumed = true
						log.Info("resuming pst import",
							"file", absPath,
							"folder_index", resume.FolderIndex,
							"msg_index", resume.MsgIndex,
						)
					} else if active.Status == store.SyncStatusCancelled || active.WasAbandoned() {
						cp = store.Checkpoint{}
					} else if saved.File != "" {
						return nil, fmt.Errorf("active pst import is for %q, not %q; rerun with --no-resume", saved.File, absPath)
					}
				}
			}
		}
	}

	syncID, err = execution.StartSyncContext(ownershipCtx, "import-pst", "")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	st = st.ScopedToSync(src.ID, syncID)
	interrupted := false

	failSync := func(msg string) {
		if fsErr := st.FailSync(syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}

	// Sources shows each omission of this archive until a complete, error-free
	// import of it. While any remain, archived messages are imported again so
	// that import retries their missing content.
	messagePrefix, folderPrefix := fmt.Sprintf("pst-%s-", archiveID), fmt.Sprintf("pst-folder-%s-", archiveID)
	unresolvedBefore, err := st.ListUnresolvedSyncItemErrors(ownershipCtx, src.ID)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("list unresolved pst items: %w", err)
	}
	unresolvedHere := make(map[string]store.SyncRunItem)
	for _, item := range unresolvedBefore {
		if strings.HasPrefix(item.SourceMessageID, messagePrefix) || strings.HasPrefix(item.SourceMessageID, folderPrefix) {
			unresolvedHere[item.SourceMessageID] = item
		}
	}
	retryArchive := len(unresolvedHere) > 0
	earlierOmission := func(msgID string) bool {
		_, message := unresolvedHere[msgID]
		_, attachments := unresolvedHere[msgID+"#attachments"]
		_, saving := unresolvedHere[msgID+"#saving"]
		return message || attachments || saving
	}
	var (
		hardErrors        bool
		checkpointBlocked bool
		// incompleteRead notes a read error that left an archived message alone.
		// The archive still wasn't read cleanly, so earlier omissions stay.
		incompleteRead bool
	)
	reported, resolved := make(map[string]bool), make(map[string]bool)
	defer func() {
		if interrupted {
			if err := st.CancelSyncWithCheckpoint(ownershipCtx, syncID, &cp); err != nil && !errors.Is(err, store.ErrSyncRunSuperseded) {
				retErr = errors.Join(retErr, fmt.Errorf("save cancellation checkpoint: %w", err))
			}
		}
	}()
	// A retry saves archived messages again, which can move a reply out of a
	// conversation an earlier import joined, so an interrupted retry still
	// threads what it saved.
	defer func() {
		if retryArchive && ctx.Err() != nil {
			if err := finishPstThreads(context.WithoutCancel(ctx), st, src.ID); err != nil {
				log.Warn("failed to thread pst messages", "error", err)
			}
		}
	}()
	// Every summary lists the earlier omissions this run didn't settle, including an interrupted run's.
	defer func() {
		for _, id := range slices.Sorted(maps.Keys(unresolvedHere)) {
			if item := unresolvedHere[id]; !reported[id] && !resolved[id] {
				summary.NotImported = append(summary.NotImported, item.ErrorMessage+": "+pstOmissionReasons[store.UnresolvedBaseKind(item.ErrorKind)])
				summary.noteNeeds(item.ErrorKind)
			}
		}
	}()
	omit := func(id, kind, where string) (recorded bool) {
		cp.ErrorsCount++
		summary.Errors++
		summary.NotImported = append(summary.NotImported, where+": "+pstOmissionReasons[store.UnresolvedBaseKind(kind)])
		reported[id] = true
		kind = failureKind(kind, unresolvedHere[id].ErrorKind)
		summary.noteNeeds(kind)
		if err := st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: id, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: kind, ErrorMessage: where}); err != nil {
			// Sources can't show it, so the run fails, and a resume comes back to it.
			hardErrors = true
			checkpointBlocked = true
			log.Warn("failed to record pst omission", "error", err)
			return false
		}
		return true
	}
	folderWhere := func(path string) string { return pstBase + " › " + pstFolderName(path) }

	// Save initial checkpoint only for new syncs; resuming preserves the existing cursor.
	if !summary.WasResumed {
		if err := savePstCheckpoint(st, syncID, cpFile, archiveID, 0, "", 0, &cp); err != nil {
			log.Warn("failed to save initial checkpoint", "error", err)
		}
	}

	// Open PST file.
	pstFile, err := pstreader.Open(absPath)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("open pst: %w", err)
	}
	defer func() { _ = pstFile.Close() }()

	// Collect all email folders in traversal order.
	type folderRecord struct {
		Entry  pstreader.FolderEntry
		Folder *pstlib.Folder
	}
	var folders []folderRecord

	if err := walkPstFolders(pstFile, func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		if skipFolders[strings.ToLower(entry.Name)] {
			log.Debug("skipping folder", "path", entry.Path)
			return nil
		}
		// Only collect folders that may contain messages.
		if folder.MessageCount > 0 {
			f := *folder // copy value
			folders = append(folders, folderRecord{Entry: entry, Folder: &f})
		}
		return nil
	}, func(entry pstreader.FolderEntry, row int, err error) {
		if row < 0 {
			omit(pstFolderItemID(folderPrefix, entry, "#subfolders"), "pst_subfolders_unreadable", folderWhere(entry.Path))
		} else {
			omit(pstFolderItemID(folderPrefix, entry, fmt.Sprintf("#subfolder-%d", row)), "pst_subfolder_unreadable",
				fmt.Sprintf("%s › subfolder %d", folderWhere(entry.Path), row+1))
		}
		log.Warn("read subfolders failed", "path", entry.Path, "row", row, "error", err)
	}); err != nil {
		// The archive's folders can't be read at all, which Sources lists too.
		omit(folderPrefix+"#folders", "pst_folders_unreadable", pstBase)
		if err := st.UpdateSyncCheckpoint(syncID, &cp); err != nil {
			log.Warn("failed to save final counts", "error", err)
		}
		failSync(err.Error())
		summary.HardErrors = true
		return summary, fmt.Errorf("walk folders: %w", err)
	}

	summary.FoldersTotal = len(folders)

	// Validate resume folder still matches. Check whenever FolderPath is set,
	// including index 0, so a path change in the first folder is caught.
	if summary.WasResumed && resume.FolderPath != "" {
		if resume.FolderIndex >= len(folders) {
			log.Warn("resume folder index out of range; restarting from beginning",
				"saved_index", resume.FolderIndex,
				"folder_count", len(folders),
			)
			resume.FolderIndex = 0
			resume.MsgIndex = 0
		} else if folders[resume.FolderIndex].Entry.Path != resume.FolderPath {
			log.Warn("resume folder path mismatch; restarting from beginning",
				"saved_path", resume.FolderPath,
				"actual_path", folders[resume.FolderIndex].Entry.Path,
			)
			resume.FolderIndex = 0
			resume.MsgIndex = 0
		}
	}

	// Batching constants (same as MBOX/EMLX importers).
	batchSize = min(batchSize, opts.CheckpointInterval)

	type pendingPstMessage struct {
		Raw         []byte
		RawHash     string
		SourceMsgID string
		Where       string
		// AttachmentKind names attachments left out of Raw, recorded before the message is saved.
		AttachmentKind string
		HasAttachments bool
		FallbackDate   time.Time
		LabelID        int64
		FolderIndex    int
		FolderPath     string
		MsgIndex       int64
	}

	var (
		pending       []pendingPstMessage
		pendingBytes  int64
		currentMsgIdx int64
	)

	saveCp := func(fi int, fp string, mi int64) {
		if checkpointBlocked {
			return
		}
		if err := savePstCheckpoint(st, syncID, cpFile, archiveID, fi, fp, mi, &cp); err != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("failed to save checkpoint", "error", err)
		}
	}

	// A clean batch commits the threading facts with the messages. Repairs,
	// incomplete reads, and downloads still need per-message saving markers.
	saveNew := func(existing, withRaw map[string]int64, candidates map[string]bool) []bool {
		if retryArchive || opts.IngestFunc != nil || opts.RemoteImages != nil {
			return nil
		}
		batch := make([]*store.MessagePersistData, 0, len(pending))
		seen := make(map[string]bool)
		saved := make([]bool, len(pending))
		for i, p := range pending {
			if ctx.Err() != nil {
				return nil
			}
			if _, archived := existing[p.SourceMsgID]; archived || seen[p.SourceMsgID] || candidates[p.SourceMsgID] {
				continue
			}
			seen[p.SourceMsgID] = true
			if p.AttachmentKind != "" {
				continue
			}
			var labels []int64
			if p.LabelID != 0 {
				labels = []int64{p.LabelID}
			}
			data, err := prepareMailSnapshot(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir, labels, p.SourceMsgID, p.RawHash, p.Raw, p.FallbackDate, log, "", opts.RelayedSenders)
			if err != nil {
				continue
			}
			headers, key := pstThreadHeaders(p.Raw)
			if headers.MessageID != data.Message.RFC822MessageID.String {
				continue
			}
			metadata, err := store.EmailThreadMetadata(headers.InReplyTo, key)
			if err != nil {
				continue
			}
			if metadata.Valid {
				data.Metadata = &metadata
			}
			batch = append(batch, data)
			saved[i] = true
		}
		if len(batch) == 0 {
			return nil
		}
		ids, err := st.PersistMessagesContext(ctx, batch)
		if err != nil {
			if ctx.Err() == nil {
				log.Warn("failed to save PST batch; retrying individually", "error", err)
			}
			return nil
		}
		summary.MessagesProcessed += int64(len(batch))
		summary.MessagesAdded += int64(len(batch))
		// Later copies in this group must see the newly archived message.
		for i, data := range batch {
			withRaw[data.Message.SourceMessageID] = ids[i]
		}
		return saved
	}

	flushPending := func() (stop bool) {
		if len(pending) == 0 {
			return false
		}
		stopAt := func(i int) {
			interrupted = true
			if i > 0 {
				lastProcessed := pending[i-1]
				saveCp(lastProcessed.FolderIndex, lastProcessed.FolderPath, lastProcessed.MsgIndex)
			}
			summary.Duration = time.Since(start)
		}
		if ctx.Err() != nil {
			stopAt(0)
			return true
		}

		ids := make([]string, len(pending))
		for i, p := range pending {
			ids[i] = p.SourceMsgID
		}

		// Saving without knowing what's archived could add mail twice, so a
		// failed check fails the run for a rerun to repeat.
		failCheck := func(err error) (stop bool) {
			cp.ErrorsCount++
			summary.noteFailedCheck(pstBase)
			hardErrors = true
			summary.Duration = time.Since(start)
			log.Warn("existence check failed", "error", err)
			if err := failPstRun(ctx, st, src.ID, syncID, &cp, err.Error(), log); err != nil {
				log.Warn("failed to record sync failure", "error", err)
			}
			return true
		}

		existingWithRaw, errWithRaw := st.MessageExistsWithRawBatchContext(ctx, src.ID, ids)
		if ctx.Err() != nil {
			stopAt(0)
			return true
		}
		if errWithRaw != nil {
			return failCheck(errWithRaw)
		}

		existingAny, errAny := st.MessageExistsBatchContext(ctx, src.ID, ids)
		if ctx.Err() != nil {
			stopAt(0)
			return true
		}
		if errAny != nil {
			return failCheck(errAny)
		}

		// candidates are the messages new to this archive whose Message-ID others
		// saved. Each is compared in turn below, after the files before it are added.
		candidates := make(map[string]bool)
		for _, p := range pending {
			if _, archived := existingAny[p.SourceMsgID]; archived {
				continue
			}
			rfcID, _, _ := mime.ParseThreadingHeaders(p.Raw)
			copies, err := st.PstCopiesByMessageIDContext(ctx, src.ID, rfcID, messagePrefix)
			if ctx.Err() != nil {
				stopAt(0)
				return true
			}
			if err != nil {
				return failCheck(err)
			}
			if len(copies) > 0 {
				candidates[p.SourceMsgID] = true
			}
		}
		before := cp.MessagesProcessed
		saved := saveNew(existingAny, existingWithRaw, candidates)
		for i, p := range pending {
			if saved != nil && saved[i] {
				cp.MessagesProcessed++
				cp.MessagesAdded++
				continue
			}
			if ctx.Err() != nil {
				stopAt(i)
				return true
			}

			var earlier []int64
			var files []mime.Attachment
			if candidates[p.SourceMsgID] {
				var err error
				earlier, files, err = earlierPstCopies(ctx, st, src.ID, messagePrefix, p.Raw, p.FallbackDate)
				if err == nil && len(earlier) == 0 {
					// Another folder in this batch can list the same message.
					var found map[string]int64
					found, err = st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{p.SourceMsgID})
					maps.Copy(existingWithRaw, found)
				}
				if ctx.Err() != nil {
					stopAt(i)
					return true
				}
				if err != nil {
					return failCheck(err)
				}
			}

			cp.MessagesProcessed++
			summary.MessagesProcessed++

			if len(earlier) > 0 {
				if p.AttachmentKind != "" && !omit(p.SourceMsgID+"#attachments", p.AttachmentKind, p.Where) {
					continue
				}
				if err := updateEarlierCopy(ctx, st, earlier, p.LabelID, files, opts.AttachmentsDir, log, opts.RemoteImages); err != nil {
					if errors.Is(err, context.Canceled) && ctx.Err() != nil && OnlyErrorsOf(err, context.Canceled) {
						stopAt(i)
						return true
					}
					omit(p.SourceMsgID, importErrorKind("pst", err), p.Where)
					checkpointBlocked = true
					hardErrors = true
					log.Warn("update earlier copy", "source_msg_id", p.SourceMsgID, "error", err)
					continue
				}
				summary.MessagesSkipped++
				continue
			}

			// Re-import repairs header facts while preserving archived content.
			existingID, exists := existingWithRaw[p.SourceMsgID]
			// A retry imports archived messages again, except one that reads
			// short now, so its archived copy is never cut down.
			retry := retryArchive && p.AttachmentKind == ""
			if exists && !retry {
				if p.AttachmentKind != "" {
					incompleteRead = true
				}
				if err := recordPstMessageHeadersByID(ctx, st, src.ID, existingID, p.Raw); err != nil {
					if errors.Is(err, context.Canceled) && ctx.Err() != nil {
						stopAt(i)
						return true
					}
					cp.ErrorsCount++
					summary.Errors++
					checkpointBlocked = true
					hardErrors = true
					log.Warn("repair PST message headers", "error", err)
					continue
				}
				summary.MessagesSkipped++
				if p.LabelID != 0 {
					// The header repair above has committed and a cancel will
					// checkpoint at this message, so a resume never revisits it.
					// Restore its folder label even after a cancel.
					if err := st.AddMessageLabels(context.WithoutCancel(ctx), existingID, []int64{p.LabelID}); err != nil {
						log.Warn("add labels to existing message", "error", err)
					}
				}
				continue
			}

			_, alreadyExists := existingAny[p.SourceMsgID]

			lblIDs := []int64{}
			if p.LabelID != 0 {
				lblIDs = []int64{p.LabelID}
			}
			var err error
			if exists {
				// A retry keeps the labels the archived message already has.
				var current []int64
				current, err = st.MessageLabelIDsContext(ctx, existingID)
				lblIDs = slices.Concat(current, store.MissingLabelIDs(current, lblIDs))
			}
			// Record left-out attachments before saving the message without
			// them, so a saved message never looks complete when they're missing.
			if err == nil && p.AttachmentKind != "" && !omit(p.SourceMsgID+"#attachments", p.AttachmentKind, p.Where) {
				checkpointBlocked = true
				continue
			}
			// Saving a message stores its attachments and images after it
			// commits. Record that work as pending first, so a save whose
			// failure can't be recorded still shows in Sources and is retried.
			savingID := p.SourceMsgID + "#saving"
			saving := "pst_ingest"
			if err == nil && opts.AttachmentsDir != "" {
				switch {
				case p.HasAttachments && opts.RemoteImages != nil:
					saving = "pst_attachment_remote_image"
				case p.HasAttachments:
					saving = "pst_attachment"
				case opts.RemoteImages != nil:
					saving = "pst_remote_image"
				}
			}
			if err == nil {
				if recErr := st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: savingID, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: failureKind(saving, unresolvedHere[savingID].ErrorKind), ErrorMessage: p.Where}); recErr != nil {
					log.Warn("failed to record pending pst content", "error", recErr)
					cp.ErrorsCount++
					summary.Errors++
					summary.NotImported = append(summary.NotImported, p.Where+": "+pstOmissionReasons["pst_ingest"])
					reported[savingID] = true
					checkpointBlocked = true
					hardErrors = true
					continue
				}
			}
			// settleSaving clears the pending work once it's done or recorded
			// as an omission. One left from an earlier import waits for a
			// complete import, like any omission.
			settleSaving := func() {
				if _, earlier := unresolvedHere[savingID]; saving == "" || earlier {
					return
				}
				if err := st.RecordSyncRunItemContext(ownershipCtx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: savingID, Phase: "ingest", Status: store.SyncRunItemStatusResolved}); err != nil {
					log.Warn("failed to clear pending pst content", "error", err)
				}
			}
			if err == nil {
				err = ingestFn(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir,
					lblIDs, p.SourceMsgID, p.RawHash, p.Raw, p.FallbackDate, log)
			}
			if err == nil {
				settleSaving()
			}
			if err != nil {
				if errors.Is(err, context.Canceled) && ctx.Err() != nil && OnlyErrorsOf(err, context.Canceled) {
					stopAt(i)
					return true
				}
				log.Warn("failed to ingest message", "source_msg_id", p.SourceMsgID, "error", err)
				if exists && !earlierOmission(p.SourceMsgID) {
					// The archived copy was complete and stays, but this read
					// wasn't clean, so earlier omissions stay too.
					cp.ErrorsCount++
					summary.Errors++
					incompleteRead = true
					settleSaving()
					if !isEmlxRetryable(err) {
						checkpointBlocked = true
						hardErrors = true
					}
					continue
				}
				// A message saved without its attachments still needs them.
				if omit(p.SourceMsgID, failureKind(importErrorKind("pst", err), p.AttachmentKind), p.Where) {
					settleSaving()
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
		}
		if interval := int64(opts.CheckpointInterval); before/interval != cp.MessagesProcessed/interval {
			last := pending[len(pending)-1]
			saveCp(last.FolderIndex, last.FolderPath, last.MsgIndex)
		}

		clear(pending)
		pending = pending[:0]
		pendingBytes = 0
		// Keep checkpoint blocking across batches. A message that failed repair or
		// ingestion remains unprocessed, so later checkpoints must not move past it.
		return false
	}

	// Process each folder.
	labelCache := make(map[string]int64) // path → label ID

	for fi, fr := range folders {
		if ctx.Err() != nil {
			break
		}

		// Resume: skip folders we've already completed.
		if summary.WasResumed && fi < resume.FolderIndex {
			continue
		}
		currentMsgIdx = 0

		entry := fr.Entry
		folder := fr.Folder

		log.Debug("processing folder", "path", entry.Path, "count", entry.MsgCount)

		// Ensure label for this folder.
		labelID, ok := labelCache[entry.Path]
		if !ok {
			lid, err := st.EnsureLabel(ctx, src.ID, entry.Path, entry.Name, "user")
			if err != nil && ctx.Err() == nil {
				cp.ErrorsCount++
				summary.Errors++
				log.Warn("ensure label failed", "path", entry.Path, "error", err)
				lid = 0
			}
			labelCache[entry.Path] = lid
			labelID = lid
		}

		msgIter, err := folder.GetMessageIterator()
		if err != nil {
			omit(pstFolderItemID(folderPrefix, entry, ""), "pst_folder_unreadable", folderWhere(entry.Path))
			log.Warn("get message iterator failed", "path", entry.Path, "error", err)
			continue
		}

		summary.FoldersImported++

		for msgIter.Next() {
			if ctx.Err() != nil {
				break
			}

			currentMsgIdx++

			// Resume: skip messages already processed in the resumed folder.
			if summary.WasResumed && fi == resume.FolderIndex && currentMsgIdx <= resume.MsgIndex {
				continue
			}

			msg := msgIter.Value()

			entry, extractErr := extractPstMessage(msg, folder.Name, opts.MaxMessageBytes)
			if errors.Is(extractErr, pstreader.ErrNotEmail) {
				// Not an email (calendar, contact, task, etc.) — skip silently.
				continue
			}

			// PST EntryIDs are unique only within a single PST file, so a bare
			// "pst-<EntryID>" key would collide across archives sharing one
			// source. Prefix with the archive fingerprint to keep dedup
			// idempotent for re-imports of the same file while isolating
			// different files imported under the same identifier.
			sourceMsgID := messagePrefix + entry.EntryID
			where := fmt.Sprintf("%s › %q in %s", pstBase, entry.Subject, pstFolderName(fr.Entry.Path))
			// An archived copy needs nothing from a message that can't be read
			// now, unless it still misses content from an earlier import.
			archivedComplete := func() bool {
				if earlierOmission(sourceMsgID) {
					return false
				}
				found, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{sourceMsgID})
				_, ok := found[sourceMsgID]
				if err == nil && ok {
					incompleteRead = true
					return true
				}
				return false
			}

			if extractErr != nil {
				kind := "pst_build_failed"
				if errors.Is(extractErr, pstreader.ErrBodyTooLarge) {
					kind = "pst_too_large"
				}
				if !archivedComplete() {
					omit(sourceMsgID, kind, where)
				}
				log.Warn("extract PST message failed", "entry_id", entry.EntryID, "error", extractErr)
				continue
			}

			attachments, err := readPstAttachments(msg, opts.MaxMessageBytes)
			attachmentKind := pstAttachmentFailure(err)
			if attachmentKind != "" && attachmentKind != "pst_attachments_too_large" {
				log.Warn("read attachments failed", "entry_id", entry.EntryID, "error", err)
			}

			raw, err := pstreader.BuildRFC5322(entry, attachments)
			if err == nil && attachmentKind != "" && len(attachments) > 0 && opts.MaxMessageBytes > 0 && int64(len(raw)) > opts.MaxMessageBytes {
				// MIME encoding can push a partial read over the limit. Keep the message text.
				attachments, attachmentKind = nil, strings.Replace(attachmentKind, "_unreadable", "_mixed", 1)
				raw, err = pstreader.BuildRFC5322(entry, nil)
			}
			if err != nil {
				if !archivedComplete() {
					omit(sourceMsgID, failureKind("pst_build_failed", attachmentKind), where)
				}
				log.Warn("build RFC5322 failed", "entry_id", entry.EntryID, "error", err)
				continue
			}

			if opts.MaxMessageBytes > 0 && int64(len(raw)) > opts.MaxMessageBytes {
				if !archivedComplete() {
					omit(sourceMsgID, failureKind("pst_too_large", attachmentKind), where)
				}
				log.Warn("message exceeds size limit; skipping",
					"entry_id", entry.EntryID,
					"size", len(raw),
					"limit", opts.MaxMessageBytes,
				)
				continue
			}

			sum := sha256.Sum256(raw)
			rawHash := hex.EncodeToString(sum[:])

			fallbackDate := entry.SentAt
			if fallbackDate.IsZero() {
				fallbackDate = entry.ReceivedAt
			}
			if fallbackDate.IsZero() {
				fallbackDate = entry.CreationTime
			}

			pending = append(pending, pendingPstMessage{
				Raw:            raw,
				RawHash:        rawHash,
				SourceMsgID:    sourceMsgID,
				Where:          where,
				AttachmentKind: attachmentKind,
				HasAttachments: len(attachments) > 0,
				FallbackDate:   fallbackDate,
				LabelID:        labelID,
				FolderIndex:    fi,
				FolderPath:     fr.Entry.Path,
				MsgIndex:       currentMsgIdx,
			})
			pendingBytes += int64(len(raw))

			if len(pending) >= batchSize || pendingBytes >= mailBatchBytes {
				if stop := flushPending(); stop {
					summary.HardErrors = hardErrors
					return summary, nil
				}
			}
		}

		if err := msgIter.Err(); err != nil {
			omit(pstFolderItemID(folderPrefix, fr.Entry, ""), "pst_folder_unreadable", folderWhere(fr.Entry.Path))
			log.Warn("message iterator error", "path", fr.Entry.Path, "error", err)
		}
	}

	// Flush any remaining messages.
	if stop := flushPending(); stop {
		summary.HardErrors = hardErrors
		return summary, nil
	}

	summary.Duration = time.Since(start)
	summary.HardErrors = hardErrors

	// Keep the last checkpoint for a later resume.
	if ctx.Err() != nil {
		interrupted = true
		return summary, nil
	}
	finalMsg := fmt.Sprintf("folders:%d messages:%d", summary.FoldersImported, summary.MessagesProcessed)
	if hardErrors {
		if err := failPstRun(ctx, st, src.ID, syncID, &cp, fmt.Sprintf("completed with %d errors", cp.ErrorsCount), log); err != nil {
			return summary, fmt.Errorf("fail sync: %w", err)
		}
		return summary, nil
	}

	if err := finishPstThreads(ctx, st, src.ID); err != nil {
		if ctx.Err() != nil {
			interrupted = true
			return summary, nil
		}
		failSync(err.Error())
		return summary, err
	}
	// A complete, error-free import of every folder settles the archive's
	// earlier omissions, once the storage their missing content needs is on,
	// as the import finishes. Otherwise they stay listed with this run's.
	var settled []string
	if !summary.WasResumed && len(skipFolders) == 0 && summary.Errors == 0 && !incompleteRead {
		for _, id := range slices.Sorted(maps.Keys(unresolvedHere)) {
			if settlesOnRetry(unresolvedHere[id].ErrorKind, opts.RemoteImages, opts.AttachmentsDir) {
				settled = append(settled, id)
			}
		}
	}
	if err := st.CompleteSyncResolvingContext(ctx, syncID, finalMsg, settled); err != nil {
		if ctx.Err() != nil {
			interrupted = true
			return summary, nil
		}
		return summary, fmt.Errorf("complete sync: %w", err)
	}
	for _, id := range settled {
		resolved[id] = true
	}

	return summary, nil
}

// finishPstThreads links replies to archived parents and joins split
// conversations after every folder is imported, so replies that appear before
// their parents in the file still thread.
func finishPstThreads(ctx context.Context, st *store.Store, sourceID int64) error {
	if err := st.ResolveEmailReplyParentsContext(ctx, sourceID, 0, nil); err != nil {
		return fmt.Errorf("resolve PST email replies: %w", err)
	}
	if err := st.ReconcilePstEmailThreadsContext(ctx, sourceID); err != nil {
		return fmt.Errorf("reconcile PST email threads: %w", err)
	}
	return nil
}

// failPstRun ends a run with errors. It first threads what the run saved, since
// saving a message again can move it out of a conversation an earlier import
// joined.
func failPstRun(
	ctx context.Context, st *store.Store, sourceID, syncID int64,
	cp *store.Checkpoint, msg string, log *slog.Logger,
) error {
	if err := threadPstMessages(context.WithoutCancel(ctx), st, sourceID); err != nil {
		log.Warn("failed to thread pst messages", "error", err)
	}
	// Keep the run's error count with the last safe cursor, so Sources shows a
	// partial import rather than a failed one.
	if err := st.UpdateSyncCheckpoint(syncID, cp); err != nil {
		log.Warn("failed to save final counts", "error", err)
	}
	return st.FailSync(syncID, msg)
}

// walkPstFolders lets tests fail reading the folder tree, which a sound PST fixture can't.
var walkPstFolders = (*pstreader.File).WalkFoldersReportingSkips

// threadPstMessages lets tests cancel an import while a failed run threads its messages.
var threadPstMessages = finishPstThreads

// readPstAttachments lets tests fail attachment reads, which a sound PST fixture can't.
var readPstAttachments = pstreader.ReadAttachments

// extractPstMessage lets tests fail message body extraction, which a sound PST fixture can't.
var extractPstMessage = pstreader.ExtractMessage

func pstAttachmentFailure(err error) string {
	if err == nil {
		return ""
	}
	if !errors.Is(err, pstreader.ErrAttachmentsOverLimit) {
		return "pst_attachments_unreadable"
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok && len(joined.Unwrap()) > 1 {
		return "pst_attachments_mixed"
	}
	return "pst_attachments_too_large"
}

// pstOmissionReasons gives the reason the import summary shows for each omission kind.
var pstOmissionReasons = map[string]string{
	"pst_ingest":                  "couldn't save the message",
	"pst_attachment":              "couldn't save the attachments",
	"pst_remote_image":            "couldn't save the remote images",
	"pst_attachment_remote_image": "couldn't save the attachments and remote images",
	"pst_build_failed":            "couldn't convert the message",
	"pst_too_large":               "the message is over the size limit",
	"pst_attachments_too_large":   "some attachments are over the size limit",
	"pst_attachments_unreadable":  "couldn't read some attachments",
	"pst_attachments_mixed":       "couldn't read some attachments; others are over the size limit",
	"pst_folder_unreadable":       "couldn't read the folder's messages",
	"pst_folders_unreadable":      "couldn't read its folders",
	"pst_subfolders_unreadable":   "couldn't read its subfolders",
	"pst_subfolder_unreadable":    "couldn't read the folder",
}

// pstFolderItemID names a folder's omission by its node ID, since two
// folders can share a path, and "#" in a name could pass for a suffix.
func pstFolderItemID(prefix string, folder pstreader.FolderEntry, suffix string) string {
	return fmt.Sprintf("%s%d%s", prefix, folder.ID, suffix)
}

// pstFolderName drops the root folder and top-of-store levels every PST mail folder path starts with.
func pstFolderName(path string) string {
	if parts := strings.SplitN(path, "/", 3); len(parts) == 3 {
		return parts[2]
	}
	return path
}

// pstArchiveFingerprint returns a short stable identifier for a PST file,
// derived from a SHA-256 over its first 4 KiB. The PST header in that range
// embeds counters (next BID, next NID, root NIDs) that differ across files
// even when generated from the same template, so the prefix uniquely
// distinguishes archives. Re-importing the same bytes yields the same
// fingerprint regardless of path, preserving idempotence.
func pstArchiveFingerprint(path string) (string, error) {
	f, err := os.Open(path) // #nosec G703 -- The local CLI caller selects the PST file to fingerprint.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	var buf [4096]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}

	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:6]), nil
}

func savePstCheckpoint(st *store.Store, syncID int64, file, archiveID string, folderIndex int, folderPath string, msgIndex int64, cp *store.Checkpoint) error {
	b, err := json.Marshal(pstCheckpoint{
		File:        file,
		ArchiveID:   archiveID,
		FolderIndex: folderIndex,
		FolderPath:  folderPath,
		MsgIndex:    msgIndex,
	}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal checkpoint: %w", err)
	}
	cp.PageToken = string(b)
	return st.UpdateSyncCheckpoint(syncID, cp)
}
