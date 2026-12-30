package telegramsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/namematch"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
)

const (
	SyncType        = SourceType
	stateVersion    = 1
	defaultPageSize = 100
)

type syncState struct {
	Version int            `json:"version"`
	Peers   map[string]int `json:"peers"`
	// Migrations maps basic group keys ("chat<id>") to the supergroup keys
	// ("channel<id>") they were upgraded into.
	Migrations map[string]string `json:"migrations,omitempty"`
	// KnownExcluded records configured exclude_chats entries that previously
	// matched, so leaving an excluded chat later does not block future syncs.
	KnownExcluded []string `json:"known_excluded,omitempty"`
}

func loadState(encoded string) (syncState, error) {
	state := syncState{Version: stateVersion, Peers: map[string]int{}}
	if encoded == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(encoded), &state); err != nil {
		return syncState{}, fmt.Errorf("decode Telegram sync cursor: %w", err)
	}
	if state.Version != stateVersion {
		return syncState{}, fmt.Errorf("telegram sync cursor version %d is not supported", state.Version)
	}
	if state.Peers == nil {
		state.Peers = map[string]int{}
	}
	return state, nil
}

type SyncOptions struct {
	Chats        []string
	ExcludeChats []string
	Channels     bool
	After        time.Time
	Limit        int
	PageSize     int
	Progress     func(string)
	// NoMedia marks media slots as skipped.
	NoMedia        bool
	AttachmentsDir string
	MediaPolicy    attachmentpolicy.Policy
}

type SyncSummary struct {
	Chats         int
	MessagesAdded int64
	// MediaDownloaded and MediaFailed count media files of this run.
	MediaDownloaded int64
	MediaFailed     int64
	LimitReached    bool
	Paused          *FloodWaitError
	NoAccess        []string
	Failures        []string
}

