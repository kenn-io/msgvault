package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// FullObservationWhere admits exact full-room support or independent evidence.
// Legacy chat observations with no support edges cannot borrow another room.
// A Discord data package's rooms follow overrides only, but its observations
// still come from those rooms, so they need the same room support.
// The alias is a trusted SQL identifier, never caller-provided data.
func FullObservationWhere(alias string) string {
	return `(` + alias + `.source IN ('user','carddav_import','vcard_import') OR NOT EXISTS (SELECT 1 FROM sources observation_source WHERE observation_source.id=` + alias + `.source_id AND observation_source.source_type IN ('beeper','slack','slackdump','discord','discord_package','teams')) OR EXISTS (SELECT 1 FROM participant_contact_observation_conversations observation_room CROSS JOIN conversations observation_conversation WHERE observation_room.observation_id=` + alias + `.id AND observation_conversation.id=observation_room.conversation_id AND observation_conversation.source_id=` + alias + `.source_id AND ` + FullConversationWhere("observation_conversation") + `))`
}

func fullObservationTx(ctx context.Context, tx *loggedTx, id int64) (bool, error) {
	var eligible bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observations o WHERE o.id=? AND o.active_until IS NULL AND o.superseded_at IS NULL AND `+FullObservationWhere("o")+`)`, id).Scan(&eligible)
	return eligible, err
}

// ObservationFullEligibleContext is the producer-side admission check. Automatic
// candidate lookups apply the same predicate to the peer observations.
func (s *Store) ObservationFullEligibleContext(ctx context.Context, id int64) (bool, error) {
	var eligible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observations o WHERE o.id=? AND o.active_until IS NULL AND o.superseded_at IS NULL AND `+FullObservationWhere("o")+`)`, id).Scan(&eligible)
	return eligible, err
}
func (s *Store) ListFullParticipantObservationsContext(ctx context.Context, pid int64) ([]ParticipantContactObservation, error) {
	return s.queryParticipantObservationsContext(ctx, participantObservationSelect+` WHERE o.participant_id=? AND o.active_until IS NULL AND o.superseded_at IS NULL AND `+FullObservationWhere("o")+` ORDER BY o.id`, pid)
}
func (s *Store) ConversationFullEligibleContext(ctx context.Context, id int64) (bool, error) {
	var eligible bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`, id).Scan(&eligible)
	return eligible, err
}

func observationOriginFullTx(
	ctx context.Context,
	tx *loggedTx,
	sourceID, conversationID *int64,
) (bool, error) {
	if conversationID != nil {
		if sourceID == nil {
			return false, errors.New("observation conversation must belong to its source")
		}
		var belongs bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM conversations c WHERE c.id=? AND c.source_id=?
		)`, *conversationID, *sourceID).Scan(&belongs); err != nil {
			return false, err
		}
		if !belongs {
			return false, errors.New("observation conversation must belong to its source")
		}
		var eligible bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM conversations c
			WHERE c.id=? AND c.source_id=? AND `+FullConversationWhere("c")+`
		)`, *conversationID, *sourceID).Scan(&eligible)
		return eligible, err
	}
	if sourceID == nil {
		return true, nil
	}
	var eligible bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM sources s WHERE s.id=?
		  AND s.source_type NOT IN ('beeper','slack','slackdump','discord','teams')
	)`, *sourceID).Scan(&eligible)
	return eligible, err
}

func (s *Store) withPolicyAttributionTxContext(ctx context.Context, fn func(*loggedTx) error) error {
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyExclusive)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.withAttributionPreFenceTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			return s.LockPostgresConversationPolicyTx(ctx, tx.Tx, ConversationPolicyExclusive)
		}
		return nil
	}, fn)
}

func (s *Store) recordObservationConversationTx(ctx context.Context, tx *loggedTx, observation *ParticipantContactObservation, room *int64) (bool, error) {
	if room == nil {
		return false, nil
	}
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations WHERE id=? AND source_id=?)`, *room, observation.SourceID).Scan(&valid); err != nil {
		return false, err
	}
	if !valid {
		return false, errors.New("observation conversation must belong to its source")
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO participant_contact_observation_conversations(observation_id,conversation_id) VALUES(?,?) ON CONFLICT(observation_id,conversation_id) DO NOTHING`, observation.Envelope.ID, *room)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}

// Automatic identity publication uses a shared policy fence before its normal
// identity/sync locks. Every check runs on this actual write transaction.
func (s *Store) withConversationPolicyIdentityTx(ctx context.Context, fn func(*loggedTx) error) error {
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyShared)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.withTxLockedContext(ctx, nil, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			if err := s.LockPostgresConversationPolicyTx(ctx, tx.Tx, ConversationPolicyShared); err != nil {
				return err
			}
		}
		return s.lockIdentityMutationTxContext(ctx, tx)
	}, fn)
}

