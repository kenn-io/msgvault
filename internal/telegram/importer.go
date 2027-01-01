package telegram

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/chatresume"
	"go.kenn.io/msgvault/internal/store"
)

const syncType = "import-telegram"
const checkpointVersion = 3

type telegramCheckpoint struct {
	Version      int    `json:"version"`
	RootDir      string `json:"root_dir"`
	ExportSHA256 string `json:"export_sha256"`
	NextChat     int    `json:"next_chat"`
}

type ImportOptions struct {
	Me             string
	RootDir        string
	AttachmentsDir string
	Limit          int
	NoResume       bool
	Logger         *slog.Logger
}

const batchSize = 50

type ImportSummary struct {
	SourceID                  int64
	Duration                  time.Duration
	ChatsProcessed            int
	ChatsSkipped              int
	ServiceMessagesSkipped    int64
	UnsupportedEntriesSkipped int64
	MessagesAdded             int64
	MessagesUpdated           int64
	MessagesSkipped           int64
	ParticipantsResolved      int
	AttachmentsStored         int
	AttachmentsMissing        int
	ReactionsAdded            int
	WasResumed                bool
	LimitReached              bool
}

func (s *ImportSummary) processed() int64 {
	return s.MessagesAdded + s.MessagesUpdated + s.MessagesSkipped
}

// Import adds messages, applies exported edits and fills missing media slots.
func Import(ctx context.Context, st *store.Store, opts ImportOptions) (summary *ImportSummary, retErr error) {
	start := time.Now()
	summary = &ImportSummary{}
	defer func() { summary.Duration = time.Since(start) }()
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	root, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return summary, err
	}
	opts.RootDir = root
	reader, err := OpenExport(ctx, root)
	if err != nil {
		return summary, err
	}
	defer func() { retErr = errors.Join(retErr, reader.Close()) }()
	ownerID := reader.OwnerID()
	if opts.Me != "" {
		ownerID, err = strconv.ParseInt(strings.TrimSpace(opts.Me), 10, 64)
		if err != nil || ownerID <= 0 {
			return summary, errors.New("telegram: --me must be a positive numeric Telegram user ID")
		}
	}
	if ownerID <= 0 {
		return summary, ErrNoOwner
	}
	owner := "user" + strconv.FormatInt(ownerID, 10)
	source, err := st.GetOrCreateSourceContext(ctx, SourceType, owner)
	if err != nil {
		return summary, err
	}
	summary.SourceID = source.ID
	cp := telegramCheckpoint{Version: checkpointVersion, RootDir: root, ExportSHA256: reader.Digest()}
	if !opts.NoResume {
		var prior telegramCheckpoint
		found, err := chatresume.Load(ctx, st, source.ID, syncType, &prior)
		if err != nil {
			return summary, fmt.Errorf("telegram: load checkpoint; use --no-resume: %w", err)
		}
		if found {
			if prior.Version > checkpointVersion {
				return summary, fmt.Errorf("telegram: checkpoint version %d is newer than supported; use --no-resume", prior.Version)
			}
			if prior.Version == checkpointVersion && prior.RootDir == root && prior.ExportSHA256 == cp.ExportSHA256 {
				cp.NextChat = prior.NextChat
				summary.WasResumed = true
			}
		}
	}
	syncID, err := st.StartSyncContext(ctx, source.ID, syncType)
	if err != nil {
		return summary, err
	}
	st = st.ScopedToSync(source.ID, syncID)
	defer func() {
		retErr = chatresume.Finish(ctx, st, source.ID, syncID, MessageType, cp, summary.processed(), summary.MessagesAdded, summary.LimitReached, retErr)
	}()
	resolve, participants := newParticipantResolver(ctx, st, source.ID)
	defer func() { summary.ParticipantsResolved = len(participants) }()
	ownerName := ""
	if ownerID == reader.OwnerID() {
		ownerName = reader.OwnerName()
	}
	ownerPID, err := resolve(owner, ownerName)
	if err != nil {
		return summary, err
	}
	index := 0
	err = reader.Chats(ctx, func(chat *Chat) error {
		current := index
		index++
		if err := ctx.Err(); err != nil {
			return err
		}
		if current < cp.NextChat {
			return nil
		}
		if chat.PeerKey() == "" {
			summary.ChatsSkipped++
			logger.Warn("telegram: skipping unknown chat type", "type", chat.Type)
		} else {
			if err := importChat(ctx, st, resolve, source.ID, ownerPID, ownerName, chat, opts, summary); err != nil {
				return err
			}
			logger.Info("telegram: chat imported", "peer", chat.PeerKey())
		}
		cp.NextChat = index
		// Preserve the last completed chat after cancellation.
		_, err := chatresume.Save(context.WithoutCancel(ctx), st, syncID, cp, summary.processed(), summary.MessagesAdded)
		return err
	})
	if errors.Is(err, errLimitReached) {
		summary.LimitReached = true
		err = nil
	}
	return summary, err
}

