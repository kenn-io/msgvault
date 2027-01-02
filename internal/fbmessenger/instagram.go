package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	stdmime "mime"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

const (
	// InstagramSourceType identifies personal Instagram message JSON exports,
	// distinct from live Meta Graph API instagram_messages sources.
	InstagramSourceType  = "instagram_export"
	instagramMessagesRel = "your_instagram_activity/messages"
	maxInstagramJSON     = 64 << 20
	instagramFTSTitleKey = "instagram_fts_title_pending"
)

// instagramBeforeFTSRefreshHook lets tests cancel deterministically between
// conversation title persistence and individual FTS row refreshes.
var instagramBeforeFTSRefreshHook func(msgID int64)

// InstagramImportOptions configures ImportInstagram.
type InstagramImportOptions struct {
	RootDir           string
	Account           string
	SelfName          string
	AttachmentsDir    string
	Limit             int
	Logger            *slog.Logger
	NoDefaultIdentity bool
}

// FailedFile records a numbered message file that could not be read or parsed.
type FailedFile struct {
	Path string
	Err  error
}

// InstagramImportSummary describes the outcome of an Instagram import.
type InstagramImportSummary struct {
	SourceID                                                          int64
	Duration                                                          time.Duration
	ThreadsProcessed, AttachmentsFound, AttachmentsStored             int
	MediaMissing, MediaRejected, ReactionsAdded, Errors               int
	ThreadsSkipped, MessagesProcessed, MessagesAdded, MessagesSkipped int64
	RecordsUnsupported, FromMeCount, FilesSkipped                     int64
	FailedFiles                                                       []FailedFile
	leftOut                                                           []store.ImportError
	LimitReached, Incomplete                                          bool
}

type rawInstagramExport struct {
	Participants []rawJSONParticipant `json:"participants"`
	Messages     []jsontext.Value     `json:"messages"`
	Title        string               `json:"title"`
	ThreadPath   string               `json:"thread_path"`
}

type rawInstagramShare struct {
	Link                 string `json:"link"`
	ShareText            string `json:"share_text"`
	OriginalContentOwner string `json:"original_content_owner"`
}

type rawInstagramMessage struct {
	SenderName   string             `json:"sender_name"`
	Timestamp    *int64             `json:"timestamp_ms"`
	Content      string             `json:"content"`
	Type         string             `json:"type"`
	Photos       []rawJSONPhoto     `json:"photos"`
	Videos       []rawJSONPhoto     `json:"videos"`
	Audio        []rawJSONPhoto     `json:"audio_files"`
	Files        []rawJSONPhoto     `json:"files"`
	Gifs         []rawJSONPhoto     `json:"gifs"`
	Media        []rawJSONPhoto     `json:"media"`
	Sticker      *rawJSONSticker    `json:"sticker"`
	Share        *rawInstagramShare `json:"share"`
	CallDuration *int64             `json:"call_duration"`
	Missed       *bool              `json:"missed"`
	Reactions    []rawJSONReaction  `json:"reactions"`
}

type instagramParsedMessage struct {
	Message

	raw []byte
}

type instagramParsedThread struct {
	key, title, convType string
	isRequestOnly        bool
	headerRead           bool
	participants         []Participant
	messages             []instagramParsedMessage
}

