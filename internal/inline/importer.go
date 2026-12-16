package inline

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const (
	editRescanSpan    = 50 // One MCP page of contiguous chat IDs, including the archived head.
	editCheckInterval = 24 * time.Hour
)

type Importer struct {
	store          *store.Store
	client         Client
	mediaTransport http.RoundTripper
	now            func() time.Time
}

func NewImporter(st *store.Store, client Client) *Importer {
	return &Importer{store: st, client: client, now: time.Now}
}

type messageMetadata struct {
	ChatID              int64     `json:"chat_id"`
	ReplyToMessageID    int64     `json:"reply_to_message_id,omitempty"`
	ReferencedMessageID string    `json:"referenced_message_id,omitempty"`
	EditedAt            time.Time `json:"edited_at,omitzero"`
	Media               []Media   `json:"media,omitempty"`
	RawFormat           string    `json:"raw_format"`
	ProjectionFormat    string    `json:"projection_format"`
}

// validateOptions also returns the discovered catalog by chat ID; an explicit
// chat selection skips discovery and returns none.
func (imp *Importer) validateOptions(ctx context.Context, opts ImportOptions) (ImportOptions, map[int64]Conversation, error) {
	if imp.store == nil || imp.client == nil {
		return opts, nil, errors.New("inline importer requires a store and client")
	}
	if !validID(opts.Account.UserID) || opts.Limit < 0 {
		return opts, nil, errors.New("valid Inline account and non-negative message limit required")
	}
	origin, err := CanonicalOrigin(opts.Account.Origin)
	if err != nil {
		return opts, nil, err
	}
	opts.Account.Origin = origin
	seen := map[int64]bool{}
	for _, id := range opts.ChatIDs {
		if !validID(id) || seen[id] {
			return opts, nil, errors.New("inline selected chat IDs must be valid and unique")
		}
		seen[id] = true
	}
	opts.ChatIDs = slices.Clone(opts.ChatIDs)
	if err := opts.MediaPolicy.Validate(); err != nil {
		return opts, nil, err
	}
	actual, err := imp.client.Me(ctx)
	if err != nil {
		return opts, nil, fmt.Errorf("authenticate Inline account: %w", err)
	}
	actualOrigin, err := CanonicalOrigin(actual.Origin)
	if err != nil {
		return opts, nil, err
	}
	if actual.UserID != opts.Account.UserID || actualOrigin != origin {
		return opts, nil, errors.New("inline client authenticated a different account")
	}
	var listed map[int64]Conversation
	if len(opts.ChatIDs) == 0 {
		catalog, discoverErr := imp.client.Discover(ctx)
		if discoverErr != nil {
			return opts, nil, fmt.Errorf("discover Inline conversations: %w", discoverErr)
		}
		listed = make(map[int64]Conversation, len(catalog))
		for _, chat := range catalog {
			if !validID(chat.ID) || seen[chat.ID] {
				return opts, nil, errors.New("inline discovery returned an invalid or repeated chat identity")
			}
			seen[chat.ID] = true
			listed[chat.ID] = chat
			opts.ChatIDs = append(opts.ChatIDs, chat.ID)
		}
		slices.Sort(opts.ChatIDs)
	}
	return opts, listed, nil
}

func (imp *Importer) loadState(ctx context.Context, sourceID int64, account string) (*SyncState, error) {
	checkpoint, err := imp.store.GetLatestCheckpointedSync(sourceID)
	if err == nil {
		if !checkpoint.CursorBefore.Valid {
			return nil, errors.New("inline checkpoint is missing")
		}
		return LoadSyncState(checkpoint.CursorBefore.String, account)
	}
	if !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, err
	}
	previous, err := imp.store.GetLastSuccessfulSyncContext(ctx, sourceID)
	if err == nil {
		if !previous.CursorAfter.Valid {
			return nil, errors.New("inline completed cursor is missing")
		}
		return LoadSyncState(previous.CursorAfter.String, account)
	}
	if !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, err
	}
	return LoadSyncState("", account)
}

func checkpointFor(state *SyncState, sum *ImportSummary) (*store.Checkpoint, error) {
	blob, err := state.Marshal()
	if err != nil {
		return nil, err
	}
	return &store.Checkpoint{PageToken: blob, MessagesProcessed: int64(sum.MessagesProcessed), MessagesAdded: int64(sum.MessagesAdded), MessagesUpdated: int64(sum.MessagesUpdated), ErrorsCount: int64(sum.Errors)}, nil
}