var errLimitReached = errors.New("telegram: import limit reached")

func importChat(ctx context.Context, st *store.Store, resolve func(string, string) (int64, error), sourceID, ownerPID int64, ownerName string, chat *Chat, opts ImportOptions, summary *ImportSummary) error {
	_, err := importChatProgress(ctx, st, resolve, sourceID, ownerPID, ownerName, chat, opts, summary)
	return err
}

func importChatProgress(ctx context.Context, st *store.Store, resolve func(string, string) (int64, error), sourceID, ownerPID int64, ownerName string, chat *Chat, opts ImportOptions, summary *ImportSummary) (int64, error) {
	peer := chat.PeerKey()
	summary.ChatsProcessed++
	direct := chat.Type == "personal_chat" || chat.Type == "bot_chat"
	var peerPID int64
	edits := chat.exportEdits()
	existing, stored, err := prepareChat(ctx, st, sourceID, peer, chat, edits)
	if err != nil {
		return 0, err
	}
	pending := make([]*store.MessagePersistData, 0, batchSize)
	pendingUpdates := 0
	queued := make(map[string]bool)
	var lastFlushedID, lastQueuedID int64
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		ids, err := st.PersistMessagesContext(ctx, pending)
		if err != nil {
			return fmt.Errorf("telegram: %w", err)
		}
		for i, id := range ids {
			existing[pending[i].Message.SourceMessageID] = id
		}
		summary.MessagesAdded += int64(len(ids) - pendingUpdates)
		summary.MessagesUpdated += int64(pendingUpdates)
		pendingUpdates = 0
		if lastQueuedID > lastFlushedID {
			lastFlushedID = lastQueuedID
		}
		pending = pending[:0]
		clear(queued)
		return nil
	}
	queue := func(id int64, data *store.MessagePersistData) error {
		pending = append(pending, data)
		queued[data.Message.SourceMessageID] = true
		lastQueuedID = max(lastQueuedID, id)
		if len(pending) == batchSize {
			return flush()
		}
		return nil
	}
	for i := range chat.Messages {
		if err := ctx.Err(); err != nil {
			return lastFlushedID, err
		}
		m := &chat.Messages[i]
		if m.Type == "service" {
			summary.ServiceMessagesSkipped++
			if len(pending) == 0 && m.ID > lastFlushedID {
				lastFlushedID = m.ID
			} else if m.ID > lastQueuedID {
				lastQueuedID = m.ID
			}
			continue
		}
		if !m.supported() {
			summary.UnsupportedEntriesSkipped++
			if len(pending) == 0 && m.ID > lastFlushedID {
				lastFlushedID = m.ID
			} else if m.ID > lastQueuedID {
				lastQueuedID = m.ID
			}
			continue
		}
		if opts.Limit > 0 && summary.MessagesAdded+int64(len(pending)-pendingUpdates) >= int64(opts.Limit) {
			if err := flush(); err != nil {
				return lastFlushedID, err
			}
			return lastFlushedID, errLimitReached
		}
		key := fmt.Sprintf("%s:%d", peer, m.ID)
		// A superseded revision (or an unedited export replayed over an
		// archived edit) must not overwrite text or fill a missing media slot.
		if edit := edits[m.ID]; edit != nil && edit != m {
			summary.MessagesSkipped++
			continue
		}
		if m.RawFormat == exportRawFormat && m.olderThan(stored[key].Raw) {
			summary.MessagesSkipped++
			continue
		}
		sender, err := resolve(m.FromID, m.FromName)
		if err != nil {
			return lastFlushedID, err
		}
		if direct && peerPID == 0 {
			peerPID, err = resolve(peer, chat.Name)
			if err != nil {
				return lastFlushedID, err
			}
		}
		if queued[key] {
			if err := flush(); err != nil {
				return lastFlushedID, err
			}
		}
		fromMe := m.Out || (sender != 0 && sender == ownerPID)
		id, exists := existing[key]
		writes, err := mediaWrites(ctx, st, id, m, stored[key].Raw, opts, summary)
		if err != nil {
			return lastFlushedID, err
		}
		reactions, err := resolveMessageReactions(resolve, m)
		if err != nil {
			return lastFlushedID, err
		}
		if exists {
			if chat.Type == "bot_chat" && !fromMe {
				if err := markExistingMessageAutomated(ctx, st, id); err != nil {
					return lastFlushedID, err
				}
			}
			if len(reactions) > 0 {
				archivedRx, err := st.MessageReactionsBatchContext(ctx, []int64{id})
				if err != nil {
					return lastFlushedID, fmt.Errorf("telegram: load reactions: %w", err)
				}
				type rxKey struct {
					pid        int64
					typ, value string
				}
				present := make(map[rxKey]bool, len(archivedRx[id]))
				for _, r := range archivedRx[id] {
					present[rxKey{pid: r.ParticipantID, typ: r.Type, value: r.Value}] = true
				}
				for _, r := range reactions {
					if present[rxKey{pid: r.ParticipantID, typ: r.Type, value: r.Value}] {
						continue
					}
					if err := st.UpsertReaction(ctx, id, r.ParticipantID, r.Type, r.Value, r.CreatedAt); err != nil {
						return lastFlushedID, fmt.Errorf("telegram: upsert reaction: %w", err)
					}
					summary.ReactionsAdded++
				}
			}
			if data := m.exportUpdate(sourceID, key, stored[key]); data != nil {
				// Persist edit text and new/filled attachment slots atomically
				// so cancellation cannot leave old text paired with new bytes.
				data.Attachments = writes
				pendingUpdates++
				if err := queue(m.ID, data); err != nil {
					return lastFlushedID, err
				}
				continue
			}
			for _, write := range writes {
				if err := st.UpsertAttachmentRecordWithStats(ctx, id, write, true); err != nil {
					return lastFlushedID, err
				}
			}
			summary.MessagesSkipped++
			if len(pending) == 0 && m.ID > lastFlushedID {
				lastFlushedID = m.ID
			} else if m.ID > lastQueuedID {
				lastQueuedID = m.ID
			}
			continue
		}
		members := []store.ConversationParticipantRef{{ParticipantID: ownerPID, Role: "member"}}
		if sender != 0 {
			members = append(members, store.ConversationParticipantRef{ParticipantID: sender, Role: "member"})
		}
		if peerPID != 0 {
			members = append(members, store.ConversationParticipantRef{ParticipantID: peerPID, Role: "member"})
		}
		recipients := []store.RecipientSet{}
		if sender != 0 {
			recipients = append(recipients, store.RecipientSet{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{m.FromName}})
		}
		if direct {
			to, name := ownerPID, ownerName
			if fromMe {
				to, name = peerPID, chat.Name
			}
			recipients = append(recipients, store.RecipientSet{Type: "to", ParticipantIDs: []int64{to}, DisplayNames: []string{name}})
		}
		metadata := struct {
			ReferencedMessageID string `json:"referenced_message_id,omitempty"`
			ForwardedFrom       string `json:"forwarded_from,omitempty"`
			Automated           bool   `json:"automated,omitzero"`
		}{
			ForwardedFrom: m.ForwardedFrom,
			Automated:     chat.Type == "bot_chat" && !fromMe,
		}
		if m.ReplyTo != 0 {
			parentPeer := m.ReplyToPeerID
			if parentPeer == "" {
				parentPeer = peer
			}
			metadata.ReferencedMessageID = fmt.Sprintf("%s:%d", parentPeer, m.ReplyTo)
		}
		encoded, err := json.Marshal(metadata)
		if err != nil {
			return lastFlushedID, err
		}
		data := m.persistData(sourceID, key)
		data.Message.SentAt = sql.NullTime{Time: m.SentAt, Valid: !m.SentAt.IsZero()}
		data.Message.SenderID = sql.NullInt64{Int64: sender, Valid: sender != 0}
		data.Message.IsFromMe = fromMe
		data.Conversation = &store.ConversationPersistData{
			SourceConversationID: peer, ConversationType: chat.ConvType(), Title: chat.Name,
			Participants: members, PreserveExistingParticipants: true,
		}
		data.Metadata = &sql.NullString{String: string(encoded), Valid: true}
		data.Recipients = recipients
		data.MIMEAttachmentReplacement = replacement(writes)
		if len(reactions) > 0 {
			r := reactions
			data.Reactions = &r
			summary.ReactionsAdded += len(r)
		}
		if err := queue(m.ID, data); err != nil {
			return lastFlushedID, err
		}
	}
	if err := flush(); err != nil {
		return lastFlushedID, err
	}
	return lastFlushedID, nil
}

