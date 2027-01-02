package teams

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/export"
	internalmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/roomretention"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/textutil"
	"golang.org/x/oauth2"
)

const sourceTypeTeams = "teams"

// conversationTypeChannel is the archived conversation type for team channels.
// Channel conversation keys are "<teamID>/<channelID>".
const conversationTypeChannel = "channel"

// recipientRef is a resolved participant ID + display name for a conversation member.
type recipientRef struct {
	ID   int64
	Name string
}

// Importer ingests Microsoft Teams messages into the msgvault store.
type Importer struct {
	store  *store.Store
	client *Client
	res    *participantResolver
	syncID int64
	// location is the time zone for the date in an untitled meeting's name.
	location *time.Location
}

// NewImporter creates an Importer backed by the given store and Graph client.
func NewImporter(s *store.Store, c *Client) *Importer {
	return &Importer{store: s, client: c, res: newParticipantResolver(s, c), location: time.Local}
}

// WithLocation sets the time zone for the date in an untitled meeting's name.
// The default is the computer's.
func (imp *Importer) WithLocation(loc *time.Location) *Importer {
	imp.location = loc
	return imp
}

func (imp *Importer) scopedToSync(sourceID, syncID int64) *Importer {
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(sourceID, syncID)
	scoped.syncID = syncID
	scoped.res = newParticipantResolver(scoped.store, scoped.client)
	return &scoped
}

// Import runs a full or incremental import of Teams chats (and optionally channels)
// for the account identified by opts.Email. Returns a summary of the run.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (*ImportSummary, error) {
	start := time.Now()
	src, err := imp.store.GetOrCreateSourceContext(ctx, sourceTypeTeams, opts.Email)
	if err != nil {
		return nil, err
	}
	sum := &ImportSummary{SourceID: src.ID}

	// Resume from the latest checkpoint, or the last successful sync if there is
	// no checkpoint. A full sync starts fresh to re-fetch every message.
	state := NewSyncState()
	if !opts.Full {
		if prev, perr := imp.store.GetLastSuccessfulSyncContext(ctx, src.ID); perr == nil && prev != nil && prev.CursorAfter.Valid {
			if s, lerr := LoadSyncState(prev.CursorAfter.String); lerr == nil {
				state = s
			}
		}
		// A checkpoint contains the whole state of its interrupted run. Missing
		// cursors must stay missing, including after an interrupted full sync.
		// GetLatestCheckpointedSync returns the newest recoverable checkpoint
		// after the last completed run. Uncheckpointed interruptions are skipped;
		// a completion still makes every preceding checkpoint stale.
		if cp, cerr := imp.store.GetLatestCheckpointedSyncContext(ctx, src.ID); cerr == nil && cp != nil && cp.CursorBefore.Valid {
			if cpState, lerr := LoadSyncState(cp.CursorBefore.String); lerr == nil {
				state = cpState
			}
		}
	}

	syncID, err := imp.store.StartSyncContext(ctx, src.ID, "teams")
	if err != nil {
		return nil, err
	}
	imp = imp.scopedToSync(src.ID, syncID)
	defer imp.store.FailSyncOnPanic(ctx, syncID)
	defer func() {
		if err != nil {
			blob, _ := state.Marshal()
			_ = imp.store.FailSyncWithCheckpointContext(context.WithoutCancel(ctx), syncID, err.Error(), &store.Checkpoint{
				PageToken:         blob,
				MessagesProcessed: sum.MessagesProcessed,
				MessagesAdded:     sum.MessagesAdded,
				ErrorsCount:       sum.Errors,
			})
		}
	}()

	if opts.Full {
		// Preserve the empty state if the process stops before its first conversation.
		blob, _ := state.Marshal()
		if err = imp.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{PageToken: blob}); err != nil {
			return sum, err
		}
		if err = imp.store.RemoveTeamsFileLinksContext(ctx, src.ID); err != nil {
			return sum, err
		}
	}

	if imp.res.self, err = imp.client.CurrentUserID(ctx); err != nil {
		return sum, err
	}
	if err = imp.syncChats(ctx, src.ID, syncID, opts, state, sum); err != nil {
		return sum, err
	}
	if opts.IncludeChannels {
		if err = imp.syncChannels(ctx, src.ID, syncID, opts, state, sum); err != nil {
			return sum, err
		}
	}
	if err = imp.store.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		return sum, err
	}

	blob, _ := state.Marshal()
	// Errors can occur without any conversation reaching a checkpoint.
	if err = imp.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: sum.MessagesProcessed,
		MessagesAdded:     sum.MessagesAdded,
		ErrorsCount:       sum.Errors,
	}); err != nil {
		return sum, err
	}
	if err = imp.store.CompleteSyncContext(context.WithoutCancel(ctx), syncID, blob); err != nil {
		return sum, err
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

// BackfillInlineMedia re-fetches Teams hostedContents inline media for every
// already-imported message of opts.Email that has a hostedContents URL in its
// stored HTML body. Idempotent: content-addressed storage dedupes. Honors ctx
// cancellation between messages.
func (imp *Importer) BackfillInlineMedia(ctx context.Context, opts ImportOptions) (*ImportSummary, error) {
	if opts.AttachmentsDir == "" {
		return nil, errors.New("attachments dir required")
	}
	src, err := imp.store.GetOrCreateSourceContext(ctx, sourceTypeTeams, opts.Email)
	if err != nil {
		return nil, err
	}
	sum := &ImportSummary{SourceID: src.ID}
	start := time.Now()

	each := imp.store.ForEachTeamsHostedContentBody
	if opts.OnlyIncomplete {
		each = func(ctx context.Context, sourceID int64, fn func(messageID int64, bodyHTML string) error) error {
			return imp.store.ForEachTeamsIncompleteHostedContentBody(ctx, sourceID, opts.MediaPolicy, fn)
		}
	}
	resolver := newRosterResolver(imp)
	err = each(ctx, src.ID, func(messageID int64, bodyHTML string) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		itemOpts := opts
		membership, convErr := imp.store.AttachmentConversationMembershipContext(ctx, messageID)
		if convErr != nil {
			return convErr
		}
		conversation := membership.Conversation
		if !membership.RosterArchived && opts.MediaPolicy.MaxParticipants > 0 {
			// No roster was archived for this conversation — the sync could not
			// read one, or it predates the record — so the threshold has nothing
			// authoritative to evaluate until this run resolves it.
			conversation.ParticipantCount = imp.refreshMembership(ctx, messageID, opts, resolver, sum)
		}
		itemOpts.MediaConversation = conversation
		if imp.downloadInlineImages(ctx, messageID, bodyHTML, itemOpts, sum) {
			// The attachment rows are already replaced; refresh the message's
			// attachment flags even after a cancel so they match those rows.
			if err := imp.store.RecomputeMessageAttachmentStatsContext(context.WithoutCancel(ctx), messageID); err != nil {
				sum.Errors++
			}
		}
		sum.MessagesProcessed++
		if opts.Progress != nil && sum.MessagesProcessed%500 == 0 {
			opts.Progress(fmt.Sprintf("backfill: %d messages, %d images, %d errors",
				sum.MessagesProcessed, sum.InlineImagesCopied, sum.Errors))
		}
		return nil
	})
	sum.Duration = time.Since(start)
	return sum, err
}

// chatCursorOverlap widens the incremental chat window backwards before
// querying. Graph only accepts an exclusive "gt" filter on
// lastModifiedDateTime, so a message sharing the cursor's exact timestamp
// would be skipped forever; Graph timestamps are millisecond-resolution, so
// such collisions are possible. Re-reading a small overlap costs a handful of
// messages per chat and is free of side effects: persistence upserts on
// (source_id, source_message_id), and maxTime is seeded from the stored cursor
// so a re-read of older messages cannot move it backwards.
const chatCursorOverlap = time.Second

