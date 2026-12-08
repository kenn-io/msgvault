package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
)

// PendingAttachmentMessage identifies a message with at least one provider
// attachment marker that has not been downloaded yet.
type PendingAttachmentMessage struct {
	MessageID        int64
	ConversationID   int64
	SourceMessageID  string
	ChatID           string // conversations.source_conversation_id
	ConversationType string
	ParticipantCount int
}

// BeeperPendingAttachmentMessage preserves the existing Beeper importer API.
type BeeperPendingAttachmentMessage = PendingAttachmentMessage

// DiscordPendingAttachmentMessage identifies a Discord message with pending media.
type DiscordPendingAttachmentMessage = PendingAttachmentMessage

// DiscordAttachmentMessage identifies a Discord message with provider-managed
// attachment rows, regardless of whether every row is already downloaded.
type DiscordAttachmentMessage = PendingAttachmentMessage

func (s *Store) replaceMessageProviderAttachmentsContext(ctx context.Context, messageID int64, providerPrefix string, refs []AttachmentRef) error {
	return s.replaceMessageAttachmentsWhereContext(ctx,
		messageID, `source_attachment_id LIKE ?`, refs, providerPrefix+"%",
	)
}

// messageProviderAttachmentsContext honors cancellation during messageProviderAttachments.
func (s *Store) messageProviderAttachmentsContext(ctx context.Context, messageID int64, providerPrefix string) (map[string]AttachmentRef, error) {
	refs, err := s.messageAttachmentsWhere(ctx, messageID, `source_attachment_id LIKE ?
		AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)`, providerPrefix+"%")
	if err != nil {
		return nil, err
	}
	out := make(map[string]AttachmentRef, len(refs))
	for _, ref := range refs {
		out[ref.SourceAttachmentID] = ref
	}
	return out, nil
}

// MessageIMessageAttachmentsContext returns a message's Messages occurrences by source attachment ID.
func (s *Store) MessageIMessageAttachmentsContext(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, "imessage:")
}

// MessageMIMEAttachmentsContext returns a message's MIME attachment rows in
// row order, including pending and skipped occurrences.
func (s *Store) MessageMIMEAttachmentsContext(ctx context.Context, messageID int64) ([]AttachmentRef, error) {
	return s.messageAttachmentsWhere(ctx, messageID, `source_attachment_id IS NULL
		AND NOT EXISTS (
			SELECT 1 FROM source_merge_preserved_attachments spa
			WHERE spa.attachment_id = attachments.id
		)`)
}

func (s *Store) messageAttachmentsWhere(ctx context.Context, messageID int64, where string, args ...any) ([]AttachmentRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT COALESCE(filename, ''), COALESCE(mime_type, ''), COALESCE(storage_path, ''), COALESCE(content_hash, ''),
		       COALESCE(size, 0), COALESCE(source_attachment_id, ''),
		       COALESCE(media_type, ''), COALESCE(width, 0), COALESCE(height, 0), COALESCE(duration_ms, 0),
		       COALESCE(CAST(attachment_metadata AS TEXT), ''), COALESCE(attachment_role, ''), COALESCE(role_source, ''),
		       COALESCE(source_part_key, ''), COALESCE(content_id, ''),
		       COALESCE(attachment_state, ''), COALESCE(attachment_skip_reason, '')
		FROM attachments
		WHERE message_id = ? AND `+where+`
		ORDER BY id
	`, append([]any{messageID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []AttachmentRef
	for rows.Next() {
		var ref AttachmentRef
		var size int64
		if err := rows.Scan(
			&ref.Filename, &ref.MimeType, &ref.StoragePath, &ref.ContentHash,
			&size, &ref.SourceAttachmentID, &ref.MediaType, &ref.Width,
			&ref.Height, &ref.DurationMS, &ref.Metadata, &ref.Role, &ref.RoleSource,
			&ref.SourcePartKey, &ref.ContentID, &ref.State, &ref.SkipReason,
		); err != nil {
			return nil, err
		}
		ref.Size = int(size)
		out = append(out, ref)
	}
	return out, rows.Err()
}

// listRetryableAttachmentMessagesContext honors cancellation during listRetryableAttachmentMessages.
func (s *Store) listRetryableAttachmentMessagesContext(ctx context.Context,
	sourceID int64, providerPrefix string, policy attachmentpolicy.Policy,
) ([]PendingAttachmentMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, c.id, m.source_message_id, c.source_conversation_id,
		       c.conversation_type, COALESCE(c.participant_count, 0),
		       COALESCE(a.attachment_state, ''), COALESCE(a.size, 0),
		       COALESCE(a.content_hash, ''), a.storage_path,
		       COALESCE(a.media_type, ''), COALESCE(CAST(c.metadata AS TEXT), '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN attachments a ON a.message_id = m.id
		WHERE m.source_id = ?
		  AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
		  AND a.source_attachment_id LIKE ?
		ORDER BY m.id, a.id
	`, sourceID, providerPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []PendingAttachmentMessage
	var lastAdded int64
	for rows.Next() {
		var item PendingAttachmentMessage
		var state attachmentpolicy.DownloadState
		var size int64
		var contentHash, storagePath, mediaType, conversationMetadata string
		if err := rows.Scan(&item.MessageID, &item.ConversationID, &item.SourceMessageID, &item.ChatID,
			&item.ConversationType, &item.ParticipantCount, &state, &size,
			&contentHash, &storagePath, &mediaType, &conversationMetadata); err != nil {
			return nil, err
		}
		item.ParticipantCount = policyParticipantCount(
			providerPrefix, item.ParticipantCount, conversationMetadata, policy,
		)
		if item.MessageID == lastAdded || mediaType == "link" || contentHash != "" ||
			casAttachmentDownloaded(AttachmentRef{StoragePath: storagePath}) {
			continue
		}
		eligible := attachmentpolicy.RetryEligible(state)
		if state == attachmentpolicy.StateSkipped {
			eligible = policy.Allows(attachmentpolicy.Conversation{
				Type: item.ConversationType, ParticipantCount: item.ParticipantCount,
			}, size)
		}
		if eligible {
			items = append(items, item)
			lastAdded = item.MessageID
		}
	}
	return items, rows.Err()
}

