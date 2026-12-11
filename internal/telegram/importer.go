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

	"go.kenn.io/msgvault/internal/chatresume"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const syncType = "import-telegram"
const checkpointVersion = 2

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
	MessagesSkipped           int64
	ParticipantsResolved      int
	AttachmentsStored         int
	AttachmentsMissing        int
	WasResumed                bool
	LimitReached              bool
}

// Import adds messages and fills media slots that still lack bytes.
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
	source, err := st.GetOrCreateSource(SourceType, owner)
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
		retErr = chatresume.Finish(ctx, st, source.ID, syncID, MessageType, cp, summary.MessagesAdded+summary.MessagesSkipped, summary.MessagesAdded, summary.LimitReached, retErr)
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
		_, err := chatresume.Save(context.WithoutCancel(ctx), st, syncID, cp, summary.MessagesAdded+summary.MessagesSkipped, summary.MessagesAdded)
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
	existing, err := prepareChat(ctx, st, sourceID, peer, chat)
	if err != nil {
		return 0, err
	}
	pending := make([]*store.MessagePersistData, 0, batchSize)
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
		summary.MessagesAdded += int64(len(ids))
		if lastQueuedID > lastFlushedID {
			lastFlushedID = lastQueuedID
		}
		pending = pending[:0]
		clear(queued)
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
		if opts.Limit > 0 && summary.MessagesAdded+int64(len(pending)) >= int64(opts.Limit) {
			if err := flush(); err != nil {
				return lastFlushedID, err
			}
			return lastFlushedID, errLimitReached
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
		key := fmt.Sprintf("%s:%d", peer, m.ID)
		if queued[key] {
			if err := flush(); err != nil {
				return lastFlushedID, err
			}
		}
		fromMe := sender != 0 && sender == ownerPID
		if id, ok := existing[key]; ok {
			if chat.Type == "bot_chat" && !fromMe {
				if err := markExistingMessageAutomated(ctx, st, id); err != nil {
					return lastFlushedID, err
				}
			}
			writes, err := mediaWrites(ctx, st, id, m, opts, summary)
			if err != nil {
				return lastFlushedID, err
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
		writes, err := mediaWrites(ctx, st, 0, m, opts, summary)
		if err != nil {
			return lastFlushedID, err
		}
		snippet := textutil.PrefixRunes(strings.TrimSpace(m.Text), 200)
		pending = append(pending, &store.MessagePersistData{
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: key, MessageType: MessageType, SentAt: sql.NullTime{Time: m.SentAt, Valid: !m.SentAt.IsZero()}, SenderID: sql.NullInt64{Int64: sender, Valid: sender != 0}, IsFromMe: fromMe, Snippet: sql.NullString{String: snippet, Valid: snippet != ""}, SizeEstimate: int64(len(m.Text))},
			Conversation: &store.ConversationPersistData{SourceConversationID: peer, ConversationType: chat.ConvType(), Title: chat.Name, Participants: members, PreserveExistingParticipants: true},
			Edited:       m.Edited != "" || m.EditedUnixtime != "",
			BodyText:     sql.NullString{String: m.Text, Valid: m.Text != ""}, RawMIME: m.RawPayload, RawFormat: m.RawFormat, Metadata: &sql.NullString{String: string(encoded), Valid: true}, Recipients: recipients, MIMEAttachmentReplacement: replacement(writes), FTS: &store.FTSDoc{Body: m.Text},
		})
		queued[key] = true
		if m.ID > lastQueuedID {
			lastQueuedID = m.ID
		}
		if len(pending) == batchSize {
			if err := flush(); err != nil {
				return lastFlushedID, err
			}
		}
	}
	if err := flush(); err != nil {
		return lastFlushedID, err
	}
	return lastFlushedID, nil
}

// prepareChat keeps a conversation for every exported chat, even one with no
// supported messages, and returns the chat's already-imported message IDs.
func prepareChat(ctx context.Context, st *store.Store, sourceID int64, peer string, chat *Chat) (map[string]int64, error) {
	if _, err := st.EnsureConversationWithTypeContext(ctx, sourceID, peer, chat.ConvType(), chat.Name); err != nil {
		return nil, fmt.Errorf("telegram: ensure conversation %s: %w", peer, err)
	}
	ids := make([]string, 0, len(chat.Messages))
	for _, m := range chat.Messages {
		if m.supported() {
			ids = append(ids, fmt.Sprintf("%s:%d", peer, m.ID))
		}
	}
	return st.MessageExistsBatchContext(ctx, sourceID, ids)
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