func (s *Store) checkObservationCandidateInputTx(ctx context.Context, tx *loggedTx, input IdentityMatchCandidateInput, left, right int64, serviceID any) error {
	var eligible bool
	predicate := `peer.provider_user_id=?`
	peerScope := ""
	if input.Basis == IdentityMatchServiceScopeUsername {
		predicate = `peer.normalized_value=? AND peer.address_kind='username' AND peer.service_id=?`
		peerScope = ` AND NOT (
          ((origin.scope_kind IS NULL AND peer.scope_kind IS NULL) OR
           (origin.scope_kind IS NOT NULL AND peer.scope_kind IS NOT NULL AND origin.scope_kind=peer.scope_kind))
          AND ((origin.scope_value IS NULL AND peer.scope_value IS NULL) OR
           (origin.scope_value IS NOT NULL AND peer.scope_value IS NOT NULL AND origin.scope_value=peer.scope_value)))`
	}
	args := []any{input.ObservationID, left, right, input.NormalizedValue}
	if input.Basis == IdentityMatchServiceScopeUsername {
		args = append(args, serviceID)
	}
	args = append(args, left, right, input.NormalizedValue)
	if input.Basis == IdentityMatchServiceScopeUsername {
		args = append(args, serviceID)
	}
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observations origin WHERE origin.id=? AND origin.participant_id IN (?,?)
    AND origin.active_until IS NULL AND origin.superseded_at IS NULL AND `+FullObservationWhere("origin")+` AND `+strings.ReplaceAll(predicate, "peer.", "origin.")+`
    AND EXISTS(SELECT 1 FROM participant_contact_observations peer WHERE peer.participant_id IN (?,?) AND peer.participant_id<>origin.participant_id
    AND peer.active_until IS NULL AND peer.superseded_at IS NULL AND `+FullObservationWhere("peer")+` AND `+predicate+peerScope+`))`, args...).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrConversationPolicyStale
	}
	return nil
}

// automaticCandidateStaleSQL reports whether a chat-generated candidate has lost
// its observation pair. CASE keeps PostgreSQL from turning the pair check into
// a join. Without table statistics, that join pairs all observations in the
// archive.
var automaticCandidateStaleSQL = `SELECT EXISTS(SELECT 1 FROM identity_match_candidates c WHERE c.id=?
    AND EXISTS(SELECT 1 FROM identity_match_candidate_sources cs JOIN sources src ON src.id=cs.source_id WHERE cs.candidate_id=c.id AND src.source_type IN ('beeper','slack','slackdump','discord','teams'))
    AND CASE WHEN ` + currentCandidateObservationPairSQL + ` THEN FALSE ELSE TRUE END)`

// Existing candidate endpoints and value identify its observation pair; each
// observation must independently have live exact-room support. The stored
// source relation selects chat-generated candidates, never supplies support.
func (s *Store) checkAutomaticObservationCandidateTx(ctx context.Context, tx *loggedTx, candidate *IdentityMatchCandidate) error {
	if candidate.Source != ProvenanceArchiveObservation || candidate.LeftKind != IdentityMatchParticipant || candidate.RightKind != IdentityMatchParticipant {
		return nil
	}
	var stale bool
	err := tx.QueryRowContext(ctx, automaticCandidateStaleSQL, candidate.ID).Scan(&stale)
	if err != nil {
		return err
	}
	if stale {
		return ErrConversationPolicyStale
	}
	return nil
}

// Evidence retains the revision captured before gathering. Re-reading a newer
// revision at publication would incorrectly bless work from the old policy.
func (s *Store) checkIdentityMatchEvidenceAdmissionTx(ctx context.Context, tx *loggedTx, candidateID int64, input IdentityMatchEvidenceInput) error {
	admission := input.Admission
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key=?),0)`, conversationPolicyRevisionKey).Scan(&revision); err != nil {
		return err
	}
	if revision != admission.PolicyRevision {
		return ErrConversationPolicyStale
	}
	candidate, err := getIdentityMatchCandidateWithoutEvidenceTx(ctx, tx, candidateID)
	if err != nil {
		return err
	}
	if candidate.LeftKind != IdentityMatchParticipant || candidate.RightKind != IdentityMatchParticipant {
		return ErrConversationPolicyStale
	}
	var eligible bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observations o WHERE o.id=? AND o.participant_id IN (?,?) AND o.active_until IS NULL AND o.superseded_at IS NULL AND `+FullObservationWhere("o")+`)`, admission.ObservationID, candidate.LeftID, candidate.RightID).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrConversationPolicyStale
	}
	detail := ""
	if input.Detail != nil {
		detail = *input.Detail
	}
	pair := `SELECT EXISTS(SELECT 1 FROM participant_contact_observations a JOIN participant_contact_observations b ON TRUE
 WHERE a.participant_id=? AND b.participant_id=? AND a.active_until IS NULL AND a.superseded_at IS NULL
 AND b.active_until IS NULL AND b.superseded_at IS NULL AND ` + FullObservationWhere("a") + ` AND ` + FullObservationWhere("b")
	args := []any{candidate.LeftID, candidate.RightID}
	switch input.EvidenceKind {
	case "email", "phone":
		pair += ` AND a.address_kind=? AND b.address_kind=? AND a.normalized_value=? AND b.normalized_value=?`
		args = append(args, input.EvidenceKind, input.EvidenceKind, detail, detail)
	case "stable_provider_id":
		pair += ` AND a.provider_user_id=? AND b.provider_user_id=?`
		args = append(args, detail, detail)
	case "service_scope_username":
		var serviceID int64
		if candidate.ServiceSlug == nil {
			return ErrConversationPolicyStale
		}
		if err := tx.QueryRowContext(ctx, `SELECT id FROM communication_services WHERE slug=?`, *candidate.ServiceSlug).Scan(&serviceID); err != nil {
			return err
		}
		return s.checkObservationCandidateInputTx(ctx, tx, IdentityMatchCandidateInput{ObservationID: admission.ObservationID, Basis: IdentityMatchServiceScopeUsername, NormalizedValue: candidate.NormalizedValue}, candidate.LeftID, candidate.RightID, serviceID)
	case "display_name":
		var leftName, rightName string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(a.display_name,''),COALESCE(b.display_name,''), (`+FullParticipantNameWhere("a.id", "a.display_name")+` AND `+FullParticipantNameWhere("b.id", "b.display_name")+`) FROM participants a JOIN participants b ON TRUE WHERE a.id=? AND b.id=?`, candidate.LeftID, candidate.RightID).Scan(&leftName, &rightName, &eligible); err != nil {
			return err
		}
		if !eligible || leftName == "" || !strings.EqualFold(leftName, rightName) || !strings.EqualFold(leftName, detail) {
			return ErrConversationPolicyStale
		}
	case "conversation_membership":
		ref := ""
		if input.EvidenceRef != nil {
			ref = *input.EvidenceRef
		}
		room, err := strconv.ParseInt(strings.TrimPrefix(ref, "conversation:"), 10, 64)
		if err != nil || !strings.HasPrefix(ref, "conversation:") {
			return ErrConversationPolicyStale
		}
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+` AND EXISTS(SELECT 1 FROM conversation_participants cp WHERE cp.conversation_id=c.id AND cp.participant_id=?) AND EXISTS(SELECT 1 FROM conversation_participants cp WHERE cp.conversation_id=c.id AND cp.participant_id=?))`, room, candidate.LeftID, candidate.RightID).Scan(&eligible); err != nil {
			return err
		}
		if !eligible {
			return ErrConversationPolicyStale
		}
		return nil
	default:
		return ErrConversationPolicyStale
	}
	err = tx.QueryRowContext(ctx, pair+`)`, args...).Scan(&eligible)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrConversationPolicyStale
	}
	return nil
}

