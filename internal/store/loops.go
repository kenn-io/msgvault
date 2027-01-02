package store

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

const conversationDirectChat = "direct_chat"

const (
	LoopStateOpen    = "open"
	LoopStateDone    = "done"
	LoopStateSnoozed = "snoozed"

	// We always read email threads to the end, so start with a full page.
	// Direct chats usually stop early, so start with four messages.
	loopFirstChatMessages = 4
	// loopChunkConversations is how many conversations load at once.
	loopChunkConversations = 200
	// loopPageMessages is the size of each page read past the first messages.
	loopPageMessages = 20
)

// LoopQuery selects the conversations a loop request reads.
type LoopQuery struct {
	EvidenceVersion    int
	UncheckedEmailOnly bool // Keep direct chats, but omit fully checked email threads.
	PersonID           int64
	ConversationID     int64
}

// LoopParticipant is one side of a message with the identity fields a loop
// shows.
type LoopParticipant struct {
	ParticipantID int64
	PersonID      int64
	DisplayName   string
	Address       string
	IsOwner       bool
}

type LoopRecipient struct {
	LoopParticipant

	Type string
}

// LoopMessage is one live, non-draft email or chat message with its
// owner-relative direction.
type LoopMessage struct {
	ID             int64
	ConversationID int64
	OccurredAt     time.Time
	Direction      activityrecord.Direction
	// FromAddress preserves the archived sender envelope across participant merges.
	FromAddress string
	Sender      LoopParticipant
	Recipients  []LoopRecipient
	ListID      string
	Subject     string
	Snippet     string
	// HasFileAttachment is true only when the archive confirms a non-inline file.
	HasFileAttachment bool
	Forwarded         bool
}

// LoopConversation is an email thread or direct chat with its newest messages.
type LoopConversation struct {
	Unchecked        bool // At least one email lacks current evidence.
	ConversationID   int64
	SourceID         int64
	SourceType       string
	ConversationType string
	GroupChat        bool
	// Messages are the newest live messages, newest first.
	Messages []LoopMessage

	earlier iter.Seq2[LoopMessage, error]
}

// Walk yields the conversation's live messages newest first: Messages, then
// older pages read only as far as the caller asks.
func (c LoopConversation) Walk() iter.Seq2[LoopMessage, error] {
	return func(yield func(LoopMessage, error) bool) {
		for _, m := range c.Messages {
			if !yield(m, nil) {
				return
			}
		}
		if c.earlier == nil {
			return
		}
		for m, err := range c.earlier {
			if !yield(m, err) {
				return
			}
		}
	}
}

// LoopDecision is the owner's done or snooze mark on a loop's anchor message.
type LoopDecision struct {
	AnchorMessageID int64
	State           string
	SnoozedUntil    *time.Time
}

// LoopMark is a decision attached to one exact question.
type LoopMark struct {
	State        string
	SnoozedUntil *time.Time
}

// loopMessageFilterSQL keeps what the archive still holds. A message deleted
// at the source stays readable here, so it still anchors and settles loops.
// Draft markers exclude a message unless Sent evidence confirms it went out.
const loopMessageFilterSQL = `%[1]s.sent_at IS NOT NULL AND %[1]s.deleted_at IS NULL
	AND COALESCE(%[1]s.message_type, '') NOT IN ('calendar_event', 'meeting_transcript', 'synctech_sms_call')
	AND COALESCE(%[1]s.is_sent, TRUE)
	AND NOT ((%[1]s.draft_authored OR %[2]s) AND NOT %[3]s)`

// loopLiveMessageSQL applies the filter to messages m joined to sources src.
func (s *Store) loopLiveMessageSQL() string {
	return fmt.Sprintf(loopMessageFilterSQL, "m", draftEvidenceSQL("m", "src"), SentConfirmedSQL(s.dialect, "", "m", "src"))
}

// LoopConversationsContext yields conversations oldest-activity first. It
// retains the small head rows, then hydrates messages in bounded chunks. Each
// conversation walks messages newest first on demand.
func (s *Store) LoopConversationsContext(ctx context.Context, q LoopQuery) iter.Seq2[LoopConversation, error] {
	return func(yield func(LoopConversation, error) bool) {
		owners, err := s.loopOwnerIdentities(ctx)
		var heads []LoopConversation
		if err == nil {
			heads, err = s.loopConversationHeads(ctx, q)
		}
		if err != nil {
			yield(LoopConversation{}, err)
			return
		}
		chunkSize := cmp.Or(s.loopChunkConversationsOverride, loopChunkConversations)
		for start := 0; start < len(heads); start += chunkSize {
			end := min(start+chunkSize, len(heads))
			chunk, err := s.loopChunk(ctx, heads[start:end], owners)
			if err != nil {
				yield(LoopConversation{}, err)
				return
			}
			for _, conv := range chunk {
				if !yield(conv, nil) {
					return
				}
			}
		}
	}
}