// chatQuerySince rewinds a stored chat cursor by chatCursorOverlap. An empty
// or unparseable cursor is passed through untouched, so a first sync stays
// unfiltered and a malformed cursor degrades to the previous behavior rather
// than dropping the filter entirely.
func chatQuerySince(cursor string) string {
	if cursor == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, cursor)
	if err != nil {
		return cursor
	}
	return t.Add(-chatCursorOverlap).Format(time.RFC3339Nano)
}

func (imp *Importer) syncChats(ctx context.Context, sourceID, syncID int64, opts ImportOptions, state *SyncState, sum *ImportSummary) error {
	recordFailure := func(ch Chat, phase string, readErr error, prefix string, earlierSaved bool) error {
		message, err := imp.recordChatReadError(ctx, syncID, ch, opts.Email, phase, readErr, earlierSaved)
		if err != nil {
			return err
		}
		sum.Errors++
		if opts.Progress != nil {
			opts.Progress(prefix + message)
		}
		return nil
	}
	chats, err := imp.client.ListChats(ctx)
	if err != nil {
		return err
	}
	selfChat, selfMembers, selfRosterErr, err := imp.selfChat(ctx, opts.Email)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		if err := recordFailure(Chat{ID: SelfChatID, ChatType: "oneOnOne"}, "fetch", err, "", false); err != nil {
			return err
		}
	}
	chats = append(chats, selfChat...)
	total := len(chats)
	for idx, ch := range chats {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, ch.ID, conversationType(ch.ChatType), ch.Topic)
		if err != nil {
			return err
		}
		if ch.OnlineInfo != nil && ch.OnlineInfo.JoinWebURL != "" {
			if err := imp.store.SetConversationJoinURLContext(ctx, convID, ch.OnlineInfo.JoinWebURL); err != nil {
				return fmt.Errorf("record chat %s join url: %w", ch.ID, err)
			}
		}
		// Resolve chat members once for this chat.
		// Member fetch failure is non-fatal; we proceed with empty toRecips
		// rather than aborting the chat import.
		members, merr := imp.chatMembers(ctx, ch.ID, selfMembers, selfRosterErr)
		// Only the roster's size and read outcome matter to media policy; the
		// members are resolved below, where their display names are kept too.
		roster := &memberRoster{memberCount: len(members), err: merr}
		if err := imp.recordRosterOutcome(ctx, convID, roster); err != nil {
			return fmt.Errorf("record chat %s roster: %w", ch.ID, err)
		}
		if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
			return err
		}
		retention, err := roomretention.Tier(ctx, imp.store, convID)
		if err != nil {
			return err
		}
		chatComplete := true
		var toRecips []recipientRef
		if merr == nil {
			toRecips = make([]recipientRef, 0, len(members))
			imp.res.noteRoster(members)
			for _, m := range members {
				pid, rerr := imp.res.resolveMember(ctx, m, convID)
				if rerr != nil || pid == 0 {
					continue
				}
				if cerr := imp.store.EnsureConversationParticipantContext(ctx, convID, pid, "member"); cerr != nil {
					sum.Errors++
				}
				toRecips = append(toRecips, recipientRef{ID: pid, Name: m.DisplayName})
			}
		} else {
			chatComplete = false
			if err := recordFailure(ch, "members", merr, "", false); err != nil {
				return err
			}
		}
		chatOpts := opts
		chatOpts.MediaConversation = attachmentpolicy.Conversation{
			Type:             conversationType(ch.ChatType),
			ParticipantCount: roster.policyCount(opts.MediaPolicy),
		}

		if ch.Topic == "" && merr == nil {
			if title := chatMemberTitle(members, imp.res.self); title != "" {
				if err := imp.store.SetConversationTitle(ctx, sourceID, convID, title); err != nil {
					return fmt.Errorf("name chat %s: %w", ch.ID, err)
				}
			}
		}
		if retention == conversationpolicy.Skip {
			continue
		}
		since := state.ChatCursor(ch.ID)
		msgs, pageTruncated, fetchErr := imp.client.ListChatMessages(ctx, ch.ID, chatQuerySince(since), opts.Limit)
		if fetchErr != nil {
			chatComplete = false
			if len(msgs) == 0 {
				prefix := fmt.Sprintf("chat %d/%d: stopped after %s, ", idx+1, total, messageCount(0))
				if err := recordFailure(ch, "fetch", fetchErr, prefix, false); err != nil {
					return err
				}
				continue
			}
		}
		var maxTime time.Time
		if since != "" {
			maxTime, _ = time.Parse(time.RFC3339Nano, since)
		}

		drop, err := imp.droppedMessages(ctx, retention, sourceID, convID, msgs, func(id string) string { return chatSourceMessageID(ch.ID, id) })
		if err != nil {
			return err
		}
		var convCount int
		var persistedIDs []int64
		for i := range msgs {
			if opts.Limit > 0 && convCount >= opts.Limit {
				break
			}
			gm := &msgs[i]
			if drop[gm.ID] {
				if gm.LastModifiedDateTime.After(maxTime) {
					maxTime = gm.LastModifiedDateTime.UTC()
				}
				continue
			}
			messageID, added, perr := imp.persistMessage(ctx, convID, sourceID, chatSourceMessageID(ch.ID, gm.ID), gm, chatOpts, sum, toRecips)
			if added {
				sum.MessagesAdded++
			}
			if errors.Is(perr, errDeletionUnsaved) {
				chatComplete = false
			} else if perr != nil {
				return perr
			}
			if messageID != 0 {
				persistedIDs = append(persistedIDs, messageID)
			}
			if ch.ChatType == "meeting" {
				if err := imp.persistCall(ctx, sourceID, convID, opts, ch, gm, messageID, sum, &chatComplete); err != nil {
					return fmt.Errorf("archive chat %s call: %w", ch.ID, err)
				}
			}
			sum.MessagesProcessed++
			convCount++
			// Track the latest lastModifiedDateTime across persisted messages using
			// time.Time comparison to avoid any lexicographic-width hazard with
			// variable-precision fractional seconds.
			if t := gm.LastModifiedDateTime.UTC(); t.After(maxTime) {
				maxTime = t
			}
		}
		// A canceled auxiliary write only counts as an item error, so stop
		// before the cursor moves past the message that missed it.
		if err := ctx.Err(); err != nil {
			return err
		}
		if fetchErr != nil {
			prefix := fmt.Sprintf("chat %d/%d: stopped after %s, ", idx+1, total, messageCount(convCount))
			if err := recordFailure(ch, "fetch", fetchErr, prefix, convCount > 0); err != nil {
				return err
			}
		}
		// Resolve direct replies after every fetched parent has been persisted;
		// Graph may return the child first.
		for i := range msgs {
			if !drop[msgs[i].ID] && msgs[i].ReplyToID != "" {
				if err := imp.store.SetReplyToContext(ctx, sourceID, chatSourceMessageID(ch.ID, msgs[i].ID), chatSourceMessageID(ch.ID, msgs[i].ReplyToID)); err != nil {
					return err
				}
			}
		}
		if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
			return err
		}
		full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
		if err != nil {
			return err
		}
		if retention != conversationpolicy.Full && full && merr == nil {
			imp.resolveRosterMembers(ctx, convID, members)
		}
		if chatComplete && !pageTruncated && !maxTime.IsZero() {
			state.SetChatCursor(ch.ID, maxTime.Format(time.RFC3339Nano))
		}
		imp.enqueueEmbeddings(ctx, opts, sum, persistedIDs)
		sum.ChatsProcessed++

		// Emit per-conversation progress (1-based index).
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("chat %d/%d (%s): %d messages", idx+1, total, conversationType(ch.ChatType), convCount))
		}

		// Flush checkpoint so an interrupted run can resume from this point.
		if blob, merr := state.Marshal(); merr == nil {
			_ = imp.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{
				PageToken:         blob,
				MessagesProcessed: sum.MessagesProcessed,
				MessagesAdded:     sum.MessagesAdded,
				ErrorsCount:       sum.Errors,
			})
		}
	}
	return nil
}