func (m *Message) persistData(sourceID int64, key string) *store.MessagePersistData {
	snippet := textcut.PrefixRunes(strings.TrimSpace(m.Text), 200)
	return &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        sourceID,
			SourceMessageID: key,
			MessageType:     MessageType,
			Snippet:         sql.NullString{String: snippet, Valid: snippet != ""},
			SizeEstimate:    int64(len(m.Text)),
		},
		Edited:    m.edited(),
		BodyText:  sql.NullString{String: m.Text, Valid: m.Text != ""},
		RawMIME:   m.RawPayload,
		RawFormat: m.RawFormat,
		// An edit keeps the archived sender, whatever the export now says.
		IndexStoredFTS: true,
	}
}

func (m *Message) exportUpdate(sourceID int64, key string, prior store.StoredMessage) *store.MessagePersistData {
	if prior.ID == 0 {
		return nil
	}
	backfillBlank := !prior.Snippet.Valid && prior.SizeEstimate == 0 && strings.TrimSpace(m.Text) != ""
	if !m.edited() && !backfillBlank {
		return nil
	}
	data := m.persistData(sourceID, key)
	data.Message.ConversationID = prior.ConversationID
	data.Message.SenderID = prior.SenderID
	data.Message.SentAt = prior.SentAt
	data.Message.IsFromMe = prior.SourceIsFromMe.Bool
	if prior.Matches(data.Message, m.RawPayload) {
		return nil
	}
	data.Message.PreserveAttachmentStats = true
	data.PreserveLabels = true
	return data
}

