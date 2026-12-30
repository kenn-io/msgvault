package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store/rawmessage"
)

// TopicAuthor is one message with the contact that wrote it.
type TopicAuthor struct {
	MessageID      int64
	ConversationID int64
	// Counts is false for a message the owner sent, one with no sender, one an
	// automated sender wrote, a system message, or anything but email and chat.
	// Contact is set only when Counts is true.
	Counts              bool
	ListMail            bool
	MessageType         string
	SentAt              *time.Time
	Subject             string
	SenderAuthenticated bool
	Contact             TopicContact
}

// TopicContact is the identity family of a sender: every participant bound
// to its saved person, or its link cluster when it has none.
type TopicContact struct {
	Key      int64
	PersonID int64
	Name     string
	Email    string
	OneWay   bool
}

// PersonAskMeAbout is one current, user-declared ask-me-about value.
type PersonAskMeAbout struct {
	PersonID   int64
	PersonName string
	Value      string
}

// declaredValueLimit caps how many ask-me-about values one read returns.
var declaredValueLimit = 5000

var defaultAutomatedAddressPatterns = persontiers.DefaultConfig().ExcludeAddressPatterns

var discordAuthoredMessageTypes = []int{0, 19, 20, 23}

// topicMessageTypes are email and chat, where the sender wrote the message.
// Other kinds, such as calls, transcripts, issue updates, and deliveries, can
// be generated, so a kind counts only once it is listed here.
var topicMessageTypes = slices.Concat(
	[]string{MessageTypeEmail}, identityindex.ChatFallbackMessageTypes, identityindex.TextMessageTypes)

// SearchTopicMessageIDsContext searches active email and chat messages for
// plain topic terms using the Store's full-text index (falling back to subject
// and snippet when FTS is unavailable). It excludes messages marked from me, so
// they do not crowd out authors.
func (s *Store) SearchTopicMessageIDsContext(
	ctx context.Context, terms []string, after, before *time.Time, limit int,
) (ids []int64, total int64, usedFTS bool, err error) {
	q := &search.Query{
		TextTerms:     terms,
		AfterDate:     after,
		BeforeDate:    before,
		DeletionScope: search.DeletionScopeActive,
	}
	return s.searchTopicMessageIDs(ctx, q, limit, s.ftsSearchReadyContext(ctx))
}

func (s *Store) searchTopicMessageIDs(
	ctx context.Context, q *search.Query, limit int, ftsAvailable bool,
) ([]int64, int64, bool, error) {
	plan := s.buildTopicSearchSQL(ctx, q, ftsAvailable)
	authoredFilter := ` AND NOT COALESCE(m.is_from_me, FALSE) AND COALESCE(m.message_type, '') IN ('` + strings.Join(topicMessageTypes, "', '") + `') AND NOT ` + s.chatwootNonAuthoredMetadataSQL("m")
	from := " FROM messages m " + plan.join + " WHERE " + plan.where + authoredFilter

	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*)"+from, plan.args...).Scan(&total); err != nil {
		if plan.fts && ctx.Err() == nil && s.isTopicFTSUnavailableError(err) {
			return s.searchTopicMessageIDs(ctx, q, limit, false)
		}
		return nil, 0, false, fmt.Errorf("count topic search candidates: %w", err)
	}
	args := append(append([]any{}, plan.args...), plan.orderArgs...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, "SELECT m.id"+from+" ORDER BY "+plan.orderBy+" LIMIT ?", args...)
	if err != nil {
		if plan.fts && ctx.Err() == nil && s.isTopicFTSUnavailableError(err) {
			return s.searchTopicMessageIDs(ctx, q, limit, false)
		}
		return nil, 0, false, fmt.Errorf("query topic search candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]int64, 0, min(limit, int(total)))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, 0, false, fmt.Errorf("scan topic search candidate: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, fmt.Errorf("iterate topic search candidates: %w", err)
	}
	return ids, total, plan.fts, nil
}

