package signalexport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/store"
)

// stateFormatVersion versions the sync_cursor JSON state independently of
// messageKeyVersion so cursor updates never re-key archived messages.
const stateFormatVersion = 1

const lookupBatchSize = 250

var ErrNewerFormat = errors.New("saved Signal messages use a newer format; upgrade msgvault")

type ImportOptions struct {
	RootDir        string
	Phone          string
	AttachmentsDir string
}

type ImportSummary struct {
	SourceID                                         int64
	MessagesAdded, MessagesExisting, MessagesChanged int64
	Skipped, Omitted, MediaMissing                   map[string]int64
	EmptyFrames, UnknownFrames                       int64
	AttachmentsStored, AttachmentsMissing            int
}

type pendingItem struct {
	item                  chatItem
	raw                   []byte
	line                  int
	conversation          peer
	author                peer
	date                  decimal
	at                    time.Time
	fromMe                bool
	tuple                 [sha256.Size]byte
	key, next             string
	fallbackKeys          []string
	ambiguousFallbackKeys []string
	ordinal               int
	total                 int
}

// Import replays native JSONL, preserving first snapshots and repairing media.
func Import(ctx context.Context, st *store.Store, opts ImportOptions) (s *ImportSummary, retErr error) {
	s = &ImportSummary{Skipped: map[string]int64{}, Omitted: map[string]int64{}, MediaMissing: map[string]int64{}}
	phone := signalandroid.NormalizePhone(opts.Phone)
	if phone == "" {
		return s, errors.New("signal export: --phone must be an E.164 phone number (e.g. +14155551234)")
	}
	opts.Phone = phone

	r, err := openReader(ctx, opts.RootDir)
	if err != nil {
		return s, err
	}
	defer func() { retErr = errors.Join(retErr, r.Close()) }()

	source, err := st.GetOrCreateSourceContext(ctx, SourceType, opts.Phone)
	if err != nil {
		return s, err
	}
	var state struct {
		Format           int              `json:"signal_export_format"`
		ConflictedPhones map[string]int64 `json:"conflicted_phones,omitempty"`
	}
	if source.SyncCursor.Valid && source.SyncCursor.String != "" {
		if err := json.Unmarshal([]byte(source.SyncCursor.String), &state); err != nil {
			return s, fmt.Errorf("read saved Signal format: %w", err)
		}
	}
	if state.Format > stateFormatVersion {
		return s, ErrNewerFormat
	}
	if state.ConflictedPhones == nil {
		state.ConflictedPhones = map[string]int64{}
	}
	s.SourceID = source.ID
	if state.Format != stateFormatVersion {
		state.Format = stateFormatVersion
		encoded, err := json.Marshal(state)
		if err != nil {
			return s, err
		}
		if err := st.UpdateSourceSyncState(ctx, source.ID, string(encoded)); err != nil {
			return s, err
		}
	}

	syncID, err := st.StartSyncContext(ctx, source.ID, "import-signal-export")
	if err != nil {
		return s, err
	}
	st = st.ScopedToSync(source.ID, syncID)
	recordConflictedPhone := func(phone string, holderPID int64) (bool, error) {
		if phone == "" {
			return false, nil
		}
		if prev, ok := state.ConflictedPhones[phone]; ok && (prev == 0 || prev == holderPID) {
			return false, nil
		}
		state.ConflictedPhones[phone] = holderPID
		encoded, err := json.Marshal(state)
		if err != nil {
			return false, err
		}
		if err := st.UpdateSourceSyncState(ctx, source.ID, string(encoded)); err != nil {
			return false, err
		}
		return true, nil
	}
	clearConflictedPhoneHolder := func(holderPID int64, movedToPhone string) error {
		if holderPID == 0 {
			return nil
		}
		changed := false
		for phone, holder := range state.ConflictedPhones {
			if holder == holderPID && phone != movedToPhone {
				delete(state.ConflictedPhones, phone)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		return st.UpdateSourceSyncState(ctx, source.ID, string(encoded))
	}
	defer func() {
		cleanup := context.WithoutCancel(ctx)
		retErr = errors.Join(retErr, st.RecomputeConversationStatsContext(cleanup, source.ID))
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncContext(cleanup, syncID, retErr.Error()))
		} else {
			retErr = errors.Join(retErr, st.CompleteSyncContext(cleanup, syncID, ""))
		}
		s.EmptyFrames, s.UnknownFrames = r.empty, r.unknown
		for key, n := range r.omitted {
			s.Omitted[key] += n
		}
	}()

	// Count collisions before replay so an inserted earlier frame cannot consume
	// a saved slot. Record phone ownership conflicts before caching any peer
	// identity decisions; if late recipient frames introduce new claims or
	// conflicts after the first chat item, re-run the counting pass with the
	// complete claim map and updated conflict set.
	var slots *slotCounter
	var peerAliases *peerResolver
	var completeClaims map[string]int
	var completePeersByACI map[string]peer
	for range 2 {
		slots = newSlotCounter(defaultMaxSlots)
		peerAliases = newPeerResolver(st, source.ID, opts.Phone, state.ConflictedPhones)
		counter, err := openReader(ctx, opts.RootDir)
		if err != nil {
			return s, err
		}
		var callbackErr error
		checkedLeadingConflicts := false
		countErr := counter.frames(ctx, func(m *chatItem, _ []byte, _ int) error {
			claims := counter.tokenClaims
			if completeClaims != nil {
				claims = completeClaims
			}
			if !checkedLeadingConflicts {
				checkedLeadingConflicts = true
				if _, err := recordExportPhoneConflicts(ctx, st, counter.peers, claims, state.ConflictedPhones, recordConflictedPhone); err != nil {
					callbackErr = err
					return err
				}
			}
			if m.Standard == nil {
				return nil
			}
			conversation, author, date, reason, err := eligibleMessage(ctx, counter, claims, peerAliases, m)
			if err != nil {
				callbackErr = err
				return err
			}
			if reason != "" {
				return nil
			}
			if err := slots.count(slotTuple(conversation.key, author.key, date)); err != nil {
				callbackErr = err
				return err
			}
			return nil
		})
		closeErr := counter.Close()
		if callbackErr != nil || errors.Is(countErr, context.Canceled) || errors.Is(countErr, context.DeadlineExceeded) {
			return s, errors.Join(countErr, closeErr)
		}
		if closeErr != nil {
			return s, closeErr
		}
		added, err := recordExportPhoneConflicts(ctx, st, counter.peers, counter.tokenClaims, state.ConflictedPhones, recordConflictedPhone)
		if err != nil {
			return s, err
		}
		completeClaims = counter.tokenClaims
		completePeersByACI = counter.peersByACI
		if !added && !counter.recipientAfterChat {
			break
		}
	}
	for aci, p := range completePeersByACI {
		r.peersByACI[aci] = p
	}

	participants := map[string]int64{}
	mergedParticipants := map[int64]bool{}
	resolve := func(p peer) (int64, error) {
		if pid, ok := participants[p.key]; ok {
			return pid, nil
		}
		pid, merged, err := resolveParticipant(ctx, st, p, opts.Phone, completeClaims, state.ConflictedPhones, recordConflictedPhone, clearConflictedPhoneHolder, participants)
		if err != nil {
			return 0, err
		}
		if merged {
			mergedParticipants[pid] = true
		}
		participants[p.key] = pid
		return pid, nil
	}

	var batch []pendingItem
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		keys := make([]string, 0, len(batch)*2)
		for i := range batch {
			keys = append(keys, batch[i].key, batch[i].next)
			keys = append(keys, batch[i].fallbackKeys...)
			keys = append(keys, batch[i].ambiguousFallbackKeys...)
		}
		ids, err := st.MessageExistsBatchContext(ctx, source.ID, keys)
		if err != nil {
			return err
		}
		owner := r.peers[r.self]
		ownerID, err := resolve(owner)
		if err != nil {
			return err
		}
		for i := range batch {
			p := &batch[i]
			id := ids[p.key]
			matchedFallback := false
			if len(p.fallbackKeys) > 0 {
				var found []int64
				if id != 0 {
					found = append(found, id)
				}
				for _, fbKey := range p.fallbackKeys {
					if fbID := ids[fbKey]; fbID != 0 {
						found = append(found, fbID)
					}
				}
				if len(found) > 1 {
					slots.markAmbiguous(p.tuple)
					s.Skipped["ambiguous_message"]++
					continue
				}
				if id == 0 && len(found) == 1 {
					id = found[0]
					matchedFallback = true
				}
			}
			if (id == 0 || matchedFallback) && len(p.ambiguousFallbackKeys) > 0 {
				ambiguousMatch := false
				for _, ambKey := range p.ambiguousFallbackKeys {
					if ids[ambKey] != 0 {
						ambiguousMatch = true
						break
					}
				}
				if ambiguousMatch {
					slots.markAmbiguous(p.tuple)
					s.Skipped["ambiguous_message"]++
					continue
				}
			}
			ambiguous, err := slots.checkAmbiguous(ctx, st, p.tuple, id, ids[p.next], p.ordinal, p.total, p.item.Standard, matchedFallback)
			if err != nil {
				return err
			}
			if ambiguous {
				s.Skipped["ambiguous_message"]++
				continue
			}
			countOmissions(s, &p.item)
			media, err := mediaWrites(ctx, st, r, id, p.item.Standard, opts, s)
			if err != nil {
				return err
			}
			body := media.body
			writes := media.writes
			text := sql.NullString{String: body, Valid: body != ""}
			doc := store.FTSDoc{Body: body}
			if id != 0 {
				authorID, err := resolve(p.author)
				if err != nil {
					return err
				}
				var peerID int64
				if p.conversation.kind == "direct_chat" {
					peerID, err = resolve(p.conversation)
					if err != nil {
						return err
					}
				}
				if !media.longTextRepaired && !media.mentionsRepaired && (mergedParticipants[authorID] || mergedParticipants[peerID]) {
					if err := st.RefreshStoredMessageFTSContext(ctx, id); err != nil {
						return err
					}
				}
				if !media.longTextRepaired && media.mentionsRepaired {
					mText := sql.NullString{String: media.mentionRepaired, Valid: media.mentionRepaired != ""}
					mSnippet := sql.NullString{String: textcut.PrefixRunes(media.mentionRepaired, 200), Valid: media.mentionRepaired != ""}
					if err := st.RepairMessageBodyContext(ctx, id, mText, mSnippet); err != nil {
						return err
					}
				}
				matches, err := st.TolerantMessageContentMatchesContext(ctx, id, text, doc)
				if err != nil {
					return err
				}
				s.MessagesExisting++
				if !matches || media.mediaChanged {
					s.MessagesChanged++
				}
				if media.longTextRepaired {
					ltText := sql.NullString{String: media.repairedLongText, Valid: media.repairedLongText != ""}
					ltSnippet := sql.NullString{String: textcut.PrefixRunes(media.repairedLongText, 200), Valid: media.repairedLongText != ""}
					if err := st.RepairMessageBodyContext(ctx, id, ltText, ltSnippet); err != nil {
						return err
					}
				}
				for _, write := range writes {
					if err := st.UpsertAttachmentRecordWithStats(ctx, id, write, true); err != nil {
						return err
					}
				}
				continue
			}
			authorID, err := resolve(p.author)
			if err != nil {
				return err
			}
			members := []store.ConversationParticipantRef{{ParticipantID: ownerID, Role: "member"}, {ParticipantID: authorID, Role: "member"}}
			recipients := []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{authorID}, DisplayNames: []string{p.author.name}}}
			if p.conversation.kind == "direct_chat" {
				peerID, err := resolve(p.conversation)
				if err != nil {
					return err
				}
				members = append(members, store.ConversationParticipantRef{ParticipantID: peerID, Role: "member"})
				to, name := ownerID, owner.name
				if p.fromMe {
					to, name = peerID, p.conversation.name
				}
				recipients = append(recipients, store.RecipientSet{Type: "to", ParticipantIDs: []int64{to}, DisplayNames: []string{name}})
			}
			meta, err := json.Marshal(struct {
				Header          backupInfo `json:"header"`
				Line            int        `json:"source_line"`
				ChatID          decimal    `json:"chat_id"`
				AuthorID        decimal    `json:"author_id"`
				RecipientID     decimal    `json:"recipient_id"`
				ConversationKey string     `json:"conversation_key"`
				AuthorKey       string     `json:"author_key"`
			}{r.header, p.line, p.item.ChatID, p.item.AuthorID, r.chats[p.item.ChatID], p.conversation.key, p.author.key})
			if err != nil {
				return err
			}
			var replacement *[]store.AttachmentWrite
			if len(writes) > 0 {
				replacement = &writes
			}
			_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{
				Message: &store.Message{
					SourceID:        source.ID,
					SourceMessageID: p.key,
					MessageType:     MessageType,
					SentAt:          sql.NullTime{Time: p.at, Valid: true},
					SenderID:        sql.NullInt64{Int64: authorID, Valid: true},
					IsFromMe:        p.fromMe,
					Snippet:         sql.NullString{String: textcut.PrefixRunes(body, 200), Valid: body != ""},
					SizeEstimate:    int64(len(body)),
				},
				Conversation: &store.ConversationPersistData{
					SourceConversationID:         p.conversation.key,
					ConversationType:             p.conversation.kind,
					Title:                        p.conversation.name,
					Participants:                 members,
					PreserveExistingParticipants: true,
				},
				BodyText:                  text,
				RawMIME:                   p.raw,
				RawFormat:                 "signal-export-jsonl",
				Metadata:                  &sql.NullString{String: string(meta), Valid: true},
				Edited:                    len(p.item.Revisions) > 0,
				Recipients:                recipients,
				MIMEAttachmentReplacement: replacement,
				IndexStoredFTS:            true,
			})
			if err != nil {
				return fmt.Errorf("persist Signal message: %w", err)
			}
			s.MessagesAdded++
		}
		batch = batch[:0]
		return nil
	}

	err = r.frames(ctx, func(m *chatItem, raw []byte, line int) error {
		if m.Standard == nil {
			fields, _ := decodeObject(raw)
			for _, kind := range []string{"contactMessage", "stickerMessage", "remoteDeletedMessage", "updateMessage", "paymentNotification", "giftBadge", "viewOnceMessage", "directStoryReplyMessage", "poll", "adminDeletedMessage"} {
				if fields[kind] != nil {
					s.Skipped[kind]++
					return nil
				}
			}
			s.Skipped["unsupported_item"]++
			return nil
		}
		conversation, author, date, reason, err := eligibleMessage(ctx, r, completeClaims, peerAliases, m)
		if err != nil {
			return err
		}
		if reason != "" {
			s.Skipped[reason]++
			return nil
		}
		at, _ := sentTime(date)
		fromMe := m.AuthorID == r.self
		tuple, key, next, ordinal, total := slots.reserve(conversation.key, author.key, date)
		var fallbackKeys, ambiguousFallbackKeys []string
		switch conversation.kind {
		case "group_chat":
			for _, fb := range author.fallbacks {
				fallbackKeys = append(fallbackKeys, messageKey(conversation.key, fb, date, ordinal))
			}
			for _, amb := range author.ambiguousFallbacks {
				ambiguousFallbackKeys = append(ambiguousFallbackKeys, messageKey(conversation.key, amb, date, ordinal))
			}
		case "direct_chat":
			for _, fb := range conversation.directFallbacks {
				fbAuthor := author.key
				if !fromMe {
					fbAuthor = fb
				}
				fallbackKeys = append(fallbackKeys, messageKey(fb, fbAuthor, date, ordinal))
			}
			for _, amb := range conversation.ambiguousDirectFallbacks {
				ambAuthor := author.key
				if !fromMe {
					ambAuthor = amb
				}
				ambiguousFallbackKeys = append(ambiguousFallbackKeys, messageKey(amb, ambAuthor, date, ordinal))
			}
		}
		batch = append(batch, pendingItem{
			item:                  *m,
			raw:                   append([]byte(nil), raw...),
			line:                  line,
			conversation:          conversation,
			author:                author,
			date:                  date,
			at:                    at,
			fromMe:                fromMe,
			tuple:                 tuple,
			key:                   key,
			next:                  next,
			fallbackKeys:          fallbackKeys,
			ambiguousFallbackKeys: ambiguousFallbackKeys,
			ordinal:               ordinal,
			total:                 total,
		})
		if len(batch) >= lookupBatchSize {
			return flushBatch()
		}
		return nil
	})
	// Flush committed items before reporting any trailing line error so partial
	// progress before a corrupt frame is preserved.
	if flushErr := flushBatch(); flushErr != nil && err == nil {
		err = flushErr
	}
	return s, err
}