func Sync(ctx context.Context, api *tg.Client, st *store.Store, sourceID int64, opts SyncOptions) (summary *SyncSummary, retErr error) {
	summary = &SyncSummary{}
	source, err := st.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return summary, fmt.Errorf("load Telegram source %d: %w", sourceID, err)
	}
	state, err := previousState(ctx, st, sourceID)
	if err != nil {
		return summary, err
	}
	syncID, err := st.StartSyncContext(ctx, sourceID, SyncType)
	if err != nil {
		return summary, err
	}
	scoped := st.ScopedToSync(sourceID, syncID)
	checkpoint := func() (*store.Checkpoint, error) { return stateCheckpoint(state, summary) }
	defer func() {
		// A panic must not record the run as completed or paused.
		recovered := recover()
		if recovered != nil {
			retErr = store.ErrSyncPanicked
		}
		// The run record must be closed even when the caller cancelled the sync.
		cleanup := context.WithoutCancel(ctx)
		cp, err := checkpoint()
		if err != nil {
			retErr = errors.Join(retErr, err)
		}
		switch {
		case retErr != nil:
			if len(summary.Failures) > 0 {
				retErr = errors.Join(retErr, fmt.Errorf("sync Telegram chats: %s", strings.Join(summary.Failures, "; ")))
			}
			retErr = errors.Join(retErr, scoped.InterruptSyncWithCheckpoint(ctx, syncID, retErr, cp))
		case len(summary.Failures) > 0:
			chatErr := fmt.Errorf("sync Telegram chats: %s", strings.Join(summary.Failures, "; "))
			retErr = errors.Join(
				chatErr,
				scoped.UpdateSyncCheckpointContext(cleanup, syncID, cp),
				scoped.FailSyncContext(cleanup, syncID, strings.Join(summary.Failures, "; ")),
			)
		case summary.LimitReached || summary.Paused != nil:
			retErr = scoped.PauseSyncWithCheckpoint(cleanup, syncID, cp)
		default:
			retErr = scoped.CompleteSyncAndUpdateSourceCursorContext(cleanup, syncID, sourceID, cp.PageToken)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()
	self, err := selfUser(ctx, api)
	if paused(summary, err) {
		return summary, nil
	}
	if err != nil {
		return summary, err
	}
	ownerKey := Identifier(self.ID)
	if source.Identifier != ownerKey {
		return summary, fmt.Errorf("telegram session belongs to %s, expected %s", ownerKey, source.Identifier)
	}
	all, migrations, err := listDialogsWithMigrations(ctx, api)
	if paused(summary, err) {
		return summary, nil
	}
	if err != nil {
		return summary, err
	}
	severalAccounts, err := st.HasSeveralAccounts(ctx, SourceType)
	if err != nil {
		return summary, fmt.Errorf("list Telegram accounts: %w", err)
	}
	selected, err := resolveDialogSelection(ctx, api, all, migrations, &state, opts, severalAccounts)
	if paused(summary, err) {
		return summary, nil
	}
	if err != nil {
		return summary, err
	}
	writer, err := telegram.NewWriter(ctx, scoped, sourceID, ownerKey, personName(self))
	if err != nil {
		return summary, err
	}
	media := newMediaFetcher(api, scoped, sourceID, opts, summary)
	owner := peerUsernames{}
	owner.addUser(self)
	if err := owner.record(ctx, scoped, sourceID); err != nil {
		return summary, err
	}

	for i, dialog := range selected {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		progress := func(status string) {
			if opts.Progress != nil {
				opts.Progress(fmt.Sprintf("chat %d/%d (%s): %s", i+1, len(selected), chatLabel(dialog), status))
			}
		}
		before := summary.MessagesAdded
		err := syncChat(ctx, api, scoped, sourceID, writer, media, dialog, ownerKey, personName(self), &state, opts, summary, func() error {
			cp, err := checkpoint()
			if err != nil {
				return err
			}
			// A stored page must keep its cursor even if the run stops now.
			return scoped.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, cp)
		})
		if err == nil && dialog.usernameKnown {
			err = telegram.RecordUsername(ctx, scoped, sourceID, dialog.Key, dialog.Username)
		}
		switch {
		case paused(summary, err):
			return summary, writer.Finish(ctx)
		case err != nil && ctx.Err() != nil:
			return summary, err
		case IsSessionRevoked(err), errors.Is(err, errStoreMedia):
			// The other chats would fail in the same way.
			return summary, errors.Join(err, writer.Finish(ctx))
		case isNoAccess(err):
			summary.NoAccess = append(summary.NoAccess, dialog.Key)
			progress("no access, skipped")
			continue
		case err != nil:
			summary.Failures = append(summary.Failures, fmt.Sprintf("%s: %v", dialog.Key, err))
			continue
		}
		summary.Chats++
		progress(fmt.Sprintf("%d new messages", summary.MessagesAdded-before))
		if summary.LimitReached {
			break
		}
	}
	if err := writer.Finish(ctx); err != nil {
		return summary, err
	}
	return summary, nil
}

// peerUsernames maps peer keys to the usernames one response carried. A peer whose
// username is unknown is absent, so it never reads as a removed username.
type peerUsernames map[string]string

func (p peerUsernames) addUser(u *tg.User) {
	if username, known := userUsername(u); known {
		p["user"+strconv.FormatInt(u.ID, 10)] = username
	}
}

func (p peerUsernames) record(ctx context.Context, st *store.Store, sourceID int64) error {
	for _, key := range slices.Sorted(maps.Keys(p)) {
		if err := telegram.RecordUsername(ctx, st, sourceID, key, p[key]); err != nil {
			return fmt.Errorf("record Telegram username of %s: %w", key, err)
		}
	}
	return nil
}

func stateCheckpoint(state syncState, summary *SyncSummary) (*store.Checkpoint, error) {
	encoded, err := json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	return &store.Checkpoint{PageToken: string(encoded), MessagesAdded: summary.MessagesAdded, MessagesProcessed: summary.MessagesAdded, ErrorsCount: int64(len(summary.Failures)) + summary.MediaFailed}, nil
}

func SyncAccount(ctx context.Context, tokensDir string, userID int64, appVersion string, st *store.Store, sourceID int64, opts SyncOptions) (*SyncSummary, error) {
	return syncAccount(ctx, func(fn func(context.Context, *tg.Client) error) error {
		return WithSession(ctx, tokensDir, userID, appVersion, fn)
	}, st, sourceID, opts)
}

