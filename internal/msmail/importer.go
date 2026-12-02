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
	"net/http"
	"sort"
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
	SourceID int64
	Folders  int
	Added    int
	Updated  int
	Moved    int
	Deleted  int
	Errors   int
	Duration time.Duration
	SetAside []SetAside
}

// SetAside identifies a message Graph repeatedly refused to download.
type SetAside struct {
	ID       string
	Received time.Time
	Reason   string
}

type refusal struct {
	Tries    int       `json:"tries"`
	Received time.Time `json:"received"`
	Reason   string    `json:"reason"`
	Folder   string    `json:"folder"`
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
	// run after it. Each checkpoint contains the full cursor map, so it replaces
	// the earlier map, including keys removed during the interrupted run.
	cursors := map[string]string{}
	if prev, perr := st.GetLastSuccessfulSyncContext(ctx, src.ID); perr == nil && prev != nil && prev.CursorAfter.Valid {
		mergeCursors(cursors, prev.CursorAfter.String)
	}
	if cp, cerr := st.GetLatestCheckpointedSync(src.ID); cerr == nil && cp != nil && cp.CursorBefore.Valid {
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

	s := &syncer{st: st, c: c, opts: opts, log: log, sourceID: src.ID, sum: sum, cursors: cursors, attempted: map[string]bool{}, failed: map[string]bool{}}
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
	for id := range cursors {
		if _, listed := s.labels[id]; listed || strings.HasPrefix(id, retryPrefix) || strings.HasPrefix(id, refusedPrefix) {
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

	var refusedIDs []string
	for key := range cursors {
		if id, ok := strings.CutPrefix(key, refusedPrefix); ok && s.refusal(id).Tries >= refusalLimit {
			refusedIDs = append(refusedIDs, id)
		}
	}
	sort.Strings(refusedIDs)
	for _, id := range refusedIDs {
		r := s.refusal(id)
		if !s.failed[id] {
			sum.Errors++
		}
		item := SetAside{ID: id, Received: r.Received, Reason: r.Reason}
		message := fmt.Sprintf("Message %s (received %s) set aside after %d failed attempts: %s", id, r.Received.Format(time.RFC3339), refusalLimit, r.Reason)
		if err = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: id, Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "msmail_refused", ErrorMessage: message}); err != nil {
			return sum, err
		}
		sum.SetAside = append(sum.SetAside, item)
	}

	if err = st.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		return sum, err
	}
	cp := checkpoint()
	if err = st.UpdateSyncCheckpoint(syncID, cp); err != nil {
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
	clear(dst)
	for k, v := range m {
		if v != "" {
			dst[k] = v
		}
	}
}

type syncer struct {
	// cursors is the saved state: folder ID -> delta link, and
	// retryPrefix + message ID -> folder ID for messages to download again.
	cursors   map[string]string
	attempted map[string]bool
	failed    map[string]bool

	st       *store.Store
	c        *Client
	opts     Options
	log      *slog.Logger
	sourceID int64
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
		if seen == nil && !s.attempted[m.ID] && s.refusal(m.ID).Tries >= refusalLimit {
			s.clearRetry(m.ID)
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
		if msgID, ok := known[id]; ok {
			removed[id] = msgID
		} else if s.refusal(id).Tries > 0 {
			if err := s.clearRefusalIfGone(ctx, id); err != nil {
				return err
			}
		}
	}
	return s.relocate(ctx, removed)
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
			s.clearRetry(id)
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
	for key := range s.cursors {
		id, ok := strings.CutPrefix(key, refusedPrefix)
		if ok && s.refusal(id).Folder == folderID && !seen[id] {
			if err := s.clearRefusalIfGone(ctx, id); err != nil {
				return err
			}
		}
	}
	missing, err := s.st.MessageIDsWithLabelContext(ctx, s.sourceID, folderLabel)
	if err != nil {
		return err
	}
	for sourceMsgID := range missing {
		if seen[sourceMsgID] {
			delete(missing, sourceMsgID)
		}
	}
	return s.relocate(ctx, missing)
}

// relocate finds where known messages went: source message ID -> message ID.
// A message that Graph still finds in a mail folder moved, and one it cannot
// find, or finds in Recoverable Items, is marked deleted.
func (s *syncer) relocate(ctx context.Context, msgs map[string]int64) error {
	var gone []string
	for id, msgID := range msgs {
		info, err := s.c.LookupMessage(ctx, id)
		parent := info.ParentFolderID
		if errors.Is(err, msgraph.ErrNotFound) || (err == nil && s.deletions != "" && parent == s.deletions) {
			s.clearRetry(id)
			gone = append(gone, id)
			continue
		}
		if err != nil {
			return fmt.Errorf("look up removed message: %w", err)
		}
		// A folder this run did not list is picked up on the next sync.
		if label, ok := s.labels[parent]; ok {
			if err := s.setFolder(ctx, msgID, label, info.Categories); err != nil {
				return err
			}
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

func (s *syncer) clearRefusalIfGone(ctx context.Context, id string) error {
	info, err := s.c.LookupMessage(ctx, id)
	if errors.Is(err, msgraph.ErrNotFound) || (err == nil && s.deletions != "" && info.ParentFolderID == s.deletions) {
		s.clearRetry(id)
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up refused message: %w", err)
	}
	return nil
}

func (s *syncer) clearRetry(id string) {
	delete(s.cursors, retryPrefix+id)
	delete(s.cursors, refusedPrefix+id)
}

func (s *syncer) refusal(id string) refusal {
	var r refusal
	_ = json.Unmarshal([]byte(s.cursors[refusedPrefix+id]), &r)
	return r
}

// download fetches messages with fetchWorkers parallel requests and stores
// them one at a time. A message that disappears before its download is
// skipped. Other download failures are saved for retry while the page advances.
func (s *syncer) download(ctx context.Context, folderID string, msgs []DeltaMessage) error {
	folderLabel := s.labels[folderID]
	filtered := make([]DeltaMessage, 0, len(msgs))
	for _, m := range msgs {
		if s.refusal(m.ID).Tries < refusalLimit && !s.attempted[m.ID] {
			s.attempted[m.ID] = true
			filtered = append(filtered, m)
		}
	}
	msgs = filtered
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
			s.clearRetry(r.msg.ID)
			if r.msg.archiveID != 0 {
				vanished[r.msg.ID] = r.msg.archiveID
			}
			continue
		}
		if r.err != nil {
			s.log.Warn("message download failed, retrying on the next sync", "id", r.msg.ID, "error", r.err)
			s.sum.Errors++
			s.failed[r.msg.ID] = true
			s.cursors[retryPrefix+r.msg.ID] = folderID
			var status *msgraph.StatusError
			if errors.As(r.err, &status) && status.StatusCode == http.StatusBadRequest {
				refused := s.refusal(r.msg.ID)
				refused.Tries++
				refused.Received = r.msg.ReceivedDateTime
				refused.Folder = folderID
				refused.Reason = fmt.Sprintf("Graph %d %s: %s", status.StatusCode, status.Code, status.Message)
				data, marshalErr := json.Marshal(refused)
				if marshalErr != nil {
					storeErr = marshalErr
					cancel()
					continue
				}
				s.cursors[refusedPrefix+r.msg.ID] = string(data)
				if refused.Tries >= refusalLimit {
					delete(s.cursors, retryPrefix+r.msg.ID)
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
		if err := importer.IngestRawMessage(ctx, s.st, s.sourceID, s.opts.Email, s.opts.AttachmentsDir,
			labelIDs, r.msg.ID, hex.EncodeToString(sum[:]), r.raw, r.msg.ReceivedDateTime, s.log, s.opts.RelayedSenders); err != nil {
			storeErr = fmt.Errorf("store message %s: %w", r.msg.ID, err)
			s.sum.Errors++
			cancel()
			continue
		}
		s.clearRetry(r.msg.ID)
		if err := s.afterStore(ctx, r.msg, r.raw); err != nil {
			// A later walk skips stored messages, so incomplete processing needs a retry.
			s.log.Warn("processing after message storage failed, retrying on the next sync", "id", r.msg.ID, "error", err)
			s.sum.Errors++
			s.cursors[retryPrefix+r.msg.ID] = folderID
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
	return s.relocate(ctx, vanished)
}
