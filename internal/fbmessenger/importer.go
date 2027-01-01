package fbmessenger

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
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/identityops"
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
// directory. A resumed import reads ThreadIndex again from its first message,
// so the counts cover only the threads before it. ThreadPrefix identifies those
// threads: when the export no longer starts with them, ThreadIndex points at a
// different thread and the import starts over.
type fbmessengerCheckpoint struct {
	MessagesProcessed int64  `json:"messages_processed"`
	MessagesAdded     int64  `json:"messages_added"`
	FromMeCount       int64  `json:"from_me_count"`
	UnreadDates       int    `json:"unread_dates,omitempty"`
	UnreadDateExample string `json:"unread_date_example,omitempty"`
	RootDir           string `json:"root_dir"`
	ThreadIndex       int    `json:"thread_index"`
	ThreadPrefix      string `json:"thread_prefix"`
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
	// NoDefaultIdentity skips recording Me as this source's own identity.
	NoDefaultIdentity bool

	// batchSize is the most messages written in one transaction; zero means
	// defaultBatchSize.
	batchSize int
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

	// resumeFrom is where a resumed import starts: the thread being imported,
	// or the first one that failed or skipped a message.
	resumeFrom fbmessengerCheckpoint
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
	if opts.batchSize <= 0 {
		opts.batchSize = defaultBatchSize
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

	// Validate --me. Preserve the caller's exact casing as the source
	// identifier so replaying an unchanged uppercase --me reuses the existing
	// source instead of creating a duplicate, while normalizing to lowercase
	// for participant and slug matching.
	if opts.Me == "" {
		return nil, errors.New("fbmessenger: --me is required")
	}
	sourceIdentifier := opts.Me
	meLower := strings.ToLower(opts.Me)
	if slug, ok := strings.CutSuffix(meLower, "@"+Domain); !ok || strings.TrimSpace(slug) == "" {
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

	prefixes := threadPrefixes(threads)

	// Check whether a hashed mixed-script --me corresponds unambiguously to an
	// existing pre-hash facebook_messenger source before creating a new one,
	// without mutating the store until checkpoint validation and sync ownership
	// have both succeeded.
	legacySrc, legacyEmail, legacyOwnerName, err := findLegacyMessengerSource(ctx, st, sourceIdentifier, meLower)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: check legacy source: %w", err)
	}

	var source *store.Source
	if legacySrc != nil {
		source = legacySrc
	} else {
		source, err = st.GetOrCreateSourceContext(ctx, "facebook_messenger", sourceIdentifier)
		if err != nil {
			return nil, fmt.Errorf("fbmessenger: source: %w", err)
		}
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
				if prior.ThreadIndex >= len(prefixes) || prefixes[prior.ThreadIndex] != prior.ThreadPrefix {
					// Reading a stored message again does not duplicate it.
					logger.Warn("fbmessenger: saved position does not match the export's threads; reading every thread again",
						"thread_index", prior.ThreadIndex, "threads", len(threads))
				} else {
					// A checkpoint saved during the first thread has
					// ThreadIndex == 0. Resuming it skips nothing but keeps
					// WasResumed accurate.
					startThreadIdx = prior.ThreadIndex
					summary.WasResumed = true
					summary.UnreadDates = prior.UnreadDates
					summary.UnreadDateExample = prior.UnreadDateExample
					cp.MessagesUpdated = prev.MessagesUpdated
					summary.MessagesProcessed = prior.MessagesProcessed
					summary.MessagesAdded = prior.MessagesAdded
					summary.FromMeCount = prior.FromMeCount
					logger.Info("fbmessenger: resuming import",
						"root", absRoot,
						"thread_index", startThreadIdx,
						"processed", summary.MessagesProcessed,
					)
				}
			}
		}
	}

	syncID, err := st.StartSyncContext(ctx, source.ID, "import-messenger")
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: start sync: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)
	var syncErr error
	// The run record stays complete after cancellation.
	recordCtx := context.WithoutCancel(ctx)
	defer func() {
		if syncErr != nil {
			_ = st.FailSyncContext(recordCtx, syncID, syncErr.Error())
		} else {
			_ = st.CompleteSyncContext(recordCtx, syncID, "")
		}
	}()

	if legacySrc != nil {
		if err := st.MigrateSourceOwnerAddressContext(
			ctx,
			source.ID,
			sourceIdentifier,
			legacyEmail,
			mime.Address{Name: legacyOwnerName, Email: meLower, Domain: Domain},
			"account-identifier",
		); err != nil {
			syncErr = err
			return nil, fmt.Errorf("fbmessenger: migrate legacy source: %w", err)
		}
	}

	if !opts.NoDefaultIdentity {
		identityops.ConfirmDefaultIdentity(ctx, io.Discard, st, source.ID, sourceIdentifier, meLower, "account-identifier", logger)
	}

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

	opts.Me = meLower
	meAddr := mime.Address{Name: "", Email: opts.Me, Domain: Domain}
	if _, err := st.EnsureParticipantsBatch(ctx, []mime.Address{meAddr}); err != nil {
		syncErr = err
		return nil, fmt.Errorf("fbmessenger: seed self participant: %w", err)
	}
	meLocal := StripDomain(opts.Me)
	archivedOwnerNames, err := loadArchivedOwnerDisplayNames(ctx, st, source.ID)
	if err != nil {
		syncErr = err
		return nil, fmt.Errorf("fbmessenger: load archived owner names: %w", err)
	}

	// Threads written before a failure or cancel stay committed, so refresh
	// their conversation statistics on every return from here, even when the
	// import is stopping. This runs before the sync run is finalized.
	defer func() {
		if err := st.RecomputeConversationStatsContext(context.WithoutCancel(ctx), source.ID); err != nil {
			logger.Warn("fbmessenger: recompute stats", "err", err)
		}
	}()

	// retry reports whether an earlier thread needs another try, which keeps
	// the resume position from advancing.
	retry := false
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
		skippedBefore := summary.MessagesSkipped
		if !retry {
			summary.resumeFrom = checkpointAt(threadIdx, prefixes, summary)
		}
		err := importThread(ctx, st, source.ID, td, effective, format, opts, labelIDs, meLocal, archivedOwnerNames, logger, summary, syncID, absRoot, &cp)
		retry = retry || err != nil || summary.MessagesSkipped > skippedBefore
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
		// committed threads. Advance to threadIdx+1 because this thread
		// is now fully processed.
		if !retry {
			summary.resumeFrom = checkpointAt(threadIdx+1, prefixes, summary)
		}
		if !opts.NoResume {
			_ = saveFbmessengerCheckpoint(context.WithoutCancel(ctx), st, syncID, absRoot, &cp, summary)
		}
	}

	summary.Duration = time.Since(start)
	return summary, nil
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
	effective, requested string,
	opts ImportOptions,
	labelIDs map[string]int64,
	meLocal string,
	archivedOwnerNames map[string]bool,
	logger *slog.Logger,
	summary *ImportSummary,
	syncID int64,
	absRoot string,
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
				summary.UnreadDateExample = pair.thread.UnreadDateExample
			}
			summary.UnreadDates += pair.thread.UnreadDates
		}()
		if err := writeThreadToStore(ctx, st, sourceID, td, pair.thread, pair.prefix, opts, labelIDs, meLocal, archivedOwnerNames, logger, summary, syncID, absRoot, cp); err != nil {
			return err
		}
	}
	return nil
}