// loopConversationHeads picks conversations in oldest-activity order. With a
// PersonID, it keeps conversations where one of that person's participants
// sent, received, or belongs.
func (s *Store) loopConversationHeads(ctx context.Context, q LoopQuery) ([]LoopConversation, error) {
	query, args := s.loopConversationQuery(q)
	query += ` ORDER BY MAX(` + dbcore.TimeKey(s.IsPostgreSQL(), "m.sent_at") + `), m.conversation_id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list loop conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var heads []LoopConversation
	for rows.Next() {
		var c LoopConversation
		if err := rows.Scan(&c.ConversationID, &c.SourceID, &c.SourceType, &c.ConversationType, &c.Unchecked); err != nil {
			return nil, err
		}
		heads = append(heads, c)
	}
	return heads, rows.Err()
}

func (s *Store) loopConversationQuery(q LoopQuery) (string, []any) {
	args := []any{q.EvidenceVersion}
	var facts, evidenceJoin string
	if s.IsPostgreSQL() {
		facts = "e.facts"
		evidenceJoin = " LEFT JOIN loop_message_evidence e ON e.message_id = m.id AND e.rule_version = ?"
	} else {
		// With stale statistics, SQLite can scan the entire joined table for each message.
		facts = "(SELECT e.facts FROM loop_message_evidence e WHERE e.message_id = m.id AND e.rule_version = ?)"
	}
	query := `SELECT m.conversation_id, m.source_id, m.source_type, m.conversation_type,
			m.conversation_type = 'email_thread' AND COUNT(m.facts) < COUNT(*)
		FROM (
		SELECT m.conversation_id, c.source_id, src.source_type, c.conversation_type, m.sent_at, ` + facts + ` AS facts
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN sources src ON src.id = m.source_id` + evidenceJoin + `
		WHERE c.conversation_type IN ('email_thread', 'direct_chat')
			AND (m.list_id IS NULL OR m.list_id = '') AND ` + s.loopLiveMessageSQL()

	if q.ConversationID > 0 {
		query += ` AND m.conversation_id = ?`
		args = append(args, q.ConversationID)
	}
	if q.PersonID > 0 {
		// Start from the person's own messages and memberships, so the cost
		// follows that person and not every conversation in the archive. CROSS
		// JOIN keeps SQLite in that order without ANALYZE statistics.
		// PostgreSQL treats CROSS JOIN plus WHERE as an ordinary inner join.
		query += ` AND m.conversation_id IN (
			SELECT pm.conversation_id FROM person_participants pp CROSS JOIN messages pm
				WHERE pp.person_id = ? AND pm.sender_id = pp.participant_id
			UNION
			SELECT pm.conversation_id FROM person_participants pp CROSS JOIN message_recipients pr CROSS JOIN messages pm
				WHERE pp.person_id = ? AND pr.participant_id = pp.participant_id AND pm.id = pr.message_id
			UNION
			SELECT cp.conversation_id FROM person_participants pp CROSS JOIN conversation_participants cp
				WHERE pp.person_id = ? AND cp.participant_id = pp.participant_id)`
		args = append(args, q.PersonID, q.PersonID, q.PersonID)
	}
	if !s.IsPostgreSQL() {
		// Prevent SQLite from flattening the subquery and repeating the lookup for each use of facts.
		query += ` LIMIT -1`
	}
	query += `) m GROUP BY m.conversation_id, m.source_id, m.source_type, m.conversation_type`
	query += ` HAVING m.conversation_type = 'direct_chat' OR COUNT(m.facts) < COUNT(*)`
	if q.UncheckedEmailOnly {
		return query, args
	}
	// Keep the entire group for activity ordering, including replies that don't ask.
	candidate := `m.facts ->> 'unreadable' OR (m.facts ->> 'asks' AND NOT m.facts ->> 'automated')`
	if s.IsPostgreSQL() {
		candidate = `m.facts::jsonb ->> 'unreadable' = 'true' OR (m.facts::jsonb ->> 'asks' = 'true' AND m.facts::jsonb ->> 'automated' = 'false')`
	}
	query += ` OR MAX(CASE WHEN ` + candidate + ` THEN 1 ELSE 0 END) = 1`
	return query, args
}

// loopChunk attaches the newest messages to each conversation in the chunk,
// in one classification pass.
func (s *Store) loopChunk(ctx context.Context, chunk []LoopConversation, owners loopOwners) ([]LoopConversation, error) {
	var emailIDs, directIDs []int64
	for _, c := range chunk {
		if c.ConversationType == conversationDirectChat {
			directIDs = append(directIDs, c.ConversationID)
		} else {
			emailIDs = append(emailIDs, c.ConversationID)
		}
	}
	type windowRow struct{ messageID, conversationID, rank int64 }
	var window []windowRow
	loadWindow := func(ids []int64, limit int) error {
		return queryInChunksContext(ctx, s.db, ids, nil,
			`SELECT id, conversation_id, rn FROM (
			SELECT m.id, m.conversation_id,
				ROW_NUMBER() OVER (PARTITION BY m.conversation_id ORDER BY `+dbcore.TimeKey(s.IsPostgreSQL(), "m.sent_at")+` DESC, m.id DESC) AS rn
			FROM messages m JOIN sources src ON src.id = m.source_id
			WHERE m.conversation_id IN (%s) AND `+strings.ReplaceAll(s.loopLiveMessageSQL(), "%", "%%")+`
		) w WHERE rn <= `+strconv.Itoa(limit),
			func(rows *sqltrace.Rows) error {
				var r windowRow
				if err := rows.Scan(&r.messageID, &r.conversationID, &r.rank); err != nil {
					return err
				}
				window = append(window, r)
				return nil
			})
	}
	if err := loadWindow(emailIDs, loopPageMessages); err != nil {
		return nil, fmt.Errorf("load email loop window: %w", err)
	}
	if err := loadWindow(directIDs, loopFirstChatMessages); err != nil {
		return nil, fmt.Errorf("load chat loop window: %w", err)
	}
	slices.SortFunc(window, func(a, b windowRow) int {
		if a.conversationID != b.conversationID {
			return int(a.conversationID - b.conversationID)
		}
		return int(a.rank - b.rank)
	})
	messageIDs := make([]int64, len(window))
	lastID := map[int64]int64{}
	count := map[int64]int{}
	for i, r := range window {
		messageIDs[i] = r.messageID
		lastID[r.conversationID] = r.messageID
		count[r.conversationID]++
	}
	messages, err := s.loopMessages(ctx, messageIDs, owners)
	if err != nil {
		return nil, err
	}
	byConversation := map[int64][]LoopMessage{}
	for _, m := range messages {
		byConversation[m.ConversationID] = append(byConversation[m.ConversationID], m)
	}
	groups, err := s.loopGroupChats(ctx, directIDs, owners)
	if err != nil {
		return nil, err
	}
	for i := range chunk {
		chunk[i].GroupChat = groups[chunk[i].ConversationID]
	}
	out := chunk[:0:0]
	for _, c := range chunk {
		if count[c.ConversationID] == 0 {
			continue
		}
		c.Messages = byConversation[c.ConversationID]
		limit := loopPageMessages
		if c.ConversationType == conversationDirectChat {
			limit = loopFirstChatMessages
		}
		if count[c.ConversationID] == limit {
			c.earlier = s.loopEarlier(ctx, c.ConversationID, lastID[c.ConversationID], owners, c.ConversationType == "email_thread")
		}
		out = append(out, c)
	}
	return out, nil
}

// loopGroupChats reports which direct chats have more than one other person.
// Importer membership snapshots avoid hydrating message history for groups.
func (s *Store) loopGroupChats(ctx context.Context, directIDs []int64, owners loopOwners) (map[int64]bool, error) {
	members := map[int64]map[string]bool{}
	err := queryInChunksContext(ctx, s.db, directIDs, nil,
		`SELECT cp.conversation_id, cp.participant_id, COALESCE(pp.person_id,0)
   FROM conversation_participants cp LEFT JOIN person_participants pp ON pp.participant_id = cp.participant_id
   WHERE cp.conversation_id IN (%s)`, func(rows *sqltrace.Rows) error {
			var conversationID, participantID, personID int64
			if err := rows.Scan(&conversationID, &participantID, &personID); err != nil {
				return err
			}
			if members[conversationID] == nil {
				members[conversationID] = map[string]bool{}
			}
			_, owner := owners.participants[participantID]
			if _, ok := owners.persons[personID]; ok {
				owner = true
			}
			key := "participant:" + strconv.FormatInt(participantID, 10)
			if personID != 0 {
				key = "person:" + strconv.FormatInt(personID, 10)
			}
			members[conversationID][key] = members[conversationID][key] || owner
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load loop chat membership: %w", err)
	}
	groups := map[int64]bool{}
	for conversationID, chat := range members {
		external, ownerKnown := 0, false
		for _, owner := range chat {
			if owner {
				ownerKnown = true
			} else {
				external++
			}
		}
		limit := 2
		if ownerKnown {
			limit = 1
		}
		groups[conversationID] = external > limit
	}
	return groups, nil
}

// loopEarlier yields a conversation's live messages older than the one with
// ID after, newest first, a page at a time.
func (s *Store) loopEarlier(ctx context.Context, conversationID, after int64, owners loopOwners, email bool) iter.Seq2[LoopMessage, error] {
	return func(yield func(LoopMessage, error) bool) {
		// Email detection walks the thread, so sort its remaining IDs just once.
		// A chat can stop at the next substantive reply.
		limit := loopPageMessages
		if email {
			limit = 0
		}
		for {
			ids, err := s.loopMessagePageIDs(ctx, conversationID, after, limit)
			if err != nil {
				yield(LoopMessage{}, err)
				return
			}
			for page := range slices.Chunk(ids, loopPageMessages) {
				messages, err := s.loopMessages(ctx, page, owners)
				if err != nil {
					yield(LoopMessage{}, err)
					return
				}
				for _, m := range messages {
					if !yield(m, nil) {
						return
					}
				}
			}
			if email || len(ids) < limit {
				return
			}
			after = ids[len(ids)-1]
		}
	}
}

func (s *Store) loopMessagePageIDs(ctx context.Context, conversationID, after int64, limit int) ([]int64, error) {
	query, args := s.loopMessagePageQuery(conversationID, after, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read loop messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// loopMessagePageQuery reads the page after ID after. It derives the cursor
// timestamp in SQL so values never round-trip through Go.
func (s *Store) loopMessagePageQuery(conversationID, after int64, limit int) (string, []any) {
	timestamp := dbcore.TimeKey(s.IsPostgreSQL(), "m.sent_at")
	cursor := dbcore.TimeKey(s.IsPostgreSQL(), "(SELECT sent_at FROM messages WHERE id = ?)")
	query := `SELECT m.id FROM messages m JOIN sources src ON src.id = m.source_id
		WHERE m.conversation_id = ? AND ` + s.loopLiveMessageSQL() + `
			AND (` + timestamp + ` < ` + cursor + `
				OR (` + timestamp + ` = ` + cursor + ` AND m.id < ?))
		ORDER BY ` + timestamp + ` DESC, m.id DESC`
	args := []any{conversationID, after, after, after}
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return query, args
}

// loopOwners is who counts as you: every participant that holds an address of
// any account, and the people those participants belong to.
type loopOwners struct {
	participants map[int64]struct{}
	persons      map[int64]struct{}
}

// loopOwnerIdentities loads the owners once per request. A participant that
// matches any account address is you across the whole archive, whether or not
// a person links it to your other addresses, so mail between your own
// accounts is never a loop. The match starts from the few account addresses,
// so the lower-case indexes on participants and identifiers serve it.
func (s *Store) loopOwnerIdentities(ctx context.Context) (loopOwners, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id FROM account_identities ai
		JOIN participants p ON `+ownerEmailMatch("p.email_address", "ai.address")+`
		UNION ALL
		SELECT pi.participant_id FROM account_identities ai
		JOIN participant_identifiers pi ON `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail))
	if err != nil {
		return loopOwners{}, fmt.Errorf("load owner identities: %w", err)
	}
	owners := loopOwners{participants: map[int64]struct{}{}, persons: map[int64]struct{}{}}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return loopOwners{}, err
		}
		owners.participants[id] = struct{}{}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return loopOwners{}, err
	}
	err = queryInChunksContext(ctx, s.db, slices.Collect(maps.Keys(owners.participants)), nil,
		`SELECT person_id FROM person_participants WHERE participant_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			owners.persons[id] = struct{}{}
			return nil
		})
	if err != nil {
		return loopOwners{}, fmt.Errorf("load owner persons: %w", err)
	}
	return owners, nil
}

// loopMessages loads and classifies messages, keeping the order of ids and
// leaving out those the activity rules do not count.
//
// activityrecord.Classify sees you only through an account address of the
// message's own source. Here any participant that holds an address of any of
// your accounts, and any person who holds one, is you. A question sent to an
// alias you linked in the Directory reads as inbound, a reply from one reads
// as outbound, and mail between two of your accounts reads as yours on both
// ends. In a direct chat, a message that is not yours is theirs.
func (s *Store) loopMessages(ctx context.Context, ids []int64, owners loopOwners) ([]LoopMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	candidates, err := activityrecord.LoadCandidates(ctx, s.db, s.ActivityRules(), ids)
	if err != nil {
		return nil, err
	}
	details, err := s.loopMessageDetails(ctx, ids)
	if err != nil {
		return nil, err
	}
	participants, err := s.loopParticipants(ctx, candidates)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]LoopMessage, len(candidates))
	for _, c := range candidates {
		// Eligibility is the activity feed's rule, which drops mail deleted at
		// the source. The ids came from the loop selection instead.
		if c.ConversationID == nil {
			continue
		}
		m := details[c.MessageID]
		m.ID, m.ConversationID = c.MessageID, *c.ConversationID
		m.Sender.ParticipantID = resolvedLoopSenderID(m.Sender.ParticipantID, c.Counterparts)
		m.Direction = activityrecord.Classify(c, activityrecord.DefaultMaxDirectCounterparts).Direction
		for _, at := range []*time.Time{c.SentAt, c.ReceivedAt, c.InternalDate} {
			if activityrecord.UsableTime(at) {
				m.OccurredAt = *at
				break
			}
		}
		ownerLinked := activityrecord.OwnerLinked(c.Counterparts)
		recipientIsOwner := false
		for _, cp := range c.Counterparts {
			p := participants[cp.ParticipantID]
			p.ParticipantID = cp.ParticipantID
			if cp.PersonID != nil {
				p.PersonID = *cp.PersonID
			}
			_, ownerParticipant := owners.participants[cp.ParticipantID]
			_, ownerPerson := owners.persons[p.PersonID]
			p.IsOwner = ownerLinked(cp) || ownerParticipant || ownerPerson
			switch {
			case cp.RecipientType == meetingSenderRole && cp.ParticipantID == m.Sender.ParticipantID:
				m.Sender = p
			case cp.RecipientType != meetingSenderRole:
				recipientIsOwner = recipientIsOwner || p.IsOwner
				m.Recipients = append(m.Recipients, LoopRecipient{LoopParticipant: p, Type: cp.RecipientType})
			}
		}
		switch {
		case m.Sender.IsOwner:
			m.Direction = activityrecord.DirectionOutbound
		case recipientIsOwner && m.Direction == activityrecord.DirectionObserved:
			m.Direction = activityrecord.DirectionInbound
		case c.DirectChatReceived() && m.Direction == activityrecord.DirectionObserved:
			m.Direction = activityrecord.DirectionInbound
		}
		byID[m.ID] = m
	}
	out := make([]LoopMessage, 0, len(byID))
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// resolvedLoopSenderID uses a lone From snapshot when an older or partially
// repaired email has no messages.sender_id. Multiple distinct From
// participants remain ambiguous and do not name a sender.
func resolvedLoopSenderID(senderID int64, counterparts []activityrecord.Counterpart) int64 {
	if senderID != 0 {
		return senderID
	}
	var fromID int64
	for _, counterpart := range counterparts {
		if counterpart.RecipientType != meetingSenderRole {
			continue
		}
		if fromID != 0 && fromID != counterpart.ParticipantID {
			return 0
		}
		fromID = counterpart.ParticipantID
	}
	return fromID
}

// Match the archived From address to the resolved sender first. If that
// identity is missing, use an address only when the envelope is unambiguous.
// Unary + keeps SQLite from scanning every message by the same sender
// for each lookup. Use the message_id index and check the sender afterward.
const loopMessageDetailsSQL = `SELECT m.id, COALESCE(m.sender_id, 0), COALESCE(m.subject, ''), COALESCE(m.snippet, ''), COALESCE(m.list_id, ''),
			COALESCE(
				(SELECT NULLIF(TRIM(mr.email_address), '')
				 FROM message_recipients mr
				 WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
				   AND +mr.participant_id = m.sender_id
				   AND mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''
				 ORDER BY mr.id LIMIT 1),
				CASE WHEN (
					SELECT COUNT(DISTINCT LOWER(TRIM(mr.email_address)))
					FROM message_recipients mr
					WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
					  AND mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''
				) = 1 THEN (
					SELECT NULLIF(TRIM(mr.email_address), '')
					FROM message_recipients mr
					WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
					  AND mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''
					ORDER BY mr.id LIMIT 1
				) ELSE '' END,
				''),
			EXISTS (SELECT 1 FROM attachments a WHERE a.message_id = m.id
				AND a.attachment_role = 'standalone'),
			CASE WHEN m.message_type = 'telegram' THEN CAST(m.metadata AS TEXT) END
		FROM messages m WHERE m.id IN (%s)`

func (s *Store) loopMessageDetails(ctx context.Context, messageIDs []int64) (map[int64]LoopMessage, error) {
	out := make(map[int64]LoopMessage, len(messageIDs))
	var forwarded []int64
	err := queryInChunksContext(ctx, s.db, messageIDs, nil,
		loopMessageDetailsSQL,
		func(rows *sqltrace.Rows) error {
			var id int64
			var m LoopMessage
			var metadata []byte
			if err := rows.Scan(&id, &m.Sender.ParticipantID, &m.Subject, &m.Snippet, &m.ListID,
				&m.FromAddress, &m.HasFileAttachment, &metadata); err != nil {
				return err
			}
			if hasTelegramForward(metadata) {
				m.Forwarded = true
				forwarded = append(forwarded, id)
			}
			out[id] = m
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load loop message details: %w", err)
	}
	return out, s.restoreImportedTelegramQuestions(ctx, forwarded, out)
}

func hasTelegramForward(metadata []byte) bool {
	var telegram struct {
		ForwardedFrom string `json:"forwarded_from"`
	}
	return len(metadata) > 0 && json.Unmarshal(metadata, &telegram) == nil && telegram.ForwardedFrom != ""
}

// Older syncs also stored the original author's name in forwarded_from
// for imported history. Only the archived Telegram header distinguishes it.
func (s *Store) restoreImportedTelegramQuestions(ctx context.Context, ids []int64, messages map[int64]LoopMessage) error {
	raws, err := s.GetMessageRawsContext(ctx, ids)
	if err != nil {
		return err
	}
	for id, raw := range raws {
		var msg tg.Message
		if msg.Decode(&bin.Buffer{Buf: raw}) == nil && msg.FwdFrom.Imported {
			m := messages[id]
			m.Forwarded = false
			messages[id] = m
		}
	}
	return nil
}

func (s *Store) loopParticipants(ctx context.Context, candidates []activityrecord.Candidate) (map[int64]LoopParticipant, error) {
	seen := map[int64]struct{}{}
	var ids []int64
	for _, c := range candidates {
		for _, cp := range c.Counterparts {
			if _, ok := seen[cp.ParticipantID]; !ok {
				seen[cp.ParticipantID] = struct{}{}
				ids = append(ids, cp.ParticipantID)
			}
		}
	}
	out := make(map[int64]LoopParticipant, len(ids))
	err := queryInChunksContext(ctx, s.db, ids, nil,
		`SELECT id, COALESCE(display_name, ''), COALESCE(NULLIF(email_address, ''), phone_number, '')
		FROM participants WHERE id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var p LoopParticipant
			if err := rows.Scan(&p.ParticipantID, &p.DisplayName, &p.Address); err != nil {
				return err
			}
			out[p.ParticipantID] = p
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("load loop participants: %w", err)
	}
	return out, nil
}

