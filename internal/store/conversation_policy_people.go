package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

// Eligibility is an independent, live dimension. A source reimport status may
// restore source support, but cannot restore permission to use a cold room.
func (s *Store) personFactConversationEligibleTx(ctx context.Context, tx *loggedTx, input personfacts.EvidenceInput) (bool, error) {
	if input.SourceClass != personfacts.EvidenceArchive {
		return true, nil
	}
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(input.SourceRef)
	if err == nil {
		// Policy excludes evidence only when its cited message exists in a
		// non-Full room. A hard-deleted message (source removal or GC) is
		// retired as source-deleted by the people sweep, not conversation-cold.
		// A source merge moves the message to the destination source, so the
		// reference's source is its current one or any source that merged,
		// directly or through others, into it.
		sources, err := sourceMergeChainTx(ctx, tx, ref.SourceID)
		if err != nil {
			return false, err
		}
		marks, args := sortedIDPlaceholders(sources)
		var eligible bool
		err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM messages m
			WHERE m.id=? AND m.source_id IN (`+marks+`) AND NOT (`+FullMessageWhere("m")+`))`,
			append([]any{ref.MessageID}, args...)...).Scan(&eligible)
		return eligible, err
	}
	// Unsupported archive evidence belongs to another aligner.
	return true, nil
}

// sourceMergeChainTx returns the source and every source it was merged into,
// directly or through others.
func sourceMergeChainTx(ctx context.Context, tx *loggedTx, source int64) ([]int64, error) {
	chain := []int64{source}
	for current := source; len(chain) < 64; {
		var next int64
		err := tx.QueryRowContext(ctx, `SELECT into_source_id FROM source_merges WHERE from_source_id=?`, current).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if slices.Contains(chain, next) {
			break
		}
		chain = append(chain, next)
		current = next
	}
	return chain, nil
}

// queueConversationPolicyPeopleRefreshTx records rooms whose tier changed so
// their people's facts and briefs are rebuilt after the tier change commits. Doing that work here would take fact, definition and
// person locks under the exclusive policy lock, in an order other fact writers
// cannot share. A newer policy revision replaces a pending one.
func (s *Store) queueConversationPolicyPeopleRefreshTx(ctx context.Context, tx *loggedTx, rooms, participants []int64, revision int64) error {
	// An in-flight enrichment lookup checks the person's revision at dispatch
	// and at result commit, so bump it now: a lookup built from a value the
	// room no longer supports must not publish before the rebuild runs. The
	// tier change takes no fact lock after this, so it adds no lock cycle.
	var people []int64
	for start := 0; start < len(participants); start += conversationPolicyRoomBatchSize {
		chunk, err := personIDsForParticipantsTx(ctx, tx, participants[start:min(start+conversationPolicyRoomBatchSize, len(participants))])
		if err != nil {
			return err
		}
		people = append(people, chunk...)
	}
	if err := s.bumpAuthorizedPersonEnrichmentRevisionsTx(ctx, tx, sortedInt64Set(mapInt64Set(people))...); err != nil {
		return err
	}
	for _, room := range sortedInt64Set(mapInt64Set(rooms)) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_policy_people_refresh(conversation_id, policy_revision)
			VALUES (?, ?) ON CONFLICT(conversation_id) DO UPDATE SET policy_revision = excluded.policy_revision`,
			room, revision); err != nil {
			return fmt.Errorf("queue policy people refresh: %w", err)
		}
	}
	return nil
}