func (imp *Importer) checkpoint(ctx context.Context, runID int64, state *SyncState, sum *ImportSummary) error {
	checkpoint, err := checkpointFor(state, sum)
	if err != nil {
		return err
	}
	return imp.store.UpdateSyncCheckpointContext(ctx, runID, checkpoint)
}

// Import captures discovered chats, or an explicit selected restriction. A run retains
// both older history debt and any pinned scan; --full resumes an active repair.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, err error) {
	started := time.Now()
	sum = &ImportSummary{}
	defer func() { sum.Duration = time.Since(started) }()
	var catalog map[int64]Conversation
	opts, catalog, err = imp.validateOptions(ctx, opts)
	if err != nil {
		return sum, err
	}
	source, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, opts.Account.Identifier())
	if err != nil {
		return sum, err
	}
	sum.SourceID = source.ID
	state, err := imp.loadState(ctx, source.ID, opts.Account.Identifier())
	if err != nil {
		return sum, fmt.Errorf("load Inline resume state: %w", err)
	}
	// Archived titles let a renamed chat be read even without new messages.
	var titles map[string]string
	if len(catalog) > 0 {
		keys := make([]string, 0, len(catalog))
		for id := range catalog {
			keys = append(keys, chatKey(id))
		}
		titles, err = imp.store.ConversationTitlesBatchContext(ctx, source.ID, keys)
		if err != nil {
			return sum, err
		}
	}
	// Paused chats retain their own repair debt, but cannot prevent a full
	// repair of the currently selected scope from starting or completing.
	state.RepairPending = false
	for _, id := range opts.ChatIDs {
		if state.chat(id).RepairActive {
			state.RepairPending = true
		}
	}
	if opts.Full {
		if !state.RepairPending {
			state.RepairScope = nil
		}
		for _, id := range opts.ChatIDs {
			if slices.Contains(state.RepairScope, id) {
				continue
			}
			state.RepairScope = append(state.RepairScope, id)
			chat := state.chat(id)
			if chat.RepairActive {
				continue
			}
			state.PassDone = slices.DeleteFunc(state.PassDone, func(done int64) bool { return done == id })
			chat.RepairActive = true
			chat.RepairBefore = 0
			chat.RepairHead = 0
			chat.ScanActive = false
			chat.ScanBefore = 0
			chat.ScanHead = 0
			chat.ScanFloor = 0
			chat.PendingEdit = 0
		}
		state.RepairPending = true
	}
	runID, err := imp.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return sum, err
	}
	scoped := &Importer{store: imp.store.ScopedToSync(source.ID, runID), client: imp.client, mediaTransport: imp.mediaTransport, now: imp.now}
	defer func() {
		if err != nil {
			// Only an interruption keeps the pass: after a failure, the next
			// attempt revisits every chat so one failing chat cannot starve the rest.
			if ctx.Err() == nil {
				state.PassDone = nil
			}
			checkpoint, cpErr := checkpointFor(state, sum)
			if cpErr == nil {
				err = errors.Join(err, scoped.store.InterruptSyncWithCheckpoint(ctx, runID, err, checkpoint))
			} else {
				err = errors.Join(err, scoped.store.FailSync(runID, "Inline sync did not complete"), cpErr)
			}
		}
	}()
	if err = scoped.checkpoint(ctx, runID, state, sum); err != nil {
		return sum, err
	}
	// Rotate the selected scope using the existing durable checkpoint. A busy
	// first chat must not consume every limited run's account-wide budget.
	chatIDs := opts.ChatIDs
	if next := slices.Index(chatIDs, state.NextChatID); next > 0 {
		chatIDs = append(slices.Clone(chatIDs[next:]), chatIDs[:next]...)
	}
	for index, chatID := range chatIDs {
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		if opts.Limit > 0 && sum.MessagesProcessed >= opts.Limit {
			break
		}
		// Chats finished by an interrupted run stay done, so a pass that the
		// scheduler cuts short every time still reaches completion. A limited
		// run completes without visiting every chat, so it does not track passes.
		if opts.Limit == 0 && slices.Contains(state.PassDone, chatID) {
			continue
		}
		// Per-message and failure checkpoints retain this rotation while each
		// chat's existing history, scan and repair cursors retain its debt.
		state.NextChatID = chatIDs[(index+1)%len(chatIDs)]
		if scoped.unchangedSinceArchive(catalog[chatID], state.chat(chatID), titles) {
			continue
		}
		var conversation Conversation
		conversation, err = scoped.client.Conversation(ctx, chatID)
		if err != nil {
			return sum, fmt.Errorf("read selected Inline chat %d: %w", chatID, err)
		}
		if conversation.ID != chatID {
			return sum, errors.New("inline conversation response does not match selected chat")
		}
		var conversationID int64
		conversationID, err = scoped.persistConversation(ctx, source.ID, conversation, opts.Account)
		if err != nil {
			return sum, err
		}
		chat := state.chat(chatID)
		if chat.RepairActive {
			err = scoped.walk(ctx, source.ID, runID, conversationID, conversation, chat, state, sum, opts, "repair")
		} else {
			// Limited capture pays its finite, pinned history debt before newer
			// arrivals. Otherwise a busy chat can starve its own older messages.
			historyFirst := opts.Limit > 0 && !chat.HistoryDone
			if historyFirst {
				err = scoped.walk(ctx, source.ID, runID, conversationID, conversation, chat, state, sum, opts, "history")
			}
			canScan := opts.Limit == 0 || (chat.HistoryDone && sum.MessagesProcessed < opts.Limit)
			if err == nil && chat.Initialized && canScan {
				if !chat.ScanActive {
					chat.ScanActive = true
					chat.ScanFloor = max(chat.Head-editRescanSpan, 0)
					chat.ScanBefore = 0
					chat.ScanHead = 0
					if err = scoped.checkpoint(ctx, runID, state, sum); err != nil {
						return sum, err
					}
				}
				err = scoped.walk(ctx, source.ID, runID, conversationID, conversation, chat, state, sum, opts, "scan")
			}
			if err == nil && !historyFirst && !chat.ScanActive && !chat.HistoryDone {
				err = scoped.walk(ctx, source.ID, runID, conversationID, conversation, chat, state, sum, opts, "history")
			}
		}
		if err != nil {
			return sum, err
		}
		sum.ConversationsProcessed++
		if opts.Limit == 0 {
			state.PassDone = append(state.PassDone, chatID)
			if err = scoped.checkpoint(ctx, runID, state, sum); err != nil {
				return sum, err
			}
		}
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("chat:%d: %d messages archived", chatID, sum.MessagesProcessed))
		}
	}
	if err = scoped.repairReplies(ctx, source.ID, opts.ChatIDs); err != nil {
		return sum, err
	}
	if err = scoped.store.RecomputeConversationStatsContext(ctx, source.ID); err != nil {
		return sum, err
	}
	state.RepairPending = false
	for _, id := range opts.ChatIDs {
		if state.chat(id).RepairActive {
			state.RepairPending = true
		}
	}
	if !state.RepairPending {
		state.RepairScope = nil
	}
	if err = scoped.checkpoint(ctx, runID, state, sum); err != nil {
		return sum, err
	}
	// Recovery checkpoints keep the finished chats; only the completed cursor
	// starts the next pass.
	completed := *state
	if opts.Limit == 0 {
		completed.PassDone = nil
	}
	var blob string
	blob, err = completed.Marshal()
	if err != nil {
		return sum, err
	}
	err = scoped.store.CompleteSyncAndPreserveSourceCursorContext(ctx, runID, source.ID, blob)
	return sum, err
}

