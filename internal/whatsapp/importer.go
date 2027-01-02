package whatsapp

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
)

// Importer handles importing WhatsApp messages into the msgvault store.
type Importer struct {
	store    *store.Store
	progress ImportProgress
}

// NewImporter creates a new WhatsApp importer.
func NewImporter(s *store.Store, progress ImportProgress) *Importer {
	if progress == nil {
		progress = NullProgress{}
	}
	return &Importer{
		store:    s,
		progress: progress,
	}
}

// Import detects the WhatsApp database schema and imports its messages.
func (imp *Importer) Import(ctx context.Context, waDBPath string, opts ImportOptions) (_ *ImportSummary, retErr error) {
	startTime := time.Now()
	summary := &ImportSummary{}

	waDB, err := openReadOnlyDatabase(ctx, waDBPath)
	if err != nil {
		return nil, fmt.Errorf("open whatsapp db: %w", err)
	}
	defer func() { _ = waDB.Close() }()

	kind, err := detectDatabaseKind(ctx, waDB)
	if err != nil {
		return nil, err
	}
	if kind == databaseKindApple {
		return imp.importApple(ctx, waDB, waDBPath, opts)
	}
	if !opts.After.IsZero() || !opts.Before.IsZero() {
		return nil, errors.New("--after and --before are only supported for Apple ChatStorage.sqlite imports")
	}

	// Keep the detailed Android schema checks for compatibility with the
	// existing importer error handling.
	if err := verifyWhatsAppDB(ctx, waDB); err != nil {
		return nil, err
	}

	// Create or get the WhatsApp source.
	source, err := imp.store.GetOrCreateSourceContext(ctx, "whatsapp", opts.Phone)
	if err != nil {
		return nil, fmt.Errorf("get or create source: %w", err)
	}

	if opts.DisplayName != "" {
		_ = imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, opts.DisplayName)
	}
	summary.SourceID = source.ID

	// Start a sync run for tracking.
	syncID, err := imp.store.StartSyncContext(ctx, source.ID, "whatsapp_import")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	imp = &scoped
	var unknownReactions int
	unknownChats := make(map[int64]struct{})
	// The run record stays complete after cancellation.
	recordCtx := context.WithoutCancel(ctx)
	checkpoint := func() error {
		return imp.store.UpdateSyncCheckpointContext(recordCtx, syncID, &store.Checkpoint{
			MessagesProcessed: summary.MessagesProcessed,
			MessagesAdded:     summary.MessagesAdded,
			MessagesUpdated:   summary.MessagesUpdated,
			ErrorsCount:       summary.Errors,
		})
	}

	// Ensure we complete/fail the sync run on exit.
	defer func() {
		// Save the group last so it stays visible even on a canceled run.
		if unknownReactions > 0 {
			message := fmt.Errorf("%s in %s from members whose number isn't in the backup", countOf(unknownReactions, "reaction"), countOf(len(unknownChats), "chat"))
			summary.failures = append(summary.failures, store.ImportError{Err: message})
		}
		if err := imp.store.RecordImportFailuresContext(context.WithoutCancel(ctx), syncID, summary.failures); err != nil {
			retErr = errors.Join(retErr, err)
		}
		retErr = errors.Join(retErr, checkpoint())
		if retErr != nil {
			_ = imp.store.FailSyncContext(recordCtx, syncID, retErr.Error())
		} else {
			_ = imp.store.CompleteSyncContext(recordCtx, syncID, "")
		}
	}()

	imp.progress.OnStart()

	// Create participant for the phone owner (self).
	selfParticipantID, err := ensureSelf(ctx, imp.store, source.ID, opts)
	if err != nil {
		return nil, fmt.Errorf("ensure self participant: %w", err)
	}
	summary.Participants++

	// Fetch all chats from WhatsApp DB.
	chats, err := fetchChats(ctx, waDB)
	if err != nil {
		return nil, fmt.Errorf("fetch chats: %w", err)
	}

	// Load lid → phone mapping for resolving "lid" senders.
	lidMap, err := fetchLidMap(ctx, waDB)
	if err != nil {
		return nil, fmt.Errorf("fetch lid map: %w", err)
	}
	hasMediaCaptionCol := hasColumn(ctx, waDB, "message_media", "media_caption")
	hasTemplateTable := hasColumn(ctx, waDB, "message_template", "message_row_id") &&
		hasColumn(ctx, waDB, "message_template", "content_text_data") &&
		hasColumn(ctx, waDB, "message_template", "footer_text_data") &&
		hasColumn(ctx, waDB, "message_template_button", "message_row_id") &&
		hasColumn(ctx, waDB, "message_template_button", "text_data")
	hasUITable := hasColumn(ctx, waDB, "message_ui_elements", "message_row_id") &&
		hasColumn(ctx, waDB, "message_ui_elements", "element_content")
	hasVCardTable := hasColumn(ctx, waDB, "message_vcard", "message_row_id") &&
		hasColumn(ctx, waDB, "message_vcard", "vcard")
	hasLocationTable := hasColumn(ctx, waDB, "message_location", "message_row_id") &&
		hasColumn(ctx, waDB, "message_location", "latitude") &&
		hasColumn(ctx, waDB, "message_location", "longitude") &&
		hasColumn(ctx, waDB, "message_location", "place_name") &&
		hasColumn(ctx, waDB, "message_location", "place_address") &&
		hasColumn(ctx, waDB, "message_location", "url") &&
		hasColumn(ctx, waDB, "message_location", "live_location_final_latitude") &&
		hasColumn(ctx, waDB, "message_location", "live_location_final_longitude")
	seenMessageIDs := make(map[int64]bool)
	seenPrimaryRawBody := make(map[int64]sql.NullString)
	countedEmptyMsgIDs := make(map[int64]bool)
	changedMsgIDs := make(map[int64]bool)
	var pendingReplies []pendingAndroidReply

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}

	totalLimit := opts.Limit
	totalAdded := int64(0)

	// STARRED is created on first use so imports without stars add no label.
	starredLabelID := int64(0)

	// A first import has no earlier conversation to look for.
	archiveHasMessages, err := imp.store.HasMessagesForSource(ctx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("check for archived messages: %w", err)
	}
	sharedMessages, err := fetchSharedMessages(ctx, waDB)
	if err != nil {
		return nil, err
	}

	phoneChats := make(map[string]bool)
	phoneAliases := make(map[string][]string)
	addPhoneAlias := func(phoneConvID, alias string) {
		if phoneConvID == "" || alias == "" || alias == phoneConvID {
			return
		}
		if !slices.Contains(phoneAliases[phoneConvID], alias) {
			phoneAliases[phoneConvID] = append(phoneAliases[phoneConvID], alias)
		}
	}
	for lidRowID, mapping := range lidMap {
		if phoneConvID := resolveLidConversationID(lidRowID, lidMap); phoneConvID != "" {
			addPhoneAlias(phoneConvID, mapping.LidRawString)
		}
	}
	for _, chat := range chats {
		if !isGroupChat(chat) && chat.Server != lidServer && chat.RawString != "" {
			phoneChats[chat.RawString] = true
		} else if !isGroupChat(chat) && chat.Server == lidServer && chat.RawString != "" {
			if phoneConvID := resolveLidConversationID(chat.JIDRowID, lidMap); phoneConvID != "" {
				addPhoneAlias(phoneConvID, chat.RawString)
			}
		}
	}
	for phoneConvID := range phoneAliases {
		slices.Sort(phoneAliases[phoneConvID])
	}

	for _, chat := range chats {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Check global limit.
		if totalLimit > 0 && totalAdded >= int64(totalLimit) {
			break
		}

		summary.ChatsProcessed++

		// Map chat to conversation. When a direct chat uses a mapped @lid JID
		// and a phone-JID conversation already exists in the archive or in this
		// backup, reuse it so history and conversation policy stay together.
		sourceConvID, convType, title := mapConversation(chat)
		if !isGroupChat(chat) && chat.Server == lidServer {
			if phoneConvID := resolveLidConversationID(chat.JIDRowID, lidMap); phoneConvID != "" {
				if phoneChats[phoneConvID] {
					sourceConvID = phoneConvID
				} else if _, exists, err := imp.store.LookupConversationIDContext(ctx, source.ID, phoneConvID); err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("lookup conversation %s: %w", phoneConvID, err))
					continue
				} else if exists {
					sourceConvID = phoneConvID
				}
			}
		}
		conversationID, err := imp.store.EnsureConversationWithTypeContext(ctx, source.ID, sourceConvID, convType, title)
		if err != nil {
			summary.Errors++
			summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
			imp.progress.OnError(fmt.Errorf("ensure conversation %s: %w", sourceConvID, err))
			continue
		}
		if err := imp.keepChatExcluded(ctx, source.ID, chat.RawString, sourceConvID, conversationID, phoneAliases[sourceConvID]); err != nil {
			summary.Errors++
			imp.progress.OnError(err)
			continue
		}
		if archiveHasMessages {
			chatMessages := chatMessagesNewestFirst(ctx, waDB, chat.RowID, conversationID, sharedMessages)
			if err := imp.store.CarryChatExclusionContext(ctx, source.ID, conversationID, chatMessages, sameArchivedMessage); err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("keep policy of conversation %s: %w", sourceConvID, err))
				continue
			}
		}

		imp.progress.OnChatStart(chat.RawString, chatTitle(chat), 0)

		var peerID sql.NullInt64
		var peerPhone string
		if !isGroupChat(chat) {
			peerPhone = NormalizePhone(chat.User, chat.Server)
			if chat.Server == lidServer {
				peerPhone = resolveLidSender(sql.NullInt64{Int64: chat.JIDRowID, Valid: true}, chat.Server, lidMap)
			}
			if peerPhone != "" {
				if participantID, err := imp.store.EnsureParticipantByPhone(ctx, peerPhone, "", "whatsapp"); err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("ensure participant %s: %w", peerPhone, err))
				} else {
					peerID = sql.NullInt64{Int64: participantID, Valid: true}
					_ = imp.store.EnsureConversationParticipantContext(ctx, conversationID, participantID, "member")
					summary.Participants++
				}
			}
		} else {
			members, err := fetchGroupParticipants(ctx, waDB, chat.RawString)
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch group participants for %s: %w", sourceConvID, err))
			} else {
				for _, member := range members {
					phone := NormalizePhone(member.MemberUser, member.MemberServer)
					if member.MemberServer == lidServer {
						phone = resolveLidSender(member.MemberJIDRowID, member.MemberServer, lidMap)
					}
					if phone == "" {
						continue // Non-phone JID — skip.
					}
					participantID, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
					if err != nil {
						summary.Errors++
						continue
					}
					summary.Participants++
					role := mapGroupRole(member.Admin)
					_ = imp.store.EnsureConversationParticipantContext(ctx, conversationID, participantID, role)
				}
			}
		}

		// Track resolved sender participant IDs for participant fallback.
		// After the message loop, we ensure each sender is a conversation
		// participant — covers groups where group_participants is empty.
		chatSenderIDs := make(map[int64]struct{})

		// Process messages in batches.
		chatAdded := int64(0)
		afterID := int64(0)

		for {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			// Check global limit for this batch.
			remaining := batchSize
			if totalLimit > 0 {
				left := int64(totalLimit) - totalAdded
				if left <= 0 {
					break
				}
				if left < int64(remaining) {
					remaining = int(left)
				}
			}

			messages, err := fetchMessages(ctx, waDB, chat.RowID, afterID, remaining)
			if err != nil {
				summary.Errors++
				summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
				imp.progress.OnError(fmt.Errorf("fetch messages for chat %s after %d: %w", sourceConvID, afterID, err))
				break
			}

			if len(messages) == 0 {
				break
			}

			// Collect message row IDs for batch media/reaction/quote lookups.
			msgRowIDs := make([]int64, len(messages))
			keyIDs := make([]string, len(messages))
			for i, m := range messages {
				msgRowIDs[i] = m.RowID
				keyIDs[i] = m.KeyID
			}
			stored, err := imp.store.StoredMessagesContext(ctx, source.ID, "whatsapp_json", keyIDs)
			if err != nil {
				return nil, fmt.Errorf("load stored messages: %w", err)
			}

			// Batch-fetch media, reactions, quotes, templates, UI elements, vCards, and locations.
			var mediaFetchErr, templateFetchErr, uiFetchErr, vcardFetchErr, locationFetchErr bool
			mediaMap, err := fetchMedia(ctx, waDB, msgRowIDs)
			if err != nil {
				mediaFetchErr = true
				summary.Errors++
				summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
				imp.progress.OnError(fmt.Errorf("fetch media: %w", err))
				mediaMap = make(map[int64]waMedia)
			}

			reactionMap, err := fetchReactions(ctx, waDB, msgRowIDs)
			if err != nil {
				summary.Errors++
				summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
				imp.progress.OnError(fmt.Errorf("fetch reactions: %w", err))
				reactionMap = make(map[int64][]waReaction)
			}

			quotedMap, err := fetchQuotedMessages(ctx, waDB, msgRowIDs)
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch quoted messages: %w", err))
				quotedMap = make(map[int64]waQuoted)
			}

			templateMap, err := fetchTemplates(ctx, waDB, msgRowIDs)
			if err != nil {
				templateFetchErr = true
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch templates: %w", err))
				templateMap = make(map[int64]string)
			}

			uiMap, err := fetchUIElements(ctx, waDB, msgRowIDs)
			if err != nil {
				uiFetchErr = true
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch ui elements: %w", err))
				uiMap = make(map[int64]string)
			}

			vcardMap, err := fetchVCards(ctx, waDB, msgRowIDs)
			if err != nil {
				vcardFetchErr = true
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch vcards: %w", err))
				vcardMap = make(map[int64]string)
			}

			locationMap, err := fetchLocations(ctx, waDB, msgRowIDs)
			if err != nil {
				locationFetchErr = true
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch locations: %w", err))
				locationMap = make(map[int64]string)
			}

			for _, waMsg := range messages {
				summary.MessagesProcessed++
				afterID = waMsg.RowID

				// Skip system messages and calls.
				if isSkippedType(waMsg.MessageType) {
					summary.MessagesSkipped++
					continue
				}

				// Skip messages with empty key_id — they can't be uniquely
				// identified for upsert and would collide with each other.
				if waMsg.KeyID == "" {
					summary.MessagesSkipped++
					continue
				}

				// Resolve sender.
				var senderID sql.NullInt64
				if waMsg.FromMe == 1 {
					senderID = sql.NullInt64{Int64: selfParticipantID, Valid: true}
				} else if waMsg.SenderServer.Valid && waMsg.SenderServer.String == lidServer {
					phone := resolveLidSender(waMsg.SenderJIDRowID, waMsg.SenderServer.String, lidMap)
					if phone != "" {
						pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
						if err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("ensure sender participant %s: %w", phone, err))
						} else {
							senderID = sql.NullInt64{Int64: pid, Valid: true}
						}
					}
				} else if waMsg.SenderUser.Valid && waMsg.SenderUser.String != "" {
					phone := NormalizePhone(waMsg.SenderUser.String, waMsg.SenderServer.String)
					if phone != "" {
						pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
						if err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("ensure sender participant %s: %w", phone, err))
						} else {
							senderID = sql.NullInt64{Int64: pid, Valid: true}
						}
					}
				} else if waMsg.FromMe == 0 {
					senderID = peerID
				}

				// Track sender for participant fallback.
				if senderID.Valid {
					chatSenderIDs[senderID.Int64] = struct{}{}
				}

				media, hasMedia := mediaMap[waMsg.RowID]
				bodyText := composeAndroidMessageText(
					waMsg, media, hasMedia,
					templateMap[waMsg.RowID],
					uiMap[waMsg.RowID],
					vcardMap[waMsg.RowID],
					locationMap[waMsg.RowID],
				)

				// Build the message and determine whether it already exists.
				msg := mapMessage(waMsg, bodyText, conversationID, source.ID, senderID)
				rawJSON, rawErr := marshalWhatsAppRaw(waMsg)

				_, inOtherChat := sharedMessages[keyOf(&msg)]
				owner, exists := stored[waMsg.KeyID]
				reused := exists && !SameMessage(owner, &msg)
				archived := owner
				if reused {
					msg.SourceMessageID = ReusedMessageID(waMsg.KeyID, msg.SentAt.Time)
					rows, err := imp.store.StoredMessagesContext(ctx, source.ID, "whatsapp_json", []string{msg.SourceMessageID})
					if err != nil {
						return nil, fmt.Errorf("load stored message: %w", err)
					}
					archived, exists = rows[msg.SourceMessageID]
				}
				// A message appearing in two chats (distinct conversations or
				// phone + @lid alias chats) is owned by the first chat processed.
				// Secondary copies skip rewriting message/body/raw so replays do
				// not oscillate, while still merging any stars, media, replies,
				// edited/extended alias captions, or reactions found on the
				// secondary copy.
				secondaryCopy := exists && (seenMessageIDs[archived.ID] ||
					(inOtherChat && archived.ConversationID != 0 && archived.ConversationID != conversationID))
				if secondaryCopy {
					mergedChange := false
					if waMsg.Starred != 0 {
						if starredLabelID == 0 {
							starredLabelID, err = imp.store.EnsureLabel(ctx, source.ID, "STARRED", "STARRED", "system")
							if err != nil {
								return nil, fmt.Errorf("ensure starred label: %w", err)
							}
						}
						if labels, err := imp.store.MessageLabelIDsContext(ctx, archived.ID); err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("read labels for message %s: %w", waMsg.KeyID, err))
						} else if !slices.Contains(labels, starredLabelID) {
							if err := imp.store.LinkMessageLabel(ctx, archived.ID, starredLabelID); err != nil {
								summary.Errors++
								imp.progress.OnError(fmt.Errorf("label starred message %s: %w", waMsg.KeyID, err))
							} else {
								mergedChange = true
							}
						}
					}
					// Only merge a body/caption from a secondary copy that belongs
					// to the same conversation (e.g. a phone/@lid alias chat), never
					// across distinct conversations where one chat may be excluded.
					// Update when the secondary copy strictly extends the primary
					// copy's raw text (so replays never oscillate) and either does
					// not lose archived text or carries an explicit non-NULL media
					// caption in a complete media row.
					if archived.ConversationID == conversationID {
						explicitAliasCaption := hasMedia && !mediaFetchErr && hasMediaCaptionCol &&
							media.MediaCaption.Valid && mapMediaType(waMsg.MessageType) != "" && waMsg.MessageType != 2 &&
							!androidAuxSourceIncomplete(
								waMsg.MessageType, hasMedia,
								hasTemplateTable, templateFetchErr,
								hasUITable, uiFetchErr,
								hasVCardTable, vcardFetchErr,
								hasLocationTable, locationFetchErr,
							)
						if bodyText.Valid || (explicitAliasCaption && media.MediaCaption.String == "" && (!waMsg.TextData.Valid || waMsg.TextData.String == "")) {
							priorBody, bodyErr := imp.store.GetMessageBodyText(ctx, archived.ID)
							primaryRaw := seenPrimaryRawBody[archived.ID]
							extendsPrimary := !primaryRaw.Valid || (bodyText.Valid && androidBodyLosesArchivedText(bodyText.String, primaryRaw))
							losesArchived := priorBody != "" && androidBodyLosesArchivedText(priorBody, bodyText)
							nextBody := ""
							if bodyText.Valid {
								nextBody = bodyText.String
							}
							if bodyErr == nil && nextBody != priorBody && extendsPrimary && (!losesArchived || explicitAliasCaption) {
								updatedMsg := mapMessage(waMsg, bodyText, archived.ConversationID, source.ID, archived.SenderID)
								updatedMsg.SourceMessageID = msg.SourceMessageID
								if _, _, upsertErr := imp.store.UpsertMessageWithInsertStatusContext(ctx, &updatedMsg); upsertErr != nil {
									summary.Errors++
									imp.progress.OnError(fmt.Errorf("upsert secondary message %s: %w", waMsg.KeyID, upsertErr))
								} else if bodyUpsertErr := imp.store.UpsertMessageBodyContext(ctx, archived.ID, bodyText, sql.NullString{}); bodyUpsertErr != nil {
									summary.Errors++
									imp.progress.OnError(fmt.Errorf("upsert secondary body for message %s: %w", waMsg.KeyID, bodyUpsertErr))
								} else {
									if err := imp.store.IndexStoredMessageContext(ctx, archived.ID); err != nil {
										summary.Errors++
										imp.progress.OnError(fmt.Errorf("upsert secondary FTS for message %s: %w", waMsg.KeyID, err))
									}
									mergedChange = true
								}
							}
							if bodyText.Valid && countedEmptyMsgIDs[archived.ID] {
								summary.EmptyMessages--
								delete(countedEmptyMsgIDs, archived.ID)
							}
						}
					}
					if hasMedia {
						mediaUpdated, _ := imp.syncAndroidMedia(ctx, archived.ID, waMsg, media, opts, false, true, summary)
						if mediaUpdated {
							mergedChange = true
						}
						if countedEmptyMsgIDs[archived.ID] {
							summary.EmptyMessages--
							delete(countedEmptyMsgIDs, archived.ID)
						}
					}
					if quoted, ok := quotedMap[waMsg.RowID]; ok && archived.ConversationID == conversationID {
						replyLinked, replyChanged, resolved, err := imp.resolveAndroidReply(
							ctx, source.ID, archived.ConversationID, archived.ID, quoted.QuotedKeyID, archived.ReplyToMessageID,
						)
						if err != nil {
							return nil, fmt.Errorf("link reply: %w", err)
						}
						if replyChanged {
							archived.ReplyToMessageID = replyLinked
							mergedChange = true
						}
						if !resolved {
							pendingReplies = append(pendingReplies, pendingAndroidReply{
								messageID:      archived.ID,
								conversationID: archived.ConversationID,
								quotedKeyID:    quoted.QuotedKeyID,
								replyLinked:    replyLinked,
							})
						}
					}
					if reactions, ok := reactionMap[waMsg.RowID]; ok {
						addedRx := imp.mergeAndroidReactions(
							ctx, archived.ID, chat, reactions, selfParticipantID, lidMap,
							false, summary, &unknownReactions, unknownChats,
						)
						if addedRx > 0 {
							mergedChange = true
						}
					}
					if mergedChange {
						changedMsgIDs[archived.ID] = true
						summary.MessagesUpdated++
						chatAdded++
						totalAdded++
					} else {
						summary.MessagesSkipped++
					}
					continue
				}
				if inOtherChat && archived.ConversationID != 0 {
					msg.ConversationID = archived.ConversationID
				}

				rawBodyText := bodyText
				// Keep what the archive already has when an incomplete Android
				// database no longer supplies a footer, address, caption,
				// transcript, vCard, or text_data. Only allow clearing when
				// media_caption is explicitly set to "" on a complete media row
				// with no text_data, or when text_data itself was edited to new
				// non-empty text.
				if exists {
					textDataEdited := androidTextDataChanged(archived.Raw, waMsg.TextData) &&
						waMsg.TextData.Valid && waMsg.TextData.String != ""
					if !textDataEdited {
						priorBody, bodyErr := imp.store.GetMessageBodyText(ctx, archived.ID)
						if bodyErr == nil && priorBody != "" && androidBodyLosesArchivedText(priorBody, bodyText) {
							explicitMediaCaption := hasMedia && !mediaFetchErr && !inOtherChat &&
								hasMediaCaptionCol && media.MediaCaption.Valid &&
								mapMediaType(waMsg.MessageType) != "" && waMsg.MessageType != 2 &&
								(media.MediaCaption.String != "" || !waMsg.TextData.Valid || waMsg.TextData.String == "") &&
								!androidTextDataChanged(archived.Raw, waMsg.TextData) &&
								(!androidAuxSourceIncomplete(
									waMsg.MessageType, hasMedia,
									hasTemplateTable, templateFetchErr,
									hasUITable, uiFetchErr,
									hasVCardTable, vcardFetchErr,
									hasLocationTable, locationFetchErr,
								))
							if !explicitMediaCaption {
								bodyText = sql.NullString{String: priorBody, Valid: true}
								msg = mapMessage(waMsg, bodyText, msg.ConversationID, source.ID, senderID)
								if reused {
									msg.SourceMessageID = ReusedMessageID(waMsg.KeyID, msg.SentAt.Time)
								}
								if androidTextDataChanged(archived.Raw, waMsg.TextData) && len(archived.Raw) > 0 {
									rawJSON = archived.Raw
								}
							}
						}
					}
				}

				var messageID int64
				var inserted bool
				var messageChanged bool
				var bodyChanged bool

				if exists {
					messageID = archived.ID
					metaMatches := rawErr == nil && archived.Matches(&msg, rawJSON)
					bodyMatches, err := imp.store.TolerantStoredMessageContentMatchesContext(ctx, messageID, bodyText)
					if err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("compare stored message %s: %w", waMsg.KeyID, err))
						continue
					}
					bodyChanged = !bodyMatches
					if !metaMatches || !bodyMatches {
						var upsertErr error
						messageID, inserted, upsertErr = imp.store.UpsertMessageWithInsertStatusContext(ctx, &msg)
						if upsertErr != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("upsert message %s: %w", waMsg.KeyID, upsertErr))
							continue
						}
						messageChanged = true
					}
				} else {
					var upsertErr error
					messageID, inserted, upsertErr = imp.store.UpsertMessageWithInsertStatusContext(ctx, &msg)
					if upsertErr != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("upsert message %s: %w", waMsg.KeyID, upsertErr))
						continue
					}
					bodyChanged = true
				}

				// Store or clear message body. Clearing an emptied caption updates
				// message_bodies and invalidates FTS before re-indexing.
				if (inserted && bodyText.Valid) || (!inserted && bodyChanged) {
					if err := imp.store.UpsertMessageBodyContext(ctx, messageID, bodyText, sql.NullString{}); err != nil {
						summary.Errors++
						summary.failures = append(summary.failures, store.ImportError{Name: waMsg.KeyID, Err: err})
						imp.progress.OnError(fmt.Errorf("upsert body for message %s: %w", waMsg.KeyID, err))
						continue
					}
				}

				// Only add STARRED: an unset starred column is not evidence the
				// message was unstarred, and other labels must stay intact.
				if waMsg.Starred != 0 {
					if starredLabelID == 0 {
						starredLabelID, err = imp.store.EnsureLabel(ctx, source.ID, "STARRED", "STARRED", "system")
						if err != nil {
							return nil, fmt.Errorf("ensure starred label: %w", err)
						}
					}
					needStar := inserted
					if !needStar {
						labels, err := imp.store.MessageLabelIDsContext(ctx, messageID)
						if err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("read labels for message %s: %w", waMsg.KeyID, err))
						} else if !slices.Contains(labels, starredLabelID) {
							needStar = true
						}
					}
					if needStar {
						if err := imp.store.LinkMessageLabel(ctx, messageID, starredLabelID); err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("label starred message %s: %w", waMsg.KeyID, err))
						} else if !inserted {
							messageChanged = true
						}
					}
				}

				// Store raw JSON for re-parsing when inserted or metadata changed.
				if rawErr == nil && (inserted || messageChanged) {
					if err := imp.store.UpsertMessageRawWithFormatContext(ctx, messageID, rawJSON, "whatsapp_json"); err != nil {
						summary.Errors++
						summary.failures = append(summary.failures, store.ImportError{Name: waMsg.KeyID, Err: err})
						imp.progress.OnError(fmt.Errorf("upsert raw for message %s: %w", waMsg.KeyID, err))
					}
				}

				// Handle media/attachments. Even when the media file is missing or
				// --media-dir is omitted, archive the attachment metadata without
				// overwriting a previously stored file.
				recount := !inserted
				if hasMedia {
					var mediaUpdated bool
					mediaUpdated, recount = imp.syncAndroidMedia(ctx, messageID, waMsg, media, opts, inserted, false, summary)
					if mediaUpdated && !inserted {
						messageChanged = true
					}
				}

				if recount {
					repaired, err := imp.store.RepairMessageAttachmentStatsChangedContext(ctx, messageID)
					if err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("recompute attachment stats for message %s: %w", waMsg.KeyID, err))
					} else if repaired && !inserted {
						messageChanged = true
					}
				}

				// Handle quoted/reply messages strictly within this conversation.
				replyLinked := archived.ReplyToMessageID
				if quoted, ok := quotedMap[waMsg.RowID]; ok {
					var replyChanged, resolved bool
					replyLinked, replyChanged, resolved, err = imp.resolveAndroidReply(
						ctx, source.ID, msg.ConversationID, messageID, quoted.QuotedKeyID, replyLinked,
					)
					if err != nil {
						return nil, fmt.Errorf("link reply: %w", err)
					}
					if replyChanged && !inserted {
						messageChanged = true
					}
					if !resolved {
						pendingReplies = append(pendingReplies, pendingAndroidReply{
							messageID:      messageID,
							conversationID: msg.ConversationID,
							quotedKeyID:    quoted.QuotedKeyID,
							replyLinked:    replyLinked,
						})
					}
				}

				// Handle reactions.
				if reactions, ok := reactionMap[waMsg.RowID]; ok {
					addedRx := imp.mergeAndroidReactions(
						ctx, messageID, chat, reactions, selfParticipantID, lidMap,
						inserted, summary, &unknownReactions, unknownChats,
					)
					if addedRx > 0 && !inserted {
						messageChanged = true
					}
				}

				// FTS indexing when new or changed.
				if inserted || messageChanged || bodyChanged {
					if err := imp.store.IndexStoredMessageContext(ctx, messageID); err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("upsert FTS: %w", err))
					}
				}

				// Track for within-run duplicate and alias detection.
				seenMessageIDs[messageID] = true
				seenPrimaryRawBody[messageID] = rawBodyText
				saved := storedIdentity(messageID, &msg)
				saved.Raw = rawJSON
				saved.ReplyToMessageID = replyLinked
				if !reused {
					stored[waMsg.KeyID] = saved
				}

				isEmptyArchived := !bodyText.Valid && !hasMedia
				if isEmptyArchived && !inserted {
					if atts, attErr := imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, messageID, "whatsapp:media"); attErr == nil && len(atts) > 0 {
						isEmptyArchived = false
					}
				}

				switch {
				case inserted:
					changedMsgIDs[messageID] = true
					summary.MessagesAdded++
					chatAdded++
					totalAdded++
					if isEmptyArchived && !countedEmptyMsgIDs[messageID] {
						countedEmptyMsgIDs[messageID] = true
						summary.EmptyMessages++
					}
				case messageChanged || bodyChanged:
					changedMsgIDs[messageID] = true
					summary.MessagesUpdated++
					chatAdded++
					totalAdded++
					if isEmptyArchived && !countedEmptyMsgIDs[messageID] {
						countedEmptyMsgIDs[messageID] = true
						summary.EmptyMessages++
					}
				default:
					summary.MessagesSkipped++
				}
			}

			// Update sync run progress counters (for monitoring, not resume).
			// Resume is not implemented yet — re-running is safe due to upsert dedup.
			_ = checkpoint()

			imp.progress.OnProgress(summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesSkipped)

			// If we got fewer than requested, we've finished this chat.
			if len(messages) < remaining {
				break
			}
		}

		// Participant fallback: ensure every resolved sender is a conversation
		// participant. Covers groups where group_participants is empty (newer
		// WhatsApp versions) and any senders discovered via lid resolution.
		chatSenderIDs[selfParticipantID] = struct{}{}
		for pid := range chatSenderIDs {
			_ = imp.store.EnsureConversationParticipantContext(ctx, conversationID, pid, "member")
		}

		imp.progress.OnChatComplete(chat.RawString, chatAdded)
	}
	// Resolve in-chat replies whose targets appeared later in the same chat or
	// in an alias chat mapped to the same conversation.
	for _, pending := range pendingReplies {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_, replyChanged, _, err := imp.resolveAndroidReply(
			ctx, source.ID, pending.conversationID, pending.messageID, pending.quotedKeyID, pending.replyLinked,
		)
		if err != nil {
			return nil, fmt.Errorf("link reply: %w", err)
		}
		if replyChanged && !changedMsgIDs[pending.messageID] {
			changedMsgIDs[pending.messageID] = true
			summary.MessagesUpdated++
			if summary.MessagesSkipped > 0 {
				summary.MessagesSkipped--
			}
		}
	}
	// Update denormalised conversation counts for the WhatsApp source. Chats
	// written before a cancel stay committed, so refresh them even when the
	// import is stopping.
	if err := imp.store.RecomputeConversationStatsContext(context.WithoutCancel(ctx), source.ID); err != nil {
		imp.progress.OnError(fmt.Errorf("recompute conversation stats: %w", err))
	}
	// A cancel during the last chat's queries or writes ends its loops as
	// errors, past the cancellation checks above. Report it so the run is
	// not recorded as completed.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	summary.Duration = time.Since(startTime)
	imp.progress.OnComplete(summary)

	return summary, nil
}

