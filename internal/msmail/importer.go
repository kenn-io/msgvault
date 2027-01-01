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
	"slices"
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
// an interrupted walk starts over.
const walkPrefix = "walk:"

// categoryDeltaPrefix identifies cursors created with categories, isRead, and isDraft
// in $select. Older cursors, including mailbox-state-v1:,
// cannot gain fields, so their folders rewalk once. The old cursor covers
// content changes until the replacement walk finishes.
const categoryDeltaPrefix = "mailbox-state-v2:"

// retryPrefix marks a saved-state key that names a message to download again.
const retryPrefix = "retry:"

// retryDraftPrefix marks a retry value whose archived copy was a draft so a
// later delivery retry still updates its RFC Message-ID.
const retryDraftPrefix = "draft:"

// fetchWorkers is the number of parallel $value downloads. Microsoft documents
// four concurrent requests per mailbox as the limit.
const fetchWorkers = 4

// systemFolders maps Graph well-known folder names to the label system role
// they carry. Each one is labelled "system"; Sent Items and Drafts have a role.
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
	SourceID int64
	Folders  int
	Added    int
	Updated  int
	Moved    int
	Deleted  int
	Errors   int
	Duration time.Duration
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
	if prev, perr := st.GetLastSuccessfulSyncByType(ctx, src.ID, SourceType); perr == nil && prev != nil && prev.CursorAfter.Valid {
		mergeCursors(cursors, prev.CursorAfter.String)
	}
	if cp, cerr := st.GetLatestCheckpointedSyncByType(ctx, src.ID, SourceType); cerr == nil && cp != nil && cp.CursorBefore.Valid {
		mergeCursors(cursors, cp.CursorBefore.String)
	}

	rederive.Heal(ctx, log, st, src)
	syncID, err := st.StartSyncContext(ctx, src.ID, SourceType)
	if err != nil {
		return nil, err
	}
	st = st.ScopedToSync(src.ID, syncID)
	checkpoint := func() (*store.Checkpoint, error) {
		blob, err := json.Marshal(cursors, json.Deterministic(true))
		if err != nil {
			return nil, fmt.Errorf("encode mail folder cursors: %w", err)
		}
		return &store.Checkpoint{
			PageToken:         string(blob),
			MessagesProcessed: int64(sum.Added + sum.Updated + sum.Moved + sum.Deleted),
			MessagesAdded:     int64(sum.Added),
			MessagesUpdated:   int64(sum.Updated),
			ErrorsCount:       int64(sum.Errors),
		}, nil
	}
	defer func() {
		if err != nil {
			cp, cpErr := checkpoint()
			if cpErr != nil {
				// Keep the last saved cursors instead of replacing them.
				err = errors.Join(err, cpErr)
				_ = st.FailSync(syncID, err.Error())
				return
			}
			_ = st.FailSyncWithCheckpoint(syncID, err.Error(), cp)
		}
	}()

	// A message with an earlier failure settles when its content stores, with or without a retry marker.
	failures, err := st.ListUnresolvedSyncItemErrors(ctx, src.ID)
	if err != nil {
		return sum, fmt.Errorf("list unresolved messages: %w", err)
	}
	// Only Microsoft message failures; a file import may share the source.
	unresolved := make(map[string]bool, len(failures))
	for _, item := range failures {
		switch item.ErrorKind {
		case "msmail_download", "msmail_attachment", "ingest_error":
			unresolved[item.SourceMessageID] = true
		}
	}
	saveCheckpoint := func() error {
		cp, cpErr := checkpoint()
		if cpErr != nil {
			return cpErr
		}
		return st.UpdateSyncCheckpoint(syncID, cp)
	}
	s := &syncer{st: st, c: c, opts: opts, log: log, sourceID: src.ID, syncID: syncID, sum: sum, cursors: cursors, saveCheckpoint: saveCheckpoint, retried: map[string]bool{}, movedFromDrafts: map[string]bool{}, refreshed: map[string]bool{}, unresolved: unresolved}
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
	// A removed folder's cursor stays until the observations its retirement
	// queued are saved, so a failed run retires the folder again.
	var retired []string
	for id := range cursors {
		if _, listed := s.labels[id]; listed || strings.HasPrefix(id, retryPrefix) {
			continue
		}
		retired = append(retired, id)
	}
	slices.Sort(retired)
	for _, id := range retired {
		if err = s.retireFolder(ctx, id); err != nil {
			return sum, fmt.Errorf("retire removed folder: %w", err)
		}
	}
	if err = s.saveObserved(ctx); err != nil {
		return sum, err
	}
	for _, id := range retired {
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
			oldCursor = strings.TrimPrefix(strings.TrimPrefix(link, "categories-v1:"), "mailbox-state-v1:")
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
				// The token expired. Walk the folder again.
				log.Info("delta token expired, walking folder again", "folder", f.Path)
				link, seen, restarted = DeltaStartURL(f.ID), map[string]bool{}, true
				continue
			}
			if perr != nil {
				return sum, fmt.Errorf("folder %s: %w", f.Path, perr)
			}
			// Record a new folder before writing its first page so an
			// interrupted walk still retires the folder if it is removed.
			if cursors[f.ID] == "" {
				cursors[f.ID] = walkPrefix
				cp, cpErr := checkpoint()
				if cpErr != nil {
					return sum, cpErr
				}
				if err = st.UpdateSyncCheckpoint(syncID, cp); err != nil {
					return sum, err
				}
			}
			if err = s.applyPage(ctx, f.ID, page.Value, seen); err != nil {
				return sum, fmt.Errorf("folder %s: %w", f.Path, err)
			}
			if page.NextLink == "" && seen != nil {
				if err = s.reconcileWalk(ctx, s.labels[f.ID], seen); err != nil {
					return sum, fmt.Errorf("folder %s: %w", f.Path, err)
				}
			}
			// Observations are saved before the cursor moves past them, so a
			// failure checkpoint never records a cursor beyond unsaved state.
			if err = s.saveObserved(ctx); err != nil {
				return sum, err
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
			cp, cpErr := checkpoint()
			if cpErr != nil {
				return sum, cpErr
			}
			if err = st.UpdateSyncCheckpoint(syncID, cp); err != nil {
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

	if err = st.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		return sum, err
	}
	cp, err := checkpoint()
	if err != nil {
		return sum, err
	}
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
	// retryPrefix + message ID -> folder ID for messages to download again.
	cursors        map[string]string
	saveCheckpoint func() error

	st       *store.Store
	c        *Client
	opts     Options
	log      *slog.Logger
	sourceID int64
	syncID   int64
	// unresolved holds message IDs with failures from earlier runs.
	unresolved map[string]bool
	sum        *Summary
	labels     map[string]int64 // Graph folder ID -> label ID

	// drafts and sent are the Drafts and Sent Items folders. A draft keeps its
	// ID while it is edited, so a known draft is downloaded again when delta
	// reports it.
	drafts string
	sent   string

	// inbox is the Inbox folder. observed collects what Graph reported about
	// each archived message's folder and read state; saveObserved writes it
	// before the cursor advances. retried names the retry markers of stored
	// messages, which saveObserved clears once their observations are saved.
	// movedFromDrafts remembers messages relocated out of Drafts earlier in
	// this sync so a subsequent walk of their destination folder still refreshes
	// their delivered MIME and RFC Message-ID.
	inbox           string
	observed        []store.MicrosoftMailboxObservation
	retried         map[string]bool
	movedFromDrafts map[string]bool
	refreshed       map[string]bool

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
		case "inbox":
			s.inbox = id
		case "sentitems":
			s.sent = id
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
	knownFolders := make(map[string]bool, len(s.cursors))
	for id := range s.cursors {
		if !strings.HasPrefix(id, retryPrefix) {
			knownFolders[id] = true
		}
	}
	rewalks, err := s.st.PlanMicrosoftMailFolderRewalksContext(ctx, s.sourceID, infos, knownFolders)
	if err != nil {
		return nil, err
	}
	rewalkDirty := false
	for _, id := range rewalks {
		if cur, ok := s.cursors[id]; ok && strings.HasPrefix(cur, categoryDeltaPrefix) {
			s.cursors[id] = strings.TrimPrefix(cur, categoryDeltaPrefix)
			rewalkDirty = true
		}
	}
	if rewalkDirty {
		// Persist the required replacement walk before committing the label
		// merge so a checkpoint failure leaves the unmerged labels intact and
		// never loses the scan.
		if err := s.saveCheckpoint(); err != nil {
			return nil, err
		}
	}
	return s.st.EnsureMicrosoftMailFoldersContext(ctx, s.sourceID, infos, knownFolders)
}