func syncAccount(ctx context.Context, session func(func(context.Context, *tg.Client) error) error, st *store.Store, sourceID int64, opts SyncOptions) (*SyncSummary, error) {
	var summary *SyncSummary
	var syncErr error
	err := session(func(ctx context.Context, api *tg.Client) error {
		summary, syncErr = Sync(ctx, api, st, sourceID, opts)
		if summary.Paused != nil {
			return summary.Paused
		}
		return syncErr
	})
	if summary != nil && summary.Paused != nil {
		if _, saveFailed := errors.AsType[*cooldownSaveError](err); errors.Is(err, summary.Paused) && !saveFailed {
			return summary, syncErr
		}
		return summary, errors.Join(syncErr, err)
	}
	if flood, ok := errors.AsType[*FloodWaitError](err); ok && summary == nil {
		summary, pauseErr := recordPause(ctx, st, sourceID, flood)
		if saveErr, saveFailed := errors.AsType[*cooldownSaveError](err); saveFailed {
			pauseErr = errors.Join(pauseErr, saveErr)
		}
		return summary, pauseErr
	}
	return summary, err
}

func recordPause(ctx context.Context, st *store.Store, sourceID int64, pause *FloodWaitError) (*SyncSummary, error) {
	summary := &SyncSummary{Paused: pause}
	state, err := previousState(ctx, st, sourceID)
	if err != nil {
		return summary, err
	}
	cp, err := stateCheckpoint(state, summary)
	if err != nil {
		return summary, err
	}
	syncID, err := st.StartSyncContext(ctx, sourceID, SyncType)
	if err != nil {
		return summary, err
	}
	return summary, st.ScopedToSync(sourceID, syncID).PauseSyncWithCheckpoint(context.WithoutCancel(ctx), syncID, cp)
}

func chatLabel(d Dialog) string {
	if d.Title == "" {
		return d.Key
	}
	return d.Title + ", " + d.Key
}

func isNoAccess(err error) bool {
	return tgerr.Is(err, "CHANNEL_PRIVATE", "CHAT_FORBIDDEN", "USER_BANNED_IN_CHANNEL", "CHANNEL_INVALID")
}

func paused(summary *SyncSummary, err error) bool {
	flood, ok := errors.AsType[*FloodWaitError](err)
	if ok {
		summary.Paused = flood
	}
	return ok
}

func previousState(ctx context.Context, st *store.Store, sourceID int64) (syncState, error) {
	run, err := st.GetLatestCheckpointedSyncByType(ctx, sourceID, SyncType)
	if err == nil && run.CursorBefore.Valid {
		return loadState(run.CursorBefore.String)
	}
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return syncState{}, err
	}
	run, err = st.GetLastSuccessfulSyncByType(ctx, sourceID, SyncType)
	if errors.Is(err, store.ErrSyncRunNotFound) {
		return loadState("")
	}
	if err != nil {
		return syncState{}, err
	}
	if !run.CursorAfter.Valid {
		return loadState("")
	}
	return loadState(run.CursorAfter.String)
}

func selfUser(ctx context.Context, api *tg.Client) (*tg.User, error) {
	users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
	if err != nil {
		return nil, fmt.Errorf("read the signed-in Telegram user: %w", asFloodWait(err))
	}
	for _, u := range users {
		if user, ok := u.(*tg.User); ok {
			return user, nil
		}
	}
	return nil, errors.New("telegram did not return the signed-in user")
}