// findLegacyMessengerSource checks whether a hashed mixed-script --me address
// (such as alex.<8hex>@facebook.messenger) corresponds unambiguously to an
// existing pre-hash facebook_messenger source (matching legacyEmail
// case-insensitively) whose sent messages all belong to that display name.
// It performs read-only checks only; the caller migrates the source after
// checkpoint validation and sync ownership succeed.
func findLegacyMessengerSource(ctx context.Context, st *store.Store, sourceIdentifier, meEmail string) (*store.Source, string, string, error) {
	legacyEmail, ok := legacyMixedScriptEmail(meEmail)
	if !ok {
		return nil, "", "", nil
	}
	existingNew, err := st.GetSourceByIdentifier(ctx, sourceIdentifier)
	if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
		return nil, "", "", err
	}
	if existingNew != nil {
		return nil, "", "", nil
	}
	srcRows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT id, identifier FROM sources
		WHERE source_type = 'facebook_messenger' AND LOWER(identifier) = ?
	`), legacyEmail)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = srcRows.Close() }()
	var legacyID int64
	var legacyIdent string
	var legacyCount int
	for srcRows.Next() {
		if err := srcRows.Scan(&legacyID, &legacyIdent); err != nil {
			return nil, "", "", err
		}
		legacyCount++
	}
	if err := srcRows.Err(); err != nil {
		return nil, "", "", err
	}
	if err := srcRows.Close(); err != nil {
		return nil, "", "", err
	}
	if legacyCount != 1 {
		return nil, "", "", nil
	}
	existingLegacy, err := st.GetSourceByIDContext(ctx, legacyID)
	if err != nil {
		return nil, "", "", err
	}
	// Drive from messages(source_id) so SQLite uses idx_messages_source_id.
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT mr.display_name
		FROM messages m
		JOIN message_recipients mr ON mr.message_id = m.id
		WHERE m.source_id = ? AND m.is_from_me = TRUE
		  AND mr.recipient_type = 'from' AND mr.display_name <> ''
	`), existingLegacy.ID)
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = rows.Close() }()
	ownerName := ""
	matched := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, "", "", err
		}
		if Address(name).Email != meEmail {
			return nil, "", "", nil
		}
		ownerName = name
		matched = true
	}
	if err := rows.Err(); err != nil {
		return nil, "", "", err
	}
	if !matched {
		return nil, "", "", nil
	}
	return existingLegacy, legacyEmail, ownerName, nil
}