// handleMediaFile attempts to find and copy a media file to content-addressed storage.
// Returns (storagePath, contentHash, storedSize). All are empty or zero if the
// file is not found.
func (imp *Importer) handleMediaFile(ctx context.Context, media waMedia, opts ImportOptions, summary *ImportSummary) (string, string, int64) {
	if opts.MediaDir == "" || opts.AttachmentsDir == "" || !media.FilePath.Valid || media.FilePath.String == "" {
		return "", "", 0
	}

	// The path comes from the backup, so it is only looked up inside the media
	// folder.
	relPath := filepath.Clean(media.FilePath.String)
	if !filepath.IsLocal(relPath) {
		relPath = filepath.Base(relPath)
	}
	candidates := []string{relPath}
	// Android stores paths relative to the parent of Media, but --media-dir
	// can point directly at Media. Prefer the original path when both exist.
	if absMediaDir, err := filepath.Abs(opts.MediaDir); err == nil && strings.EqualFold(filepath.Base(absMediaDir), "Media") {
		if subpath, ok := strings.CutPrefix(relPath, "Media"+string(filepath.Separator)); ok {
			candidates = append(candidates, subpath)
		}
	}
	candidates = append(candidates, filepath.Base(relPath))

	var file *os.File
	var info os.FileInfo
	report := func(err error) {
		failure := store.ImportError{Name: relPath, Err: err}
		summary.Errors++
		summary.failures = append(summary.failures, failure)
		imp.progress.OnError(failure)
	}
	var err, readErr error
	for _, candidate := range candidates {
		if file, info, err = fileutil.OpenRegularInDir(opts.MediaDir, candidate); err == nil {
			break
		}
		if readErr == nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			readErr = err
		}
	}
	if err != nil {
		if readErr != nil {
			report(readErr)
		} else {
			summary.MediaMissing++
		}
		return "", "", 0
	}
	defer func() { _ = file.Close() }()

	maxSize := opts.MaxMediaFileSize
	if maxSize <= 0 {
		maxSize = DefaultOptions().MaxMediaFileSize
	}
	if info.Size() > maxSize {
		summary.MediaOversized++
		report(fmt.Errorf("%d bytes (max %d)", info.Size(), maxSize))
		return "", "", 0
	}

	relStoragePath, contentHash, storedSize, err := export.StoreAttachmentFromFile(ctx, opts.AttachmentsDir, file, maxSize)
	if err != nil {
		report(err)
		// contentHash is non-empty when hashing succeeded but storage failed;
		// callers use it to attach metadata to the unstored attachment row.
		return "", contentHash, 0
	}
	return relStoragePath, contentHash, storedSize
}