func syncChat(ctx context.Context, api *tg.Client, st *store.Store, sourceID int64, writer *telegram.Writer, media *mediaFetcher, dialog Dialog, ownerKey, ownerName string, state *syncState, opts SyncOptions, summary *SyncSummary, saveCursor func() error) error {
	if high := state.Peers[dialog.Key]; high > 0 && dialog.top > 0 && dialog.top <= high {
		return nil
	}
	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	for {
		if opts.Limit > 0 && int(summary.MessagesAdded) >= opts.Limit {
			summary.LimitReached = true
			return nil
		}
		high := state.Peers[dialog.Key]
		req := &tg.MessagesGetHistoryRequest{Peer: dialog.input, Limit: pageSize, AddOffset: -pageSize, MinID: high, OffsetID: high + 1}
		if high == 0 {
			req.OffsetID = 1
			if !opts.After.IsZero() {
				req.OffsetID, req.OffsetDate = 0, int(opts.After.Unix())
			}
		}
		res, err := api.MessagesGetHistory(ctx, req)
		if err != nil {
			return asFloodWait(err)
		}
		page, ok := res.(tg.ModifiedMessagesMessages)
		if !ok {
			return nil
		}
		n := newNames(page.GetUsers(), page.GetChats())
		var messages []telegram.Message
		var withMedia []mediaItem
		next := high
		for _, raw := range page.GetMessages() {
			if raw.GetID() <= high {
				continue
			}
			next = max(next, raw.GetID())
			msg, ok := raw.(*tg.Message)
			if !ok {
				continue
			}
			if high == 0 && !opts.After.IsZero() && int64(msg.Date) <= opts.After.Unix() {
				continue
			}
			mapped, err := mapMessage(msg, dialog, ownerKey, ownerName, n)
			if err != nil {
				return err
			}
			messages = append(messages, mapped)
			if slot := mapped.PendingMedia; slot != nil {
				if reason := media.policy.DisabledReason; reason != "" {
					slot.State, slot.SkipReason = attachmentpolicy.StateSkipped, reason
				}
				withMedia = append(withMedia, mediaItem{key: dialog.Key + ":" + strconv.Itoa(msg.ID), media: msg.Media, slot: slot})
			}
		}
		if next == high {
			if high == 0 && !opts.After.IsZero() && dialog.top > 0 {
				state.Peers[dialog.Key] = dialog.top
				return saveCursor()
			}
			return nil
		}
		slices.SortFunc(messages, func(a, b telegram.Message) int { return int(a.ID - b.ID) })
		remaining := 0
		if opts.Limit > 0 {
			remaining = opts.Limit - int(summary.MessagesAdded)
		}
		archived, err := media.archived(ctx, withMedia)
		if err != nil {
			return err
		}
		chat := &telegram.Chat{ID: dialog.id, Type: dialog.exportType, Name: dialog.Title, Messages: messages}
		writeRes, err := writer.WriteChat(ctx, chat, remaining)
		summary.MessagesAdded += writeRes.Added
		if err != nil {
			return err
		}
		// The page's usernames and media are stored before its cursor moves,
		// because a resumed run skips the page.
		pageUsers := peerUsernames{}
		for _, u := range n.users {
			pageUsers.addUser(u)
		}
		if err := pageUsers.record(ctx, st, sourceID); err != nil {
			return err
		}
		if err := media.page(ctx, withMedia, archived); err != nil {
			return err
		}
		if writeRes.LimitReached {
			next = max(high, int(writeRes.LastMessageID))
			summary.LimitReached = true
		} else if opts.Limit > 0 && int(summary.MessagesAdded) >= opts.Limit {
			summary.LimitReached = true
		}
		state.Peers[dialog.Key] = next
		if err := saveCursor(); err != nil {
			return err
		}
		if summary.LimitReached {
			return nil
		}
	}
}