// ReplaceMessageInlineProviderAttachments replaces Inline-managed attachment occurrences.
func (s *Store) ReplaceMessageInlineProviderAttachments(messageID int64, refs []AttachmentRef) error {
	return s.withTx(func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(tx, messageID); err != nil {
			return err
		}
		if err := s.replaceMessageAttachmentsWhereTx(tx, messageID, `source_attachment_id LIKE ?`, refs, "inline:%"); err != nil {
			return err
		}
		return recomputeMessageAttachmentStatsWith(tx, messageID)
	})
}

// MessageInlineProviderAttachments returns Inline-managed rows keyed by stable source ID.
func (s *Store) MessageInlineProviderAttachments(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	return s.messageProviderAttachmentsContext(ctx, messageID, "inline:")
}

// ListInlineProviderRetryableAttachmentMessages returns unfinished Inline media under the current policy.
func (s *Store) ListInlineProviderRetryableAttachmentMessages(ctx context.Context, sourceID int64, policy attachmentpolicy.Policy) ([]PendingAttachmentMessage, error) {
	return s.listRetryableAttachmentMessagesContext(ctx, sourceID, "inline:", policy)
}

// ListBeeperRetryableAttachmentMessages returns only unfinished Beeper media.
func (s *Store) ListBeeperRetryableAttachmentMessages(ctx context.Context, sourceID int64, policy attachmentpolicy.Policy) ([]BeeperPendingAttachmentMessage, error) {
	return s.listRetryableAttachmentMessagesContext(ctx, sourceID, "beeper:", policy)
}

// BeeperRetryPolicyResult describes the local policy state found before a
// Beeper media backfill makes provider requests.
type BeeperRetryPolicyResult struct {
	NewlySkipped                  int64
	HasExcluded                   bool
	AttachmentsOverCap            int64
	AttachmentsOverCapBytes       int64
	AttachmentsOverCapUnknownSize int64
}