// ImportInstagram imports retained Instagram inbox and message request JSON threads
// and available media from an extracted Meta account download.
func ImportInstagram(ctx context.Context, st *store.Store, opts InstagramImportOptions) (summary *InstagramImportSummary, retErr error) {
	start := time.Now()
	summary = &InstagramImportSummary{}
	defer func() { summary.Duration = time.Since(start) }()
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Limit < 0 {
		return summary, errors.New("instagram: --limit must be non-negative")
	}
	account, err := store.NormalizeServiceValue(&store.CommunicationService{Normalization: store.NormalizationStripAtLower}, store.ContactAddressUsername, opts.Account)
	if err != nil || account == "" || strings.HasPrefix(account, "@") {
		return summary, errors.New("instagram: --account must identify an account")
	}
	if strings.TrimSpace(opts.SelfName) == "" {
		return summary, errors.New("instagram: --self-name must be the exact export display name")
	}
	absRoot, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return summary, fmt.Errorf("instagram: abs root: %w", err)
	}
	if info, err := os.Stat(absRoot); err != nil {
		return summary, fmt.Errorf("instagram: root dir: %w", err)
	} else if !info.IsDir() {
		return summary, fmt.Errorf("instagram: root is not a directory: %s", opts.RootDir)
	}
	root, err := os.OpenRoot(absRoot)
	if err != nil {
		return summary, fmt.Errorf("instagram: open root: %w", err)
	}
	defer func() { _ = root.Close() }()

	var threads []string
	var requestThreads, inboxThreads []string
	// Read both copies of accepted requests, applying inbox metadata last.
	for _, folder := range []string{"message_requests", "inbox"} {
		found, skipped, err := discoverInstagramThreads(root, folder, summary)
		if err != nil {
			return summary, err
		}
		if folder == "message_requests" {
			requestThreads = found
		} else {
			inboxThreads = found
		}
		threads = append(threads, found...)
		summary.FilesSkipped += skipped
	}
	requestDirs := make(map[string]bool, len(requestThreads))
	for _, rel := range requestThreads {
		requestDirs[rel] = true
	}
	inboxKeys, conflictedInboxKeys, err := instagramInboxThreadKeys(ctx, root, inboxThreads)
	if err != nil {
		return summary, err
	}
	summary.Incomplete = summary.FilesSkipped > 0
	if len(threads) == 0 {
		return summary, errors.New("instagram: no supported inbox or message_requests message_<N>.json files; HTML, ZIP and other layouts are unsupported")
	}

	source, err := st.GetOrCreateSourceContext(ctx, InstagramSourceType, account)
	if err != nil {
		return summary, fmt.Errorf("instagram: source: %w", err)
	}
	summary.SourceID = source.ID
	baseStore := st
	defaultIdentitySynced := opts.NoDefaultIdentity
	syncID, err := st.StartSyncContext(ctx, source.ID, "import-instagram")
	if err != nil {
		return summary, fmt.Errorf("instagram: start sync: %w", err)
	}
	st = st.ScopedToSync(source.ID, syncID)
	defer func() {
		cleanup := context.WithoutCancel(ctx) // Finalize stats and run counters after cancellation.
		if err := st.RecomputeConversationStatsContext(cleanup, source.ID); err != nil {
			retErr = errors.Join(retErr, err)
		}
		for _, file := range summary.FailedFiles {
			summary.leftOut = append(summary.leftOut, store.ImportError{Name: file.Path, Err: file.Err})
		}
		retErr = errors.Join(retErr, st.RecordImportFailuresContext(cleanup, syncID, summary.leftOut))
		checkpoint := &store.Checkpoint{
			MessagesProcessed: summary.MessagesProcessed,
			MessagesAdded:     summary.MessagesAdded,
			ErrorsCount:       summary.FilesSkipped + summary.RecordsUnsupported + int64(summary.Errors+summary.MediaRejected),
		}
		retErr = errors.Join(retErr, st.UpdateSyncCheckpointContext(cleanup, syncID, checkpoint))
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncContext(cleanup, syncID, retErr.Error()))
		} else if summary.LimitReached {
			retErr = errors.Join(retErr, st.PauseSyncWithCheckpoint(cleanup, syncID, checkpoint))
		} else {
			retErr = errors.Join(retErr, st.CompleteSyncContext(cleanup, syncID, ""))
		}
	}()

	metadata, err := st.SourceMessageMetadata(ctx, source.ID)
	if err != nil {
		return summary, fmt.Errorf("instagram: load archived messages: %w", err)
	}
	existingIDs := make(map[string]bool, len(metadata))
	for id := range metadata {
		existingIDs[id] = true
	}

	seenKeys := map[string]string{}
	for _, threadName := range threads {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.ThreadsProcessed++
		parsed, err := parseInstagramThread(ctx, root, threadName, summary, seenKeys)
		if err == nil {
			isReq := requestDirs[threadName]
			if !isReq && parsed.headerRead && conflictedInboxKeys[parsed.key] {
				err = errors.New("conflicting thread_path across directories")
			} else {
				if !defaultIdentitySynced && instagramThreadMentionsName(parsed, opts.SelfName) {
					syncInstagramDefaultIdentity(ctx, baseStore, source.ID, account, opts.SelfName, true, opts.Logger)
					defaultIdentitySynced = true
				}
				parsed.isRequestOnly = isReq && !inboxKeys[parsed.key]
				err = writeInstagramThread(ctx, st, root, source.ID, account, parsed, opts, existingIDs, summary)
			}
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return summary, err
			}
			if errors.Is(err, errLimitReached) {
				summary.LimitReached = true
				break
			}
			summary.leftOut = append(summary.leftOut, store.ImportError{Name: threadName, Err: err})
			summary.ThreadsSkipped++
			summary.Errors++
			summary.Incomplete = true
			opts.Logger.Warn("instagram: thread failed", "thread", threadName, "err", err)
		}
	}
	if !defaultIdentitySynced {
		syncInstagramDefaultIdentity(ctx, baseStore, source.ID, account, opts.SelfName, false, opts.Logger)
	}
	return summary, nil
}

func discoverInstagramThreads(root *os.Root, folder string, summary *InstagramImportSummary) ([]string, int64, error) {
	parent := path.Join(instagramMessagesRel, folder)
	dir, err := root.Open(filepath.FromSlash(parent))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("instagram: open %s: %w", folder, err)
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil, 0, fmt.Errorf("instagram: read %s: %w", folder, err)
	}
	var threads []string
	var skipped int64
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		relDir := path.Join(parent, entry.Name())
		sub, err := root.Open(filepath.FromSlash(relDir))
		var files []os.DirEntry
		if err == nil {
			files, err = sub.ReadDir(-1)
			_ = sub.Close()
		}
		if err != nil {
			summary.leftOut = append(summary.leftOut, store.ImportError{Name: relDir, Err: err})
			skipped++
			continue
		}
		hasJSON := false
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			if _, ok := instagramShardNumber(f.Name()); ok {
				hasJSON = true
			} else if strings.HasPrefix(f.Name(), "message_") {
				summary.leftOut = append(summary.leftOut, store.ImportError{Name: path.Join(relDir, f.Name()), Err: errors.New("expected message_<N>.json")})
				skipped++
			}
		}
		if hasJSON {
			threads = append(threads, relDir)
		}
	}
	sort.Strings(threads)
	return threads, skipped, nil
}

func instagramMediaKeyURI(uri string) string {
	if rest, ok := strings.CutPrefix(uri, instagramMessagesRel+"/message_requests/"); ok {
		return instagramMessagesRel + "/inbox/" + rest
	}
	return uri
}

