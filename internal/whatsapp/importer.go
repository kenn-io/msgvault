package whatsapp

import (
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

	// Fetch all chats (including hidden chats) so ownership and cross-chat
	// duplicate detection see hidden chats before visible chats are imported.
	allChats, err := fetchAllChats(ctx, waDB)
	if err != nil {
		return nil, fmt.Errorf("fetch chats: %w", err)
	}

	// Load lid → phone mapping for resolving "lid" senders.
	lidMap, err := fetchLidMap(ctx, waDB)
	if err != nil {
		return nil, fmt.Errorf("fetch lid map: %w", err)
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}

	// Track key_id → message_id for reply threading within each conversation.
	// Scoped per conversation to bound memory; cross-chat quotes won't thread
	// but that's rare and the quoted text is still in the message body.
	keyIDToMsgID := make(map[string]int64)
	shared := make(sharedIDs)
	seenMessageIDs := make(map[int64]bool)

	totalLimit := opts.Limit
	totalAdded := int64(0)

	// STARRED is created on first use so imports without stars add no label.
	starredLabelID := int64(0)

	// A first import has no earlier conversation to look for.
	archiveHasMessages, err := imp.store.HasMessagesForSource(ctx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("check for archived messages: %w", err)
	}

	plan, err := planAndroidOwnership(ctx, imp.store, source.ID, waDB, allChats, lidMap)
	if err != nil {
		return nil, err
	}

	for _, group := range plan.groups {
		// Clear reply map per resolved conversation to prevent unbounded growth.
		clear(keyIDToMsgID)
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
		for _, aliasJID := range plan.phoneAliases[sourceConvID] {
			if aliasConvID, ok, err := imp.store.LookupConversationIDContext(ctx, source.ID, aliasJID); err == nil && ok {
				groupAliasConvIDs[aliasConvID] = true
			}
		}

		policyFailed := false
		for _, chat := range group.chats {
			if err := imp.keepChatExcluded(ctx, source.ID, chat.RawString, sourceConvID, conversationID, plan.phoneAliases[sourceConvID]); err != nil {
				summary.Errors++
				imp.progress.OnError(err)
				policyFailed = true
				break
			}
			if archiveHasMessages {
				chatMessages := chatMessagesNewestFirst(ctx, waDB, chat.RowID, conversationID, plan.sharedMessages)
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

				// Collect message row IDs for batch media/reaction/quote lookups,
				// including sibling visible alias rows from later chats in this group.
				msgRowIDs := make([]int64, 0, len(messages))
				keyIDs := make([]string, len(messages))
				for i, m := range messages {
					msgRowIDs = append(msgRowIDs, m.RowID)
					keyIDs[i] = m.KeyID
				}
				var aliasByKey map[messageKey][]waMessage
				if len(otherChatRowIDs) > 0 {
					aliasByKey, err = fetchAliasMessagesByKeys(ctx, waDB, otherChatRowIDs, keyIDs)
					if err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("fetch alias messages for %s: %w", sourceConvID, err))
						aliasByKey = nil
					} else {
						for _, list := range aliasByKey {
							for _, alias := range list {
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

				// Batch-fetch media, reactions, and quotes.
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

				for _, waMsg := range messages {
					summary.MessagesProcessed++
					afterID = waMsg.RowID

					// Already folded into its primary copy in an earlier visible chat of this group.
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

					// Fold sibling visible alias copies belonging to this exact message
					// in the same resolved conversation before writing.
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
					folded := foldAndroidAliasMessages(waMsg, aliases, mediaMap, quotedMap, reactionMap)
					waMsg = folded.msg

					// Resolve sender (primary copy first, falling back to aliases).
					var senderID sql.NullInt64
					for _, row := range folded.senderRows {
						if sid := imp.resolveAndroidSender(ctx, row, selfParticipantID, peerID, lidMap, summary); sid.Valid {
							senderID = sid
							break
						}
					}

					// Track sender for participant fallback.
					if senderID.Valid {
						chatSenderIDs[senderID.Int64] = struct{}{}
					}

					// Build and check ownership before writing.
					msg := mapMessage(waMsg, folded.caption, conversationID, source.ID, senderID)
					_, inOtherChat := plan.sharedMessages[keyOf(&msg)]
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
					// A message shared across distinct resolved conversations (including
					// hidden chats) stays owned by its existing archived conversation.
					// Secondary copies leave ownership, body, sender, and raw metadata
					// intact and only apply non-destructive additive updates.
					secondaryCopy := exists && (seenMessageIDs[archived.ID] ||
						(inOtherChat && archived.ConversationID != 0 && archived.ConversationID != conversationID && !groupAliasConvIDs[archived.ConversationID]))
					if secondaryCopy {
						if waMsg.Starred != 0 {
							if starredLabelID == 0 {
								starredLabelID, err = imp.store.EnsureLabel(ctx, source.ID, "STARRED", "STARRED", "system")
								if err != nil {
									return nil, fmt.Errorf("ensure starred label: %w", err)
								}
							}
							if err := imp.store.LinkMessageLabel(ctx, archived.ID, starredLabelID); err != nil {
								summary.Errors++
								imp.progress.OnError(fmt.Errorf("label starred message %s: %w", waMsg.KeyID, err))
							}
						}
						if len(folded.media) > 0 {
							existingAtts, attErr := imp.store.MessageAttachmentsByPartKeyContext(ctx, archived.ID, "whatsapp:media")
							if attErr == nil && !hasStoredFile(existingAtts) {
								for _, cand := range folded.media {
									if imp.copyAndroidMedia(ctx, archived.ID, waMsg, cand, opts, false, false, summary) {
										break
									}
								}
							}
						}
						imp.addAndroidReactions(ctx, archived.ID, chat, folded.reactions, selfParticipantID, lidMap, summary, &unknownReactions, unknownChats)
						summary.MessagesSkipped++
						continue
					}

					// A message in two distinct conversations stays in its existing
					// archived conversation so policy and replies stay together.
					if inOtherChat && archived.ConversationID != 0 && !groupAliasConvIDs[archived.ConversationID] {
						msg.ConversationID = archived.ConversationID
					}
					messageID, inserted, err := imp.store.UpsertMessageWithInsertStatusContext(ctx, &msg)
					if err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("upsert message %s: %w", waMsg.KeyID, err))
						continue
					}
					seenMessageIDs[messageID] = true

					// Track for reply threading.
					if reused {
						shared.add(waMsg.KeyID, owner, storedIdentity(messageID, &msg))
					} else {
						stored[waMsg.KeyID] = storedIdentity(messageID, &msg)
						keyIDToMsgID[waMsg.KeyID] = messageID
					}

					summary.MessagesAdded++
					chatAdded++
					totalAdded++

					// Store message body.
					if folded.bodyText.Valid {
						_ = imp.store.UpsertMessageBodyContext(ctx, messageID, folded.bodyText, sql.NullString{})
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
						if err := imp.store.LinkMessageLabel(ctx, messageID, starredLabelID); err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("label starred message %s: %w", waMsg.KeyID, err))
						}
					}

					// Store raw JSON for re-parsing.
					rawJSON, err := json.Marshal(waMsg, json.Deterministic(true))
					if err == nil {
						_ = imp.store.UpsertMessageRawWithFormatContext(ctx, messageID, rawJSON, "whatsapp_json")
					}

					// Handle media/attachments (primary first, falling back to alias).
					recount := !inserted
					mediaStored := false
					for i, cand := range folded.media {
						if i == 0 {
							updated, storedFile := imp.syncPrimaryAndroidMedia(ctx, messageID, waMsg, cand, opts, inserted, summary)
							recount = !inserted && !updated
							mediaStored = storedFile
						} else if !mediaStored {
							if imp.copyAndroidMedia(ctx, messageID, waMsg, cand, opts, inserted, false, summary) {
								mediaStored = true
								recount = false
							}
						}
					}

					if recount {
						if err := imp.store.RepairMessageAttachmentStatsContext(ctx, messageID); err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("recompute attachment stats for message %s: %w", waMsg.KeyID, err))
						}
					}

					// Handle quoted/reply messages.
					if folded.hasQuoted {
						// The target is 0 if two messages have the ID and the quoted one is not certain.
						replyToMsgID, found := shared.target(folded.quoted.QuotedKeyID, msg.ConversationID)
						if !found {
							replyToMsgID, found = keyIDToMsgID[folded.quoted.QuotedKeyID]
						}
						if !found {
							// It can be in the archive from a previous import run or another chat.
							if dbMsgID, lookupErr := imp.lookupMessageByKeyID(ctx, source.ID, folded.quoted.QuotedKeyID); lookupErr == nil {
								replyToMsgID = dbMsgID
							}
						}
						if replyToMsgID > 0 {
							if err := imp.setReplyTo(ctx, messageID, replyToMsgID); err != nil {
								return nil, fmt.Errorf("link reply: %w", err)
							}
						}
					}

					// Handle reactions.
					imp.addAndroidReactions(ctx, messageID, chat, folded.reactions, selfParticipantID, lidMap, summary, &unknownReactions, unknownChats)

					// FTS indexing.
					if err := imp.store.IndexStoredMessageContext(ctx, messageID); err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("upsert FTS: %w", err))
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

