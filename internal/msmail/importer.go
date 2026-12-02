package msmail

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/sync/errgroup"
)

// SourceType is the sources.source_type value for a Graph mail account.
const SourceType = "msmail"

// walkPrefix marks the saved nextLink of a walk. A walk must finish in one
// run, because its end looks up the archived messages it did not return, so
// an interrupted walk starts over. Known messages are not downloaded again.
const walkPrefix = "walk:"

// categoryDeltaPrefix identifies cursors created with categories in $select.
// Old opaque cursors cannot gain fields, so their folders rewalk once. The old
// cursor covers content changes until the replacement walk finishes.
const categoryDeltaPrefix = "categories-v1:"

// retryPrefix marks a saved-state key that names a message to download again.
const retryPrefix = "retry:"

const refusedPrefix = "refused:"
const relocatePrefix = "relocate:"
const recoveredPrefix = "recovered:"

const refusalLimit = 3

// fetchWorkers is the number of parallel $value downloads. Microsoft documents
// four concurrent requests per mailbox as the limit.
const fetchWorkers = 4

// systemFolders maps Graph well-known folder names to the label system role
// they carry. Each one is labelled "system"; only Sent Items and Drafts have a role.
var systemFolders = map[string]string{
	"inbox":        "",
	"sentitems":    store.LabelSystemRoleSent,
	"drafts":       store.LabelSystemRoleDrafts,
	"deleteditems": "",
	"junkemail":    "",
	"archive":      "",
}

// Options configures one sync of one mailbox.
type Options struct {
	Email          string
	AttachmentsDir string
	RelayedSenders []mime.RelayedSenderRule
	Progress       func(string)
}

// Summary reports what one sync did.
type Summary struct {
	SourceID   int64
	Folders    int
	Added      int
	Updated    int
	Moved      int
	Deleted    int
	Errors     int
	Unresolved []string
	Duration   time.Duration
}