// resolveMessageReactions converts Telegram Desktop export reactions into
// store.ReactionRef rows using each recent actor's peer ID.
func resolveMessageReactions(resolve func(string, string) (int64, error), m *Message) ([]store.ReactionRef, error) {
	if len(m.Reactions) == 0 {
		return nil, nil
	}
	type dedupKey struct {
		pid        int64
		typ, value string
	}
	seen := make(map[dedupKey]bool)
	var refs []store.ReactionRef
	for _, r := range m.Reactions {
		reactionType := "emoji"
		value := strings.TrimSpace(r.Emoji)
		if value == "" && r.Type == "paid" {
			value = "⭐"
		}
		if value == "" && strings.TrimSpace(r.DocumentID) != "" {
			reactionType = "custom_emoji"
			value = strings.TrimSpace(r.DocumentID)
		}
		if value == "" {
			continue
		}
		for _, rec := range r.Recent {
			if rec.FromID == "" || !peerID.MatchString(rec.FromID) {
				continue
			}
			pid, err := resolve(rec.FromID, rec.From)
			if err != nil {
				return nil, err
			}
			if pid == 0 {
				continue
			}
			dk := dedupKey{pid: pid, typ: reactionType, value: value}
			if seen[dk] {
				continue
			}
			seen[dk] = true
			refs = append(refs, store.ReactionRef{
				ParticipantID: pid,
				Type:          reactionType,
				Value:         value,
				CreatedAt:     parseReactionTime(rec, m),
			})
		}
	}
	return refs, nil
}

