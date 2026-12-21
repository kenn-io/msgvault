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

// MarkMergedMemberRoutesContext records that Beeper merged these chats into
// container. It never makes a request; it reads only archived metadata.
func (s *Store) MarkMergedMemberRoutesContext(ctx context.Context, sourceID int64, container string, members []string) error {
	if sourceID <= 0 || container == "" || len(members) == 0 {
		return nil
	}
	filtered := make([]string, 0, min(len(members), maxRouteEvidenceIDs))
	seen := make(map[string]bool)
	for _, member := range members {
		if member == "" || member == container || seen[member] {
			continue
		}
		seen[member] = true
		filtered = append(filtered, member)
		if len(filtered) == maxRouteEvidenceIDs {
			break
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	args := make([]any, 1, len(filtered)+1)
	args[0] = sourceID
	for _, member := range filtered {
		args = append(args, member)
	}
	rows, err := s.DB().QueryContext(ctx, s.Rebind(`SELECT c.id FROM conversations c WHERE c.source_id=? AND c.source_conversation_id IN (`+sqlPlaceholders(len(filtered))+`)`), args...)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		err = s.updateConversationMetadataContext(ctx, id, markMergedRoute(container))
		if err != nil {
			return err
		}
	}
	return nil
}

func markMergedRoute(container string) func(map[string]jsontext.Value) (bool, error) {
	return func(metadata map[string]jsontext.Value) (bool, error) {
		value := metadata["messaging_route"]
		if len(value) == 0 || string(value) == "null" {
			value = jsontext.Value("{}")
		}
		var route map[string]jsontext.Value
		if err := json.Unmarshal(value, &route); err != nil {
			return false, err
		}
		var evidence MessagingRouteEvidence
		if err := json.Unmarshal(value, &evidence); err != nil {
			return false, err
		}
		if evidence.MergedIntoChatID != "" {
			return false, nil
		}
		encoded, err := json.Marshal(container)
		if err != nil {
			return false, err
		}
		route["merged_into_chat_id"] = encoded
		metadata["messaging_route"], err = json.Marshal(route, json.Deterministic(true))
		return err == nil, err
	}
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
	return s.updateConversationMetadataContext(ctx, conversationID, routeInvalidation{}.apply)
}

func (s *Store) invalidateMessagingRouteEvidenceWith(q querier, conversationID int64, failure string) error {
	return s.updateConversationMetadataWith(q, conversationID, false, routeInvalidation{failure: failure}.apply)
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
// incomplete while a chat is missing or awaiting a refresh.
func (s *Store) InvalidateSourceConversationMessagingRouteEvidenceContext(ctx context.Context, sourceID int64, providerChatID string) error {
	return s.updateSourceConversationRouteContext(ctx, sourceID, providerChatID, routeInvalidation{})
}

// InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext marks
// the last captured roster incomplete after a failed chat detail refresh and
// records the per-chat failure on the existing route evidence.
func (s *Store) InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(ctx context.Context, sourceID int64, providerChatID, failure string) error {
	if failure != "membership_fetch_failed" {
		return errors.New("invalid source conversation route evidence failure")
	}
	return s.updateSourceConversationRouteContext(ctx, sourceID, providerChatID, routeInvalidation{failure: failure})
}

// MarkSourceConversationMessagingRouteGoneContext records a confirmed 404.
func (s *Store) MarkSourceConversationMessagingRouteGoneContext(ctx context.Context, sourceID int64, providerChatID string) error {
	return s.updateSourceConversationRouteContext(ctx, sourceID, providerChatID, routeInvalidation{gone: true})
}

// RetiredSourceConversationIDs returns chats whose retirement needs clearing when relisted.
func (s *Store) RetiredSourceConversationIDs(ctx context.Context, sourceID int64) (map[string]bool, error) {
	rows, err := s.DB().QueryContext(ctx, s.Rebind(`SELECT c.source_conversation_id FROM conversations c WHERE c.source_id=? AND c.source_conversation_id IS NOT NULL AND `+s.routeFlagSQL("gone")), sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// ClearSourceConversationMessagingRouteGoneContext removes only the retirement
// marker. A listing alone cannot certify complete membership.
func (s *Store) ClearSourceConversationMessagingRouteGoneContext(ctx context.Context, sourceID int64, providerChatID string) error {
	return s.updateSourceConversationRouteContext(ctx, sourceID, providerChatID, routeInvalidation{relisted: true})
}

func (s *Store) updateSourceConversationRouteContext(ctx context.Context, sourceID int64, providerChatID string, invalidation routeInvalidation) error {
	if sourceID <= 0 || providerChatID == "" {
		return errors.New("invalid source conversation route evidence identity")
	}
	var conversationID int64
	query := `SELECT id FROM conversations c WHERE source_id=? AND source_conversation_id=?`
	if invalidation.relisted {
		// Most listings need no metadata write or membership invalidation.
		query += ` AND ` + s.routeFlagSQL("gone")
	}
	err := s.DB().QueryRowContext(ctx, s.Rebind(query), sourceID, providerChatID).Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find conversation for Beeper chat route evidence: %w", err)
	}
	return s.updateConversationMetadataContext(ctx, conversationID, invalidation.apply)
}

type routeInvalidation struct {
	failure        string
	gone, relisted bool
}

func invalidateMessagingRouteMembership(metadata map[string]jsontext.Value, failure string) (bool, error) {
	return routeInvalidation{failure: failure}.apply(metadata)
}

func (inv routeInvalidation) apply(metadata map[string]jsontext.Value) (bool, error) {
	value, ok := metadata["messaging_route"]
	if inv.gone && (!ok || string(value) == "null") {
		value = jsontext.Value("{}")
	} else if !ok {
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
	if inv.relisted {
		if route["gone"] == nil {
			return false, nil
		}
		delete(route, "gone")
		changed = true
	}
	if inv.gone && string(route["gone"]) != "true" {
		route["gone"] = jsontext.Value("true")
		changed = true
	}
	falseValue := jsontext.Value("false")
	if existing, exists := route["membership_complete"]; !exists || !sameJSONValue(existing, falseValue) {
		route["membership_complete"] = falseValue
		changed = true
	}
	if inv.failure != "" {
		encodedFailure, err := json.Marshal(inv.failure, json.Deterministic(true))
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

// Repoint stored identity references without changing the provider's proof.
// Unknown proof fields and unrelated metadata survive the repair as raw JSON.
func (s *Store) repointMessagingRouteParticipantsTx(ctx context.Context, tx *loggedTx, oldID, newID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,CAST(metadata AS TEXT) FROM conversations WHERE CAST(metadata AS TEXT) LIKE '%"messaging_route"%'`)
	if err != nil {
		return err
	}
	type update struct {
		id       int64
		metadata string
	}
	var updates []update
	for rows.Next() {
		var id int64
		var raw string
		if err = rows.Scan(&id, &raw); err != nil {
			break
		}
		var metadata map[string]jsontext.Value
		if json.Unmarshal([]byte(raw), &metadata) != nil {
			continue
		}
		var route map[string]jsontext.Value
		if json.Unmarshal(metadata["messaging_route"], &route) != nil {
			continue
		}
		changed := false
		for _, key := range []string{"participant_ids", "self_participant_ids"} {
			var ids []int64
			if json.Unmarshal(route[key], &ids) != nil || !slices.Contains(ids, oldID) {
				continue
			}
			for i := range ids {
				if ids[i] == oldID {
					ids[i] = newID
				}
			}
			slices.Sort(ids)
			route[key], err = json.Marshal(slices.Compact(ids))
			if err != nil {
				break
			}
			changed = true
		}
		if err != nil {
			break
		}
		if !changed {
			continue
		}
		metadata["messaging_route"], err = json.Marshal(route, json.Deterministic(true))
		if err != nil {
			break
		}
		encoded, encodeErr := json.Marshal(metadata, json.Deterministic(true))
		if encodeErr != nil {
			err = encodeErr
			break
		}
		updates = append(updates, update{id, string(encoded)})
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, item := range updates {
		if _, err = tx.ExecContext(ctx, `UPDATE conversations SET metadata=`+s.dialect.JSONBindExpr()+` WHERE id=?`, item.metadata, item.id); err != nil {
			return err
		}
		if err = markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, []int64{item.id}); err != nil {
			return err
		}
	}
	return nil
}
