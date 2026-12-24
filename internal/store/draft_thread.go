package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/sourcescope"
)

// DraftThreadFacts describes the visible thread and the message being answered.
// No message content or identifiers leave the store.
type DraftThreadFacts struct {
	MissingParent                                 bool
	MissingThread, MissingLatest, MissingIdentity bool
	LatestMine, OnTo, OnCc                        bool
	Group, Mentioned, ReplyToMine                 bool
}

// DraftReplyEnvelope carries the original headers and confirmed addresses
// available to the caller. A missing header retains its stored recipients.
type DraftReplyEnvelope struct {
	To, Cc, SelfAddresses []string
}

// DraftThreadFactsContext selects and classifies messages in one snapshot so
// the sender scope cannot change between checking visibility and reading a row.
func (s *Store) DraftThreadFactsContext(ctx context.Context, sourceID, conversationID, targetID int64, envelope *DraftReplyEnvelope) (DraftThreadFacts, error) {
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return DraftThreadFacts{}, err
	}
	defer release()

	scope, args := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	parentScope, parentArgs := s.incomingScopeClause(ctx, "p.id", "p.source_id")
	parentArgs = append(parentArgs, sourceID, conversationID, targetID)
	var kind, sourceType, identifier, metadata string
	var parentID int64
	var hasParent bool
	err = s.db.QueryRowContext(ctx, `
		SELECT c.conversation_type, src.source_type, src.identifier, COALESCE(c.metadata, '{}'), COALESCE(p.id, 0), m.reply_to_message_id IS NOT NULL
		FROM messages m JOIN sources src ON src.id = m.source_id
		JOIN conversations c ON c.id = m.conversation_id AND c.source_id = m.source_id
		LEFT JOIN messages p ON p.id = m.reply_to_message_id AND p.conversation_id = m.conversation_id
			AND p.source_id = m.source_id AND `+s.draftThreadMessageSQL("p")+parentScope+`
		WHERE m.source_id = ? AND m.conversation_id = ? AND m.id = ? AND `+s.draftThreadMessageSQL("m")+scope,
		append(parentArgs, args...)...).Scan(&kind, &sourceType, &identifier, &metadata, &parentID, &hasParent)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftThreadFacts{MissingThread: true}, nil
	}
	if err != nil {
		return DraftThreadFacts{}, fmt.Errorf("read reply target: %w", err)
	}

	// Slack archives threads even in DMs. Discord archives native threads
	// and forum posts as separate conversations, with optional reply links.
	linked := kind == "channel"
	if !linked && (sourceType == sourceTypeSlack || sourceType == sourceTypeSlackdump) {
		linked = hasParent
		if !linked {
			// An unthreaded DM can be answered directly in the conversation.
			err = s.db.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM messages m JOIN sources src ON src.id = m.source_id
				WHERE m.source_id = ? AND m.conversation_id = ? AND m.reply_to_message_id = ? AND `+s.draftThreadMessageSQL("m")+scope+`)`,
				append([]any{sourceID, conversationID, targetID}, args...)...).Scan(&linked)
			if err != nil {
				return DraftThreadFacts{}, fmt.Errorf("check Slack thread replies: %w", err)
			}
		}
	}
	if sourceType == sourceTypeDiscord && kind == "channel" {
		container, _, err := normalizeMessageExportConversation(sourceType, kind, metadata)
		if err != nil {
			return DraftThreadFacts{MissingThread: true}, nil
		}
		linked = container != MessageExportConversationThread
	}
	latestID, fromMe, incomplete, err := s.latestDraftThreadMessage(ctx, sourceID, conversationID, targetID, parentID, sourceType, linked)
	if err != nil {
		return DraftThreadFacts{}, err
	}
	facts := DraftThreadFacts{
		LatestMine: fromMe, MissingLatest: latestID == 0, MissingThread: incomplete,
		MissingParent: hasParent && parentID == 0,
		Group:         kind == "group_chat" || kind == "channel",
	}
	if envelope != nil || kind == "email_thread" {
		err = s.draftEmailRoles(ctx, &facts, sourceID, targetID, latestID, envelope)
		return facts, err
	}

	self, missing, err := s.draftThreadSelf(ctx, sourceID, sourceType, identifier)
	if err != nil {
		return DraftThreadFacts{}, err
	}
	facts.MissingIdentity = missing
	// Only the explicit mention and authors matter. A channel's membership
	// list says nothing about who was addressed.
	rows, err := s.db.QueryContext(ctx, `
		SELECT messages.id, (`+messageSourceAttribution+` OR `+messageIdentityAttributionMatch+`),
			NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = messages.id AND `+usableFromEnvelope+`),
			messages.sender_id, mr.recipient_type, mr.participant_id
		FROM messages LEFT JOIN message_recipients mr ON mr.message_id = messages.id
			AND mr.recipient_type IN ('from', 'mention')
		WHERE messages.id IN (?, ?, ?)`, targetID, latestID, parentID)
	if err != nil {
		return DraftThreadFacts{}, fmt.Errorf("read chat reply roles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var mine, fallback bool
		var sender, participant sql.NullInt64
		var role sql.NullString
		if err := rows.Scan(&id, &mine, &fallback, &sender, &role, &participant); err != nil {
			return DraftThreadFacts{}, err
		}
		isSelf := slices.Contains(self.selfIDs, participant.Int64)
		if id == targetID && role.String == "mention" && isSelf {
			facts.Mentioned = true
		}
		// A stored From address takes precedence over participant matches.
		if mine || fallback && (slices.Contains(self.selfIDs, sender.Int64) || role.String == "from" && isSelf) {
			facts.LatestMine = facts.LatestMine || id == latestID
			facts.ReplyToMine = facts.ReplyToMine || facts.Group && id == parentID
		}
	}
	return facts, rows.Err()
}

// draftThreadSelf resolves the source's self participants and reports whether
// the chat identity is unusable. Participants are shared across sources by
// address, so a Teams self counts only once it carries a Teams identifier. An
// unbound sender holds only its object ID and would never match.
func (s *Store) draftThreadSelf(ctx context.Context, sourceID int64, sourceType, identifier string) (conversationPolicySourceSelf, bool, error) {
	self, err := resolveConversationPolicySourceSelfWith(ctx, s.db, sourceID, sourceType, identifier)
	if err != nil || len(self.selfIDs) == 0 || sourceType != sourceTypeTeams {
		return self, err != nil || len(self.selfIDs) == 0, err
	}
	var bound bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM participant_identifiers
		WHERE identifier_type = 'teams' AND participant_id IN (`+sqlPlaceholders(len(self.selfIDs))+`))`,
		int64sToAny(self.selfIDs)...).Scan(&bound)
	if err != nil {
		return self, false, fmt.Errorf("read teams self binding: %w", err)
	}
	return self, !bound, nil
}

