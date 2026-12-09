package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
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
		var eligible bool
		err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.source_id=? AND NOT (`+FullMessageWhere("m")+`))`, ref.MessageID, ref.SourceID).Scan(&eligible)
		return eligible, err
	}
	// Unsupported archive evidence belongs to another aligner.
	return true, nil
}

// invalidateConversationPolicyPeopleTx updates people data that cites the
// rooms whose tier changed. Fact eligibility is decided live when a target
// resolves, so only targets with evidence from those rooms resolve again, and
// only briefs that cite those rooms are retired. People authorized for
// enrichment get a new revision, which makes an in-flight lookup stale.
func (s *Store) invalidateConversationPolicyPeopleTx(ctx context.Context, tx *loggedTx, conversationIDs, participants []int64, revision int64) error {
	var people []int64
	for start := 0; start < len(participants); start += conversationPolicyRoomBatchSize {
		chunk, err := personIDsForParticipantsTx(ctx, tx, participants[start:min(start+conversationPolicyRoomBatchSize, len(participants))])
		if err != nil {
			return err
		}
		people = append(people, chunk...)
	}
	people = sortedInt64Set(mapInt64Set(people))
	if len(people) == 0 {
		return nil
	}
	// Find the rebuild set first. A fact-generation apply locks the person's
	// generation key, then the attribute definitions, then person rows, so
	// take those locks in that order before any person row is updated.
	cited := make(map[int64][]int64)
	for _, person := range people {
		evidence, err := s.personFactEvidenceCitingRoomsTx(ctx, tx, person, conversationIDs)
		if err != nil {
			return err
		}
		if len(evidence) > 0 {
			cited[person] = evidence
		}
	}
	for _, person := range people {
		if _, ok := cited[person]; !ok {
			continue
		}
		if err := s.lockProfileIdentityKeyTxContext(ctx, tx, "person-fact-generation", person); err != nil {
			return err
		}
	}
	if len(cited) > 0 {
		if err := s.lockAttributeDefinitionCatalogTx(ctx, tx, false); err != nil {
			return err
		}
	}
	if err := s.bumpAuthorizedPersonEnrichmentRevisionsTx(ctx, tx, people...); err != nil {
		return err
	}
	for _, person := range people {
		evidence, ok := cited[person]
		if !ok {
			continue
		}
		if err := execInChunksContext(ctx, tx, evidence, []any{person},
			`UPDATE person_briefs SET status='superseded', superseded_at=`+s.dialect.Now()+`
			 WHERE status='current' AND person_id=? AND EXISTS (
			   SELECT 1 FROM person_brief_evidence be
			   WHERE be.brief_id=person_briefs.id AND be.evidence_id IN (%s))`); err != nil {
			return fmt.Errorf("retire briefs citing policy rooms: %w", err)
		}
		if err := s.resolvePolicyFactTargetsTx(ctx, tx, person, evidence, revision); err != nil {
			return err
		}
	}
	return nil
}

// personFactEvidenceCitingRoomsTx returns the archive evidence of one person
// whose cited message is in one of the rooms. Evidence references are
// encoded, so they are decoded here and matched against the messages table.
func (s *Store) personFactEvidenceCitingRoomsTx(ctx context.Context, tx *loggedTx, person int64, rooms []int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, source_ref FROM person_fact_evidence
		WHERE person_id=? AND source_class='archive' ORDER BY id`, person)
	if err != nil {
		return nil, fmt.Errorf("list archive fact evidence: %w", err)
	}
	byMessage := make(map[int64][]int64)
	for rows.Next() {
		var id int64
		var sourceRef string
		if err := rows.Scan(&id, &sourceRef); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan archive fact evidence: %w", err)
		}
		if ref, decodeErr := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef); decodeErr == nil {
			byMessage[ref.MessageID] = append(byMessage[ref.MessageID], id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read archive fact evidence: %w", err)
	}
	if len(byMessage) == 0 {
		return nil, nil
	}
	messages := make([]int64, 0, len(byMessage))
	for id := range byMessage {
		messages = append(messages, id)
	}
	roomMarks, roomArgs := sortedIDPlaceholders(rooms)
	var evidence []int64
	err = queryInChunksContext(ctx, tx, sortedInt64Set(mapInt64Set(messages)), roomArgs,
		`SELECT id FROM messages WHERE conversation_id IN (`+roomMarks+`) AND id IN (%s)`,
		func(rows *loggedRows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			evidence = append(evidence, byMessage[id]...)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("match fact evidence to policy rooms: %w", err)
	}
	return sortedInt64Set(mapInt64Set(evidence)), nil
}

// resolvePolicyFactTargetsTx resolves again every fact target with a claim
// that cites the evidence, recording the run as its own generation. Each
// target keeps the policy of its latest resolution, so a tier change cannot
// widen what an earlier run was allowed to project.
func (s *Store) resolvePolicyFactTargetsTx(ctx context.Context, tx *loggedTx, person int64, evidence []int64, revision int64) error {
	targets := make(map[string]personFactTouchedTarget)
	for _, id := range evidence {
		if err := s.addPersonFactEvidenceTargetsTx(ctx, tx, person, id, targets); err != nil {
			return err
		}
	}
	if len(targets) == 0 {
		return nil
	}
	// The caller holds this person's generation key and the definition lock.
	catalog, err := s.buildPersonFactCatalogContext(ctx, tx, false)
	if err != nil {
		return err
	}
	cursor := strconv.FormatInt(revision, 10)
	resolvedAt := time.Now().UTC()
	prepared, err := personfacts.PreparePersonFactGeneration(ctx, personfacts.GenerationInput{
		PersonID:           person,
		SourceCursors:      []personfacts.SourceCursor{{Lane: "conversation-policy", Start: cursor, End: cursor}},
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
		targetChanged, err := s.resolvePersonFactTargetTx(
			ctx, tx, generation, descriptor, eligibility, policy, nil, resolvedAt, systemRetirements)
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
