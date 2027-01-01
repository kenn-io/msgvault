package whatsapp

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store"
)

const appleEpochOffset = int64(978307200)

const appleRawFormat = "whatsapp_apple_json"

type appleChat struct {
	RowID  int64
	RawJID string
	Name   string
}

type appleMessage struct {
	RowID           int64               `json:"row_id"`
	ChatRowID       int64               `json:"chat_row_id"`
	StanzaID        string              `json:"stanza_id"`
	reusedID        string              // the archive ID, if another message has StanzaID
	FromMe          int                 `json:"from_me"`
	MessageDate     appleTimestampValue `json:"message_date"`
	Text            sql.NullString      `json:"text"`
	MessageType     int                 `json:"message_type"`
	FromJID         string              `json:"from_jid"`
	GroupMemberJID  string              `json:"group_member_jid"`
	GroupContact    string              `json:"group_contact_name"`
	GroupFirstName  string              `json:"group_first_name"`
	QuotedStanzaID  string              `json:"-"`
	HasMediaItem    bool                `json:"-"`
	HasMediaCaption bool                `json:"has_media_caption,omitzero"`
	MediaLocalPath  string              `json:"media_local_path,omitzero"`
	MediaFileSize   int64               `json:"media_file_size,omitzero"`
	MediaDuration   int64               `json:"media_duration,omitzero"`
}

type appleMediaSchema struct {
	hasMedia          bool
	hasQuoteMetadata  bool
	hasMediaTitle     bool
	hasMediaLocalPath bool
	hasMediaFileSize  bool
	hasMediaDuration  bool
}

func (s appleMediaSchema) needsJoin() bool {
	return s.hasMedia && (s.hasQuoteMetadata || s.hasMediaTitle || s.hasMediaLocalPath || s.hasMediaFileSize || s.hasMediaDuration)
}

// appleTimestampValue accepts both numeric Core Data timestamp values and the
// time.Time values returned by go-sqlite3 for columns declared TIMESTAMP.
// time.Time.Unix recovers the original numeric seconds before the Apple epoch
// offset is applied by appleMessageTimestamp.
type appleTimestampValue struct {
	Seconds float64 `json:"seconds"`
	Valid   bool    `json:"valid"`
}

func (value *appleTimestampValue) Scan(source any) error {
	switch typed := source.(type) {
	case nil:
		*value = appleTimestampValue{}
		return nil
	case time.Time:
		value.Seconds = float64(typed.Unix()) +
			float64(typed.Nanosecond())/float64(time.Second)
		value.Valid = true
		return nil
	case int64:
		value.Seconds = float64(typed)
		value.Valid = true
		return nil
	case float64:
		value.Seconds = typed
		value.Valid = true
		return nil
	case []byte:
		return value.scanString(string(typed))
	case string:
		return value.scanString(typed)
	default:
		return fmt.Errorf("unsupported Apple timestamp value %T", source)
	}
}

func (value *appleTimestampValue) scanString(source string) error {
	source = strings.TrimSpace(source)
	if source == "" {
		*value = appleTimestampValue{}
		return nil
	}
	seconds, err := strconv.ParseFloat(source, 64)
	if err != nil {
		return fmt.Errorf("parse Apple timestamp: %w", err)
	}
	value.Seconds = seconds
	value.Valid = true
	return nil
}

type appleGroupMember struct {
	JID         string
	ContactName string
	FirstName   string
	IsAdmin     bool
}