// storeMedia reports whether the file and its message counts were written together.
func (imp *Importer) storeMedia(ctx context.Context, messageID int64, write store.AttachmentWrite, inserted bool) (bool, error) {
	if !inserted {
		previous, err := imp.store.MessageAttachmentsByPartKeyContext(ctx, messageID, write.SourcePartKey)
		if err != nil {
			return false, err
		}
		if len(previous) == 1 && matchesMedia(previous[0], write) {
			return false, nil
		}
	}
	err := imp.store.UpsertAttachmentRecordWithStats(ctx, messageID, write, !inserted)
	return err == nil, err
}

func matchesMedia(ref store.AttachmentRef, write store.AttachmentWrite) bool {
	return ref.Filename == write.Filename && ref.MimeType == write.MIMEType &&
		ref.StoragePath == write.StoragePath && ref.ContentHash == write.ContentHash && int64(ref.Size) == write.Size &&
		ref.MediaType == write.MediaType && ref.Width == write.Width && ref.Height == write.Height &&
		ref.DurationMS == write.DurationMS && ref.Role == write.Role && ref.RoleSource == write.RoleSource
}

func mediaMetadata(messageType int, media waMedia) store.AttachmentWrite {
	write := store.AttachmentWrite{SourcePartKey: "whatsapp:media", MediaType: mapMediaType(messageType)}
	write.Role = store.AttachmentRoleStandalone
	write.RoleSource = store.AttachmentRoleSourceImporterSemantics
	if write.MediaType == "sticker" {
		write.Role = store.AttachmentRoleSticker
		write.RoleSource = store.AttachmentRoleSourceProviderExplicit
	}
	if media.Width.Valid && media.Width.Int64 > 0 {
		write.Width = media.Width.Int64
	}
	if media.Height.Valid && media.Height.Int64 > 0 {
		write.Height = media.Height.Int64
	}
	if media.MediaDuration.Valid && media.MediaDuration.Int64 > 0 {
		write.DurationMS = media.MediaDuration.Int64 * 1000
	}
	return write.Normalized()
}