// applyPage stores one delta page for a folder. New messages are downloaded.
// Known messages update their folder and observed categories, and lose any
// deletion mark, because the mailbox has
// them again. A message in Deleted Items keeps its mark, as a Gmail message in
// Trash does. In an incremental round (seen is nil), known messages are also
// downloaded again, because delta reports them only when they changed. A walk
// (seen is not nil) returns every message, so it downloads again drafts and newly sent messages,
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

	known, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, liveIDs)
	if err != nil {
		return err
	}
	// Capture prior draft state before setFolder moves the message off Drafts,
	// covering both is_sent=FALSE drafts and legacy drafts archived before
	// is_sent existed.
	var unsent map[string]bool
	var inDrafts map[string]int64
	if folderID != s.drafts && len(known) > 0 {
		unsent, err = s.st.UnsentMessagesContext(ctx, s.sourceID, liveIDs)
		if err != nil {
			return err
		}
		if s.drafts != "" {
			if draftsLabel, ok := s.labels[s.drafts]; ok {
				inDrafts, err = s.st.MessageIDsWithLabelContext(ctx, s.sourceID, draftsLabel)
				if err != nil {
					return err
				}
			}
		}
	}
	var todo []DeltaMessage
	for _, m := range live {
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
		wasDraft := unsent[m.ID] || inDrafts[m.ID] != 0 || s.movedFromDrafts[m.ID] ||
			strings.HasPrefix(s.cursors[retryPrefix+m.ID], retryDraftPrefix)
		if wasDraft && m.IsDraft == nil && folderID != s.drafts && (s.sent == "" || folderID != s.sent) {
			if info, lerr := s.c.LookupMessage(ctx, m.ID); lerr == nil && info.IsDraft != nil {
				m.IsDraft = info.IsDraft
			}
		}
		delivered := (m.IsDraft != nil && !*m.IsDraft) || (m.IsDraft == nil && s.sent != "" && folderID == s.sent)
		if wasDraft && delivered && (s.drafts == "" || folderID != s.drafts) {
			// Persist the draft-delivery retry before setFolder removes the
			// Drafts label so a storage failure or crash cannot lose draft state.
			s.setRetry(m.ID, folderID, true)
			if err := s.saveCheckpoint(); err != nil {
				return err
			}
		}
		if err := s.setFolder(ctx, id, folderLabel, m.Categories); err != nil {
			return err
		}
		if seen == nil || (wasDraft && delivered) || (s.drafts != "" && folderID == s.drafts) {
			m.archiveID = id
			m.wasDraft = wasDraft
			todo = append(todo, m)
			continue
		}
		s.observe(m.ID, folderID, m.IsRead)
	}
	if err := s.download(ctx, folderID, todo); err != nil {
		return err
	}

	// A removal can refer to a message first downloaded on this page.
	removed, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, removedIDs)
	if err != nil {
		return err
	}
	return s.relocateWithRetry(ctx, removed, nil, s.drafts != "" && folderID == s.drafts)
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