// buildTopicSearchSQL restricts full-text topic hits to subject and authored
// body fields so sender/recipient envelope addresses cannot manufacture topic
// evidence. When FTS is unavailable it reuses buildMessageSearchSQL's subject
// and snippet fallback.
func (s *Store) buildTopicSearchSQL(ctx context.Context, q *search.Query, ftsAvailable bool) messageSearchSQL {
	if !ftsAvailable || len(q.TextTerms) == 0 {
		return s.buildMessageSearchSQL(ctx, q, false)
	}
	plan := s.buildMessageSearchSQL(ctx, &search.Query{
		AfterDate:     q.AfterDate,
		BeforeDate:    q.BeforeDate,
		DeletionScope: q.DeletionScope,
	}, false)
	ftsExpr := s.dialect.BuildFTSArg(q.TextTerms)
	if ftsExpr == "" {
		plan.where = "FALSE"
		plan.args = nil
		plan.fts = false
		return plan
	}
	if s.IsPostgreSQL() {
		plan.where = sqldialect.PostgreSQLSubjectBodyPredicate("?", q.TextTerms) + " AND " + plan.where
		plan.args = append([]any{ftsExpr}, plan.args...)
		plan.orderBy = "-ts_rank(ARRAY[0.1, 0.1, 0.4, 1.0]::real[], m.search_fts, to_tsquery('simple', ?)), " + messageSearchDateOrder
		plan.orderArgs = []any{sqldialect.TSQuery(q.TextTerms, "AD", " & ")}
	} else {
		plan.join = "JOIN messages_fts ON messages_fts.rowid = m.id"
		plan.where = "messages_fts MATCH ? AND " + plan.where
		plan.args = append([]any{"{subject body} : (" + ftsExpr + ")"}, plan.args...)
		plan.orderBy = "bm25(messages_fts, 1.0, 10.0, 1.0, 4.0, 1.0, 1.0), " + messageSearchDateOrder
	}
	plan.fts = true
	return plan
}

func (s *Store) isTopicFTSUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if s.dialect.IsNoSuchModuleError(err) {
		return true
	}
	return s.dialect.IsNoSuchTableError(err) && strings.Contains(err.Error(), "messages_fts")
}

func automatedAddress(email string) bool {
	if a, err := mail.ParseAddress(email); err == nil {
		email = a.Address
	}
	if mime.IsNoReplyAddress(email) {
		return true
	}
	local, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return false
	}
	local, _, _ = strings.Cut(local, "+")
	local = strings.ReplaceAll(local, "_", "-")
	for _, pattern := range defaultAutomatedAddressPatterns {
		p := strings.ReplaceAll(strings.TrimSuffix(pattern, "*"), "_", "-")
		if local == p || strings.HasPrefix(local, p+"-") {
			return true
		}
	}
	return false
}

func automatedParticipantSQL(p string) string {
	return `EXISTS (
		SELECT 1 FROM participant_identifiers bi
		WHERE bi.participant_id = ` + p + `.id AND (
			bi.identifier_type IN ('discord_webhook_id', 'discord_application_id', 'discord_automated_id')
			OR (bi.identifier_type = 'slack' AND bi.identifier_value LIKE '%:bot:%')
			OR (bi.identifier_type = 'github' AND bi.identifier_value LIKE '%[bot]')
			OR (bi.identifier_type = 'chatwoot' AND (
				bi.identifier_value LIKE '%/agent\_bot/%' ESCAPE '\'
				OR bi.identifier_value LIKE '%/captain\_assistant/%' ESCAPE '\'))))`
}

func (s *Store) automatedMessageFlagSQL(m string) string {
	if s.IsPostgreSQL() {
		return "COALESCE(" + m + ".metadata ->> 'automated' = 'true', FALSE)"
	}
	return "COALESCE(CASE WHEN json_valid(" + m + ".metadata) THEN json_extract(" + m + ".metadata, '$.automated') = 1 END, FALSE)"
}

func (s *Store) automatedSenderFlagSQL(p string) string {
	return `EXISTS (SELECT 1 FROM messages bm WHERE bm.sender_id = ` + p + `.id AND ` + s.automatedMessageFlagSQL("bm") + `)`
}