func waMediaFilename(media waMedia, mediaType string) string {
	if media.FilePath.Valid {
		if base := filepath.Base(strings.TrimSpace(media.FilePath.String)); base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	if media.MediaName.Valid {
		if name := filepath.Base(strings.TrimSpace(media.MediaName.String)); name != "" && name != "." && name != string(filepath.Separator) {
			return name
		}
	}
	return cmp.Or(mediaType, "attachment")
}

func hasStoredAttachment(refs []store.AttachmentRef) bool {
	return slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool {
		return ref.StoragePath != "" || ref.ContentHash != ""
	})
}

func hasStoredFile(refs []store.AttachmentRef) bool {
	return slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool {
		return ref.StoragePath != ""
	})
}

func mergePreservedMediaMetadata(existing []store.AttachmentRef, write store.AttachmentWrite) store.AttachmentWrite {
	if len(existing) == 0 {
		return write
	}
	prev := existing[0]
	if write.Width == 0 {
		write.Width = prev.Width
	}
	if write.Height == 0 {
		write.Height = prev.Height
	}
	if write.DurationMS == 0 {
		write.DurationMS = prev.DurationMS
	}
	return write
}

func (imp *Importer) syncAndroidMedia(
	ctx context.Context,
	messageID int64,
	waMsg waMessage,
	media waMedia,
	opts ImportOptions,
	inserted bool,
	secondaryCopy bool,
	summary *ImportSummary,
) (updated bool, recount bool) {
	recount = !inserted
	summary.AttachmentsFound++
	write := mediaMetadata(waMsg.MessageType, media)
	write.StoragePath, write.ContentHash, write.Size = imp.handleMediaFile(ctx, media, opts, summary)
	if write.StoragePath != "" {
		summary.MediaCopied++
	}
	if write.StoragePath == "" && media.FileSize.Valid && media.FileSize.Int64 > 0 {
		write.Size = media.FileSize.Int64
	}
	if media.MimeType.Valid {
		write.MIMEType = media.MimeType.String
	}
	write.Filename = waMediaFilename(media, write.MediaType)

	var existingAtts []store.AttachmentRef
	if !inserted {
		var attErr error
		existingAtts, attErr = imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, messageID, write.SourcePartKey)
		if attErr != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("read attachments for message %s: %w", waMsg.KeyID, attErr))
			return false, recount
		}
	}

	// On a secondary/alias copy, never overwrite an already-stored file or
	// rewrite primary attachment metadata when the primary copy already has an
	// attachment row and the secondary copy does not supply new file bytes.
	if secondaryCopy {
		if hasStoredAttachment(existingAtts) || (len(existingAtts) > 0 && write.StoragePath == "") {
			return false, recount
		}
	}

	// Write the full attachment record when file bytes were stored, or when
	// hashing succeeded and no stored file reference already exists (so a copy
	// failure after hashing never wipes a previously archived StoragePath).
	if write.StoragePath != "" || (write.ContentHash != "" && !hasStoredFile(existingAtts)) {
		var err error
		updated, err = imp.storeMedia(ctx, messageID, write, inserted)
		if err != nil {
			summary.Errors++
			summary.failures = append(summary.failures, store.ImportError{Name: write.Filename, Err: err})
			imp.progress.OnError(fmt.Errorf("upsert attachment for message %s: %w", waMsg.KeyID, err))
		}
		return updated, !inserted && !updated
	}

	if hasStoredAttachment(existingAtts) {
		merged := mergePreservedMediaMetadata(existingAtts, write)
		if err := imp.store.UpdateAttachmentMediaMetadataContext(ctx, messageID, merged); err != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("update attachment metadata for message %s: %w", waMsg.KeyID, err))
		} else if !inserted {
			if afterAtts, afterErr := imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, messageID, write.SourcePartKey); afterErr == nil && !slices.Equal(existingAtts, afterAtts) {
				updated = true
			}
		}
		return updated, recount
	}

	var err error
	updated, err = imp.storeMedia(ctx, messageID, write, inserted)
	if err != nil {
		summary.Errors++
		summary.failures = append(summary.failures, store.ImportError{Name: write.Filename, Err: err})
		imp.progress.OnError(fmt.Errorf("upsert attachment metadata for message %s: %w", waMsg.KeyID, err))
	}
	return updated, !inserted && !updated
}