// The catalog shows arrivals and renames but not edits. Revisit quiet chats
// daily, starting on the next sync for checkpoints without a check time.
func (imp *Importer) unchangedSinceArchive(listed Conversation, chat *ChatState, titles map[string]string) bool {
	if !listed.LastMessageKnown || !chat.Initialized || !chat.HistoryDone || chat.ScanActive || chat.RepairActive {
		return false
	}
	title, archived := titles[chatKey(listed.ID)]
	return archived && title == listed.Title && listed.LastMessageID <= chat.Head &&
		chat.EditCheckedAt != 0 && imp.now().Before(time.Unix(chat.EditCheckedAt, 0).Add(editCheckInterval))
}

func (imp *Importer) persistConversation(ctx context.Context, sourceID int64, conversation Conversation, account Account) (int64, error) {
	if !validID(conversation.ID) || conversation.ParentChatID < 0 || conversation.ParentChatID > MaxID || conversation.RootMessageID < 0 || conversation.RootMessageID > MaxID || conversation.PeerUserID < 0 || conversation.PeerUserID > MaxID || conversation.MemberCount < 0 {
		return 0, errors.New("invalid Inline conversation identity or roster metadata")
	}
	id, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, chatKey(conversation.ID), conversationType(conversation.Type), conversation.Title)
	if err != nil {
		return 0, err
	}
	metadata := map[string]any{"chat_id": conversation.ID, "parent_chat_id": conversation.ParentChatID, "root_message_id": conversation.RootMessageID, "source_type": conversation.Type}
	if len(conversation.Raw) > 0 {
		metadata["source"] = conversation.Raw
	}
	data, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return 0, err
	}
	if err = imp.store.SetConversationMetadataContext(ctx, id, sql.NullString{String: string(data), Valid: true}); err != nil {
		return 0, err
	}
	// Direct-chat membership is known independently of who has authored the
	// captured history. Outgoing-only history still belongs to the peer's person
	// scope, and a self chat has one distinct participant.
	if conversationType(conversation.Type) == "direct_chat" {
		members := []Account{account}
		if conversation.PeerUserID != 0 && conversation.PeerUserID != account.UserID {
			members = append(members, Account{UserID: conversation.PeerUserID})
		}
		for _, member := range members {
			participantID, resolveErr := imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, member.Identifier(), member.DisplayName)
			if resolveErr != nil {
				return 0, resolveErr
			}
			if err = imp.store.EnsureConversationParticipantContext(ctx, id, participantID, "member"); err != nil {
				return 0, err
			}
		}
	}
	if conversation.MemberCountKnown {
		err = imp.store.SetConversationMemberCountContext(ctx, id, conversation.MemberCount)
	} else {
		err = imp.store.MarkConversationMemberCountUnknownContext(ctx, id)
	}
	return id, err
}