// lookupMessageByKeyID looks up a previously imported message by its WhatsApp key_id.
// Returns 0 if not found.
func (imp *Importer) lookupMessageByKeyID(ctx context.Context, sourceID int64, keyID string) (int64, error) {
	var msgID int64
	err := imp.store.DB().QueryRowContext(
		ctx,
		imp.store.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		sourceID, keyID,
	).Scan(&msgID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return msgID, err
}

func hasStoredFile(refs []store.AttachmentRef) bool {
	return slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool {
		return ref.StoragePath != ""
	})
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

func (imp *Importer) syncPrimaryAndroidMedia(
	ctx context.Context,
	messageID int64,
	waMsg waMessage,
	media waMedia,
	opts ImportOptions,
	inserted bool,
	summary *ImportSummary,
) (updated bool, storedFile bool) {
	summary.AttachmentsFound++
	write := mediaMetadata(waMsg.MessageType, media)
	write.StoragePath, write.ContentHash, write.Size = imp.handleMediaFile(ctx, media, opts, summary)
	if write.StoragePath != "" {
		summary.MediaCopied++
		storedFile = true
	}
	if write.ContentHash != "" {
		if write.StoragePath == "" && media.FileSize.Valid {
			write.Size = media.FileSize.Int64
		}
		if media.MimeType.Valid {
			write.MIMEType = media.MimeType.String
		}
		if media.FilePath.Valid {
			write.Filename = filepath.Base(media.FilePath.String)
		}
		var err error
		updated, err = imp.storeMedia(ctx, messageID, write, inserted)
		if err != nil {
			summary.Errors++
			summary.failures = append(summary.failures, store.ImportError{Name: write.Filename, Err: err})
			imp.progress.OnError(fmt.Errorf("upsert attachment for message %s: %w", waMsg.KeyID, err))
		}
		return updated, storedFile
	}
	if err := imp.store.UpdateAttachmentMediaMetadataContext(ctx, messageID, write); err != nil {
		summary.Errors++
		imp.progress.OnError(fmt.Errorf("update attachment metadata for message %s: %w", waMsg.KeyID, err))
	}
	return false, false
}

func (imp *Importer) copyAndroidMedia(
	ctx context.Context,
	messageID int64,
	waMsg waMessage,
	media waMedia,
	opts ImportOptions,
	inserted bool,
	countFound bool,
	summary *ImportSummary,
) bool {
	if countFound {
		summary.AttachmentsFound++
	}
	write := mediaMetadata(waMsg.MessageType, media)
	write.StoragePath, write.ContentHash, write.Size = imp.handleMediaFile(ctx, media, opts, summary)
	if write.StoragePath != "" {
		summary.MediaCopied++
	}
	if write.ContentHash == "" {
		return false
	}
	if write.StoragePath == "" && media.FileSize.Valid {
		write.Size = media.FileSize.Int64
	}
	if media.MimeType.Valid {
		write.MIMEType = media.MimeType.String
	}
	if media.FilePath.Valid {
		write.Filename = filepath.Base(media.FilePath.String)
	}
	if _, err := imp.storeMedia(ctx, messageID, write, inserted); err != nil {
		summary.Errors++
		summary.failures = append(summary.failures, store.ImportError{Name: write.Filename, Err: err})
		imp.progress.OnError(fmt.Errorf("upsert attachment for message %s: %w", waMsg.KeyID, err))
		return false
	}
	return write.StoragePath != ""
}

func (imp *Importer) addAndroidReactions(
	ctx context.Context,
	messageID int64,
	chat waChat,
	reactions []waReaction,
	selfParticipantID int64,
	lidMap map[int64]waLidMapping,
	summary *ImportSummary,
	unknownReactions *int,
	unknownChats map[int64]struct{},
) {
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
		if err := imp.store.UpsertReaction(ctx, messageID, reactorID, reactionTypeEmoji, reactionValue, createdAt); err != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("upsert reaction: %w", err))
		} else {
			summary.ReactionsAdded++
		}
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