func (imp *Importer) mergeAndroidReactions(
	ctx context.Context,
	messageID int64,
	chat waChat,
	reactions []waReaction,
	selfParticipantID int64,
	lidMap map[int64]waLidMapping,
	inserted bool,
	summary *ImportSummary,
	unknownReactions *int,
	unknownChats map[int64]struct{},
) int {
	var existingReactions []store.ReactionRef
	if !inserted {
		if byMsg, rxErr := imp.store.MessageReactionsBatchContext(ctx, []int64{messageID}); rxErr == nil {
			existingReactions = byMsg[messageID]
		}
	}
	var added int
	for _, r := range reactions {
		reactionValue := mapReaction(r)
		if reactionValue == "" {
			continue
		}

		reactorID := selfParticipantID
		if r.FromMe != 1 {
			var phone string
			if r.SenderServer.String == lidServer {
				phone = resolveLidSender(r.SenderJIDRowID, r.SenderServer.String, lidMap)
			} else {
				phone = NormalizePhone(r.SenderUser.String, r.SenderServer.String)
			}
			if phone == "" && r.FromMe == 0 && !isGroupChat(chat) {
				switch chat.Server {
				case lidServer:
					phone = resolveLidSender(sql.NullInt64{Int64: chat.JIDRowID, Valid: true}, chat.Server, lidMap)
				case "s.whatsapp.net":
					phone = NormalizePhone(chat.User, chat.Server)
				}
			}
			if phone == "" {
				summary.Errors++
				*unknownReactions++
				unknownChats[chat.RowID] = struct{}{}
				imp.progress.OnError(fmt.Errorf("skipped reaction on message %d: unknown sender", r.MessageRowID))
				continue
			}
			pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("ensure reaction sender: %w", err))
				continue
			}
			reactorID = pid
		}

		createdAt := time.Unix(r.Timestamp/1000, 0).UTC()
		// The reactions table is unique on (message_id, participant_id,
		// reaction_type, reaction_value), ignoring timestamp.
		if !inserted && slices.ContainsFunc(existingReactions, func(s store.ReactionRef) bool {
			return s.ParticipantID == reactorID && s.Type == reactionTypeEmoji && s.Value == reactionValue
		}) {
			continue
		}
		if err := imp.store.UpsertReaction(ctx, messageID, reactorID, reactionTypeEmoji, reactionValue, createdAt); err != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("upsert reaction: %w", err))
		} else {
			summary.ReactionsAdded++
			added++
			existingReactions = append(existingReactions, store.ReactionRef{
				ParticipantID: reactorID,
				Type:          reactionTypeEmoji,
				Value:         reactionValue,
				CreatedAt:     createdAt,
			})
		}
	}
	return added
}