// Reconcile only a room whose eligibility just became Full. Ordinary duplicate
// captures retain their no-op path, including all repeated roster replays.
func (s *Store) reconcilePromotedConversationConflictsTx(ctx context.Context, tx *loggedTx, roomID int64) error {
	rows, err := tx.QueryContext(ctx, participantObservationSelect+` WHERE o.active_until IS NULL AND o.superseded_at IS NULL
  AND EXISTS (SELECT 1 FROM participant_contact_observation_conversations support WHERE support.observation_id=o.id AND support.conversation_id=?)
  AND `+FullObservationWhere("o"), roomID)
	if err != nil {
		return fmt.Errorf("load promoted room observations: %w", err)
	}
	observations, err := scanParticipantContactObservations(rows)
	if err != nil {
		return err
	}
	serviceIDs := make(map[string]int64)
	for i := range observations {
		observation := &observations[i]
		var serviceID any
		if observation.ServiceSlug != nil {
			id, ok := serviceIDs[*observation.ServiceSlug]
			if !ok {
				if err := tx.QueryRowContext(ctx, `SELECT id FROM communication_services WHERE slug=?`, *observation.ServiceSlug).Scan(&id); err != nil {
					return err
				}
				serviceIDs[*observation.ServiceSlug] = id
			}
			serviceID = id
		}
		if _, err := s.recordObservationConflictsTx(ctx, tx, observation, serviceID); err != nil {
			return err
		}
	}
	return nil
}

