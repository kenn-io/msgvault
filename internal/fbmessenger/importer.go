package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// errLimitReached signals that ImportOptions.Limit tripped mid-thread so
// the caller should stop importing and not advance the per-thread
// checkpoint past a partially-imported thread.
var errLimitReached = errors.New("fbmessenger: import limit reached")

// fbmessengerCheckpoint is the JSON payload stored in
// sync_runs.cursor_before that records progress through a DYI import so
// a subsequent run can skip already-processed threads. RootDir is
// recorded to guard against a resume attempt against a different export
// directory; ThreadIndex and LastMessageIndex describe the most
// recent committed position.
type fbmessengerCheckpoint struct {
	UnreadDates       int    `json:"unread_dates,omitempty"`
	UnreadDateExample string `json:"unread_date_example,omitempty"`
	RootDir           string `json:"root_dir"`
	ThreadIndex       int    `json:"thread_index"`
	LastMessageIndex  int    `json:"last_message_index"`
}

// ImportOptions configures ImportDYI.
type ImportOptions struct {
	// Me is the importer's own identifier, required to be of the form
	// "<slug>@facebook.messenger". It is stored as the source identifier
	// and used to compute is_from_me.
	Me string
	// RootDir is the DYI export root directory.
	RootDir string
	// Format overrides auto-detection. One of "auto", "json", "html",
	// "both". Empty is treated as "auto".
	Format string
	// AttachmentsDir is the content-addressed attachment storage root.
	// When empty, attachments are not copied to disk but rows are still
	// written with empty storage_path.
	AttachmentsDir string
	// Limit caps the number of messages imported across the whole DYI
	// tree. 0 means no limit.
	Limit int
	// NoResume disables checkpoint-based resume.
	NoResume bool
	// CheckpointEvery is the number of messages between checkpoints.
	// Defaults to 200 when <= 0.
	CheckpointEvery int
	// Logger is the slog logger to use; a discard logger is used when nil.
	Logger *slog.Logger
}

// ImportSummary describes the outcome of a run.
type ImportSummary struct {
	Duration         time.Duration
	ThreadsProcessed int
	// ThreadsSkipped counts whole-thread skips for unparseable
	// message JSON/HTML files that caused the thread to be dropped.
	ThreadsSkipped int64
	// FilesSkipped counts unrecognized sibling files (e.g.
	// message_final.json) that were skipped without aborting the
	// surrounding thread.
	FilesSkipped         int64
	UnreadDates          int
	UnreadDateExample    string
	MessagesProcessed    int64
	MessagesAdded        int64
	MessagesSkipped      int64
	ParticipantsResolved int
	AttachmentsFound     int
	AttachmentsStored    int
	ReactionsAdded       int
	FromMeCount          int64
	Errors               int
	HardErrors           bool
	WasResumed           bool
}