func (imp *Importer) importApple(
	ctx context.Context,
	db *sql.DB,
	chatDBPath string,
	opts ImportOptions,
) (summary *ImportSummary, retErr error) {
	startedAt := time.Now()
	summary = &ImportSummary{}

	source, err := imp.store.GetOrCreateSourceContext(ctx, "whatsapp", opts.Phone)
	if err != nil {
		return nil, fmt.Errorf("get or create source: %w", err)
	}
	if opts.DisplayName != "" {
		_ = imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, opts.DisplayName)
	}
	summary.SourceID = source.ID

	syncID, err := imp.store.StartSyncContext(ctx, source.ID, "whatsapp_apple_import")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	imp = &scoped
	// The run record stays complete after cancellation.
	recordCtx := context.WithoutCancel(ctx)
	defer func() {
		if summary != nil {
			retErr = errors.Join(retErr, imp.store.UpdateSyncCheckpointContext(recordCtx, syncID, &store.Checkpoint{
				MessagesProcessed: summary.MessagesProcessed, MessagesAdded: summary.MessagesAdded,
				MessagesUpdated: summary.MessagesUpdated, ErrorsCount: summary.Errors,
			}))
		}
		if retErr != nil {
			if summary != nil {
				_ = imp.store.FailSyncWithCheckpointContext(recordCtx, syncID, retErr.Error(), &store.Checkpoint{
					MessagesProcessed: summary.MessagesProcessed, MessagesAdded: summary.MessagesAdded,
					MessagesUpdated: summary.MessagesUpdated, ErrorsCount: summary.Errors,
				})
			} else {
				_ = imp.store.FailSyncContext(recordCtx, syncID, retErr.Error())
			}
			return
		}
		if err := imp.store.CompleteSyncAndPreserveSourceCursorContext(recordCtx, syncID, source.ID, ""); err != nil {
			retErr = fmt.Errorf("complete sync: %w", err)
		}
	}()

	imp.progress.OnStart()

	// Keep chat markers, participants and all message pages on one WAL snapshot.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin Apple chat read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	lidMap, err := loadAppleLIDMap(ctx, chatDBPath)
	if err != nil {
		return nil, fmt.Errorf("load Apple LID mapping: %w", err)
	}
	pushNames, err := loadApplePushNames(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("load Apple push names: %w", err)
	}
	hasMedia, err := appleHasColumn(ctx, tx, "ZWAMESSAGE", "ZMEDIAITEM")
	if err != nil {
		return nil, fmt.Errorf("read Apple schema: %w", err)
	}
	mediaSchema := appleMediaSchema{hasMedia: hasMedia}
	if hasMedia {
		if mediaSchema.hasQuoteMetadata, err = appleHasColumn(ctx, tx, "ZWAMEDIAITEM", "ZMETADATA"); err != nil {
			return nil, fmt.Errorf("read Apple schema: %w", err)
		}
		if mediaSchema.hasMediaTitle, err = appleHasColumn(ctx, tx, "ZWAMEDIAITEM", "ZTITLE"); err != nil {
			return nil, fmt.Errorf("read Apple schema: %w", err)
		}
		if mediaSchema.hasMediaLocalPath, err = appleHasColumn(ctx, tx, "ZWAMEDIAITEM", "ZMEDIALOCALPATH"); err != nil {
			return nil, fmt.Errorf("read Apple schema: %w", err)
		}
		if mediaSchema.hasMediaFileSize, err = appleHasColumn(ctx, tx, "ZWAMEDIAITEM", "ZFILESIZE"); err != nil {
			return nil, fmt.Errorf("read Apple schema: %w", err)
		}
		if mediaSchema.hasMediaDuration, err = appleHasColumn(ctx, tx, "ZWAMEDIAITEM", "ZMOVIEDURATION"); err != nil {
			return nil, fmt.Errorf("read Apple schema: %w", err)
		}
	}
	hasActive, err := appleHasColumn(ctx, tx, "ZWAGROUPMEMBER", "ZISACTIVE")
	if err != nil {
		return nil, fmt.Errorf("read Apple schema: %w", err)
	}

	duplicateStanzas, duplicateRows, err := fetchDuplicateAppleTextStanzas(ctx, tx, mediaSchema)
	if err != nil {
		return nil, fmt.Errorf("find duplicate Apple stanza IDs: %w", err)
	}
	if duplicateRows > 0 {
		summary.Errors++
		imp.progress.OnError(fmt.Errorf(
			"skipping %d Apple text messages whose stanza IDs are duplicated",
			duplicateRows,
		))
	}

	participantIDs := make(map[string]int64)
	selfParticipantID, err := ensureAppleSelf(ctx, imp.store, source.ID, opts, participantIDs, summary)
	if err != nil {
		return nil, fmt.Errorf("ensure self participant: %w", err)
	}

	chats, err := fetchAppleChats(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("fetch Apple chats: %w", err)
	}

	aggregates, markersAvailable, err := fetchAppleChatAggregates(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("read Apple chat change markers: %w", err)
	}
	// Without a store identity, markers cannot tell one database from another,
	// so every chat is read.
	storeIdentity, err := fetchAppleStoreIdentity(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("read Apple chat change markers: %w", err)
	}
	if storeIdentity == "" {
		markersAvailable, aggregates = false, nil
	}
	importContext, err := appleImportContext(
		storeIdentity, selfParticipantID, lidMap, pushNames, duplicateStanzas,
	)
	if err != nil {
		return nil, err
	}
	var previousMarkers map[int64]string
	if !opts.Full && markersAvailable {
		previousMarkers, err = imp.previousAppleChatMarkers(ctx, source, syncID, importContext)
		if err != nil {
			return nil, err
		}
	}
	nextMarkers := make(map[int64]string, len(chats))
	for _, chat := range chats {
		if marker, ok := previousMarkers[chat.RowID]; ok {
			nextMarkers[chat.RowID] = marker
		}
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}
	totalLimit := int64(opts.Limit)
	var totalAdded int64
	pendingPushNames := make(map[string]string)
	var replies []appleReply
	shared := make(sharedIDs)

	// A first import has no earlier conversation to look for.
	archiveHasMessages, err := imp.store.HasMessagesForSource(ctx, source.ID)
	if err != nil {
		return summary, fmt.Errorf("check for archived messages: %w", err)
	}

	phoneAliases := make(map[string][]string)
	addPhoneAlias := func(canonicalJID, alias string) {
		if canonicalJID == "" || alias == "" || alias == canonicalJID {
			return
		}
		if !slices.Contains(phoneAliases[canonicalJID], alias) {
			phoneAliases[canonicalJID] = append(phoneAliases[canonicalJID], alias)
		}
	}
	for identifier, phone := range lidMap {
		if phone == "" {
			continue
		}
		canonicalJID := strings.TrimPrefix(phone, "+") + "@s.whatsapp.net"
		if strings.HasSuffix(identifier, "@lid") {
			addPhoneAlias(canonicalJID, identifier)
		} else if identifier != "" {
			addPhoneAlias(canonicalJID, identifier+"@lid")
		}
	}
	for _, chat := range chats {
		if !isImportableAppleChat(chat.RawJID) || isAppleGroupJID(chat.RawJID) {
			continue
		}
		addPhoneAlias(canonicalAppleJID(chat.RawJID, lidMap), chat.RawJID)
	}
	for canonicalJID := range phoneAliases {
		slices.Sort(phoneAliases[canonicalJID])
	}

	for _, chat := range chats {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if totalLimit > 0 && totalAdded >= totalLimit {
			break
		}
		if !isImportableAppleChat(chat.RawJID) {
			continue
		}

		canonicalChatJID := canonicalAppleJID(chat.RawJID, lidMap)
		conversationType := "direct_chat"
		conversationTitle := ""
		if isAppleGroupJID(chat.RawJID) {
			conversationType = "group_chat"
			conversationTitle = chat.Name
		}
		conversationID, err := imp.store.EnsureConversationWithTypeContext(
			ctx,
			source.ID, canonicalChatJID, conversationType, conversationTitle,
		)
		if err != nil {
			return summary, fmt.Errorf("ensure Apple conversation: %w", err)
		}
		if err := imp.keepChatExcluded(ctx, source.ID, chat.RawJID, canonicalChatJID, conversationID, phoneAliases[canonicalChatJID]); err != nil {
			return summary, err
		}
		summary.ChatsProcessed++
		imp.progress.OnChatStart(canonicalChatJID, appleChatTitle(chat, lidMap), 0)

		if err := imp.store.EnsureConversationParticipantContext(
			ctx,
			conversationID, selfParticipantID, "member",
		); err != nil {
			return summary, fmt.Errorf("add self to Apple conversation: %w", err)
		}

		if isAppleGroupJID(chat.RawJID) {
			members, err := fetchAppleGroupMembers(ctx, tx, chat.RowID, hasActive)
			if err != nil {
				return summary, fmt.Errorf("fetch Apple group members: %w", err)
			}
			for _, member := range members {
				phone := applePhoneForJID(member.JID, lidMap)
				if phone == "" {
					continue
				}
				legacyName := firstNonEmptyApple(member.ContactName, member.FirstName)
				participantID, err := ensureAppleParticipant(
					ctx, imp.store, source.ID, phone, legacyName,
					participantIDs, summary,
				)
				if err != nil {
					return summary, err
				}
				if legacyName == "" {
					if pushName := applePushNameFor(pushNames, member.JID); pushName != "" {
						pendingPushNames[phone] = pushName
					}
				}
				role := "member"
				if member.IsAdmin {
					role = "admin"
				}
				if err := imp.store.EnsureConversationParticipantContext(
					ctx,
					conversationID, participantID, role,
				); err != nil {
					return summary, fmt.Errorf("add Apple group participant: %w", err)
				}
			}
		} else if phone := applePhoneForJID(chat.RawJID, lidMap); phone != "" {
			participantID, err := ensureAppleParticipant(
				ctx, imp.store, source.ID, phone, chat.Name, participantIDs, summary,
			)
			if err != nil {
				return summary, err
			}
			if strings.TrimSpace(chat.Name) == "" {
				if pushName := applePushNameFor(pushNames, chat.RawJID); pushName != "" {
					pendingPushNames[phone] = pushName
				}
			}
			if err := imp.store.EnsureConversationParticipantContext(
				ctx,
				conversationID, participantID, "member",
			); err != nil {
				return summary, fmt.Errorf("add Apple direct participant: %w", err)
			}
		}

		marker := appleChatMarker(aggregates, chat, conversationID)
		if marker != "" && previousMarkers[chat.RowID] == marker {
			imp.progress.OnChatComplete(canonicalChatJID, 0)
			continue
		}
		delete(nextMarkers, chat.RowID)
		if archiveHasMessages {
			chatMessages := appleChatMessagesNewestFirst(ctx, tx, chat.RowID, conversationID, duplicateStanzas, mediaSchema)
			if err := imp.store.CarryChatExclusionContext(ctx, source.ID, conversationID, chatMessages, sameArchivedMessage); err != nil {
				return summary, fmt.Errorf("keep policy of Apple conversation: %w", err)
			}
		}

		var afterRowID int64
		var chatAdded int64
		for {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
			if totalLimit > 0 && totalAdded >= totalLimit {
				break
			}
			// Fetch full pages even under --limit: unchanged rows don't count toward it.
			messages, err := fetchAppleMessages(
				ctx, tx, chat.RowID, afterRowID, batchSize, mediaSchema,
			)
			if err != nil {
				return summary, fmt.Errorf("fetch Apple messages: %w", err)
			}
			if len(messages) == 0 {
				break
			}

			var stanzaIDs []string
			for _, sourceMessage := range messages {
				if !appleMessageInWindow(sourceMessage, opts) {
					continue
				}
				if isImportableAppleMessage(sourceMessage, duplicateStanzas) {
					stanzaIDs = append(stanzaIDs, sourceMessage.StanzaID)
				} else if mediaSchema.hasMediaTitle && isAppleCaptionedMediaType(sourceMessage.MessageType) &&
					strings.TrimSpace(sourceMessage.StanzaID) != "" {
					if _, dup := duplicateStanzas[sourceMessage.StanzaID]; !dup {
						stanzaIDs = append(stanzaIDs, sourceMessage.StanzaID)
					}
				}
			}
			stored, err := imp.store.StoredMessagesContext(
				ctx, source.ID, appleRawFormat, stanzaIDs,
			)
			if err != nil {
				return summary, fmt.Errorf("load stored Apple messages: %w", err)
			}

			var quotedMessages []appleMessage
			for _, sourceMessage := range messages {
				if totalLimit > 0 && totalAdded >= totalLimit {
					break
				}
				afterRowID = sourceMessage.RowID
				if !appleMessageInWindow(sourceMessage, opts) {
					continue
				}
				summary.MessagesProcessed++
				importable := isImportableAppleMessage(sourceMessage, duplicateStanzas)
				clearingCaption := false
				if !importable && mediaSchema.hasMediaTitle && sourceMessage.HasMediaItem &&
					isAppleCaptionedMediaType(sourceMessage.MessageType) &&
					strings.TrimSpace(sourceMessage.StanzaID) != "" {
					if _, dup := duplicateStanzas[sourceMessage.StanzaID]; !dup {
						if _, hasStored := stored[sourceMessage.StanzaID]; hasStored {
							sourceMessage.Text = sql.NullString{}
							clearingCaption = true
						}
					}
				}
				if !importable && !clearingCaption {
					summary.MessagesSkipped++
					if isAppleMediaType(sourceMessage.MessageType) {
						summary.MediaMessagesSkipped++
					}
					continue
				}
				if importable && sourceMessage.QuotedStanzaID != "" {
					quotedMessages = append(quotedMessages, sourceMessage)
				}

				senderID, senderPhone, err := resolveAppleMessageSender(
					ctx, imp.store, source.ID, sourceMessage, chat, lidMap,
					selfParticipantID, participantIDs, summary,
				)
				if err != nil {
					return summary, err
				}
				if sourceMessage.FromMe == 0 && senderPhone != "" && sourceMessage.GroupMemberJID != "" &&
					firstNonEmptyApple(sourceMessage.GroupContact, sourceMessage.GroupFirstName) == "" {
					if pushName := applePushNameFor(pushNames, sourceMessage.GroupMemberJID); pushName != "" {
						pendingPushNames[senderPhone] = pushName
					}
				}
				if senderID.Valid {
					if err := imp.store.EnsureConversationParticipantContext(
						ctx,
						conversationID, senderID.Int64, "member",
					); err != nil {
						return summary, fmt.Errorf("add Apple message sender: %w", err)
					}
				}

				message := mapAppleMessage(
					sourceMessage, conversationID, source.ID, senderID,
				)
				rawJSON, err := json.Marshal(sourceMessage, json.Deterministic(true))
				if err != nil {
					return summary, fmt.Errorf("encode Apple message raw data: %w", err)
				}
				data := &store.MessagePersistData{
					Message:        &message,
					BodyText:       sourceMessage.Text,
					RawMIME:        rawJSON,
					RawFormat:      appleRawFormat,
					PreserveLabels: true,
					IndexStoredFTS: true,
				}
				existing, exists := stored[sourceMessage.StanzaID]
				if exists && !SameMessage(existing, &message) {
					owner := existing
					message.SourceMessageID = ReusedMessageID(sourceMessage.StanzaID, message.SentAt.Time)
					own, err := imp.store.StoredMessagesContext(ctx, source.ID, appleRawFormat, []string{message.SourceMessageID})
					if err != nil {
						return summary, fmt.Errorf("load stored Apple message: %w", err)
					}
					existing, exists = own[message.SourceMessageID]
					stored[message.SourceMessageID] = existing
					shared.add(sourceMessage.StanzaID, owner)
					if exists {
						shared.add(sourceMessage.StanzaID, existing)
					}
					if importable && sourceMessage.QuotedStanzaID != "" {
						quotedMessages[len(quotedMessages)-1].reusedID = message.SourceMessageID
					}
				}
				if clearingCaption && (!exists || !appleRawHadCaptionedMedia(existing.Raw)) {
					summary.MessagesSkipped++
					summary.MediaMessagesSkipped++
					continue
				}
				hasMediaAttachment := isAppleCaptionedMediaType(sourceMessage.MessageType) && sourceMessage.HasMediaCaption
				var mediaWrite store.AttachmentWrite
				if hasMediaAttachment {
					mediaWrite = appleMediaAttachment(sourceMessage)
				}
				if exists && existing.Matches(data.Message, data.RawMIME) {
					var unchanged bool
					if clearingCaption {
						unchanged, err = imp.store.TolerantStoredMessageContentMatchesContext(
							ctx, existing.ID, data.BodyText,
						)
					} else {
						unchanged, err = imp.store.StoredMessageContentMatchesContext(
							ctx, existing.ID, data.BodyText,
						)
					}
					if err != nil {
						return summary, fmt.Errorf("compare stored Apple message: %w", err)
					}
					if unchanged && hasMediaAttachment {
						existingAtts, err := imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, existing.ID, mediaWrite.SourcePartKey)
						if err != nil {
							return summary, fmt.Errorf("compare stored Apple attachment: %w", err)
						}
						merged := mergeAppleMediaAttachment(existingAtts, mediaWrite, sourceMessage.MediaLocalPath != "")
						if !hasStoredAttachment(existingAtts) && (len(existingAtts) != 1 || !matchesMedia(existingAtts[0], merged)) {
							unchanged = false
						}
					}
					if unchanged {
						summary.MessagesSkipped++
						continue
					}
				}
				messageID, err := imp.store.PersistMessageContext(ctx, data)
				if err != nil {
					return summary, fmt.Errorf("persist Apple message: %w", err)
				}
				if hasMediaAttachment {
					summary.AttachmentsFound++
					existingAtts, err := imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, messageID, mediaWrite.SourcePartKey)
					if err != nil {
						return summary, fmt.Errorf("read Apple attachments: %w", err)
					}
					if !hasStoredAttachment(existingAtts) {
						summary.MediaMissing++
						merged := mergeAppleMediaAttachment(existingAtts, mediaWrite, sourceMessage.MediaLocalPath != "")
						if _, err := imp.storeMedia(ctx, messageID, merged, !exists); err != nil {
							return summary, fmt.Errorf("persist Apple attachment metadata: %w", err)
						}
					}
				}
				saved := storedIdentity(messageID, &message)
				saved.Raw, saved.ReplyToMessageID = rawJSON, existing.ReplyToMessageID
				stored[message.SourceMessageID] = saved
				if message.SourceMessageID != sourceMessage.StanzaID {
					shared.add(sourceMessage.StanzaID, saved)
				}
				if exists {
					summary.MessagesUpdated++
				} else {
					summary.MessagesAdded++
				}
				chatAdded++
				totalAdded++
			}
			replies = appendAppleReplies(replies, quotedMessages, stored, duplicateStanzas)

			if err := imp.store.UpdateSyncCheckpointContext(recordCtx, syncID, &store.Checkpoint{
				MessagesProcessed: summary.MessagesProcessed,
				MessagesAdded:     summary.MessagesAdded,
				MessagesUpdated:   summary.MessagesUpdated,
				ErrorsCount:       summary.Errors,
			}); err != nil {
				return summary, fmt.Errorf("checkpoint Apple import: %w", err)
			}
			imp.progress.OnProgress(
				summary.MessagesProcessed,
				summary.MessagesAdded,
				summary.MessagesSkipped,
			)

			if len(messages) < batchSize || (totalLimit > 0 && totalAdded >= totalLimit) {
				break
			}
		}
		// A chat cut short by --limit may still hold unread changes. A date
		// window leaves older messages unwritten on purpose, so those chats
		// stay unmarked and a later unfiltered run still imports them.
		windowed := !opts.After.IsZero() || !opts.Before.IsZero()
		if marker != "" && !windowed && (totalLimit == 0 || totalAdded < totalLimit) {
			nextMarkers[chat.RowID] = marker
		}
		imp.progress.OnChatComplete(canonicalChatJID, chatAdded)
	}
	unresolvedChats, err := imp.linkAppleReplies(ctx, source.ID, replies, shared)
	if err != nil {
		return summary, err
	}
	// The limit may have left a quoted message unread in a later chat.
	if totalLimit > 0 && totalAdded >= totalLimit {
		for chatRowID := range unresolvedChats {
			delete(nextMarkers, chatRowID)
		}
	}
	for phone, pushName := range pendingPushNames {
		if _, err := ensureAppleParticipant(
			ctx, imp.store, source.ID, phone, pushName, participantIDs, summary,
		); err != nil {
			return summary, err
		}
	}

	if err := imp.store.RecomputeConversationStatsContext(ctx, source.ID); err != nil {
		return summary, fmt.Errorf("recompute Apple conversation stats: %w", err)
	}
	if markersAvailable {
		if err := imp.saveAppleChatMarkers(
			ctx, source.ID, syncID, importContext, nextMarkers,
		); err != nil {
			return summary, err
		}
	}
	summary.Duration = time.Since(startedAt)
	imp.progress.OnComplete(summary)
	return summary, nil
}

func appleHasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	return count > 0, nil
}

func fetchAppleChats(ctx context.Context, tx *sql.Tx) ([]appleChat, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT Z_PK, COALESCE(ZCONTACTJID, ''), COALESCE(ZPARTNERNAME, '')
		FROM ZWACHATSESSION
		WHERE TRIM(COALESCE(ZCONTACTJID, '')) <> ''
		ORDER BY COALESCE(ZLASTMESSAGEDATE, 0) DESC, Z_PK DESC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var chats []appleChat
	for rows.Next() {
		var chat appleChat
		if err := rows.Scan(&chat.RowID, &chat.RawJID, &chat.Name); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

func fetchAppleMessages(
	ctx context.Context,
	tx *sql.Tx,
	chatRowID, afterRowID int64,
	limit int,
	mediaSchema appleMediaSchema,
) ([]appleMessage, error) {
	metadata, mediaTitle, mediaPath, mediaSize, mediaDuration, mediaPK, mediaJoin := "NULL", "NULL", "''", "0", "0.0", "0", ""
	if mediaSchema.needsJoin() {
		mediaJoin = appleMediaJoin
		mediaPK = "COALESCE(mi.Z_PK, 0)"
		if mediaSchema.hasQuoteMetadata {
			metadata = "mi.ZMETADATA"
		}
		if mediaSchema.hasMediaTitle {
			mediaTitle = "mi.ZTITLE"
		}
		if mediaSchema.hasMediaLocalPath {
			mediaPath = "COALESCE(mi.ZMEDIALOCALPATH, '')"
		}
		if mediaSchema.hasMediaFileSize {
			mediaSize = "COALESCE(mi.ZFILESIZE, 0)"
		}
		if mediaSchema.hasMediaDuration {
			mediaDuration = "COALESCE(CAST(mi.ZMOVIEDURATION AS REAL), 0.0)"
		}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT m.Z_PK, m.ZCHATSESSION, COALESCE(m.ZSTANZAID, ''),
		       COALESCE(m.ZISFROMME, 0), m.ZMESSAGEDATE, m.ZTEXT,
		       COALESCE(m.ZMESSAGETYPE, 0), COALESCE(m.ZFROMJID, ''),
		       COALESCE(gm.ZMEMBERJID, ''), COALESCE(gm.ZCONTACTNAME, ''),
		       COALESCE(gm.ZFIRSTNAME, ''), `+metadata+`, `+mediaTitle+`,
		       `+mediaPath+`, `+mediaSize+`, `+mediaDuration+`, `+mediaPK+`
		FROM ZWAMESSAGE m
		LEFT JOIN ZWAGROUPMEMBER gm ON gm.Z_PK = m.ZGROUPMEMBER `+mediaJoin+`
		WHERE m.ZCHATSESSION = ? AND m.Z_PK > ?
		ORDER BY m.Z_PK ASC
		LIMIT ?
	`, chatRowID, afterRowID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var messages []appleMessage
	for rows.Next() {
		var message appleMessage
		var metadata []byte
		var title sql.NullString
		var mediaPath string
		var mediaSize, mediaItemPK int64
		var mediaDuration float64
		if err := rows.Scan(
			&message.RowID, &message.ChatRowID, &message.StanzaID,
			&message.FromMe, &message.MessageDate, &message.Text,
			&message.MessageType, &message.FromJID,
			&message.GroupMemberJID, &message.GroupContact,
			&message.GroupFirstName, &metadata, &title,
			&mediaPath, &mediaSize, &mediaDuration, &mediaItemPK,
		); err != nil {
			return nil, err
		}
		message.QuotedStanzaID = appleQuotedStanza(metadata)
		message.HasMediaItem = mediaItemPK > 0
		if isAppleCaptionedMediaType(message.MessageType) {
			if title.Valid && strings.TrimSpace(title.String) != "" {
				message.Text = title
				message.HasMediaCaption = true
			}
			message.MediaLocalPath = strings.TrimSpace(mediaPath)
			if mediaSize > 0 {
				message.MediaFileSize = mediaSize
			}
			if mediaDuration > 0 && !math.IsNaN(mediaDuration) && !math.IsInf(mediaDuration, 0) {
				message.MediaDuration = int64(math.Round(mediaDuration))
			}
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

// appleChatMessagesNewestFirst lists the messages of an Apple chat that the
// import can archive, without its date filter and limit.
func appleChatMessagesNewestFirst(
	ctx context.Context, tx *sql.Tx, chatRowID, conversationID int64,
	duplicateStanzas map[string]struct{}, mediaSchema appleMediaSchema,
) iter.Seq2[*store.Message, error] {
	return func(yield func(*store.Message, error) bool) {
		titleExpr, mediaJoin := "NULL", ""
		if mediaSchema.hasMedia && mediaSchema.hasMediaTitle {
			titleExpr = "mi.ZTITLE"
			mediaJoin = appleMediaJoin
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT COALESCE(m.ZSTANZAID, ''), COALESCE(m.ZISFROMME, 0), m.ZMESSAGEDATE,
			       m.ZTEXT, `+titleExpr+`, COALESCE(m.ZMESSAGETYPE, 0)
			FROM ZWAMESSAGE m `+mediaJoin+`
			WHERE m.ZCHATSESSION = ?
			ORDER BY m.Z_PK DESC`, chatRowID)
		if err != nil {
			yield(nil, fmt.Errorf("find messages of Apple chat: %w", err))
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row appleMessage
			var title sql.NullString
			if err := rows.Scan(&row.StanzaID, &row.FromMe, &row.MessageDate, &row.Text, &title, &row.MessageType); err != nil {
				yield(nil, fmt.Errorf("scan message of Apple chat: %w", err))
				return
			}
			if isAppleCaptionedMediaType(row.MessageType) && title.Valid && strings.TrimSpace(title.String) != "" {
				row.Text = title
				row.HasMediaCaption = true
			}
			if !isImportableAppleMessage(row, duplicateStanzas) {
				continue
			}
			if !yieldArchiveIDs(mapAppleMessage(row, conversationID, 0, sql.NullInt64{}), yield) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(nil, fmt.Errorf("read messages of Apple chat: %w", err))
		}
	}
}

func fetchAppleGroupMembers(
	ctx context.Context,
	tx *sql.Tx,
	chatRowID int64,
	hasActive bool,
) ([]appleGroupMember, error) {
	// ZWAGROUPMEMBER also holds rows for people who are not in the group:
	// former members and people WhatsApp only knows through a shared
	// community or contact. ZISACTIVE marks the current roster, so a group
	// with 33 members can carry 400+ rows. Senders who left are still
	// attached through their messages.
	activeFilter := ""
	if hasActive {
		activeFilter = " AND COALESCE(ZISACTIVE, 1) <> 0"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(ZMEMBERJID, ''), COALESCE(ZCONTACTNAME, ''),
		       COALESCE(ZFIRSTNAME, ''), COALESCE(ZISADMIN, 0)
		FROM ZWAGROUPMEMBER
		WHERE ZCHATSESSION = ? AND TRIM(COALESCE(ZMEMBERJID, '')) <> ''`+activeFilter+`
		ORDER BY Z_PK ASC
	`, chatRowID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var members []appleGroupMember
	for rows.Next() {
		var member appleGroupMember
		var isAdmin int
		if err := rows.Scan(
			&member.JID, &member.ContactName, &member.FirstName, &isAdmin,
		); err != nil {
			return nil, err
		}
		member.IsAdmin = isAdmin != 0
		members = append(members, member)
	}
	return members, rows.Err()
}

func fetchDuplicateAppleTextStanzas(
	ctx context.Context,
	tx *sql.Tx,
	mediaSchema appleMediaSchema,
) (map[string]struct{}, int64, error) {
	// Match importApple's iOS text (0), URL (7), and captioned media (1, 2, 8, 11) filter.
	mediaJoin := ""
	typePredicate := `COALESCE(m.ZMESSAGETYPE, 0) IN (0, 7) AND TRIM(COALESCE(m.ZTEXT, '')) <> ''`
	if mediaSchema.hasMedia && mediaSchema.hasMediaTitle {
		mediaJoin = appleMediaJoin
		typePredicate = `(
			(COALESCE(m.ZMESSAGETYPE, 0) IN (0, 7) AND TRIM(COALESCE(m.ZTEXT, '')) <> '')
			OR (COALESCE(m.ZMESSAGETYPE, 0) IN (1, 2, 8, 11) AND TRIM(COALESCE(mi.ZTITLE, '')) <> '')
		)`
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT m.ZSTANZAID, COUNT(*)
		FROM ZWAMESSAGE m
		JOIN ZWACHATSESSION c ON c.Z_PK = m.ZCHATSESSION `+mediaJoin+`
		WHERE `+typePredicate+`
		  AND TRIM(COALESCE(m.ZSTANZAID, '')) <> ''
		  AND (
		    LOWER(COALESCE(c.ZCONTACTJID, '')) LIKE '%@s.whatsapp.net'
		    OR LOWER(COALESCE(c.ZCONTACTJID, '')) LIKE '%@lid'
		    OR LOWER(COALESCE(c.ZCONTACTJID, '')) LIKE '%@g.us'
		  )
		GROUP BY m.ZSTANZAID
		HAVING COUNT(*) > 1
	`)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	duplicates := make(map[string]struct{})
	var duplicateRows int64
	for rows.Next() {
		var stanzaID string
		var count int64
		if err := rows.Scan(&stanzaID, &count); err != nil {
			return nil, 0, err
		}
		duplicates[stanzaID] = struct{}{}
		duplicateRows += count
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return duplicates, duplicateRows, nil
}

func loadAppleLIDMap(ctx context.Context, chatDBPath string) (map[string]string, error) {
	lidPath := filepath.Join(filepath.Dir(chatDBPath), "LID.sqlite")
	if _, err := os.Stat(lidPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}

	db, err := openReadOnlyDatabase(ctx, lidPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin Apple LID read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'ZWAZACCOUNT'
	`).Scan(&tableCount); err != nil {
		return nil, err
	}
	if tableCount == 0 {
		return map[string]string{}, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(ZIDENTIFIER, ''), COALESCE(ZPHONENUMBER, '')
		FROM ZWAZACCOUNT
		WHERE TRIM(COALESCE(ZIDENTIFIER, '')) <> ''
		  AND TRIM(COALESCE(ZPHONENUMBER, '')) <> ''
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	mapping := make(map[string]string)
	for rows.Next() {
		var identifier, phoneValue string
		if err := rows.Scan(&identifier, &phoneValue); err != nil {
			return nil, err
		}
		phoneValue = strings.TrimSpace(phoneValue)
		phone := NormalizePhone(strings.TrimPrefix(phoneValue, "+"), "s.whatsapp.net")
		if phone == "" {
			continue
		}
		identifier = strings.ToLower(strings.TrimSpace(identifier))
		mapping[identifier] = phone
		mapping[strings.TrimSuffix(identifier, "@lid")] = phone
	}
	return mapping, rows.Err()
}

func loadApplePushNames(
	ctx context.Context,
	tx *sql.Tx,
) (mapping map[string]string, retErr error) {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'ZWAPROFILEPUSHNAME'
	`).Scan(&tableCount); err != nil {
		return nil, fmt.Errorf("check ZWAPROFILEPUSHNAME availability: %w", err)
	}
	if tableCount == 0 {
		return map[string]string{}, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(ZJID, ''), COALESCE(ZPUSHNAME, '')
		FROM ZWAPROFILEPUSHNAME
		WHERE TRIM(COALESCE(ZJID, '')) <> ''
		  AND TRIM(COALESCE(ZPUSHNAME, '')) <> ''
		ORDER BY Z_PK ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query ZWAPROFILEPUSHNAME: %w", err)
	}
	defer func() {
		if err := rows.Close(); retErr == nil && err != nil {
			retErr = fmt.Errorf("close ZWAPROFILEPUSHNAME rows: %w", err)
		}
	}()

	mapping = make(map[string]string)
	for rows.Next() {
		var jid, pushName string
		if err := rows.Scan(&jid, &pushName); err != nil {
			return nil, fmt.Errorf("scan ZWAPROFILEPUSHNAME: %w", err)
		}
		jid = strings.ToLower(strings.TrimSpace(jid))
		pushName = strings.TrimSpace(pushName)
		if _, exists := mapping[jid]; !exists {
			mapping[jid] = pushName
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate ZWAPROFILEPUSHNAME: %w", err)
	}
	return mapping, nil
}

func resolveAppleMessageSender(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	message appleMessage,
	chat appleChat,
	lidMap map[string]string,
	selfParticipantID int64,
	participantIDs map[string]int64,
	summary *ImportSummary,
) (sql.NullInt64, string, error) {
	if message.FromMe != 0 {
		return sql.NullInt64{Int64: selfParticipantID, Valid: true}, "", nil
	}

	jid := message.GroupMemberJID
	name := firstNonEmptyApple(message.GroupContact, message.GroupFirstName)
	if jid == "" && !isAppleGroupJID(chat.RawJID) {
		jid = firstNonEmptyApple(message.FromJID, chat.RawJID)
		name = firstNonEmptyApple(name, chat.Name)
	}
	phone := applePhoneForJID(jid, lidMap)
	if phone == "" {
		return sql.NullInt64{}, "", nil
	}
	participantID, err := ensureAppleParticipant(
		ctx, s, sourceID, phone, name, participantIDs, summary,
	)
	if err != nil {
		return sql.NullInt64{}, "", err
	}
	return sql.NullInt64{Int64: participantID, Valid: true}, phone, nil
}

func ensureAppleParticipant(
	ctx context.Context,
	s *store.Store,
	sourceID int64,
	phone, displayName string,
	participantIDs map[string]int64,
	summary *ImportSummary,
) (int64, error) {
	participantID, cached := participantIDs[phone]
	if !cached || displayName != "" {
		var named bool
		var err error
		participantID, named, err = s.EnsureNamedParticipantByPhone(ctx, phone, displayName, "whatsapp")
		if err != nil {
			return 0, fmt.Errorf("ensure Apple participant: %w", err)
		}
		if named {
			// Messages stored before the name was known are indexed without it.
			if err := s.RefreshPhoneSenderFTSContext(ctx, phone, "whatsapp"); err != nil {
				return 0, fmt.Errorf("index Apple messages by sender name: %w", err)
			}
		}
	}
	if strings.TrimSpace(displayName) != "" {
		_, err := s.RecordContactObservationContext(ctx, participantID, store.ParticipantContactObservationInput{
			SourceID:      &sourceID,
			AddressKind:   store.ContactAddressDisplayName,
			OriginalValue: displayName,
			Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new(appleRawFormat)},
		})
		if err != nil {
			return 0, fmt.Errorf("record Apple participant name: %w", err)
		}
	}
	if !cached {
		participantIDs[phone] = participantID
		summary.Participants++
	}
	return participantID, nil
}

func ensureAppleSelf(
	ctx context.Context, s *store.Store, sourceID int64, opts ImportOptions,
	participantIDs map[string]int64, summary *ImportSummary,
) (int64, error) {
	id, err := ensureAppleParticipant(ctx, s, sourceID, opts.Phone, opts.DisplayName, participantIDs, summary)
	if err != nil {
		return 0, err
	}
	return observeOwnPhone(ctx, s, sourceID, id, opts.Phone)
}

// mapAppleMessage derives a stored message from an Apple row. Bump
// appleChatMarkerVersion when it or isImportableAppleMessage changes, or
// unchanged chats keep the old derivation.
func mapAppleMessage(
	message appleMessage,
	conversationID, sourceID int64,
	senderID sql.NullInt64,
) store.Message {
	sentAt := appleMessageTimestamp(message.MessageDate)
	return store.Message{
		ConversationID:          conversationID,
		SourceID:                sourceID,
		SourceMessageID:         message.StanzaID,
		MessageType:             "whatsapp",
		SentAt:                  sentAt,
		InternalDate:            sentAt,
		SenderID:                senderID,
		IsFromMe:                message.FromMe != 0,
		Snippet:                 appleMessageSnippet(message.Text),
		SizeEstimate:            int64(len(message.Text.String)),
		PreserveAttachmentStats: true,
		ArchivedAt:              time.Now(),
	}
}

func isAppleCaptionedMediaType(messageType int) bool {
	return messageType == 1 || messageType == 2 || messageType == 8 || messageType == 11
}

// appleRawHadCaptionedMedia reports whether a stored whatsapp_apple_json raw
// payload was archived as a captioned Apple media message.
func appleRawHadCaptionedMedia(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var prior struct {
		MessageType     int  `json:"message_type"`
		HasMediaCaption bool `json:"has_media_caption"`
	}
	if err := json.Unmarshal(raw, &prior); err != nil {
		return false
	}
	return prior.HasMediaCaption && isAppleCaptionedMediaType(prior.MessageType)
}

func isAppleMediaType(messageType int) bool {
	return isAppleCaptionedMediaType(messageType) || messageType == 3 || messageType == 15
}

func mapAppleMediaType(messageType int) string {
	switch messageType {
	case 1:
		return "image"
	case 2:
		return "video"
	case 3:
		return "audio"
	case 8:
		return "document"
	case 11:
		return "gif"
	case 15:
		return "sticker"
	default:
		return ""
	}
}

func appleMediaAttachment(message appleMessage) store.AttachmentWrite {
	mediaType := mapAppleMediaType(message.MessageType)
	filename := ""
	if message.MediaLocalPath != "" {
		if base := filepath.Base(message.MediaLocalPath); base != "" && base != "." && base != string(filepath.Separator) {
			filename = base
		}
	}
	filename = cmp.Or(filename, mediaType, "attachment")
	write := store.AttachmentWrite{
		SourcePartKey: "whatsapp:media",
		MediaType:     mediaType,
		Filename:      filename,
		Size:          message.MediaFileSize,
		Role:          store.AttachmentRoleStandalone,
		RoleSource:    store.AttachmentRoleSourceImporterSemantics,
	}
	if message.MediaDuration > 0 {
		write.DurationMS = message.MediaDuration * 1000
	}
	return write.Normalized()
}

// mergeAppleMediaAttachment preserves richer missing-file metadata (for example
// filename, MIME type, size, or dimensions recorded by an Android import of the
// same source) when Apple's ChatStorage.sqlite leaves those fields empty.
func mergeAppleMediaAttachment(existing []store.AttachmentRef, write store.AttachmentWrite, hasLocalPath bool) store.AttachmentWrite {
	if len(existing) != 1 {
		return write
	}
	prior := existing[0]
	if !hasLocalPath && prior.Filename != "" {
		write.Filename = prior.Filename
	}
	if write.MIMEType == "" && prior.MimeType != "" {
		write.MIMEType = prior.MimeType
	}
	if write.Size == 0 && prior.Size > 0 {
		write.Size = int64(prior.Size)
	}
	if write.Width == 0 && prior.Width > 0 {
		write.Width = prior.Width
	}
	if write.Height == 0 && prior.Height > 0 {
		write.Height = prior.Height
	}
	if write.DurationMS == 0 && prior.DurationMS > 0 {
		write.DurationMS = prior.DurationMS
	}
	return write.Normalized()
}

// isImportableAppleMessage is the import's row filter. iOS uses 0 for text,
// 7 for URL messages, and 1/2/8/11 for captioned image/video/document/GIF
// messages; these codes differ from Android. Keep this filter in sync with
// fetchDuplicateAppleTextStanzas and appleChatMessagesNewestFirst.
func isImportableAppleMessage(message appleMessage, duplicateStanzas map[string]struct{}) bool {
	if strings.TrimSpace(message.StanzaID) == "" {
		return false
	}
	isText := message.MessageType == 0 || message.MessageType == 7
	isCaptionedMedia := isAppleCaptionedMediaType(message.MessageType) && message.HasMediaCaption
	if (!isText && !isCaptionedMedia) ||
		!message.Text.Valid || strings.TrimSpace(message.Text.String) == "" {
		return false
	}
	_, duplicate := duplicateStanzas[message.StanzaID]
	return !duplicate
}

func appleMessageTimestamp(value appleTimestampValue) sql.NullTime {
	if !value.Valid || value.Seconds <= 0 ||
		math.IsNaN(value.Seconds) || math.IsInf(value.Seconds, 0) {
		return sql.NullTime{}
	}
	seconds := math.Floor(value.Seconds)
	nanoseconds := int64((value.Seconds - seconds) * float64(time.Second))
	return sql.NullTime{
		Time:  time.Unix(int64(seconds)+appleEpochOffset, nanoseconds).UTC(),
		Valid: true,
	}
}

// appleMessageInWindow reports whether the message falls within the optional
// [After, Before) window. A message without a valid timestamp is outside any
// bounded window.
func appleMessageInWindow(message appleMessage, opts ImportOptions) bool {
	if opts.After.IsZero() && opts.Before.IsZero() {
		return true
	}
	sent := appleMessageTimestamp(message.MessageDate)
	if !sent.Valid {
		return false
	}
	if !opts.After.IsZero() && sent.Time.Before(opts.After) {
		return false
	}
	if !opts.Before.IsZero() && !sent.Time.Before(opts.Before) {
		return false
	}
	return true
}

func appleMessageSnippet(text sql.NullString) sql.NullString {
	if !text.Valid || text.String == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: textcut.PrefixRunes(text.String, 100), Valid: true}
}

func isImportableAppleChat(jid string) bool {
	jid = strings.ToLower(strings.TrimSpace(jid))
	return strings.HasSuffix(jid, "@s.whatsapp.net") ||
		strings.HasSuffix(jid, "@lid") ||
		strings.HasSuffix(jid, "@g.us")
}

func isAppleGroupJID(jid string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(jid)), "@g.us")
}