// The address used to sign in can be an alias of the roster address.
func chatMemberTitle(members []ChatMember, self string) string {
	var names []string
	for _, m := range members {
		if m.UserID == self {
			continue
		}
		if name := strings.TrimSpace(m.DisplayName); name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func chatLabel(ch Chat) string {
	if topic := strings.TrimSpace(textutil.SanitizeTerminal(ch.Topic)); topic != "" && ch.ID != SelfChatID {
		return topic
	}
	chatType := strings.ReplaceAll(conversationType(ch.ChatType), "_", " ")
	if ch.ChatType == "meeting" {
		chatType = "meeting"
	}
	return chatType + " " + textutil.SanitizeTerminal(ch.ID)
}

func (imp *Importer) recordChatReadError(ctx context.Context, syncID int64, ch Chat, email, phase string, readErr error, earlierSaved bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	object := "this chat"
	if phase == "members" {
		object = "this chat's member list"
	}
	kind := "teams_chat_read_error"
	message := fmt.Sprintf("%s: couldn't read %s. The next sync retries it.", chatLabel(ch), object)
	var tokenErr *oauth2.RetrieveError
	if errors.Is(readErr, msgraph.ErrForbidden) {
		kind = "teams_chat_forbidden"
		message = fmt.Sprintf("%s: MsgVault isn't allowed to read %s. Check the connected account is still in it and has chat access, run msgvault add-teams %s again, then sync again.", chatLabel(ch), object, textutil.SanitizeTerminal(email))
	} else if errors.Is(readErr, msgraph.ErrUnauthorized) || (errors.As(readErr, &tokenErr) && tokenErr.ErrorCode == "invalid_grant") {
		kind = "teams_chat_unauthorized"
		message = fmt.Sprintf("%s: Teams authorization failed while reading %s. Run msgvault add-teams %s again, then sync again.", chatLabel(ch), object, textutil.SanitizeTerminal(email))
	}
	if earlierSaved {
		message += " Its earlier message pages were saved."
	}
	err := imp.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: syncID, SourceMessageID: ch.ID, Phase: phase, Status: store.SyncRunItemStatusError,
		ErrorKind: kind, ErrorMessage: message,
	})
	return message, err
}

// selfChat reports the chat a user holds with themselves, which Graph does not
// list under /me/chats, together with its roster. An empty result or a 404
// means the thread is absent. Other probe errors are reported so a failed read
// cannot silently omit the chat from the archive.
//
// Graph also rejects a members read on the thread, so the roster is taken from
// a user-authored message in a bounded probe instead. System and application
// messages do not identify the chat's sole member. A user sender carries the
// same object ID a members read would have returned, preserving the participant
// cache key that sender and mention resolution read. If the probe finds no
// user, chatMembers leaves the roster unresolved so a later sync can retry it.
func (imp *Importer) selfChat(ctx context.Context, email string) ([]Chat, []ChatMember, error, error) {
	var page msgraph.ListResponse[ChatMessage]
	err := imp.client.GetJSON(ctx, "/me/chats/"+SelfChatID+"/messages?$top=50", &page)
	if errors.Is(err, msgraph.ErrNotFound) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if len(page.Value) == 0 && page.NextLink == "" {
		return nil, nil, nil, nil
	}
	members, rosterErr := imp.selfChatRoster(ctx, page, email)
	return []Chat{{ID: SelfChatID, ChatType: "oneOnOne", Topic: "Notes to self"}}, members, rosterErr, nil
}

// selfChatRoster finds the self chat's sole member in the first user-authored
// message of page, following @odata.nextLink only until one is found or 50
// messages are read. A page failure is reported as a roster failure.
func (imp *Importer) selfChatRoster(ctx context.Context, page msgraph.ListResponse[ChatMessage], email string) ([]ChatMember, error) {
	for seen := 0; ; {
		for _, msg := range page.Value {
			if from := msg.From; from != nil && from.User != nil && from.User.ID != "" {
				return []ChatMember{{UserID: from.User.ID, DisplayName: from.User.DisplayName, Email: email}}, nil
			}
		}
		seen += len(page.Value)
		next := page.NextLink
		page = msgraph.ListResponse[ChatMessage]{}
		if seen >= 50 || next == "" {
			return nil, nil
		}
		if err := imp.client.GetJSON(ctx, next, &page); err != nil {
			return nil, err
		}
	}
}

// chatMembers reads a chat's roster, using the roster selfChat already resolved
// for the self chat. A roster reported as unreadable would archive the chat
// with unknown membership and fail media policy closed against it.
func (imp *Importer) chatMembers(ctx context.Context, chatID string, self []ChatMember, selfErr error) ([]ChatMember, error) {
	if chatID == SelfChatID {
		if selfErr != nil {
			return nil, selfErr
		}
		if len(self) == 0 {
			return nil, errors.New("self-chat probe found no user identity")
		}
		return self, nil
	}
	return imp.client.ListChatMembers(ctx, chatID)
}