// ImportDYI imports a Facebook Messenger DYI export into the store.
func ImportDYI(ctx context.Context, st *store.Store, opts ImportOptions) (*ImportSummary, error) {
	start := time.Now()
	summary := &ImportSummary{}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if opts.CheckpointEvery <= 0 {
		opts.CheckpointEvery = 200
	}
	format := strings.ToLower(opts.Format)
	if format == "" {
		format = formatAuto
	}
	switch format {
	case formatAuto, formatJSON, "html", "both":
		// valid
	default:
		return nil, fmt.Errorf("fbmessenger: unknown --format %q (valid: auto, json, html, both)", format)
	}

	// Validate --me.
	if opts.Me == "" {
		return nil, errors.New("fbmessenger: --me is required")
	}
	if !strings.HasSuffix(opts.Me, "@"+Domain) {
		return nil, fmt.Errorf("fbmessenger: --me must be a <slug>@%s address, got %q", Domain, opts.Me)
	}

	// Check root dir exists early.
	if info, err := os.Stat(opts.RootDir); err != nil {
		return nil, fmt.Errorf("fbmessenger: root dir: %w", err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("fbmessenger: root is not a directory: %s", opts.RootDir)
	}

	// Resolve absolute root so the checkpoint is comparable across
	// relative invocations.
	absRoot, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: abs root: %w", err)
	}

	// Discover threads.
	threads, err := Discover(absRoot)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: discover: %w", err)
	}

	if len(threads) == 0 {
		return nil, fmt.Errorf("fbmessenger: no Messenger threads found in %s; pass the export root, the folder that contains your_facebook_activity, your_activity_across_facebook, or messages", absRoot)
	}

	matchesFormat := func(td ThreadDir) bool {
		return (format != formatJSON || td.Format != "html") && (format != "html" || td.Format != formatJSON)
	}
	if !slices.ContainsFunc(threads, matchesFormat) {
		return nil, fmt.Errorf("fbmessenger: no Messenger threads in %s match format %q", absRoot, format)
	}

	// Create source and start sync run.
	source, err := st.GetOrCreateSource("facebook_messenger", opts.Me)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: source: %w", err)
	}

	// Resume only a checkpoint whose worker has stopped. StartSync rejects a
	// running sync, so a live worker cannot be replaced by this import.
	var (
		startThreadIdx int
		cp             store.Checkpoint
	)
	if !opts.NoResume {
		prev, err := st.GetLatestCheckpointedSync(source.ID)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return nil, fmt.Errorf("fbmessenger: check checkpointed sync: %w", err)
		}
		if prev != nil && prev.CursorBefore.Valid && prev.CursorBefore.String != "" {
			var prior fbmessengerCheckpoint
			if err := json.Unmarshal([]byte(prev.CursorBefore.String), &prior); err == nil {
				if prior.RootDir != "" && prior.RootDir != absRoot {
					return nil, fmt.Errorf(
						"fbmessenger: checkpointed import is for a different root (%q), not %q; rerun with --no-resume to start fresh",
						prior.RootDir, absRoot,
					)
				}
				// Treat any well-formed checkpoint as resumable. A
				// checkpoint saved mid-way through the first thread
				// has ThreadIndex == 0; the outer loop still starts
				// at threadIdx=0 either way, but resuming lets us
				// carry cumulative counters forward and emit the
				// "resuming" log so a user-visible interrupt during
				// thread 0 is reflected in the summary.
				startThreadIdx = prior.ThreadIndex
				summary.WasResumed = true
				summary.UnreadDates = prior.UnreadDates
				summary.UnreadDateExample = prior.UnreadDateExample
				cp.MessagesProcessed = prev.MessagesProcessed
				cp.MessagesAdded = prev.MessagesAdded
				cp.MessagesUpdated = prev.MessagesUpdated
				cp.ErrorsCount = prev.ErrorsCount
				summary.MessagesProcessed = prev.MessagesProcessed
				summary.MessagesAdded = prev.MessagesAdded
				logger.Info("fbmessenger: resuming import",
					"root", absRoot,
					"thread_index", startThreadIdx,
					"processed", cp.MessagesProcessed,
				)
			}
		}
	}

	syncID, err := st.StartSync(source.ID, "import-messenger")
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: start sync: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)
	var syncErr error
	defer func() {
		if syncErr != nil {
			_ = st.FailSync(syncID, syncErr.Error())
		} else {
			_ = st.CompleteSync(syncID, "")
		}
	}()

	// Pre-create label taxonomy.
	labelIDs := make(map[string]int64)
	parentLabelID, err := st.EnsureLabel(ctx, source.ID, "messenger", "Messenger", "folder")
	if err != nil {
		syncErr = err
		return nil, fmt.Errorf("fbmessenger: ensure parent label: %w", err)
	}
	labelIDs["Messenger"] = parentLabelID
	for _, pair := range sectionLabelNames() {
		lid, err := st.EnsureLabel(ctx, source.ID, pair.id, pair.name, "folder")
		if err != nil {
			syncErr = err
			return nil, fmt.Errorf("fbmessenger: ensure label %s: %w", pair.name, err)
		}
		labelIDs[pair.name] = lid
	}

	// Seed the self participant.
	meAddr := mime.Address{Name: "", Email: opts.Me, Domain: Domain}
	if _, err := st.EnsureParticipantsBatch(ctx, []mime.Address{meAddr}); err != nil {
		syncErr = err
		return nil, fmt.Errorf("fbmessenger: seed self participant: %w", err)
	}
	meLocal := StripDomain(opts.Me)

	// Guard against a checkpoint that points past the current list
	// (e.g. export shrunk); fall through to a full scan in that
	// case since the source_message_id upsert will dedupe.
	if startThreadIdx > len(threads) {
		logger.Warn("fbmessenger: checkpoint thread_index out of range; restarting full scan",
			"checkpoint", startThreadIdx, "threads", len(threads))
		startThreadIdx = 0
		summary.WasResumed = false
		summary.UnreadDates = 0
		summary.UnreadDateExample = ""
	}

	// Threads written before a failure or cancel stay committed, so refresh
	// their conversation statistics on every return from here, even when the
	// import is stopping. This runs before the sync run is finalized.
	defer func() {
		if err := st.RecomputeConversationStatsContext(context.WithoutCancel(ctx), source.ID); err != nil {
			logger.Warn("fbmessenger: recompute stats", "err", err)
		}
	}()

	ids, err := st.ListSourceConversationIDsContext(ctx, source.ID)
	if err != nil {
		syncErr = err
		return nil, err
	}
	stored := make(map[string]bool, len(ids))
	for _, id := range ids {
		stored[id] = true
	}
	folders := countThreadNames(threads)

	for threadIdx, td := range threads {
		if threadIdx < startThreadIdx {
			continue
		}
		if ctx.Err() != nil {
			syncErr = ctx.Err()
			return summary, ctx.Err()
		}
		if opts.Limit > 0 && summary.MessagesAdded >= int64(opts.Limit) {
			break
		}
		if !matchesFormat(td) {
			continue
		}
		effective := td.Format
		if effective == "both" && format != "both" {
			effective = formatJSON
			if format == "html" {
				effective = "html"
			}
		}

		summary.ThreadsProcessed++
		threadKey, err := resolveThreadKey(ctx, st, source.ID, td, folders, stored)
		if err != nil {
			syncErr = err
			return nil, err
		}
		err = importThread(ctx, st, source.ID, td, threadKey, effective, format, opts, labelIDs, meLocal, logger, summary, syncID, absRoot, threadIdx, &cp)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				syncErr = err
				return summary, err
			}
			if errors.Is(err, errLimitReached) {
				// Limit tripped mid-thread: do not advance the
				// checkpoint past this thread, so a subsequent
				// non-limited run re-scans it and picks up the
				// remaining messages via source_message_id dedup.
				break
			}
			summary.Errors++
			summary.HardErrors = true
			logger.Warn("fbmessenger: thread failed", "thread", td.Name, "err", err)
			// Don't advance the checkpoint on a hard thread error.
			// source_message_id dedup makes retry safe on the next
			// run, so a transient failure (DB lock, I/O blip) self-
			// heals. If the error is persistent the user will see
			// HardErrors=true and can rerun with --no-resume.
			continue
		}
		// Persist per-thread checkpoint so resume can skip fully
		// committed threads. Advance ThreadIndex to threadIdx+1
		// because this thread is now fully processed.
		if !opts.NoResume {
			_ = saveFbmessengerCheckpoint(st, syncID, absRoot, threadIdx+1, 0, &cp, summary)
		}
	}

	summary.Duration = time.Since(start)
	return summary, nil
}