// LoopOriginalEvidenceContext reads the automation and file-attachment
// evidence of an email's stored original with the parser sync uses. A message
// with no readable original has no evidence. unreadable is true when
// decompression or MIME parsing fails, so it says nothing about the sender.
func (s *Store) LoopOriginalEvidenceContext(ctx context.Context, messageID int64) (signals mime.AutomationSignals, hasFileAttachment bool, unreadable bool, err error) {
	raw, err := s.GetMessageRawContext(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, rawmessage.ErrInvalid) {
		return mime.AutomationSignals{}, false, errors.Is(err, rawmessage.ErrInvalid), nil
	}
	if err != nil {
		return mime.AutomationSignals{}, false, false, err
	}
	msg, err := mime.ParseWithRecovery(raw, "")
	if err != nil {
		return mime.AutomationSignals{}, false, true, nil //nolint:nilerr // A parse failure is a result the caller counts, not a read failure.
	}
	hasFileAttachment = slices.ContainsFunc(msg.Attachments, func(a mime.Attachment) bool { return !a.IsInline })
	return msg.AutomationSignals(), hasFileAttachment, false, nil
}

// LoopMarksContext loads exact decisions, including expired snoozes.
func (s *Store) LoopMarksContext(ctx context.Context) (map[int64]LoopMark, error) {
	marks := map[int64]LoopMark{}
	rows, err := s.db.QueryContext(ctx, `SELECT message_id,state,snoozed_until FROM loop_decisions`)
	if err != nil {
		return nil, fmt.Errorf("load loop decisions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var mark LoopMark
		var until nullableTimestamp
		if err := rows.Scan(&id, &mark.State, &until); err != nil {
			return nil, err
		}
		if until.Valid {
			mark.SnoozedUntil = &until.Time
		}
		marks[id] = mark
	}
	return marks, rows.Err()
}

func (s *Store) MarkLoopDoneContext(ctx context.Context, anchorID int64, questions []LoopMessage) (LoopDecision, error) {
	return s.putLoopDecision(ctx, LoopDecision{AnchorMessageID: anchorID, State: LoopStateDone}, questions)
}

func (s *Store) SnoozeLoopContext(ctx context.Context, anchorID int64, until time.Time, questions []LoopMessage) (LoopDecision, error) {
	until = until.UTC()
	return s.putLoopDecision(ctx, LoopDecision{AnchorMessageID: anchorID, State: LoopStateSnoozed, SnoozedUntil: &until}, questions)
}

// ClearLoopDecisionContext removes the done or snooze decision on one exact question.
func (s *Store) ClearLoopDecisionContext(ctx context.Context, messageID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM loop_decisions WHERE message_id = ?`, messageID)
	if err != nil {
		return false, fmt.Errorf("clear loop decision: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count cleared loop decisions: %w", err)
	}
	return count > 0, nil
}

func (s *Store) putLoopDecision(ctx context.Context, d LoopDecision, questions []LoopMessage) (LoopDecision, error) {
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		// Take the maintenance gate before loop_decisions, in the same order
		// as BeginExclusive, so source maintenance cannot deadlock with us.
		if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		allDone := len(questions) > 0
		for _, question := range questions {
			var until any
			if d.SnoozedUntil != nil {
				until = s.dialect.TimestampParam(*d.SnoozedUntil)
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO loop_decisions(message_id,state,snoozed_until) VALUES (?,?,?)
    ON CONFLICT (message_id) DO UPDATE SET
     state = CASE WHEN loop_decisions.state = 'done' THEN 'done' ELSE excluded.state END,
     snoozed_until = CASE WHEN loop_decisions.state = 'done' OR excluded.state = 'done' THEN NULL ELSE excluded.snoozed_until END`,
				question.ID, d.State, until)
			if err != nil {
				return err
			}
			var state string
			if err := tx.QueryRowContext(ctx, `SELECT state FROM loop_decisions WHERE message_id = ?`, question.ID).Scan(&state); err != nil {
				return err
			}
			allDone = allDone && state == LoopStateDone
		}
		if allDone {
			d.State, d.SnoozedUntil = LoopStateDone, nil
		}
		return nil
	})
	if err != nil {
		return LoopDecision{}, fmt.Errorf("store loop decision: %w", err)
	}
	return d, nil
}