func (imp *Importer) syncChannels(ctx context.Context, sourceID, syncID int64, opts ImportOptions, state *SyncState, sum *ImportSummary) error {
	teams, err := imp.client.ListJoinedTeams(ctx)
	if err != nil {
		return err
	}
	for _, team := range teams {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		channels, cerr := imp.client.ListChannels(ctx, team.ID)
		if cerr != nil {
			sum.Errors++
			continue
		}
		// Standard channels inherit the team roster, so fetch it once per
		// team — lazily, since a team of only private channels never needs it —
		// and mirror it onto every channel conversation the way chats persist
		// their members. Media policy needs the count, and backfill/purge read
		// it back from the archived participant rows.
		var teamMembers *memberRoster
		teamRoster := func() *memberRoster {
			if teamMembers == nil {
				teamMembers = imp.resolveTeamRoster(ctx, team.ID)
				if teamMembers.err != nil && opts.MediaPolicy.MaxParticipants > 0 {
					// The roster is unknown, so the threshold cannot be
					// evaluated. Count the failure and fail closed below rather
					// than treat an unreadable team as a small one.
					sum.Errors++
				}
			}
			return teamMembers
		}
		for _, ch := range channels {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Private and shared channels are governed by their own membership,
			// which can be far smaller — or larger — than the team's, so the
			// team roster is fetched only for channels that inherit it.
			var roster *memberRoster
			if channelHasOwnRoster(ch.MembershipType) {
				roster = imp.resolveChannelRoster(ctx, team.ID, ch.ID)
				if roster.err != nil && opts.MediaPolicy.MaxParticipants > 0 {
					sum.Errors++
				}
			} else {
				roster = teamRoster()
			}
			key := team.ID + "/" + ch.ID
			title := team.DisplayName + " / " + ch.DisplayName
			convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, key, conversationTypeChannel, title)
			if err != nil {
				return err
			}
			if err := imp.recordRosterOutcome(ctx, convID, roster); err != nil {
				return fmt.Errorf("record channel roster: %w", err)
			}
			if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
				return err
			}
			retention, err := roomretention.Tier(ctx, imp.store, convID)
			if err != nil {
				return err
			}
			for _, pid := range imp.resolveRosterMembers(ctx, convID, roster.members) {
				if cerr := imp.store.EnsureConversationParticipantContext(ctx, convID, pid, "member"); cerr != nil {
					sum.Errors++
				}
			}

			if retention == conversationpolicy.Skip {
				continue
			}
			prevDelta := state.ChannelDelta(key)
			var newDelta string
			channelComplete := true
			channelTruncated := false
			snapshotComplete := false

			// Phase 0: collect all messages for this channel into a single slice,
			// deduped by ID. This ensures that when we link replies in phase 2,
			// the parent is already persisted regardless of page order.
			seen := make(map[string]int)
			var collected []ChatMessage

			addMsg := func(gm ChatMessage) {
				if idx, dup := seen[gm.ID]; dup {
					collected[idx] = gm
					return
				}
				if opts.Limit > 0 && len(collected) >= opts.Limit {
					channelTruncated = true
					return
				}
				seen[gm.ID] = len(collected)
				collected = append(collected, gm)
			}
			remainingLimit := func() int {
				if opts.Limit <= 0 {
					return 0
				}
				remaining := opts.Limit - len(collected)
				if remaining < 0 {
					return 0
				}
				return remaining
			}

			fullRead := prevDelta == ""
			if !fullRead {
				deltaMessages, dl, deltaTruncated, derr := imp.client.ChannelMessagesDelta(ctx, team.ID, ch.ID, prevDelta, remainingLimit())
				if derr != nil {
					if !errors.Is(derr, msgraph.ErrGone) {
						if err := imp.recordChannelError(ctx, syncID, key, title, "read delta", graphErrorReason(derr), opts.Progress, sum); err != nil {
							return err
						}
						continue
					}
					fullRead = true
				} else {
					channelTruncated = deltaTruncated
					for i := range deltaMessages {
						addMsg(deltaMessages[i])
					}
					if !channelTruncated {
						newDelta = dl
					}
				}
			}
			var replyErr error
			readReplies := func(root ChatMessage, collect bool) (time.Time, bool) {
				latest := root.LastModifiedDateTime
				replyLimit := remainingLimit()
				if opts.Limit > 0 && replyLimit == 0 {
					channelTruncated = true
					return latest, false
				}
				replies, truncated, err := imp.client.ListReplies(ctx, team.ID, ch.ID, root.ID, replyLimit)
				if err != nil {
					if replyErr == nil {
						replyErr = graphErrorReason(err)
					}
					return latest, false
				}
				channelTruncated = channelTruncated || truncated
				for _, reply := range replies {
					if reply.LastModifiedDateTime.After(latest) {
						latest = reply.LastModifiedDateTime
					}
					if collect {
						addMsg(reply)
					}
				}
				return latest, !truncated
			}

			// Sample activity before listing threads. Replies arriving during paging
			// can move a thread onto a page we've already read.
			var nextActivity time.Time
			if opts.Limit <= 0 {
				err := imp.client.walkChannelThreads(ctx, team.ID, ch.ID, func(root ChatMessage) bool {
					nextActivity, _ = readReplies(root, false)
					return false
				})
				if err != nil {
					replyErr = graphErrorReason(err)
				}
			}
			if fullRead {
				roots, rootsTruncated, lerr := imp.client.ListChannelMessages(ctx, team.ID, ch.ID, remainingLimit())
				if lerr != nil {
					if err := imp.recordChannelError(ctx, syncID, key, title, "read messages", graphErrorReason(lerr), opts.Progress, sum); err != nil {
						return err
					}
					continue
				}
				channelTruncated = channelTruncated || rootsTruncated
				for i := range roots {
					addMsg(roots[i])
					if _, ok := readReplies(roots[i], true); !ok {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						channelComplete = false
					}
				}
				if channelComplete && !channelTruncated {
					primeMessages, dl, primeTruncated, perr := imp.client.ChannelMessagesDelta(ctx, team.ID, ch.ID, "", remainingLimit())
					if perr != nil {
						if err := imp.recordChannelError(ctx, syncID, key, title, "prime delta", graphErrorReason(perr), opts.Progress, sum); err != nil {
							return err
						}
					} else {
						channelTruncated = channelTruncated || primeTruncated
						for i := range primeMessages {
							gm := primeMessages[i]
							_, hadRoot := seen[gm.ID]
							addMsg(gm)
							if !hadRoot && gm.ReplyToID == "" {
								if _, ok := readReplies(gm, true); !ok {
									if ctx.Err() != nil {
										return ctx.Err()
									}
									channelComplete = false
								}
							}
						}
						if channelComplete && !channelTruncated && dl != "" {
							newDelta = dl
							snapshotComplete = true
						}
					}
				}
			} else if opts.Limit <= 0 {
				since, _ := time.Parse(time.RFC3339Nano, state.ChannelReplyCursor(key))
				var roots []ChatMessage
				var ids []string
				err := imp.client.walkChannelThreads(ctx, team.ID, ch.ID, func(root ChatMessage) bool {
					if _, exists := seen[root.ID]; !exists {
						roots = append(roots, root)
						ids = append(ids, channelSourceMessageID(team.ID, ch.ID, root.ID))
					}
					latest, ok := readReplies(root, true)
					return ctx.Err() == nil && (!ok || !latest.Before(since))
				})
				if err != nil {
					replyErr = graphErrorReason(err)
				}
				// The listing can lag behind delta edits. Only backfill missing posts.
				archived, err := imp.store.MessageExistsBatchContext(ctx, sourceID, ids)
				if err != nil {
					return err
				}
				for i, id := range ids {
					if _, exists := archived[id]; !exists {
						addMsg(roots[i])
					}
				}
			}
			if replyErr != nil {
				if err := imp.recordChannelError(ctx, syncID, key, title, "read replies", replyErr, opts.Progress, sum); err != nil {
					return err
				}
			}

			// Phase 1: persist collected messages, respecting the per-conversation
			// limit. Track messages with ReplyToID for the linking phase.
			drop, err := imp.droppedMessages(ctx, retention, sourceID, convID, collected, func(id string) string { return channelSourceMessageID(team.ID, ch.ID, id) })
			if err != nil {
				return err
			}
			var toLink []ChatMessage
			convCount := 0
			var persistedIDs []int64
			channelOpts := opts
			channelOpts.MediaConversation = attachmentpolicy.Conversation{
				Type:             conversationTypeChannel,
				ParticipantCount: roster.policyCount(opts.MediaPolicy),
			}
			for i := range collected {
				if opts.Limit > 0 && convCount >= opts.Limit {
					break
				}
				gm := &collected[i]
				if drop[gm.ID] {
					continue
				}
				messageID, added, perr := imp.persistMessage(ctx, convID, sourceID, channelSourceMessageID(team.ID, ch.ID, gm.ID), gm, channelOpts, sum, nil)
				if added {
					sum.MessagesAdded++
				}
				if errors.Is(perr, errDeletionUnsaved) {
					channelComplete = false
				} else if perr != nil {
					return perr
				}
				if messageID != 0 {
					persistedIDs = append(persistedIDs, messageID)
				}
				sum.MessagesProcessed++
				convCount++
				if gm.ReplyToID != "" {
					toLink = append(toLink, *gm)
				}
			}

			// Phase 2: link replies to their parents. All persisted messages are
			// now in the store, so SetReplyTo will always find the parent regardless
			// of the order they appeared in the collected batch.
			linkFailed := false
			for i := range toLink {
				if serr := imp.store.SetReplyToContext(ctx, sourceID,
					channelSourceMessageID(team.ID, ch.ID, toLink[i].ID),
					channelSourceMessageID(team.ID, ch.ID, toLink[i].ReplyToID)); serr != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					linkFailed = true
				}
			}
			if linkFailed {
				newDelta = ""
				if err := imp.recordChannelError(ctx, syncID, key, title, "link reply", errors.New("database could not save the link to the parent message"), opts.Progress, sum); err != nil {
					return err
				}
			}
			if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, time.Now()); err != nil {
				return err
			}
			full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
			if err != nil {
				return err
			}
			if retention != conversationpolicy.Full && full && roster.err == nil {
				imp.resolveRosterMembers(ctx, convID, roster.members)
			}

			// A canceled auxiliary write only counts as an
			// item error. Stop before the delta advances: a checkpoint past
			// those messages would never re-collect them.
			if err := ctx.Err(); err != nil {
				return err
			}
			if snapshotComplete && channelComplete {
				present := make(map[string]struct{}, len(collected))
				for _, gm := range collected {
					if gm.DeletedDateTime == nil {
						present[channelSourceMessageID(team.ID, ch.ID, gm.ID)] = struct{}{}
					}
				}
				if _, err := imp.store.ReconcileConversationMessageSnapshot(ctx, sourceID, convID, present); err != nil {
					newDelta = ""
					if err := imp.recordChannelError(ctx, syncID, key, title, "reconcile messages", err, opts.Progress, sum); err != nil {
						return err
					}
				}
			}
			if channelComplete && newDelta != "" {
				state.SetChannelDelta(key, newDelta)
				if replyErr == nil && !nextActivity.IsZero() {
					state.SetChannelReplyCursor(key, nextActivity.Format(time.RFC3339Nano))
				}
			}
			imp.enqueueEmbeddings(ctx, opts, sum, persistedIDs)
			sum.ChannelsProcessed++

			// Emit per-conversation progress.
			if opts.Progress != nil {
				opts.Progress(fmt.Sprintf("channel %s: %d messages", team.DisplayName+" / "+ch.DisplayName, convCount))
			}

			// Flush checkpoint so an interrupted run can resume from this point.
			if blob, merr := state.Marshal(); merr == nil {
				_ = imp.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{
					PageToken:         blob,
					MessagesProcessed: sum.MessagesProcessed,
					MessagesAdded:     sum.MessagesAdded,
					ErrorsCount:       sum.Errors,
				})
			}
		}
	}
	return nil
}