func resolveThreadKey(ctx context.Context, st *store.Store, sourceID int64, td ThreadDir, folders map[string]int, stored map[string]bool) (string, error) {
	current := td.Section + "/" + td.Name
	if td.FilePath == "" {
		if folders[td.Name] == 1 && !stored[current] {
			return storedFolderKey(ctx, st, sourceID, td.Name, current, stored)
		}
		return current, nil
	}
	// A moved chat still owns its original cutover key.
	if stored[current] {
		folder, err := st.ConversationHasRawFormatContext(ctx, sourceID, current, "fbmessenger_json", "fbmessenger_html")
		if err != nil {
			return "", err
		}
		if folder {
			return "e2ee_flat/" + td.Name, nil
		}
	}
	return current, nil
}

// storedFolderKey returns the key of the only stored chat folder called name, so
// a moved folder keeps its conversation. With none or several, it returns current.
func storedFolderKey(ctx context.Context, st *store.Store, sourceID int64, name, current string, stored map[string]bool) (string, error) {
	var matches []string
	for _, section := range knownSections {
		key := section + "/" + name
		if !stored[key] {
			continue
		}
		// Flat encrypted files share this section with ordinary folders.
		if section == "e2ee_cutover" {
			folder, err := st.ConversationHasRawFormatContext(ctx, sourceID, key, "fbmessenger_json", "fbmessenger_html")
			if err != nil {
				return "", err
			}
			if !folder {
				continue
			}
		}
		matches = append(matches, key)
	}
	if len(matches) != 1 {
		return current, nil
	}
	return matches[0], nil
}

// countThreadNames counts only chat folders by name.
func countThreadNames(threads []ThreadDir) map[string]int {
	counts := make(map[string]int)
	for _, td := range threads {
		if td.FilePath == "" {
			counts[td.Name]++
		}
	}
	return counts
}

// sectionLabelNames returns the section label name mapping.
type sectionLabel struct {
	section, id, name string
}

func sectionLabelNames() []sectionLabel {
	return []sectionLabel{
		{"inbox", "messenger:inbox", "Messenger / Inbox"},
		{"archived_threads", "messenger:archived", "Messenger / Archived"},
		{"filtered_threads", "messenger:filtered", "Messenger / Filtered"},
		{"message_requests", "messenger:requests", "Messenger / Requests"},
		{"e2ee_cutover", "messenger:e2ee", "Messenger / E2EE"},
	}
}