// Import syncs every folder of the mailbox. A folder with no saved cursor is
// walked from the start. A folder with a cursor fetches only the changes since
// the last sync. Known messages are refreshed when delta reports an update.
func Import(ctx context.Context, st *store.Store, c *Client, opts Options, log *slog.Logger) (sum *Summary, err error) {
	start := time.Now()
	src, err := st.GetOrCreateSource(SourceType, opts.Email)
	if err != nil {
		return nil, err
	}
	sum = &Summary{SourceID: src.ID}

	// Cursors: the last completed run, then any checkpoint of an interrupted
	// run after it. A delta link is opaque, so the newer checkpoint wins.
	cursors := map[string]string{}
	if prev, perr := st.GetLastSuccessfulSyncContext(ctx, src.ID); perr == nil && prev != nil && prev.CursorAfter.Valid {
		mergeCursors(cursors, prev.CursorAfter.String)
	}
	if cp, cerr := st.GetLatestCheckpointedSync(src.ID); cerr == nil && cp != nil && cp.CursorBefore.Valid {
		clear(cursors)
		mergeCursors(cursors, cp.CursorBefore.String)
	}

	rederive.Heal(ctx, log, st, src)
	syncID, err := st.StartSync(src.ID, SourceType)
	if err != nil {
		return nil, err
	}
	st = st.ScopedToSync(src.ID, syncID)
	checkpoint := func() *store.Checkpoint {
		blob, _ := json.Marshal(cursors, json.Deterministic(true))
		return &store.Checkpoint{
			PageToken:         string(blob),
			MessagesProcessed: int64(sum.Added + sum.Updated + sum.Moved + sum.Deleted),
			MessagesAdded:     int64(sum.Added),
			MessagesUpdated:   int64(sum.Updated),
			ErrorsCount:       int64(sum.Errors),
		}
	}
	defer func() {
		if err != nil {
			_ = st.FailSyncWithCheckpoint(syncID, err.Error(), checkpoint())
		}
	}()

	s := &syncer{st: st, c: c, opts: opts, log: log, sourceID: src.ID, syncID: syncID, sum: sum, cursors: cursors, refusedThisRun: map[string]bool{}}
	if err = s.loadUnresolved(ctx); err != nil {
		return sum, err
	}
	folders, err := c.ListFolders(ctx)
	if err != nil {
		return sum, fmt.Errorf("list mail folders: %w", err)
	}
	if s.labels, err = s.ensureLabels(ctx, folders); err != nil {
		return sum, err
	}
	if err = s.retryMessages(ctx); err != nil {
		return sum, err
	}
	if err = st.UpdateSyncCheckpoint(syncID, checkpoint()); err != nil {
		return sum, err
	}
	for id := range cursors {
		if _, listed := s.labels[id]; listed || strings.HasPrefix(id, retryPrefix) || strings.HasPrefix(id, refusedPrefix) || strings.HasPrefix(id, relocatePrefix) || strings.HasPrefix(id, recoveredPrefix) {
			continue
		}
		if err = s.retireFolder(ctx, id); err != nil {
			return sum, fmt.Errorf("retire removed folder: %w", err)
		}
		delete(cursors, id)
	}

	for _, f := range folders {
		sum.Folders++
		s.progressf("Folder %s", f.Path)
		link := cursors[f.ID]
		// seen collects the IDs of a walk that starts in this run, so that
		// archived messages it does not return can be looked up at its end.
		var seen map[string]bool
		restarted := false
		oldCursor, replacementCursor := "", ""
		freshRound := false
		switch {
		case link == "":
			link, seen = DeltaStartURL(f.ID), map[string]bool{}
		case strings.HasPrefix(link, walkPrefix):
			link, seen = DeltaStartURL(f.ID), map[string]bool{}
		case strings.HasPrefix(link, categoryDeltaPrefix):
			link = strings.TrimPrefix(link, categoryDeltaPrefix)
		default:
			oldCursor = link
			link, seen = DeltaStartURL(f.ID), map[string]bool{}
		}
		for {
			page, perr := c.DeltaPage(ctx, link)
			if errors.Is(perr, msgraph.ErrGone) && replacementCursor != "" {
				// The old cursor expired, but the replacement walk is complete.
				link, replacementCursor = replacementCursor, ""
				continue
			}
			if errors.Is(perr, msgraph.ErrGone) && !restarted {
				// The token expired. Walk the folder again; messages already
				// in the vault are not downloaded again.
				log.Info("delta token expired, walking folder again", "folder", f.Path)
				link, seen, restarted = DeltaStartURL(f.ID), map[string]bool{}, true
				continue
			}
			if perr != nil {
				return sum, fmt.Errorf("folder %s: %w", f.Path, perr)
			}
			if err = s.applyPage(ctx, f.ID, page.Value, seen); err != nil {
				return sum, fmt.Errorf("folder %s: %w", f.Path, err)
			}
			if page.NextLink == "" && seen != nil {
				if err = s.reconcileWalk(ctx, f.ID, s.labels[f.ID], seen); err != nil {
					return sum, fmt.Errorf("folder %s: %w", f.Path, err)
				}
			}
			if page.NextLink != "" {
				link = page.NextLink
			} else {
				link = page.DeltaLink
			}
			if oldCursor != "" && page.NextLink == "" {
				// Drain the old cursor after the walk so changes during the walk
				// refresh MIME before the replacement cursor becomes active.
				replacementCursor = link
				link, seen, oldCursor = oldCursor, nil, ""
				continue
			}
			cursors[f.ID] = categoryDeltaPrefix + link
			switch {
			case oldCursor != "":
				cursors[f.ID] = oldCursor
			case replacementCursor != "":
				cursors[f.ID] = link
				if page.NextLink == "" && freshRound {
					cursors[f.ID] = categoryDeltaPrefix + replacementCursor
				}
			case seen != nil && page.NextLink != "":
				cursors[f.ID] = walkPrefix + link
			}
			if err = st.UpdateSyncCheckpoint(syncID, checkpoint()); err != nil {
				return sum, err
			}
			if page.NextLink == "" {
				if replacementCursor != "" && !freshRound {
					// A saved nextLink can finish a round from before this walk.
					// Start a fresh round to cover changes since that snapshot.
					freshRound = true
					continue
				}
				break
			}
		}
	}

	if err = s.summarizeUnresolved(ctx); err != nil {
		return sum, err
	}
	if err = st.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		return sum, err
	}
	cp := checkpoint()
	// Complete through the source so last_sync_at moves. The cursors live in
	// the run's checkpoint, so the source cursor stays unchanged.
	if err = st.CompleteSyncAndPreserveSourceCursorContext(ctx, syncID, src.ID, cp.PageToken); err != nil {
		return sum, err
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

func mergeCursors(dst map[string]string, blob string) {
	var m map[string]string
	if json.Unmarshal([]byte(blob), &m) != nil {
		return
	}
	for k, v := range m {
		if v != "" {
			dst[k] = v
		}
	}
}

type syncer struct {
	// cursors is the saved state: folder ID -> delta link, and
	// retryPrefix + message ID -> folder ID, and refusal and recovery markers.
	cursors        map[string]string
	refusedThisRun map[string]bool // presence means counted; true means MIME refused
	unresolved     map[string]string

	st       *store.Store
	c        *Client
	opts     Options
	log      *slog.Logger
	sourceID int64
	syncID   int64
	sum      *Summary
	labels   map[string]int64 // Graph folder ID -> label ID

	// drafts is the Drafts folder. A draft keeps its ID while it is edited,
	// so a known draft is downloaded again when delta reports it.
	drafts string

	// trash is the Deleted Items folder. delete-staged moves a message there
	// and marks it deleted, and a sync keeps that mark.
	trash string

	// deletions is the hidden Recoverable Items folder. A permanent delete
	// (Shift+Delete, or emptying Deleted Items) moves a message there.
	deletions string
}

func (s *syncer) progressf(format string, args ...any) {
	if s.opts.Progress != nil {
		s.opts.Progress(fmt.Sprintf(format, args...))
	}
}

// ensureLabels makes one label per folder. The label's source ID is the Graph
// folder ID, so a folder rename changes only the label name.
func (s *syncer) ensureLabels(ctx context.Context, folders []Folder) (map[string]int64, error) {
	system := map[string]string{} // folder ID -> system role
	for name, role := range systemFolders {
		id, err := s.c.WellKnownFolderID(ctx, name)
		if errors.Is(err, msgraph.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look up folder %s: %w", name, err)
		}
		system[id] = role
		switch name {
		case "drafts":
			s.drafts = id
		case "deleteditems":
			s.trash = id
		}
	}
	id, err := s.c.WellKnownFolderID(ctx, "recoverableitemsdeletions")
	if err != nil && !errors.Is(err, msgraph.ErrNotFound) {
		return nil, fmt.Errorf("look up folder recoverableitemsdeletions: %w", err)
	}
	s.deletions = id
	infos := make(map[string]store.LabelInfo, len(folders))
	for _, f := range folders {
		info := store.LabelInfo{Name: f.Path, Type: "user"}
		if role, ok := system[f.ID]; ok {
			info.Type, info.SystemRole = "system", role
		}
		infos[f.ID] = info
	}
	return s.st.EnsureMicrosoftMailFoldersContext(ctx, s.sourceID, infos)
}

// applyPage stores one delta page for a folder. New messages are downloaded.
// Known messages update their folder and observed categories, and lose any
// deletion mark, because the mailbox has
// them again. A message in Deleted Items keeps its mark, as a Gmail message in
// Trash does. In an incremental round (seen is nil), known messages are also
// downloaded again, because delta reports them only when they changed. A walk
// (seen is not nil) returns every message, so it downloads again only drafts,
// whose content can change under the same ID. Removed messages are looked up
// with relocate. A walk collects the IDs of live messages in seen.
func (s *syncer) applyPage(ctx context.Context, folderID string, items []DeltaMessage, seen map[string]bool) error {
	folderLabel := s.labels[folderID]
	var live []DeltaMessage
	var liveIDs, removedIDs []string
	for _, m := range items {
		if m.Removed != nil {
			removedIDs = append(removedIDs, m.ID)
			continue
		}
		live = append(live, m)
		liveIDs = append(liveIDs, m.ID)
		if seen != nil {
			seen[m.ID] = true
		}
	}

	known, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, append(liveIDs, removedIDs...))
	if err != nil {
		return err
	}
	var todo []DeltaMessage
	for _, m := range live {
		// One incremental change may reopen one attempt; a walk may not.
		if seen == nil && !s.refusedThisRun[m.ID] && s.refusalCount(m.ID) >= refusalLimit && s.cursors[recoveredPrefix+m.ID] == "" {
			s.cursors[recoveredPrefix+m.ID] = "1"
			s.cursors[refusedPrefix+m.ID] = strconv.Itoa(refusalLimit - 1)
			delete(s.refusedThisRun, m.ID)
		}
		id, ok := known[m.ID]
		if ok && folderID != s.trash {
			if err := s.st.ClearMessageDeletedFromSourceContext(ctx, s.sourceID, m.ID); err != nil {
				return err
			}
		}
		if !ok {
			todo = append(todo, m)
			continue
		}
		if err := s.setFolder(ctx, id, folderLabel, m.Categories); err != nil {
			return err
		}
		if seen == nil || (s.drafts != "" && folderID == s.drafts) {
			m.archiveID = id
			todo = append(todo, m)
		}
	}
	if err := s.download(ctx, folderID, todo); err != nil {
		return err
	}

	removed := map[string]int64{}
	for _, id := range removedIDs {
		_, retry := s.cursors[retryPrefix+id]
		if msgID, ok := known[id]; ok || retry {
			removed[id] = msgID
		}
	}
	return s.relocate(ctx, folderID, removed)
}