const (
	chatProvenanceSources         = `'beeper','slack','slackdump','discord','teams'`
	chatProvenanceIdentifierTypes = `'beeper','slack','slackdump','discord_user_id','discord_webhook_id','discord_application_id','discord_automated_id','teams'`
)

// A raw participant row can combine several providers after archival merges.
// Eligibility therefore belongs to the observed value, not to that whole row.
func participantChatProvenanceWhere(id string) string {
	// Check chat identifiers first: they stay keyed by participant_id and
	// short-circuit chat participants before touching rooms or messages. Guard
	// the source-backed checks behind one chat-source existence check so an
	// archive without chat sources reads no rooms, observations, or messages.
	// Checking each source through a correlated PK lookup keeps SQLite on the
	// participant indexes even without ANALYZE statistics.
	sourceIsChat := func(sourceIDExpr string) string {
		return `EXISTS(SELECT 1 FROM sources policy_source WHERE policy_source.id=` + sourceIDExpr + ` AND policy_source.source_type IN (` + chatProvenanceSources + `))`
	}
	// Walking a mail-only participant's messages to find no chat link costs one
	// row per message, so a missing chat_message_participants row rules the walk
	// out first. Until the migration that fills that table is recorded, every
	// participant takes the walk.
	chatMessageLinkPossible := `(EXISTS(SELECT 1 FROM chat_message_participants policy_link WHERE policy_link.participant_id=` + id + `) OR NOT EXISTS(SELECT 1 FROM applied_migrations policy_ledger WHERE policy_ledger.name='` + migrationChatMessageParticipants + `'))`
	return `(EXISTS(SELECT 1 FROM participant_identifiers policy_identifier WHERE policy_identifier.participant_id=` + id + ` AND policy_identifier.identifier_type IN (` + chatProvenanceIdentifierTypes + `)) OR (EXISTS(SELECT 1 FROM sources policy_source WHERE policy_source.source_type IN (` + chatProvenanceSources + `)) AND (EXISTS(SELECT 1 FROM conversation_participants policy_member JOIN conversations policy_room ON policy_room.id=policy_member.conversation_id WHERE policy_member.participant_id=` + id + ` AND ` + sourceIsChat("policy_room.source_id") + `) OR EXISTS(SELECT 1 FROM participant_contact_observations policy_observation WHERE policy_observation.participant_id=` + id + ` AND ` + sourceIsChat("policy_observation.source_id") + `) OR (` + chatMessageLinkPossible + ` AND (EXISTS(SELECT 1 FROM messages policy_message WHERE policy_message.sender_id=` + id + ` AND ` + sourceIsChat("policy_message.source_id") + `) OR EXISTS(SELECT 1 FROM message_recipients policy_recipient JOIN messages policy_message ON policy_message.id=policy_recipient.message_id WHERE policy_recipient.participant_id=` + id + ` AND ` + sourceIsChat("policy_message.source_id") + `))))))`
}

// sqliteChatProvenanceParticipantsCTE precomputes the exact set of participant
// IDs matched by participantChatProvenanceWhere once per bulk cache export.
// Starting from chat sources avoids scanning every non-chat message and
// recipient row of non-chat participants when an archive mixes large WhatsApp
// or email history with chat sources.
const sqliteChatProvenanceParticipantsCTE = `WITH chat_sources(id) AS MATERIALIZED (
	SELECT policy_source.id FROM sources policy_source
	WHERE policy_source.source_type IN (` + chatProvenanceSources + `)
),
chat_participants(participant_id) AS MATERIALIZED (
	SELECT policy_member.participant_id
	FROM chat_sources policy_source
	CROSS JOIN conversations policy_room
	CROSS JOIN conversation_participants policy_member
	WHERE policy_room.source_id=policy_source.id
	  AND policy_member.conversation_id=policy_room.id
	UNION
	SELECT policy_observation.participant_id
	FROM chat_sources policy_source
	CROSS JOIN participant_contact_observations policy_observation
	WHERE policy_observation.source_id=policy_source.id
	  AND policy_observation.source_id IS NOT NULL
	UNION
	SELECT policy_message.sender_id
	FROM chat_sources policy_source
	CROSS JOIN messages policy_message
	WHERE policy_message.source_id=policy_source.id
	  AND policy_message.sender_id IS NOT NULL
	UNION
	SELECT policy_recipient.participant_id
	FROM chat_sources policy_source
	CROSS JOIN messages policy_message
	CROSS JOIN message_recipients policy_recipient
	WHERE policy_message.source_id=policy_source.id
	  AND policy_recipient.message_id=policy_message.id
	UNION
	SELECT policy_identifier.participant_id
	FROM participant_identifiers policy_identifier
	WHERE policy_identifier.identifier_type IN (` + chatProvenanceIdentifierTypes + `)
)`