func loadArchivedOwnerDisplayNames(ctx context.Context, st *store.Store, sourceID int64) (map[string]bool, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT mr.display_name
		FROM messages m
		JOIN message_recipients mr ON mr.message_id = m.id
		WHERE m.source_id = ? AND m.is_from_me = TRUE
		  AND mr.recipient_type = 'from' AND mr.display_name <> ''
	`), sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names[name] = true
	}
	return names, rows.Err()
}

// resolveThreadMeNames identifies which display names in thread belong to the
// importing user. Exact Address(name) matches always win; when none exists and
// --me is an unhashed legacy slug (for example alex@facebook.messenger for an
// existing "Alex 王" owner), a single unambiguous mixed-script participant
// matching legacyAddress(name) preserves existing source ownership — except in
// message requests / filtered threads, where legacy fallback requires that
// display name to have already been archived as this source's owner so a
// stranger in a request can never bypass request isolation.
func resolveThreadMeNames(td ThreadDir, thread *Thread, meLocal string, archivedOwnerNames map[string]bool) map[string]bool {
	exact := make(map[string]bool)
	legacyCandidates := make(map[string]bool)
	check := func(name string) {
		if name == "" {
			return
		}
		if StripDomain(Address(name).Email) == meLocal {
			exact[name] = true
			return
		}
		if StripDomain(legacyAddress(name).Email) == meLocal {
			legacyCandidates[name] = true
		}
	}
	for _, p := range thread.Participants {
		check(p.Name)
	}
	for _, m := range thread.Messages {
		check(m.SenderName)
		for _, r := range m.Reactions {
			check(r.Actor)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	if len(legacyCandidates) == 1 {
		for name := range legacyCandidates {
			if isRequestSection(td.Section) && !archivedOwnerNames[name] {
				return nil
			}
			// If this source already has an archived exact-ASCII owner name,
			// do not treat a mixed-script contact as the owner.
			for archived := range archivedOwnerNames {
				if StripDomain(Address(archived).Email) == meLocal && archived != name {
					return nil
				}
			}
		}
		return legacyCandidates
	}
	return nil
}

// migrateLegacyMixedScriptPeople migrates archived pre-hash mixed-script
// participants (such as "Alex 王" stored under alex@facebook.messenger) in this
// conversation to their hashed address only when both the incoming thread and
// archived message evidence in the conversation unambiguously map that legacy
// address to one person.
func migrateLegacyMixedScriptPeople(
	ctx context.Context,
	st *store.Store,
	sourceID, convID int64,
	td ThreadDir,
	thread *Thread,
	meEmail, meLocal string,
	meNames map[string]bool,
) error {
	namesByLegacyEmail := make(map[string][]string)
	seenName := make(map[string]bool)
	add := func(name string) {
		if name == "" || seenName[name] {
			return
		}
		seenName[name] = true
		if meNames[name] {
			namesByLegacyEmail[meEmail] = append(namesByLegacyEmail[meEmail], name)
			return
		}
		oldEmail := legacyThreadAddress(td, name).Email
		namesByLegacyEmail[oldEmail] = append(namesByLegacyEmail[oldEmail], name)
	}
	for _, p := range thread.Participants {
		add(p.Name)
	}
	for _, m := range thread.Messages {
		add(m.SenderName)
		for _, r := range m.Reactions {
			add(r.Actor)
		}
	}
	people, err := st.ConversationPeopleContext(ctx, convID)
	if err != nil {
		return fmt.Errorf("migrate mixed-script participants: %w", err)
	}
	archivedByEmail := make(map[string]string, len(people))
	for _, p := range people {
		archivedByEmail[p.Email] = p.Name
	}
	for oldEmail, names := range namesByLegacyEmail {
		archivedName, exists := archivedByEmail[oldEmail]
		if oldEmail == meEmail || len(names) != 1 || !exists {
			continue
		}
		name := names[0]
		newAddr := threadAddress(td, name, meLocal)
		if newAddr.Email == oldEmail {
			continue
		}
		if archivedName != "" && threadAddress(td, archivedName, meLocal).Email != newAddr.Email {
			continue
		}
		unambiguous, err := archivedConversationEmailMatchesTarget(ctx, st, convID, oldEmail, td, meLocal, newAddr.Email)
		if err != nil {
			return fmt.Errorf("check archived mixed-script participant %q: %w", name, err)
		}
		if !unambiguous {
			continue
		}
		if err := st.SplitConversationParticipantContext(ctx, sourceID, convID, oldEmail, newAddr); err != nil {
			return fmt.Errorf("migrate mixed-script participant %q: %w", name, err)
		}
	}
	return nil
}

func archivedConversationEmailMatchesTarget(
	ctx context.Context,
	st *store.Store,
	convID int64,
	oldEmail string,
	td ThreadDir,
	meLocal, targetEmail string,
) (bool, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT mr.display_name
		FROM messages m
		JOIN message_recipients mr ON mr.message_id = m.id
		JOIN participants p ON p.id = mr.participant_id
		WHERE m.conversation_id = ? AND p.email_address = ? AND mr.display_name <> ''
	`), convID, oldEmail)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if threadAddress(td, name, meLocal).Email != targetEmail {
			return false, nil
		}
	}
	return true, rows.Err()
}