// ApplyBeeperRetryableAttachmentPolicy converts unfinished Beeper rows that
// the current policy excludes into durable typed skip markers and reports
// whether excluded work remains. This lets a backfill stay local both when a
// policy is tightened and on later runs where that policy is unchanged.
func (s *Store) ApplyBeeperRetryableAttachmentPolicy(
	ctx context.Context, sourceID int64, policy attachmentpolicy.Policy,
) (BeeperRetryPolicyResult, error) {
	type exclusion struct {
		attachmentID int64
		reason       attachmentpolicy.SkipReason
		size         int64
	}
	var result BeeperRetryPolicyResult
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT a.id, c.conversation_type, COALESCE(c.participant_count, 0),
			       COALESCE(CAST(c.metadata AS TEXT), ''),
			       COALESCE(a.size, 0), COALESCE(a.attachment_state, '')
			FROM attachments a
			JOIN messages m ON m.id = a.message_id
			JOIN conversations c ON c.id = m.conversation_id
			WHERE m.source_id = ?
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
			  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
 AND a.source_attachment_id LIKE 'beeper:%'
			  AND COALESCE(a.content_hash, '') = ''
			  AND COALESCE(a.media_type, '') <> 'link'
			  AND COALESCE(a.attachment_state, '') IN ('', ?, ?, ?)
			ORDER BY a.id
		`, sourceID, attachmentpolicy.StatePending, attachmentpolicy.StateFailed,
			attachmentpolicy.StateSkipped)
		if err != nil {
			return fmt.Errorf("list retryable Beeper policy candidates: %w", err)
		}
		var exclusions []exclusion
		for rows.Next() {
			var attachmentID, size int64
			var conversation attachmentpolicy.Conversation
			var conversationMetadata string
			var state attachmentpolicy.DownloadState
			if err := rows.Scan(&attachmentID, &conversation.Type, &conversation.ParticipantCount,
				&conversationMetadata, &size, &state); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan retryable Beeper policy candidate: %w", err)
			}
			conversation.ParticipantCount = policyParticipantCount(
				sourceTypeBeeper, conversation.ParticipantCount, conversationMetadata, policy,
			)
			if reason := policy.Evaluate(conversation, size); reason != "" {
				result.HasExcluded = true
				if attachmentpolicy.RetryEligible(state) {
					exclusions = append(exclusions, exclusion{
						attachmentID: attachmentID, reason: reason, size: size,
					})
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("list retryable Beeper policy candidates: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close retryable Beeper policy candidates: %w", err)
		}
		for _, exclusion := range exclusions {
			updateResult, err := tx.ExecContext(ctx, `
				UPDATE attachments
				SET attachment_state = ?, attachment_skip_reason = ?
				WHERE id = ?
				  AND COALESCE(attachment_state, '') IN ('', ?, ?)
			`, attachmentpolicy.StateSkipped, exclusion.reason, exclusion.attachmentID,
				attachmentpolicy.StatePending, attachmentpolicy.StateFailed)
			if err != nil {
				return fmt.Errorf("skip Beeper attachment %d by policy: %w", exclusion.attachmentID, err)
			}
			changed, err := updateResult.RowsAffected()
			if err != nil {
				return fmt.Errorf("count skipped Beeper attachment %d: %w", exclusion.attachmentID, err)
			}
			result.NewlySkipped += changed
			if changed > 0 && exclusion.reason == attachmentpolicy.SkipSizeCap {
				result.AttachmentsOverCap += changed
				size := max(int64(0), exclusion.size)
				if size > math.MaxInt64-result.AttachmentsOverCapBytes {
					result.AttachmentsOverCapBytes = math.MaxInt64
				} else {
					result.AttachmentsOverCapBytes += size
				}
				// Legacy and pending markers do not record whether size metadata
				// was exact or only the minimum observed by a capped stream.
				result.AttachmentsOverCapUnknownSize += changed
			}
		}
		return nil
	})
	if err != nil {
		return BeeperRetryPolicyResult{}, err
	}
	return result, nil
}

// ListSlackRetryableAttachmentMessages returns only unfinished Slack media.
func (s *Store) ListSlackRetryableAttachmentMessages(sourceID int64, policy attachmentpolicy.Policy) ([]PendingAttachmentMessage, error) {
	return s.ListSlackRetryableAttachmentMessagesContext(context.Background(), sourceID, policy)
}

// ListSlackRetryableAttachmentMessagesContext honors cancellation during ListSlackRetryableAttachmentMessages.
func (s *Store) ListSlackRetryableAttachmentMessagesContext(ctx context.Context, sourceID int64, policy attachmentpolicy.Policy) ([]PendingAttachmentMessage, error) {
	return s.listRetryableAttachmentMessagesContext(ctx, sourceID, "slack:", policy)
}

// ListDiscordRetryableAttachmentMessages returns only unfinished Discord media.
func (s *Store) ListDiscordRetryableAttachmentMessages(ctx context.Context, sourceID int64, policy attachmentpolicy.Policy) ([]DiscordPendingAttachmentMessage, error) {
	return s.listRetryableAttachmentMessagesContext(ctx, sourceID, "discord:", policy)
}

// ConversationMembership is one archived conversation as media policy sees it.
type ConversationMembership struct {
	Conversation attachmentpolicy.Conversation
	// RosterArchived reports whether the provider has recorded the exact size
	// of a roster it read and no later read has failed. False means the count
	// comes from accumulated participant rows, or that the most recent roster
	// read is archived as having failed (a count read earlier may still sit
	// beside the marker); either way a media backfill must re-resolve
	// membership before it can trust the participant threshold.
	RosterArchived bool
}

// AttachmentConversation returns the archived context used by media policy.
func (s *Store) AttachmentConversation(messageID int64) (attachmentpolicy.Conversation, error) {
	return s.AttachmentConversationContext(context.Background(), messageID)
}

// AttachmentConversationContext honors cancellation during AttachmentConversation.
func (s *Store) AttachmentConversationContext(ctx context.Context, messageID int64) (attachmentpolicy.Conversation, error) {
	membership, err := s.AttachmentConversationMembershipContext(ctx, messageID)
	return membership.Conversation, err
}

// AttachmentConversationMembership returns the archived context used by media
// policy together with the state of the provider's membership record.
func (s *Store) AttachmentConversationMembership(messageID int64) (ConversationMembership, error) {
	return s.AttachmentConversationMembershipContext(context.Background(), messageID)
}

// AttachmentConversationMembershipContext honors cancellation during AttachmentConversationMembership.
func (s *Store) AttachmentConversationMembershipContext(ctx context.Context, messageID int64) (ConversationMembership, error) {
	var conversation attachmentpolicy.Conversation
	var observedParticipants int
	var sourceType, metadata string
	err := s.db.QueryRowContext(ctx, `
		SELECT c.conversation_type, COALESCE(c.participant_count, 0),
		       (SELECT COUNT(DISTINCT cp.participant_id)
		        FROM conversation_participants cp WHERE cp.conversation_id = c.id),
		       src.source_type, COALESCE(CAST(c.metadata AS TEXT), '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN sources src ON src.id = m.source_id
		WHERE m.id = ?
	`, messageID).Scan(&conversation.Type, &conversation.ParticipantCount, &observedParticipants,
		&sourceType, &metadata)
	if observedParticipants > conversation.ParticipantCount {
		conversation.ParticipantCount = observedParticipants
	}
	conversation.ParticipantCount = attachmentPolicyParticipantCount(
		sourceType, conversation.ParticipantCount, metadata,
	)
	record := decodeMembershipRecord(metadata)
	return ConversationMembership{
		Conversation:   conversation,
		RosterArchived: record.counted && !record.unknown && !record.repairPending,
	}, err
}

// MessageConversationRef identifies the archived conversation a message belongs
// to, including the provider-side key.
type MessageConversationRef struct {
	ConversationID       int64
	SourceConversationID string
	Type                 string
}

// MessageConversation returns the conversation a message belongs to. Media
// backfills use it to re-resolve provider membership that the original sync
// could not read, so the archived participant count becomes authoritative
// before policy is evaluated again.
func (s *Store) MessageConversation(ctx context.Context, messageID int64) (MessageConversationRef, error) {
	var ref MessageConversationRef
	err := s.db.QueryRowContext(ctx, `
		SELECT c.id, COALESCE(c.source_conversation_id, ''), COALESCE(c.conversation_type, '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ?
	`, messageID).Scan(&ref.ConversationID, &ref.SourceConversationID, &ref.Type)
	if err != nil {
		return MessageConversationRef{}, fmt.Errorf("conversation for message %d: %w", messageID, err)
	}
	return ref, nil
}

// Provider identities used to select membership semantics. Callers pass
// either a source type or the provider's attachment-ID prefix.
const (
	sourceTypeDiscord       = "discord"
	sourceTypeTeams         = "teams"
	sourceTypeSlack         = "slack"
	sourceTypeSlackdump     = "slackdump"
	sourceTypeBeeper        = "beeper"
	sourceTypeAppleMessages = "apple_messages"
	sourceTypeMatrix        = "matrix"
)

// membershipRecord is the provider-maintained membership a conversation's
// metadata carries. Providers that can read a roster archive its exact size
// there; one that could not read it archives that explicitly, so an unresolved
// roster is distinguishable from a conversation with no members. Both may be
// present at once: a count read earlier stays for reference while the unknown
// marker says the latest read failed and the roster is unresolved.
type membershipRecord struct {
	memberCount   int
	counted       bool
	unknown       bool
	repairPending bool
}

func decodeMembershipRecord(metadata string) membershipRecord {
	if strings.TrimSpace(metadata) == "" {
		return membershipRecord{}
	}
	var stored struct {
		MemberCount         *int `json:"member_count"`
		MemberCountUnknown  bool `json:"member_count_unknown"`
		RosterRepairPending bool `json:"roster_repair_pending"`
	}
	if err := json.Unmarshal([]byte(metadata), &stored); err != nil {
		return membershipRecord{}
	}
	record := membershipRecord{
		unknown:       stored.MemberCountUnknown,
		repairPending: stored.RosterRepairPending,
	}
	if stored.MemberCount != nil {
		record.memberCount, record.counted = *stored.MemberCount, true
	}
	return record
}

// attachmentPolicyParticipantCount resolves the participant count media policy
// evaluates for an archived conversation. Discord stages an authoritative
// catalog count that may only raise the observed one, so recomputed
// conversation stats cannot silently relax an exclusion. Teams, Slack,
// Beeper, Inline, and Messages archive the exact roster they read
// (Beeper: the participant total it reports, which a truncated listing's
// rows undercount), which is authoritative in both directions: participant
// rows only ever accumulate, so membership that shrank below the threshold
// would otherwise keep excluding the conversation's media forever.
// Conversation stats keep the observed count for UI and search.
func attachmentPolicyParticipantCount(sourceType string, observed int, metadata string) int {
	record := decodeMembershipRecord(metadata)
	if !record.counted {
		return observed
	}
	switch strings.TrimSuffix(sourceType, ":") {
	case sourceTypeDiscord:
		return max(record.memberCount, observed)
	case sourceTypeTeams, sourceTypeSlack, sourceTypeSlackdump, sourceTypeBeeper, "inline", sourceTypeAppleMessages, sourceTypeMatrix:
		return record.memberCount
	default:
		return observed
	}
}

// policyParticipantCount resolves the participant count with an unresolved
// roster applied: while a limit is configured, a conversation with no
// authoritative roster archived — a provider could not read one, or none was
// ever recorded — must not evaluate as a conversation under the threshold on
// the strength of its accumulated participant rows, which undercount a
// truncated or partially observed membership. The resulting skips stay
// retryable — a run that reads the roster archives the real count and a later
// backfill re-evaluates them. Purge deliberately does not use this: excluding
// media deletes blobs, so an unresolved roster there must retain rather than
// fail closed.
func policyParticipantCount(
	sourceType string, observed int, metadata string, policy attachmentpolicy.Policy,
) int {
	record := decodeMembershipRecord(metadata)
	if policy.MaxParticipants > 0 && (!record.counted || record.unknown || record.repairPending) {
		return policy.MaxParticipants + 1
	}
	return attachmentPolicyParticipantCount(sourceType, observed, metadata)
}

func (s *Store) listPendingAttachmentMessages(sourceID int64, providerPrefix string) ([]PendingAttachmentMessage, error) {
	rows, err := s.db.Query(`
		SELECT m.id, c.id, m.source_message_id, c.source_conversation_id
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_id = ?
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND EXISTS (
		    SELECT 1 FROM attachments a
		    WHERE a.message_id = m.id
		      AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
 AND a.source_attachment_id LIKE ?
		      AND (a.content_hash IS NULL OR a.content_hash = '')
		      AND COALESCE(a.media_type, '') <> 'link'
		      AND COALESCE(a.attachment_state, '') <> ?
		  )
	`, sourceID, providerPrefix+"%", attachmentpolicy.StateUnavailable)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []PendingAttachmentMessage
	for rows.Next() {
		var item PendingAttachmentMessage
		if err := rows.Scan(&item.MessageID, &item.ConversationID, &item.SourceMessageID, &item.ChatID); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// ReplaceMessageDiscordAttachments replaces Discord-managed attachment rows.
// Pending rows retain an observed CDN URL or deterministic provider sentinel.
// Hashless rows with a trusted local CAS path are duplicate-content aliases.
func (s *Store) ReplaceMessageDiscordAttachments(messageID int64, refs []AttachmentRef) error {
	return s.ReplaceMessageDiscordAttachmentsContext(context.Background(), messageID, refs)
}

// ReplaceMessageDiscordAttachmentsContext honors cancellation during ReplaceMessageDiscordAttachments.
func (s *Store) ReplaceMessageDiscordAttachmentsContext(ctx context.Context, messageID int64, refs []AttachmentRef) error {
	refs = normalizeDiscordAttachmentRefs(refs)
	return s.replaceMessageProviderAttachmentsContext(ctx, messageID, "discord:", refs)
}

// SetDiscordAttachmentMetadata refreshes only derived Discord attachment JSON.
// It leaves media identity, storage, policy, and occurrence fields unchanged.
func (s *Store) SetDiscordAttachmentMetadata(
	messageID int64, metadata map[string]string,
) (int64, error) {
	return s.SetDiscordAttachmentMetadataContext(context.Background(), messageID, metadata)
}

// SetDiscordAttachmentMetadataContext honors cancellation during SetDiscordAttachmentMetadata.
func (s *Store) SetDiscordAttachmentMetadataContext(ctx context.Context,
	messageID int64, metadata map[string]string,
) (int64, error) {
	if len(metadata) == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM attachments
				WHERE message_id = ? AND source_attachment_id LIKE 'discord:%'
				  AND attachment_metadata IS NOT NULL
			)
		`, messageID).Scan(&exists); err != nil {
			return 0, fmt.Errorf("check Discord attachment metadata: %w", err)
		}
		if !exists {
			return 0, nil
		}
	}

	var changed int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		resetQuery := fmt.Sprintf(`
			UPDATE attachments
			SET attachment_metadata = %s
			WHERE message_id = ? AND source_attachment_id LIKE 'discord:%%'
			  AND (
			      %s
			  )
		`, s.dialect.JSONBindExpr(), s.dialect.JSONIsDistinctExpr("attachment_metadata"))
		resetArgs := []any{nullIfEmpty(""), messageID, nullIfEmpty("")}
		if len(metadata) > 0 {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(metadata)), ",")
			resetQuery += " AND source_attachment_id NOT IN (" + placeholders + ")"
			for sourceAttachmentID := range metadata {
				resetArgs = append(resetArgs, sourceAttachmentID)
			}
		}
		result, err := tx.ExecContext(ctx, resetQuery, resetArgs...)
		if err != nil {
			return fmt.Errorf("clear stale Discord attachment metadata: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count stale Discord attachment metadata: %w", err)
		}
		changed += n

		for sourceAttachmentID, value := range metadata {
			result, err := tx.ExecContext(ctx, fmt.Sprintf(`
				UPDATE attachments
				SET attachment_metadata = %s
				WHERE message_id = ? AND source_attachment_id = ?
				  AND %s
			`, s.dialect.JSONBindExpr(), s.dialect.JSONIsDistinctExpr("attachment_metadata")),
				nullIfEmpty(value), messageID, sourceAttachmentID, nullIfEmpty(value))
			if err != nil {
				return fmt.Errorf("update Discord attachment metadata %s: %w", sourceAttachmentID, err)
			}
			n, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("count Discord attachment metadata %s: %w", sourceAttachmentID, err)
			}
			changed += n
		}
		if changed > 0 {
			if err := s.bumpDerivedDataRevisionContext(ctx, tx, true); err != nil {
				return fmt.Errorf("advance Discord attachment metadata revision: %w", err)
			}
		}
		return nil
	})
	return changed, err
}