// resolveDialogSelection applies the configured chat filters. A key that matches
// nothing stops the sync before anything is archived. With several accounts it
// only warns, because the key may belong to another one.
func resolveDialogSelection(
	ctx context.Context,
	api *tg.Client,
	all []Dialog,
	discovered map[string]string,
	state *syncState,
	opts SyncOptions,
	severalAccounts bool,
) ([]Dialog, error) {
	if len(discovered) > 0 {
		if state.Migrations == nil {
			state.Migrations = map[string]string{}
		}
		maps.Copy(state.Migrations, discovered)
	}
	if len(opts.Chats) == 0 && len(opts.ExcludeChats) == 0 {
		state.KnownExcluded = nil
		return selectDialogs(all, nil, nil, opts.Channels), nil
	}

	dialogByKey := make(map[string]Dialog, len(all))
	allKeys := make([]string, 0, len(all))
	for _, d := range all {
		dialogByKey[d.Key] = d
		allKeys = append(allKeys, d.Key)
	}
	slices.Sort(allKeys)
	allKeys = slices.Compact(allKeys)

	unresolvedChatKeys := collectUnresolvedChatKeys(opts.Chats, opts.ExcludeChats, dialogByKey, state.Migrations)
	if len(unresolvedChatKeys) > 0 {
		if err := resolveChatMigrations(ctx, api, unresolvedChatKeys, all, state); err != nil {
			return nil, err
		}
	}

	var effectiveExclude, nextKnownExcluded, unknownExclude []string
	seenExclude := make(map[string]bool, len(opts.ExcludeChats))
	for _, key := range opts.ExcludeChats {
		if seenExclude[key] {
			continue
		}
		seenExclude[key] = true
		target := state.Migrations[key]
		effectiveExclude = append(effectiveExclude, key)
		if target != "" {
			effectiveExclude = append(effectiveExclude, target)
		}
		_, hasDirect := dialogByKey[key]
		_, hasTarget := dialogByKey[target]
		switch {
		case hasDirect || (target != "" && hasTarget):
			nextKnownExcluded = append(nextKnownExcluded, key)
		case target != "" || slices.Contains(state.KnownExcluded, key):
			nextKnownExcluded = append(nextKnownExcluded, key)
		default:
			unknownExclude = append(unknownExclude, key)
		}
	}

	var effectiveChats, unknownInclude []string
	seenInclude := make(map[string]bool, len(opts.Chats))
	for _, key := range opts.Chats {
		if seenInclude[key] {
			continue
		}
		seenInclude[key] = true
		target := state.Migrations[key]
		_, hasDirect := dialogByKey[key]
		_, hasTarget := dialogByKey[target]
		if hasDirect || (target != "" && hasTarget) {
			effectiveChats = append(effectiveChats, key)
			if target != "" {
				effectiveChats = append(effectiveChats, target)
			}
		} else {
			unknownInclude = append(unknownInclude, key)
		}
	}

	if len(unknownExclude) > 0 || len(unknownInclude) > 0 {
		unknown := unknownTelegramChatsError(unknownExclude, unknownInclude, allKeys)
		if !severalAccounts {
			return nil, unknown
		}
		logging.FromContext(ctx).Warn("Telegram chat filter matches nothing in this account", "error", unknown)
		// An empty selection would mean every chat.
		effectiveChats = append(effectiveChats, unknownInclude...)
	}

	slices.Sort(nextKnownExcluded)
	state.KnownExcluded = nextKnownExcluded
	return selectDialogs(all, effectiveChats, effectiveExclude, opts.Channels), nil
}

