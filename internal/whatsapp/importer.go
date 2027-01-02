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
	seenMessageIDs := make(map[int64]bool)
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

	// Group chats by their resolved conversation JID so a direct phone chat
	// and its mapped @lid alias chat(s) are processed together as one
	// conversation, with phone chat rows always ordered ahead of @lid alias rows.
	type resolvedChatGroup struct {
		sourceConvID string
		convType     string
		title        string
		chats        []waChat
		chatRowIDs   []int64
		primaryChat  waChat
	}
	var groups []*resolvedChatGroup
	groupByConv := make(map[string]*resolvedChatGroup, len(chats))
	chatToConv := make(map[int64]string, len(chats))
	for _, chat := range chats {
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
		chatToConv[chat.RowID] = sourceConvID
		g, ok := groupByConv[sourceConvID]
		if !ok {
			g = &resolvedChatGroup{
				sourceConvID: sourceConvID,
				convType:     convType,
				title:        title,
			}
			groupByConv[sourceConvID] = g
			groups = append(groups, g)
		} else if g.title == "" && title != "" {
			g.title = title
		}
		g.chats = append(g.chats, chat)
	}
	for _, g := range groups {
		slices.SortStableFunc(g.chats, func(a, b waChat) int {
			aLid := !isGroupChat(a) && a.Server == lidServer
			bLid := !isGroupChat(b) && b.Server == lidServer
			switch {
			case !aLid && bLid:
				return -1
			case aLid && !bLid:
				return 1
			default:
				return 0
			}
		})
		g.primaryChat = g.chats[0]
		g.chatRowIDs = make([]int64, len(g.chats))
		for i, c := range g.chats {
			g.chatRowIDs[i] = c.RowID
		}
	}

	sharedMessages, err := fetchCrossConversationSharedMessages(ctx, waDB, chatToConv)
	if err != nil {
		return nil, err
	}

	for _, group := range groups {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		// Check global limit.
		if totalLimit > 0 && totalAdded >= int64(totalLimit) {
			break
		}

		sourceConvID := group.sourceConvID
		conversationID, err := imp.store.EnsureConversationWithTypeContext(ctx, source.ID, sourceConvID, group.convType, group.title)
		if err != nil {
			summary.Errors++
			summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
			imp.progress.OnError(fmt.Errorf("ensure conversation %s: %w", sourceConvID, err))
			continue
		}

		groupAliasConvIDs := make(map[int64]bool)
		for _, aliasJID := range phoneAliases[sourceConvID] {
			if aliasConvID, ok, err := imp.store.LookupConversationIDContext(ctx, source.ID, aliasJID); err == nil && ok {
				groupAliasConvIDs[aliasConvID] = true
			}
		}

		policyFailed := false
		for _, chat := range group.chats {
			if err := imp.keepChatExcluded(ctx, source.ID, chat.RawString, sourceConvID, conversationID, phoneAliases[sourceConvID]); err != nil {
				summary.Errors++
				imp.progress.OnError(err)
				policyFailed = true
				break
			}
			if archiveHasMessages {
				chatMessages := chatMessagesNewestFirst(ctx, waDB, chat.RowID, conversationID, sharedMessages)
				if err := imp.store.CarryChatExclusionContext(ctx, source.ID, conversationID, chatMessages, sameArchivedMessage); err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("keep policy of conversation %s: %w", sourceConvID, err))
					policyFailed = true
					break
				}
			}
		}
		if policyFailed {
			continue
		}

		imp.progress.OnChatStart(group.primaryChat.RawString, chatTitle(group.primaryChat), 0)

		var peerID sql.NullInt64
		if !isGroupChat(group.primaryChat) {
			var peerPhone string
			for _, chat := range group.chats {
				peerPhone = NormalizePhone(chat.User, chat.Server)
				if chat.Server == lidServer {
					peerPhone = resolveLidSender(sql.NullInt64{Int64: chat.JIDRowID, Valid: true}, chat.Server, lidMap)
				}
				if peerPhone != "" {
					break
				}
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
			members, err := fetchGroupParticipants(ctx, waDB, group.primaryChat.RawString)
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
		chatAdded := int64(0)
		consumedRowIDs := make(map[int64]bool)

		for chatIdx, chat := range group.chats {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if totalLimit > 0 && totalAdded >= int64(totalLimit) {
				break
			}
			summary.ChatsProcessed++
			otherChatRowIDs := group.chatRowIDs[chatIdx+1:]

			// Process messages in batches.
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

				// Collect active message row IDs and key IDs for batch lookups.
				msgRowIDs := make([]int64, 0, len(messages))
				keyIDs := make([]string, 0, len(messages))
				for _, m := range messages {
					if consumedRowIDs[m.RowID] || isSkippedType(m.MessageType) || m.KeyID == "" {
						continue
					}
					msgRowIDs = append(msgRowIDs, m.RowID)
					keyIDs = append(keyIDs, m.KeyID)
				}

				var aliasByKey map[messageKey][]waMessage
				if len(otherChatRowIDs) > 0 && len(keyIDs) > 0 {
					aliasByKey, err = fetchAliasMessagesByKeys(ctx, waDB, otherChatRowIDs, keyIDs)
					if err != nil {
						summary.Errors++
						summary.failures = append(summary.failures, store.ImportError{Name: sourceConvID, Err: err})
						imp.progress.OnError(fmt.Errorf("fetch alias messages for chat %s: %w", sourceConvID, err))
					} else {
						for _, aliases := range aliasByKey {
							for _, alias := range aliases {
								if !consumedRowIDs[alias.RowID] {
									msgRowIDs = append(msgRowIDs, alias.RowID)
								}
							}
						}
					}
				}

				stored, err := imp.store.StoredMessagesContext(ctx, source.ID, "whatsapp_json", keyIDs)
				if err != nil {
					return nil, fmt.Errorf("load stored messages: %w", err)
				}

				// Batch-fetch media, reactions, quotes, templates, UI elements, vCards, and locations
				// for both primary rows and any sibling alias rows matched to this batch.
				mediaMap, err := fetchMedia(ctx, waDB, msgRowIDs)
				if err != nil {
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
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("fetch templates: %w", err))
					templateMap = make(map[int64][3]string)
				}

				uiMap, err := fetchUIElements(ctx, waDB, msgRowIDs)
				if err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("fetch ui elements: %w", err))
					uiMap = make(map[int64]string)
				}

				vcardMap, err := fetchVCards(ctx, waDB, msgRowIDs)
				if err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("fetch vcards: %w", err))
					vcardMap = make(map[int64]string)
				}

				locationMap, err := fetchLocations(ctx, waDB, msgRowIDs)
				if err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("fetch locations: %w", err))
					locationMap = make(map[int64][4]string)
				}

				for _, waMsg := range messages {
					summary.MessagesProcessed++
					afterID = waMsg.RowID

					// Already folded into its primary copy in an earlier chat of this group.
					if consumedRowIDs[waMsg.RowID] {
						summary.MessagesSkipped++
						continue
					}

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

					// Collect sibling alias copies belonging to this exact message in
					// the same resolved conversation and fold their fields before writing.
					var aliases []waMessage
					if len(aliasByKey) > 0 {
						for _, alias := range aliasByKey[waMessageKey(waMsg)] {
							if alias.RowID == waMsg.RowID || consumedRowIDs[alias.RowID] {
								continue
							}
							consumedRowIDs[alias.RowID] = true
							aliases = append(aliases, alias)
						}
					}

					// Resolve sender (primary copy first, falling back to aliases).
					senderID := imp.resolveAndroidSender(ctx, waMsg, selfParticipantID, peerID, lidMap, summary)
					if !senderID.Valid {
						for _, alias := range aliases {
							if sid := imp.resolveAndroidSender(ctx, alias, selfParticipantID, peerID, lidMap, summary); sid.Valid {
								senderID = sid
								break
							}
						}
					}

					// Track sender for participant fallback.
					if senderID.Valid {
						chatSenderIDs[senderID.Int64] = struct{}{}
					}

					primaryMedia, hasPrimaryMedia := mediaMap[waMsg.RowID]
					primaryParts := extractAndroidBodyParts(
						waMsg, primaryMedia, hasPrimaryMedia,
						templateMap[waMsg.RowID],
						uiMap[waMsg.RowID],
						vcardMap[waMsg.RowID],
						locationMap[waMsg.RowID],
					)

					var aliasParts map[string]string
					var mediaCandidates []foldedAndroidMedia
					if hasPrimaryMedia {
						mediaCandidates = append(mediaCandidates, foldedAndroidMedia{
							media:       primaryMedia,
							messageType: waMsg.MessageType,
							isAlias:     false,
						})
					}
					quoted, hasQuoted := quotedMap[waMsg.RowID]
					reactions := reactionMap[waMsg.RowID]
					for _, alias := range aliases {
						if alias.Starred != 0 {
							waMsg.Starred = 1
						}
						aMedia, hasAMedia := mediaMap[alias.RowID]
						if hasAMedia {
							mediaCandidates = append(mediaCandidates, foldedAndroidMedia{
								media:       aMedia,
								messageType: alias.MessageType,
								isAlias:     true,
							})
						}
						if !hasQuoted {
							if aq, ok := quotedMap[alias.RowID]; ok {
								quoted, hasQuoted = aq, true
							}
						}
						if aRx := reactionMap[alias.RowID]; len(aRx) > 0 {
							reactions = append(reactions, aRx...)
						}
						aParts := extractAndroidBodyParts(
							alias, aMedia, hasAMedia,
							templateMap[alias.RowID],
							uiMap[alias.RowID],
							vcardMap[alias.RowID],
							locationMap[alias.RowID],
						)
						if len(aParts) > 0 {
							if aliasParts == nil {
								aliasParts = make(map[string]string, len(aParts))
							}
							for k, v := range aParts {
								if v != "" && aliasParts[k] == "" {
									aliasParts[k] = v
								}
							}
						}
					}
					hasMedia := len(mediaCandidates) > 0

					foldedParts := fillAndroidPartsFromAlias(primaryParts, aliasParts)
					bodyText := composeAndroidBodyParts(foldedParts)
					if td := foldedParts[partTextData]; td != "" && (!waMsg.TextData.Valid || waMsg.TextData.String == "") {
						waMsg.TextData = sql.NullString{String: td, Valid: true}
					}

					// Build the message and determine whether it already exists.
					msg := mapMessage(waMsg, bodyText, conversationID, source.ID, senderID)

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
					// A message shared across distinct resolved conversations is
					// owned by the first conversation processed. Secondary copies
					// skip rewriting primary text/metadata so replays do not
					// oscillate, while still merging stars, media, or reactions.
					secondaryCopy := exists && (seenMessageIDs[archived.ID] ||
						(inOtherChat && archived.ConversationID != 0 && archived.ConversationID != conversationID && !groupAliasConvIDs[archived.ConversationID]))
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
						for i, cand := range mediaCandidates {
							mediaUpdated, _ := imp.syncAndroidMedia(ctx, archived.ID, waMsg.KeyID, cand.messageType, cand.media, opts, false, true, i == 0, summary)
							if mediaUpdated {
								mergedChange = true
							}
							if countedEmptyMsgIDs[archived.ID] {
								summary.EmptyMessages--
								delete(countedEmptyMsgIDs, archived.ID)
							}
						}
						if hasQuoted && archived.ConversationID == conversationID {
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
						if len(reactions) > 0 {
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
					if inOtherChat && archived.ConversationID != 0 && !groupAliasConvIDs[archived.ConversationID] {
						msg.ConversationID = archived.ConversationID
					}

					waMsg.BodyParts = foldedParts
					if exists {
						priorBody, bodyErr := imp.store.GetMessageBodyText(ctx, archived.ID)
						if bodyErr == nil {
							var priorRaw waMessage
							hasPriorRaw := len(archived.Raw) > 0 && json.Unmarshal(archived.Raw, &priorRaw) == nil
							mergedBody, mergedParts := resolveAndroidBodyForArchived(priorRaw, hasPriorRaw, priorBody, primaryParts, aliasParts)
							bodyText = mergedBody
							waMsg.BodyParts = mergedParts
							if td := mergedParts[partTextData]; td != "" {
								waMsg.TextData = sql.NullString{String: td, Valid: true}
							} else if len(mergedParts) == 0 && hasPriorRaw && priorRaw.TextData.Valid && priorRaw.TextData.String != "" {
								waMsg.TextData = priorRaw.TextData
							} else {
								waMsg.TextData = sql.NullString{}
							}
							msg = mapMessage(waMsg, bodyText, msg.ConversationID, source.ID, senderID)
							if reused {
								msg.SourceMessageID = ReusedMessageID(waMsg.KeyID, msg.SentAt.Time)
							}
						}
					}
					rawJSON, rawErr := marshalWhatsAppRaw(waMsg)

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
					for i, cand := range mediaCandidates {
						var mediaUpdated, candRecount bool
						if !cand.isAlias {
							mediaUpdated, candRecount = imp.syncAndroidMedia(ctx, messageID, waMsg.KeyID, cand.messageType, cand.media, opts, inserted, false, i == 0, summary)
						} else {
							mediaUpdated, candRecount = imp.syncAndroidMedia(ctx, messageID, waMsg.KeyID, cand.messageType, cand.media, opts, inserted && i == 0, true, i == 0, summary)
						}
						recount = recount && candRecount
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
					if hasQuoted {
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
					if len(reactions) > 0 {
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
		}

		// Participant fallback: ensure every resolved sender is a conversation
		// participant. Covers groups where group_participants is empty (newer
		// WhatsApp versions) and any senders discovered via lid resolution.
		chatSenderIDs[selfParticipantID] = struct{}{}
		for pid := range chatSenderIDs {
			_ = imp.store.EnsureConversationParticipantContext(ctx, conversationID, pid, "member")
		}

		imp.progress.OnChatComplete(group.primaryChat.RawString, chatAdded)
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

func (imp *Importer) resolveAndroidSender(
	ctx context.Context,
	waMsg waMessage,
	selfParticipantID int64,
	peerID sql.NullInt64,
	lidMap map[int64]waLidMapping,
	summary *ImportSummary,
) sql.NullInt64 {
	if waMsg.FromMe == 1 {
		return sql.NullInt64{Int64: selfParticipantID, Valid: true}
	}
	if waMsg.SenderServer.Valid && waMsg.SenderServer.String == lidServer {
		phone := resolveLidSender(waMsg.SenderJIDRowID, waMsg.SenderServer.String, lidMap)
		if phone != "" {
			pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("ensure sender participant %s: %w", phone, err))
			} else {
				return sql.NullInt64{Int64: pid, Valid: true}
			}
		}
		return sql.NullInt64{}
	}
	if waMsg.SenderUser.Valid && waMsg.SenderUser.String != "" {
		phone := NormalizePhone(waMsg.SenderUser.String, waMsg.SenderServer.String)
		if phone != "" {
			pid, err := imp.store.EnsureParticipantByPhone(ctx, phone, "", "whatsapp")
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("ensure sender participant %s: %w", phone, err))
			} else {
				return sql.NullInt64{Int64: pid, Valid: true}
			}
		}
		return sql.NullInt64{}
	}
	if waMsg.FromMe == 0 {
		return peerID
	}
	return sql.NullInt64{}
}

type foldedAndroidMedia struct {
	media       waMedia
	messageType int
	isAlias     bool
}

func (imp *Importer) syncAndroidMedia(
	ctx context.Context,
	messageID int64,
	keyID string,
	messageType int,
	media waMedia,
	opts ImportOptions,
	inserted bool,
	secondaryCopy bool,
	countFound bool,
	summary *ImportSummary,
) (updated bool, recount bool) {
	recount = !inserted
	if countFound {
		summary.AttachmentsFound++
	}
	write := mediaMetadata(messageType, media)

	var existingAtts []store.AttachmentRef
	if !inserted {
		var attErr error
		existingAtts, attErr = imp.store.MessageAttachmentsByPartKeyOrUnkeyedContext(ctx, messageID, write.SourcePartKey)
		if attErr != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("read attachments for message %s: %w", keyID, attErr))
			return false, recount
		}
		// On a secondary/alias copy, never replace an already-stored file.
		if secondaryCopy && hasStoredFile(existingAtts) {
			return false, recount
		}
	}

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

	// On a secondary/alias copy, never rewrite primary attachment metadata when
	// the primary copy already has an attachment row and the alias copy did not
	// store new file bytes.
	if secondaryCopy && len(existingAtts) > 0 && write.StoragePath == "" {
		return false, recount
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
			imp.progress.OnError(fmt.Errorf("upsert attachment for message %s: %w", keyID, err))
		}
		return updated, !inserted && !updated
	}

	if hasStoredAttachment(existingAtts) {
		merged := mergePreservedMediaMetadata(existingAtts, write)
		if err := imp.store.UpdateAttachmentMediaMetadataContext(ctx, messageID, merged); err != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("update attachment metadata for message %s: %w", keyID, err))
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
		imp.progress.OnError(fmt.Errorf("upsert attachment metadata for message %s: %w", keyID, err))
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
	if len(clean.BodyParts) > 0 {
		bp := make(map[string]string, len(clean.BodyParts))
		for k, v := range clean.BodyParts {
			if v != "" {
				bp[k] = strings.ToValidUTF8(v, "\uFFFD")
			}
		}
		clean.BodyParts = bp
	}
	return json.Marshal(clean, json.Deterministic(true))
}