func (s *Store) discordSystemMessageSQL(m string) string {
	kind := "CASE WHEN json_valid(" + m + ".metadata) THEN json_extract(" + m + ".metadata, '$.discord_message_type') END"
	if s.IsPostgreSQL() {
		kind = "CAST(" + m + ".metadata ->> 'discord_message_type' AS BIGINT)"
	}
	authored := make([]string, len(discordAuthoredMessageTypes))
	for i, t := range discordAuthoredMessageTypes {
		authored[i] = strconv.Itoa(t)
	}
	return "COALESCE(CASE WHEN " + m + ".message_type = 'discord' THEN " +
		kind + " NOT IN (" + strings.Join(authored, ", ") + ") END, FALSE)"
}

func (s *Store) chatwootNonAuthoredMetadataSQL(m string) string {
	if s.IsPostgreSQL() {
		return "COALESCE(" + m + ".message_type = 'chatwoot' AND ((" + m + ".metadata ->> 'meeting_message_id') ~ '^[1-9][0-9]*$' OR (" + m + ".metadata ->> 'message_type') = '2'), FALSE)"
	}
	return "COALESCE(CASE WHEN " + m + ".message_type = 'chatwoot' AND json_valid(" + m + ".metadata) THEN json_extract(" + m + ".metadata, '$.meeting_message_id') > 0 OR json_extract(" + m + ".metadata, '$.message_type') = 2 END, FALSE)"
}

func ownerIdentifierNamespaceMatch(sourceTypeExpr, idTypeExpr string) string {
	src := "LOWER(" + sourceTypeExpr + ")"
	kind := "LOWER(" + idTypeExpr + ")"
	return `(` + src + ` = ` + kind + `
		OR (` + src + ` = 'slackdump' AND ` + kind + ` = 'slack')
		OR (` + src + ` = 'telegram_sync' AND ` + kind + ` = 'telegram')
		OR (` + src + ` IN ('discord', 'discord_package') AND ` + kind + ` IN ('discord', 'discord_user_id'))
		OR (` + src + ` IN ('signal', 'signal_export') AND ` + kind + ` IN ('signal', 'signal_aci', 'signal_pni', 'phone'))
		OR (` + src + ` = 'whatsapp' AND ` + kind + ` IN ('whatsapp_txt', 'phone'))
		OR (` + src + ` IN ('apple_messages', 'imessage', 'imazing_csv') AND ` + kind + ` IN ('apple_messages', 'imessage', 'imazing_csv', 'phone'))
		OR (` + src + ` IN ('synctech-sms', 'synctech_sms', 'sms') AND ` + kind + ` IN ('synctech-sms', 'synctech_sms', 'sms', 'phone'))
		OR (` + src + ` IN ('google_messages', 'google-messages') AND ` + kind + ` IN ('google_messages', 'google-messages', 'phone'))
		OR (` + src + ` IN ('google_voice', 'google-voice') AND ` + kind + ` IN ('google_voice', 'google-voice', 'phone'))
		OR (` + src + ` = 'x_archive' AND ` + kind + ` = 'x_user')
		OR (` + src + ` = 'linkedin_export' AND ` + kind + ` IN ('linkedin', 'linkedin_export_name'))
		OR (` + src + ` IN ('instagram_comments', 'instagram_mentions') AND ` + kind + ` IN ('instagram_comments', 'instagram_mentions'))
		OR (` + src + ` IN ('beeper', 'twilio') AND ` + kind + ` = 'phone'))`
}

