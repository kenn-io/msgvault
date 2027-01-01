package googlechat

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store"
)

// Import preserves first-imported snapshots, repairs media from the original
// records, and adds reactions from the incoming export. A failed run can be replayed in full.
func Import(ctx context.Context, st *store.Store, opts ImportOptions) (summary *ImportSummary, retErr error) {
	summary = &ImportSummary{}
	start := time.Now()
	defer func() { summary.Duration = time.Since(start) }()
	owner, err := NormalizeOwner(opts.Me)
	if err != nil {
		return summary, err
	}
	reader, err := openExport(ctx, opts.Roots, owner)
	if err != nil {
		return summary, err
	}
	defer func() { retErr = errors.Join(retErr, reader.Close()) }()
	source, err := st.GetOrCreateSourceContext(ctx, SourceType, owner)
	if err != nil {
		return summary, err
	}
	summary.SourceID = source.ID
	syncID, err := st.StartSyncContext(ctx, source.ID, "import-google-chat")
	if err != nil {
		return summary, err
	}
	st = st.ScopedToSync(source.ID, syncID)
	defer func() {
		// Committed messages need accurate stats and a terminal run status after
		// cancellation; neither cleanup step reads more provider data.
		cleanup := context.WithoutCancel(ctx)
		retErr = errors.Join(retErr, st.RecomputeConversationStatsContext(cleanup, source.ID),
			st.UpdateSyncCheckpointContext(cleanup, syncID, &store.Checkpoint{MessagesProcessed: summary.MessagesAdded + int64(summary.Duplicates+summary.Unsupported), MessagesAdded: summary.MessagesAdded}))
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncContext(cleanup, syncID, retErr.Error()))
		} else {
			retErr = st.CompleteSyncContext(cleanup, syncID, "")
		}
	}()
	resolved := map[string]int64{}
	named := map[string]bool{}
	resolve := func(p person) (int64, error) {
		email, _ := NormalizeOwner(p.Email)
		if email == "" {
			return 0, nil
		}
		id, ok := resolved[email]
		if !ok {
			var lookupErr error
			id, lookupErr = st.EmailParticipantContext(ctx, email)
			if lookupErr != nil {
				return 0, lookupErr
			}
			if id == 0 {
				var ensureErr error
				id, ensureErr = st.EnsureParticipantContext(ctx, email, p.Name, strings.SplitN(email, "@", 2)[1])
				if ensureErr != nil {
					return 0, ensureErr
				}
			}
			resolved[email] = id
		}
		if p.Name != "" && !named[email] {
			if _, updateErr := st.UpdateParticipantDisplayNameFromSourceContext(ctx, source.ID, email, p.Name); updateErr != nil {
				return 0, updateErr
			}
			named[email] = true
		}
		return id, nil
	}
	supplied := map[string]bool{}
	for _, group := range reader.groupIDs() {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		hasMessages, err := importGroup(ctx, st, reader, group, owner, source.ID, resolve, opts, summary)
		if err != nil {
			return summary, err
		}
		supplied[group] = hasMessages
	}
	for group := range reader.memberships {
		if !supplied[group] {
			summary.MembershipWithoutMessages++
		}
	}
	return summary, nil
}