func resolveAndroidBodyForArchived(
	priorRaw waMessage,
	hasPriorRaw bool,
	priorBody string,
	primaryParts, aliasParts map[string]string,
) (sql.NullString, map[string]string) {
	if hasPriorRaw && len(priorRaw.BodyParts) > 0 {
		merged := mergeAndroidBodyParts(priorRaw.BodyParts, primaryParts)
		merged = fillAndroidPartsFromAlias(merged, aliasParts)
		return composeAndroidBodyParts(merged), merged
	}
	// Legacy archive where parts were stored only as one combined body.
	folded := fillAndroidPartsFromAlias(primaryParts, aliasParts)
	if priorBody == "" {
		return composeAndroidBodyParts(folded), folded
	}
	if androidLegacyMainFieldPresent(primaryParts) {
		return composeAndroidBodyParts(folded), folded
	}
	primaryBody := composeAndroidBodyParts(primaryParts)
	if primaryBody.Valid && primaryBody.String == priorBody {
		return composeAndroidBodyParts(folded), folded
	}
	return sql.NullString{String: priorBody, Valid: true}, nil
}

type pendingAndroidReply struct {
	messageID      int64
	conversationID int64
	quotedKeyID    string
	replyLinked    sql.NullInt64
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

// resolveAndroidReply links an unlinked reply to the unambiguous matching
// message within its own conversation. It never clears or changes a saved
// reply link, links across chats, or guesses when multiple messages in the
// chat share quotedKeyID.
func (imp *Importer) resolveAndroidReply(
	ctx context.Context,
	sourceID, conversationID, messageID int64,
	quotedKeyID string,
	replyLinked sql.NullInt64,
) (sql.NullInt64, bool, bool, error) {
	if replyLinked.Valid {
		return replyLinked, false, true, nil
	}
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

	if len(candidates) == 1 {
		targetID := candidates[0]
		if err := imp.setReplyTo(ctx, messageID, targetID); err != nil {
			return replyLinked, false, false, err
		}
		return sql.NullInt64{Int64: targetID, Valid: true}, true, true, nil
	}
	// Either no target in this conversation yet (0) or multiple messages share
	// quotedKeyID (>1). Never link across chats or guess.
	return replyLinked, false, len(candidates) > 1, nil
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