func parseChatKey(key string) (int64, bool) {
	raw, ok := strings.CutPrefix(key, "chat")
	if !ok || raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func collectUnresolvedChatKeys(chats, exclude []string, dialogByKey map[string]Dialog, migrations map[string]string) []int64 {
	seen := map[int64]bool{}
	var ids []int64
	for _, list := range [][]string{exclude, chats} {
		for _, key := range list {
			chatID, ok := parseChatKey(key)
			if !ok || seen[chatID] {
				continue
			}
			if _, present := dialogByKey[key]; present {
				continue
			}
			if migrations[key] != "" {
				continue
			}
			seen[chatID] = true
			ids = append(ids, chatID)
		}
	}
	slices.Sort(ids)
	return ids
}

func resolveChatMigrations(ctx context.Context, api *tg.Client, chatIDs []int64, all []Dialog, state *syncState) error {
	record := func(oldChatID int64, newChannelKey string) {
		if oldChatID == 0 || newChannelKey == "" {
			return
		}
		if state.Migrations == nil {
			state.Migrations = map[string]string{}
		}
		state.Migrations[chatKey(oldChatID)] = newChannelKey
	}
	recordChats := func(res tg.MessagesChatsClass) {
		if res == nil {
			return
		}
		for _, raw := range res.GetChats() {
			if c, ok := raw.(*tg.Chat); ok {
				if target, migrated := chatMigratedToKey(c); migrated {
					record(c.ID, target)
				}
			}
		}
	}

	// Step 1: Ask Telegram for the configured basic groups directly. A migrated
	// basic group carries its supergroup ID in Chat.MigratedTo.
	res, err := api.MessagesGetChats(ctx, chatIDs)
	switch {
	case err == nil:
		recordChats(res)
	case tgerr.Is(err, "CHAT_ID_INVALID", "PEER_ID_INVALID"):
		if len(chatIDs) > 1 {
			for _, id := range chatIDs {
				single, singleErr := api.MessagesGetChats(ctx, []int64{id})
				if singleErr == nil {
					recordChats(single)
					continue
				}
				if tgerr.Is(singleErr, "CHAT_ID_INVALID", "PEER_ID_INVALID") {
					continue
				}
				return fmt.Errorf("look up Telegram chat %s: %w", chatKey(id), asFloodWait(singleErr))
			}
		}
	default:
		return fmt.Errorf("look up Telegram chats: %w", asFloodWait(err))
	}

	unresolved := map[int64]bool{}
	for _, id := range chatIDs {
		if state.Migrations[chatKey(id)] == "" {
			unresolved[id] = true
		}
	}
	if len(unresolved) == 0 {
		return nil
	}

	// Step 2: Check supergroup dialogs via channels.getFullChannel for
	// ChannelFull.MigratedFromChatID, stopping as soon as all configured
	// basic groups are resolved.
	knownTargets := map[string]bool{}
	for _, target := range state.Migrations {
		knownTargets[target] = true
	}
	for _, d := range all {
		if len(unresolved) == 0 {
			break
		}
		if d.Type != DialogGroup || d.inputChannel == nil || knownTargets[d.Key] {
			continue
		}
		full, fullErr := api.ChannelsGetFullChannel(ctx, d.inputChannel)
		if fullErr != nil {
			if isNoAccess(fullErr) {
				continue
			}
			return fmt.Errorf("read Telegram supergroup %s details: %w", d.Key, asFloodWait(fullErr))
		}
		if full == nil {
			continue
		}
		cf, ok := full.FullChat.(*tg.ChannelFull)
		if !ok {
			continue
		}
		if fromID, ok := cf.GetMigratedFromChatID(); ok && fromID != 0 {
			record(fromID, d.Key)
			delete(unresolved, fromID)
		}
	}
	return nil
}

func unknownTelegramChatsError(unknownExclude, unknownInclude, available []string) error {
	var parts []string
	if len(unknownExclude) > 0 {
		parts = append(parts, formatUnknownTelegramChats("exclude_chats", unknownExclude, available))
	}
	if len(unknownInclude) > 0 {
		parts = append(parts, formatUnknownTelegramChats("chats", unknownInclude, available))
	}
	return errors.New(strings.Join(parts, "; "))
}

func formatUnknownTelegramChats(setting string, missing, available []string) string {
	entries := make([]string, 0, len(missing))
	for _, key := range missing {
		suggestions := suggestTelegramChatKeys(key, available)
		if len(suggestions) > 0 {
			entries = append(entries, fmt.Sprintf("%q (did you mean %s?)", key, strings.Join(suggestions, ", ")))
		} else {
			entries = append(entries, strconv.Quote(key))
		}
	}
	noun := "chat"
	if len(missing) > 1 {
		noun = "chats"
	}
	return fmt.Sprintf("unknown Telegram %s in %s: %s", noun, setting, strings.Join(entries, ", "))
}

func suggestTelegramChatKeys(want string, available []string) []string {
	norm := strings.ToLower(strings.TrimSpace(want))
	if norm == "" {
		return nil
	}
	allowTypo := utf8.RuneCountInString(norm) > 1
	var suggestions []string
	for _, candidate := range available {
		lc := strings.ToLower(candidate)
		if lc == norm || (allowTypo && namematch.AtMostOne(lc, norm)) {
			suggestions = append(suggestions, strconv.Quote(candidate))
		}
	}
	return suggestions
}