// normalizeDiscordAttachmentRefs fills deterministic pending markers and
// recovers hashes from trusted CAS paths. Stable Discord attachment IDs become
// source-part keys in the generic replacement path, so duplicate bytes no
// longer need hashless alias rows.
func normalizeDiscordAttachmentRefs(refs []AttachmentRef) []AttachmentRef {
	normalized := append([]AttachmentRef(nil), refs...)
	for i := range normalized {
		if normalized[i].StoragePath == "" {
			attachmentID := strings.TrimPrefix(normalized[i].SourceAttachmentID, "discord:")
			normalized[i].StoragePath = "discord:pending:" + attachmentID
		}
		if normalized[i].ContentHash == "" {
			pathHash, ok := casPathHash(normalized[i].StoragePath)
			if !ok {
				continue
			}
			normalized[i].ContentHash = pathHash
		}
	}
	return normalized
}

// IsDiscordAttachmentDownloaded reports whether a Discord row references a
// trusted local SHA-256 CAS path. A duplicate-content alias may omit its hash;
// URLs, provider sentinels, malformed paths, and hash/path mismatches are not
// considered downloaded.
func IsDiscordAttachmentDownloaded(ref AttachmentRef) bool {
	return casAttachmentDownloaded(ref)
}

// casAttachmentDownloaded reports whether a provider attachment row
// references a trusted local SHA-256 CAS path (shared by the Discord and
// Slack media paths). A duplicate-content alias may omit its hash; URLs,
// provider sentinels, malformed paths, and hash/path mismatches are not
// considered downloaded.
func casAttachmentDownloaded(ref AttachmentRef) bool {
	pathHash, ok := casPathHash(ref.StoragePath)
	if !ok {
		return false
	}
	return ref.ContentHash == "" || ref.ContentHash == pathHash
}