// Read the metadata needed for both edit comparison and snapshot preservation
// once per page. Unedited rows in the overlap need no archive lookup.
func (imp *Importer) pageMetadata(ctx context.Context, sourceID int64, page Page, chat *ChatState, phase string) (map[string]store.MessageMetadataRecord, error) {
	var keys []string
	for _, message := range page.Messages {
		if phase == "scan" {
			if message.ID <= chat.ScanFloor {
				break
			}
			if message.ID <= chat.Head && message.EditedAt.IsZero() {
				continue
			}
		}
		keys = append(keys, messageKey(message.ChatID, message.ID))
	}
	return imp.store.MessageMetadataBatch(ctx, sourceID, keys)
}

func (chat *ChatState) editChanged(message Message, prior *messageMetadata) bool {
	// Unarchived messages belong to the history walk.
	return prior != nil && !message.EditedAt.IsZero() &&
		(message.ID == chat.PendingEdit || !prior.EditedAt.Equal(message.EditedAt))
}

func (imp *Importer) walk(ctx context.Context, sourceID, runID, conversationID int64, conversation Conversation, chat *ChatState, state *SyncState, sum *ImportSummary, opts ImportOptions, phase string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.Limit > 0 && sum.MessagesProcessed >= opts.Limit {
			return nil
		}
		before := chat.HistoryBefore
		switch phase {
		case "scan":
			before = chat.ScanBefore
			// A failed edit can be the very first row, with no ScanBefore
			// yet. Resume at that ID even if newer messages have arrived.
			if chat.PendingEdit > 0 && chat.PendingEdit < MaxID {
				before = chat.PendingEdit + 1
			}
		case "repair":
			before = chat.RepairBefore
		}
		page, err := imp.client.Messages(ctx, conversation.ID, before)
		if err != nil {
			return fmt.Errorf("read Inline history: %w", err)
		}
		if err = validatePage(page, conversation.ID, before); err != nil {
			return err
		}
		if len(page.Messages) > 0 {
			switch phase {
			case "scan":
				if chat.ScanHead == 0 {
					chat.ScanHead = page.Messages[0].ID
				}
			case "repair":
				if chat.RepairHead == 0 {
					chat.RepairHead = page.Messages[0].ID
				}
			}
		}
		archived, err := imp.pageMetadata(ctx, sourceID, page, chat, phase)
		if err != nil {
			return err
		}
		for _, message := range page.Messages {
			if phase == "scan" && message.ID <= chat.ScanFloor {
				return imp.finishWalk(ctx, runID, chat, state, sum, phase)
			}
			var prior *messageMetadata
			if record, ok := archived[messageKey(message.ChatID, message.ID)]; ok {
				prior = &messageMetadata{}
				if record.Metadata.Valid {
					if err := json.Unmarshal([]byte(record.Metadata.String), prior); err != nil {
						return fmt.Errorf("decode archived Inline message %d: %w", record.ID, err)
					}
				}
			}
			overlap := phase == "scan" && message.ID <= chat.Head
			if overlap && !chat.editChanged(message, prior) {
				// Skips advance the cursor without spending the message budget.
				chat.PendingEdit = 0
				chat.ScanBefore = message.ID
				continue
			}
			if opts.Limit > 0 && sum.MessagesProcessed >= opts.Limit {
				return nil
			}
			if overlap && chat.PendingEdit != message.ID {
				// A failure after the snapshot commits can leave media unfinished
				// even though the archived edit timestamp already matches.
				chat.PendingEdit = message.ID
				if err = imp.checkpoint(ctx, runID, state, sum); err != nil {
					return err
				}
			}
			if err = imp.persistMessage(ctx, sourceID, conversationID, conversation, message, prior, opts, sum); err != nil {
				return err
			}
			switch phase {
			case "scan":
				chat.PendingEdit = 0
				chat.ScanBefore = message.ID
			case "repair":
				chat.RepairBefore = message.ID
			default:
				if !chat.Initialized {
					chat.Initialized = true
					chat.Head = message.ID
				}
				chat.HistoryBefore = message.ID
			}
			if err = imp.checkpoint(ctx, runID, state, sum); err != nil {
				return err
			}
		}
		// The continuation is exclusive, so no later page can reach the window.
		if !page.HasMore || (phase == "scan" && page.NextBeforeID <= chat.ScanFloor+1) {
			return imp.finishWalk(ctx, runID, chat, state, sum, phase)
		}
	}
}