func importGroup(ctx context.Context, st *store.Store, reader *exportReader, group, owner string, sourceID int64, resolve func(person) (int64, error), opts ImportOptions, summary *ImportSummary) (bool, error) {
	raw, err := reader.groupFiles(ctx, group, "messages.json")
	if err != nil {
		return false, err
	}
	groupRaw, err := reader.groupFiles(ctx, group, "group_info.json")
	if err != nil {
		return false, err
	}
	var info groupInfo
	if groupRaw != nil {
		if err := json.Unmarshal(groupRaw, &info); err != nil {
			return false, fmt.Errorf("googlechat: group JSON: %w", err)
		}
	}
	var envelope struct {
		Messages []jsontext.Value `json:"messages"`
	}
	var ids []string
	var existing map[string]store.StoredMessage
	var mediaPlan *conversationMediaPlan
	knownEmails := map[string]bool{}
	var peerEmail string
	for i := range info.Members {
		member := &info.Members[i]
		member.Email, _ = NormalizeOwner(member.Email)
		if member.Email != "" {
			knownEmails[member.Email] = true
			if member.Email != owner {
				peerEmail = member.Email
			}
		}
	}
	hasPair := len(info.Members) == 2 && knownEmails[owner] && peerEmail != ""
	if raw != nil {
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return false, fmt.Errorf("googlechat: messages JSON: %w", err)
		}
		if envelope.Messages == nil {
			return false, errors.New("googlechat: messages JSON needs a messages array")
		}
		// Batch lookup stays bounded by one JSON file, without archive-wide ID maps.
		mediaPlan = buildConversationMediaPlan(envelope.Messages)
		for _, record := range envelope.Messages {
			var m message
			if json.Unmarshal(record, &m) == nil && m.ID != "" {
				ids = append(ids, m.ID)
			}
		}
		existing, err = st.StoredMessagesContext(ctx, sourceID, "google_chat_json", ids)
		if err != nil {
			return false, err
		}
		seenIncoming := map[string]bool{}
		for _, record := range envelope.Messages {
			var m message
			if json.Unmarshal(record, &m) != nil || m.ID == "" || seenIncoming[m.ID] {
				continue
			}
			seenIncoming[m.ID] = true
			if existing[m.ID].ID != 0 {
				continue
			}
			if email, err := NormalizeOwner(m.Creator.Email); err == nil {
				knownEmails[email] = true
			}
		}
	}
	kind := conversationKind(group, len(info.Members))
	var emailGroups map[string]string
	var dmPeerRoot string
	if kind == "chat" {
		kind, emailGroups, err = classifyDMParticipants(ctx, st, sourceID, group, knownEmails)
		if err != nil {
			return false, err
		}
		if kind != "group_chat" && hasPair && emailGroups[peerEmail] != emailGroups[owner] {
			kind = "direct_chat"
			dmPeerRoot = emailGroups[peerEmail]
		}
	}
	conversationID, err := st.EnsureConversationWithTypeContext(ctx, sourceID, group, kind, info.Name)
	if err != nil {
		return false, err
	}
	if kind == "group_chat" {
		// When a DM becomes a group chat, remove any 'to' recipients inferred
		// solely from an earlier two-person roster so to: searches stay accurate.
		staleToMsgIDs, err := st.ListConversationMessageIDsWithRecipientTypeContext(ctx, sourceID, conversationID, "to")
		if err != nil {
			return false, err
		}
		for _, msgID := range staleToMsgIDs {
			if err := st.ReplaceMessageRecipientSetContext(ctx, msgID, store.RecipientSet{Type: "to"}); err != nil {
				return false, err
			}
			if err := st.RefreshStoredMessageFTSContext(ctx, msgID); err != nil {
				return false, err
			}
		}
	}
	summary.Conversations++
	var (
		ownerID   int64
		ownerName string
	)
	for _, member := range info.Members {
		id, err := resolve(member)
		if err != nil {
			return false, err
		}
		if id == 0 {
			summary.UnknownMembers++
			continue
		}
		if err := st.EnsureConversationParticipantContext(ctx, conversationID, id, "member"); err != nil {
			return false, err
		}
		if dmPeerRoot != "" && member.Email == owner {
			ownerID, ownerName = id, member.Name
		}
	}
	if raw == nil {
		return false, nil
	}
	quotes, err := buildQuoteIndex(ctx, st, sourceID, conversationID, envelope.Messages)
	if err != nil {
		return false, err
	}
	type pendingReply struct {
		childID               int64
		targetSourceMessageID string
		restoreBody           bool
		plainText             string
	}
	var pendingReplies []pendingReply

	summary.MessagesSupplied += len(envelope.Messages)
	seen := map[string]jsontext.Value{}
	for recordIdx, record := range envelope.Messages {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var m message
		if err := json.Unmarshal(record, &m); err != nil || m.ID == "" {
			summary.Unsupported++
			continue
		}
		if previous, ok := seen[m.ID]; ok && !bytes.Equal(previous, record) {
			summary.Unsupported++
			continue
		}
		seen[m.ID] = record
		stored := existing[m.ID]
		id := stored.ID
		if id != 0 {
			if stored.ConversationID != conversationID {
				summary.Unsupported++
				continue
			}
			if len(stored.Raw) == 0 {
				return false, fmt.Errorf("googlechat: unsupported or unreadable stored raw format for %q", m.ID)
			}
			// Repair the archived slots using their original provider references,
			// unless this export reuses a name. A later edit/reordering must not
			// attach a different file by index.
			original := stored.Raw
			var archived message
			if err := json.Unmarshal(original, &archived); err != nil {
				return false, fmt.Errorf("googlechat: read archived media references: %w", err)
			}
			if !stored.SentAt.Valid {
				sent, _ := archived.resolvedDate()
				if sent.IsZero() {
					sent, _ = m.resolvedDate()
				}
				if !sent.IsZero() {
					if err := st.RepairMessageSentAtContext(ctx, id, sent); err != nil {
						return false, err
					}
					stored.SentAt = sql.NullTime{Time: sent, Valid: true}
				}
			}
			if hasQuotedContent(archived.Quoted) && !stored.ReplyToMessageID.Valid {
				targetSourceID, targetDBID, matched := quotes.matchUnique(m.ID, archived.Quoted)
				if matched {
					if targetDBID != 0 {
						if err := st.SetMessageReplyContext(ctx, id, targetDBID); err != nil {
							return false, err
						}
						stored.ReplyToMessageID = sql.NullInt64{Int64: targetDBID, Valid: true}
						if body, err := st.GetMessageBodyText(ctx, id); err == nil && body == formatQuotedBody(archived.Quoted, archived.Text) {
							snippet := textcut.PrefixRunes(strings.TrimSpace(archived.Text), 200)
							if err := st.RepairMessageBodyContext(ctx, id, sql.NullString{String: archived.Text, Valid: archived.Text != ""}, sql.NullString{String: snippet, Valid: snippet != ""}); err != nil {
								return false, err
							}
						}
					} else {
						pendingReplies = append(pendingReplies, pendingReply{
							childID:               id,
							targetSourceMessageID: targetSourceID,
							restoreBody:           true,
							plainText:             archived.Text,
						})
					}
				} else if formatted := formatQuotedBody(archived.Quoted, archived.Text); formatted != archived.Text {
					if body, err := st.GetMessageBodyText(ctx, id); err == nil && body == archived.Text {
						snippet := textcut.PrefixRunes(strings.TrimSpace(formatted), 200)
						if err := st.RepairMessageBodyContext(ctx, id, sql.NullString{String: formatted, Valid: formatted != ""}, sql.NullString{String: snippet, Valid: snippet != ""}); err != nil {
							return false, err
						}
					}
				}
			}
			reactions, err := m.reactionRefs(resolve)
			if err != nil {
				return false, err
			}
			for _, r := range reactions {
				if err := st.UpsertReaction(ctx, id, r.ParticipantID, r.Type, r.Value, r.CreatedAt); err != nil {
					return false, err
				}
				summary.ReactionsSupplied++
			}
			var mediaSummary ImportSummary
			writes, err := mediaWrites(ctx, st, reader, group, id, recordIdx, &archived, m.Files, mediaPlan, opts, &mediaSummary)
			if err != nil {
				return false, err
			}
			for _, write := range writes {
				if err := st.UpsertAttachmentRecordWithStats(ctx, id, write, true); err != nil {
					return false, err
				}
				summary.AttachmentsStored++
			}
			summary.addMediaOutcomes(mediaSummary)
			summary.Duplicates++
			continue
		}
		reactions, err := m.reactionRefs(resolve)
		if err != nil {
			return false, err
		}
		sender, err := resolve(m.Creator)
		if err != nil {
			return false, err
		}
		if sender == 0 {
			summary.UnknownSenders++
		}
		sent, rawDate := m.resolvedDate()
		if sent.IsZero() {
			summary.DatesUnparsed++
		}
		email, _ := NormalizeOwner(m.Creator.Email)
		var refs []store.ConversationParticipantRef
		var recipients []store.RecipientSet
		if sender != 0 {
			refs = append(refs, store.ConversationParticipantRef{ParticipantID: sender, Role: "member"})
			recipients = append(recipients, store.RecipientSet{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{m.Creator.Name}, EmailAddresses: []string{email}})
			if ownerID != 0 && dmPeerRoot != "" && emailGroups[email] == dmPeerRoot {
				recipients = append(recipients, store.RecipientSet{Type: "to", ParticipantIDs: []int64{ownerID}, DisplayNames: []string{ownerName}, EmailAddresses: []string{owner}})
			}
		}
		metadata, err := json.Marshal(struct {
			Group   string `json:"group_id"`
			Topic   string `json:"topic_id"`
			Created string `json:"created_date"`
		}{group, m.Topic, rawDate})
		if err != nil {
			return false, err
		}
		var mediaSummary ImportSummary
		writes, err := mediaWrites(ctx, st, reader, group, 0, recordIdx, &m, nil, mediaPlan, opts, &mediaSummary)
		if err != nil {
			return false, err
		}
		var replacement *[]store.AttachmentWrite
		if len(writes) > 0 {
			replacement = &writes
		}
		var snapshot *[]store.ReactionRef
		if len(reactions) > 0 {
			snapshot = &reactions
		}
		bodyText := m.Text
		var replyTo sql.NullInt64
		var deferTarget string
		if hasQuotedContent(m.Quoted) {
			targetSourceID, targetDBID, matched := quotes.matchUnique(m.ID, m.Quoted)
			if matched {
				if targetDBID != 0 {
					replyTo = sql.NullInt64{Int64: targetDBID, Valid: true}
				} else {
					deferTarget = targetSourceID
				}
			} else {
				bodyText = formatQuotedBody(m.Quoted, m.Text)
			}
		}
		snippet := textcut.PrefixRunes(strings.TrimSpace(bodyText), 200)
		id, err = st.PersistMessageContext(ctx, &store.MessagePersistData{
			Reactions:    snapshot,
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: m.ID, MessageType: store.MessageTypeGoogleChat, SentAt: sql.NullTime{Time: sent, Valid: !sent.IsZero()}, SenderID: sql.NullInt64{Int64: sender, Valid: sender != 0}, IsFromMe: sender != 0 && email == owner, ReplyToMessageID: replyTo, Snippet: sql.NullString{String: snippet, Valid: snippet != ""}, SizeEstimate: int64(len(record))},
			Conversation: &store.ConversationPersistData{SourceConversationID: group, ConversationType: kind, Title: info.Name, Participants: refs, PreserveExistingParticipants: true, PreserveExistingType: kind != "group_chat"},
			RawMIME:      record, RawFormat: "google_chat_json", BodyText: sql.NullString{String: bodyText, Valid: bodyText != ""}, Metadata: &sql.NullString{String: string(metadata), Valid: true}, Recipients: recipients, MIMEAttachmentReplacement: replacement, IndexStoredFTS: true,
		})
		if err != nil {
			return false, fmt.Errorf("googlechat: persist message: %w", err)
		}
		quotes.recordPersisted(m.ID, id)
		if deferTarget != "" {
			pendingReplies = append(pendingReplies, pendingReply{childID: id, targetSourceMessageID: deferTarget})
		}
		summary.addMediaOutcomes(mediaSummary)
		for _, write := range writes {
			if write.ContentHash != "" {
				summary.AttachmentsStored++
			}
		}
		existing[m.ID] = store.StoredMessage{ID: id, ConversationID: conversationID, SentAt: sql.NullTime{Time: sent, Valid: !sent.IsZero()}, ReplyToMessageID: replyTo, Raw: record}
		summary.MessagesAdded++
		summary.ReactionsSupplied += len(reactions)
	}
	for _, pr := range pendingReplies {
		targetDBID := quotes.dbID(pr.targetSourceMessageID)
		if targetDBID == 0 {
			continue
		}
		if err := st.SetMessageReplyContext(ctx, pr.childID, targetDBID); err != nil {
			return false, err
		}
		if pr.restoreBody {
			snippet := textcut.PrefixRunes(strings.TrimSpace(pr.plainText), 200)
			if err := st.RepairMessageBodyContext(ctx, pr.childID, sql.NullString{String: pr.plainText, Valid: pr.plainText != ""}, sql.NullString{String: snippet, Valid: snippet != ""}); err != nil {
				return false, err
			}
		}
	}
	return len(envelope.Messages) > 0, nil
}