// separateRequestPeople gives the people of an archived request their own
// contacts. Earlier versions matched every thread by name.
func separateRequestPeople(ctx context.Context, st *store.Store, convID int64, td ThreadDir, me string) error {
	if !isRequestSection(td.Section) {
		return nil
	}
	people, err := st.ConversationPeopleContext(ctx, convID)
	if err != nil {
		return fmt.Errorf("separate request senders: %w", err)
	}
	for id, person := range people {
		if person.Email == me || !strings.HasSuffix(person.Email, "@"+Domain) || strings.Contains(person.Email, requestMark) {
			continue
		}
		separate := mime.Address{Name: person.Name, Email: requestEmail(td, person.Email), Domain: Domain}
		ids, err := st.EnsureParticipantsBatch(ctx, []mime.Address{separate})
		if err != nil {
			return fmt.Errorf("separate request senders: %w", err)
		}
		if err := st.MoveConversationParticipantContext(ctx, convID, id, ids[separate.Email]); err != nil {
			return fmt.Errorf("separate request senders: %w", err)
		}
	}
	return nil
}

func writeThreadToStore(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	td ThreadDir,
	thread *Thread,
	prefix string,
	opts ImportOptions,
	labelIDs map[string]int64,
	meLocal string,
	archivedOwnerNames map[string]bool,
	logger *slog.Logger,
	summary *ImportSummary,
	syncID int64,
	absRoot string,
	cp *store.Checkpoint,
) error {
	// Ensure conversation. Use section-qualified name so threads with
	// the same basename in different sections (e.g. inbox vs archived)
	// don't collide.
	threadKey := td.Section + "/" + td.Name
	convID, err := st.EnsureConversationWithTypeContext(ctx, sourceID, threadKey, thread.ConvType, thread.Title)
	if err != nil {
		return fmt.Errorf("ensure conversation: %w", err)
	}

	if err := separateRequestPeople(ctx, st, convID, td, opts.Me); err != nil {
		return err
	}

	meNames := resolveThreadMeNames(td, thread, meLocal, archivedOwnerNames)
	if err := migrateLegacyMixedScriptPeople(ctx, st, sourceID, convID, td, thread, opts.Me, meLocal, meNames); err != nil {
		return err
	}

	effectiveAddr := func(name string) mime.Address {
		if meNames[name] {
			return mime.Address{Name: name, Email: opts.Me, Domain: Domain}
		}
		return threadAddress(td, name, meLocal)
	}

	// Build participant address map for this thread.
	addrs := make([]mime.Address, 0, len(thread.Participants)+1)
	addrs = append(addrs, mime.Address{Name: "", Email: opts.Me, Domain: Domain})
	for _, p := range thread.Participants {
		addrs = append(addrs, effectiveAddr(p.Name))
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
		addr := effectiveAddr(p.Name)
		nameToID[p.Name] = partIDs[addr.Email]
		nameToEmail[p.Name] = addr.Email
	}
	meID := partIDs[opts.Me]
	// Ensure all participants (incl. self) are linked to the conversation.
	_ = st.EnsureConversationParticipantContext(ctx, convID, meID, "member")
	for _, pid := range nameToID {
		_ = st.EnsureConversationParticipantContext(ctx, convID, pid, "member")
	}

	// Determine label IDs for this thread.
	var threadLabelIDs []int64
	for _, name := range []string{"Messenger", sectionLabelName(td.Section)} {
		if id := labelIDs[name]; id != 0 {
			threadLabelIDs = append(threadLabelIDs, id)
		}
	}

	// Raw bytes format tag.
	rawFormat := "fbmessenger_" + thread.Format

	keyPrefix := threadKey + "__" + prefix
	assigned, preserve, err := assignMessageKeys(ctx, st, sourceID, convID, keyPrefix, thread.Format, thread.Messages)
	if err != nil {
		return err
	}

	// participantID resolves a name the thread's participant list may lack.
	participantID := func(name string) (int64, error) {
		addr := effectiveAddr(name)
		if id := partIDs[addr.Email]; id != 0 {
			return id, nil
		}
		ids, err := st.EnsureParticipantsBatch(ctx, []mime.Address{addr})
		if err != nil {
			return 0, fmt.Errorf("ensure participant: %w", err)
		}
		partIDs[addr.Email] = ids[addr.Email]
		return ids[addr.Email], nil
	}

	// prepare resolves everything a message needs before its transaction:
	// creating a participant needs a lock the write transaction cannot take,
	// and storing a file would hold that transaction open.
	prepare := func(mi int) (pendingMessage, error) {
		m := thread.Messages[mi]

		// Resolve sender.
		senderName := m.SenderName
		senderID := sql.NullInt64{}
		isFromMe := false
		if senderName != "" {
			id, ok := nameToID[senderName]
			if !ok {
				// Participant not in the thread's participants list;
				// synthesize.
				var err error
				if id, err = participantID(senderName); err != nil {
					return pendingMessage{}, err
				}
				if err := st.EnsureConversationParticipantContext(ctx, convID, id, "member"); err != nil {
					return pendingMessage{}, fmt.Errorf("ensure conversation participant: %w", err)
				}
				nameToID[senderName] = id
				nameToEmail[senderName] = effectiveAddr(senderName).Email
			}
			senderID = sql.NullInt64{Int64: id, Valid: true}
			if meNames[senderName] || StripDomain(Address(senderName).Email) == meLocal {
				isFromMe = true
				senderID = sql.NullInt64{Int64: meID, Valid: true}
			}
		}

		srcMsgID := assigned[mi]

		// If we couldn't resolve a sender this run but a previous import
		// of the same message already recorded one, preserve it — the
		// message upsert unconditionally overwrites sender_id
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
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return pendingMessage{}, fmt.Errorf("load prior sender: %w", err)
			}
			if priorID.Valid {
				senderID = priorID
				isFromMe = priorIsFromMe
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
				if err := st.EnsureConversationParticipantContext(ctx, convID, priorID.Int64, "member"); err != nil {
					return pendingMessage{}, fmt.Errorf("ensure conversation participant: %w", err)
				}
			}
		}

		// Recipients: from = sender, to = other participants.
		// Only rewrite "from" when we have a valid sender — otherwise on
		// re-import we would clobber a previously-recorded sender with an
		// empty row.
		var recipients []store.RecipientSet
		seenPID := make(map[int64]bool)
		if senderID.Valid {
			seenPID[senderID.Int64] = true
			recipients = append(recipients, store.RecipientSet{
				Type: "from", ParticipantIDs: []int64{senderID.Int64}, DisplayNames: []string{senderName},
			})
		}
		to := store.RecipientSet{Type: "to"}
		for _, name := range slices.Sorted(maps.Keys(nameToID)) {
			pid := nameToID[name]
			if seenPID[pid] {
				continue
			}
			seenPID[pid] = true
			to.ParticipantIDs = append(to.ParticipantIDs, pid)
			to.DisplayNames = append(to.DisplayNames, name)
		}
		// If message is from someone else, ensure self is in "to".
		if !isFromMe && !seenPID[meID] {
			to.ParticipantIDs = append(to.ParticipantIDs, meID)
			to.DisplayNames = append(to.DisplayNames, "")
		}
		recipients = append(recipients, to)

		// Reactions: first-class rows and body-append already done.
		reactions := make([]store.ReactionRef, 0, len(m.Reactions))
		for _, r := range m.Reactions {
			pid, err := participantID(r.Actor)
			if err != nil {
				return pendingMessage{}, err
			}
			reactions = append(reactions, store.ReactionRef{
				ParticipantID: pid, Type: "emoji", Value: r.Reaction, CreatedAt: m.SentAt,
			})
		}

		snippet := buildSnippet(m.Body)
		data := &store.MessagePersistData{
			Message: &store.Message{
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
			},
			BodyText:       sql.NullString{String: m.Body, Valid: m.Body != ""},
			Recipients:     recipients,
			PreserveLabels: true,
			IndexStoredFTS: true,
			// The search index can be rebuilt, so losing one entry does not
			// reject the message.
			OnFTSError: func(ftsErr error) error {
				if ctx.Err() != nil {
					return ftsErr
				}
				logger.Warn("fbmessenger: upsert fts", "err", ftsErr)
				return nil
			},
		}
		// The first message holds the whole thread, so a new reply isn't an edit.
		if mi == 0 && len(thread.RawBytes) > 0 {
			data.RawMIME, data.RawFormat, data.ClearRawHistory = thread.RawBytes, rawFormat, true
		}
		return pendingMessage{
			data: data, reactions: reactions,
			attachments: prepareAttachments(ctx, m.Attachments, opts.AttachmentsDir),
		}, nil
	}

	skip := func(sourceMessageID string, err error) {
		summary.Errors++
		summary.MessagesSkipped++
		logger.Warn("fbmessenger: message failed", "thread", td.Name, "message", sourceMessageID, "err", err)
	}
	count := func(p pendingMessage) {
		summary.MessagesAdded++
		if p.data.Message.IsFromMe {
			summary.FromMeCount++
		}
		summary.AttachmentsFound += len(p.attachments)
		for _, att := range p.attachments {
			if att.stored() {
				summary.AttachmentsStored++
			}
		}
		summary.ReactionsAdded += len(p.reactions)
	}
	pending := make([]pendingMessage, 0, min(opts.batchSize, len(thread.Messages)))
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		before := summary.MessagesAdded
		if err := writeMessages(ctx, st, sourceID, threadLabelIDs, pending); err == nil {
			for _, p := range pending {
				count(p)
			}
		} else {
			// The batch rolled back. Write its messages one at a time so
			// only the ones that fail are skipped.
			for i := range pending {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := writeMessages(ctx, st, sourceID, threadLabelIDs, pending[i:i+1]); err != nil {
					skip(pending[i].data.Message.SourceMessageID, err)
					continue
				}
				count(pending[i])
			}
		}
		pending = pending[:0]

		// Checkpoint every N messages within a long thread so the sync
		// run shows progress. Resume skips whole threads only, so it
		// still starts this thread again.
		every := int64(opts.CheckpointEvery)
		if !opts.NoResume && summary.MessagesAdded/every > before/every {
			_ = saveFbmessengerCheckpoint(context.WithoutCancel(ctx), st, syncID, absRoot, cp, summary)
		}
		return nil
	}

	// Iterate messages.
	for mi := range thread.Messages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if len(pending) >= opts.batchSize ||
			(opts.Limit > 0 && summary.MessagesAdded+int64(len(pending)) >= int64(opts.Limit)) {
			if err := flush(); err != nil {
				return err
			}
		}
		if opts.Limit > 0 && summary.MessagesAdded >= int64(opts.Limit) {
			return errLimitReached
		}
		summary.MessagesProcessed++
		if preserve[mi] {
			continue
		}
		p, err := prepare(mi)
		if err != nil {
			skip(assigned[mi], err)
			continue
		}
		pending = append(pending, p)
	}
	if err := flush(); err != nil {
		return err
	}
	// A cancellation may have failed the last write; report it so ImportDYI
	// does not checkpoint past this thread.
	return ctx.Err()
}