func instagramShardNumber(name string) (int, bool) {
	m := reMessageFile.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

func openInstagramRegularFile(root *os.Root, rel string) (*os.File, error) {
	if rel == "" || strings.ContainsRune(rel, '\\') || path.IsAbs(rel) {
		return nil, fs.ErrInvalid
	}
	osRel := filepath.FromSlash(path.Clean(rel))
	if !filepath.IsLocal(osRel) {
		return nil, fs.ErrInvalid
	}
	info, err := root.Lstat(osRel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fileutil.ErrNotRegularFile
	}
	return root.Open(osRel)
}

func normalizeInstagramThreadKey(threadPath, relDir string) string {
	key := DecodeMojibake(threadPath)
	if key == "" {
		return "inbox/" + path.Base(relDir)
	}
	if name, ok := strings.CutPrefix(key, "message_requests/"); ok && name == path.Base(relDir) {
		// Accepted requests move to inbox. Keep the existing inbox IDs for both exports.
		return "inbox/" + name
	}
	return key
}

// instagramInboxThreadKeys collects the normalized conversation keys present in
// inbox so message_requests threads are marked accepted only when an inbox
// thread has at least one valid JSON shard and all valid shards agree on the
// same conversation key without conflicting across directories. It also returns
// the set of keys claimed by multiple distinct inbox directories so neither
// conflicting directory is written or allowed to promote a request.
func instagramInboxThreadKeys(ctx context.Context, root *os.Root, inboxThreads []string) (map[string]bool, map[string]bool, error) {
	keys := make(map[string]bool, len(inboxThreads))
	conflicted := make(map[string]bool)
	seenByKey := make(map[string]string, len(inboxThreads))
	for _, relDir := range inboxThreads {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		dir, err := root.Open(filepath.FromSlash(relDir))
		if err != nil {
			continue
		}
		entries, err := dir.ReadDir(-1)
		_ = dir.Close()
		if err != nil {
			continue
		}
		type numbered struct {
			name string
			num  int
		}
		var files []numbered
		for _, e := range entries {
			if !e.IsDir() {
				if n, ok := instagramShardNumber(e.Name()); ok {
					files = append(files, numbered{name: e.Name(), num: n})
				}
			}
		}
		sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })
		threadKey := ""
		conflict := false
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			file, err := openInstagramRegularFile(root, path.Join(relDir, f.name))
			if err != nil {
				continue
			}
			data, readErr := io.ReadAll(io.LimitReader(file, maxInstagramJSON+1))
			_ = file.Close()
			if readErr != nil || len(data) > maxInstagramJSON {
				continue
			}
			var decoded rawInstagramExport
			if json.Unmarshal(data, &decoded) != nil || decoded.Messages == nil {
				continue
			}
			key := normalizeInstagramThreadKey(decoded.ThreadPath, relDir)
			if threadKey != "" && threadKey != key {
				conflict = true
				break
			}
			threadKey = key
		}
		if conflict || threadKey == "" {
			continue
		}
		if prev, ok := seenByKey[threadKey]; ok && prev != path.Base(relDir) {
			delete(keys, threadKey)
			conflicted[threadKey] = true
			continue
		}
		if conflicted[threadKey] {
			continue
		}
		seenByKey[threadKey] = path.Base(relDir)
		keys[threadKey] = true
	}
	return keys, conflicted, nil
}

func parseInstagramThread(ctx context.Context, root *os.Root, relDir string, summary *InstagramImportSummary, seenKeys map[string]string) (*instagramParsedThread, error) {
	dir, err := root.Open(filepath.FromSlash(relDir))
	if err != nil {
		return nil, fmt.Errorf("open thread dir: %w", err)
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil, fmt.Errorf("read thread dir: %w", err)
	}
	type numbered struct {
		name string
		num  int
	}
	var files []numbered
	for _, e := range entries {
		if !e.IsDir() {
			if n, ok := instagramShardNumber(e.Name()); ok {
				files = append(files, numbered{name: e.Name(), num: n})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].num < files[j].num })

	parsed := &instagramParsedThread{}
	var headerRead bool
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		relPath := path.Join(relDir, f.name)
		var decoded rawInstagramExport
		var failErr error
		if file, err := openInstagramRegularFile(root, relPath); err != nil {
			failErr = err
		} else {
			data, readErr := io.ReadAll(io.LimitReader(file, maxInstagramJSON+1))
			_ = file.Close()
			switch {
			case readErr != nil:
				failErr = readErr
			case len(data) > maxInstagramJSON:
				failErr = fmt.Errorf("JSON file exceeds %d bytes", maxInstagramJSON)
			case func() bool { failErr = json.Unmarshal(data, &decoded); return failErr != nil }():
				failErr = fmt.Errorf("%w: %w", ErrCorruptJSON, failErr)
			case decoded.Messages == nil:
				failErr = errors.New("missing messages array")
			}
		}
		if failErr != nil {
			summary.FilesSkipped++
			summary.FailedFiles = append(summary.FailedFiles, FailedFile{Path: relPath, Err: failErr})
			summary.Incomplete = true
			continue
		}
		if !headerRead {
			headerRead = true
			parsed.title = DecodeMojibake(decoded.Title)
			seen := map[string]bool{"": true}
			for _, p := range decoded.Participants {
				if name := DecodeMojibake(p.Name); !seen[name] {
					seen[name] = true
					parsed.participants = append(parsed.participants, Participant{Name: name})
				}
			}
		}
		key := normalizeInstagramThreadKey(decoded.ThreadPath, relDir)
		if parsed.key != "" && parsed.key != key {
			return nil, errors.New("conversation paths conflict between message files")
		}
		if prev, ok := seenKeys[key]; ok && prev != path.Base(relDir) {
			return nil, errors.New("conflicting thread_path across directories")
		}
		parsed.key = key

		for _, raw := range decoded.Messages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			summary.MessagesProcessed++
			var item rawInstagramMessage
			if json.Unmarshal(raw, &item) != nil || item.Timestamp == nil {
				summary.MessagesSkipped++
				summary.RecordsUnsupported++
				summary.Incomplete = true
				continue
			}
			msg, rejected := buildInstagramMessage(item)
			if rejected > 0 {
				for range rejected {
					summary.leftOut = append(summary.leftOut, store.ImportError{Name: relPath, Err: errors.New("attachment has no path")})
				}
				summary.MediaRejected += rejected
				summary.Incomplete = true
			}
			if msg.Body == "" && len(msg.Attachments) == 0 && len(msg.Reactions) == 0 {
				summary.MessagesSkipped++
				summary.RecordsUnsupported++
				summary.Incomplete = true
				continue
			}
			parsed.messages = append(parsed.messages, instagramParsedMessage{Message: msg, raw: raw})
		}
	}
	parsed.headerRead = headerRead
	if parsed.key == "" {
		parsed.key = normalizeInstagramThreadKey("", relDir)
	}
	if headerRead {
		if prev, ok := seenKeys[parsed.key]; ok && prev != path.Base(relDir) {
			return nil, errors.New("conflicting thread_path across directories")
		}
		seenKeys[parsed.key] = path.Base(relDir)
	}
	sort.SliceStable(parsed.messages, func(i, j int) bool {
		return parsed.messages[i].SentAt.Before(parsed.messages[j].SentAt)
	})
	for i := range parsed.messages {
		parsed.messages[i].Index = i
	}
	if len(parsed.participants) > 2 {
		parsed.convType = "group_chat"
	} else {
		parsed.convType = "direct_chat"
	}
	return parsed, nil
}