// graphErrorReason keeps only Graph's fixed error text; the raw error carries
// the request URL (including paging or delta tokens) and response body.
func graphErrorReason(err error) error {
	for _, known := range []error{
		msgraph.ErrUnauthorized,
		msgraph.ErrForbidden,
		msgraph.ErrNotFound,
		msgraph.ErrGone,
		msgraph.ErrTooLarge,
	} {
		if errors.Is(err, known) {
			return known
		}
	}
	if status, ok := errors.AsType[*msgraph.StatusError](err); ok {
		return status
	}
	if throttled, ok := errors.AsType[*msgraph.ThrottledError](err); ok {
		return throttled
	}
	return errors.New("graph request failed")
}

func (imp *Importer) recordChannelError(ctx context.Context, syncID int64, key, title, phase string, cause error, progress func(string), sum *ImportSummary) error {
	sum.Errors++
	message := fmt.Sprintf("channel %s: %s: %v", title, phase, cause)
	if progress != nil {
		progress(message)
	}
	return imp.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: syncID, SourceMessageID: key, Phase: phase,
		Status: store.SyncRunItemStatusError, ErrorKind: "channel_sync_error", ErrorMessage: message,
	})
}

// memberRoster retains Graph membership for replay at each concrete conversation.
// Its raw count determines policy before rich participant resolution. A non-nil err means the roster could not be read,
// which callers must treat as unknown membership rather than as an empty one.
type memberRoster struct {
	members     []ChatMember
	memberCount int
	err         error
}

// policyCount is the participant count media policy evaluates this roster
// against. A roster that could not be read must not pass as a conversation
// under the threshold, so it fails closed while a limit is configured; the
// skips that follow are retryable once the roster becomes readable.
func (r *memberRoster) policyCount(policy attachmentpolicy.Policy) int {
	if r.err != nil && policy.MaxParticipants > 0 {
		return policy.MaxParticipants + 1
	}
	return r.memberCount
}

// recordRosterOutcome archives the membership that later runs evaluate media
// policy against: the exact size of a roster that was read, or an explicit
// unknown marker when it could not be. Backfill and purge read this record
// rather than the archived participant rows, which accumulate every member
// ever seen and therefore never shrink when someone leaves.
// recordRosterOutcome persists the roster size the policy refresh reads next.
// A failed write would leave that refresh on stale membership, so callers stop
// instead of classifying the room from it.
func (imp *Importer) recordRosterOutcome(ctx context.Context, convID int64, roster *memberRoster) error {
	if roster.err != nil {
		return imp.store.MarkConversationMemberCountUnknownContext(ctx, convID)
	}
	return imp.store.SetConversationMemberCountContext(ctx, convID, roster.memberCount)
}

// channelHasOwnRoster reports whether a channel's membership is separate from
// its team's. Standard channels inherit the team roster; private and shared
// channels have their own.
func channelHasOwnRoster(membershipType string) bool {
	switch strings.ToLower(membershipType) {
	case "private", "shared":
		return true
	default:
		return false
	}
}

// resolveTeamRoster fetches a team's members without originless identity writes.
func (imp *Importer) resolveTeamRoster(ctx context.Context, teamID string) *memberRoster {
	members, err := imp.client.ListTeamMembers(ctx, teamID)
	if err != nil {
		return &memberRoster{err: err}
	}
	return &memberRoster{members: members, memberCount: len(members)}
}

// resolveChannelRoster fetches the members of a private or shared channel.
func (imp *Importer) resolveChannelRoster(ctx context.Context, teamID, channelID string) *memberRoster {
	members, err := imp.client.ListChannelMembers(ctx, teamID, channelID)
	if err != nil {
		return &memberRoster{err: err}
	}
	return &memberRoster{members: members, memberCount: len(members)}
}

// resolveChatRoster fetches a chat's members.
func (imp *Importer) resolveChatRoster(ctx context.Context, chatID string) *memberRoster {
	members, err := imp.client.ListChatMembers(ctx, chatID)
	if err != nil {
		return &memberRoster{err: err}
	}
	return &memberRoster{members: members, memberCount: len(members)}
}

func (imp *Importer) resolveRosterMembers(ctx context.Context, convID int64, members []ChatMember) []int64 {
	ids := make([]int64, 0, len(members))
	imp.res.noteRoster(members)
	for _, m := range members {
		pid, rerr := imp.res.resolveMember(ctx, m, convID)
		if rerr != nil || pid == 0 {
			continue
		}
		ids = append(ids, pid)
	}
	return ids
}

// teamChannels is one team's channel list, which decides whether a channel is
// governed by its own roster or by the team's.
type teamChannels struct {
	membershipTypes map[string]string
	err             error
}

// rosterResolver memoizes the Graph reads a media backfill needs to re-resolve
// channel membership: each team's channel list, and each roster it then fetches
// (keyed by team ID, or by "<teamID>/<channelID>" for private and shared
// channels). Every failure is counted once, when it is first observed.
type rosterResolver struct {
	imp      *Importer
	channels map[string]*teamChannels
	rosters  map[string]*memberRoster
}

func newRosterResolver(imp *Importer) *rosterResolver {
	return &rosterResolver{
		imp:      imp,
		channels: map[string]*teamChannels{},
		rosters:  map[string]*memberRoster{},
	}
}

// forConversation returns the roster governing one archived conversation:
// a chat's own members, or — for a "<teamID>/<channelID>" key — whichever of
// the channel's or its team's roster governs it.
func (r *rosterResolver) forConversation(
	ctx context.Context, ref store.MessageConversationRef, sum *ImportSummary,
) *memberRoster {
	if ref.Type != conversationTypeChannel {
		return r.cached("chat/"+ref.SourceConversationID, sum, func() *memberRoster {
			return r.imp.resolveChatRoster(ctx, ref.SourceConversationID)
		})
	}
	teamID, channelID, ok := strings.Cut(ref.SourceConversationID, "/")
	if !ok || teamID == "" || channelID == "" {
		// Not a "<teamID>/<channelID>" key, so there is no roster to fetch.
		return &memberRoster{err: fmt.Errorf(
			"channel conversation %q carries no team/channel key", ref.SourceConversationID)}
	}
	return r.forChannel(ctx, teamID, channelID, sum)
}