// afterStore makes sure that every attachment of a stored MIME has a row. For
// a refreshed message, it then drops the rows of parts that the new MIME no
// longer has. If a row is missing, the old rows stay and it returns an error.
func (s *syncer) afterStore(ctx context.Context, m DeltaMessage, raw []byte) error {
	msgID := m.archiveID
	if msgID == 0 {
		ids, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, []string{m.ID})
		if err != nil {
			return err
		}
		msgID = ids[m.ID]
	}
	// Known messages already saved their categories before the MIME download.
	if m.archiveID == 0 && m.Categories != nil {
		if _, err := s.st.ReconcileMicrosoftMailLabelsContext(ctx, msgID, nil, m.Categories); err != nil {
			return fmt.Errorf("save Microsoft categories: %w", err)
		}
	}
	if s.opts.AttachmentsDir == "" {
		return nil // no attachment rows are written
	}
	parsed, err := mime.ParseWithRecovery(raw, "")
	if err != nil {
		// The MIME did not parse, so its attachments are unknown. Keep the
		// rows that are there.
		s.log.Warn("MIME did not parse, keeping attachment rows", "id", m.ID, "error", err)
		return nil
	}
	complete, err := s.attachmentsStored(ctx, msgID, parsed.Attachments)
	if err != nil {
		return err
	}
	if !complete {
		return errors.New("an attachment was not stored")
	}
	if m.archiveID == 0 {
		return nil
	}
	keep := make([]string, 0, len(parsed.Attachments))
	for _, a := range parsed.Attachments {
		if len(a.Content) > 0 { // storage writes no row for an empty file
			keep = append(keep, a.PartKey)
		}
	}
	if err := s.st.DeleteMIMEAttachmentsExceptContext(ctx, msgID, keep); err != nil {
		return err
	}
	return s.st.RecomputeMessageAttachmentStatsContext(ctx, msgID)
}