// casPathHash extracts the SHA-256 content hash from a trusted local
// content-addressed storage path in the <hash[:2]>/<hash> layout. Any other
// layout — URLs, provider sentinels, uppercase or malformed hex, prefix
// mismatches — returns false.
func casPathHash(storagePath string) (string, bool) {
	if len(storagePath) != 67 || storagePath[2] != '/' {
		return "", false
	}
	contentHash := storagePath[3:]
	if contentHash != strings.ToLower(contentHash) || storagePath[:2] != contentHash[:2] {
		return "", false
	}
	if _, err := hex.DecodeString(contentHash); err != nil {
		return "", false
	}
	return contentHash, true
}

// MessageDiscordAttachments returns Discord-managed rows keyed by source ID.
func (s *Store) MessageDiscordAttachments(messageID int64) (map[string]AttachmentRef, error) {
	return s.MessageDiscordAttachmentsContext(context.Background(), messageID)
}

// MessageDiscordAttachmentsContext honors cancellation during MessageDiscordAttachments.
func (s *Store) MessageDiscordAttachmentsContext(ctx context.Context, messageID int64) (map[string]AttachmentRef, error) {
	refs, err := s.messageProviderAttachmentsContext(ctx, messageID, "discord:")
	if err != nil {
		return nil, err
	}
	for sourceAttachmentID, ref := range refs {
		if ref.ContentHash == "" {
			if pathHash, ok := casPathHash(ref.StoragePath); ok {
				ref.ContentHash = pathHash
				refs[sourceAttachmentID] = ref
			}
		}
	}
	return refs, nil
}