func marshalWhatsAppRaw(waMsg waMessage) ([]byte, error) {
	raw, err := json.Marshal(waMsg, json.Deterministic(true))
	if err == nil {
		return raw, nil
	}
	// Replace invalid UTF-8 bytes so JSON v2 marshaling and PostgreSQL UTF-8
	// storage stay deterministic across replays.
	clean := waMsg
	clean.KeyID = strings.ToValidUTF8(clean.KeyID, "\uFFFD")
	if clean.SenderRawString.Valid {
		clean.SenderRawString.String = strings.ToValidUTF8(clean.SenderRawString.String, "\uFFFD")
	}
	if clean.SenderUser.Valid {
		clean.SenderUser.String = strings.ToValidUTF8(clean.SenderUser.String, "\uFFFD")
	}
	if clean.SenderServer.Valid {
		clean.SenderServer.String = strings.ToValidUTF8(clean.SenderServer.String, "\uFFFD")
	}
	if clean.TextData.Valid {
		clean.TextData.String = strings.ToValidUTF8(clean.TextData.String, "\uFFFD")
	}
	return json.Marshal(clean, json.Deterministic(true))
}

func androidTextDataChanged(priorRaw []byte, incoming sql.NullString) bool {
	if len(priorRaw) == 0 {
		return false
	}
	var prior struct {
		TextData sql.NullString `json:"text_data"`
	}
	if err := json.Unmarshal(priorRaw, &prior); err != nil {
		return false
	}
	return prior.TextData != incoming
}