// attachmentsStored checks only nonempty parts, since storage skips empty files.
func (s *syncer) attachmentsStored(ctx context.Context, messageID int64, atts []mime.Attachment) (bool, error) {
	parts := make([]store.AttachmentRef, 0, len(atts))
	for _, a := range atts {
		if len(a.Content) > 0 {
			parts = append(parts, store.AttachmentRef{SourcePartKey: a.PartKey, ContentHash: a.ContentHash})
		}
	}
	return s.st.AttachmentPartsStoredContext(ctx, messageID, parts)
}

// retryMessages retries failed message downloads and incomplete attachments. A message that is gone is marked deleted.
func (s *syncer) retryMessages(ctx context.Context) error {
	var ids []string
	for key := range s.cursors {
		if id, ok := strings.CutPrefix(key, retryPrefix); ok {
			ids = append(ids, id)
		}
	}
	// A marker is removed only when its retry is done, so every error path
	// leaves it in the checkpoint for the next sync.
	for _, id := range ids {
		key := retryPrefix + id
		if folder, pending := s.cursors[relocatePrefix+id]; pending {
			known, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, []string{id})
			if err != nil {
				return err
			}
			if err := s.relocate(ctx, folder, map[string]int64{id: known[id]}); err != nil {
				return err
			}
			continue
		}
		if s.refusalCount(id) >= refusalLimit {
			continue
		}
		known, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, []string{id})
		if err != nil {
			return err
		}
		info, err := s.c.LookupMessage(ctx, id)
		parent := info.ParentFolderID
		if errors.Is(err, msgraph.ErrNotFound) || (err == nil && s.deletions != "" && parent == s.deletions) {
			if known[id] != 0 {
				if err := s.st.MarkMessagesDeletedBatch(ctx, s.sourceID, []string{id}); err != nil {
					return err
				}
				s.sum.Deleted++
			}
			if err := s.settle(ctx, id, "message_gone"); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var status *msgraph.StatusError
			if errors.As(err, &status) && status.StatusCode == http.StatusBadRequest {
				if err := s.recordRefusal(ctx, DeltaMessage{ID: id}, status); err != nil {
					return err
				}
			}
			s.log.Warn("message lookup failed, retrying on the next sync", "id", id, "error", err)
			s.sum.Errors++
			continue
		}
		if _, ok := s.labels[parent]; !ok {
			s.cursors[key] = parent // a folder this run did not list
			continue
		}
		if messageID := known[id]; messageID != 0 {
			if err := s.setFolder(ctx, messageID, s.labels[parent], info.Categories); err != nil {
				return err
			}
		}
		// download clears the marker only after the message is stored.
		if err := s.download(ctx, parent, []DeltaMessage{{ID: id, ReceivedDateTime: info.ReceivedDateTime, Categories: info.Categories, archiveID: known[id]}}); err != nil {
			s.cursors[key] = parent
			return err
		}
	}
	return nil
}