// forChannel returns the roster governing one channel.
func (r *rosterResolver) forChannel(ctx context.Context, teamID, channelID string, sum *ImportSummary) *memberRoster {
	channels, cached := r.channels[teamID]
	if !cached {
		channels = r.imp.listTeamChannels(ctx, teamID)
		r.channels[teamID] = channels
		if channels.err != nil {
			sum.Errors++
		}
	}
	if channels.err != nil {
		// Without the channel list there is no way to tell which roster
		// governs this channel, so membership stays unknown.
		return &memberRoster{err: channels.err}
	}
	membershipType, listed := channels.membershipTypes[channelID]
	if !listed {
		// The channel is no longer visible in Graph. A shared channel can hold
		// members the team does not, so the team roster is not a safe stand-in.
		return &memberRoster{err: fmt.Errorf("channel %s is not listed in team %s", channelID, teamID)}
	}
	if channelHasOwnRoster(membershipType) {
		return r.cached(teamID+"/"+channelID, sum, func() *memberRoster {
			return r.imp.resolveChannelRoster(ctx, teamID, channelID)
		})
	}
	return r.cached(teamID, sum, func() *memberRoster {
		return r.imp.resolveTeamRoster(ctx, teamID)
	})
}

func (r *rosterResolver) cached(key string, sum *ImportSummary, resolve func() *memberRoster) *memberRoster {
	if roster, ok := r.rosters[key]; ok {
		return roster
	}
	roster := resolve()
	r.rosters[key] = roster
	if roster.err != nil {
		sum.Errors++
	}
	return roster
}

// listTeamChannels reads a team's channels and indexes their membership types.
func (imp *Importer) listTeamChannels(ctx context.Context, teamID string) *teamChannels {
	channels, err := imp.client.ListChannels(ctx, teamID)
	if err != nil {
		return &teamChannels{err: err}
	}
	membershipTypes := make(map[string]string, len(channels))
	for _, ch := range channels {
		membershipTypes[ch.ID] = ch.MembershipType
	}
	return &teamChannels{membershipTypes: membershipTypes}
}

// refreshMembership re-resolves the roster of a conversation whose membership
// sync could not archive, and returns the participant count to evaluate media
// policy against. Sync fails closed on an unreadable roster using a count that
// only lives in memory, so the conversation is archived without one; read back
// as-is, the participant rows — which hold senders and every member ever seen —
// would relax the participant threshold and admit exactly the media it
// excluded. A roster that is still unreadable fails closed the same way sync
// does, and either outcome is archived so the next run starts from it.
func (imp *Importer) refreshMembership(
	ctx context.Context, messageID int64, opts ImportOptions,
	resolver *rosterResolver, sum *ImportSummary,
) int {
	unknownMembership := opts.MediaPolicy.MaxParticipants + 1
	ref, err := imp.store.MessageConversation(ctx, messageID)
	if err != nil {
		sum.Errors++
		return unknownMembership
	}
	roster := resolver.forConversation(ctx, ref, sum)
	if roster.err == nil && imp.res.self == "" {
		// The members cannot be told apart without knowing the user.
		if imp.res.self, err = imp.client.CurrentUserID(ctx); err != nil {
			sum.Errors++
			roster = &memberRoster{err: err}
		}
	}
	if err := imp.recordRosterOutcome(ctx, ref.ConversationID, roster); err != nil {
		sum.Errors++
		return unknownMembership
	}
	if roster.err != nil {
		return unknownMembership
	}
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{ref.ConversationID}, time.Now()); err != nil {
		sum.Errors++
		return unknownMembership
	}
	for _, pid := range imp.resolveRosterMembers(ctx, ref.ConversationID, roster.members) {
		if cerr := imp.store.EnsureConversationParticipantContext(ctx, ref.ConversationID, pid, "member"); cerr != nil {
			sum.Errors++
		}
	}
	// Keep the conversation's own stats in step with the refreshed roster; the
	// archived record above is what policy evaluates.
	if rerr := imp.store.RecomputeConversationStatsForMessageContext(ctx, messageID); rerr != nil {
		sum.Errors++
	}
	return roster.memberCount
}

var errDeletionUnsaved = errors.New("teams deletion not saved")

// recordDeletionFailure counts a deletion that could not be saved and names
// the message in the run's failed items so the run reports what to retry.
// It records with context.WithoutCancel(ctx) so a canceled run still keeps
// the failed item.
func (imp *Importer) recordDeletionFailure(ctx context.Context, sum *ImportSummary, sourceMessageID string, cause error) error {
	sum.Errors++
	return imp.store.RecordSyncRunItemContext(context.WithoutCancel(ctx), store.SyncRunItem{
		SyncRunID:       imp.syncID,
		SourceMessageID: sourceMessageID,
		Phase:           "deletion",
		Status:          store.SyncRunItemStatusError,
		ErrorKind:       "teams_deletion_unsaved",
		ErrorMessage:    fmt.Sprintf("Couldn't save the deletion of Teams post %s: %v", sourceMessageID, cause),
	})
}