func applePhoneForJID(jid string, lidMap map[string]string) string {
	jid = strings.ToLower(strings.TrimSpace(jid))
	if jid == "" {
		return ""
	}
	if strings.HasSuffix(jid, "@lid") {
		if phone := lidMap[jid]; phone != "" {
			return phone
		}
		return lidMap[strings.TrimSuffix(jid, "@lid")]
	}
	if !strings.HasSuffix(jid, "@s.whatsapp.net") {
		return ""
	}
	return NormalizePhone(strings.TrimSuffix(jid, "@s.whatsapp.net"), "s.whatsapp.net")
}

func canonicalAppleJID(jid string, lidMap map[string]string) string {
	if phone := applePhoneForJID(jid, lidMap); phone != "" {
		return strings.TrimPrefix(phone, "+") + "@s.whatsapp.net"
	}
	return strings.ToLower(strings.TrimSpace(jid))
}

func appleChatTitle(chat appleChat, lidMap map[string]string) string {
	if chat.Name != "" {
		return chat.Name
	}
	if phone := applePhoneForJID(chat.RawJID, lidMap); phone != "" {
		return phone
	}
	return chat.RawJID
}

func firstNonEmptyApple(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func applePushNameFor(pushNames map[string]string, jid string) string {
	if len(pushNames) == 0 {
		return ""
	}
	key := strings.ToLower(strings.TrimSpace(jid))
	if key == "" {
		return ""
	}
	return pushNames[key]
}