// OwnerFamilyContext returns the archive owner's participants in ID order:
// those matching an account identity by email (cross-source) or provider-scoped
// native identifier, their link clusters, and every participant bound to their
// persons.
func (s *Store) OwnerFamilyContext(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `WITH RECURSIVE owner_cluster(id) AS (
		SELECT p.id FROM account_identities ai
		JOIN participants p ON `+ownerEmailMatch("p.email_address", "ai.address")+`
		UNION
		SELECT pi.participant_id FROM account_identities ai
		JOIN sources src ON src.id = ai.source_id
		JOIN participant_identifiers pi
			ON ((pi.identifier_type = 'email'`+identifierWithoutPrimaryEmail+` AND LOWER(pi.identifier_value) = LOWER(ai.address))
				OR (pi.identifier_type <> 'email' AND pi.identifier_value = ai.address AND `+ownerIdentifierNamespaceMatch("src.source_type", "pi.identifier_type")+`))
		UNION
		SELECT CASE WHEN l.participant_a = oc.id THEN l.participant_b ELSE l.participant_a END
		FROM owner_cluster oc JOIN participant_links l ON l.participant_a = oc.id OR l.participant_b = oc.id
	), owner_family(id) AS (
		SELECT id FROM owner_cluster
		UNION
		SELECT bound.participant_id FROM owner_cluster oc
		JOIN person_participants pp ON pp.participant_id = oc.id
		JOIN person_participants bound ON bound.person_id = pp.person_id
	)
	SELECT id FROM owner_family ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read owner participants: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan owner participant: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read owner participants: %w", err)
	}
	return out, nil
}

func inOwnerFamilySQL(id string, count int) string {
	if count == 0 {
		return "FALSE"
	}
	return id + " IN (" + directoryPlaceholders(count) + ")"
}

func ownerParticipantSQL(id string, count int) string {
	return "(" + inOwnerFamilySQL(id, count) + ` OR EXISTS (
		SELECT 1 FROM messages om WHERE om.sender_id = ` + id + ` AND om.is_from_me))`
}

func topicMessageSenderSQL(m string) string {
	return `COALESCE(` + m + `.sender_id, (
		SELECT MIN(fr.participant_id) FROM message_recipients fr
		WHERE fr.message_id = ` + m + `.id AND LOWER(fr.recipient_type) = 'from'
			AND fr.participant_id IS NOT NULL))`
}

// TopicAuthorsContext resolves the author and identity family of each active
// message ID, excluding owner, automated, and non-authored messages.
func (s *Store) TopicAuthorsContext(ctx context.Context, messageIDs, owner []int64) (map[int64]TopicAuthor, error) {
	out := map[int64]TopicAuthor{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	query := `SELECT m.id, m.conversation_id, COALESCE(m.is_from_me, FALSE), COALESCE(m.list_id, '') <> '',
			(` + s.automatedMessageFlagSQL("m") + ` OR ` + automatedParticipantSQL("p") + ` OR ` + s.automatedSenderFlagSQL("p") + `),
			(` + s.discordSystemMessageSQL("m") + ` OR ` + s.chatwootNonAuthoredMetadataSQL("m") + `),
			COALESCE(m.message_type, ''), COALESCE(m.sent_at, m.received_at, m.internal_date), COALESCE(m.subject, ''), src.source_type,
			p.id, COALESCE(p.email_address, '')
		FROM messages m
		JOIN sources src ON src.id = m.source_id
		LEFT JOIN participants p ON p.id = ` + topicMessageSenderSQL("m") + `
		WHERE m.id IN (` + directoryPlaceholders(len(messageIDs)) + `)
			AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL`
	rows, err := s.db.QueryContext(ctx, query, appendInt64Args(nil, messageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("read topic authors: %w", err)
	}
	defer func() { _ = rows.Close() }()
	senders := map[int64]int64{}
	sourceTypes := map[int64]string{}
	for rows.Next() {
		var (
			a                         TopicAuthor
			fromMe, automated, system bool
			sentAt                    nullableTimestamp
			sender                    sql.NullInt64
			sourceType, email         string
		)
		if err := rows.Scan(&a.MessageID, &a.ConversationID, &fromMe, &a.ListMail, &automated, &system,
			&a.MessageType, &sentAt, &a.Subject, &sourceType, &sender, &email); err != nil {
			return nil, fmt.Errorf("scan topic author: %w", err)
		}
		if sentAt.Valid {
			a.SentAt = &sentAt.Time
		}
		a.SenderAuthenticated = personSweepSourceAuthenticatesSender(sourceType)
		a.Counts = !fromMe && slices.Contains(topicMessageTypes, a.MessageType) && sender.Valid && !automated && !system &&
			!slices.Contains(owner, sender.Int64) && !automatedAddress(email)
		out[a.MessageID] = a
		if a.Counts {
			senders[a.MessageID] = sender.Int64
			sourceTypes[a.MessageID] = sourceType
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read topic authors: %w", err)
	}
	if err := s.dropNonAuthoredRawPayloads(ctx, out, senders, sourceTypes); err != nil {
		return nil, err
	}
	contacts, err := s.topicContactsContext(ctx, senders, owner)
	if err != nil {
		return nil, err
	}
	for id, sender := range senders {
		a := out[id]
		a.Contact, a.Counts = contacts[sender]
		out[id] = a
	}
	return out, nil
}

func (s *Store) dropNonAuthoredRawPayloads(
	ctx context.Context,
	out map[int64]TopicAuthor,
	senders map[int64]int64,
	sourceTypes map[int64]string,
) error {
	var ids []int64
	for id, sourceType := range sourceTypes {
		if sourceType == sourceTypeSlack || sourceType == sourceTypeSlackdump || sourceType == sourceTypeTeams || sourceType == "chatwoot" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	raws, err := s.GetMessageRawsContext(ctx, ids)
	if err != nil {
		return fmt.Errorf("read raw topic message payloads: %w", err)
	}
	for _, id := range ids {
		raw := raws[id]
		if len(raw) == 0 {
			continue
		}
		sourceType := sourceTypes[id]
		if rawPayloadIsAutomatedSender(sourceType, raw) || rawPayloadIsNonAuthoredEvent(sourceType, raw) {
			a := out[id]
			a.Counts = false
			out[id] = a
			delete(senders, id)
		}
	}
	return nil
}

type rawSenderKind uint8

const (
	rawSenderUnknown rawSenderKind = iota
	rawSenderHuman
	rawSenderBot
)

func rawPayloadIsAutomatedSender(sourceType string, raw []byte) bool {
	return classifyRawPayloadSender(sourceType, raw) == rawSenderBot
}

func classifyRawPayloadSender(sourceType string, raw []byte) rawSenderKind {
	switch sourceType {
	case sourceTypeSlack, sourceTypeSlackdump:
		var payload struct {
			User    string `json:"user"`
			BotID   string `json:"bot_id"`
			Subtype string `json:"subtype"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return rawSenderUnknown
		}
		if strings.TrimSpace(payload.BotID) != "" || payload.Subtype == "bot_message" {
			return rawSenderBot
		}
		switch payload.Subtype {
		case "", "thread_broadcast", "file_share", "me_message":
			if strings.TrimSpace(payload.User) != "" {
				return rawSenderHuman
			}
		}
		return rawSenderUnknown
	case sourceTypeTeams:
		var payload struct {
			MessageType string `json:"messageType"`
			From        *struct {
				User *struct {
					ID string `json:"id"`
				} `json:"user"`
				Application *struct {
					ID string `json:"id"`
				} `json:"application"`
			} `json:"from"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return rawSenderUnknown
		}
		if payload.From != nil && payload.From.Application != nil &&
			(payload.From.User == nil || strings.TrimSpace(payload.From.User.ID) == "") {
			return rawSenderBot
		}
		if (payload.MessageType == "" || payload.MessageType == "message") &&
			payload.From != nil && payload.From.User != nil && strings.TrimSpace(payload.From.User.ID) != "" &&
			payload.From.Application == nil {
			return rawSenderHuman
		}
		return rawSenderUnknown
	default:
		return rawSenderUnknown
	}
}

func rawPayloadIsNonAuthoredEvent(sourceType string, raw []byte) bool {
	switch sourceType {
	case sourceTypeSlack, sourceTypeSlackdump:
		var payload struct {
			Subtype string `json:"subtype"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return false
		}
		switch payload.Subtype {
		case "", "thread_broadcast", "file_share", "me_message":
			return false
		default:
			return true
		}
	case sourceTypeTeams:
		var payload struct {
			MessageType string `json:"messageType"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return false
		}
		return payload.MessageType != "" && payload.MessageType != "message"
	case "chatwoot":
		var payload struct {
			ContentType string `json:"content_type"`
			MessageType int    `json:"message_type"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return false
		}
		return payload.ContentType == "voice_call" || payload.MessageType == 2
	default:
		return false
	}
}