func sectionLabelName(section string) string {
	for _, p := range sectionLabelNames() {
		if p.section == section {
			return p.name
		}
	}
	return "Messenger / Other"
}

// importThread imports one ThreadDir per effective format.
func importThread(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	td ThreadDir,
	threadKey, effective, requested string,
	opts ImportOptions,
	labelIDs map[string]int64,
	meLocal string,
	logger *slog.Logger,
	summary *ImportSummary,
	syncID int64,
	absRoot string,
	threadIdx int,
	cp *store.Checkpoint,
) error {
	// Decide which parsers to run.
	type parsedPair struct {
		thread *Thread
		prefix string // "" for json, "html_" for html under "both"
	}
	var toImport []parsedPair

	runJSON := func(prefix string) error {
		th, err := ParseJSONThread(opts.RootDir, td.Path)
		if err != nil {
			if errors.Is(err, ErrCorruptJSON) {
				summary.ThreadsSkipped++
				logger.Warn("fbmessenger: corrupt json, skipping", "thread", td.Name, "err", err)
				return nil
			}
			return err
		}
		if len(th.BadSiblings) > 0 {
			summary.FilesSkipped += int64(len(th.BadSiblings))
			logger.Warn("fbmessenger: skipping unrecognized sibling files",
				"thread", td.Name, "files", th.BadSiblings)
		}
		th.Section = td.Section
		toImport = append(toImport, parsedPair{thread: th, prefix: prefix})
		return nil
	}
	runHTML := func(prefix string) error {
		th, err := ParseHTMLThread(opts.RootDir, td.Path)
		if err != nil {
			return err
		}
		th.Section = td.Section
		toImport = append(toImport, parsedPair{thread: th, prefix: prefix})
		return nil
	}

	runE2EE := func() error {
		th, err := ParseE2EEJSONFile(opts.RootDir, td.FilePath)
		if err != nil {
			if errors.Is(err, ErrCorruptJSON) {
				summary.ThreadsSkipped++
				logger.Warn("fbmessenger: corrupt e2ee json, skipping", "thread", td.Name, "err", err)
				return nil
			}
			if errors.Is(err, ErrNotE2EEThread) {
				// Not a thread (e.g. a DYI metadata file Facebook
				// added that isn't in the allowlist). Silently skip.
				return nil
			}
			return err
		}
		th.Section = td.Section
		toImport = append(toImport, parsedPair{thread: th, prefix: ""})
		return nil
	}

	switch {
	case td.Format == "e2ee_json":
		if err := runE2EE(); err != nil {
			return err
		}
	case requested == "both" && td.Format == "both":
		if err := runJSON(""); err != nil {
			return err
		}
		if err := runHTML("html_"); err != nil {
			return err
		}
	case effective == formatJSON:
		if err := runJSON(""); err != nil {
			return err
		}
	case effective == "html":
		if err := runHTML(""); err != nil {
			return err
		}
	}

	for _, pair := range toImport {
		// Mid-thread checkpoints replay this thread, including its unread dates.
		defer func() {
			if summary.UnreadDates == 0 && pair.thread.UnreadDates > 0 {
				summary.UnreadDateExample = buildSnippet(pair.thread.UnreadDateExample)
			}
			summary.UnreadDates += pair.thread.UnreadDates
		}()
		if err := writeThreadToStore(ctx, st, sourceID, td, threadKey, pair.thread, pair.prefix, opts, labelIDs, meLocal, logger, summary, syncID, absRoot, threadIdx, cp); err != nil {
			return err
		}
	}
	return nil
}