func buildInstagramMessage(item rawInstagramMessage) (Message, int) {
	base := rawJSONMessage{
		SenderName: item.SenderName, TimestampMs: *item.Timestamp, Content: item.Content,
		Type: item.Type, Photos: item.Photos, Videos: item.Videos, Audio: item.Audio,
		Files: item.Files, Gifs: item.Gifs, Sticker: item.Sticker,
		CallDuration: item.CallDuration, Missed: item.Missed, Reactions: item.Reactions,
	}
	if item.Share != nil {
		base.Share = &rawJSONShare{Link: DecodeMojibake(item.Share.Link), ShareText: item.Share.ShareText}
	}
	msg := Message{
		SenderName: DecodeMojibake(base.SenderName),
		SentAt:     time.UnixMilli(base.TimestampMs).UTC(),
		Type:       base.Type,
	}
	if item.Share != nil {
		msg.Body = renderShareBody(base, DecodeMojibake(base.Content))
		if owner := DecodeMojibake(item.Share.OriginalContentOwner); owner != "" {
			msg.Body += "\n" + owner
		}
		msg.IdentityBody = msg.Body
	} else {
		msg.Body = renderJSONBody(base)
		msg.IdentityBody = identityBody(base, msg.Body)
		if msg.Body == "" && len(item.Media) > 0 {
			msg.Body = "[file]"
			msg.IdentityBody = msg.Body
		}
	}

	rejected := 0
	addMedia := func(kind string, items []rawJSONPhoto) {
		for _, it := range items {
			uri := DecodeMojibake(it.URI)
			if uri == "" {
				rejected++
				continue
			}
			mimeType := guessMime(uri)
			if mimeType == "" {
				mimeType = stdmime.TypeByExtension(strings.ToLower(path.Ext(uri)))
			}
			msg.Attachments = append(msg.Attachments, Attachment{
				URI: uri, Kind: kind, Filename: path.Base(uri), MimeType: mimeType,
			})
		}
	}
	addMedia("photo", base.Photos)
	addMedia("video", base.Videos)
	addMedia("audio", base.Audio)
	addMedia("file", base.Files)
	addMedia("gif", base.Gifs)
	addMedia("file", item.Media)
	if base.Sticker != nil {
		addMedia("sticker", []rawJSONPhoto{{URI: base.Sticker.URI}})
	}
	for _, r := range base.Reactions {
		msg.Reactions = append(msg.Reactions, Reaction{Actor: DecodeMojibake(r.Actor), Reaction: DecodeMojibake(r.Reaction)})
	}
	return msg, rejected
}