// retireFolder handles a folder that has a saved cursor but is no longer in
// the mailbox. Each archived message still labeled with it is looked up: it
// moved to another folder, or it is gone.
func (s *syncer) retireFolder(ctx context.Context, folderID string) error {
	labelID, err := s.st.LabelIDContext(ctx, s.sourceID, folderID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.reconcileWalk(ctx, folderID, labelID, nil)
}

// reconcileWalk looks up the archived messages of a folder that a complete
// walk did not return. They left the folder while no delta cursor covered it,
// for example after the cursor expired.
func (s *syncer) reconcileWalk(ctx context.Context, folderID string, folderLabel int64, seen map[string]bool) error {
	missing, err := s.st.MessageIDsWithLabelContext(ctx, s.sourceID, folderLabel)
	if err != nil {
		return err
	}
	for key, folder := range s.cursors {
		if id, ok := strings.CutPrefix(key, retryPrefix); ok && folder == folderID && s.refusalCount(id) >= refusalLimit {
			if _, exists := missing[id]; !exists {
				missing[id] = 0
			}
		}
	}
	for sourceMsgID := range missing {
		if seen[sourceMsgID] {
			delete(missing, sourceMsgID)
		}
	}
	return s.relocate(ctx, folderID, missing)
}

// relocate finds where known messages went: source message ID -> message ID.
// A message that Graph still finds in a mail folder moved, and one it cannot
// find, or finds in Recoverable Items, is marked deleted.
func (s *syncer) relocate(ctx context.Context, folderID string, msgs map[string]int64) error {
	var gone []string
	var toSettle []string
	for id, msgID := range msgs {
		info, err := s.c.LookupMessage(ctx, id)
		parent := info.ParentFolderID
		if errors.Is(err, msgraph.ErrNotFound) || (err == nil && s.deletions != "" && parent == s.deletions) {
			toSettle = append(toSettle, id)
			if msgID != 0 {
				gone = append(gone, id)
			}
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var status *msgraph.StatusError
			if errors.As(err, &status) && status.StatusCode == http.StatusBadRequest {
				if _, ok := s.cursors[retryPrefix+id]; !ok {
					s.cursors[retryPrefix+id] = folderID
				}
				if _, counted := s.refusedThisRun[id]; !counted && s.refusalCount(id) < refusalLimit {
					if err := s.recordRefusal(ctx, DeltaMessage{ID: id}, status); err != nil {
						return err
					}
					s.sum.Errors++
				}
				delete(s.cursors, relocatePrefix+id)
				continue
			}
			if _, refused := s.cursors[refusedPrefix+id]; refused {
				s.cursors[relocatePrefix+id] = folderID
				s.log.Warn("message lookup failed, retrying on the next sync", "id", id, "error", err)
				s.sum.Errors++
				continue
			}
			return fmt.Errorf("look up removed message: %w", err)
		}
		if _, retry := s.cursors[retryPrefix+id]; retry {
			s.cursors[retryPrefix+id] = parent
		}
		if msgID == 0 {
			delete(s.cursors, relocatePrefix+id)
			continue
		}
		// A folder this run did not list is picked up on the next sync.
		if label, ok := s.labels[parent]; ok {
			if err := s.setFolder(ctx, msgID, label, info.Categories); err != nil {
				return err
			}
		}
		delete(s.cursors, relocatePrefix+id)
	}
	if len(gone) > 0 {
		if err := s.st.MarkMessagesDeletedBatch(ctx, s.sourceID, gone); err != nil {
			return err
		}
		s.sum.Deleted += len(gone)
	}
	for _, id := range toSettle {
		if err := s.settle(ctx, id, "message_gone"); err != nil {
			return err
		}
	}
	return nil
}

func (s *syncer) setFolder(ctx context.Context, messageID, label int64, categories *[]string) error {
	changed, err := s.st.ReconcileMicrosoftMailLabelsContext(ctx, messageID, &label, categories)
	if changed {
		s.sum.Moved++
	}
	return err
}

type fetched struct {
	msg DeltaMessage
	raw []byte
	err error
}

func (s *syncer) refusalCount(id string) int {
	n, _ := strconv.Atoi(s.cursors[refusedPrefix+id])
	return n
}

func (s *syncer) loadUnresolved(ctx context.Context) error {
	_, items, err := s.st.ListUnresolvedSyncItems(ctx, s.sourceID, 0, math.MaxInt32)
	if err != nil {
		return err
	}
	s.unresolved = make(map[string]string, len(items))
	for _, item := range items {
		s.unresolved[item.SourceMessageID] = item.ErrorMessage
	}
	return nil
}

func (s *syncer) recordRefusal(ctx context.Context, msg DeltaMessage, status *msgraph.StatusError) error {
	n := s.refusalCount(msg.ID) + 1
	message := fmt.Sprintf("Graph %d %s (attempt %d of %d)", status.StatusCode, status.Reason, n, refusalLimit)
	if !msg.ReceivedDateTime.IsZero() {
		message = fmt.Sprintf("Received %s: %s", msg.ReceivedDateTime.Format(time.RFC3339), message)
	} else if previous, ok := strings.CutPrefix(s.unresolved[msg.ID], "Received "); ok {
		if date, _, ok := strings.Cut(previous, ": Graph "); ok {
			message = "Received " + date + ": " + message
		}
	}
	if err := s.st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: s.syncID, SourceMessageID: msg.ID, Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "msmail_refused", ErrorMessage: message}); err != nil {
		return err
	}
	s.cursors[refusedPrefix+msg.ID] = strconv.Itoa(n)
	s.unresolved[msg.ID] = message
	s.refusedThisRun[msg.ID] = false
	return nil
}