func writeThreadToStore(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	td ThreadDir,
	threadKey string,
	thread *Thread,
	prefix string,
	opts ImportOptions,
	labelIDs map[string]int64,
	meLocal string,
	logger *slog.Logger,
	summary *ImportSummary,
	syncID int64,
	absRoot string,
	threadIdx int,
	cp *store.Checkpoint,
) error {
	convID, err := st.EnsureConversationWithTypeContext(ctx, sourceID, threadKey, thread.ConvType, thread.Title)
	if err != nil {
		return fmt.Errorf("ensure conversation: %w", err)
	}

	// Build participant address map for this thread.
	addrs := make([]mime.Address, 0, len(thread.Participants)+1)
	addrs = append(addrs, mime.Address{Name: "", Email: opts.Me, Domain: Domain})
	for _, p := range thread.Participants {
		addrs = append(addrs, Address(p.Name))
	}
	partIDs, err := st.EnsureParticipantsBatch(ctx, addrs)
	if err != nil {
		return fmt.Errorf("ensure participants: %w", err)
	}
	summary.ParticipantsResolved += len(partIDs)

	// Map display name → participant ID and email for this thread.
	nameToID := make(map[string]int64)
	nameToEmail := make(map[string]string)
	for _, p := range thread.Participants {
		addr := Address(p.Name)
		nameToID[p.Name] = partIDs[addr.Email]
		nameToEmail[p.Name] = addr.Email
	}
	meID := partIDs[opts.Me]
	// Ensure all participants (incl. self) are linked to the conversation.
	_ = st.EnsureConversationParticipantContext(ctx, convID, meID, "member")
	for _, pid := range nameToID {
		_ = st.EnsureConversationParticipantContext(ctx, convID, pid, "member")
	}

	// Keep attachment identities stable across moves. AbsPath still
	// points to the file in the current export.
	if current := td.Section + "/" + td.Name; current != threadKey {
		for _, message := range thread.Messages {
			for i := range message.Attachments {
				att := &message.Attachments[i]
				att.URI = strings.Replace(att.URI, "/"+current+"/", "/"+threadKey+"/", 1)
			}
		}
	}

	// Raw bytes format tag.
	rawFormat := "fbmessenger_" + thread.Format

	keyPrefix := threadKey + "__" + prefix
	assigned, preserve, err := assignMessageKeys(ctx, st, sourceID, convID, keyPrefix, thread.Format, thread.Messages)
	if err != nil {
		return err
	}

	var stopErr error
	for mi, m := range thread.Messages {
		if ctx.Err() != nil {
			break
		}
		if opts.Limit > 0 && summary.MessagesAdded >= int64(opts.Limit) {
			stopErr = errLimitReached
			break
		}
		summary.MessagesProcessed++
		if preserve[mi] {
			continue
		}

		// Resolve sender.
		senderName := m.SenderName
		senderID := sql.NullInt64{}
		isFromMe := false
		if senderName != "" {
			if id, ok := nameToID[senderName]; ok {
				senderID = sql.NullInt64{Int64: id, Valid: true}
			} else {
				// Participant not in the thread's participants list;
				// synthesize.
				addr := Address(senderName)
				m2, err := st.EnsureParticipantsBatch(ctx, []mime.Address{addr})
				if err == nil {
					if id, ok := m2[addr.Email]; ok {
						senderID = sql.NullInt64{Int64: id, Valid: true}
						nameToID[senderName] = id
						nameToEmail[senderName] = addr.Email
						_ = st.EnsureConversationParticipantContext(ctx, convID, id, "member")
					}
				}
			}
		}
		if senderName != "" {
			if Slug(senderName) == meLocal {
				isFromMe = true
				senderID = sql.NullInt64{Int64: meID, Valid: true}
				summary.FromMeCount++
			}
		}

		srcMsgID := assigned[mi]

		// If we couldn't resolve a sender this run but a previous import
		// of the same message already recorded one, preserve it — the
		// UpsertMessage UPDATE path unconditionally overwrites sender_id
		// with the incoming value, which would nullify valid prior data.
		// Also rehydrate the sender's display name and email so
		// downstream writes to message_recipients("from") and FTS don't
		// clobber the prior display-name / from-address with empty
		// strings derived from an unresolved current-run senderName.
		if !senderID.Valid {
			var priorID sql.NullInt64
			var priorName, priorEmail sql.NullString
			var priorIsFromMe bool
			// COALESCE onto message_recipients.display_name because the
			// seeded self (--me) participant is created with an empty
			// display_name; falling back to what we wrote on the prior
			// import preserves the sender label for self-authored rows.
			err := st.DB().QueryRowContext(
				ctx,
				st.Rebind(`SELECT m.sender_id, m.is_from_me,
					COALESCE(NULLIF(p.display_name, ''),
						(SELECT mr.display_name FROM message_recipients mr
						 WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
						 LIMIT 1)),
					p.email_address
				 FROM messages m
				 LEFT JOIN participants p ON p.id = m.sender_id
				 WHERE m.source_id = ? AND m.source_message_id = ?`),
				sourceID, srcMsgID,
			).Scan(&priorID, &priorIsFromMe, &priorName, &priorEmail)
			if err == nil && priorID.Valid {
				senderID = priorID
				isFromMe = priorIsFromMe
				if priorIsFromMe {
					summary.FromMeCount++
				}
				if priorName.Valid && priorName.String != "" {
					senderName = priorName.String
					nameToID[senderName] = priorID.Int64
					if priorEmail.Valid {
						nameToEmail[senderName] = priorEmail.String
					}
				}
				// Re-link the rehydrated participant into the
				// conversation. Older DBs affected by the
				// pre-fix synthesized-sender bug have a valid
				// messages.sender_id but no matching
				// conversation_participants row; this repairs
				// them on re-import.
				_ = st.EnsureConversationParticipantContext(ctx, convID, priorID.Int64, "member")
			}
		}

		snippet := buildSnippet(m.Body)
		msgRow := &store.Message{
			ConversationID:  convID,
			SourceID:        sourceID,
			SourceMessageID: srcMsgID,
			MessageType:     "fbmessenger",
			SentAt:          sql.NullTime{Time: m.SentAt, Valid: !m.SentAt.IsZero()},
			ReceivedAt:      sql.NullTime{Time: m.SentAt, Valid: !m.SentAt.IsZero()},
			SenderID:        senderID,
			IsFromMe:        isFromMe,
			Snippet:         sql.NullString{String: snippet, Valid: snippet != ""},
			SizeEstimate:    int64(len(m.Body)),
			HasAttachments:  len(m.Attachments) > 0,
			AttachmentCount: len(m.Attachments),
		}
		messageID, err := st.UpsertMessageContext(ctx, msgRow)
		if err != nil {
			summary.Errors++
			summary.MessagesSkipped++
			logger.Warn("fbmessenger: upsert message", "err", err)
			continue
		}
		summary.MessagesAdded++

		// Body.
		bodyText := sql.NullString{String: m.Body, Valid: m.Body != ""}
		if err := st.UpsertMessageBodyContext(ctx, messageID, bodyText, sql.NullString{}); err != nil {
			summary.Errors++
			logger.Warn("fbmessenger: upsert body", "err", err)
		}

		// Raw bytes — store once per thread (first message only) to avoid bloat.
		if mi == 0 && len(thread.RawBytes) > 0 {
			if err := st.UpsertMessageRawWithFormatContext(ctx, messageID, thread.RawBytes, rawFormat); err != nil {
				logger.Warn("fbmessenger: upsert raw", "err", err)
			}
		}

		// Recipients: from = sender, to = other participants.
		// Only rewrite "from" when we have a valid sender — otherwise on
		// re-import we would clobber a previously-recorded sender with an
		// empty row.
		if senderID.Valid {
			fromIDs := []int64{senderID.Int64}
			fromNames := []string{senderName}
			if err := st.ReplaceMessageRecipientsContext(ctx, messageID, "from", fromIDs, fromNames); err != nil {
				logger.Warn("fbmessenger: replace from recipients", "err", err)
			}
		}

		var toIDs []int64
		var toNames []string
		seenPID := make(map[int64]bool)
		if senderID.Valid {
			seenPID[senderID.Int64] = true
		}
		sortedNames := make([]string, 0, len(nameToID))
		for name := range nameToID {
			sortedNames = append(sortedNames, name)
		}
		sort.Strings(sortedNames)
		for _, name := range sortedNames {
			pid := nameToID[name]
			if seenPID[pid] {
				continue
			}
			seenPID[pid] = true
			toIDs = append(toIDs, pid)
			toNames = append(toNames, name)
		}
		// If message is from someone else, ensure self is in "to".
		if !isFromMe && !seenPID[meID] {
			toIDs = append(toIDs, meID)
			toNames = append(toNames, "")
			seenPID[meID] = true
		}
		_ = st.ReplaceMessageRecipientsContext(ctx, messageID, "to", toIDs, toNames)

		// Attachments.
		for ai := range m.Attachments {
			att := m.Attachments[ai]
			summary.AttachmentsFound++
			storagePath, contentHash, size := handleAttachment(ctx, att, opts.AttachmentsDir)
			if storagePath != "" {
				summary.AttachmentsStored++
			}
			syntheticHash := fbAttachmentHash(att, ai)
			hash := contentHash
			storedContent := storagePath != "" && contentHash != ""
			existingContentHash := contentHash
			if !storedContent && existingContentHash == "" {
				existingContentHash = hashAttachmentSource(att)
			}
			if !storedContent {
				stored, err := hasStoredAttachment(ctx, st, messageID, existingContentHash, syntheticHash)
				if err != nil {
					logger.Warn("fbmessenger: check stored attachment", "err", err)
				} else if stored {
					if err := deleteLegacyHashlessAttachment(ctx, st, messageID); err != nil {
						logger.Warn("fbmessenger: delete legacy hashless attachment", "err", err)
					}
					if err := deleteSyntheticPlaceholderAttachment(ctx, st, messageID, syntheticHash); err != nil {
						logger.Warn("fbmessenger: delete synthetic attachment placeholder", "err", err)
					}
					continue
				}
			}
			if !storedContent {
				hash = syntheticHash
			} else if err := deleteFailedStoredAttachment(ctx, st, messageID, contentHash); err != nil {
				logger.Warn("fbmessenger: delete failed stored attachment", "err", err)
			}
			role := store.AttachmentRoleStandalone
			roleSource := store.AttachmentRoleSourceImporterSemantics
			if att.Kind == "sticker" {
				role = store.AttachmentRoleSticker
				roleSource = store.AttachmentRoleSourceProviderExplicit
			}
			if err := st.UpsertAttachmentRecord(ctx, messageID, store.AttachmentWrite{
				Filename: att.Filename, MIMEType: att.MimeType, StoragePath: storagePath,
				ContentHash: hash, Size: int64(size), SourceAttachmentID: att.URI,
				MediaType: att.Kind, Role: role, RoleSource: roleSource,
				SourcePartKey: syntheticHash,
			}); err != nil {
				logger.Warn("fbmessenger: upsert attachment", "err", err)
				continue
			}
			if err := deleteLegacyHashlessAttachment(ctx, st, messageID); err != nil {
				logger.Warn("fbmessenger: delete legacy hashless attachment", "err", err)
			}
			if storedContent {
				if err := deleteSyntheticPlaceholderAttachment(ctx, st, messageID, syntheticHash); err != nil {
					logger.Warn("fbmessenger: delete synthetic attachment placeholder", "err", err)
				}
			} else if contentHash != "" {
				if err := deleteFailedStoredAttachment(ctx, st, messageID, contentHash); err != nil {
					logger.Warn("fbmessenger: delete failed stored attachment", "err", err)
				}
			} else if err := deleteFailedStoredAttachmentByMetadata(ctx, st, messageID, att.Filename, att.MimeType); err != nil {
				logger.Warn("fbmessenger: delete failed stored attachment", "err", err)
			}
		}

		// Reactions: first-class rows and body-append already done.
		for _, r := range m.Reactions {
			actorAddr := Address(r.Actor)
			m2, err := st.EnsureParticipantsBatch(ctx, []mime.Address{actorAddr})
			if err != nil {
				continue
			}
			pid := m2[actorAddr.Email]
			if pid == 0 {
				continue
			}
			if err := st.UpsertReaction(ctx, messageID, pid, "emoji", r.Reaction, m.SentAt); err == nil {
				summary.ReactionsAdded++
			}
		}

		// FTS indexing.
		fromAddr := ""
		if senderID.Valid {
			fromAddr = nameToEmail[senderName]
			if isFromMe {
				fromAddr = opts.Me
			}
		}
		toAddr := strings.Join(nameToEmailsList(nameToEmail, opts.Me, senderName), " ")
		if err := st.UpsertFTSContext(ctx, messageID, thread.Title, m.Body, fromAddr, toAddr, ""); err != nil {
			logger.Warn("fbmessenger: upsert fts", "err", err)
		}

		// Checkpoint every N messages within a long thread. We save
		// the current thread index (not threadIdx+1) because this
		// thread is still in progress; we also record the last
		// message index so an observer can see progress, though
		// resume skips at thread granularity only.
		if !opts.NoResume && summary.MessagesAdded > 0 && summary.MessagesAdded%int64(opts.CheckpointEvery) == 0 {
			_ = saveFbmessengerCheckpoint(st, syncID, absRoot, threadIdx, m.Index, cp, summary)
		}
	}
	// Finish labeling stored messages even if the import stopped mid-thread.
	if err := setThreadLabels(context.WithoutCancel(ctx), st, sourceID, convID, td.Section, labelIDs); err != nil {
		return err
	}
	return errors.Join(ctx.Err(), stopErr)
}