func writeInstagramThread(
	ctx context.Context, st *store.Store, root *os.Root, sourceID int64, account string,
	thread *instagramParsedThread, opts InstagramImportOptions, existingIDs map[string]bool, summary *InstagramImportSummary,
) error {
	if !thread.headerRead {
		return nil
	}
	var existingConvID int64
	var priorTitle string
	var existingMeta sql.NullString
	err := st.DB().QueryRowContext(
		ctx,
		st.Rebind(`SELECT id, COALESCE(title, ''), metadata FROM conversations WHERE source_id = ? AND source_conversation_id = ?`),
		sourceID, thread.key,
	).Scan(&existingConvID, &priorTitle, &existingMeta)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load conversation state: %w", err)
	}
	existed := err == nil
	ftsTitlePending := instagramFTSTitlePending(existingMeta)
	titleChanged := existed && thread.title != "" && thread.title != priorTitle
	ownerEmails := loadInstagramOwnerEmails(ctx, st, sourceID, account, opts.SelfName)
	var savedAddrByName map[string]mime.Address
	if existingConvID != 0 {
		legacy := instagramAddress(account, "", instagramDeletedName)
		deleted := instagramAddress(account, thread.key, instagramDeletedName)
		if err := st.SplitConversationParticipantContext(ctx, sourceID, existingConvID, legacy.Email, deleted); err != nil {
			return fmt.Errorf("separate deleted Instagram account: %w", err)
		}
		var savedHasInboxNonOwner, savedHasRequestNonOwner bool
		savedAddrByName, savedHasInboxNonOwner, savedHasRequestNonOwner, err = loadInstagramSavedPeopleByName(ctx, st, existingConvID, ownerEmails)
		if err != nil {
			return err
		}
		if savedHasInboxNonOwner && !savedHasRequestNonOwner {
			thread.isRequestOnly = false
		}
	}
	if len(thread.messages) == 0 && len(thread.participants) == 0 && !titleChanged && !ftsTitlePending {
		return nil
	}
	effectiveTitle := thread.title
	if effectiveTitle == "" {
		effectiveTitle = priorTitle
	}
	var names []string
	seenNames := map[string]bool{"": true}
	addName := func(name string) {
		if !seenNames[name] {
			seenNames[name] = true
			names = append(names, name)
		}
	}
	for _, p := range thread.participants {
		addName(p.Name)
	}
	for _, m := range thread.messages {
		addName(m.SenderName)
	}
	sort.Strings(names)
	addrs := make([]mime.Address, 0, len(names))
	for _, name := range names {
		addrs = append(addrs, resolveInstagramThreadAddress(account, thread.key, name, opts.SelfName, ownerEmails, thread.isRequestOnly, savedAddrByName))
	}
	var partIDs map[string]int64
	if len(addrs) > 0 {
		partIDs, err = st.EnsureParticipantsBatch(ctx, addrs)
		if err != nil {
			return fmt.Errorf("ensure participants: %w", err)
		}
	}
	nameToID := make(map[string]int64, len(names))
	nameToEmail := make(map[string]string, len(names))
	memberSet := make(map[int64]bool, len(names))
	for _, addr := range addrs {
		pid := partIDs[addr.Email]
		nameToID[addr.Name], nameToEmail[addr.Name], memberSet[pid] = pid, addr.Email, true
	}

	// Persist the pending flag before writing the new title so a canceled
	// refresh still knows on retry that archived messages need FTS updates.
	if titleChanged && !ftsTitlePending {
		marked, err := withInstagramFTSTitlePending(existingMeta, true)
		if err != nil {
			return err
		}
		if err := st.SetConversationMetadataContext(ctx, existingConvID, marked); err != nil {
			return err
		}
		existingMeta = marked
		ftsTitlePending = true
	}

	convID, err := st.EnsureConversationWithTypeContext(ctx, sourceID, thread.key, thread.convType, thread.title)
	if err != nil {
		return fmt.Errorf("ensure conversation: %w", err)
	}
	if ftsTitlePending {
		if err := refreshInstagramConversationFTS(ctx, st, sourceID, convID); err != nil {
			return err
		}
		cleared, err := withInstagramFTSTitlePending(existingMeta, false)
		if err != nil {
			return err
		}
		if err := st.SetConversationMetadataContext(ctx, convID, cleared); err != nil {
			return err
		}
	}
	archivedMembers, err := st.ConversationParticipantsContext(ctx, convID)
	if err != nil {
		return fmt.Errorf("load conversation participants: %w", err)
	}
	for _, m := range archivedMembers {
		memberSet[m.ParticipantID] = true
	}
	if len(memberSet) > 2 && thread.convType != "group_chat" {
		thread.convType = "group_chat"
		if _, err := st.EnsureConversationWithTypeContext(ctx, sourceID, thread.key, thread.convType, thread.title); err != nil {
			return fmt.Errorf("update conversation type: %w", err)
		}
	}
	for _, pid := range nameToID {
		if err := st.EnsureConversationParticipantContext(ctx, convID, pid, "member"); err != nil {
			return fmt.Errorf("ensure conversation participant: %w", err)
		}
	}

	plainMsgs := make([]Message, len(thread.messages))
	for i, m := range thread.messages {
		plainMsgs[i] = m.Message
		plainMsgs[i].Attachments = slices.Clone(m.Attachments)
		for j, att := range m.Attachments {
			plainMsgs[i].Attachments[j].URI = instagramMediaKeyURI(att.URI)
		}
	}
	assigned, preserve, err := assignMessageKeys(ctx, st, sourceID, convID, thread.key+"__", "json", plainMsgs)
	if err != nil {
		return err
	}

	for i, m := range thread.messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		srcMsgID := assigned[i]
		alreadyExists := existingIDs[srcMsgID]
		if opts.Limit > 0 && summary.MessagesAdded >= int64(opts.Limit) && !alreadyExists {
			return errLimitReached
		}
		if preserve[i] {
			summary.MessagesSkipped++
			continue
		}

		senderName := m.SenderName
		senderEmail := nameToEmail[senderName]
		var senderID sql.NullInt64
		if pid := nameToID[senderName]; pid != 0 {
			senderID = sql.NullInt64{Int64: pid, Valid: true}
		}
		isFromMe := senderName != "" && (senderName == opts.SelfName || ownerEmails[strings.ToLower(senderEmail)])
		if alreadyExists && !senderID.Valid {
			var priorID sql.NullInt64
			var priorName, priorEmail sql.NullString
			var priorSourceFromMe bool
			err := st.DB().QueryRowContext(
				ctx,
				st.Rebind(`SELECT m.sender_id, COALESCE(m.source_is_from_me, FALSE),
					COALESCE(NULLIF(p.display_name, ''),
						(SELECT mr.display_name FROM message_recipients mr
						 WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
						 LIMIT 1)),
					p.email_address
				 FROM messages m
				 LEFT JOIN participants p ON p.id = m.sender_id
				 WHERE m.source_id = ? AND m.source_message_id = ?`),
				sourceID, srcMsgID,
			).Scan(&priorID, &priorSourceFromMe, &priorName, &priorEmail)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("load prior sender: %w", err)
			}
			if err == nil && priorID.Valid {
				senderID = priorID
				isFromMe = priorSourceFromMe
				senderName = priorName.String
				senderEmail = priorEmail.String
				if err := st.EnsureConversationParticipantContext(ctx, convID, priorID.Int64, "member"); err != nil {
					return fmt.Errorf("ensure conversation participant: %w", err)
				}
			}
		}
		if isFromMe {
			summary.FromMeCount++
		}
		var toIDs []int64
		var toNames, toAddrs []string
		seenTo := map[int64]bool{}
		addTo := func(pid int64, name, addr string) {
			if pid == 0 || seenTo[pid] {
				return
			}
			if (senderID.Valid && pid == senderID.Int64) || (senderName != "" && name == senderName) {
				return
			}
			seenTo[pid] = true
			toIDs = append(toIDs, pid)
			toNames = append(toNames, name)
			toAddrs = append(toAddrs, addr)
		}
		if alreadyExists {
			savedTo, err := loadInstagramSavedToRecipients(ctx, st, sourceID, srcMsgID)
			if err != nil {
				return err
			}
			for _, rec := range savedTo {
				addTo(rec.participantID, rec.displayName, rec.email)
			}
		}
		for _, name := range names {
			addTo(nameToID[name], name, nameToEmail[name])
		}
		recipients := []store.RecipientSet{{Type: "to", ParticipantIDs: toIDs, DisplayNames: toNames, EmailAddresses: toAddrs}}
		if senderID.Valid {
			recipients = append(recipients, store.RecipientSet{
				Type: "from", ParticipantIDs: []int64{senderID.Int64},
				DisplayNames: []string{senderName}, EmailAddresses: []string{senderEmail},
			})
		}

		var archivedReactions []Reaction
		if alreadyExists {
			archivedReactions, err = loadInstagramArchivedReactions(ctx, st, sourceID, srcMsgID)
			if err != nil {
				return err
			}
		}
		mergedReactions, newReactions := mergeInstagramReactions(archivedReactions, m.Reactions)
		body := m.Body
		if len(mergedReactions) > 0 {
			body = appendReactionSummary(body, mergedReactions)
		}
		rawPayload := m.raw
		if alreadyExists && len(mergedReactions) > len(m.Reactions) {
			// Preserve the archived raw JSON when a replay omits previously archived reactions.
			rawPayload = nil
		}

		snippet := buildSnippet(body)
		messageID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
			Message: &store.Message{
				ConversationID: convID, SourceID: sourceID, SourceMessageID: srcMsgID,
				MessageType: "instagram", SentAt: sql.NullTime{Time: m.SentAt, Valid: true},
				ReceivedAt: sql.NullTime{Time: m.SentAt, Valid: true}, SenderID: senderID,
				IsFromMe: isFromMe, Snippet: sql.NullString{String: snippet, Valid: snippet != ""},
				SizeEstimate: int64(len(body)), HasAttachments: len(m.Attachments) > 0,
				AttachmentCount: len(m.Attachments), PreserveAttachmentStats: true,
			},
			BodyText: sql.NullString{String: body, Valid: body != ""},
			RawMIME:  rawPayload, RawFormat: "instagram_json", Recipients: recipients, PreserveLabels: true,
			FTS: &store.FTSDoc{Subject: effectiveTitle, Body: body, FromAddr: strings.TrimSpace(senderName + " " + senderEmail), ToAddrs: strings.Join(toAddrs, " ")},
		})
		if err != nil {
			return fmt.Errorf("persist message: %w", err)
		}
		if alreadyExists {
			summary.MessagesSkipped++
		} else {
			existingIDs[srcMsgID] = true
			summary.MessagesAdded++
		}
		if err := writeInstagramAttachments(ctx, st, root, messageID, m.Attachments, opts, summary); err != nil {
			return err
		}
		if err := writeInstagramReactions(ctx, st, account, thread.key, opts.SelfName, ownerEmails, thread.isRequestOnly, savedAddrByName, messageID, m.SentAt, newReactions, summary); err != nil {
			return err
		}
	}
	return nil
}

