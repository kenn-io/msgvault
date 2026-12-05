package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
)

// SetConversationMessagingRouteEvidence preserves other provider metadata.
// Sync calls it with incomplete evidence before roster writes, then with the
// exact completed roster afterward. Discovery never calls this write method.
func (s *Store) SetConversationMessagingRouteEvidence(ctx context.Context, conversationID int64, e MessagingRouteEvidence) error {
	e.SelfParticipantIDsComplete = len(e.SelfParticipantIDs) <= maxRouteEvidenceIDs
	for _, ids := range []*[]int64{&e.ParticipantIDs, &e.SelfParticipantIDs} {
		*ids = slices.Clone(*ids)
		slices.Sort(*ids)
		*ids = slices.Compact(*ids)
		if len(*ids) > maxRouteEvidenceIDs {
			e.Truncated = true
			*ids = (*ids)[:maxRouteEvidenceIDs]
		}
	}
	e.MemberChatIDs = slices.Clone(e.MemberChatIDs)
	if len(e.MemberChatIDs) > maxRouteEvidenceIDs {
		e.Truncated = true
		e.MemberChatIDs = e.MemberChatIDs[:maxRouteEvidenceIDs]
	}
	value, err := json.Marshal(e, json.Deterministic(true))
	if err != nil {
		return err
	}
	// A self proof can record a revisit time. Take the shared policy fence so
	// a concurrent refresh, which rewrites revisit times from the metadata it
	// read, cannot erase this one.
	return s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
		return s.updateConversationMetadataWith(boundQuerier{ctx: ctx, q: tx}, conversationID, true, func(metadata map[string]jsontext.Value) (bool, error) {
			if existing, ok := metadata["messaging_route"]; ok && sameJSONValue(existing, value) {
				return false, nil
			}
			metadata["messaging_route"] = value
			return true, nil
		})
	})
}

// SetSourceMessagingRouteFailureContext records an account-level route proof
// failure so quiet conversations from that source fail closed too. An empty
// failure clears the marker after the account response provides valid proof.
func (s *Store) SetSourceMessagingRouteFailureContext(ctx context.Context, sourceID int64, failure string) error {
	if sourceID <= 0 {
		return errors.New("invalid source messaging route failure")
	}
	switch failure {
	case "", "account_lookup_failed", "account_not_connected", "account_binding_mismatch", "network_unverified":
	default:
		return errors.New("invalid source messaging route failure")
	}
	// The marker dirties every room of the source, so take the policy fence
	// before any row lock, as reply repair does.
	err := s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
		var result sql.Result
		var err error
		if failure == "" {
			result, err = tx.ExecContext(ctx, `DELETE FROM source_messaging_route_failures WHERE source_id=?`, sourceID)
		} else {
			result, err = tx.ExecContext(ctx, `INSERT INTO source_messaging_route_failures(source_id,failure) VALUES(?,?)
 ON CONFLICT(source_id) DO UPDATE SET failure=excluded.failure,updated_at=CURRENT_TIMESTAMP WHERE source_messaging_route_failures.failure<>excluded.failure`, sourceID, failure)
		}
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
		return s.markSourceConversationPolicyActivityDirtyTx(ctx, tx, sourceID)
	})
	if err != nil {
		return fmt.Errorf("set source messaging route failure: %w", err)
	}
	return nil
}

// InvalidateConversationMessagingRouteEvidence marks the last captured roster
// incomplete while preserving the remaining provider evidence.
func (s *Store) InvalidateConversationMessagingRouteEvidence(ctx context.Context, conversationID int64) error {
	return s.invalidateConversationMessagingRouteEvidence(ctx, conversationID, "")
}

func (s *Store) invalidateConversationMessagingRouteEvidence(ctx context.Context, conversationID int64, failure string) error {
	return s.updateConversationMetadataContext(ctx, conversationID, func(metadata map[string]jsontext.Value) (bool, error) {
		return invalidateMessagingRouteMembership(metadata, failure)
	})
}

func (s *Store) invalidateMessagingRouteEvidenceWith(q querier, conversationID int64, failure string) error {
	return s.updateConversationMetadataWith(q, conversationID, false, func(metadata map[string]jsontext.Value) (bool, error) {
		return invalidateMessagingRouteMembership(metadata, failure)
	})
}

// invalidateEmptiedConversationRouteWith keeps the source-deletion signal after
// archive GC removes a conversation's last messages. Route discovery derives
// that signal from the deleted rows, so without this marker an emptied chat
// would read as verified until a sync captures fresh evidence.
func (s *Store) invalidateEmptiedConversationRouteWith(q querier, conversationID int64) error {
	var remaining bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE conversation_id=?)`, conversationID).
		Scan(&remaining); err != nil {
		return fmt.Errorf("check remaining messages: %w", err)
	}
	if remaining {
		return nil
	}
	return s.invalidateMessagingRouteEvidenceWith(q, conversationID, "source_messages_deleted")
}

// InvalidateSourceConversationMessagingRouteEvidenceContext marks route proof
// incomplete after the provider confirms a known chat no longer exists.
func (s *Store) InvalidateSourceConversationMessagingRouteEvidenceContext(ctx context.Context, sourceID int64, providerChatID string) error {
	return s.invalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, providerChatID, "")
}

// InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext marks
// the last captured roster incomplete after a failed chat detail refresh and
// records the per-chat failure on the existing route evidence.
func (s *Store) InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(ctx context.Context, sourceID int64, providerChatID, failure string) error {
	if failure != "membership_fetch_failed" {
		return errors.New("invalid source conversation route evidence failure")
	}
	return s.invalidateSourceConversationMessagingRouteEvidenceContext(ctx, sourceID, providerChatID, failure)
}

func (s *Store) invalidateSourceConversationMessagingRouteEvidenceContext(ctx context.Context, sourceID int64, providerChatID, failure string) error {
	if sourceID <= 0 || providerChatID == "" {
		return errors.New("invalid source conversation route evidence identity")
	}
	var conversationID int64
	err := s.DB().QueryRowContext(ctx, s.Rebind(
		`SELECT id FROM conversations WHERE source_id=? AND source_conversation_id=?`,
	), sourceID, providerChatID).Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find conversation for Beeper chat route evidence: %w", err)
	}
	return s.invalidateConversationMessagingRouteEvidence(ctx, conversationID, failure)
}

func invalidateMessagingRouteMembership(metadata map[string]jsontext.Value, failure string) (bool, error) {
	value, ok := metadata["messaging_route"]
	if !ok {
		return false, nil
	}
	route := map[string]jsontext.Value{}
	if err := json.Unmarshal(value, &route); err != nil {
		return false, fmt.Errorf("decode messaging route evidence for invalidation: %w", err)
	}
	if route == nil {
		return false, nil
	}
	changed := false
	falseValue := jsontext.Value("false")
	if existing, exists := route["membership_complete"]; !exists || !sameJSONValue(existing, falseValue) {
		route["membership_complete"] = falseValue
		changed = true
	}
	if failure != "" {
		encodedFailure, err := json.Marshal(failure, json.Deterministic(true))
		if err != nil {
			return false, fmt.Errorf("encode route evidence failure: %w", err)
		}
		if existing, exists := route["failure"]; !exists || !sameJSONValue(existing, encodedFailure) {
			route["failure"] = jsontext.Value(encodedFailure)
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	encoded, err := json.Marshal(route, json.Deterministic(true))
	if err != nil {
		return false, fmt.Errorf("encode incomplete messaging route evidence: %w", err)
	}
	metadata["messaging_route"] = encoded
	return true, nil
}