func topicFamilyCTEs(prefix, seed string) string {
	return prefix + `component(seed, id) AS (
			SELECT p.id, p.id FROM participants p WHERE ` + seed + `
			UNION
			SELECT c.seed, CASE WHEN l.participant_a = c.id THEN l.participant_b ELSE l.participant_a END
			FROM ` + prefix + `component c JOIN participant_links l ON l.participant_a = c.id OR l.participant_b = c.id
		), ` + prefix + `seed_person(seed, person_id) AS (
			SELECT c.seed, MIN(pp.person_id) FROM ` + prefix + `component c
			JOIN person_participants pp ON pp.participant_id = c.id
			GROUP BY c.seed
		), ` + prefix + `family(seed, id) AS (
			SELECT c.seed, c.id FROM ` + prefix + `component c
			WHERE NOT EXISTS (SELECT 1 FROM ` + prefix + `seed_person sp WHERE sp.seed = c.seed)
			UNION
			SELECT sp.seed, pp.participant_id FROM ` + prefix + `seed_person sp
			JOIN person_participants pp ON pp.person_id = sp.person_id
		)`
}

func (s *Store) topicContactsContext(ctx context.Context, bySender map[int64]int64, owner []int64) (map[int64]TopicContact, error) {
	out := map[int64]TopicContact{}
	senders := slices.Compact(slices.Sorted(maps.Values(bySender)))
	if len(senders) == 0 {
		return out, nil
	}
	received := `JOIN message_recipients mr ON mr.participant_id = f.id
		JOIN messages m ON m.id = mr.message_id
		LEFT JOIN sources src ON src.id = m.source_id
		WHERE LOWER(mr.recipient_type) IN ('to', 'cc', 'bcc')
			AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
			AND ` + FullMessageWhere("m") + `
			AND NOT ` + s.activityUnsentSQL()
	query := `WITH RECURSIVE ` + topicFamilyCTEs("", "p.id IN ("+directoryPlaceholders(len(senders))+")") + `,
		keyed(seed, family_key) AS (
			SELECT seed, MIN(id) FROM family GROUP BY seed
		), owner_seed(seed) AS (
			SELECT f.seed FROM family f WHERE ` + ownerParticipantSQL("f.id", len(owner)) + `
		), contact(seed, family_key) AS (
			SELECT k.seed, k.family_key FROM keyed k
			WHERE NOT EXISTS (SELECT 1 FROM owner_seed os WHERE os.seed = k.seed)
		), direct(seed) AS MATERIALIZED (
			SELECT k.seed FROM contact k WHERE EXISTS (
				SELECT 1 FROM family f ` + received + `
					AND f.seed = k.seed
					AND (m.is_from_me OR ` + inOwnerFamilySQL(topicMessageSenderSQL("m"), len(owner)) + `))
		), inbound(seed, sender) AS MATERIALIZED (
			SELECT k.seed, ` + topicMessageSenderSQL("m") + `
			FROM contact k JOIN family f ON f.seed = k.seed ` + received + `
				AND k.seed NOT IN (SELECT seed FROM direct)
		), ` + topicFamilyCTEs("reply_", "p.id IN (SELECT sender FROM inbound)") + `,
		owner_sender(seed) AS MATERIALIZED (
			SELECT rf.seed FROM reply_family rf WHERE ` + ownerParticipantSQL("rf.id", len(owner)) + `
		), answered(seed) AS (
			SELECT seed FROM direct
			UNION
			SELECT seed FROM inbound WHERE sender IN (SELECT seed FROM owner_sender)
		)
		SELECT k.seed, k.family_key, COALESCE(sp.person_id, 0), COALESCE(per.display_name, ''),
			COALESCE(CASE WHEN ` + FullParticipantNameWhere("kp.id", "kp.display_name") + ` THEN kp.display_name END, ''),
			COALESCE(CASE WHEN ` + FullParticipantValueWhere("kp.id", "'email'", "kp.email_address") + ` THEN kp.email_address END, ''),
			k.seed NOT IN (SELECT seed FROM answered)
		FROM contact k
		JOIN participants kp ON kp.id = COALESCE((
			SELECT p.id FROM family f JOIN participants p ON p.id = f.id
			WHERE f.seed = k.seed AND COALESCE(p.display_name, '') <> '' AND ` + FullParticipantNameWhere("p.id", "p.display_name") + `
			ORDER BY p.id LIMIT 1
		), k.family_key)
		LEFT JOIN seed_person sp ON sp.seed = k.seed
		LEFT JOIN persons per ON per.id = sp.person_id`
	args := appendInt64Args(appendInt64Args(appendInt64Args(appendInt64Args(nil, senders), owner), owner), owner)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read topic contacts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seed int64
		var c TopicContact
		var personName string
		if err := rows.Scan(&seed, &c.Key, &c.PersonID, &personName, &c.Name, &c.Email, &c.OneWay); err != nil {
			return nil, fmt.Errorf("scan topic contact: %w", err)
		}
		if personName != "" {
			c.Name = personName
		}
		out[seed] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read topic contacts: %w", err)
	}
	return out, nil
}