// FullParticipantValueWhere returns the SQL predicate for using one exact
// participant email or phone value. Chat-derived values need support in a
// Full room or independent curated evidence; an eligible room membership alone
// cannot authorize another value on a merged participant row.
func FullParticipantValueWhere(id, kind, value string) string {
	return `(NOT ` + participantChatProvenanceWhere(id) + ` OR ` + fullParticipantChatValueSupportWhere(id, kind, value) + `)`
}

// A participant keeps the phone number its source sent, which can be
// formatted, while observations store E.164. Phone support therefore compares
// the stored number with its formatting characters removed.
func fullParticipantChatValueSupportWhere(id, kind, value string) string {
	normalizedMatch := `value_observation.normalized_value=LOWER(` + value + `)`
	if kind != `'email'` {
		phoneMatch := `value_observation.normalized_value=` + StrippedPhoneSQL(value)
		if kind == `'phone'` {
			normalizedMatch = `(` + normalizedMatch + ` OR ` + phoneMatch + `)`
		} else {
			normalizedMatch = `(` + normalizedMatch + ` OR (` + kind + `='phone' AND ` + phoneMatch + `))`
		}
	}
	// Start from person_participants (UNIQUE(participant_id)) before joining
	// person_contact_points so SQLite never scans person_contact_points when
	// sqlite_stat1 is stale.
	clauses := []string{
		`EXISTS(SELECT 1 FROM participant_contact_observations value_observation WHERE value_observation.participant_id=` + id + ` AND value_observation.address_kind=` + kind + ` AND ` + normalizedMatch + ` AND value_observation.active_until IS NULL AND value_observation.superseded_at IS NULL AND ` + FullObservationWhere("value_observation") + `)`,
		`EXISTS(SELECT 1 FROM person_participants value_person CROSS JOIN person_contact_points value_contact WHERE value_person.participant_id=` + id + ` AND value_contact.person_id=value_person.person_id AND value_contact.address_kind=` + kind + ` AND value_contact.normalized_value=LOWER(` + value + `) AND value_contact.source IN ('user','carddav_import','vcard_import') AND value_contact.active_until IS NULL AND value_contact.superseded_at IS NULL)`,
	}
	if kind != `'phone'` {
		emailClause := `EXISTS(SELECT 1 FROM message_recipients value_recipient JOIN messages value_message ON value_message.id=value_recipient.message_id WHERE value_recipient.participant_id=` + id + ` AND LOWER(value_recipient.email_address)=LOWER(` + value + `) AND ` + LiveMessagesWhere("value_message", true) + ` AND ` + FullMessageWhere("value_message") + `)`
		if kind == `'email'` {
			clauses = append(clauses, emailClause)
		} else {
			clauses = append(clauses, `(`+kind+`='email' AND `+emailClause+`)`)
		}
	}
	if kind != `'email'` {
		phoneClause := `EXISTS(SELECT 1 FROM participant_identifiers native_phone WHERE native_phone.participant_id=` + id + ` AND native_phone.identifier_value=` + value + ` AND native_phone.identifier_type IN ('imessage','whatsapp','sms','synctech_sms','imazing_csv','google_voice','google-voice','google_messages','google-messages','signal') AND ` + nativeParticipantIdentifierHistoryWhere("native_phone") + `)`
		if kind == `'phone'` {
			clauses = append(clauses, phoneClause)
		} else {
			clauses = append(clauses, `(`+kind+`='phone' AND `+phoneClause+`)`)
		}
	}
	return `(` + strings.Join(clauses, ` OR `) + `)`
}

// SenderEligibility permits a sender value with Full-room or independent
// support. Its signature matches search.SenderEligibility.
func SenderEligibility(participant, value, kind string) string {
	switch kind {
	case "name":
		return FullParticipantNameWhere(participant+".id", value)
	case "phone":
		return FullParticipantValueWhere(participant+".id", "'phone'", value)
	default:
		return FullParticipantValueWhere(participant+".id", "'email'", value)
	}
}