// eligibleMessage applies the same identity and direction rules in both passes.
func eligibleMessage(ctx context.Context, r *reader, claims map[string]int, aliases *peerResolver, m *chatItem) (conversation, author peer, date decimal, reason string, err error) {
	ref, ok := r.chats[m.ChatID]
	if !ok {
		return peer{}, peer{}, "", "unresolved_chat", nil
	}
	conversation, author = r.peers[ref], r.peers[m.AuthorID]
	if conversation.key == "" {
		return conversation, author, "", "recipient_identity", nil
	}
	if author.key == "" || author.kind == "group_chat" {
		return conversation, author, "", "author_identity", nil
	}
	if r.self == "" {
		return conversation, author, "", "self_identity", nil
	}
	fromMe := m.AuthorID == r.self
	if (m.Incoming == nil) == (m.Outgoing == nil) {
		return conversation, author, "", "unknown_direction", nil
	}
	if (m.Outgoing != nil) != fromMe || (conversation.kind == "direct_chat" && !fromMe && m.AuthorID != ref) {
		return conversation, author, "", "direction_conflict", nil
	}
	date, ok = originalDate(m)
	if !ok {
		if len(m.Revisions) > 0 {
			return conversation, author, "", "revision", nil
		}
		return conversation, author, "", "sent_time", nil
	}
	conversation, err = aliases.resolve(ctx, r.peers, claims, ref)
	if err != nil {
		return peer{}, peer{}, "", "", err
	}
	author, err = aliases.resolve(ctx, r.peers, claims, m.AuthorID)
	if err != nil {
		return peer{}, peer{}, "", "", err
	}
	if conversation.ambiguous || author.ambiguous {
		return conversation, author, "", "ambiguous_message", nil
	}
	return conversation, author, date, "", nil
}

func countOmissions(s *ImportSummary, m *chatItem) {
	standard := m.Standard
	if m.SMS {
		s.Omitted["sms"]++
	}
	if m.ExpireStartDate != nil {
		s.Omitted["expire_start_date"]++
	}
	if m.ExpiresInMs != nil {
		s.Omitted["expires_in_ms"]++
	}
	if standard.Quote != nil {
		s.Omitted["quote"]++
	}
	s.Omitted["reactions"] += int64(len(standard.Reactions))
	s.Omitted["link_preview"] += int64(len(standard.LinkPreview))
	for _, attachment := range standard.Attachments {
		if attachment.Flag != nil && attachment.Flag != "NONE" {
			s.Omitted["attachment_flag"]++
		}
	}
	if standard.Text != nil {
		for _, br := range standard.Text.Ranges {
			if parseSignalUUID(br.MentionACI) == "" {
				s.Omitted["formatting"]++
			}
		}
	}
	if m.Pin != nil {
		s.Omitted["pin"]++
	}
	s.Omitted["revision_history"] += int64(len(m.Revisions))
}