// AskMeAboutValuesContext returns up to declaredValueLimit current declared
// ask_me_about attribute values in person order and whether more exist.
// When match is non-nil, only matching values are retained and only their
// persons undergo secondary address and raw-payload automation checks.
func (s *Store) AskMeAboutValuesContext(
	ctx context.Context, owner []int64, match func(PersonAskMeAbout) bool,
) ([]PersonAskMeAbout, bool, error) {
	args := []any{AttributeUniversalIDAskMeAbout}
	var declared []string
	for _, p := range AllProvenances {
		if p.IsDeclared() {
			declared = append(declared, "?")
			args = append(args, string(p))
		}
	}
	limit := declaredValueLimit
	query := `SELECT v.person_id, COALESCE(per.display_name, ''), v.value_text
		FROM person_attribute_values v
		JOIN attribute_definitions d ON d.id = v.definition_id
		JOIN persons per ON per.id = v.person_id
		WHERE d.universal_id = ? AND v.active_until IS NULL AND v.superseded_at IS NULL
			AND v.source IN (` + strings.Join(declared, ", ") + `)
			AND NOT EXISTS (
				SELECT 1 FROM person_participants bound
				JOIN participants bp ON bp.id = bound.participant_id
				WHERE bound.person_id = v.person_id
					AND (` + ownerParticipantSQL("bp.id", len(owner)) + ` OR ` + automatedParticipantSQL("bp") + `
						OR ` + s.automatedSenderFlagSQL("bp") + `))
			AND NOT EXISTS (
				SELECT 1 FROM person_contact_points cp
				WHERE cp.person_id = v.person_id
					AND cp.address_kind = 'email'
					AND cp.active_until IS NULL AND cp.superseded_at IS NULL
					AND (EXISTS (
						SELECT 1 FROM account_identities ai
						WHERE ` + ownerEmailMatch("cp.normalized_value", "ai.address") + `
							OR ` + ownerEmailMatch("cp.original_value", "ai.address") + `
					) OR EXISTS (
						SELECT 1 FROM participants op
						WHERE ` + ownerParticipantSQL("op.id", len(owner)) + `
							AND (` + ownerEmailMatch("op.email_address", "cp.normalized_value") + `
								OR ` + ownerEmailMatch("op.email_address", "cp.original_value") + `)
					)))
		ORDER BY v.person_id, v.ordinal, v.id
		LIMIT ?`
	args = append(appendInt64Args(appendInt64Args(args, owner), owner), limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("read ask-me-about values: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []PersonAskMeAbout
	for rows.Next() {
		var v PersonAskMeAbout
		if err := rows.Scan(&v.PersonID, &v.PersonName, &v.Value); err != nil {
			return nil, false, fmt.Errorf("scan ask-me-about value: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read ask-me-about values: %w", err)
	}
	truncated := len(out) > limit
	if truncated {
		out = out[:limit]
	}
	if match != nil {
		out = slices.DeleteFunc(out, func(v PersonAskMeAbout) bool { return !match(v) })
	}
	if len(out) == 0 {
		return out, truncated, nil
	}
	automated, err := s.automatedDeclaredPersonsContext(ctx, out)
	if err != nil {
		return nil, false, err
	}
	out = slices.DeleteFunc(out, func(v PersonAskMeAbout) bool { return automated[v.PersonID] })
	return out, truncated, nil
}

func (s *Store) automatedDeclaredPersonsContext(ctx context.Context, values []PersonAskMeAbout) (map[int64]bool, error) {
	out := map[int64]bool{}
	var persons []int64
	for _, v := range values {
		if len(persons) == 0 || persons[len(persons)-1] != v.PersonID {
			persons = append(persons, v.PersonID)
		}
	}
	if len(persons) == 0 {
		return out, nil
	}
	args := appendInt64Args(appendInt64Args(nil, persons), persons)
	rows, err := s.db.QueryContext(ctx, `
		SELECT pp.person_id, COALESCE(p.email_address, '')
		FROM person_participants pp JOIN participants p ON p.id = pp.participant_id
		WHERE pp.person_id IN (`+directoryPlaceholders(len(persons))+`)
		UNION ALL
		SELECT cp.person_id, COALESCE(NULLIF(TRIM(cp.normalized_value), ''), cp.original_value, '')
		FROM person_contact_points cp
		WHERE cp.person_id IN (`+directoryPlaceholders(len(persons))+`)
			AND cp.address_kind = 'email'
			AND cp.active_until IS NULL AND cp.superseded_at IS NULL`, args...)
	if err != nil {
		return nil, fmt.Errorf("read declared person addresses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var person int64
		var email string
		if err := rows.Scan(&person, &email); err != nil {
			return nil, fmt.Errorf("scan declared person address: %w", err)
		}
		out[person] = out[person] || automatedAddress(email)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read declared person addresses: %w", err)
	}
	var remaining []int64
	for _, person := range persons {
		if !out[person] {
			remaining = append(remaining, person)
		}
	}
	if len(remaining) == 0 {
		return out, nil
	}
	if err := s.markPersonsWithAutomatedRawMessagesContext(ctx, remaining, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) markPersonsWithAutomatedRawMessagesContext(
	ctx context.Context, persons []int64, automated map[int64]bool,
) error {
	args := appendInt64Args(nil, persons)
	args = append(args, sourceTypeSlack, sourceTypeSlackdump, sourceTypeTeams)
	rows, err := s.db.QueryContext(ctx, `
		SELECT pp.person_id, pp.participant_id, src.source_type
		FROM person_participants pp
		JOIN messages m ON m.sender_id = pp.participant_id
		JOIN sources src ON src.id = m.source_id
		WHERE pp.person_id IN (`+directoryPlaceholders(len(persons))+`)
			AND src.source_type IN (?, ?, ?)
			AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		GROUP BY pp.person_id, pp.participant_id, src.source_type
		ORDER BY pp.person_id, pp.participant_id, src.source_type`, args...)
	if err != nil {
		return fmt.Errorf("read declared person raw sources: %w", err)
	}
	type candidate struct {
		personID      int64
		participantID int64
		sourceType    string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.personID, &c.participantID, &c.sourceType); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan declared person raw source: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read declared person raw sources: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close declared person raw sources: %w", err)
	}
	for _, c := range candidates {
		if automated[c.personID] {
			continue
		}
		isBot, err := s.participantHasAutomatedRawPayloadContext(ctx, c.participantID, c.sourceType)
		if err != nil {
			return err
		}
		if isBot {
			automated[c.personID] = true
		}
	}
	return nil
}

func (s *Store) participantHasAutomatedRawPayloadContext(
	ctx context.Context, participantID int64, sourceType string,
) (bool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.raw_data, COALESCE(r.compression, '')
		FROM messages m
		JOIN sources src ON src.id = m.source_id
		JOIN message_raw r ON r.message_id = m.id
		WHERE m.sender_id = ?
			AND src.source_type = ?
			AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		ORDER BY m.id DESC`, participantID, sourceType)
	if err != nil {
		return false, fmt.Errorf("read declared person raw messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			compressed  []byte
			compression string
		)
		if err := rows.Scan(&compressed, &compression); err != nil {
			return false, fmt.Errorf("scan declared person raw message: %w", err)
		}
		raw, err := rawmessage.Decode(compressed, sql.NullString{String: compression, Valid: compression != ""})
		if err != nil || len(raw) == 0 {
			continue
		}
		switch classifyRawPayloadSender(sourceType, raw) {
		case rawSenderBot:
			return true, nil
		case rawSenderHuman:
			return false, nil
		case rawSenderUnknown:
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read declared person raw messages: %w", err)
	}
	return false, nil
}