// Identifier classification is persisted by the existing provider normalizers.
// Equal opaque provider IDs alone do not identify a namespace or an account.
func (s *Store) fullParticipantIdentifierWhere(alias string) string {
	return fullParticipantIdentifierWhere(alias, s.IsPostgreSQL())
}

// FullParticipantIdentifierWhereSQLite returns the SQL predicate used by
// participant identity projections sourced from a SQLite archive.
func FullParticipantIdentifierWhereSQLite(alias string) string {
	return fullParticipantIdentifierWhere(alias, false)
}

// FullParticipantIdentifierWherePostgres returns the participant identifier
// eligibility predicate for PostgreSQL archive projections.
func FullParticipantIdentifierWherePostgres(alias string) string {
	return fullParticipantIdentifierWhere(alias, true)
}

func fullIdentifierObservationWhere(alias, observation string, postgres bool) string {
	nullSafeEqual := "IS"
	if postgres {
		nullSafeEqual = "IS NOT DISTINCT FROM"
	}
	classification := observation + `.service_id ` + nullSafeEqual + ` ` + alias + `.service_id
 AND ` + observation + `.scope_kind ` + nullSafeEqual + ` ` + alias + `.scope_kind
 AND ` + observation + `.scope_value ` + nullSafeEqual + ` ` + alias + `.scope_value`
	return observation + `.participant_id=` + alias + `.participant_id
 AND ` + observation + `.active_until IS NULL AND ` + observation + `.superseded_at IS NULL
 AND ` + FullObservationWhere(observation) + `
 AND ` + classification
}

// beeperIdentifierOriginSQL returns the observed user ID and the predicate
// proving that it belongs to this exact account-qualified identifier.
func beeperIdentifierOriginSQL(alias, observation, source, originSource string, postgres bool) (user, match string) {
	// Beeper's identifier is its account/user fallback anchor; provider_user_id
	// may instead be a native provider key. Source merges move observations to the
	// destination source, while source_ref retains the account that originally
	// supplied the participant. Rebuild against that account, not the observation's
	// current source, using byte lengths for the length-delimited anchor and
	// character positions for the textual source ref.
	prefix := `('beeper:' || ` + originSource + `.identifier || ':')`
	user = `SUBSTR(` + observation + `.source_ref,LENGTH(` + prefix + `)+1)`
	byteLength := func(value string) string {
		if postgres {
			return `OCTET_LENGTH(` + value + `)`
		}
		return `LENGTH(CAST(` + value + ` AS BLOB))`
	}
	anchor := `('beeper:' || CAST(` + byteLength(originSource+`.identifier`) + ` AS TEXT) || ':' || ` + originSource + `.identifier || ':' || CAST(` + byteLength(user) + ` AS TEXT) || ':' || ` + user + `)`
	match = originSource + `.source_type='beeper'
	 AND ` + source + `.source_type='beeper'
	 AND SUBSTR(` + observation + `.source_ref,1,LENGTH(` + prefix + `))=` + prefix + `
	 AND LENGTH(` + user + `)>0 AND ` + alias + `.identifier_value=` + anchor
	return user, match
}

func fullParticipantIdentifierChatSupportWhere(alias string, postgres bool) string {
	const observation = "identifier_observation"
	const source = "identifier_source"
	const originSource = "identifier_origin_source"
	_, match := beeperIdentifierOriginSQL(alias, observation, source, originSource, postgres)
	beeper := alias + `.identifier_type='beeper' AND EXISTS(SELECT 1 FROM sources ` + originSource + ` WHERE ` + match + `)`
	// A Slack export or Discord data package records the service's own IDs
	// under its own source type.
	provider := alias + `.identifier_type<>'beeper' AND ` + observation + `.provider_user_id=` + alias + `.identifier_value
 AND (` + source + `.source_type=` + alias + `.identifier_type
 OR (` + source + `.source_type='slackdump' AND ` + alias + `.identifier_type='slack')
 OR EXISTS(SELECT 1 FROM communication_services identifier_service WHERE identifier_service.id=` + alias + `.service_id
 AND (identifier_service.slug=` + source + `.source_type OR (identifier_service.slug='discord' AND ` + source + `.source_type='discord_package'))))`
	return `((` + alias + `.identifier_type IN ('email','phone') AND ` + fullParticipantChatValueSupportWhere(alias+".participant_id", alias+".identifier_type", alias+".identifier_value") + `) OR (` + alias + `.identifier_type NOT IN ('email','phone') AND (` + nativeParticipantIdentifierHistoryWhere(alias) + ` OR EXISTS(
 SELECT 1 FROM participant_contact_observations ` + observation + `
 LEFT JOIN sources ` + source + ` ON ` + source + `.id=` + observation + `.source_id
 WHERE ` + fullIdentifierObservationWhere(alias, observation, postgres) + ` AND ((` + beeper + `) OR (` + provider + `))))))`
}