// RefreshConversationPolicyPeopleContext drains the people refresh queue. Each
// person is rebuilt in its own transaction that takes locks in the order a fact
// commit does. A room leaves the queue only if no newer tier change queued it
// again while its people were rebuilt.
func (s *Store) RefreshConversationPolicyPeopleContext(ctx context.Context) error {
	type queued struct{ room, revision int64 }
	var pending []queued
	rows, err := s.db.QueryContext(ctx, `SELECT conversation_id, policy_revision FROM conversation_policy_people_refresh ORDER BY conversation_id`)
	if err != nil {
		return fmt.Errorf("list policy people refresh queue: %w", err)
	}
	for rows.Next() {
		var item queued
		if err := rows.Scan(&item.room, &item.revision); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan policy people refresh queue: %w", err)
		}
		pending = append(pending, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("read policy people refresh queue: %w", err)
	}
	for _, item := range pending {
		var people []int64
		err := s.withTxContext(ctx, func(tx *loggedTx) error {
			participants, err := s.conversationPolicyRoomParticipantsTx(ctx, tx, []int64{item.room})
			if err != nil {
				return err
			}
			for start := 0; start < len(participants); start += conversationPolicyRoomBatchSize {
				chunk, err := personIDsForParticipantsTx(ctx, tx, participants[start:min(start+conversationPolicyRoomBatchSize, len(participants))])
				if err != nil {
					return err
				}
				people = append(people, chunk...)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, person := range sortedInt64Set(mapInt64Set(people)) {
			if err := s.refreshConversationPolicyPersonContext(ctx, person, item.room, item.revision); err != nil {
				return err
			}
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM conversation_policy_people_refresh WHERE conversation_id = ? AND policy_revision = ?`,
			item.room, item.revision); err != nil {
			return fmt.Errorf("finish policy people refresh: %w", err)
		}
	}
	return s.refreshConversationPolicyMovedMessagePeople(ctx)
}

// refreshConversationPolicyMovedMessagePeople rebuilds the people a moved
// message supports in the room it is in when the pass reads the queue, which
// may differ from the room it first moved to. A message that moves again
// during the pass, or crosses the Full boundary again, stays queued.
func (s *Store) refreshConversationPolicyMovedMessagePeople(ctx context.Context) error {
	type queued struct{ message, room, revision int64 }
	var pending []queued
	rows, err := s.db.QueryContext(ctx, `SELECT q.message_id, m.conversation_id, q.policy_revision
		FROM conversation_policy_people_refresh_messages q JOIN messages m ON m.id = q.message_id ORDER BY q.message_id`)
	if err != nil {
		return fmt.Errorf("list moved message people refresh queue: %w", err)
	}
	for rows.Next() {
		var item queued
		if err := rows.Scan(&item.message, &item.room, &item.revision); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan moved message people refresh queue: %w", err)
		}
		pending = append(pending, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("read moved message people refresh queue: %w", err)
	}
	for _, item := range pending {
		var people []int64
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT person_id FROM person_fact_evidence WHERE cited_message_id = ?`, item.message)
		if err != nil {
			return fmt.Errorf("find people citing moved message: %w", err)
		}
		for rows.Next() {
			var person int64
			if err := rows.Scan(&person); err != nil {
				_ = rows.Close()
				return err
			}
			people = append(people, person)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("read people citing moved message: %w", err)
		}
		for _, person := range people {
			if err := s.refreshConversationPolicyPersonContext(ctx, person, item.room, item.revision); err != nil {
				return err
			}
		}
		// Leave a message that moved again meanwhile: this pass rebuilt its
		// people against the room it left, and the move woke the next pass.
		if _, err := s.db.ExecContext(ctx, `DELETE FROM conversation_policy_people_refresh_messages
			WHERE message_id = ? AND policy_revision = ?
			AND EXISTS (SELECT 1 FROM messages WHERE id = ? AND conversation_id = ?)`,
			item.message, item.revision, item.message, item.room); err != nil {
			return fmt.Errorf("finish moved message people refresh: %w", err)
		}
	}
	return nil
}

// refreshConversationPolicyPersonContext rebuilds one person's data for one
// room. It takes the shared policy lock and the maintenance gate, then the
// person's fact-generation lock and the attribute definition lock, and only
// then the organization table and person rows, in fact commit order.
func (s *Store) refreshConversationPolicyPersonContext(ctx context.Context, person, room, revision int64) error {
	_, err := retryContendedWrite(ctx, s, "refresh policy person", func() (*struct{}, error) {
		return nil, s.withConversationPolicySourceMaintenanceGate(ctx, func(tx *loggedTx) error {
			evidence, err := s.personFactEvidenceCitingRoomsTx(ctx, tx, person, []int64{room})
			if err != nil {
				return err
			}
			if len(evidence) == 0 {
				return nil
			}
			if err := s.lockPersonFactRefreshTx(ctx, tx, person); err != nil {
				return err
			}
			// Only a room that is not Full now withdraws a brief; a promoted
			// room's briefs were built while it was Full and stay valid.
			var full bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`, room).Scan(&full); err != nil {
				return err
			}
			if full {
				return s.resolvePolicyFactTargetsTx(ctx, tx, person, evidence, "conversation-policy", strconv.FormatInt(room, 10)+"@"+strconv.FormatInt(revision, 10))
			}
			if err := execInChunksContext(ctx, tx, evidence, []any{person},
				`UPDATE person_briefs SET status='superseded', superseded_at=`+s.dialect.Now()+`
				 WHERE status='current' AND person_id=? AND EXISTS (
				   SELECT 1 FROM person_brief_evidence be
				   WHERE be.brief_id=person_briefs.id AND be.evidence_id IN (%s))`); err != nil {
				return fmt.Errorf("retire briefs citing policy rooms: %w", err)
			}
			return s.resolvePolicyFactTargetsTx(ctx, tx, person, evidence, "conversation-policy", strconv.FormatInt(room, 10)+"@"+strconv.FormatInt(revision, 10))
		})
	})
	return err
}

func (s *Store) lockPersonFactRefreshTx(ctx context.Context, tx *loggedTx, person int64) error {
	if err := s.lockProfileIdentityKeyTxContext(ctx, tx, "person-fact-generation", person); err != nil {
		return err
	}
	return s.lockAttributeDefinitionCatalogTx(ctx, tx, false)
}

func (s *Store) refreshPersonFactsForEvidenceContext(ctx context.Context, person int64, evidence []int64, cursor string) error {
	_, err := retryContendedWrite(ctx, s, "refresh deleted evidence", func() (*struct{}, error) {
		return nil, s.withConversationPolicySourceMaintenanceGate(ctx, func(tx *loggedTx) error {
			if err := s.lockPersonFactRefreshTx(ctx, tx, person); err != nil {
				return err
			}
			var latest int64
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM person_fact_generations WHERE person_id=?`, person).Scan(&latest); err != nil {
				return fmt.Errorf("load latest fact generation: %w", err)
			}
			if latest != 0 {
				generation, err := s.loadPersonFactGenerationByIDTx(ctx, tx, latest)
				if err != nil {
					return err
				}
				for _, previous := range generation.SourceCursors {
					if previous.Lane == "source-removal" && strings.HasPrefix(previous.Start, cursor+"@") {
						return nil
					}
				}
			}
			return s.resolvePolicyFactTargetsTx(ctx, tx, person, evidence, "source-removal", cursor+"@"+strconv.FormatInt(latest, 10))
		})
	})
	return err
}

// personFactEvidenceCitingRoomsTx returns the archive evidence of one person
// whose cited message is in one of the rooms.
func (s *Store) personFactEvidenceCitingRoomsTx(ctx context.Context, tx *loggedTx, person int64, rooms []int64) ([]int64, error) {
	roomMarks, roomArgs := sortedIDPlaceholders(rooms)
	rows, err := tx.QueryContext(ctx, `SELECT e.id FROM person_fact_evidence e
		JOIN messages m ON m.id = e.cited_message_id
		WHERE e.person_id = ? AND m.conversation_id IN (`+roomMarks+`) ORDER BY e.id`,
		append([]any{person}, roomArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("match fact evidence to policy rooms: %w", err)
	}
	var evidence []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan fact evidence: %w", err)
		}
		evidence = append(evidence, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read fact evidence: %w", err)
	}
	return evidence, nil
}

// resolvePolicyFactTargetsTx resolves again every fact target with a claim
// that cites the evidence, recording the run as its own generation. Each
// target keeps the policy of its latest resolution, so a tier change cannot
// widen what an earlier run was allowed to project.
func (s *Store) resolvePolicyFactTargetsTx(ctx context.Context, tx *loggedTx, person int64, evidence []int64, lane, cursor string) error {
	targets := make(map[string]personFactTouchedTarget)
	for _, id := range evidence {
		if err := s.addPersonFactEvidenceTargetsTx(ctx, tx, person, id, targets); err != nil {
			return err
		}
	}
	if len(targets) == 0 {
		return nil
	}
	// The caller holds this person's generation lock and the definition lock.
	organizationRefs, employmentTouched, err := s.personFactGenerationEmploymentOrganizationReferencesTx(ctx, tx, person, sortedPersonFactTouchedTargets(targets), nil)
	if err != nil {
		return err
	}
	if employmentTouched {
		if err := s.lockPersonFactOrganizationTableForReferencesTx(ctx, tx, organizationRefs); err != nil {
			return err
		}
		if err := s.lockEmploymentPeopleTx(ctx, tx, person); err != nil {
			return err
		}
	}
	catalog, err := s.buildPersonFactCatalogContext(ctx, tx, false)
	if err != nil {
		return err
	}
	resolvedAt := time.Now().UTC()
	prepared, err := personfacts.PreparePersonFactGeneration(ctx, personfacts.GenerationInput{
		PersonID:           person,
		SourceCursors:      []personfacts.SourceCursor{{Lane: lane, Start: cursor, End: cursor}},
		ProgramID:          "msgvault-conversation-policy",
		ProgramVersion:     "v1",
		ProgramFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte("msgvault-conversation-policy/v1"))),
		CatalogFingerprint: catalog.Fingerprint,
		Provider:           "msgvault",
		ProviderVersion:    "conversation-policy-v1",
		ResolvedAt:         resolvedAt,
	}, nil)
	if err != nil {
		return fmt.Errorf("prepare policy fact resolution: %w", err)
	}
	generation, replay, err := s.insertPersonFactGenerationTx(ctx, tx, prepared)
	if err != nil || replay {
		// A replay means this policy revision already resolved the person.
		return err
	}
	var organizationLocks *personFactOrganizationLockSet
	if employmentTouched {
		organizationLocks, err = s.lockPersonFactOrganizationReferencesTx(ctx, tx, organizationRefs)
		if err != nil {
			return err
		}
	}
	inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, person)
	if err != nil {
		return err
	}
	systemRetirements := make(map[personfacts.ProjectionRef]struct{})
	changed := false
	for _, target := range sortedPersonFactTouchedTargets(targets) {
		var policy personfacts.PolicyContext
		latestID, exists, err := latestPersonFactTargetGenerationIDTx(ctx, tx, person, target.Kind, target.Key)
		if err != nil {
			return err
		}
		if exists {
			latest, err := s.loadPersonFactGenerationByIDTx(ctx, tx, latestID)
			if err != nil {
				return err
			}
			if policy, err = s.personFactProfilePolicyTx(ctx, tx, latest.Policy.ProviderPolicyFingerprint); err != nil {
				return err
			}
		}
		descriptor, eligibility, err := s.loadPersonFactTargetDescriptorTx(
			ctx, tx, target.Kind, target.Key, target.Fallback, policy.AllowSensitive)
		if err != nil {
			return err
		}
		targetChanged, err := s.resolvePersonFactTargetWithOrganizationLocksTx(
			ctx, tx, generation, descriptor, eligibility, policy, nil, organizationLocks, resolvedAt, systemRetirements)
		if err != nil {
			return err
		}
		changed = changed || targetChanged
	}
	if changed {
		if err := s.bumpPersonVCardProjectionsTx(ctx, tx, person); err != nil {
			return err
		}
	}
	return s.invalidateResolverInferenceExportTx(ctx, tx, person, inferenceBefore[person], systemRetirements)
}