// A newer export can omit older messages or leave their contents unchanged.
// Apply the folder to the whole conversation, including those messages.
func setThreadLabels(ctx context.Context, st *store.Store, sourceID, convID int64, section string, labelIDs map[string]int64) error {
	current := labelIDs[sectionLabelName(section)]
	var add, remove []int64
	for _, id := range []int64{labelIDs["Messenger"], current} {
		if id != 0 {
			add = append(add, id)
		}
	}
	for _, folder := range sectionLabelNames() {
		if current != 0 && folder.section != section && labelIDs[folder.name] != 0 {
			remove = append(remove, labelIDs[folder.name])
		}
	}
	return st.SetConversationLabels(ctx, sourceID, convID, add, remove)
}

// saveFbmessengerCheckpoint marshals a fbmessengerCheckpoint JSON blob
// into sync_runs.cursor_before along with the counter fields. Errors
// are returned to the caller but ImportDYI logs rather than aborts.
func saveFbmessengerCheckpoint(
	st *store.Store, syncID int64,
	absRoot string, threadIdx int, lastMsgIdx int,
	cp *store.Checkpoint, summary *ImportSummary,
) error {
	b, err := json.Marshal(fbmessengerCheckpoint{
		RootDir:           absRoot,
		ThreadIndex:       threadIdx,
		LastMessageIndex:  lastMsgIdx,
		UnreadDates:       summary.UnreadDates,
		UnreadDateExample: summary.UnreadDateExample,
	}, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal fbmessenger checkpoint: %w", err)
	}
	cp.PageToken = string(b)
	cp.MessagesProcessed = summary.MessagesProcessed
	cp.MessagesAdded = summary.MessagesAdded
	cp.ErrorsCount = int64(summary.Errors)
	return st.UpdateSyncCheckpoint(syncID, cp)
}