// persistMessage returns the internal ID and whether the message is new.
func (imp *Importer) persistMessage(ctx context.Context, convID, sourceID int64, sourceMessageID string, gm *ChatMessage, opts ImportOptions, sum *ImportSummary, toRecips []recipientRef) (int64, bool, error) {
	exists, err := imp.store.MigrateSourceMessageID(ctx, sourceID, convID, gm.ID, sourceMessageID)
	if err != nil {
		return 0, false, err
	}
	if gm.DeletedDateTime != nil {
		if err := imp.store.MarkMessageDeletedContext(ctx, sourceID, sourceMessageID); err != nil {
			if reportErr := imp.recordDeletionFailure(ctx, sum, sourceMessageID, err); reportErr != nil {
				return 0, false, fmt.Errorf("save deletion of Teams post %s: %w; record failure: %w", sourceMessageID, err, reportErr)
			}
			return 0, false, errDeletionUnsaved
		}
		return 0, false, nil
	}
	if err := imp.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, sourceMessageID); err != nil {
		return 0, false, err
	}
	msg, text, markup := mapMessage(gm, convID, sourceID, sourceMessageID)
	if gm.From != nil {
		pid, rerr := imp.res.resolve(ctx, identityOf(gm.From), convID)
		if rerr != nil {
			return 0, false, rerr
		}
		if pid != 0 {
			msg.SenderID = sql.NullInt64{Int64: pid, Valid: true}
		}
	}
	if msg.SenderID.Valid {
		if err := imp.store.EnsureConversationParticipantContext(ctx, convID, msg.SenderID.Int64, "member"); err != nil {
			sum.Errors++
		}
	}
	messageID, err := imp.store.UpsertMessageContext(ctx, &msg)
	if err != nil {
		return 0, false, err
	}
	if err := imp.store.UpsertMessageBodyContext(ctx, messageID, sql.NullString{String: text, Valid: text != ""}, markup); err != nil {
		return messageID, !exists, err
	}
	if imp.downloadInlineImages(ctx, messageID, gm.Body.Content, opts, sum) {
		// The attachment rows are already replaced; refresh the message's
		// attachment flags on every later exit, even after a cancel, so they
		// match those rows.
		defer func() {
			if err := imp.store.RecomputeMessageAttachmentStatsContext(context.WithoutCancel(ctx), messageID); err != nil {
				sum.Errors++
			}
		}()
	}
	// Archive the exact original message JSON. gm.Raw is captured verbatim at
	// decode time (ChatMessage.UnmarshalJSON), so it preserves every Graph field
	// including ones we do not model; fall back to re-marshalling only if a
	// message was constructed without going through a decode.
	raw := []byte(gm.Raw)
	if len(raw) == 0 {
		marshaled, marshalErr := json.Marshal(gm, json.Deterministic(true))
		if marshalErr != nil {
			return messageID, !exists, fmt.Errorf("marshal teams message raw archive: %w", marshalErr)
		}
		raw = marshaled
	}
	if len(raw) > 0 {
		if err := imp.store.UpsertMessageRawWithFormatContext(ctx, messageID, raw, "teams_json"); err != nil {
			return messageID, !exists, fmt.Errorf("archive teams message raw: %w", err)
		}
	}
	// LastModifiedDateTime also moves for reactions, so it can't show an edit.
	if gm.LastEditedDateTime != nil {
		if err := imp.store.SetMessageEditedContext(ctx, messageID); err != nil {
			return messageID, !exists, fmt.Errorf("mark teams message edited: %w", err)
		}
	}

	// Capture the sender participant ID for filtering "to" rows.
	senderPID := msg.SenderID.Int64 // 0 if not set
	var fromIDs []int64
	var fromNames []string
	if msg.SenderID.Valid {
		fromIDs = append(fromIDs, msg.SenderID.Int64)
		if id := identityOf(gm.From); id != nil {
			fromNames = append(fromNames, id.DisplayName)
		} else {
			fromNames = append(fromNames, "")
		}
	}
	if err := imp.store.ReplaceMessageRecipientsContext(ctx, messageID, "from", fromIDs, fromNames); err != nil {
		sum.Errors++
	}

	// Write "to" rows (all members except the sender). nil means member lookup
	// failed and the importer should preserve prior rows; empty means known empty.
	if toRecips != nil {
		var toIDs []int64
		var toNames []string
		for _, r := range toRecips {
			// Resolving the sender can merge a roster member into another
			// participant after the roster was read.
			id := imp.res.currentID(r.ID)
			if id == 0 || id == senderPID {
				continue
			}
			toIDs = append(toIDs, id)
			toNames = append(toNames, r.Name)
		}
		toIDs, toNames = dedupRecipients(toIDs, toNames)
		if err := imp.store.ReplaceMessageRecipientsContext(ctx, messageID, "to", toIDs, toNames); err != nil {
			sum.Errors++
		}
	}
	// The search entry reads the sender and recipients stored above.
	if err := imp.store.IndexStoredMessageContext(ctx, messageID); err != nil {
		sum.Errors++
	}

	// Write "mention" rows.
	var mentionIDs []int64
	var mentionNames []string
	for i := range gm.Mentions {
		m := &gm.Mentions[i]
		if m.Mentioned == nil {
			continue
		}
		id := identityOf(m.Mentioned)
		if id == nil {
			continue
		}
		pid, rerr := imp.res.resolve(ctx, id, convID)
		if rerr != nil || pid == 0 {
			continue
		}
		mentionIDs = append(mentionIDs, pid)
		mentionNames = append(mentionNames, id.DisplayName)
	}
	// A later mention can merge an earlier one into another participant.
	for i, pid := range mentionIDs {
		mentionIDs[i] = imp.res.currentID(pid)
	}
	mentionIDs, mentionNames = dedupRecipients(mentionIDs, mentionNames)
	if err := imp.store.ReplaceMessageRecipientsContext(ctx, messageID, "mention", mentionIDs, mentionNames); err != nil {
		sum.Errors++
	}

	reactions := make([]store.ReactionRef, 0, len(gm.Reactions))
	for _, rc := range gm.Reactions {
		pid, _ := imp.res.resolve(ctx, identityOf(rc.User), convID)
		if pid != 0 {
			reactions = append(reactions, store.ReactionRef{
				ParticipantID: pid,
				Type:          rc.ReactionType,
				Value:         rc.ReactionType,
				CreatedAt:     rc.CreatedDateTime,
			})
		}
	}
	for i := range reactions {
		reactions[i].ParticipantID = imp.res.currentID(reactions[i].ParticipantID)
	}
	if err := imp.store.ReplaceReactionsContext(ctx, messageID, reactions); err != nil {
		sum.Errors++
	} else {
		sum.ReactionsAdded += int64(len(reactions))
	}

	var linkAttachments []store.AttachmentRef
	// Store the call-recording link (systemEventMessage eventDetail) as an attachment.
	if recURL, recName, ok := gm.callRecording(); ok {
		linkAttachments = append(linkAttachments, store.AttachmentRef{
			Filename:           recName,
			StoragePath:        recURL,
			SourceAttachmentID: "teams:recording:" + recURL,
		})
	}
	// Store attachment[] refs (reference/file/card) that carry a content URL.
	for _, att := range gm.Attachments {
		// Senders choose this value. Anything but a web link would look like the
		// path of an archived file.
		if !ledger.IsURLStoragePath(att.ContentURL) {
			continue
		}
		attachmentID := att.ID
		if attachmentID == "" {
			attachmentID = att.ContentURL
		}
		linkAttachments = append(linkAttachments, store.AttachmentRef{
			Filename:           att.Name,
			MimeType:           att.ContentType,
			StoragePath:        att.ContentURL,
			SourceAttachmentID: "teams:link:" + attachmentID,
		})
	}
	if err := imp.store.ReplaceMessageLinkAttachments(messageID, linkAttachments); err != nil {
		sum.Errors++
	} else {
		sum.AttachmentsFound += int64(len(linkAttachments))
	}
	return messageID, !exists, nil
}

func (imp *Importer) enqueueEmbeddings(ctx context.Context, opts ImportOptions, sum *ImportSummary, messageIDs []int64) {
	if opts.EmbedEnqueuer == nil || len(messageIDs) == 0 {
		return
	}
	if err := opts.EmbedEnqueuer.EnqueueMessages(ctx, messageIDs); err != nil {
		sum.Errors++
	}
}

// dedupRecipients removes duplicate participant IDs from ids/names slices,
// preserving first-seen order and skipping zero IDs. ids and names must be
// the same length.
func dedupRecipients(ids []int64, names []string) ([]int64, []string) {
	seen := make(map[int64]struct{}, len(ids))
	outIDs := make([]int64, 0, len(ids))
	outNames := make([]string, 0, len(ids))
	for i, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		outIDs = append(outIDs, id)
		n := ""
		if i < len(names) {
			n = names[i]
		}
		outNames = append(outNames, n)
	}
	return outIDs, outNames
}

// hostedRe matches absolute hostedContents $value URLs embedded in Teams HTML bodies.
var hostedRe = regexp.MustCompile(`https?://[^"'\s)]+/hostedContents/[^"'\s)]+/\$value`)

// hostedPathRe matches the Graph path of one inline image, with or without the
// version segment. Message text is written by other people, so nothing else may
// be requested with the account's token.
var hostedPathRe = regexp.MustCompile(`^(/v1\.0)?/(chats/[^/?#%]+|teams/[^/?#%]+/channels/[^/?#%]+)/messages/[^/?#%]+(/replies/[^/?#%]+)?/hostedContents/[^/?#%]+/\$value$`)

