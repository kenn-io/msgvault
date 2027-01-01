package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// rawEmailImportSQL is true when an importer read message m from an email file.
// Source merges rewrite provider IDs, so inspect their preserved original ID too.
// Importer-generated IDs never contain the native IMAP mailbox|uid separator.
func rawEmailImportSQL(m string) string {
	original := `COALESCE(NULLIF((SELECT p.original_source_message_id
  FROM source_merge_archive_only_messages p WHERE p.message_id=` + m + `.id), ''), ` + m + `.source_message_id)`
	return `(COALESCE(NULLIF(` + m + `.message_type,''),'email')='email' AND ` + original + ` NOT LIKE '%|%' AND (
  ` + original + ` LIKE 'mbox-%' OR ` + original + ` LIKE 'eml-%' OR
  ` + original + ` LIKE 'maildir-%' OR ` + original + ` LIKE 'emlx-%' OR
  ` + original + ` LIKE 'pst-%'))`
}

// senderNativeOwnershipSQL is true when the source itself marks message m as the
// owner's. Raw email imports can carry historical address-derived ownership.
func (s *Store) senderNativeOwnershipSQL() string {
	sent := SentConfirmedSQL(s.dialect, "", "m", "src")
	// Microsoft mail sets the flag for every message with the owner's address in
	// From, which its sender chooses. Only the Sent Items and Drafts folders count.
	return `(CASE src.source_type WHEN 'msmail' THEN ` + sent + ` OR ` + outboundEvidenceExistsSQL("m") + `
  WHEN 'gmail' THEN COALESCE(m.source_is_from_me,FALSE) OR ` + sent + `
  WHEN 'imap' THEN COALESCE(m.source_is_from_me,FALSE) OR ` + sent + `
  ELSE COALESCE(m.source_is_from_me,FALSE) END) AND NOT ` + rawEmailImportSQL("m")
}

const (
	MaxSenderRelationshipAddresses = 100
	maxSenderRelationshipSources   = 512
	maxSenderRelationshipMessages  = 2048
	maxSenderRelationshipAudience  = 10000
)

// ErrSenderRelationshipLimit means the lookup could not establish a complete
// answer within its metadata budget. Callers must report uncertainty rather
// than treating the missing evidence as an unrelated address.
var ErrSenderRelationshipLimit = errors.New("sender relationship metadata budget exceeded")

type SenderRelationshipEvidence struct {
	// Relationship is one of contact, known, or none. It is independent of
	// message authentication and never inferred from message content.
	Relationship  string `json:"relationship"`
	SeenInArchive bool   `json:"seen_in_archive"`
}

type SenderRelationshipOptions struct {
	AllowedSourceIDs []int64
	// ExcludeMessageID prevents a draft receipt from using the draft itself
	// as prior history, even if dedup retained source-native sent evidence.
	ExcludeMessageID int64
}

// SenderRelationships derives address-level relationships without reading
// message bodies. Keys are lowercase, trimmed addresses. Participant aliases
// never transfer a curated binding or a send to another envelope address.
// nil allowedSourceIDs means the whole archive; a nonnil empty slice means no
// evidence. Every history lookup, including scoped contact reachability, uses
// that source scope. The result is not an authentication verdict.
func (s *Store) SenderRelationships(ctx context.Context, addresses []string, allowedSourceIDs []int64) (map[string]SenderRelationshipEvidence, error) {
	return s.SenderRelationshipsWithOptions(ctx, addresses, SenderRelationshipOptions{AllowedSourceIDs: allowedSourceIDs})
}

func (s *Store) SenderRelationshipsWithOptions(ctx context.Context, addresses []string, options SenderRelationshipOptions) (map[string]SenderRelationshipEvidence, error) {
	allowedSourceIDs := options.AllowedSourceIDs
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.ExcludeMessageID < 0 {
		return nil, errors.New("sender relationship excluded message id must not be negative")
	}
	if len(addresses) > MaxSenderRelationshipAddresses || len(allowedSourceIDs) > maxSenderRelationshipSources {
		return nil, ErrSenderRelationshipLimit
	}
	result := make(map[string]SenderRelationshipEvidence, len(addresses))
	for _, raw := range addresses {
		address := strings.ToLower(strings.TrimSpace(raw))
		if !validSenderRelationshipAddress(address) {
			return nil, errors.New("invalid sender relationship address")
		}
		result[address] = SenderRelationshipEvidence{Relationship: "none"}
	}
	sources := slices.Clone(allowedSourceIDs)
	for _, id := range sources {
		if id <= 0 {
			return nil, errors.New("sender relationship source id must be positive")
		}
	}
	slices.Sort(sources)
	sources = slices.Compact(sources)
	if len(result) == 0 || (allowedSourceIDs != nil && len(sources) == 0) {
		return result, nil
	}
	keys := slices.Sorted(maps.Keys(result))
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		if err := s.senderContactRelationships(ctx, tx, keys, sources, allowedSourceIDs != nil, options.ExcludeMessageID, result); err != nil {
			return err
		}
		return s.senderKnownRelationships(ctx, tx, keys, sources, options.ExcludeMessageID, result)
	})
	if err != nil {
		return nil, fmt.Errorf("resolve sender relationships: %w", err)
	}
	return result, nil
}