// exportLocalOffset infers Telegram Desktop's local timezone offset from the
// message's own local "date" string and UTC "date_unixtime" so local reaction
// timestamps are converted back to UTC instead of shifting by the export zone.
func exportLocalOffset(m *Message) time.Duration {
	if m.Date == "" || m.SentAt.IsZero() {
		return 0
	}
	localAsUTC, err := time.ParseInLocation("2006-01-02T15:04:05", m.Date, time.UTC)
	if err != nil {
		return 0
	}
	return localAsUTC.Sub(m.SentAt)
}

func parseReactionTime(rec ExportReactionRecent, m *Message) time.Time {
	if unix, err := strconv.ParseInt(rec.DateUnixtime, 10, 64); err == nil && unix > 0 {
		return time.Unix(unix, 0).UTC()
	}
	if rec.Date != "" {
		if t, err := time.Parse(time.RFC3339, rec.Date); err == nil {
			return t.UTC()
		}
		if localAsUTC, err := time.ParseInLocation("2006-01-02T15:04:05", rec.Date, time.UTC); err == nil {
			return localAsUTC.Add(-exportLocalOffset(m)).UTC()
		}
	}
	return m.SentAt
}

// Keep even empty conversations, and load raw payloads only for already-archived
// export messages that need revision comparison, media slot inspection, or
// structured checklist/invoice backfill — skipping raw reads for ordinary
// unedited text messages.
func prepareChat(ctx context.Context, st *store.Store, sourceID int64, peer string, chat *Chat, edits map[int64]*Message) (map[string]int64, map[string]store.StoredMessage, error) {
	if _, err := st.EnsureConversationWithTypeContext(ctx, sourceID, peer, chat.ConvType(), chat.Name); err != nil {
		return nil, nil, fmt.Errorf("telegram: ensure conversation %s: %w", peer, err)
	}
	ids := make([]string, 0, len(chat.Messages))
	needRaw := make(map[string]bool)
	for i := range chat.Messages {
		m := &chat.Messages[i]
		if !m.supported() {
			continue
		}
		if edit := edits[m.ID]; edit != nil && edit != m {
			continue
		}
		key := fmt.Sprintf("%s:%d", peer, m.ID)
		ids = append(ids, key)
		if m.RawFormat == exportRawFormat && (m.edited() || m.hasMedia() || m.hasStructuredText() || len(m.Reactions) > 0) {
			needRaw[key] = true
		}
	}
	existing, err := st.MessageExistsBatchContext(ctx, sourceID, ids)
	if err != nil {
		return nil, nil, err
	}
	var existingNeedRaw []string
	for key := range existing {
		if needRaw[key] {
			existingNeedRaw = append(existingNeedRaw, key)
		}
	}
	if len(existingNeedRaw) == 0 {
		return existing, nil, nil
	}
	prior, err := st.StoredMessagesContext(ctx, sourceID, exportRawFormat, existingNeedRaw)
	return existing, prior, err
}

// markExistingMessageAutomated merges automated=true into an existing message's
// JSON metadata without overwriting archived content or other metadata keys.
func markExistingMessageAutomated(ctx context.Context, st *store.Store, messageID int64) error {
	existing, err := st.GetMessageMetadataContext(ctx, messageID)
	if err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	fields := map[string]jsontext.Value{}
	if existing.Valid && strings.TrimSpace(existing.String) != "" {
		if err := json.Unmarshal([]byte(existing.String), &fields); err != nil {
			return fmt.Errorf("telegram: decode message metadata (id=%d): %w", messageID, err)
		}
	}
	if raw, ok := fields["automated"]; ok {
		var automated bool
		if err := json.Unmarshal(raw, &automated); err == nil && automated {
			return nil
		}
	}
	fields["automated"] = jsontext.Value("true")
	encoded, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("telegram: encode message metadata (id=%d): %w", messageID, err)
	}
	if err := st.SetMessageMetadataContext(ctx, messageID, sql.NullString{String: string(encoded), Valid: true}); err != nil {
		return fmt.Errorf("telegram: %w", err)
	}
	return nil
}

// replacement leaves a text-only message's attachments untouched instead of clearing them.
func replacement(writes []store.AttachmentWrite) *[]store.AttachmentWrite {
	if len(writes) == 0 {
		return nil
	}
	return &writes
}
