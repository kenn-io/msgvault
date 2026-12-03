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
	stdmime "mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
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
	FailedItems       []string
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
	return importPstWithBatchSize(ctx, st, pstPath, opts, 200)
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
	folderArchiveID := pstFolderArchiveID(cpFile)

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
		if err := st.UpdateSourceDisplayNameContext(ctx, src.ID, pstBase); err != nil {
			log.Warn("failed to set source display name", "error", err)
		} else {
			src.DisplayName.Valid = true
			src.DisplayName.String = pstBase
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

	failSync := func(msg string) {
		if fsErr := st.FailSync(syncID, msg); fsErr != nil {
			log.Warn("failed to record sync failure", "error", fsErr)
		}
	}

	if err := initializePstCheckpoint(st, syncID, cpFile, archiveID, summary.WasResumed, &cp); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("save initial checkpoint: %w", err)
	}
	unresolvedItems, err := listPstUnresolved(context.WithoutCancel(ctx), st, src.ID, syncID, archiveID, folderArchiveID) // Preserve the interrupted import's summary.
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("list unresolved import items: %w", err)
	}
	unresolved := make(map[string]bool, len(unresolvedItems))
	archiveUnresolved := false
	heldAttachments := make(map[string][]store.SyncRunItem)
	missingMessages := make(map[string][]string)
	for _, item := range unresolvedItems {
		unresolved[item.SourceMessageID] = true
		if strings.HasPrefix(item.SourceMessageID, "pst-"+archiveID+"-") {
			messageID, _, _ := strings.Cut(item.SourceMessageID, "#")
			missingMessages[messageID] = append(missingMessages[messageID], item.SourceMessageID)
		}
		if strings.HasPrefix(item.SourceMessageID, "pst-"+archiveID+"-") || strings.HasPrefix(item.SourceMessageID, "pst-folder-"+folderArchiveID+"-") || strings.HasPrefix(item.SourceMessageID, "pst-folder-messages-"+folderArchiveID+"-") {
			archiveUnresolved = true
		}
		if messageID, _, ok := strings.Cut(item.SourceMessageID, "#"); ok {
			heldAttachments[messageID] = append(heldAttachments[messageID], item)
		}
	}
	var checkpointBlocked, hardErrors bool
	var ledgerErr error
	reported := make(map[string]bool)
	resolved := make(map[string]bool)
	recordItem := func(key, kind, message string) error {
		reported[key] = true
		cp.ErrorsCount++
		summary.Errors++
		summary.FailedItems = append(summary.FailedItems, message)
		err := st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: key, Phase: "ingest",
			Status: store.SyncRunItemStatusError, ErrorKind: kind, ErrorMessage: message,
		})
		if err != nil {
			checkpointBlocked, hardErrors = true, true
			ledgerErr = errors.Join(ledgerErr, fmt.Errorf("record import item %s: %w", key, err))
		}
		return err
	}
	resolve := func(key string) error {
		if !unresolved[key] {
			return nil
		}
		err := st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusResolved})
		if err != nil {
			checkpointBlocked, hardErrors = true, true
			ledgerErr = errors.Join(ledgerErr, fmt.Errorf("resolve import item %s: %w", key, err))
		} else {
			resolved[key] = true
		}
		return err
	}
	var readFolders []string
	var readSubfolders []string
	failedFolders := make(map[string]bool)
	presentFolders := make(map[string]bool)
	blockedFolders := make(map[string]bool)
	incompleteMessages := false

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

	if err := pstFile.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		presentFolders[entry.Path] = true
		if skipFolders[strings.ToLower(entry.Name)] {
			blockedFolders[entry.Path] = true
			log.Debug("skipping folder", "path", entry.Path)
			return nil
		}
		// Only collect folders that may contain messages.
		if folder.MessageCount > 0 {
			f := *folder // copy value
			folders = append(folders, folderRecord{Entry: entry, Folder: &f})
		} else {
			readFolders = append(readFolders, entry.Path)
		}
		return nil
	}, func(entry pstreader.FolderEntry, err error) {
		folderID := "pst-folder-" + folderArchiveID + "-" + entry.Path
		if err == nil {
			readSubfolders = append(readSubfolders, folderID)
			return
		}
		blockedFolders[entry.Path] = true
		message := fmt.Sprintf("Folder %q: its subfolders couldn't be read, so no folders under it were imported: %v", entry.Path, err)
		_ = recordItem(folderID, "pst_subfolders_unreadable", message)
	}); err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("walk folders: %w", err)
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
	const batchBytes = 32 << 20 // 32 MiB

	type note struct{ key, kind, text, filename string }
	type pendingPstMessage struct {
		Raw          []byte
		RawHash      string
		Description  string
		Notes        []note
		Attachments  []pstreader.AttachmentEntry
		SourceMsgID  string
		FallbackDate time.Time
		LabelID      int64
		FolderIndex  int
		FolderPath   string
		MsgIndex     int64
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

	flushPending := func() (stop bool) {
		if len(pending) == 0 {
			return false
		}

		ids := make([]string, len(pending))
		for i, p := range pending {
			ids[i] = p.SourceMsgID
		}

		existingWithRaw, errWithRaw := st.MessageExistsWithRawBatchContext(ctx, src.ID, ids)
		if errWithRaw != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("existence check failed", "error", errWithRaw)
		}

		existingAny, errAny := st.MessageExistsBatchContext(ctx, src.ID, ids)
		if errAny != nil {
			cp.ErrorsCount++
			summary.Errors++
			log.Warn("existence check (any) failed", "error", errAny)
		}

		for i, p := range pending {
			if ctx.Err() != nil {
				if i > 0 {
					lastProcessed := pending[i-1]
					saveCp(lastProcessed.FolderIndex, lastProcessed.FolderPath, lastProcessed.MsgIndex)
				}
				summary.Duration = time.Since(start)
				return true
			}

			cp.MessagesProcessed++
			summary.MessagesProcessed++

			// Re-import repairs header facts while preserving archived content.
			existingID, exists := existingWithRaw[p.SourceMsgID]
			if errWithRaw != nil {
				one, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{p.SourceMsgID})
				if err == nil {
					existingID, exists = one[p.SourceMsgID]
				}
			}
			if exists {
				matchedHeld := make(map[string]bool)
				if len(p.Notes) > 0 || len(p.Attachments) > 0 {
					archivedRaw, err := st.GetMessageRawContext(ctx, existingID)
					if err == nil {
						var parsed *mime.Message
						var inlineBodies int
						parsed, inlineBodies, err = mime.ParseWithRecoveryAndInlineBodyCount(archivedRaw, "")
						if parsed != nil {
							err = nil
						}
						if err == nil {
							counts := make(map[string]int)
							counts[""] = inlineBodies
							for _, attachment := range parsed.Attachments {
								counts[attachment.Filename]++
							}
							// Match known present positions first, so a missing attachment
							// cannot take a same-named attachment's archived copy.
							for _, attachment := range p.Attachments {
								key := fmt.Sprintf("%s#%d", p.SourceMsgID, attachment.Index)
								if !unresolved[key] && !takePstAttachment(counts, attachment.Filename) {
									_ = recordItem(key, "pst_attachment_omitted", fmt.Sprintf("%s: attachment %q is missing from the archived message", p.Description, attachment.Filename))
								}
							}
							for _, n := range p.Notes {
								if !unresolved[n.key] && n.kind != "pst_attachments_unreadable" {
									if !takePstAttachment(counts, n.filename) {
										_ = recordItem(n.key, n.kind, n.text)
									}
								}
							}
							for _, attachment := range p.Attachments {
								key := fmt.Sprintf("%s#%d", p.SourceMsgID, attachment.Index)
								if unresolved[key] && takePstAttachment(counts, attachment.Filename) {
									matchedHeld[key] = true
								}
							}
							for _, n := range p.Notes {
								if unresolved[n.key] && n.kind != "pst_attachments_unreadable" && takePstAttachment(counts, n.filename) {
									matchedHeld[n.key] = true
								} else if !unresolved[n.key] && n.kind == "pst_attachments_unreadable" {
									_ = recordItem(n.key, n.kind, n.text)
								}
							}
						}
					}
					if err != nil {
						checkpointBlocked, hardErrors = true, true
						ledgerErr = errors.Join(ledgerErr, fmt.Errorf("inspect archived PST message: %w", err))
						continue
					}
				}
				if err := recordPstMessageHeadersByID(ctx, st, src.ID, existingID, p.Raw); err != nil {
					cp.ErrorsCount++
					summary.Errors++
					checkpointBlocked = true
					hardErrors = true
					failedFolders[p.FolderPath] = true
					log.Warn("repair PST message headers", "error", err)
					continue
				}
				if ledgerErr != nil || resolve(p.SourceMsgID) != nil {
					continue
				}
				for _, item := range heldAttachments[p.SourceMsgID] {
					if matchedHeld[item.SourceMessageID] {
						if resolve(item.SourceMessageID) != nil {
							break
						}
						continue
					}
					if item.ErrorKind == "pst_attachments_unreadable" && !slices.ContainsFunc(p.Notes, func(n note) bool {
						return n.kind == item.ErrorKind && (n.key == item.SourceMessageID || n.key == p.SourceMsgID+"#attachments" || item.SourceMessageID == p.SourceMsgID+"#attachments")
					}) {
						_ = resolve(item.SourceMessageID)
						continue
					}
					if recordItem(item.SourceMessageID, item.ErrorKind, item.ErrorMessage) != nil {
						break
					}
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
				if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
					saveCp(p.FolderIndex, p.FolderPath, p.MsgIndex)
				}
				continue
			}

			alreadyExists := false
			if errAny == nil {
				_, alreadyExists = existingAny[p.SourceMsgID]
			}

			lblIDs := []int64{}
			if p.LabelID != 0 {
				lblIDs = []int64{p.LabelID}
			}

			omittedKeys := make(map[string]bool, len(p.Notes))
			for _, n := range p.Notes {
				omittedKeys[n.key] = true
				if recordItem(n.key, n.kind, n.text) != nil {
					break
				}
			}
			if ledgerErr != nil {
				continue
			}

			if err := ingestFn(ctx, st, src.ID, opts.Identifier, opts.AttachmentsDir,
				lblIDs, p.SourceMsgID, p.RawHash, p.Raw, p.FallbackDate, log,
			); err != nil {
				if ctx.Err() != nil {
					if i > 0 {
						lastProcessed := pending[i-1]
						saveCp(lastProcessed.FolderIndex, lastProcessed.FolderPath, lastProcessed.MsgIndex)
					}
					return true
				}
				_ = recordItem(p.SourceMsgID, "pst_ingest_failed", fmt.Sprintf("%s: ingestion failed: %v", p.Description, err))
				failedFolders[p.FolderPath] = true
				log.Warn("failed to ingest message", "source_msg_id", p.SourceMsgID, "error", err)
				checkpointBlocked = true
				hardErrors = true
				continue
			}

			_ = resolve(p.SourceMsgID)
			for _, item := range heldAttachments[p.SourceMsgID] {
				if !omittedKeys[item.SourceMessageID] {
					_ = resolve(item.SourceMessageID)
				}
			}

			if alreadyExists {
				cp.MessagesUpdated++
				summary.MessagesUpdated++
			} else {
				cp.MessagesAdded++
				summary.MessagesAdded++
			}

			if cp.MessagesProcessed%int64(opts.CheckpointInterval) == 0 {
				saveCp(p.FolderIndex, p.FolderPath, p.MsgIndex)
			}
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
		if summary.WasResumed && fi < resume.FolderIndex && !archiveUnresolved {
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
			if err != nil {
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
			// ErrMessagesNotFound is expected for empty folders.
			if errors.Is(err, pstlib.ErrMessagesNotFound) {
				readFolders = append(readFolders, entry.Path)
				continue
			}
			failedFolders[entry.Path] = true
			incompleteMessages = true
			_ = recordItem("pst-folder-messages-"+folderArchiveID+"-"+entry.Path, "pst_messages_unreadable", fmt.Sprintf("Folder %q: messages could not be read: %v", entry.Path, err))
			log.Warn("get message iterator failed", "path", entry.Path, "error", err)
			continue
		}

		summary.FoldersImported++

		for msgIter.Next() {
			if ctx.Err() != nil {
				break
			}

			currentMsgIdx++

			msg := msgIter.Value()

			entry := pstreader.ExtractMessage(msg, folder.Name)
			if entry == nil {
				// Not an email (calendar, contact, task, etc.) — skip silently.
				continue
			}

			// EntryIDs are unique only within one PST archive.
			sourceMsgID := fmt.Sprintf("pst-%s-%s", archiveID, entry.EntryID)
			delete(missingMessages, sourceMsgID)
			// Revisit messages in recovered folders and messages with unresolved items.
			recoveredFolder := false
			for path := fr.Entry.Path; path != ""; {
				if unresolved["pst-folder-"+folderArchiveID+"-"+path] || unresolved["pst-folder-messages-"+folderArchiveID+"-"+path] {
					recoveredFolder = true
					break
				}
				parent, _, ok := strings.CutLast(path, "/")
				if !ok {
					break
				}
				path = parent
			}
			if summary.WasResumed && (fi < resume.FolderIndex || (fi == resume.FolderIndex && currentMsgIdx <= resume.MsgIndex)) && !unresolved[sourceMsgID] && len(heldAttachments[sourceMsgID]) == 0 && !recoveredFolder {
				continue
			}
			attachments, omitted, err := pstreader.ReadAttachments(msg, opts.MaxMessageBytes)
			var notes []note
			for _, attachment := range omitted {
				size := "size unknown"
				if attachment.Size > 0 {
					size = humanize.IBytes(uint64(attachment.Size))
				}
				key := fmt.Sprintf("%s#%d", sourceMsgID, attachment.Index)
				if attachment.Error != nil {
					notes = append(notes, note{key: key, kind: "pst_attachment_unreadable", filename: attachment.Filename, text: fmt.Sprintf("Message %q in %s: attachment %q (%s) could not be read: %v", entry.Subject, fr.Entry.Path, attachment.Filename, size, attachment.Error)})
				} else {
					notes = append(notes, note{key: key, kind: "pst_attachment_omitted", filename: attachment.Filename, text: fmt.Sprintf("Message %q in %s: attachment %q (%s) left out (attachment budget of %s exhausted)", entry.Subject, fr.Entry.Path, attachment.Filename, size, humanize.IBytes(uint64(opts.MaxMessageBytes)))}) //nolint:gosec // The default above makes this limit positive.
				}
			}
			if err != nil {
				if iteratorErr, ok := errors.AsType[*pstreader.AttachmentIteratorError](err); ok {
					for i := iteratorErr.First; i <= iteratorErr.Last; i++ {
						notes = append(notes, note{key: fmt.Sprintf("%s#attachments-%d", sourceMsgID, i), kind: "pst_attachments_unreadable", text: fmt.Sprintf("Message %q in %s: attachment %d couldn't be read: %v", entry.Subject, fr.Entry.Path, i, err)})
					}
				} else {
					notes = append(notes, note{key: sourceMsgID + "#attachments", kind: "pst_attachments_unreadable", text: fmt.Sprintf("Message %q in %s: attachments couldn't be read: %v", entry.Subject, fr.Entry.Path, err)})
				}
				log.Warn("read attachments failed", "entry_id", entry.EntryID, "error", err)
			}

			raw, err := pstreader.BuildRFC5322(entry, attachments)
			if err != nil {
				_ = recordItem(sourceMsgID, "pst_build_failed", fmt.Sprintf("Message %q in %s: could not build message: %v", entry.Subject, fr.Entry.Path, err))
				log.Warn("build RFC5322 failed", "entry_id", entry.EntryID, "error", err)
				continue
			}

			if opts.MaxMessageBytes > 0 && int64(len(raw)) > opts.MaxMessageBytes {
				existing, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{sourceMsgID})
				if err != nil {
					checkpointBlocked, hardErrors = true, true
					ledgerErr = errors.Join(ledgerErr, fmt.Errorf("check archived PST message: %w", err))
					continue
				}
				if _, ok := existing[sourceMsgID]; !ok {
					_ = recordItem(sourceMsgID, "pst_message_oversized", fmt.Sprintf("Message %q in %s (%s): size %s exceeds the %s limit", entry.Subject, fr.Entry.Path, sourceMsgID, humanize.IBytes(uint64(len(raw))), humanize.IBytes(uint64(opts.MaxMessageBytes))))
					log.Warn("message exceeds size limit; skipping", "entry_id", entry.EntryID, "size", len(raw), "limit", opts.MaxMessageBytes)
					continue
				}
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

			for i := range attachments {
				attachments[i].Content = nil
			}
			pending = append(pending, pendingPstMessage{
				Raw:          raw,
				RawHash:      rawHash,
				Notes:        notes,
				Attachments:  attachments,
				Description:  fmt.Sprintf("Message %q in %s (%s, %s)", entry.Subject, fr.Entry.Path, sourceMsgID, humanize.IBytes(uint64(len(raw)))),
				SourceMsgID:  sourceMsgID,
				FallbackDate: fallbackDate,
				LabelID:      labelID,
				FolderIndex:  fi,
				FolderPath:   fr.Entry.Path,
				MsgIndex:     currentMsgIdx,
			})
			pendingBytes += int64(len(raw))

			if len(pending) >= batchSize || pendingBytes >= batchBytes {
				if stop := flushPending(); stop {
					summary.HardErrors = hardErrors
					return summary, nil
				}
			}
		}

		if err := msgIter.Err(); err != nil {
			failedFolders[fr.Entry.Path] = true
			incompleteMessages = true
			_ = recordItem("pst-folder-messages-"+folderArchiveID+"-"+fr.Entry.Path, "pst_messages_unreadable", fmt.Sprintf("Folder %q: messages could not be read: %v", fr.Entry.Path, err))
			log.Warn("message iterator error", "path", fr.Entry.Path, "error", err)
		} else {
			readFolders = append(readFolders, fr.Entry.Path)
		}
	}

	// Flush any remaining messages.
	if stop := flushPending(); stop {
		summary.HardErrors = hardErrors
		return summary, nil
	}

	if ctx.Err() == nil && ledgerErr == nil {
		// Message warnings don't store their folder, so clear absent messages
		// only when every folder in the archive was readable and included.
		if len(blockedFolders) == 0 && !incompleteMessages {
			for _, keys := range missingMessages {
				for _, key := range keys {
					if resolve(key) != nil {
						break
					}
				}
			}
		}
		for _, item := range unresolvedItems {
			key := item.SourceMessageID
			path, ok := strings.CutPrefix(key, "pst-folder-"+folderArchiveID+"-")
			if !ok {
				path, ok = strings.CutPrefix(key, "pst-folder-messages-"+folderArchiveID+"-")
			}
			if !ok || presentFolders[path] || reported[key] {
				continue
			}
			hidden := false
			for ancestor := path; ancestor != ""; {
				if blockedFolders[ancestor] {
					hidden = true
					break
				}
				parent, _, ok := strings.CutLast(ancestor, "/")
				if !ok {
					break
				}
				ancestor = parent
			}
			if !hidden && resolve(key) != nil {
				break
			}
		}
		for _, key := range readSubfolders {
			if resolve(key) != nil {
				break
			}
		}
		for _, path := range readFolders {
			if !failedFolders[path] && resolve("pst-folder-messages-"+folderArchiveID+"-"+path) != nil {
				break
			}
		}
	}
	if ctx.Err() == nil {
		for _, item := range unresolvedItems {
			key := item.SourceMessageID
			if !resolved[key] && !reported[key] && (strings.HasPrefix(key, "pst-"+archiveID+"-") || strings.HasPrefix(key, "pst-folder-"+folderArchiveID+"-") || strings.HasPrefix(key, "pst-folder-messages-"+folderArchiveID+"-")) {
				_ = recordItem(key, item.ErrorKind, item.ErrorMessage)
			}
		}
	}
	summary.Duration = time.Since(start)
	summary.HardErrors = hardErrors

	// An interrupted import leaves its sync running so the next run resumes
	// from the last checkpoint, matching an interruption inside a batch.
	if ctx.Err() != nil {
		return summary, nil
	}
	if err := st.UpdateSyncCheckpointContext(ctx, syncID, &cp); err != nil {
		summary.HardErrors = true
		failSync(err.Error())
		return summary, fmt.Errorf("save final checkpoint: %w", err)
	}
	finalMsg := fmt.Sprintf("folders:%d messages:%d", summary.FoldersImported, summary.MessagesProcessed)
	if hardErrors {
		if err := st.FailSync(syncID, fmt.Sprintf("completed with %d errors", cp.ErrorsCount)); err != nil {
			return summary, fmt.Errorf("fail sync: %w", err)
		}
		return summary, ledgerErr
	}

	if err := finishPstThreads(ctx, st, src.ID); err != nil {
		if ctx.Err() != nil {
			return summary, nil
		}
		failSync(err.Error())
		return summary, err
	}
	if err := st.CompleteSyncContext(ctx, syncID, finalMsg); err != nil {
		if ctx.Err() != nil {
			return summary, nil
		}
		return summary, fmt.Errorf("complete sync: %w", err)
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

// listPstUnresolved lists unresolved items, first moving folder warnings that
// this unchanged PST recorded at another path to its current path.
func listPstUnresolved(ctx context.Context, st *store.Store, sourceID, syncID int64, archiveID, folderArchiveID string) ([]store.SyncRunItem, error) {
	var items []store.SyncRunItem
	var before int64
	for {
		_, page, err := st.ListUnresolvedSyncItems(ctx, sourceID, before, 100)
		if err != nil {
			return nil, err
		}
		if len(page) > 100 {
			page = page[:100]
		}
		items = append(items, page...)
		if len(page) < 100 {
			break
		}
		before = page[len(page)-1].ID
	}
	slices.Reverse(items)
	prefixes := map[string]string{"pst_subfolders_unreadable": "pst-folder-", "pst_messages_unreadable": "pst-folder-messages-"}
	for i, item := range items {
		prefix := prefixes[item.ErrorKind]
		rest, ok := strings.CutPrefix(item.SourceMessageID, prefix)
		oldID, path, _ := strings.Cut(rest, "-")
		if prefix == "" || !ok || oldID == folderArchiveID {
			continue
		}
		cursor, err := st.GetSyncRunCursorContext(ctx, item.SyncRunID)
		if err != nil {
			return nil, err
		}
		var saved pstCheckpoint
		if json.Unmarshal([]byte(cursor), &saved) != nil || saved.ArchiveID != archiveID {
			continue
		}
		moved := item
		moved.SyncRunID, moved.SourceMessageID = syncID, prefix+folderArchiveID+"-"+path
		// Record the new key first so a failed write never drops the warning.
		if err := st.RecordSyncRunItemContext(ctx, moved); err != nil {
			return nil, err
		}
		if err := st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: item.SourceMessageID, Phase: item.Phase, Status: store.SyncRunItemStatusResolved}); err != nil {
			return nil, err
		}
		items[i] = moved
	}
	return items, nil
}

// pstFolderArchiveID keeps folder warnings tied to a path as the PST changes.
func pstFolderArchiveID(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:6])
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

func initializePstCheckpoint(st *store.Store, syncID int64, path, archiveID string, resumed bool, cp *store.Checkpoint) error {
	if resumed {
		return st.UpdateSyncCheckpoint(syncID, cp)
	}
	return savePstCheckpoint(st, syncID, path, archiveID, 0, "", 0, cp)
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

// takePstAttachment matches one archived MIME attachment against a PST name.
func takePstAttachment(counts map[string]int, filename string) bool {
	name := pstreader.SanitizeFilename(filename)
	if decoded, err := new(stdmime.WordDecoder).DecodeHeader(name); err == nil {
		name = decoded
	}
	if counts[name] == 0 {
		name = strings.Trim(strconv.Quote(name), `"`)
	}
	if counts[name] == 0 {
		return false
	}
	counts[name]--
	return true
}
