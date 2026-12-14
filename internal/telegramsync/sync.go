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

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/jobctx"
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
	// NoMedia leaves media slots pending.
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
	Preempted       bool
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
		case summary.LimitReached || summary.Preempted || summary.Paused != nil:
			retErr = scoped.PauseSyncWithCheckpoint(cleanup, syncID, cp)
		case summary.MediaFailed > 0:
			if retErr = scoped.UpdateSyncCheckpointContext(cleanup, syncID, cp); retErr != nil {
				retErr = errors.Join(retErr, scoped.FailSyncContext(cleanup, syncID, retErr.Error()))
			} else {
				retErr = scoped.CompleteSyncAndUpdateSourceCursorContext(cleanup, syncID, sourceID, cp.PageToken)
			}
		default:
			retErr = scoped.CompleteSyncAndUpdateSourceCursorContext(cleanup, syncID, sourceID, cp.PageToken)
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
	all, err := ListDialogs(ctx, api)
	if paused(summary, err) {
		return summary, nil
	}
	if err != nil {
		return summary, err
	}
	selected := selectDialogs(all, opts.Chats, opts.ExcludeChats, opts.Channels)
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
		if jobctx.PreemptionRequested(ctx) {
			summary.Preempted = true
			break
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
		case IsSessionRevoked(err) || errors.Is(err, ErrMediaStorage):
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
		if summary.LimitReached || summary.Preempted {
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
		var withMedia []*tg.Message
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
			if mapped.PendingMedia != nil {
				withMedia = append(withMedia, msg)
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
		slices.SortFunc(withMedia, func(a, b *tg.Message) int { return a.ID - b.ID })
		remaining := 0
		if opts.Limit > 0 {
			remaining = opts.Limit - int(summary.MessagesAdded)
		}
		withMedia, err = media.unarchived(ctx, dialog.Key, withMedia)
		if err != nil {
			return err
		}
		chat := &telegram.Chat{ID: dialog.id, Type: dialog.exportType, Name: dialog.Title, Messages: messages}
		writeRes, err := writer.WriteChat(ctx, chat, remaining)
		summary.MessagesAdded += writeRes.Added
		if err != nil {
			return err
		}
		// The page's usernames are stored before its cursor moves, because a
		// resumed run skips the page.
		pageUsers := peerUsernames{}
		for _, u := range n.users {
			pageUsers.addUser(u)
		}
		if err := pageUsers.record(ctx, st, sourceID); err != nil {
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
		if err := media.page(ctx, dialog.Key, withMedia); err != nil {
			return err
		}
		if jobctx.PreemptionRequested(ctx) {
			summary.Preempted = true
		}
		if summary.LimitReached || summary.Preempted {
			return nil
		}
	}
}