// conversationKind classifies a conversation from its folder prefix and roster size.
func conversationKind(group string, members int) string {
	if !strings.HasPrefix(group, "DM ") || members > 2 {
		return "group_chat"
	}
	return "chat"
}

func classifyDMParticipants(ctx context.Context, st *store.Store, sourceID int64, group string, knownEmails map[string]bool) (string, map[string]string, error) {
	var existingConvID int64
	var existingType string
	err := st.DB().QueryRowContext(
		ctx,
		st.Rebind(`SELECT id, conversation_type FROM conversations WHERE source_id = ? AND source_conversation_id = ?`),
		sourceID, group,
	).Scan(&existingConvID, &existingType)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("googlechat: read conversation type: %w", err)
	}
	if err == nil && existingType == "group_chat" {
		return "group_chat", nil, nil
	}

	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok {
			parent[x] = x
			return x
		}
		if p != x {
			parent[x] = find(p)
		}
		return parent[x]
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	linkRow := func(pid int64, addr, alias sql.NullString) {
		pKey := "p:" + strconv.FormatInt(pid, 10)
		find(pKey)
		if email, err := NormalizeOwner(addr.String); err == nil {
			union(pKey, "e:"+email)
		}
		if email, err := NormalizeOwner(alias.String); err == nil {
			union(pKey, "e:"+email)
		}
	}

	if existingConvID != 0 {
		if err := scanParticipantAliases(
			ctx, st,
			`SELECT cp.participant_id, p.email_address, pi.identifier_value
				FROM conversation_participants cp
				JOIN participants p ON p.id = cp.participant_id
				LEFT JOIN participant_identifiers pi
					ON pi.participant_id = cp.participant_id AND pi.identifier_type = 'email'
				WHERE cp.conversation_id = ?`,
			[]any{existingConvID},
			linkRow,
		); err != nil {
			return "", nil, err
		}
	}
	for email := range knownEmails {
		find("e:" + email)
		if err := scanParticipantAliases(
			ctx, st,
			`SELECT p.id, p.email_address, pi.identifier_value
				FROM participants p
				LEFT JOIN participant_identifiers pi
					ON pi.participant_id = p.id AND pi.identifier_type = 'email'
				WHERE LOWER(p.email_address) = ?
				   OR p.id IN (
					SELECT participant_id FROM participant_identifiers
					WHERE identifier_type = 'email' AND LOWER(identifier_value) = ?
				   )`,
			[]any{email, email},
			linkRow,
		); err != nil {
			return "", nil, err
		}
	}

	roots := map[string]bool{}
	for k := range parent {
		roots[find(k)] = true
	}
	if len(roots) > 2 {
		return "group_chat", nil, nil
	}
	emailGroups := make(map[string]string, len(knownEmails))
	for email := range knownEmails {
		emailGroups[email] = find("e:" + email)
	}
	if existingType == "direct_chat" {
		return existingType, emailGroups, nil
	}
	return "chat", emailGroups, nil
}