// copyLoopDecisionTx copies reply-loop and promise decisions to a confirmed
// duplicate survivor, and the promises themselves when it has the same text and
// was not read yet. Hidden messages retain their own rows so undo can restore
// them.
func (s *Store) copyLoopDecisionTx(ctx context.Context, tx *loggedTx, from, into int64) error {
	if from == into {
		return nil
	}
	for _, t := range []string{"loop_decisions", "commitment_decisions"} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+t+`(message_id,state,snoozed_until)
  SELECT ?,state,snoozed_until FROM `+t+` WHERE message_id = ?
  ON CONFLICT (message_id) DO UPDATE SET
   state = CASE WHEN `+t+`.state = 'done' OR excluded.state = 'done' THEN 'done' ELSE 'snoozed' END,
   snoozed_until = CASE WHEN `+t+`.state = 'done' OR excluded.state = 'done' THEN NULL
    WHEN `+t+`.snoozed_until > excluded.snoozed_until THEN `+t+`.snoozed_until ELSE excluded.snoozed_until END`, into, from); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO message_commitments(message_id,promises)
  SELECT kept.message_id,mc.promises FROM message_commitments mc
  JOIN message_bodies dropped ON dropped.message_id = mc.message_id
  JOIN message_bodies kept ON kept.message_id = ? AND kept.body_text = dropped.body_text
  WHERE mc.message_id = ?
  ON CONFLICT (message_id) DO NOTHING`, into, from)
	return err
}

// LoopMessageEvidence retains classification facts, never message text.
type LoopMessageEvidence struct {
	Empty           bool `json:"empty"`
	Acknowledgement bool `json:"acknowledgement"`
	Asks            bool `json:"asks"`
	Automated       bool `json:"automated"`
	Attachment      bool `json:"attachment"`
	Unreadable      bool `json:"unreadable"`
}

// CachedLoopMessageEvidenceContext returns saved facts for the requested rules
// without reserving a computation, so a reader that must not write can still
// use the cache.
func (s *Store) CachedLoopMessageEvidenceContext(ctx context.Context, id int64, version int) (LoopMessageEvidence, bool, error) {
	var e LoopMessageEvidence
	var facts sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT facts FROM loop_message_evidence
 WHERE message_id = ? AND rule_version = ?`, id, version).Scan(&facts)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !facts.Valid) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	err = json.Unmarshal([]byte(facts.String), &e)
	return e, err == nil, err
}

