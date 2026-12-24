package whatsapp

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/export"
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
func (imp *Importer) Import(ctx context.Context, waDBPath string, opts ImportOptions) (*ImportSummary, error) {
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
	source, err := imp.store.GetOrCreateSource("whatsapp", opts.Phone)
	if err != nil {
		return nil, fmt.Errorf("get or create source: %w", err)
	}

	if opts.DisplayName != "" {
		_ = imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, opts.DisplayName)
	}
	summary.SourceID = source.ID

	// Start a sync run for tracking.
	syncID, err := imp.store.StartSync(source.ID, "whatsapp_import")
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	imp = &scoped

	// Ensure we complete/fail the sync run on exit.
	var syncErr error
	defer func() {
		if syncErr != nil {
			_ = imp.store.FailSync(syncID, syncErr.Error())
		} else {
			_ = imp.store.CompleteSync(syncID, "")
		}
	}()

	imp.progress.OnStart()

	// Create participant for the phone owner (self).
	selfParticipantID, err := imp.store.EnsureParticipantByPhone(ctx, opts.Phone, opts.DisplayName, "whatsapp")
	if err != nil {
		syncErr = err
		return nil, fmt.Errorf("ensure self participant: %w", err)
	}
	summary.Participants++

	// Fetch all chats from WhatsApp DB.
	chats, err := fetchChats(ctx, waDB)
	if err != nil {
		syncErr = err
		return nil, fmt.Errorf("fetch chats: %w", err)
	}

	// Load lid → phone mapping for resolving "lid" senders.
	lidMap, err := fetchLidMap(ctx, waDB)
	if err != nil {
		syncErr = err
		return nil, fmt.Errorf("fetch lid map: %w", err)
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = 1000
	}

	// Track key_id → message_id for reply threading within each chat.
	// Scoped per chat to bound memory; cross-chat quotes won't thread
	// but that's rare and the quoted text is still in the message body.
	keyIDToMsgID := make(map[string]int64)
	shared := make(sharedIDs)

	totalLimit := opts.Limit
	totalAdded := int64(0)

	// STARRED is created on first use so imports without stars add no label.
	starredLabelID := int64(0)

	for _, chat := range chats {
		// Clear reply map per chat to prevent unbounded growth.
		clear(keyIDToMsgID)
		if ctx.Err() != nil {
			syncErr = ctx.Err()
			return nil, ctx.Err()
		}

		// Check global limit.
		if totalLimit > 0 && totalAdded >= int64(totalLimit) {
			break
		}

		summary.ChatsProcessed++

		// Map chat to conversation.
		sourceConvID, convType, title := mapConversation(chat)
		conversationID, err := imp.store.EnsureConversationWithTypeContext(ctx, source.ID, sourceConvID, convType, title)
		if err != nil {
			summary.Errors++
			imp.progress.OnError(fmt.Errorf("ensure conversation %s: %w", sourceConvID, err))
			continue
		}

		imp.progress.OnChatStart(chat.RawString, chatTitle(chat), 0)

		var peerID sql.NullInt64
		var peerPhone string
		if !isGroupChat(chat) {
			peerPhone = NormalizePhone(chat.User, chat.Server)
			if chat.Server == "lid" {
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
					if member.MemberServer == "lid" {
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
				syncErr = ctx.Err()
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
				syncErr = err
				return nil, fmt.Errorf("load stored messages: %w", err)
			}

			// Batch-fetch media, reactions, and quotes.
			mediaMap, err := fetchMedia(ctx, waDB, msgRowIDs)
			if err != nil {
				summary.Errors++
				imp.progress.OnError(fmt.Errorf("fetch media: %w", err))
				mediaMap = make(map[int64]waMedia)
			}

			reactionMap, err := fetchReactions(ctx, waDB, msgRowIDs)
			if err != nil {
				summary.Errors++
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
				} else if waMsg.SenderServer.Valid && waMsg.SenderServer.String == "lid" {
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

				// Build and upsert the message.
				msg := mapMessage(waMsg, mediaMap[waMsg.RowID].MediaCaption, conversationID, source.ID, senderID)
				owner, exists := stored[waMsg.KeyID]
				reused := exists && !SameMessage(owner, &msg)
				if reused {
					msg.SourceMessageID = ReusedMessageID(waMsg.KeyID, msg.SentAt.Time)
				}
				messageID, err := imp.store.UpsertMessageContext(ctx, &msg)
				if err != nil {
					summary.Errors++
					imp.progress.OnError(fmt.Errorf("upsert message %s: %w", waMsg.KeyID, err))
					continue
				}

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
				bodyText := sql.NullString{}
				if waMsg.TextData.Valid && waMsg.TextData.String != "" {
					bodyText = waMsg.TextData
				}
				// Check for media caption as additional body text.
				if media, ok := mediaMap[waMsg.RowID]; ok {
					if media.MediaCaption.Valid && media.MediaCaption.String != "" {
						if bodyText.Valid && bodyText.String != "" {
							// Append caption to body.
							bodyText.String += "\n\n" + media.MediaCaption.String
						} else {
							bodyText = media.MediaCaption
						}
					}
				}
				if bodyText.Valid {
					_ = imp.store.UpsertMessageBodyContext(ctx, messageID, bodyText, sql.NullString{})
				}

				// Only add STARRED: an unset starred column is not evidence the
				// message was unstarred, and other labels must stay intact.
				if waMsg.Starred != 0 {
					if starredLabelID == 0 {
						starredLabelID, err = imp.store.EnsureLabel(ctx, source.ID, "STARRED", "STARRED", "system")
						if err != nil {
							syncErr = err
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

				// Handle media/attachments.
				if media, ok := mediaMap[waMsg.RowID]; ok {
					summary.AttachmentsFound++
					mediaType := mapMediaType(waMsg.MessageType)

					storagePath, contentHash, storedSize := imp.handleMediaFile(ctx, media, opts, summary)
					if storagePath != "" {
						summary.MediaCopied++
					}

					mimeType := ""
					if media.MimeType.Valid {
						mimeType = media.MimeType.String
					}

					filename := ""
					if media.FilePath.Valid {
						filename = filepath.Base(media.FilePath.String)
					}

					size := int64(0)
					if storagePath != "" {
						size = storedSize
					} else if media.FileSize.Valid {
						size = media.FileSize.Int64
					}

					// Only insert attachment row when we have actual content.
					// Without --media-dir, storagePath and contentHash are both
					// empty; inserting would create broken records.
					if storagePath != "" || contentHash != "" {
						role := store.AttachmentRoleStandalone
						roleSource := store.AttachmentRoleSourceImporterSemantics
						if mediaType == "sticker" {
							role = store.AttachmentRoleSticker
							roleSource = store.AttachmentRoleSourceProviderExplicit
						}
						err := imp.store.UpsertAttachmentRecord(ctx, messageID, store.AttachmentWrite{
							Filename: filename, MIMEType: mimeType, StoragePath: storagePath,
							ContentHash: contentHash, Size: size, MediaType: mediaType,
							Role: role, RoleSource: roleSource, SourcePartKey: "whatsapp:media",
						})
						if err != nil {
							summary.Errors++
							imp.progress.OnError(fmt.Errorf("upsert attachment for message %s: %w", waMsg.KeyID, err))
						}
					} else {
						// No media stored — clear attachment flags set by mapMessage
						// so Parquet/TUI queries don't show phantom attachments.
						// Only clear if the message has no pre-existing attachment rows
						// (a previous import with --media-dir may have created them).
						var existingCount int
						_ = imp.store.DB().QueryRowContext(
							ctx,
							imp.store.Rebind("SELECT COUNT(*) FROM attachments WHERE message_id = ?"),
							messageID,
						).Scan(&existingCount)
						if existingCount == 0 {
							_ = imp.store.RecomputeMessageAttachmentStatsContext(ctx, messageID)
						}
					}

					// Store media metadata in the attachments table is done above.
					// For extra metadata (width, height, duration, media_type),
					// update via a direct SQL call for provider dimensions and duration.
					if mediaType != "" || (media.Width.Valid && media.Width.Int64 > 0) {
						if err := imp.updateAttachmentMetadata(ctx, messageID, contentHash, mediaType, media); err != nil {
							syncErr = err
							return nil, fmt.Errorf("update attachment metadata: %w", err)
						}
					}
				}

				// Handle quoted/reply messages.
				if quoted, ok := quotedMap[waMsg.RowID]; ok {
					replyToMsgID, found := shared.target(quoted.QuotedKeyID, conversationID)
					if !found {
						replyToMsgID, found = keyIDToMsgID[quoted.QuotedKeyID]
					}
					if found && replyToMsgID != 0 {
						if err := imp.setReplyTo(ctx, messageID, replyToMsgID); err != nil {
							syncErr = err
							return nil, fmt.Errorf("link reply: %w", err)
						}
					} else if found {
						// Two messages have this ID, so the quoted one is not certain.
					} else if dbMsgID, lookupErr := imp.lookupMessageByKeyID(ctx, source.ID, quoted.QuotedKeyID); lookupErr == nil && dbMsgID > 0 {
						// Found in DB from a previous import run or another chat.
						if err := imp.setReplyTo(ctx, messageID, dbMsgID); err != nil {
							syncErr = err
							return nil, fmt.Errorf("link reply: %w", err)
						}
					}
				}

				// Handle reactions.
				if reactions, ok := reactionMap[waMsg.RowID]; ok {
					for _, r := range reactions {
						reactionValue := mapReaction(r)
						if reactionValue == "" {
							continue
						}

						reactorID := selfParticipantID
						if r.FromMe != 1 {
							var phone string
							if r.SenderServer.String == "lid" {
								phone = resolveLidSender(r.SenderJIDRowID, r.SenderServer.String, lidMap)
							} else {
								phone = NormalizePhone(r.SenderUser.String, r.SenderServer.String)
							}
							if phone == "" && r.FromMe == 0 && !isGroupChat(chat) {
								switch chat.Server {
								case "lid":
									phone = resolveLidSender(sql.NullInt64{Int64: chat.JIDRowID, Valid: true}, chat.Server, lidMap)
								case "s.whatsapp.net":
									phone = NormalizePhone(chat.User, chat.Server)
								}
							}
							if phone == "" {
								summary.Errors++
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

				// FTS indexing.
				if bodyText.Valid {
					senderAddr := peerPhone
					if waMsg.FromMe == 1 {
						senderAddr = opts.Phone
					} else if waMsg.SenderServer.Valid && waMsg.SenderServer.String == "lid" {
						senderAddr = resolveLidSender(waMsg.SenderJIDRowID, waMsg.SenderServer.String, lidMap)
					} else if waMsg.SenderUser.Valid && waMsg.SenderUser.String != "" {
						senderAddr = NormalizePhone(waMsg.SenderUser.String, waMsg.SenderServer.String)
					}
					if err := imp.store.UpsertFTSContext(ctx, messageID, "", bodyText.String, senderAddr, "", ""); err != nil {
						summary.Errors++
						imp.progress.OnError(fmt.Errorf("upsert FTS: %w", err))
					}
				}
			}

			// Update sync run progress counters (for monitoring, not resume).
			// Resume is not implemented yet — re-running is safe due to upsert dedup.
			_ = imp.store.UpdateSyncCheckpoint(syncID, &store.Checkpoint{
				MessagesProcessed: summary.MessagesProcessed,
				MessagesAdded:     summary.MessagesAdded,
			})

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
		syncErr = err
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

	mediaDir := opts.MediaDir

	// Sanitize the path from the WhatsApp DB (untrusted data).
	relPath := filepath.Clean(media.FilePath.String)

	// Reject absolute paths — the DB should only contain relative paths.
	if filepath.IsAbs(relPath) {
		relPath = filepath.Base(relPath)
	}

	// Reject directory traversal.
	if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		relPath = filepath.Base(relPath)
	}

	// Build candidate path and verify it stays within mediaDir.
	fullPath := filepath.Join(mediaDir, relPath)
	absMediaDir, err := filepath.Abs(mediaDir)
	if err != nil {
		return "", "", 0
	}
	absFullPath, err := filepath.Abs(fullPath)
	if err != nil {
		return "", "", 0
	}
	if !strings.HasPrefix(absFullPath, absMediaDir+string(filepath.Separator)) && absFullPath != absMediaDir {
		// Path escapes mediaDir — fall back to base filename only.
		fullPath = filepath.Join(mediaDir, filepath.Base(relPath))
		absFullPath, _ = filepath.Abs(fullPath)
		if !strings.HasPrefix(absFullPath, absMediaDir+string(filepath.Separator)) {
			return "", "", 0
		}
	}

	// Check file exists.
	info, err := os.Stat(fullPath)
	// Android stores paths relative to the parent of Media, but --media-dir
	// can point directly at Media. Prefer the original path when both exist.
	if err != nil && strings.EqualFold(filepath.Base(absMediaDir), "Media") {
		if subpath, ok := strings.CutPrefix(relPath, "Media"+string(filepath.Separator)); ok {
			fullPath = filepath.Join(mediaDir, subpath)
			if candidate, statErr := os.Lstat(fullPath); statErr == nil && candidate.Mode().IsRegular() {
				info, err = candidate, nil
			}
		}
	}
	if err != nil {
		// Try just the filename as fallback.
		fallback := filepath.Join(mediaDir, filepath.Base(relPath))
		if fallback != fullPath {
			fullPath = fallback
			info, err = os.Stat(fullPath)
		}
		if err != nil {
			summary.MediaMissing++
			return "", "", 0
		}
	}

	// Enforce max file size to prevent OOM.
	maxSize := opts.MaxMediaFileSize
	if maxSize <= 0 {
		maxSize = 100 * 1024 * 1024 // 100MB default
	}
	if info.Size() > maxSize {
		return "", "", 0
	}

	relStoragePath, contentHash, storedSize, err := export.StoreAttachmentFromPath(
		ctx,
		opts.AttachmentsDir, fullPath, maxSize)
	if err != nil {
		// contentHash is non-empty when hashing succeeded but storage failed;
		// callers use it to attach metadata to the unstored attachment row.
		return "", contentHash, 0
	}
	return relStoragePath, contentHash, storedSize
}

// updateAttachmentMetadata updates media-specific metadata on an attachment record.
func (imp *Importer) updateAttachmentMetadata(
	ctx context.Context, messageID int64, contentHash, mediaType string, media waMedia,
) error {
	var width, height, durationMS sql.NullInt64
	if media.Width.Valid && media.Width.Int64 > 0 {
		width = media.Width
	}
	if media.Height.Valid && media.Height.Int64 > 0 {
		height = media.Height
	}
	if media.MediaDuration.Valid && media.MediaDuration.Int64 > 0 {
		// WhatsApp stores duration in seconds; msgvault uses milliseconds.
		durationMS = sql.NullInt64{Int64: media.MediaDuration.Int64 * 1000, Valid: true}
	}

	return imp.store.UpdateAttachmentMediaMetadataContext(
		ctx, messageID, contentHash, mediaType, width, height, durationMS)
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