// validSenderRelationshipAddress expects a trimmed, lowercase address.
func validSenderRelationshipAddress(address string) bool {
	return address != "" && len(address) <= 512 && !strings.ContainsFunc(address, unicode.IsControl)
}

// senderSourceScope is only used with queries whose message alias is m.
func senderSourceScope(sources []int64, excluded int64) (string, []any) {
	var predicate string
	var args []any
	if excluded > 0 {
		predicate = " AND m.id<>?"
		args = append(args, excluded)
	}
	if len(sources) > 0 {
		predicate += " AND m.source_id IN (" + dbcore.Placeholders(len(sources)) + ")"
		args = appendInt64Args(args, sources)
	}
	return predicate, args
}

// Recipient evidence requires the historical envelope. Missing snapshots must
// not inherit the current address of a renamed or merged participant.
const senderRecipientAddress = `LOWER(TRIM(mr.email_address))`
const senderRecipientAddressPresent = `mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''`
const senderRequestedEnvelope = senderRecipientAddress + `=requested.address AND ` + senderRecipientAddressPresent

func (s *Store) senderContactQuery(keys []string, sources []int64, scoped bool, excluded int64) (string, []any) {
	values := strings.TrimSuffix(strings.Repeat("(?),", len(keys)), ",")
	args := make([]any, 0, len(keys)+len(sources)*5)
	for _, key := range keys {
		args = append(args, key)
	}
	scope, sourceArgs := senderSourceScope(sources, excluded)
	// Materialize at most one match per requested address. Each probe can
	// stop at the first qualifying envelope, even for a frequent recipient.
	query := `WITH requested(address) AS (VALUES ` + values + `),
		real_matches(address) AS MATERIALIZED (
			SELECT requested.address FROM requested
			WHERE (
				SELECT 1 FROM message_recipients mr
				JOIN messages m ON m.id=mr.message_id
				JOIN sources src ON src.id=m.source_id
				WHERE ` + senderRequestedEnvelope + `
				AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
				AND NOT ` + s.activityUnsentSQL() + scope + `
				LIMIT 1
			)=1
		),
		contacts(address) AS MATERIALIZED (
			SELECT requested.address
			FROM requested
			JOIN participants p ON LOWER(p.email_address)=requested.address
			JOIN person_participants pp ON pp.participant_id=p.id
			GROUP BY requested.address
		),
		saved_contacts(address) AS MATERIALIZED (
			SELECT requested.address
			FROM requested
			WHERE EXISTS (SELECT 1 FROM person_contact_points cp
				WHERE cp.address_kind='email' AND cp.service_id IS NULL AND LOWER(TRIM(cp.normalized_value))=requested.address
				AND cp.active_until IS NULL AND cp.superseded_at IS NULL
				AND cp.source IN ('user','carddav_import','vcard_import'))
		)`
	args = append(args, sourceArgs...)
	if !scoped {
		// The owner's explicitly saved addresses count without history: a draft
		// cannot create one. A participant binding can attach to a participant
		// that only a draft introduced, so it counts without history only when
		// the address has none at all, drafts included. Mutable participant
		// pointers are negative evidence for that fallback, never positive
		// evidence of an envelope address after a participant merge.
		// Use a scalar probe so PostgreSQL cannot turn EXISTS into a hash
		// join that groups every envelope in the archive for a batch.
		query += `,
			envelope_uses(address) AS MATERIALIZED (
				SELECT requested.address FROM requested
				WHERE (
					SELECT 1 FROM message_recipients mr
					JOIN messages m ON m.id=mr.message_id
					WHERE ` + senderRequestedEnvelope + scope + `
					LIMIT 1
				)=1
			),
			requested_participants(address, id) AS MATERIALIZED (
				SELECT requested.address, p.id FROM requested
				JOIN participants p ON LOWER(TRIM(p.email_address))=requested.address
			),
			participant_uses(address) AS MATERIALIZED (
				SELECT p.address FROM requested_participants p
				WHERE (SELECT 1 FROM messages m WHERE m.sender_id=p.id` + scope + ` LIMIT 1)=1
					OR (SELECT 1 FROM message_recipients mr JOIN messages m ON m.id=mr.message_id
						WHERE mr.participant_id=p.id` + scope + ` LIMIT 1)=1
					OR (SELECT 1 FROM conversation_participants cp JOIN messages m ON m.conversation_id=cp.conversation_id
						WHERE cp.participant_id=p.id` + scope + ` LIMIT 1)=1
				GROUP BY p.address
			)`
		args = append(args, sourceArgs...)
		args = append(args, sourceArgs...)
		args = append(args, sourceArgs...)
		args = append(args, sourceArgs...)
	}
	query += `
		SELECT requested.address,
		CASE WHEN (contacts.address IS NOT NULL OR saved_contacts.address IS NOT NULL) AND real_matches.address IS NOT NULL`
	if !scoped {
		query += ` OR saved_contacts.address IS NOT NULL
			OR (contacts.address IS NOT NULL AND envelope_uses.address IS NULL AND participant_uses.address IS NULL)`
	}
	query += ` THEN 1 ELSE 0 END,
		CASE WHEN real_matches.address IS NOT NULL THEN 1 ELSE 0 END
		FROM requested
		LEFT JOIN contacts ON contacts.address=requested.address
		LEFT JOIN saved_contacts ON saved_contacts.address=requested.address
		LEFT JOIN real_matches ON real_matches.address=requested.address`
	if !scoped {
		query += `
		LEFT JOIN envelope_uses ON envelope_uses.address=requested.address
		LEFT JOIN participant_uses ON participant_uses.address=requested.address`
	}
	return query, args
}