// Loop evidence can be rebuilt. Avoid flushing the WAL for each message,
// but never relax durability for other writes on the same connection.
func (s *Store) writeSQLiteLoopEvidence(ctx context.Context, query string, args ...any) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var previous int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&previous); err != nil {
		return err
	}
	// Restore the pooled connection even when the scan was canceled.
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA synchronous = "+strconv.Itoa(previous)); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = NORMAL"); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, query, args...)
	return err
}

// LoopMessageEvidenceContext returns cached facts only for the requested rules.
// A version mismatch replaces derived evidence so every reader can make progress.
func (s *Store) LoopMessageEvidenceContext(ctx context.Context, id int64, version int) (LoopMessageEvidence, string, bool, error) {
	var e LoopMessageEvidence
	var token string
	var facts sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT token, facts FROM loop_message_evidence
 WHERE message_id = ? AND rule_version = ?`, id, version).Scan(&token, &facts)
	if err == nil && facts.Valid {
		err = json.Unmarshal([]byte(facts.String), &e)
		return e, token, err == nil, err
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return e, "", false, err
	}
	token = rand.Text()
	const reserve = `INSERT INTO loop_message_evidence(message_id,rule_version,token,facts)
 SELECT id, ?, ?, NULL FROM messages WHERE id = ?
 ON CONFLICT(message_id) DO UPDATE SET
  rule_version = excluded.rule_version,
  token = CASE WHEN loop_message_evidence.rule_version <> excluded.rule_version THEN excluded.token ELSE loop_message_evidence.token END,
  facts = CASE WHEN loop_message_evidence.rule_version <> excluded.rule_version THEN NULL ELSE loop_message_evidence.facts END`
	if s.IsPostgreSQL() {
		err = s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
			_, err := tx.ExecContext(ctx, reserve, version, token, id)
			return err
		})
	} else {
		err = s.writeSQLiteLoopEvidence(ctx, reserve, version, token, id)
	}
	if err != nil {
		return e, "", false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT token, facts FROM loop_message_evidence WHERE message_id = ?`, id).Scan(&token, &facts)
	if errors.Is(err, sql.ErrNoRows) {
		return e, "", false, nil
	}
	if err != nil {
		return e, "", false, err
	}
	if facts.Valid {
		err = json.Unmarshal([]byte(facts.String), &e)
		return e, token, err == nil, err
	}
	return e, token, false, nil
}

// SaveLoopMessageEvidenceContext saves only while the computation's token is
// current. Body and original edits delete it, preventing a stale computation
// from restoring invalidated facts while unchanged imports retain their tokens.
func (s *Store) SaveLoopMessageEvidenceContext(ctx context.Context, id int64, version int, token string, e LoopMessageEvidence) error {
	facts, err := json.Marshal(e)
	if err != nil {
		return err
	}
	const save = `UPDATE loop_message_evidence SET facts = ?
 WHERE message_id = ? AND rule_version = ? AND token = ?`
	if s.IsPostgreSQL() {
		_, err = s.db.ExecContext(ctx, save, string(facts), id, version, token)
		return err
	}
	return s.writeSQLiteLoopEvidence(ctx, save, string(facts), id, version, token)
}