func refreshInstagramConversationFTS(ctx context.Context, st *store.Store, sourceID, convID int64) error {
	ids, err := func() ([]int64, error) {
		rows, err := st.DB().QueryContext(
			ctx,
			st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND conversation_id = ? ORDER BY id`),
			sourceID, convID,
		)
		if err != nil {
			return nil, fmt.Errorf("list conversation messages for search refresh: %w", err)
		}
		defer func() { _ = rows.Close() }()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("scan message id for search refresh: %w", err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("read message ids for search refresh: %w", err)
		}
		return ids, nil
	}()
	if err != nil {
		return err
	}
	for _, msgID := range ids {
		if instagramBeforeFTSRefreshHook != nil {
			instagramBeforeFTSRefreshHook(msgID)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := st.RefreshStoredMessageFTSContext(ctx, msgID); err != nil {
			return fmt.Errorf("refresh search index for message %d: %w", msgID, err)
		}
	}
	return nil
}

func instagramMetaBoolState(meta sql.NullString, key string) (bool, bool) {
	if !meta.Valid || strings.TrimSpace(meta.String) == "" {
		return false, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(meta.String), &obj); err != nil {
		return false, false
	}
	raw, exists := obj[key]
	if !exists {
		return false, false
	}
	v, ok := raw.(bool)
	return v, ok
}

func withInstagramMetaBool(meta sql.NullString, key string, val, keepFalse bool) (sql.NullString, error) {
	obj := map[string]any{}
	if meta.Valid && strings.TrimSpace(meta.String) != "" {
		if err := json.Unmarshal([]byte(meta.String), &obj); err != nil {
			return sql.NullString{}, fmt.Errorf("parse conversation metadata: %w", err)
		}
	}
	if val || keepFalse {
		obj[key] = val
	} else {
		delete(obj, key)
	}
	if len(obj) == 0 {
		return sql.NullString{}, nil
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode conversation metadata: %w", err)
	}
	return sql.NullString{String: string(raw), Valid: true}, nil
}

func instagramFTSTitlePending(meta sql.NullString) bool {
	v, _ := instagramMetaBoolState(meta, instagramFTSTitleKey)
	return v
}

func withInstagramFTSTitlePending(meta sql.NullString, pending bool) (sql.NullString, error) {
	return withInstagramMetaBool(meta, instagramFTSTitleKey, pending, false)
}

func instagramThreadMentionsName(thread *instagramParsedThread, name string) bool {
	if thread == nil || name == "" {
		return false
	}
	for _, p := range thread.participants {
		if p.Name == name {
			return true
		}
	}
	for _, m := range thread.messages {
		if m.SenderName == name {
			return true
		}
	}
	return false
}

// syncInstagramDefaultIdentity confirms the owner's default identity on a new
// source and adds a new auto-confirmed Instagram identity when the owner
// renames their profile and the new display name appears in the export, keeping
// every previously confirmed owner identity. Manually confirmed identities,
// opt-outs, and addresses previously archived as another person's incoming
// sender are never confirmed or overwritten.
func syncInstagramDefaultIdentity(ctx context.Context, st *store.Store, sourceID int64, account, selfName string, seenInExport bool, logger *slog.Logger) {
	selfAddr := instagramAddress(account, "", selfName)
	src, err := st.GetSourceByIDContext(ctx, sourceID)
	var cfg struct {
		NoDefaultIdentity bool `json:"no_default_identity"`
	}
	if err == nil && src.SyncConfig.Valid {
		err = json.Unmarshal([]byte(src.SyncConfig.String), &cfg)
	}
	if err != nil || cfg.NoDefaultIdentity {
		return
	}
	existing, err := st.ListAccountIdentitiesContext(ctx, sourceID)
	if err != nil {
		return
	}
	for _, id := range existing {
		if strings.EqualFold(id.Address, selfAddr.Email) {
			return
		}
	}
	if len(existing) > 0 {
		if !seenInExport {
			return
		}
		for _, id := range existing {
			if id.SourceSignal != "account-identifier" || !strings.HasSuffix(id.Address, "@instagram.messages") {
				return
			}
		}
	}
	var seenAsNonOwner bool
	if err := st.DB().QueryRowContext(
		ctx,
		st.Rebind(`SELECT EXISTS (
			SELECT 1
			FROM messages m
			JOIN participants p ON p.id = m.sender_id
			WHERE m.source_id = ?
			  AND p.email_address = ?
			  AND COALESCE(m.source_is_from_me, FALSE) = FALSE
		)`),
		sourceID, selfAddr.Email,
	).Scan(&seenAsNonOwner); err != nil || seenAsNonOwner {
		return
	}
	if len(existing) == 0 {
		identityops.ConfirmDefaultIdentity(ctx, io.Discard, st, sourceID, account, selfAddr.Email, "account-identifier", logger)
		return
	}
	if err := st.AddAccountIdentityContext(ctx, sourceID, selfAddr.Email, "account-identifier"); err != nil {
		logger.Warn("instagram: add default identity failed", "source_id", sourceID, "account", account, "error", err.Error())
	}
}

func loadInstagramOwnerEmails(ctx context.Context, st *store.Store, sourceID int64, account, selfName string) map[string]bool {
	owners := map[string]bool{
		strings.ToLower(instagramAddress(account, "", selfName).Email): true,
	}
	if ids, err := st.ListAccountIdentitiesContext(ctx, sourceID); err == nil {
		for _, id := range ids {
			if addr := strings.ToLower(strings.TrimSpace(id.Address)); addr != "" {
				owners[addr] = true
			}
		}
	}
	return owners
}

func writeInstagramAttachments(ctx context.Context, st *store.Store, root *os.Root, messageID int64, atts []Attachment, opts InstagramImportOptions, summary *InstagramImportSummary) error {
	if len(atts) == 0 {
		return nil
	}
	existing, err := st.MessageProviderAttachments(ctx, messageID, "instagram:media:")
	if err != nil {
		return err
	}
	for _, att := range atts {
		summary.AttachmentsFound++
		role, roleSource := store.AttachmentRoleStandalone, store.AttachmentRoleSourceImporterSemantics
		if att.Kind == "sticker" {
			role, roleSource = store.AttachmentRoleSticker, store.AttachmentRoleSourceProviderExplicit
		}
		slot := "instagram:media:" + instagramHash(att.Kind+":"+instagramMediaKeyURI(path.Clean(att.URI)))
		if prev, found := existing[slot]; found && prev.StoragePath != "" {
			continue
		}
		write := store.AttachmentWrite{
			Filename: att.Filename, MIMEType: att.MimeType, SourcePartKey: slot,
			SourceAttachmentID: slot, MediaType: att.Kind, Role: role, RoleSource: roleSource,
		}
		f, openErr := openInstagramRegularFile(root, att.URI)
		if errors.Is(openErr, fs.ErrNotExist) {
			summary.MediaMissing++
			summary.Incomplete = true
		} else if openErr != nil {
			summary.leftOut = append(summary.leftOut, store.ImportError{Name: att.URI, Err: openErr})
			summary.MediaRejected++
			summary.Incomplete = true
		} else if opts.AttachmentsDir != "" {
			var storeErr error
			write.StoragePath, write.ContentHash, write.Size, storeErr = export.StoreAttachmentStream(ctx, opts.AttachmentsDir, f, 0)
			if closeErr := f.Close(); storeErr == nil && closeErr != nil {
				storeErr = closeErr
			}
			if storeErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				opts.Logger.Warn("instagram: store media failed", "uri", att.URI, "err", storeErr)
				summary.leftOut = append(summary.leftOut, store.ImportError{Name: att.URI, Err: storeErr})
				summary.MediaRejected++
				summary.Incomplete = true
			} else {
				summary.AttachmentsStored++
			}
		} else {
			_ = f.Close()
		}
		if _, found := existing[slot]; found && write.StoragePath == "" {
			continue
		}
		if err := st.UpsertAttachmentRecordWithStats(ctx, messageID, write, true); err != nil {
			return err
		}
		existing[slot] = store.AttachmentRef{StoragePath: write.StoragePath}
	}
	return nil
}

type instagramSavedRecipient struct {
	participantID int64
	displayName   string
	email         string
}

func loadInstagramSavedToRecipients(ctx context.Context, st *store.Store, sourceID int64, srcMsgID string) ([]instagramSavedRecipient, error) {
	rows, err := st.DB().QueryContext(
		ctx,
		st.Rebind(`SELECT mr.participant_id,
			COALESCE(NULLIF(mr.display_name, ''), COALESCE(p.display_name, '')),
			COALESCE(NULLIF(mr.email_address, ''), COALESCE(p.email_address, ''))
		 FROM message_recipients mr
		 JOIN messages m ON m.id = mr.message_id
		 LEFT JOIN participants p ON p.id = mr.participant_id
		 WHERE m.source_id = ? AND m.source_message_id = ? AND mr.recipient_type = 'to'
		 ORDER BY mr.id`),
		sourceID, srcMsgID,
	)
	if err != nil {
		return nil, fmt.Errorf("load saved recipients: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var saved []instagramSavedRecipient
	for rows.Next() {
		var rec instagramSavedRecipient
		if err := rows.Scan(&rec.participantID, &rec.displayName, &rec.email); err != nil {
			return nil, fmt.Errorf("scan saved recipient: %w", err)
		}
		saved = append(saved, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read saved recipients: %w", err)
	}
	return saved, nil
}

func loadInstagramArchivedReactions(ctx context.Context, st *store.Store, sourceID int64, srcMsgID string) ([]Reaction, error) {
	rows, err := st.DB().QueryContext(
		ctx,
		st.Rebind(`SELECT COALESCE(p.display_name, ''), r.reaction_value
		 FROM reactions r
		 JOIN participants p ON p.id = r.participant_id
		 JOIN messages m ON m.id = r.message_id
		 WHERE m.source_id = ? AND m.source_message_id = ?
		 ORDER BY r.id`),
		sourceID, srcMsgID,
	)
	if err != nil {
		return nil, fmt.Errorf("load archived reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var archived []Reaction
	for rows.Next() {
		var r Reaction
		if err := rows.Scan(&r.Actor, &r.Reaction); err != nil {
			return nil, fmt.Errorf("scan archived reaction: %w", err)
		}
		archived = append(archived, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read archived reactions: %w", err)
	}
	return archived, nil
}

func mergeInstagramReactions(archived, incoming []Reaction) ([]Reaction, []Reaction) {
	type reactionKey struct{ actor, value string }
	seen := make(map[reactionKey]bool, len(archived)+len(incoming))
	merged := make([]Reaction, 0, len(archived)+len(incoming))
	for _, r := range archived {
		key := reactionKey{r.Actor, r.Reaction}
		if !seen[key] {
			seen[key] = true
			merged = append(merged, r)
		}
	}
	var added []Reaction
	for _, r := range incoming {
		if r.Actor == "" {
			continue
		}
		key := reactionKey{r.Actor, r.Reaction}
		if !seen[key] {
			seen[key] = true
			merged = append(merged, r)
			added = append(added, r)
		}
	}
	return merged, added
}

func writeInstagramReactions(ctx context.Context, st *store.Store, account, threadKey, selfName string, ownerEmails map[string]bool, isRequestOnly bool, savedByName map[string]mime.Address, messageID int64, sentAt time.Time, raw []Reaction, summary *InstagramImportSummary) error {
	for _, r := range raw {
		if r.Actor == "" {
			continue
		}
		addr := resolveInstagramThreadAddress(account, threadKey, r.Actor, selfName, ownerEmails, isRequestOnly, savedByName)
		ids, err := st.EnsureParticipantsBatch(ctx, []mime.Address{addr})
		if err != nil {
			return err
		}
		if pid := ids[addr.Email]; pid != 0 {
			if err := st.UpsertReaction(ctx, messageID, pid, "emoji", r.Reaction, sentAt); err != nil {
				return err
			}
			summary.ReactionsAdded++
		}
	}
	return nil
}

func instagramHash(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

const (
	instagramDeletedName   = "Instagram User"
	instagramRequestPrefix = "request-"
)

func instagramAddress(account, threadKey, name string) mime.Address {
	var local string
	if name == instagramDeletedName && threadKey != "" {
		local = "deleted-" + instagramHash(account+"\x00"+threadKey)
	} else {
		local = instagramHash(account + "\x00" + name)
	}
	return mime.Address{Name: name, Email: local + "@instagram.messages", Domain: "instagram.messages"}
}

// instagramThreadAddress scopes non-owner senders of unaccepted message
// requests to their own thread so a stranger using a friend's display name is
// never merged into the friend's contact.
func instagramThreadAddress(account, threadKey, name, selfName string, ownerEmails map[string]bool, isRequestOnly bool) mime.Address {
	if !isRequestOnly || name == selfName || name == instagramDeletedName || threadKey == "" || ownerEmails[strings.ToLower(instagramAddress(account, "", name).Email)] {
		return instagramAddress(account, threadKey, name)
	}
	local := instagramRequestPrefix + instagramHash(account+"\x00"+threadKey+"\x00"+name)
	return mime.Address{Name: name, Email: local + "@instagram.messages", Domain: "instagram.messages"}
}

// resolveInstagramThreadAddress reuses any profile already saved for name in
// this conversation so later imports never detach an inbox conversation's
// history or move an accepted request onto a same-named friend's profile.
func resolveInstagramThreadAddress(account, threadKey, name, selfName string, ownerEmails map[string]bool, isRequestOnly bool, savedByName map[string]mime.Address) mime.Address {
	if name == instagramDeletedName {
		return instagramAddress(account, threadKey, name)
	}
	if saved, ok := savedByName[name]; ok {
		return saved
	}
	return instagramThreadAddress(account, threadKey, name, selfName, ownerEmails, isRequestOnly)
}

func loadInstagramSavedPeopleByName(ctx context.Context, st *store.Store, convID int64, ownerEmails map[string]bool) (saved map[string]mime.Address, hasInboxNonOwner, hasRequestNonOwner bool, err error) {
	people, err := st.ConversationPeopleContext(ctx, convID)
	if err != nil {
		return nil, false, false, fmt.Errorf("load saved Instagram conversation people: %w", err)
	}
	if len(people) == 0 {
		return nil, false, false, nil
	}
	ids := make([]int64, 0, len(people))
	for id := range people {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	saved = make(map[string]mime.Address, len(people))
	for _, id := range ids {
		person := people[id]
		if person.Name == "" || !strings.HasSuffix(person.Email, "@instagram.messages") || strings.HasPrefix(person.Email, "deleted-") {
			continue
		}
		if _, exists := saved[person.Name]; !exists {
			saved[person.Name] = mime.Address{Name: person.Name, Email: person.Email, Domain: "instagram.messages"}
		}
		if ownerEmails[strings.ToLower(person.Email)] {
			continue
		}
		if strings.HasPrefix(person.Email, instagramRequestPrefix) {
			hasRequestNonOwner = true
		} else {
			hasInboxNonOwner = true
		}
	}
	return saved, hasInboxNonOwner, hasRequestNonOwner, nil
}