func androidAuxSourceIncomplete(
	messageType int,
	hasMedia bool,
	hasTemplateTable, templateFetchErr bool,
	hasUITable, uiFetchErr bool,
	hasVCardTable, vcardFetchErr bool,
	hasLocationTable, locationFetchErr bool,
) bool {
	switch messageType {
	case 4, 14:
		return !hasVCardTable || vcardFetchErr
	case 5, 16:
		return !hasLocationTable || locationFetchErr
	case 25, 26, 27, 28, 62:
		return !hasTemplateTable || templateFetchErr
	case 45, 54, 55, 57:
		return !hasUITable || uiFetchErr
	default:
		if !hasMedia {
			return templateFetchErr || uiFetchErr
		}
		return false
	}
}

type pendingAndroidReply struct {
	messageID      int64
	conversationID int64
	quotedKeyID    string
	replyLinked    sql.NullInt64
}

// androidBodyLosesArchivedText reports whether replacing priorBody with next
// would drop previously archived text (such as a caption, template footer,
// button label, location address, place name, or voice transcript).
func androidBodyLosesArchivedText(priorBody string, next sql.NullString) bool {
	if priorBody == "" {
		return false
	}
	if !next.Valid || next.String == "" {
		return true
	}
	if next.String == priorBody {
		return false
	}
	if strings.HasPrefix(priorBody, next.String) || strings.HasSuffix(priorBody, next.String) {
		return true
	}
	priorLines := nonEmptyLines(priorBody)
	nextLines := nonEmptyLines(next.String)
	if len(nextLines) == 0 || len(nextLines) > len(priorLines) {
		return false
	}
	pi := 0
	for _, nl := range nextLines {
		matched := false
		for pi < len(priorLines) {
			pl := priorLines[pi]
			pi++
			if pl == nl ||
				(nl == "Location" && strings.HasPrefix(pl, "Location: ")) ||
				(nl == "Contact" && strings.HasPrefix(pl, "Contact: ")) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func nonEmptyLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func isReusedKeyID(sourceMessageID, keyID string) bool {
	suffix, ok := strings.CutPrefix(sourceMessageID, keyID+"@")
	if !ok || suffix == "" {
		return false
	}
	for i := range len(suffix) {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

func escapeLikePattern(s string) string {
	return strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(s)
}

// lookupConversationMessagesByKeyID returns all archived message IDs in one
// conversation whose source_message_id matches keyID or its reused form
// (keyID@<unix_seconds>).
func (imp *Importer) lookupConversationMessagesByKeyID(ctx context.Context, sourceID, conversationID int64, keyID string) ([]int64, error) {
	rows, err := imp.store.DB().QueryContext(
		ctx,
		imp.store.Rebind(`
			SELECT id, source_message_id
			FROM messages
			WHERE source_id = ? AND conversation_id = ?
			  AND (source_message_id = ? OR source_message_id LIKE ? ESCAPE '!')
		`),
		sourceID, conversationID, keyID, escapeLikePattern(keyID)+"@%",
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		var srcID string
		if err := rows.Scan(&id, &srcID); err != nil {
			return nil, err
		}
		if srcID == keyID || isReusedKeyID(srcID, keyID) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (imp *Importer) lookupMessageConversationAndSourceID(ctx context.Context, messageID int64) (int64, string, bool, error) {
	var convID int64
	var srcID string
	err := imp.store.DB().QueryRowContext(
		ctx,
		imp.store.Rebind(`SELECT conversation_id, source_message_id FROM messages WHERE id = ?`),
		messageID,
	).Scan(&convID, &srcID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return convID, srcID, true, nil
}

// resolveAndroidReply links a reply to the unambiguous matching message within
// its own conversation and repairs existing links that are provably wrong.
// It never links across chats or guesses when multiple messages in the chat
// share quotedKeyID.
func (imp *Importer) resolveAndroidReply(
	ctx context.Context,
	sourceID, conversationID, messageID int64,
	quotedKeyID string,
	replyLinked sql.NullInt64,
) (sql.NullInt64, bool, bool, error) {
	ids, err := imp.lookupConversationMessagesByKeyID(ctx, sourceID, conversationID, quotedKeyID)
	if err != nil {
		return replyLinked, false, false, err
	}
	candidates := ids[:0]
	for _, id := range ids {
		if id != messageID {
			candidates = append(candidates, id)
		}
	}

	switch len(candidates) {
	case 1:
		targetID := candidates[0]
		if !replyLinked.Valid || replyLinked.Int64 != targetID {
			if err := imp.setReplyTo(ctx, messageID, targetID); err != nil {
				return replyLinked, false, false, err
			}
			return sql.NullInt64{Int64: targetID, Valid: true}, true, true, nil
		}
		return replyLinked, false, true, nil
	case 0:
		// Target not yet archived in this conversation; do not link to another
		// chat. Only clear an existing link if its target does not even match
		// quotedKeyID.
		if replyLinked.Valid {
			_, targetSrcID, found, err := imp.lookupMessageConversationAndSourceID(ctx, replyLinked.Int64)
			if err != nil {
				return replyLinked, false, false, err
			}
			if found && targetSrcID != quotedKeyID && !isReusedKeyID(targetSrcID, quotedKeyID) {
				if err := imp.store.ClearMessageReplyContext(ctx, messageID); err != nil {
					return replyLinked, false, false, err
				}
				return sql.NullInt64{}, true, false, nil
			}
		}
		return replyLinked, false, false, nil
	default:
		// Multiple messages in this conversation share quotedKeyID; never guess.
		// If an earlier import linked this reply to a message in another chat
		// (or to an unrelated source_message_id), that link is provably wrong.
		if replyLinked.Valid {
			targetConvID, targetSrcID, found, err := imp.lookupMessageConversationAndSourceID(ctx, replyLinked.Int64)
			if err != nil {
				return replyLinked, false, false, err
			}
			if found && (targetConvID != conversationID || (targetSrcID != quotedKeyID && !isReusedKeyID(targetSrcID, quotedKeyID))) {
				if err := imp.store.ClearMessageReplyContext(ctx, messageID); err != nil {
					return replyLinked, false, false, err
				}
				return sql.NullInt64{}, true, true, nil
			}
		}
		return replyLinked, false, true, nil
	}
}

// setReplyTo sets the reply_to_message_id on a message.
func (imp *Importer) setReplyTo(ctx context.Context, messageID, replyToID int64) error {
	return imp.store.SetMessageReplyContext(ctx, messageID, replyToID)
}

// verifyWhatsAppDB checks that the database looks like a WhatsApp msgstore.db.
func verifyWhatsAppDB(ctx context.Context, db *sql.DB) error {
	// Check for the 'message' table with expected columns.
	var count int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'message'
	`).Scan(&count)
	if err != nil {
		return fmt.Errorf("check whatsapp db: %w", err)
	}
	if count == 0 {
		return errors.New("not a valid WhatsApp database: 'message' table not found")
	}

	// Check for the 'jid' table.
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'jid'
	`).Scan(&count)
	if err != nil {
		return fmt.Errorf("check whatsapp db: %w", err)
	}
	if count == 0 {
		return errors.New("not a valid WhatsApp database: 'jid' table not found")
	}

	// Check for the 'chat' table.
	err = db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'chat'
	`).Scan(&count)
	if err != nil {
		return fmt.Errorf("check whatsapp db: %w", err)
	}
	if count == 0 {
		return errors.New("not a valid WhatsApp database: 'chat' table not found")
	}

	return nil
}

// keepChatExcluded carries the user's exclusion of the chat rawID to the
// conversation of the phone number that it now belongs to.
func (imp *Importer) keepChatExcluded(ctx context.Context, sourceID int64, rawID, canonicalID string, conversationID int64, aliases []string) error {
	candidates := make([]string, 0, len(aliases)+1)
	if rawID != "" && rawID != canonicalID {
		candidates = append(candidates, rawID)
	}
	for _, alias := range aliases {
		if alias == "" || alias == canonicalID || slices.Contains(candidates, alias) {
			continue
		}
		candidates = append(candidates, alias)
	}
	for _, candidate := range candidates {
		previous, exists, err := imp.store.LookupConversationIDContext(ctx, sourceID, candidate)
		if err == nil && exists && previous != conversationID {
			err = imp.store.CarryConversationExclusionContext(ctx, previous, conversationID)
		}
		if err != nil {
			return fmt.Errorf("keep policy of conversation %s: %w", candidate, err)
		}
	}
	return nil
}

func ensureSelf(ctx context.Context, s *store.Store, sourceID int64, opts ImportOptions) (int64, error) {
	id, err := s.EnsureParticipantByPhone(ctx, opts.Phone, opts.DisplayName, "whatsapp")
	if err != nil {
		return 0, err
	}
	return observeOwnPhone(ctx, s, sourceID, id, opts.Phone)
}

func observeOwnPhone(ctx context.Context, s *store.Store, sourceID, participantID int64, phone string) (int64, error) {
	// The observation holds the standard form, which matching needs when the
	// number was typed with punctuation. Non-normalizable values stay valid as
	// account keys without a standard-form observation.
	if _, err := s.EnsurePhoneParticipantFromSourceContext(ctx, sourceID, phone, ""); err != nil && !errors.Is(err, store.ErrNormalizationRejected) {
		return 0, err
	}
	return participantID, nil
}

func countOf(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