// ListDiscordPendingAttachmentMessages returns messages containing at least
// one Discord attachment that does not resolve to a trusted local CAS path.
func (s *Store) ListDiscordPendingAttachmentMessages(sourceID int64) ([]DiscordPendingAttachmentMessage, error) {
	rows, err := s.db.Query(`
		SELECT m.id, c.id, m.source_message_id, c.source_conversation_id,
		       a.storage_path, COALESCE(a.content_hash, '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN attachments a ON a.message_id = m.id
		WHERE m.source_id = ?
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
 AND a.source_attachment_id LIKE ?
		ORDER BY m.id, a.id
	`, sourceID, "discord:%")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var pending []DiscordPendingAttachmentMessage
	var current DiscordPendingAttachmentMessage
	var haveCurrent, currentPending bool
	flushCurrent := func() {
		if haveCurrent && currentPending {
			pending = append(pending, current)
		}
	}
	for rows.Next() {
		var item DiscordPendingAttachmentMessage
		var ref AttachmentRef
		if err := rows.Scan(
			&item.MessageID, &item.ConversationID, &item.SourceMessageID, &item.ChatID,
			&ref.StoragePath, &ref.ContentHash,
		); err != nil {
			return nil, err
		}
		if !haveCurrent || item.MessageID != current.MessageID {
			flushCurrent()
			current = item
			haveCurrent = true
			currentPending = false
		}
		if !IsDiscordAttachmentDownloaded(ref) {
			currentPending = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flushCurrent()
	return pending, nil
}

// ListDiscordAttachmentMessages returns every source-scoped message with at
// least one Discord-managed attachment. The one-query selection is used by a
// full media refresh; callers that only want incomplete rows use
// ListDiscordPendingAttachmentMessages.
func (s *Store) ListDiscordAttachmentMessages(ctx context.Context, sourceID int64) ([]DiscordAttachmentMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, c.id, m.source_message_id, c.source_conversation_id,
		       c.conversation_type, COALESCE(c.participant_count, 0),
		       COALESCE(CAST(c.metadata AS TEXT), '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.source_id = ?
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages am WHERE am.message_id = m.id)
		  AND EXISTS (
		    SELECT 1
		    FROM attachments a
		    WHERE a.message_id = m.id
		      AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
 AND a.source_attachment_id LIKE ?
		  )
		ORDER BY m.id
	`, sourceID, "discord:%")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var messages []DiscordAttachmentMessage
	for rows.Next() {
		var message DiscordAttachmentMessage
		var metadata string
		if err := rows.Scan(&message.MessageID, &message.ConversationID, &message.SourceMessageID, &message.ChatID,
			&message.ConversationType, &message.ParticipantCount, &metadata); err != nil {
			return nil, err
		}
		message.ParticipantCount = attachmentPolicyParticipantCount(
			"discord", message.ParticipantCount, metadata,
		)
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

// MessageAttachmentsByPartKeyContext returns current occurrences for a stable
// importer part key, excluding attachments preserved from a merged source.
func (s *Store) MessageAttachmentsByPartKeyContext(ctx context.Context, messageID int64, partKey string) ([]AttachmentRef, error) {
	return s.messageAttachmentsWhere(ctx, messageID, `source_part_key = ? AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = attachments.id)`, partKey)
}

// MessageIdentity names a message and its conversation by the account row
// they came from and the provider's own IDs, which a reused archive row ID
// does not share. The account row stays when reauthorization changes its
// identifier, and a source merge, an IMAP move or another sync rekey keeps the
// provider ID the message arrived with.
type MessageIdentity struct {
	// Message adds the archive arrival time, so a replacement copy of a
	// message gets its own identity.
	Message      string
	Conversation string
	// SourceID is the source that holds the message now, for access checks.
	SourceID int64
}

// messageArrivalJoinSQL joins, for messages m, the merge (sm) and first-ID
// (mf) records that messageArrivalIDSQL reads.
const messageArrivalJoinSQL = `
		LEFT JOIN source_merge_messages sm ON sm.message_id = m.id
		LEFT JOIN message_first_ids mf ON mf.message_id = m.id AND mf.source_id = COALESCE(sm.original_source_id, m.source_id)`

// messageArrivalIDSQL is the provider ID message m arrived with in the source
// it was first archived from: its ID before a later sync rekeyed it there, the
// ID a source merge kept, or its current ID.
const messageArrivalIDSQL = `COALESCE(mf.source_message_id, CASE WHEN sm.message_id IS NULL THEN COALESCE(m.source_message_id, '') ELSE COALESCE(sm.original_message_id, '') END)`

// MessageIdentityContext returns the source identities of a message and its conversation.
func (s *Store) MessageIdentityContext(ctx context.Context, messageID int64) (MessageIdentity, error) {
	var sourceType, sourceMessageID, sourceConversationID string
	var origin, sourceID, conversationID int64
	var archived requiredTimestamp
	// A merged message keeps the source and provider IDs it was archived
	// with; source_merge_conversations keeps its conversation's.
	err := s.db.QueryRowContext(ctx, s.Rebind(`
		SELECT src.source_type, src.id, m.source_id, `+messageArrivalIDSQL+`,
			m.archived_at, c.id,
			CASE WHEN sm.message_id IS NULL THEN COALESCE(c.source_conversation_id, '') ELSE COALESCE((
				SELECT smc.original_conversation_id FROM source_merge_conversations smc
				WHERE smc.destination_conversation_id = m.conversation_id AND smc.original_source_id = sm.original_source_id
				ORDER BY smc.conversation_id LIMIT 1), c.source_conversation_id, '') END
		FROM messages m`+messageArrivalJoinSQL+`
		JOIN sources src ON src.id = COALESCE(sm.original_source_id, m.source_id)
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ?`), messageID).Scan(&sourceType, &origin, &sourceID, &sourceMessageID, &archived, &conversationID, &sourceConversationID)
	if err != nil {
		return MessageIdentity{}, fmt.Errorf("identity of message %d: %w", messageID, err)
	}
	// A provider that gives no ID leaves only the archive row to tell items apart.
	message := fmt.Sprintf("%q/source %d/%q/%s", sourceType, origin, sourceMessageID, archived.Time.UTC().Format(time.RFC3339Nano))
	if sourceMessageID == "" {
		message += fmt.Sprintf("/row %d", messageID)
	}
	return MessageIdentity{Message: identityDigest(message), Conversation: conversationIdentity(sourceType, origin, sourceConversationID, conversationID), SourceID: sourceID}, nil
}

func conversationIdentity(sourceType string, origin int64, sourceConversationID string, conversationID int64) string {
	conversation := fmt.Sprintf("%q/source %d/%q", sourceType, origin, sourceConversationID)
	if sourceConversationID == "" {
		conversation += fmt.Sprintf("/row %d", conversationID)
	}
	return identityDigest(conversation)
}

// MergedCopyIdentitiesContext returns the message identities of the hidden
// duplicates a source merge folded into messageID, following later merges
// that hid an earlier survivor in turn. Copies a merge did not confirm as
// duplicates are not included.
func (s *Store) MergedCopyIdentitiesContext(ctx context.Context, messageID int64) ([]string, error) {
	ids, err := s.mergedCopyIDs(ctx, messageID)
	if err != nil {
		return nil, err
	}
	identities := make([]string, 0, len(ids))
	for _, id := range ids {
		identity, err := s.MessageIdentityContext(ctx, id)
		if err != nil {
			return nil, err
		}
		identities = append(identities, identity.Message)
	}
	return identities, nil
}

// mergedCopyIDs returns the hidden duplicates a source merge folded into
// messageID, following later merges that hid an earlier survivor in turn.
func (s *Store) mergedCopyIDs(ctx context.Context, messageID int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`WITH RECURSIVE copies(id, depth) AS (
			SELECT CAST(? AS BIGINT), 0
			UNION ALL
			SELECT sm.message_id, copies.depth + 1 FROM copies
			JOIN source_merge_messages sm ON sm.survivor_message_id = copies.id AND sm.message_id <> copies.id
			JOIN messages m ON m.id = sm.message_id
			WHERE copies.depth < ? AND m.deleted_at IS NOT NULL AND m.deleted_from_source_at IS NULL
		)
		SELECT id FROM copies WHERE depth > 0 GROUP BY id ORDER BY id`), messageID, maxMergeCopyHops)
	if err != nil {
		return nil, fmt.Errorf("merged copies of message %d: %w", messageID, err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return ids, nil
}

// ConversationThreadIdentitiesContext returns the source identity of a
// conversation and of each conversation a source merge folded into it,
// including those an earlier merge had folded into a merged one.
func (s *Store) ConversationThreadIdentitiesContext(ctx context.Context, conversationID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`WITH RECURSIVE merged(conversation_id, original_source_id, original_conversation_id, depth) AS (
			SELECT smc.conversation_id, smc.original_source_id, smc.original_conversation_id, 1
			FROM source_merge_conversations smc WHERE smc.destination_conversation_id = ?
			UNION ALL
			SELECT smc.conversation_id, smc.original_source_id, smc.original_conversation_id, merged.depth + 1
			FROM merged JOIN source_merge_conversations smc
				ON smc.destination_conversation_id = merged.conversation_id AND smc.conversation_id <> merged.conversation_id
			WHERE merged.depth < ?
		)
		SELECT src.source_type, src.id, COALESCE(c.source_conversation_id, '')
		FROM conversations c JOIN sources src ON src.id = c.source_id WHERE c.id = ?
		UNION ALL
		SELECT src.source_type, src.id, COALESCE(merged.original_conversation_id, c.source_conversation_id, '')
		FROM merged JOIN sources src ON src.id = merged.original_source_id
		JOIN conversations c ON c.id = ?`), conversationID, maxMergeCopyHops, conversationID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("thread identities of conversation %d: %w", conversationID, err)
	}
	var identities []string
	for rows.Next() {
		var sourceType, sourceConversationID string
		var origin int64
		if err := rows.Scan(&sourceType, &origin, &sourceConversationID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		identity := conversationIdentity(sourceType, origin, sourceConversationID, conversationID)
		if !slices.Contains(identities, identity) {
			identities = append(identities, identity)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(identities) == 0 {
		return nil, fmt.Errorf("thread identities of conversation %d: %w", conversationID, sql.ErrNoRows)
	}
	return identities, nil
}

func identityDigest(identity string) string {
	digest := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(digest[:])
}