func (s *Store) draftEmailRoles(ctx context.Context, facts *DraftThreadFacts, sourceID, targetID, latestID int64, envelope *DraftReplyEnvelope) error {
	var addresses map[string]struct{}
	var err error
	if sourcescope.IncomingRestricted(ctx) {
		// The parent is authorized even for a sender-limited grant. Other
		// accounts contribute identities only with source-wide read access.
		ids := sourcescope.UnrestrictedIncomingSourceIDs(ctx)
		if !slices.Contains(ids, sourceID) {
			ids = append(ids, sourceID)
		}
		addresses, err = s.GetIdentitiesForScope(ctx, ids)
	} else {
		addresses, err = s.identityAddressesContext(ctx, "")
	}
	if err != nil {
		return err
	}
	owners := newStoredIdentityIndex()
	for address := range addresses {
		owners.add(address)
	}

	candidates, err := messageIdentityCandidatesWith(ctx, s.db, []int64{targetID, latestID})
	if err != nil {
		return err
	}
	target := candidates[targetID]
	if envelope != nil {
		for _, address := range envelope.SelfAddresses {
			owners.add(address)
		}
		// An original header supersedes mutable participant attribution.
		// Imported mail can omit either header independently.
		target.to = draftHeaderCandidates(envelope.To, target.to)
		target.cc = draftHeaderCandidates(envelope.Cc, target.cc)
	}
	facts.OnTo = len(intersectStoredIdentities(owners, target.to)) > 0
	facts.OnCc = len(intersectStoredIdentities(owners, target.cc)) > 0
	if latest := candidates[latestID]; latestID != 0 && latest != nil {
		facts.LatestMine = facts.LatestMine || len(intersectStoredIdentities(owners, latest.from())) > 0
	}
	return nil
}

func draftHeaderCandidates(addresses []string, fallback *identityCandidateSet) *identityCandidateSet {
	if len(addresses) == 0 {
		return fallback
	}
	set := newIdentityCandidateSet()
	for _, address := range addresses {
		set.shape[NormalizeIdentifierForCompare(address)] = struct{}{}
	}
	return set
}

func (s *Store) draftThreadMetadataSQL(m, key string) string {
	value := m + ".metadata ->> '" + key + "'"
	if !s.IsPostgreSQL() {
		value = "CASE WHEN json_valid(" + m + ".metadata) THEN " + value + " END"
	}
	return "CAST(" + value + " AS TEXT)"
}

var discordAuthoredTypes = []string{"0", "19", "20", "23"}

// IsDiscordAuthoredMessageType excludes system notices such as pins.
func IsDiscordAuthoredMessageType(kind int) bool {
	return slices.Contains(discordAuthoredTypes, strconv.Itoa(kind))
}