// record notes a message's outcome, so Sources shows a failure until a later sync settles it.
func (s *syncer) record(ctx context.Context, id, status, kind string) error {
	err := s.st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: s.syncID, SourceMessageID: id, Phase: "fetch", Status: status, ErrorKind: kind})
	if err != nil {
		return fmt.Errorf("record message outcome: %w", err)
	}
	return nil
}

// hiddenItemStoreIDMessage is Exchange Online's error text when an immutable
// message ID resolves to an item in a hidden Recoverable Items folder (such as
// Purges) that delegated Mail.Read cannot open.
const hiddenItemStoreIDMessage = "The store ID provided isn't an ID of an item"

// isHiddenItemForbidden reports whether Graph refused a single message lookup
// because Exchange moved the item into a hidden Recoverable Items folder.
// Genuine permission failures (for example, a revoked Mail.Read scope) return
// ErrorAccessDenied without this store-ID detail and stay fatal.
func isHiddenItemForbidden(err error) bool {
	if !errors.Is(err, msgraph.ErrForbidden) {
		return false
	}
	apiErr, ok := errors.AsType[*msgraph.APIError](err)
	if !ok {
		return false
	}
	return apiErr.Code == "ErrorAccessDenied" &&
		strings.Contains(apiErr.Message, hiddenItemStoreIDMessage)
}