// personFactProfilePolicyTx recovers the policy a claim generation ran under.
// The ledger keeps only the provider policy fingerprint, which names the
// durable sweep or enrichment profile that set the sensitive permission.
func (s *Store) personFactProfilePolicyTx(ctx context.Context, tx *loggedTx, fingerprint string) (personfacts.PolicyContext, error) {
	policy := personfacts.PolicyContext{ProviderPolicyFingerprint: fingerprint}
	err := tx.QueryRowContext(ctx, `SELECT allow_sensitive FROM person_inference_profiles WHERE fingerprint=?`, fingerprint).Scan(&policy.AllowSensitive)
	if !errors.Is(err, sql.ErrNoRows) {
		return policy, err
	}
	var policyJSON string
	err = tx.QueryRowContext(ctx, `SELECT CAST(policy_json AS TEXT) FROM person_enrichment_profiles WHERE fingerprint=?`, fingerprint).Scan(&policyJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return policy, nil
	}
	if err != nil {
		return policy, err
	}
	var stored storedPersonEnrichmentPolicy
	if err := json.Unmarshal([]byte(policyJSON), &stored); err != nil {
		return policy, fmt.Errorf("decode person enrichment profile policy: %w", err)
	}
	policy.AllowSensitive = stored.AllowSensitiveTargets
	return policy, nil
}
