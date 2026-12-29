package store

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

// errMoveExcludedConversation reports that a message upsert is moving a
// message out of an excluded conversation into a destination room that must
// inherit the exclusion, which requires retrying under the exclusive
// conversation policy lock.
var errMoveExcludedConversation = errors.New("moving a message out of an excluded conversation needs the policy lock")

type movedMessageRoom struct {
	from int64
	to   int64
	// staleFull means that an explicit Full on the destination is older than
	// the choice on the source room, so it does not stop the carry.
	staleFull bool
}

// shouldCarryMovedMessageOverride reports whether moving a message from a room
// with explicit override fromTier into a room with explicit override toTier
// should carry fromTier onto the destination room. An explicit Full override on
// the destination is kept; otherwise, a more-excluding override on the source
// room carries over so a provider chat-ID change cannot silently expose an
// excluded chat.
func shouldCarryMovedMessageOverride(fromTier, toTier conversationpolicy.Tier) bool {
	if fromTier == "" || fromTier == conversationpolicy.Full || toTier == conversationpolicy.Full {
		return false
	}
	return fromTier.ExcludesMoreThan(toTier)
}

// carryMovedMessageOverridesTx preserves explicit excluding overrides when
// upserting existing messages moves them to different conversations. If any
// destination needs an override carried over and tx does not yet hold the
// exclusive conversation policy lock, it returns errMoveExcludedConversation so
// the caller can roll back and retry under that lock.
func (s *Store) carryMovedMessageOverridesTx(ctx context.Context, tx *loggedTx, moves []movedMessageRoom) error {
	roomSet := make(map[int64]struct{}, len(moves)*2)
	var distinct []movedMessageRoom
	seenMove := make(map[movedMessageRoom]struct{}, len(moves))
	for _, move := range moves {
		if move.from <= 0 || move.to <= 0 || move.from == move.to {
			continue
		}
		if _, ok := seenMove[move]; ok {
			continue
		}
		seenMove[move] = struct{}{}
		distinct = append(distinct, move)
		roomSet[move.from] = struct{}{}
		roomSet[move.to] = struct{}{}
	}
	if len(distinct) == 0 {
		return nil
	}
	rooms := slices.Sorted(maps.Keys(roomSet))
	settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, rooms)
	if err != nil {
		return err
	}
	overrides := make(map[int64]conversationpolicy.Tier, len(candidates))
	candidatesByID := make(map[int64]conversationPolicyCandidate, len(candidates))
	for _, candidate := range candidates {
		id := candidate.row.ConversationID
		candidatesByID[id] = candidate
		if tier := candidate.explicitOverride(settings); tier != "" {
			overrides[id] = tier
		}
	}
	carried := make(map[int64]conversationpolicy.Tier)
	for _, move := range distinct {
		fromTier := overrides[move.from]
		toTier := overrides[move.to]
		if existing, ok := carried[move.to]; ok {
			toTier = existing
		}
		if move.staleFull && toTier == conversationpolicy.Full {
			toTier = ""
		}
		if !shouldCarryMovedMessageOverride(fromTier, toTier) {
			continue
		}
		dest, ok := candidatesByID[move.to]
		if !ok {
			continue
		}
		if conversationpolicy.ValidateOverride(dest.row.SourceType, fromTier) != nil {
			fromTier = conversationpolicy.Cold
		}
		if !shouldCarryMovedMessageOverride(fromTier, toTier) {
			continue
		}
		carried[move.to] = fromTier
	}
	if len(carried) == 0 {
		return nil
	}
	if !tx.conversationPolicyExclusive {
		return errMoveExcludedConversation
	}
	refreshSet := make(map[int64]struct{}, len(carried))
	for _, destID := range slices.Sorted(maps.Keys(carried)) {
		tier := carried[destID]
		dest := candidatesByID[destID]
		previous := conversationpolicy.Full
		if conversationpolicy.Supported(dest.row.SourceType) {
			previous = conversationpolicy.Cold
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id, override_tier, effective_tier) VALUES (?, ?, ?)
			ON CONFLICT(conversation_id) DO UPDATE SET override_tier = excluded.override_tier`, destID, string(tier), string(previous)); err != nil {
			return fmt.Errorf("carry moved message conversation override: %w", err)
		}
		if dest.old == "" {
			if err := markConversationPolicyActivityDirtyWith(boundQuerier{ctx: ctx, q: tx}, destID); err != nil {
				return err
			}
		}
		refreshSet[destID] = struct{}{}
		childIDs, err := s.conversationPolicyChildIDsTx(ctx, tx, dest.row.SourceID, dest.row.ProviderID)
		if err != nil {
			return err
		}
		for _, childID := range childIDs {
			refreshSet[childID] = struct{}{}
		}
	}
	_, err = s.refreshConversationPolicyTx(ctx, tx, settings, time.Now().UTC(), conversationPolicyRefreshPlan{
		ids:             slices.Sorted(maps.Keys(refreshSet)),
		settingsChanged: true,
		tierOnly:        true,
	})
	return err
}

// CarryConversationExclusionContext keeps an excluded chat excluded when its
// new messages go to another conversation. An importer calls it before it
// writes them, because no archived message moves that would carry the choice.
func (s *Store) CarryConversationExclusionContext(ctx context.Context, from, to int64) error {
	return s.carryConversationExclusion(ctx, movedMessageRoom{from: from, to: to})
}

// CarryConversationExclusionOverStaleFullContext is like
// CarryConversationExclusionContext, but an explicit Full on the destination
// does not win. Use it when that choice was made before the chat was in from.
func (s *Store) CarryConversationExclusionOverStaleFullContext(ctx context.Context, from, to int64) error {
	return s.carryConversationExclusion(ctx, movedMessageRoom{from: from, to: to, staleFull: true})
}

// ConversationOverrideContext returns the tier that the user chose for a
// conversation, in the archive or in the configuration, or "" without a choice.
func (s *Store) ConversationOverrideContext(ctx context.Context, conversationID int64) (conversationpolicy.Tier, error) {
	var tier conversationpolicy.Tier
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		overrides, err := s.conversationOverridesTx(ctx, tx, []int64{conversationID})
		tier = overrides[conversationID]
		return err
	})
	return tier, err
}

func (s *Store) carryConversationExclusion(ctx context.Context, move movedMessageRoom) error {
	carry := func(tx *loggedTx) error {
		return s.carryMovedMessageOverridesTx(ctx, tx, []movedMessageRoom{move})
	}
	// Most calls have nothing to carry and do not need the exclusive lock.
	err := s.withReadSnapshotContext(ctx, carry)
	if !errors.Is(err, errMoveExcludedConversation) {
		return err
	}
	return s.withConversationPolicyWrite(ctx, carry)
}

// chatLookupBatch is how many messages CarryChatExclusionContext looks up at a time.
const chatLookupBatch = 500

// CarryChatExclusionContext keeps a chat excluded when its provider gave it a
// new ID. Its newest archived message shows which conversation held the chat
// before. An importer calls it before it writes to conversationID, with all
// messages of the chat, newest first. Date filters and limits must not apply,
// because they can hide every archived message from the import itself.
//
// Leave out messages that are also in another chat. They do not show where this
// chat was. same reports whether an archived row is the given message; nil
// means that equal IDs are enough.
func (s *Store) CarryChatExclusionContext(
	ctx context.Context, sourceID, conversationID int64,
	messages iter.Seq2[*Message, error], same func(StoredMessage, *Message) bool,
) error {
	batch := make([]*Message, 0, chatLookupBatch)
	carry := func() (found bool, err error) {
		ids := make([]string, len(batch))
		for i, message := range batch {
			ids[i] = message.SourceMessageID
		}
		// No raw payload has an empty format, so none is read.
		stored, err := s.StoredMessagesContext(ctx, sourceID, "", ids)
		if err != nil {
			return false, err
		}
		for _, message := range batch {
			archived, ok := stored[message.SourceMessageID]
			if !ok || same != nil && !same(archived, message) {
				continue
			}
			if archived.ConversationID == conversationID {
				return true, nil
			}
			return true, s.CarryConversationExclusionContext(ctx, archived.ConversationID, conversationID)
		}
		batch = batch[:0]
		return false, nil
	}
	for message, err := range messages {
		if err != nil {
			return err
		}
		batch = append(batch, message)
		if len(batch) == chatLookupBatch {
			if found, err := carry(); found || err != nil {
				return err
			}
		}
	}
	_, err := carry()
	return err
}

// withAttributionPolicyRetryTxContext runs fn in an attribution transaction and
// retries once under the exclusive conversation policy lock if a message moves
// out of an excluded conversation into a destination that must inherit the
// exclusion.
func (s *Store) withAttributionPolicyRetryTxContext(
	ctx context.Context, lock attributionLock, fn func(*loggedTx) error,
) error {
	err := s.withAttributionTxContext(ctx, lock, fn)
	if !errors.Is(err, errMoveExcludedConversation) || writableSnapshot(ctx, s.db.DB) != nil {
		return err
	}
	return s.withAttributionExclusivePolicyTxContext(ctx, lock, fn)
}

func (s *Store) withAttributionExclusivePolicyTxContext(
	ctx context.Context, lock attributionLock, fn func(*loggedTx) error,
) error {
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyExclusive)
		if err != nil {
			return err
		}
		defer release()
	}
	lock.Exclusive = true
	return s.withAttributionPreFenceTxContext(ctx, lock, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			if err := s.LockPostgresConversationPolicyTx(ctx, tx.callerTransaction(), ConversationPolicyExclusive); err != nil {
				return err
			}
		}
		tx.conversationPolicyExclusive = true
		return nil
	}, fn)
}

// conversationOverridesTx returns the tier that the user chose for each room, in
// the archive or in the configuration. Rooms without a choice are left out.
func (s *Store) conversationOverridesTx(ctx context.Context, tx *loggedTx, rooms []int64) (map[int64]conversationpolicy.Tier, error) {
	overrides := make(map[int64]conversationpolicy.Tier)
	if len(rooms) == 0 {
		return overrides, nil
	}
	settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, rooms)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		if tier := candidate.explicitOverride(settings); tier != "" {
			overrides[candidate.row.ConversationID] = tier
		}
	}
	return overrides, nil
}

// carryConversationOverrideTx keeps the user's choice when the messages of one
// room move into another, or when a room gets a new provider ID. The result is as
// excluded as the more excluded room. The caller refreshes the policy.
func (s *Store) carryConversationOverrideTx(
	ctx context.Context, tx *loggedTx, overrides map[int64]conversationpolicy.Tier, from, into int64,
) error {
	tier := overrides[from]
	if tier == "" || from != into && !tier.ExcludesMoreThan(overrides[into]) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id, override_tier) VALUES (?, ?)
		ON CONFLICT(conversation_id) DO UPDATE SET override_tier = excluded.override_tier`, into, string(tier)); err != nil {
		return fmt.Errorf("keep conversation override: %w", err)
	}
	overrides[into] = tier
	return nil
}