func nameToEmailsList(m map[string]string, me, skipName string) []string {
	out := make([]string, 0, len(m)+1)
	for name, email := range m {
		if name == skipName {
			continue
		}
		out = append(out, email)
	}
	out = append(out, me)
	return out
}

func buildSnippet(body string) string {
	s := strings.TrimSpace(body)
	if utf8.RuneCountInString(s) > 200 {
		s = string([]rune(s)[:200])
	}
	return s
}

// handleAttachment copies an attachment file into content-addressed
// storage and returns (storagePath, contentHash, size). All zero values
// when the file is missing, unreadable, or no AttachmentsDir is configured.
// Symlinks and non-regular files (devices, sockets, named pipes) are
// rejected: a malicious DYI export could plant a symlink pointing at a
// sensitive local file (e.g. ~/.ssh/id_rsa) and we would otherwise copy
// the target into the attachment store.
func handleAttachment(ctx context.Context, att Attachment, attachmentsDir string) (string, string, int) {
	if attachmentsDir == "" || att.AbsPath == "" {
		return "", "", 0
	}
	rel, contentHash, size, err := export.StoreAttachmentFromPath(ctx, attachmentsDir, att.AbsPath, 0)
	if err != nil {
		// contentHash is set when hashing succeeded but storage failed —
		// preserved so the caller's failed-store bookkeeping still works.
		return "", contentHash, 0
	}
	return rel, contentHash, int(size)
}