func (imp *Importer) finishWalk(ctx context.Context, runID int64, chat *ChatState, state *SyncState, sum *ImportSummary, phase string) error {
	// A scan pinned by an older checkpoint stopped at the head, so it
	// cannot count as a check of the archived window.
	if phase != "scan" || chat.ScanFloor <= max(chat.Head-editRescanSpan, 0) {
		chat.EditCheckedAt = imp.now().Unix()
	}
	switch phase {
	case "scan":
		chat.Head = max(chat.Head, chat.ScanHead)
		chat.ScanActive = false
		chat.ScanBefore = 0
		chat.ScanHead = 0
		chat.ScanFloor = 0
		chat.PendingEdit = 0
	case "repair":
		chat.Head = max(chat.Head, chat.RepairHead)
		chat.Initialized = true
		chat.HistoryDone = true
		chat.HistoryBefore = 0
		chat.RepairActive = false
		chat.RepairBefore = 0
		chat.RepairHead = 0
	default:
		chat.Initialized = true
		chat.HistoryDone = true
		chat.HistoryBefore = 0
	}
	return imp.checkpoint(ctx, runID, state, sum)
}

func (imp *Importer) persistMessage(ctx context.Context, sourceID, conversationID int64, conversation Conversation, message Message, prior *messageMetadata, opts ImportOptions, sum *ImportSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if message.IsFromMe && message.SenderID != opts.Account.UserID {
		return errors.New("inline sent-by-me marker contradicts sender identity")
	}
	for _, media := range message.Media {
		if media.ChatID != message.ChatID || media.MessageID != message.ID {
			return errors.New("inline message media belongs to another message")
		}
	}
	key := messageKey(message.ChatID, message.ID)
	senderID, err := imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, fmt.Sprintf("%s:user:%d", ProductionOrigin, message.SenderID), message.SenderName)
	if err != nil {
		return err
	}
	metadata := messageMetadata{ChatID: message.ChatID, ReplyToMessageID: message.ReplyToMessageID, EditedAt: message.EditedAt, Media: message.Media, RawFormat: message.RawFormat, ProjectionFormat: message.RawFormat}
	if message.ReplyToMessageID > 0 {
		metadata.ReferencedMessageID = messageKey(message.ChatID, message.ReplyToMessageID)
	}
	raw := []byte(message.Raw)
	if prior != nil {
		if prior.RawFormat == RawCLIFormat && message.RawFormat == RawMCPFormat {
			metadata.RawFormat = prior.RawFormat
			raw = nil
		}
		// Provider projections and source removals must not erase archived
		// attachment provenance needed to retry a previously captured file.
		seenMedia := map[string]bool{}
		for _, media := range metadata.Media {
			seenMedia[media.ID] = true
		}
		for _, media := range prior.Media {
			if !seenMedia[media.ID] {
				metadata.Media = append(metadata.Media, media)
			}
		}
	}
	encoded, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return err
	}
	body := message.Text
	if strings.TrimSpace(body) == "" && len(message.Media) > 0 {
		body = "[" + message.Media[0].Role + "]"
	}
	preview := []rune(body)
	if len(preview) > 100 {
		preview = preview[:100]
	}
	stored := store.Message{SourceID: sourceID, ConversationID: conversationID, SourceMessageID: key, MessageType: SourceType, SentAt: sql.NullTime{Time: message.SentAt, Valid: true}, ReceivedAt: sql.NullTime{Time: message.SentAt, Valid: true}, SenderID: sql.NullInt64{Int64: senderID, Valid: true}, IsFromMe: message.SenderID == opts.Account.UserID, Snippet: sql.NullString{String: string(preview), Valid: body != ""}, SizeEstimate: messageSizeEstimate(body, metadata.Media), PreserveAttachmentStats: true}
	metaValue := sql.NullString{String: string(encoded), Valid: true}
	data := &store.MessagePersistData{
		Message:        &stored,
		Metadata:       &metaValue,
		BodyText:       sql.NullString{String: body, Valid: body != ""},
		RawMIME:        raw,
		RawFormat:      message.RawFormat,
		PreserveLabels: true,
		Recipients:     []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{senderID}, DisplayNames: []string{message.SenderName}}},
		FTS:            &store.FTSDoc{Body: body, FromAddr: message.SenderName},
		Edited:         !message.EditedAt.IsZero(),
	}
	if message.Reactions != nil {
		refs := make([]store.ReactionRef, 0, len(message.Reactions))
		for _, reaction := range message.Reactions {
			if !validID(reaction.UserID) {
				return errors.New("invalid Inline reaction actor")
			}
			id, resolveErr := imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, fmt.Sprintf("%s:user:%d", ProductionOrigin, reaction.UserID), "")
			if resolveErr != nil {
				return resolveErr
			}
			refs = append(refs, store.ReactionRef{ParticipantID: id, Type: "emoji", Value: reaction.Emoji, CreatedAt: reaction.CreatedAt})
		}
		data.Reactions = &refs
	}
	messageID, err := imp.store.PersistMessageContext(ctx, data)
	if err != nil {
		return err
	}
	if err = imp.store.EnsureConversationParticipantContext(ctx, conversationID, senderID, "member"); err != nil {
		return err
	}
	if err = imp.persistMedia(ctx, messageID, body, conversation, message.Media, opts, sum); err != nil {
		return err
	}
	if err = imp.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, key); err != nil {
		return err
	}
	sum.MessagesProcessed++
	if prior != nil {
		sum.MessagesUpdated++
	} else {
		sum.MessagesAdded++
	}
	return nil
}

func (imp *Importer) repairReplies(ctx context.Context, sourceID int64, chatIDs []int64) error {
	selected := map[int64]bool{}
	for _, id := range chatIDs {
		selected[id] = true
	}
	var after int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows, err := imp.store.ListUnresolvedMessageRepliesAfterContext(ctx, sourceID, SourceType, after, 100, 0)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			after = row.MessageID
			var metadata messageMetadata
			if err = json.Unmarshal([]byte(row.Metadata), &metadata); err != nil {
				return err
			}
			if selected[metadata.ChatID] && metadata.ReplyToMessageID > 0 {
				if err = imp.store.SetReplyToContext(ctx, sourceID, row.SourceMessageID, messageKey(metadata.ChatID, metadata.ReplyToMessageID)); err != nil {
					return err
				}
			}
		}
	}
}