func fullParticipantIdentifierWhere(alias string, postgres bool) string {
	return `(NOT ` + participantChatProvenanceWhere(alias+".participant_id") + ` OR ` + fullParticipantIdentifierChatSupportWhere(alias, postgres) + `)`
}

// Native import evidence is tied to one exact stored identifier and a message
// from the corresponding non-chat provider. This uses existing archive rows so
// older imports retain their independent phone/service support after a chat
// room becomes Cold.
//
// Keep the sender and recipient checks in separate EXISTS arms and verify the
// source by primary key inside each arm so SQLite uses idx_messages_sender and
// idx_message_recipients_participant instead of scanning every message in the
// native source. Guard both arms with a source-table check so non-native
// identifier types (such as Slack or Beeper) skip message lookups altogether.
func nativeParticipantIdentifierHistoryWhere(identifier string) string {
	typeValue := identifier + `.identifier_type`
	providerMatch := `(native_source.source_type=` + typeValue + `
 OR (native_source.source_type='apple_messages' AND ` + typeValue + `='imessage')
 OR (native_source.source_type IN ('synctech-sms','synctech_sms') AND ` + typeValue + `='sms')
 OR (native_source.source_type IN ('google_messages','google-messages') AND ` + typeValue + ` IN ('google_messages','google-messages'))
 OR (native_source.source_type IN ('signal','signal_export') AND ` + typeValue + ` IN ('signal','signal_aci','signal_pni'))
 OR EXISTS(SELECT 1 FROM communication_services native_service WHERE native_service.slug=native_source.source_type AND native_service.slug=` + typeValue + `))`
	nativeSourceWhere := `native_source.source_type IN ('apple_messages','imessage','whatsapp','sms','synctech-sms','synctech_sms','google_messages','google-messages','imazing_csv','google_voice','google-voice','signal','signal_export','line') AND ` + providerMatch
	sourceMatches := `EXISTS(SELECT 1 FROM sources native_source WHERE native_source.id=native_message.source_id AND ` + nativeSourceWhere + `)`
	return `(EXISTS(SELECT 1 FROM sources native_source WHERE ` + nativeSourceWhere + `) AND (EXISTS(SELECT 1 FROM messages native_message WHERE native_message.sender_id=` + identifier + `.participant_id AND ` + sourceMatches + `) OR EXISTS(SELECT 1 FROM message_recipients native_recipient JOIN messages native_message ON native_message.id=native_recipient.message_id WHERE native_recipient.participant_id=` + identifier + `.participant_id AND ` + sourceMatches + `)))`
}

func fullParticipantChatNameSupportWhere(id, value string) string {
	return `(EXISTS(
 SELECT 1 FROM participant_contact_observations name_observation
 WHERE name_observation.participant_id=` + id + ` AND name_observation.address_kind='display_name'
 AND TRIM(` + value + `) IN (name_observation.normalized_value, TRIM(name_observation.original_value))
 AND name_observation.active_until IS NULL AND name_observation.superseded_at IS NULL
 AND ` + FullObservationWhere("name_observation") + `) OR EXISTS(
 SELECT 1 FROM message_recipients name_recipient JOIN messages name_message ON name_message.id=name_recipient.message_id
 WHERE name_recipient.participant_id=` + id + ` AND name_recipient.display_name=` + value + `
 AND ` + FullMessageWhere("name_message") + ` AND ` + LiveMessagesWhere("name_message", true) + `))`
}

// FullParticipantNameWhere returns the SQL predicate for using one exact raw
// participant display name. Chat-derived names require a matching display
// value on a live Full message or a surviving Full-room name observation.
// Exact native and curated name observations remain independent support; a
// sender or roster ID alone cannot attest to the name stored on its shared row.
// Curated profile names are read separately from this fallback.
// Observations store trimmed names; participant rows keep the raw value. SQL
// TRIM strips only ASCII spaces, so the raw original value is compared the
// same way for names padded with tabs or Unicode whitespace. Callers bind
// value once per occurrence; keep its occurrence count unchanged.
func FullParticipantNameWhere(id, value string) string {
	return `(NOT ` + participantChatProvenanceWhere(id) + ` OR ` + fullParticipantChatNameSupportWhere(id, value) + `)`
}