// hostedFetchPath rewrites an absolute Graph hostedContents URL to a path
// relative to baseURL, so the client fetches it against the configured host
// (production Graph or an httptest server) WITHOUT duplicating baseURL's
// version segment. The stored URLs are absolute and version-qualified
// (".../v1.0/chats/.../hostedContents/.../$value"); since the client already
// prepends baseURL (".../v1.0"), passing u.Path verbatim yields
// ".../v1.0/v1.0/..." and 404s every fetch. Returns "" if rawURL is not on
// that host. Check the path with isHostedImagePath before a request.
func hostedFetchPath(baseURL, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	b, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	if !u.IsAbs() || !strings.EqualFold(u.Scheme, b.Scheme) || !strings.EqualFold(u.Host, b.Host) {
		return ""
	}
	p := u.Path
	basePath := strings.TrimRight(b.Path, "/")
	if basePath != "" {
		if p != basePath && !strings.HasPrefix(p, basePath+"/") {
			return ""
		}
		p = strings.TrimPrefix(p, basePath)
		if p == "" {
			p = "/"
		}
	}
	if u.RawQuery != "" {
		p += "?" + u.RawQuery
	}
	return p
}

func isHostedImagePath(p string) bool {
	return hostedPathRe.MatchString(p) && path.Clean(p) == p
}

// downloadInlineImages scans bodyHTML for Graph hostedContents $value URLs and
// replaces the message's Teams-managed inline attachment rows with the current
// set. If any current hosted image cannot be fetched, existing rows are
// preserved so a transient Graph failure does not erase already-downloaded
// media.
func (imp *Importer) downloadInlineImages(ctx context.Context, messageID int64, bodyHTML string, opts ImportOptions, sum *ImportSummary) bool {
	raws := hostedRe.FindAllString(bodyHTML, -1)
	if len(raws) == 0 {
		if err := imp.store.ReplaceMessageInlineAttachments(ctx, messageID, nil, false); err != nil {
			sum.Errors++
			return false
		}
		return true
	}
	existing, err := imp.store.MessageTeamsInlineAttachments(ctx, messageID)
	if err != nil {
		sum.Errors++
		return false
	}
	policy := opts.MediaPolicy
	maxBytes := policy.MaxBytes
	if maxBytes <= 0 {
		maxBytes = attachmentpolicy.DefaultChatMaxBytes
	}
	policy.MaxBytes = maxBytes

	seen := make(map[string]struct{}, len(raws))
	refs := make([]store.AttachmentRef, 0, len(raws))
	var copied int64
	replacementComplete := true
	for _, raw := range raws {
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		// Rewrite the absolute graph.microsoft.com URL to a path relative to
		// the client's configured base URL so the request hits the correct host
		// (e.g. an httptest server in tests, or production Graph in production)
		// without duplicating the version segment.
		fetchPath := hostedFetchPath(imp.client.BaseURL(), raw)
		if fetchPath == "" {
			sum.Errors++
			replacementComplete = false
			continue
		}
		sourceAttachmentID := "teams:inline:" + fetchPath
		if previous, ok := existing[sourceAttachmentID]; ok && previous.ContentHash != "" {
			refs = append(refs, previous)
			continue
		}
		if !isHostedImagePath(fetchPath) {
			sum.Errors++
			replacementComplete = false
			continue
		}
		marker := store.AttachmentRef{
			StoragePath: raw, SourceAttachmentID: sourceAttachmentID,
			State: attachmentpolicy.StatePending,
		}
		if previous, ok := existing[sourceAttachmentID]; ok && previous.Size > marker.Size {
			marker.Size = previous.Size
		}
		if opts.AttachmentsDir == "" {
			replacementComplete = false
			refs = append(refs, marker)
			continue
		}
		if reason := policy.Evaluate(opts.MediaConversation, int64(marker.Size)); reason != "" {
			replacementComplete = false
			marker.State = attachmentpolicy.StateSkipped
			marker.SkipReason = reason
			refs = append(refs, marker)
			sum.InlineImagesSkipped++
			continue
		}
		data, derr := imp.client.GetRawLimited(ctx, fetchPath, maxBytes)
		if derr != nil || len(data) == 0 {
			replacementComplete = false
			if errors.Is(derr, msgraph.ErrTooLarge) {
				marker.Size = attachmentpolicy.OversizeMarkerSize(maxBytes, int64(marker.Size))
				marker.State = attachmentpolicy.StateSkipped
				marker.SkipReason = attachmentpolicy.SkipSizeCap
				sum.InlineImagesSkipped++
			} else {
				marker.State = attachmentpolicy.StateFailed
				marker.SkipReason = attachmentpolicy.SkipFetchFailure
				sum.Errors++
			}
			refs = append(refs, marker)
			continue
		}
		att := &internalmime.Attachment{
			Filename:    "",
			ContentType: "",
			Content:     data,
		}
		storagePath, serr := export.StoreAttachmentFile(opts.AttachmentsDir, att)
		if serr != nil || storagePath == "" {
			replacementComplete = false
			marker.State = attachmentpolicy.StateFailed
			marker.SkipReason = attachmentpolicy.SkipFetchFailure
			refs = append(refs, marker)
			sum.Errors++
			continue
		}
		refs = append(refs, store.AttachmentRef{
			StoragePath:        storagePath,
			ContentHash:        att.ContentHash,
			Size:               len(data),
			SourceAttachmentID: sourceAttachmentID,
			Role:               store.AttachmentRoleInline,
			RoleSource:         store.AttachmentRoleSourceImporterSemantics,
			State:              attachmentpolicy.StateStored,
		})
		copied++
	}
	if err := imp.store.ReplaceMessageInlineAttachments(ctx, messageID, refs, !replacementComplete); err != nil {
		sum.Errors++
		return false
	}
	sum.InlineImagesCopied += copied
	return true
}

// identityOf extracts the primary Identity from an IdentitySet,
// preferring the User field over Application.
func identityOf(set *IdentitySet) *Identity {
	if set == nil {
		return nil
	}
	if set.User != nil {
		return set.User
	}
	return set.Application
}

// messageCount formats n with a singular or plural noun for progress lines.
func messageCount(n int) string {
	if n == 1 {
		return "1 message"
	}
	return fmt.Sprintf("%d messages", n)
}

// Graph can return replies before their roots. Check both the batch and
// stored roots, including IDs from before room-qualified keys.
func (imp *Importer) droppedMessages(ctx context.Context, tier conversationpolicy.Tier, sourceID, room int64, msgs []ChatMessage, key func(string) string) (map[string]bool, error) {
	drop := map[string]bool{}
	if tier != conversationpolicy.Stub || len(msgs) == 0 {
		return drop, nil
	}
	owners, err := roomretention.OwnerIDs(ctx, imp.store, sourceID, "teams")
	if err != nil {
		return nil, err
	}
	owners[imp.res.self] = true
	for id := range owners {
		owners[store.NormalizeIdentifierForCompare(id)] = true
	}
	isOwner := func(id string) bool { return owners[store.NormalizeIdentifierForCompare(id)] }
	mine := func(set *IdentitySet) bool { return set != nil && set.User != nil && isOwner(set.User.ID) }
	own := map[string]bool{}
	var ids []string
	for i := range msgs {
		m := &msgs[i]
		own[m.ID] = mine(m.From)
		ids = append(ids, m.ID, key(m.ID))
		if m.ReplyToID != "" {
			ids = append(ids, m.ReplyToID, key(m.ReplyToID))
		}
	}
	stored, err := roomretention.StoredOwnership(ctx, imp.store, sourceID, room, ids, "teams", isOwner)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		m := &msgs[i]
		_, legacy := stored[m.ID]
		_, exists := stored[key(m.ID)]
		parent := m.ReplyToID
		if legacy || exists || own[m.ID] || (parent != "" && (own[parent] || stored[parent] || stored[key(parent)])) || isOwner(m.quotedUser()) ||
			slices.ContainsFunc(m.Mentions, func(mention Mention) bool { return mine(mention.Mentioned) }) {
			continue
		}
		drop[m.ID] = true
	}
	return drop, nil
}