// threadPrefixes returns a digest of the first i threads at each index i, from
// none of them to all of them. It identifies a thread by path because two export
// layouts under one root can hold threads with the same section and name.
func threadPrefixes(threads []ThreadDir) []string {
	h := sha256.New()
	prefixes := make([]string, 0, len(threads)+1)
	prefixes = append(prefixes, hex.EncodeToString(h.Sum(nil)))
	for _, td := range threads {
		h.Write([]byte(cmp.Or(td.FilePath, td.Path) + "\x00"))
		prefixes = append(prefixes, hex.EncodeToString(h.Sum(nil)))
	}
	return prefixes
}

func checkpointAt(threadIdx int, prefixes []string, summary *ImportSummary) fbmessengerCheckpoint {
	return fbmessengerCheckpoint{
		MessagesProcessed: summary.MessagesProcessed,
		MessagesAdded:     summary.MessagesAdded,
		FromMeCount:       summary.FromMeCount,
		ThreadIndex:       threadIdx,
		ThreadPrefix:      prefixes[threadIdx],
		UnreadDates:       summary.UnreadDates,
		UnreadDateExample: summary.UnreadDateExample,
	}
}

// saveFbmessengerCheckpoint marshals a fbmessengerCheckpoint JSON blob
// into sync_runs.cursor_before along with the counter fields. Errors
// are returned to the caller but ImportDYI logs rather than aborts.
func saveFbmessengerCheckpoint(
	ctx context.Context, st *store.Store, syncID int64,
	absRoot string,
	cp *store.Checkpoint, summary *ImportSummary,
) error {
	position := summary.resumeFrom
	position.RootDir = absRoot
	b, err := json.Marshal(position, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal fbmessenger checkpoint: %w", err)
	}
	cp.PageToken = string(b)
	cp.MessagesProcessed = summary.MessagesProcessed
	cp.MessagesAdded = summary.MessagesAdded
	cp.ErrorsCount = int64(summary.Errors)
	return st.UpdateSyncCheckpointContext(ctx, syncID, cp)
}

func buildSnippet(body string) string {
	return textcut.PrefixRunes(strings.TrimSpace(body), 200)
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

func hasStoredAttachment(ctx context.Context, st *store.Store, messageID int64, contentHash, sourcePartKey string) (bool, error) {
	var stored bool
	err := store.ReadDBContext(ctx, st.DB()).QueryRowContext(ctx, st.Rebind(`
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