var discordAuthoredTypesSQL = "'" + strings.Join(discordAuthoredTypes, "','") + "'"

// Retain legacy rows without type metadata.
func (s *Store) draftThreadMessageSQL(m string) string {
	kind := s.draftThreadMetadataSQL(m, "discord_message_type")
	return s.liveMessageSQL(m, "src") +
		" AND (src.source_type <> 'teams' OR " + m + ".sender_id IS NOT NULL)" +
		" AND (src.source_type <> 'discord' OR COALESCE(" + kind + ", '0') IN (" + discordAuthoredTypesSQL + "))"
}

// draftThreadGapSQL flags a linked parent that the scoped walk did not reach,
// whether it is deleted, outside the grant, or missing. All three look the
// same, so nothing about hidden messages leaks. A gap anywhere in the chain can
// disconnect newer siblings. Discord also compares its referenced message ID
// with the linked parent, including pre-merge IDs.
func (s *Store) draftThreadGapSQL(sourceType string, linked bool) string {
	if sourceType != sourceTypeDiscord {
		return `EXISTS (
			SELECT 1 FROM thread t LEFT JOIN thread p ON p.id = t.parent
			WHERE t.parent IS NOT NULL AND p.id IS NULL
		)`
	}
	filter := ""
	if !linked {
		filter = "t.id = ? AND "
	}
	return `EXISTS (
		SELECT 1 FROM thread t
		JOIN messages child ON child.id = t.id
		LEFT JOIN thread p ON p.id = t.parent
		LEFT JOIN messages parent ON parent.id = p.id
		LEFT JOIN source_merge_archive_only_messages original ON original.message_id = p.id
		WHERE ` + filter + `((t.parent IS NOT NULL AND p.id IS NULL)
			OR NULLIF(` + s.draftThreadMetadataSQL("child", "referenced_message_id") + `, '') <>
				COALESCE(NULLIF(original.original_source_message_id, ''), parent.source_message_id, ''))
	)`
}

func (s *Store) latestDraftThreadMessage(ctx context.Context, sourceID, conversationID, targetID, parentID int64, sourceType string, linked bool) (int64, bool, bool, error) {
	scope, senderArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	where := "m.source_id = ? AND m.conversation_id = ? AND " + s.draftThreadMessageSQL("m") + scope
	args := append([]any{sourceID, conversationID}, senderArgs...)
	var prefix string
	incompleteSQL := "FALSE"
	if linked {
		// Follow visible reply links both ways from the target. UNION terminates
		// even on cycles. Check visibility by ID so SQLite can use the two
		// link indexes instead of scanning the channel for every step.
		prefix = `WITH RECURSIVE thread(id, parent) AS (
			SELECT id, reply_to_message_id FROM messages WHERE id = ?
			UNION
			SELECT link.id, link.reply_to_message_id FROM thread t
			JOIN messages link ON link.id = t.parent OR link.reply_to_message_id = t.id
			WHERE EXISTS (
				SELECT 1 FROM messages m JOIN sources src ON src.id = m.source_id
				WHERE m.id = link.id AND ` + where + `
			)
		) `
		args = append([]any{targetID}, args...)
		where = "m.id IN (SELECT id FROM thread)"
	} else if sourceType == sourceTypeSlack || sourceType == sourceTypeSlackdump {
		where += " AND m.reply_to_message_id IS NULL"
	} else if sourceType == sourceTypeDiscord {
		// Native threads use the full timeline, but addressing still depends
		// on the target's own reference. Include only its visible parent.
		prefix = `WITH thread(id, parent) AS (
			SELECT id, reply_to_message_id FROM messages WHERE id = ?
			UNION ALL SELECT id, NULL FROM messages WHERE id = ?
		) `
		args = append([]any{targetID, parentID, targetID}, args...)
	}
	if prefix != "" {
		incompleteSQL = s.draftThreadGapSQL(sourceType, linked)
	}
	// An undated live message makes the newest message unverifiable. Sort
	// those rows first to detect this without walking the thread twice.
	key := s.loopTimeKey(conversationTimelineKey)
	var id int64
	var mine, incomplete bool
	err := s.db.QueryRowContext(ctx, prefix+`SELECT CASE WHEN `+key+` IS NULL THEN 0 ELSE m.id END,
			(`+s.senderNativeOwnershipSQL()+`), `+incompleteSQL+`
		FROM messages m JOIN sources src ON src.id = m.source_id
		WHERE `+where+`
		ORDER BY `+key+` DESC NULLS FIRST, m.id DESC LIMIT 1`, args...).Scan(&id, &mine, &incomplete)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, fmt.Errorf("read newest reply thread message: %w", err)
	}
	return id, id != 0 && mine, incomplete, nil
}