// messageGone reports whether a LookupMessage result means the message is no
// longer in an accessible mail folder: Graph returned 404, found it in
// Recoverable Items, or refused its store ID because Exchange moved it to a
// hidden Recoverable Items folder.
func (s *syncer) messageGone(info MessageInfo, err error) bool {
	return errors.Is(err, msgraph.ErrNotFound) ||
		isHiddenItemForbidden(err) ||
		(err == nil && s.deletions != "" && info.ParentFolderID == s.deletions)
}

// retryMessages retries failed message downloads and incomplete attachments. A message that is gone is marked deleted.
func (s *syncer) retryMessages(ctx context.Context) error {
	var ids []string
	for key := range s.cursors {
		if id, ok := strings.CutPrefix(key, retryPrefix); ok {
			ids = append(ids, id)
		}
	}
	// A failure whose retry marker was never saved is looked up too.
	for id := range s.unresolved {
		if _, marked := s.cursors[retryPrefix+id]; !marked {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var inDrafts map[string]int64
	if len(ids) > 0 && s.drafts != "" {
		if draftsLabel, ok := s.labels[s.drafts]; ok {
			var err error
			inDrafts, err = s.st.MessageIDsWithLabelContext(ctx, s.sourceID, draftsLabel)
			if err != nil {
				return err
			}
		}
	}
	// A marker is removed only when its retry is done, so every error path
	// leaves it in the checkpoint for the next sync.
	for _, id := range ids {
		key := retryPrefix + id
		wasDraft := strings.HasPrefix(s.cursors[key], retryDraftPrefix) || inDrafts[id] != 0
		known, err := s.st.MessageExistsBatchContext(ctx, s.sourceID, []string{id})
		if err != nil {
			return err
		}
		if !wasDraft && known[id] != 0 {
			unsent, err := s.st.UnsentMessagesContext(ctx, s.sourceID, []string{id})
			if err != nil {
				return err
			}
			wasDraft = unsent[id]
		}
		info, err := s.c.LookupMessage(ctx, id)
		if s.messageGone(info, err) {
			// An archived message keeps an attachment failure after the provider removes it.
			if known[id] != 0 {
				if err := s.st.MarkMessagesDeletedBatch(ctx, s.sourceID, []string{id}); err != nil {
					return err
				}
				s.sum.Deleted++
			} else if err := s.record(ctx, id, store.SyncRunItemStatusSkipped, "message_gone"); err != nil {
				return err
			}
			delete(s.cursors, key)
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Warn("message lookup failed, retrying on the next sync", "id", id, "error", err)
			s.sum.Errors++
			continue
		}
		parent := info.ParentFolderID
		if _, ok := s.labels[parent]; !ok {
			s.setRetry(id, parent, wasDraft) // a folder this run did not list
			continue
		}
		if messageID := known[id]; messageID != 0 {
			if wasDraft && !strings.HasPrefix(s.cursors[key], retryDraftPrefix) && (s.drafts == "" || parent != s.drafts) {
				// Persist draft delivery evidence before setFolder removes the
				// Drafts label so a crash before download cannot lose it.
				s.setRetry(id, parent, true)
				if err := s.saveCheckpoint(); err != nil {
					return err
				}
			}
			if err := s.setFolder(ctx, messageID, s.labels[parent], info.Categories); err != nil {
				return err
			}
		}
		// The marker clears only after the message is stored and its
		// observation is saved.
		if err := s.download(ctx, parent, []DeltaMessage{{ID: id, ReceivedDateTime: info.ReceivedDateTime, Categories: info.Categories, IsRead: info.IsRead, IsDraft: info.IsDraft, archiveID: known[id], wasDraft: wasDraft}}); err != nil {
			s.setRetry(id, parent, wasDraft)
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
	return s.reconcileWalk(ctx, labelID, nil)
}

// isFileImportMessageID reports whether a source_message_id belongs to a local
// file import (mbox, eml, maildir, emlx, or pst) sharing an msmail source.
// Those messages do not exist in Microsoft Graph and must be excluded from
// folder reconciliation so Graph 404s do not mark them deleted.
func isFileImportMessageID(id string) bool {
	if strings.HasPrefix(id, "mbox:") {
		return true
	}
	if rest, ok := strings.CutPrefix(id, "mbox-"); ok {
		rest = strings.TrimSuffix(rest, store.MboxKeySuffix)
		hash, seq, ok := strings.Cut(rest, "-")
		return ok && len(hash) == 64 && isLowerHex(hash) && isASCIIUint(seq)
	}
	for _, prefix := range []string{"eml-", "maildir-", "emlx-"} {
		if hash, ok := strings.CutPrefix(id, prefix); ok {
			return len(hash) == 64 && isLowerHex(hash)
		}
	}
	if rest, ok := strings.CutPrefix(id, "pst-"); ok {
		fp, entryID, ok := strings.Cut(rest, "-")
		return ok && len(fp) == 12 && isLowerHex(fp) && entryID != ""
	}
	return false
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// reconcileWalk looks up the archived messages of a folder that a complete
// walk did not return. They left the folder while no delta cursor covered it,
// for example after the cursor expired.
func (s *syncer) reconcileWalk(ctx context.Context, folderLabel int64, seen map[string]bool) error {
	missing, err := s.st.MessageIDsWithLabelContext(ctx, s.sourceID, folderLabel)
	if err != nil {
		return err
	}
	for sourceMsgID := range missing {
		if seen[sourceMsgID] || isFileImportMessageID(sourceMsgID) {
			delete(missing, sourceMsgID)
		}
	}
	return s.relocateWithRetry(ctx, missing, nil, s.drafts != "" && folderLabel == s.labels[s.drafts])
}

// relocateWithRetry finds where known messages went: source message ID ->
// message ID. A message that Graph still finds in a mail folder moved, and one
// it cannot find, finds in Recoverable Items, or refuses because Exchange moved
// it to a hidden Recoverable Items folder, is marked deleted.
func (s *syncer) relocateWithRetry(ctx context.Context, msgs map[string]int64, retryDrafts map[string]bool, fromDrafts bool) error {
	var gone []string
	for id, msgID := range msgs {
		info, err := s.c.LookupMessage(ctx, id)
		if s.messageGone(info, err) {
			gone = append(gone, id)
			if retryDrafts != nil {
				s.clearRetry(id)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("look up removed message: %w", err)
		}
		parent := info.ParentFolderID
		s.observe(id, parent, info.IsRead)
		if fromDrafts && !s.refreshed[id] {
			delivered := (info.IsDraft != nil && !*info.IsDraft) || (info.IsDraft == nil && s.sent != "" && parent == s.sent)
			if delivered {
				// Persist the draft-delivery retry before setFolder removes the
				// Drafts label so a failure or crash cannot lose draft state.
				s.movedFromDrafts[id] = true
				s.setRetry(id, parent, true)
				if err := s.saveCheckpoint(); err != nil {
					return err
				}
			}
		}
		// A folder this run did not list is picked up on the next sync.
		if label, ok := s.labels[parent]; ok {
			if err := s.setFolder(ctx, msgID, label, info.Categories); err != nil {
				return err
			}
		}
		if retryDrafts != nil {
			// A message whose $value returned 404 but is still accessible
			// needs a retry so its MIME refresh is not dropped.
			s.setRetry(id, parent, retryDrafts[id])
		}
	}
	if len(gone) > 0 {
		if err := s.st.MarkMessagesDeletedBatch(ctx, s.sourceID, gone); err != nil {
			return err
		}
		s.sum.Deleted += len(gone)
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

// download fetches messages with fetchWorkers parallel requests and stores
// them one at a time. A message that disappears before its download is
// skipped. Other download failures are saved for retry while the page advances.
func (s *syncer) download(ctx context.Context, folderID string, msgs []DeltaMessage) error {
	folderLabel := s.labels[folderID]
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
	vanishedDrafts := map[string]bool{}
	for r := range results {
		if storeErr != nil {
			continue
		}
		retried := s.cursors[retryPrefix+r.msg.ID] != ""
		if errors.Is(r.err, msgraph.ErrNotFound) || isHiddenItemForbidden(r.err) {
			// An archived message keeps an attachment failure after the provider removes it.
			if (retried || s.unresolved[r.msg.ID]) && r.msg.archiveID == 0 {
				if err := s.record(ctx, r.msg.ID, store.SyncRunItemStatusSkipped, "message_gone"); err != nil {
					storeErr = err
					cancel()
					continue
				}
			}
			if r.msg.archiveID == 0 {
				delete(s.cursors, retryPrefix+r.msg.ID)
				continue
			}
			// relocateWithRetry marks it deleted if gone, or keeps a retry if
			// the message is still accessible so the MIME refresh is not lost.
			vanished[r.msg.ID] = r.msg.archiveID
			vanishedDrafts[r.msg.ID] = r.msg.wasDraft
			continue
		}
		if r.err != nil {
			s.log.Warn("message download failed, retrying on the next sync", "id", r.msg.ID, "error", r.err)
			s.sum.Errors++
			s.setRetry(r.msg.ID, folderID, r.msg.wasDraft)
			// A saved message keeps its earlier outcome, such as an attachment failure.
			if r.msg.archiveID == 0 {
				if err := s.record(ctx, r.msg.ID, store.SyncRunItemStatusError, "msmail_download"); err != nil {
					storeErr = err
					cancel()
				}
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
		var sent sql.NullBool
		switch {
		case r.msg.IsDraft != nil:
			sent = sql.NullBool{Bool: !*r.msg.IsDraft, Valid: true}
		case s.drafts != "" && folderID == s.drafts:
			sent = sql.NullBool{Bool: false, Valid: true}
		case r.msg.wasDraft && s.sent != "" && folderID == s.sent:
			sent = sql.NullBool{Bool: true, Valid: true}
		}
		replaceRFCID := r.msg.wasDraft && sent.Valid && sent.Bool
		if err := importer.IngestRawMessageWithSentState(ctx, s.st, s.sourceID, s.opts.Email, s.opts.AttachmentsDir,
			labelIDs, r.msg.ID, hex.EncodeToString(sum[:]), r.raw, r.msg.ReceivedDateTime, s.log, s.opts.RelayedSenders, sent, replaceRFCID); err != nil {
			storeErr = fmt.Errorf("store message %s: %w", r.msg.ID, err)
			s.sum.Errors++
			if r.msg.archiveID == 0 {
				if err := s.record(ctx, r.msg.ID, store.SyncRunItemStatusError, "ingest_error"); err != nil {
					storeErr = errors.Join(storeErr, err)
				} else {
					s.setRetry(r.msg.ID, folderID, r.msg.wasDraft)
				}
			}
			cancel()
			continue
		}
		s.observe(r.msg.ID, folderID, r.msg.IsRead)
		s.refreshed[r.msg.ID] = true
		var recordErr error
		if err := s.afterStore(ctx, r.msg, r.raw); err != nil {
			// A later walk skips stored messages, so incomplete processing needs a retry.
			s.log.Warn("processing after message storage failed, retrying on the next sync", "id", r.msg.ID, "error", err)
			s.sum.Errors++
			s.setRetry(r.msg.ID, folderID, r.msg.wasDraft)
			recordErr = s.record(ctx, r.msg.ID, store.SyncRunItemStatusError, "msmail_attachment")
		} else {
			s.clearRetry(r.msg.ID)
			if retried || s.unresolved[r.msg.ID] {
				recordErr = s.record(ctx, r.msg.ID, store.SyncRunItemStatusResolved, "")
			}
		}
		if recordErr != nil {
			storeErr = recordErr
			cancel()
			continue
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
	// A known message that delta reported but $value no longer finds moved or
	// is gone since the page was read.
	return s.relocateWithRetry(ctx, vanished, vanishedDrafts, false)
}

func (s *syncer) setRetry(id, folderID string, wasDraft bool) {
	val := folderID
	if wasDraft {
		val = retryDraftPrefix + folderID
	}
	s.cursors[retryPrefix+id] = val
	delete(s.retried, retryPrefix+id)
}

// observe queues what Graph reported about a message in folderID for
// saveObserved. A message is in the Inbox only when it is in the Inbox folder.
func (s *syncer) observe(id, folderID string, read *bool) {
	var inbox *bool
	if s.inbox != "" && folderID != "" {
		inbox = new(folderID == s.inbox)
	}
	s.observed = append(s.observed, store.MicrosoftMailboxObservation{ProviderID: id, Inbox: inbox, Read: read})
}

// clearRetry ends a message's retry once saveObserved saves what this run
// observed about it. Until then the marker stays in the checkpoint, since a
// retry may be the only replay of the message's state.
func (s *syncer) clearRetry(id string) {
	if _, ok := s.cursors[retryPrefix+id]; ok {
		s.retried[retryPrefix+id] = true
	}
}

// saveObserved writes the queued observations in one transaction, after the
// messages they describe are stored and before the cursor passes them. It
// then clears the retry markers of stored messages whose retry is done.
func (s *syncer) saveObserved(ctx context.Context) error {
	if err := s.st.ObserveMicrosoftMailboxesContext(ctx, s.sourceID, s.observed); err != nil {
		return err
	}
	s.observed = s.observed[:0]
	for key := range s.retried {
		delete(s.cursors, key)
	}
	clear(s.retried)
	return nil
}