func scanParticipantAliases(ctx context.Context, st *store.Store, query string, args []any, fn func(int64, sql.NullString, sql.NullString)) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(query), args...)
	if err != nil {
		return fmt.Errorf("googlechat: load participant aliases: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid int64
		var addr, alias sql.NullString
		if err := rows.Scan(&pid, &addr, &alias); err != nil {
			return fmt.Errorf("googlechat: scan participant alias: %w", err)
		}
		fn(pid, addr, alias)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("googlechat: read participant aliases: %w", err)
	}
	return nil
}

func (summary *ImportSummary) addMediaOutcomes(media ImportSummary) {
	summary.AttachmentsMissing += media.AttachmentsMissing
	summary.AttachmentsUnsupported += media.AttachmentsUnsupported
	summary.AttachmentsOversized += media.AttachmentsOversized
	summary.AttachmentsAmbiguous += media.AttachmentsAmbiguous
}

func (m *message) reactionRefs(resolve func(person) (int64, error)) ([]store.ReactionRef, error) {
	var entries []jsontext.Value
	if json.Unmarshal(m.Reactions, &entries) != nil {
		entries = nil
	}
	var refs []store.ReactionRef
	for _, raw := range entries {
		var r reaction
		if json.Unmarshal(raw, &r) != nil || strings.TrimSpace(r.Emoji.Unicode) == "" {
			continue
		}
		for _, email := range r.ReactorEmails {
			id, err := resolve(person{Email: email})
			if err != nil {
				return nil, err
			}
			if id == 0 {
				continue
			}
			refs = append(refs, store.ReactionRef{ParticipantID: id, Type: "emoji", Value: r.Emoji.Unicode})
		}
	}
	return refs, nil
}