func (s *Store) senderContactRelationships(ctx context.Context, tx *loggedTx, keys []string, sources []int64, scoped bool, excluded int64, result map[string]SenderRelationshipEvidence) error {
	query, args := s.senderContactQuery(keys, sources, scoped, excluded)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read sender contacts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var address string
		var contact, seen int
		if err := rows.Scan(&address, &contact, &seen); err != nil {
			return fmt.Errorf("scan sender contacts: %w", err)
		}
		e := result[address]
		e.SeenInArchive = seen != 0
		if contact != 0 {
			e.Relationship = "contact"
		}
		result[address] = e
	}
	return rows.Err()
}

// Chat evidence must be 1:1 and carry an exact historical recipient address.
const senderOneToOneChat = `c.conversation_type IN ('chat','direct_chat') AND (SELECT COUNT(*) FROM conversation_participants cp WHERE cp.conversation_id=m.conversation_id)=2`

func (s *Store) senderKnownRelationships(ctx context.Context, tx *loggedTx, keys []string, sources []int64, excluded int64, result map[string]SenderRelationshipEvidence) error {
	var before int64
	inspected := 0
	singleBatch := 8
	for {
		pending := make([]string, 0, len(keys))
		for _, key := range keys {
			e := result[key]
			if e.Relationship == "none" && e.SeenInArchive {
				pending = append(pending, key)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		maxMessages := maxSenderRelationshipMessages
		if s.maxSenderRelationshipMessagesOverride > 0 {
			maxMessages = s.maxSenderRelationshipMessagesOverride
		}
		batch := 256
		if len(pending) == 1 {
			batch = singleBatch
			if singleBatch < 256 {
				singleBatch = min(256, singleBatch*8)
			}
		}
		limit := min(batch, maxMessages-inspected)
		ids, err := s.senderOutboundCandidateIDs(ctx, tx, pending, sources, excluded, before, limit+1)
		if err != nil {
			return err
		}
		more := len(ids) > limit
		if more {
			ids = ids[:limit]
		}
		if len(ids) == 0 {
			if more {
				return ErrSenderRelationshipLimit
			}
			return nil
		}
		addresses, err := s.senderOutboundAddresses(ctx, tx, ids)
		if err != nil {
			return err
		}
		candidates, err := activityrecord.LoadCandidates(ctx, tx, s.ActivityRules(), ids)
		if err != nil {
			return err
		}
		for _, candidate := range candidates {
			// The candidate query already requires native ownership or trusted Sent
			// evidence; email sync does not set the native chat ownership flag.
			if !candidate.Eligible || candidate.Unsent {
				continue
			}
			classification := activityrecord.Classify(candidate, activityrecord.DefaultMaxDirectCounterparts)
			if classification.Broadcast || (classification.Channel != activityrecord.ChannelEmail && classification.Channel != activityrecord.ChannelChat) {
				continue
			}
			for _, address := range addresses[candidate.MessageID] {
				e, requested := result[address]
				if requested && e.Relationship == "none" {
					e.Relationship = "known"
					e.SeenInArchive = true
					result[address] = e
				}
			}
		}
		if !more {
			return nil
		}
		inspected += len(ids)
		before = ids[len(ids)-1]
	}
}

func (s *Store) senderOutboundRecipientPageQuery(key string, before int64, limit int) (string, []any) {
	args := []any{key}
	beforePredicate := ""
	if before > 0 {
		beforePredicate = " AND mr.message_id<?"
		args = append(args, before)
	}
	args = append(args, limit)
	// Keep the PostgreSQL recipient lookup index-only (no non-indexed
	// recipient_type filter or message-table join) so PostgreSQL chooses
	// Index Only Scan Backward on idx_message_recipients_normalized_email
	// across every page size instead of flipping to Bitmap Heap Scan + Sort.
	query := `SELECT DISTINCT ON (mr.message_id) mr.message_id
		FROM message_recipients mr
		WHERE ` + senderRecipientAddress + `=? AND ` + senderRecipientAddressPresent + beforePredicate + `
		ORDER BY mr.message_id DESC LIMIT ?`
	return query, args
}

func (s *Store) senderOutboundFilterEligibleQuery(key string, ids, sources []int64, excluded int64) (string, []any) {
	scope, sourceArgs := senderSourceScope(sources, excluded)
	marks := dbcore.Placeholders(len(ids))
	args := make([]any, 0, len(ids)+len(sourceArgs)+1)
	args = appendInt64Args(args, ids)
	args = append(args, sourceArgs...)
	args = append(args, key)
	query := `SELECT m.id FROM messages m
		JOIN sources src ON src.id=m.source_id
		JOIN conversations c ON c.id=m.conversation_id
		WHERE m.id IN (` + marks + `) AND ` + s.senderNativeOwnershipSQL() + `
		AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		AND m.list_id IS NULL AND NOT ` + s.activityUnsentSQL() + scope + `
		AND (c.conversation_type='email_thread' OR (` + senderOneToOneChat + `))
		AND EXISTS (
			SELECT 1 FROM message_recipients mr
			WHERE mr.message_id=m.id AND ` + senderRecipientAddress + `=?
			AND ` + senderRecipientAddressPresent + `
			AND mr.recipient_type IN ('to','cc','bcc')
		)
		ORDER BY m.id DESC`
	return query, args
}

func (s *Store) senderOutboundCandidateQuery(keys []string, sources []int64, excluded, before int64, limit int) (string, []any) {
	scope, sourceArgs := senderSourceScope(sources, excluded)
	args := make([]any, 0, len(keys)+len(sources)+2)
	for _, key := range keys {
		args = append(args, key)
	}
	beforePredicate := ""
	if before > 0 {
		beforePredicate = " AND mr.message_id<?"
	}
	messagePredicates := s.senderNativeOwnershipSQL() + `
		AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		AND m.list_id IS NULL AND NOT ` + s.activityUnsentSQL() + scope + `
		AND (c.conversation_type='email_thread' OR (` + senderOneToOneChat + `))`
	var query string
	if len(keys) == 1 {
		// Preserve reverse message_id scan order on idx_message_recipients_normalized_email
		// so SQLite stops at LIMIT instead of scanning and sorting an address's full history
		// when ANALYZE statistics or a single source scope exist.
		query = `SELECT mr.message_id FROM message_recipients mr
		CROSS JOIN messages m ON m.id=mr.message_id
		CROSS JOIN sources src ON src.id=m.source_id
		CROSS JOIN conversations c ON c.id=m.conversation_id
		WHERE ` + senderRecipientAddress + `=? AND ` + senderRecipientAddressPresent + `
		AND mr.recipient_type IN ('to','cc','bcc')` + beforePredicate + `
		AND ` + messagePredicates + `
		GROUP BY mr.message_id ORDER BY mr.message_id DESC LIMIT ?`
	} else {
		query = `WITH requested(address) AS (VALUES ` + strings.TrimSuffix(strings.Repeat("(?),", len(keys)), ",") + `)
		SELECT m.id FROM requested
		JOIN message_recipients mr ON ` + senderRequestedEnvelope + `
		JOIN messages m ON m.id=mr.message_id
		JOIN sources src ON src.id=m.source_id
		JOIN conversations c ON c.id=m.conversation_id
		WHERE mr.recipient_type IN ('to','cc','bcc')` + beforePredicate + `
		AND ` + messagePredicates + `
		GROUP BY m.id ORDER BY m.id DESC LIMIT ?`
	}
	if before > 0 {
		args = append(args, before)
	}
	args = append(args, sourceArgs...)
	args = append(args, limit)
	return query, args
}

func (s *Store) senderOutboundCandidateIDs(ctx context.Context, tx *loggedTx, keys []string, sources []int64, excluded, before int64, limit int) ([]int64, error) {
	if s.IsPostgreSQL() && len(keys) == 1 {
		return s.senderOutboundCandidateIDsPostgresSingle(ctx, tx, keys[0], sources, excluded, before, limit)
	}
	query, args := s.senderOutboundCandidateQuery(keys, sources, excluded, before, limit)
	return scanInt64Query(ctx, tx, query, args, "read sender outbound candidates")
}

const postgresOutboundRecipientPageMax = 64

func (s *Store) senderOutboundCandidateIDsPostgresSingle(
	ctx context.Context, tx *loggedTx, key string, sources []int64, excluded, before int64, limit int,
) ([]int64, error) {
	var eligible []int64
	cursor := before
	chunk := min(limit, postgresOutboundRecipientPageMax)
	for len(eligible) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pageQuery, pageArgs := s.senderOutboundRecipientPageQuery(key, cursor, chunk)
		rawIDs, err := scanInt64Query(ctx, tx, pageQuery, pageArgs, "read sender outbound recipient page")
		if err != nil {
			return nil, err
		}
		if len(rawIDs) == 0 {
			break
		}
		filterQuery, filterArgs := s.senderOutboundFilterEligibleQuery(key, rawIDs, sources, excluded)
		matched, err := scanInt64Query(ctx, tx, filterQuery, filterArgs, "filter sender outbound candidates")
		if err != nil {
			return nil, err
		}
		need := limit - len(eligible)
		if len(matched) > need {
			matched = matched[:need]
		}
		eligible = append(eligible, matched...)
		if len(rawIDs) < chunk {
			break
		}
		cursor = rawIDs[len(rawIDs)-1]
		if chunk < postgresOutboundRecipientPageMax {
			chunk = min(postgresOutboundRecipientPageMax, max(chunk*2, limit-len(eligible)))
		}
	}
	return eligible, nil
}

func scanInt64Query(ctx context.Context, tx *loggedTx, query string, args []any, label string) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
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

func (s *Store) senderOutboundAddresses(ctx context.Context, tx *loggedTx, ids []int64) (map[int64][]string, error) {
	marks := dbcore.Placeholders(len(ids))
	args := appendInt64Args(nil, ids)
	args = appendInt64Args(args, ids)
	// Count every envelope and membership before the projector loads the same
	// metadata, so a huge audience cannot cause an unbounded allocation.
	query := `SELECT m.id, COALESCE(` + senderRecipientAddress + `, ''),
		CASE WHEN mr.recipient_type IN ('to','cc','bcc') THEN 1 ELSE 0 END FROM messages m
		JOIN message_recipients mr ON mr.message_id=m.id
		WHERE m.id IN (` + marks + `)
		UNION ALL SELECT m.id, '', 0 FROM messages m
		JOIN conversation_participants cp ON cp.conversation_id=m.conversation_id
		WHERE m.id IN (` + marks + `)
		LIMIT ?`
	args = append(args, maxSenderRelationshipAudience+1)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read sender outbound envelopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := map[int64][]string{}
	count := 0
	for rows.Next() {
		count++
		if count > maxSenderRelationshipAudience {
			return nil, ErrSenderRelationshipLimit
		}
		var id int64
		var address string
		var chosen int
		if err := rows.Scan(&id, &address, &chosen); err != nil {
			return nil, err
		}
		if chosen != 0 {
			result[id] = append(result[id], address)
		}
	}
	return result, rows.Err()
}