func hashAttachmentSource(att Attachment) string {
	if att.AbsPath == "" {
		return ""
	}
	linfo, err := os.Lstat(att.AbsPath)
	if err != nil || !linfo.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(att.AbsPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

const fbSyntheticAttachmentKeyPrefix = "fbmessenger:attachment:"

func deleteLegacyHashlessAttachment(ctx context.Context, st *store.Store, messageID int64) error {
	return st.DeleteLegacyHashlessAttachmentsContext(ctx, messageID)
}

func deleteSyntheticPlaceholderAttachment(
	ctx context.Context, st *store.Store, messageID int64, contentHash string,
) error {
	return st.DeleteUnstoredAttachmentByHashContext(ctx, messageID, contentHash)
}

func deleteFailedStoredAttachment(
	ctx context.Context, st *store.Store, messageID int64, contentHash string,
) error {
	return st.DeleteUnstoredAttachmentByHashContext(ctx, messageID, contentHash)
}

func deleteFailedStoredAttachmentByMetadata(
	ctx context.Context, st *store.Store, messageID int64, filename, mimeType string,
) error {
	return st.DeleteUnstoredAttachmentByMetadataContext(ctx, messageID, filename, mimeType)
}

func hasStoredAttachment(ctx context.Context, st *store.Store, messageID int64, contentHash, sourcePartKey string) (bool, error) {
	var stored bool
	err := st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT EXISTS (
			SELECT 1
			FROM attachments
			WHERE message_id = ?
			  AND ((? <> '' AND content_hash = ?) OR (? = '' AND source_part_key = ? AND content_hash <> ''))
			  AND storage_path <> ''
		)
	`), messageID, contentHash, contentHash, contentHash, sourcePartKey).Scan(&stored)
	return stored, err
}

// fbAttachmentHash derives a stable synthetic attachment key for an attachment
// that has no real (content-derived) hash — e.g. the file is missing or no
// attachments dir was configured. Without it, UpsertAttachment collapses every
// hashless attachment on a message to a single row. Keyed on the export-relative
// URI (present even when the file is missing), then AbsPath/Filename, with the
// loop index as a last-resort tiebreaker, so re-importing the same export is
// idempotent. The prefix prevents downstream export paths from mistaking it for
// a SHA-256 hash of stored bytes, so storage_path stays empty.
func fbAttachmentHash(att Attachment, idx int) string {
	key := att.URI
	if key == "" {
		key = att.AbsPath
	}
	if key == "" {
		key = att.Filename
	}
	if key == "" {
		key = fmt.Sprintf("idx-%d", idx)
	}
	sum := sha256.Sum256([]byte("fbmessenger\x00" + key))
	return fbSyntheticAttachmentKeyPrefix + hex.EncodeToString(sum[:])
}