func (s *syncer) summarizeUnresolved(ctx context.Context) error {
	_, items, err := s.st.ListUnresolvedSyncItems(ctx, s.sourceID, 0, math.MaxInt32)
	if err != nil {
		return err
	}
	for _, item := range items {
		s.sum.Unresolved = append(s.sum.Unresolved, fmt.Sprintf("%s: %s", item.SourceMessageID, item.ErrorMessage))
	}
	return nil
}

func (s *syncer) settle(ctx context.Context, id, kind string) error {
	if _, ok := s.unresolved[id]; ok {
		if err := s.st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: s.syncID, SourceMessageID: id, Phase: "fetch", Status: store.SyncRunItemStatusResolved, ErrorKind: kind, ErrorMessage: kind}); err != nil {
			return err
		}
	}
	delete(s.unresolved, id)
	delete(s.cursors, retryPrefix+id)
	delete(s.cursors, refusedPrefix+id)
	delete(s.cursors, relocatePrefix+id)
	delete(s.cursors, recoveredPrefix+id)
	return nil
}

// download fetches messages with fetchWorkers parallel requests and stores
// them one at a time. A message that disappears before its download is
// looked up. Other download failures are saved for retry while the page advances.
func (s *syncer) download(ctx context.Context, folderID string, msgs []DeltaMessage) error {
	folderLabel := s.labels[folderID]
	msgs = slices.DeleteFunc(msgs, func(m DeltaMessage) bool {
		mimeRefused, counted := s.refusedThisRun[m.ID]
		return mimeRefused || (s.refusalCount(m.ID) >= refusalLimit && !counted)
	})
	if len(msgs) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(ctx)
	jobs := make(chan DeltaMessage)
	results := make(chan fetched, fetchWorkers)
	g.Go(func() error {
		defer close(jobs)
		for _, m := range msgs {
			select {
			case jobs <- m:
			case <-gctx.Done():
				return gctx.Err()
			}
		}
		return nil
	})
	for range fetchWorkers {
		g.Go(func() error {
			for m := range jobs {
				raw, err := s.c.GetMIME(gctx, m.ID)
				if gctx.Err() != nil {
					return gctx.Err()
				}
				select {
				case results <- fetched{m, raw, err}:
				case <-gctx.Done():
					return gctx.Err()
				}
			}
			return nil
		})
	}
	var fetchErr error
	go func() {
		fetchErr = g.Wait()
		close(results)
	}()

	// A message that fails to store stops the page, so the cursor does not
	// move past it; the next sync retries the page. Results are drained so
	// the workers can exit.
	var storeErr error
	vanished := map[string]int64{}
	for r := range results {
		if storeErr != nil {
			continue
		}
		if errors.Is(r.err, msgraph.ErrNotFound) {
			s.cursors[retryPrefix+r.msg.ID] = folderID
			vanished[r.msg.ID] = r.msg.archiveID
			continue
		}
		if r.err != nil {
			s.log.Warn("message download failed, retrying on the next sync", "id", r.msg.ID, "error", r.err)
			s.sum.Errors++
			s.cursors[retryPrefix+r.msg.ID] = folderID
			var status *msgraph.StatusError
			if errors.As(r.err, &status) && status.StatusCode == http.StatusBadRequest {
				if _, counted := s.refusedThisRun[r.msg.ID]; !counted {
					if storeErr = s.recordRefusal(ctx, r.msg, status); storeErr != nil {
						cancel()
					}
				}
				s.refusedThisRun[r.msg.ID] = true
			}
			continue
		}
		sum := sha256.Sum256(r.raw)
		labelIDs := []int64{folderLabel}
		if r.msg.archiveID != 0 {
			var err error
			labelIDs, err = s.st.MessageLabelIDsContext(ctx, r.msg.archiveID)
			if err != nil {
				storeErr = fmt.Errorf("read labels for message %s: %w", r.msg.ID, err)
				cancel()
				continue
			}
		}
		if err := importer.IngestRawMessage(ctx, s.st, s.sourceID, s.opts.Email, s.opts.AttachmentsDir,
			labelIDs, r.msg.ID, hex.EncodeToString(sum[:]), r.raw, r.msg.ReceivedDateTime, s.log, s.opts.RelayedSenders); err != nil {
			storeErr = fmt.Errorf("store message %s: %w", r.msg.ID, err)
			s.sum.Errors++
			cancel()
			continue
		}
		if err := s.afterStore(ctx, r.msg, r.raw); err != nil {
			// A later walk skips stored messages, so incomplete processing needs a retry.
			s.log.Warn("processing after message storage failed, retrying on the next sync", "id", r.msg.ID, "error", err)
			s.sum.Errors++
			s.cursors[retryPrefix+r.msg.ID] = folderID
			if _, ok := s.unresolved[r.msg.ID]; ok {
				storeErr = s.st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: s.syncID, SourceMessageID: r.msg.ID, Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "attachment_error", ErrorMessage: err.Error()})
				if storeErr != nil {
					cancel()
				}
			}
		} else if storeErr = s.settle(ctx, r.msg.ID, "acquired"); storeErr != nil {
			cancel()
		}
		if r.msg.archiveID == 0 {
			s.sum.Added++
			continue
		}
		s.sum.Updated++
	}
	if storeErr != nil {
		return storeErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if fetchErr != nil {
		return fmt.Errorf("download messages: %w", fetchErr)
	}
	// A message that $value no longer finds may have moved or been deleted.
	return s.relocate(ctx, folderID, vanished)
}