// ParticipantExportQuerySQLite returns the SQLite SELECT used by analytics
// cache exports for participants. It computes chat provenance once for the
// export instead of four times per participant, skips NULL values, and
// evaluates email eligibility once for both email_address and domain.
func ParticipantExportQuerySQLite(hexEncodeText bool) string {
	wrap := func(expression string) string {
		if hexEncodeText {
			return "HEX(CAST(" + expression + " AS BLOB))"
		}
		return expression
	}
	return sqliteChatProvenanceParticipantsCTE + `,
evaluated AS MATERIALIZED (
	SELECT
		p.id,
		p.email_address,
		p.domain,
		p.display_name,
		p.phone_number,
		(cp.participant_id IS NOT NULL) AS has_chat,
		CASE
			WHEN p.email_address IS NULL AND p.domain IS NULL THEN 0
			WHEN cp.participant_id IS NULL THEN 1
			WHEN p.email_address IS NULL THEN 0
			WHEN ` + fullParticipantChatValueSupportWhere("p.id", "'email'", "p.email_address") + ` THEN 1
			ELSE 0
		END AS email_ok
	FROM participants p
	LEFT JOIN chat_participants cp ON cp.participant_id=p.id
)
SELECT
	e.id,
	` + wrap("CASE WHEN e.email_ok THEN e.email_address END") + ` AS email_address,
	` + wrap("CASE WHEN e.email_ok THEN e.domain END") + ` AS domain,
	` + wrap("CASE WHEN e.display_name IS NOT NULL AND (NOT e.has_chat OR "+fullParticipantChatNameSupportWhere("e.id", "e.display_name")+") THEN e.display_name END") + ` AS display_name,
	` + wrap("CASE WHEN e.phone_number IS NOT NULL AND (NOT e.has_chat OR "+fullParticipantChatValueSupportWhere("e.id", "'phone'", "e.phone_number")+") THEN e.phone_number END") + ` AS phone_number
FROM evaluated e`
}

// ParticipantIdentifierExportQuerySQLite returns the SQLite SELECT used by
// analytics cache exports for participant_identifiers.
func ParticipantIdentifierExportQuerySQLite(hexEncodeText bool) string {
	identifierType, identifierValue, displayValue := "pi.identifier_type", "pi.identifier_value", "pi.display_value"
	if hexEncodeText {
		identifierType = "HEX(CAST(" + identifierType + " AS BLOB))"
		identifierValue = "HEX(CAST(" + identifierValue + " AS BLOB))"
		displayValue = "HEX(CAST(" + displayValue + " AS BLOB))"
	}
	return sqliteChatProvenanceParticipantsCTE + `
SELECT
	pi.participant_id,
	` + identifierType + ` AS identifier_type,
	` + identifierValue + ` AS identifier_value,
	` + displayValue + ` AS display_value,
	pi.is_primary
FROM participant_identifiers pi
LEFT JOIN chat_participants cp ON cp.participant_id=pi.participant_id
WHERE cp.participant_id IS NULL OR ` + fullParticipantIdentifierChatSupportWhere("pi", false)
}

// FullParticipantDisplaySQL renders the eligible display fallback for a
// participant row joined under alias. Keep embedding assembly and publication
// digest checks on the same value-level policy.
func FullParticipantDisplaySQL(alias string) string {
	name := `CASE WHEN ` + FullParticipantNameWhere(alias+`.id`, alias+`.display_name`) + ` THEN ` + alias + `.display_name END`
	email := `CASE WHEN ` + FullParticipantValueWhere(alias+`.id`, `'email'`, alias+`.email_address`) + ` THEN ` + alias + `.email_address END`
	phone := `CASE WHEN ` + FullParticipantValueWhere(alias+`.id`, `'phone'`, alias+`.phone_number`) + ` THEN ` + alias + `.phone_number END`
	return `COALESCE(NULLIF(TRIM(` + name + `), ''), NULLIF(` + email + `, ''), NULLIF(` + phone + `, ''), '')`
}

func mapInt64Set(values []int64) map[int64]struct{} {
	set := make(map[int64]struct{}, len(values))
	for _, value := range values {
		if value > 0 {
			set[value] = struct{}{}
		}
	}
	return set
}

// StrippedPhoneSQL removes the separators a formatted phone number carries,
// so "+1 (202) 555-0123" compares equal to its E.164 form.
func StrippedPhoneSQL(value string) string {
	stripped := value
	for _, separator := range []string{"(0)", " ", "(", ")", "-", "."} {
		stripped = "REPLACE(" + stripped + ",'" + separator + "','')"
	}
	return stripped
}
