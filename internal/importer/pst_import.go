package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/mail"
	"os"
	"path/filepath"
	"reflect"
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

	if !summary.WasResumed {
		if err := savePstCheckpoint(st, syncID, cpFile, archiveID, 0, "", 0, &cp); err != nil {
			failSync(err.Error())
			return nil, fmt.Errorf("save initial checkpoint: %w", err)
		}
	}
	if ctx.Err() != nil {
		summary.Duration = time.Since(start)
		return summary, nil
	}
	unresolvedItems, err := st.ListUnresolvedDirectoryItemErrors(context.WithoutCancel(ctx), src.ID, "import-pst") // Preserve the interrupted import's summary.
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("list unresolved import items: %w", err)
	}
	unresolved := make(map[string]bool, len(unresolvedItems))
	heldAttachments := make(map[string][]store.SyncRunItem)
	needsFingerprint := false
	for _, item := range unresolvedItems {
		unresolved[item.SourceMessageID] = true
		for _, prefix := range []string{"pst-", "pst-folder-", "pst-folder-messages-"} {
			if strings.HasPrefix(item.SourceMessageID, prefix+archiveID+"-") {
				needsFingerprint = true
			}
		}
		if messageID, _, ok := strings.Cut(item.SourceMessageID, "#"); ok {
			heldAttachments[messageID] = append(heldAttachments[messageID], item)
		}
	}
	if !needsFingerprint {
		needsFingerprint, err = st.HasPstScopedMessages(ctx, src.ID, archiveID)
		if err != nil {
			if ctx.Err() != nil {
				summary.Duration = time.Since(start)
				return summary, nil
			}
			failSync(err.Error())
			return nil, err
		}
	}
	var fingerprint string
	var fingerprintErr error
	getFingerprint := func() (string, error) {
		if fingerprint == "" && fingerprintErr == nil {
			fingerprint, fingerprintErr = pstWarningFingerprint(ctx, absPath)
		}
		return fingerprint, fingerprintErr
	}
	warningID := "~"
	if needsFingerprint {
		warningID, err = getFingerprint()
		if err != nil {
			if ctx.Err() != nil {
				summary.Duration = time.Since(start)
				return summary, nil
			}
			failSync(err.Error())
			return nil, fmt.Errorf("fingerprint pst warnings: %w", err)
		}
	}
	var checkpointBlocked, hardErrors bool
	var ledgerErr error
	reported := make(map[string]bool)
	resolved := make(map[string]bool)
	recordItem := func(key, kind, message string) error {
		storedKey := key
		placeholder := false
		for _, prefix := range []string{"pst-", "pst-folder-", "pst-folder-messages-"} {
			placeholder = placeholder || strings.HasPrefix(key, prefix+archiveID+"-~-")
		}
		if placeholder {
			id, err := getFingerprint()
			if err != nil {
				checkpointBlocked, hardErrors = true, true
				ledgerErr = errors.Join(ledgerErr, fmt.Errorf("fingerprint pst warnings: %w", err))
				return err
			}
			storedKey = strings.Replace(key, "-~-", "-"+id+"-", 1)
		}
		reported[key] = true
		cp.ErrorsCount++
		summary.Errors++
		summary.FailedItems = append(summary.FailedItems, message)
		err := st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: syncID, SourceMessageID: storedKey, Phase: "ingest",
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

	// Open PST file.
	pstFile, err := pstreader.Open(absPath)
	if err != nil {
		failSync(err.Error())
		return nil, fmt.Errorf("open pst: %w", err)
	}
	defer func() { _ = pstFile.Close() }()
	scope := archiveID + "-" + warningID + "-"
	messagePrefix, folderPrefix, folderMessagesPrefix := "pst-"+scope, "pst-folder-"+scope, "pst-folder-messages-"+scope
	foreignWarnings := make(map[string]bool)
	legacyPrefix := "pst-" + archiveID + "-"
	for _, item := range unresolvedItems {
		if suffix, ok := strings.CutPrefix(item.SourceMessageID, legacyPrefix); ok {
			otherID, entryID, ok := strings.Cut(suffix, "-")
			if ok && otherID != warningID {
				entryID, _, _ = strings.Cut(entryID, "#")
				foreignWarnings[legacyPrefix+entryID] = true
			}
		}
	}
	seen := make(map[string]bool)
	incomplete := summary.WasResumed && resume.FolderIndex > 0

	// Collect all email folders in traversal order.
	type folderRecord struct {
		Entry  pstreader.FolderEntry
		Folder *pstlib.Folder
	}
	var folders []folderRecord

	if err := pstFile.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		if skipFolders[strings.ToLower(entry.Name)] {
			incomplete = true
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
		folderID := folderPrefix + entry.Path
		if err == nil {
			readSubfolders = append(readSubfolders, folderID)
			return
		}
		message := fmt.Sprintf("Folder %q: its subfolders couldn't be read, so no folders under it were imported: %v", entry.Path, err)
		incomplete = true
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

	type pendingPstMessage struct {
		Raw          []byte
		RawHash      string
		Description  string
		Notes        []pstNote
		Attachments  []pstAttachment
		ItemKey      string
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

		ids := make([]string, 0, len(pending)*2)
		for _, p := range pending {
			ids = append(ids, p.SourceMsgID, p.ItemKey)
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

			if errAny != nil {
				_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: check archived message: %v", p.Description, errAny))
				checkpointBlocked, hardErrors = true, true
				continue
			}
			// Keep a colliding archive's messages under its full fingerprint.
			if _, exists := existingAny[p.ItemKey]; exists || foreignWarnings[p.SourceMsgID] {
				p.SourceMsgID = p.ItemKey
			}
			// Re-import repairs header facts while preserving archived content.
			existingID, exists := existingWithRaw[p.SourceMsgID]
			if errWithRaw != nil {
				one, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{p.SourceMsgID})
				if err == nil {
					existingID, exists = one[p.SourceMsgID]
				}
			}
			var archivedNames map[string]int
			var missingAttachments []pstAttachment
			if exists {
				var canRecover, sameMessage bool
				archivedNames, missingAttachments, canRecover, sameMessage, err = pstCompareAttachments(ctx, st, existingID, p.Raw, p.Attachments)
				if err != nil {
					_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: compare archived attachments: %v", p.Description, err))
					checkpointBlocked, hardErrors = true, true
					continue
				}
				unexplainedNames := make(map[string]int, len(archivedNames))
				maps.Copy(unexplainedNames, archivedNames)
				reconcilePstOmissions(p.Notes, heldAttachments[p.ItemKey], unexplainedNames)
				attachmentsDiffer := len(missingAttachments) > 0
				for _, count := range unexplainedNames {
					attachmentsDiffer = attachmentsDiffer || count > 0
				}
				if !sameMessage || (attachmentsDiffer && len(heldAttachments[p.ItemKey]) == 0 && p.SourceMsgID != p.ItemKey) {
					scopedKey := p.ItemKey
					if strings.Contains(scopedKey, "-~-") {
						id, hashErr := getFingerprint()
						if hashErr != nil {
							_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: fingerprint archive: %v", p.Description, hashErr))
							checkpointBlocked, hardErrors = true, true
							continue
						}
						scopedKey = strings.Replace(scopedKey, "-~-", "-"+id+"-", 1)
					}
					if p.SourceMsgID == scopedKey {
						_ = recordItem(p.ItemKey, "pst_ingest_failed", p.Description+": archived message content differs")
						checkpointBlocked, hardErrors = true, true
						continue
					}
					p.SourceMsgID = scopedKey
					scoped, lookupErr := st.MessageExistsBatchContext(ctx, src.ID, []string{scopedKey})
					if lookupErr != nil {
						_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: check archived message: %v", p.Description, lookupErr))
						checkpointBlocked, hardErrors = true, true
						continue
					}
					if scopedID, found := scoped[scopedKey]; found {
						existingID = scopedID
						archivedNames, missingAttachments, canRecover, sameMessage, err = pstCompareAttachments(ctx, st, existingID, p.Raw, p.Attachments)
						if err != nil || !sameMessage {
							_ = recordItem(p.ItemKey, "pst_ingest_failed", p.Description+": archived message content differs")
							checkpointBlocked, hardErrors = true, true
							continue
						}
					} else {
						existingID, exists = 0, false
						archivedNames, missingAttachments = nil, nil
					}
				}
				if exists && canRecover && (p.SourceMsgID != p.ItemKey && len(heldAttachments[p.ItemKey]) > 0 || p.SourceMsgID == p.ItemKey) && len(p.Notes) == 0 && int64(len(p.Raw)) <= opts.MaxMessageBytes {
					exists = false
				}
			}
			if !exists && opts.MaxMessageBytes > 0 && int64(len(p.Raw)) > opts.MaxMessageBytes {
				_ = recordItem(p.ItemKey, "pst_message_oversized", fmt.Sprintf("%s: size %s exceeds the %s limit", p.Description, humanize.IBytes(uint64(len(p.Raw))), humanize.IBytes(uint64(opts.MaxMessageBytes))))
				continue
			}
			omittedKeys := make(map[string]bool, len(p.Notes))
			if p.SourceMsgID != p.ItemKey {
				archivedNames = nil
			}
			remaining, archived := reconcilePstOmissions(p.Notes, heldAttachments[p.ItemKey], archivedNames)
			for _, key := range archived {
				_ = resolve(key)
			}
			for _, n := range remaining {
				omittedKeys[n.key] = true
				if recordItem(n.key, n.kind, n.text) != nil {
					break
				}
			}
			if ledgerErr != nil {
				continue
			}
			if exists {
				missing := make(map[string]bool, len(missingAttachments))
				for _, attachment := range missingAttachments {
					missing[attachment.key] = true
					_ = recordItem(attachment.key, "pst_attachment_omitted", fmt.Sprintf("%s: attachment %q could not be added without replacing archived content", p.Description, attachment.name))
				}
				for _, attachment := range p.Attachments {
					if !missing[attachment.key] {
						_ = resolve(attachment.key)
					}
				}
				if len(remaining) == 0 && len(missingAttachments) == 0 && ledgerErr == nil {
					_ = resolve(p.ItemKey + "#attachments")
				}
				if ledgerErr != nil {
					continue
				}
			}

			if exists {
				if err := recordPstMessageHeadersByID(ctx, st, src.ID, existingID, p.Raw); err != nil {
					cp.ErrorsCount++
					summary.Errors++
					checkpointBlocked = true
					hardErrors = true
					log.Warn("repair PST message headers", "error", err)
					continue
				}
				if resolve(p.ItemKey) != nil {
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
			if existingID != 0 {
				archivedLabels, err := st.MessageLabelIDsContext(ctx, existingID)
				if err != nil {
					_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: load labels for retry: %v", p.Description, err))
					checkpointBlocked, hardErrors = true, true
					continue
				}
				lblIDs = append(lblIDs, store.MissingLabelIDs(lblIDs, archivedLabels)...)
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
				_ = recordItem(p.ItemKey, "pst_ingest_failed", fmt.Sprintf("%s: ingestion failed: %v", p.Description, err))
				log.Warn("failed to ingest message", "source_msg_id", p.SourceMsgID, "error", err)
				checkpointBlocked = true
				hardErrors = true
				continue
			}

			_ = resolve(p.ItemKey)
			resolvePstHeldAttachments(p.ItemKey, heldAttachments[p.ItemKey], omittedKeys, resolve)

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
			incomplete = true
			_ = recordItem(folderMessagesPrefix+entry.Path, "pst_messages_unreadable", fmt.Sprintf("Folder %q: messages could not be read: %v", entry.Path, err))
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
			itemKey := messagePrefix + entry.EntryID
			seen[itemKey] = true
			if summary.WasResumed && fi == resume.FolderIndex && currentMsgIdx <= resume.MsgIndex {
				continue
			}
			attachments, omitted, err := pstreader.ReadAttachments(msg, opts.MaxMessageBytes)
			var notes []pstNote
			for _, attachment := range omitted {
				size := "size unknown"
				if attachment.Size > 0 {
					size = humanize.IBytes(uint64(attachment.Size))
				}
				key := fmt.Sprintf("%s#%d", itemKey, attachment.Index)
				if attachment.Error != nil {
					notes = append(notes, pstNote{key: key, kind: "pst_attachment_unreadable", text: fmt.Sprintf("Message %q in %s: attachment %q (%s) could not be read: %v", entry.Subject, fr.Entry.Path, attachment.Filename, size, attachment.Error), filename: pstreader.AttachmentFilename(attachment.Filename)})
				} else {
					notes = append(notes, pstNote{key: key, kind: "pst_attachment_omitted", text: fmt.Sprintf("Message %q in %s: attachment %q (%s) left out (attachment budget of %s exhausted)", entry.Subject, fr.Entry.Path, attachment.Filename, size, humanize.IBytes(uint64(opts.MaxMessageBytes))), filename: pstreader.AttachmentFilename(attachment.Filename)}) //nolint:gosec // The default above makes this limit positive.
				}
			}
			if err != nil {
				notes = append(notes, pstNote{key: itemKey + "#attachments", kind: "pst_attachments_unreadable", text: fmt.Sprintf("Message %q in %s: attachments couldn't be read: %v", entry.Subject, fr.Entry.Path, err)})
				log.Warn("read attachments failed", "entry_id", entry.EntryID, "error", err)
			}

			raw, err := pstreader.BuildRFC5322(entry, attachments)
			if err != nil {
				_ = recordItem(itemKey, "pst_build_failed", fmt.Sprintf("Message %q in %s: could not build message: %v", entry.Subject, fr.Entry.Path, err))
				log.Warn("build RFC5322 failed", "entry_id", entry.EntryID, "error", err)
				continue
			}

			if opts.MaxMessageBytes > 0 && int64(len(raw)) > opts.MaxMessageBytes {
				existing, err := st.MessageExistsWithRawBatchContext(ctx, src.ID, []string{sourceMsgID, itemKey})
				if err != nil {
					checkpointBlocked, hardErrors = true, true
					ledgerErr = errors.Join(ledgerErr, fmt.Errorf("check archived PST message: %w", err))
					continue
				}
				_, legacyExists := existing[sourceMsgID]
				_, scopedExists := existing[itemKey]
				if !scopedExists && (!legacyExists || foreignWarnings[sourceMsgID]) {
					_ = recordItem(itemKey, "pst_message_oversized", fmt.Sprintf("Message %q in %s (%s): size %s exceeds the %s limit", entry.Subject, fr.Entry.Path, sourceMsgID, humanize.IBytes(uint64(len(raw))), humanize.IBytes(uint64(opts.MaxMessageBytes))))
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

			var attachmentInfo []pstAttachment
			for i := range attachments {
				attachmentInfo = append(attachmentInfo, pstAttachment{key: fmt.Sprintf("%s#%d", itemKey, attachments[i].Index)})
				attachments[i].Content = nil
			}
			pending = append(pending, pendingPstMessage{
				Raw:          raw,
				RawHash:      rawHash,
				Notes:        notes,
				Attachments:  attachmentInfo,
				ItemKey:      itemKey,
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
			incomplete = true
			_ = recordItem(folderMessagesPrefix+fr.Entry.Path, "pst_messages_unreadable", fmt.Sprintf("Folder %q: messages could not be read: %v", fr.Entry.Path, err))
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
		for _, key := range readSubfolders {
			if resolve(key) != nil {
				break
			}
		}
		for _, path := range readFolders {
			if resolve(folderMessagesPrefix+path) != nil {
				break
			}
		}
	}
	if ctx.Err() == nil {
		// A run that read every folder clears this archive's warnings for
		// messages and folders it no longer contains; others carry forward.
		complete := !incomplete && ledgerErr == nil
		for _, item := range unresolvedItems {
			key := item.SourceMessageID
			ours := strings.HasPrefix(key, messagePrefix) || strings.HasPrefix(key, folderPrefix) || strings.HasPrefix(key, folderMessagesPrefix)
			if resolved[key] || reported[key] || !ours {
				continue
			}
			messageKey, _, _ := strings.Cut(key, "#")
			if complete && !seen[messageKey] {
				_ = resolve(key)
			} else {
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

type pstAttachment struct{ key, name string }
type pstNote struct{ key, kind, text, filename string }

func resolvePstHeldAttachments(itemKey string, held []store.SyncRunItem, omittedKeys map[string]bool, resolve func(string) error) {
	if omittedKeys[itemKey+"#attachments"] {
		return
	}
	for _, item := range held {
		if !omittedKeys[item.SourceMessageID] {
			_ = resolve(item.SourceMessageID)
		}
	}
}

// reconcilePstOmissions keeps occurrence-specific warnings when names collide.
func reconcilePstOmissions(notes []pstNote, held []store.SyncRunItem, archived map[string]int) ([]pstNote, []string) {
	for _, n := range notes {
		if n.kind == "pst_attachments_unreadable" {
			return notes, nil
		}
	}
	previous := make(map[string]store.SyncRunItem, len(held))
	for _, item := range held {
		previous[item.SourceMessageID] = item
	}
	counts, unwarned := make(map[string]int), make(map[string]int)
	for _, n := range notes {
		counts[n.filename]++
		if _, ok := previous[n.key]; !ok {
			unwarned[n.filename]++
		}
	}
	knownArchived := make(map[string]bool)
	for name, count := range counts {
		knownArchived[name] = unwarned[name] < count && archived[name] >= unwarned[name]
	}
	var remaining []pstNote
	var resolved []string
	for _, n := range notes {
		old, wasWarned := previous[n.key]
		unique := counts[n.filename] == 1
		if archived[n.filename] > 0 && (unique || (!wasWarned && knownArchived[n.filename])) {
			archived[n.filename]--
			resolved = append(resolved, n.key)
			continue
		}
		if archived != nil && counts[n.filename] > 1 && wasWarned {
			n.kind, n.text = old.ErrorKind, old.ErrorMessage
		}
		remaining = append(remaining, n)
	}
	return remaining, resolved
}

// pstCompareAttachments compares physical MIME parts with the current PST read.
func pstCompareAttachments(ctx context.Context, st *store.Store, messageID int64, raw []byte, incoming []pstAttachment) (map[string]int, []pstAttachment, bool, bool, error) {
	archivedRaw, err := st.GetMessageRawContext(ctx, messageID)
	if err != nil {
		return nil, nil, false, false, err
	}
	archived, oldBodies, err := mime.ParseMessageParts(archivedRaw)
	if err != nil {
		return nil, nil, false, false, fmt.Errorf("parse archived message: %w", err)
	}
	parts, newBodies, err := mime.ParseMessageParts(raw)
	if err != nil {
		return nil, nil, false, false, fmt.Errorf("parse incoming message: %w", err)
	}
	if len(parts) != len(incoming) {
		return nil, nil, false, false, fmt.Errorf("incoming message has %d attachment parts, expected %d", len(parts), len(incoming))
	}
	oldHeaders, err := mail.ReadMessage(bytes.NewReader(archivedRaw))
	if err != nil {
		return nil, nil, false, false, fmt.Errorf("parse archived headers: %w", err)
	}
	newHeaders, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, false, false, fmt.Errorf("parse incoming headers: %w", err)
	}
	for _, name := range []string{"Mime-Version", "Content-Type", "Content-Transfer-Encoding"} {
		delete(oldHeaders.Header, name)
		delete(newHeaders.Header, name)
	}
	for _, name := range []string{"Message-Id", "In-Reply-To", "References"} {
		if len(oldHeaders.Header[name]) == 0 {
			delete(newHeaders.Header, name)
		}
	}
	sameMessage := reflect.DeepEqual(oldHeaders.Header, newHeaders.Header) && reflect.DeepEqual(oldBodies, newBodies)
	type attachmentKey struct{ name, hash, contentType, contentID, disposition string }
	counts := make(map[attachmentKey]int, len(archived))
	names := make(map[string]int, len(archived))
	for _, attachment := range archived {
		counts[attachmentKey{attachment.Filename, attachment.ContentHash, attachment.ContentType, attachment.ContentID, attachment.Disposition}]++
		names[attachment.Filename]++
	}
	matched := 0
	var missing []pstAttachment
	for i, attachment := range incoming {
		attachment.name = parts[i].Filename
		key := attachmentKey{attachment.name, parts[i].ContentHash, parts[i].ContentType, parts[i].ContentID, parts[i].Disposition}
		if counts[key] > 0 {
			counts[key]--
			names[attachment.name]--
			matched++
		} else {
			missing = append(missing, attachment)
		}
	}
	allMatched := matched == len(archived)
	return names, missing, allMatched && len(missing) > 0, sameMessage, nil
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

func pstWarningFingerprint(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path) // #nosec G703 -- The local CLI caller selects the PST file to fingerprint.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return pstFingerprintReader(ctx, f)
}

func pstFingerprintReader(ctx context.Context, r io.Reader) (string, error) {
	hash := sha256.New()
	if _, err := io.Copy(hash, pstContextReader{ctx: ctx, reader: r}); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type pstContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r pstContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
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
