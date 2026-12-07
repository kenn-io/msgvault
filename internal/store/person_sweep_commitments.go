package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

// commitmentPrepareError is a preparation outcome that fails only the
// optional commitment lane. The apply keeps ordinary work and retries the lane.
type commitmentPrepareError peoplesweep.FailureClass

func (f commitmentPrepareError) Error() string { return "commitment lane failed: " + string(f) }

const (
	// The archive changed between the provider window and the fenced apply.
	errCommitmentWindowChanged = commitmentPrepareError(peoplesweep.FailureArchiveGap)
)

type preparedCommitmentSweep struct {
	generation        personfacts.PreparedGeneration
	promises          []peoplesweep.CommitmentPromise
	through           int64
	snapshot          int64
	observedOnly      bool
	backfillMessageID int64
	scope             string
	selectionAt       time.Time
}

func commitmentEvidence(personID int64, source peoplesweep.CommitmentSource, role, quote string, start, end int64) personfacts.EvidenceInput {
	subject := &personID
	if source.Direction == peoplesweep.CommitmentOwedBy {
		subject = nil
		role = personfacts.CommitmentOwnerSubjectRef
	}
	return personfacts.EvidenceInput{
		PersonID: personID, SubjectPersonID: subject, SubjectRef: role,
		SourceClass: personfacts.EvidenceArchive, Directness: personfacts.DirectSelf,
		Authority: personfacts.AuthorityAuthoritative, SourceRef: source.SourceRef,
		SourceVersion: source.SourceVersion, ContentSHA256: source.ContentSHA256,
		EventTime: personFactPortableTime(source.EventTime), RecordedTime: personFactPortableTime(source.RecordedTime),
		Excerpt: quote, SpanStart: &start, SpanEnd: &end,
	}
}

// The only commitment aligner is backed by sources verified against the local
// archive during preparation of a fenced sweep application.
type commitmentEvidenceAligner map[string]personfacts.EvidenceInput

func (a commitmentEvidenceAligner) Align(_ context.Context, input personfacts.EvidenceInput) (personfacts.AlignmentResult, error) {
	key, err := personfacts.EvidenceKey(input)
	if err != nil {
		return personfacts.AlignmentResult{}, err
	}
	if _, ok := a[key]; !ok {
		return personfacts.AlignmentResult{}, errors.New("commitment evidence was not verified")
	}
	return personfacts.AlignmentResult{Accepted: true, SourceVersion: input.SourceVersion, ContentSHA256: input.ContentSHA256}, nil
}

func (s *Store) prepareCommitmentSweep(ctx context.Context, request peoplesweep.ApplyRequest) (*preparedCommitmentSweep, error) {
	result := request.Commitment
	window := result.Window
	prepared := &preparedCommitmentSweep{through: window.ThroughSequence, snapshot: window.SnapshotSequence, observedOnly: len(window.Sources) == 0, backfillMessageID: window.BackfillMessageID, scope: window.ScopeFingerprint, selectionAt: window.SelectionAt}
	if prepared.observedOnly {
		return prepared, nil
	}
	sources := make(map[string]peoplesweep.CommitmentSource, len(window.Sources))
	personID := request.Lease.PersonID
	for _, expected := range window.Sources {
		source, ok, err := s.currentCommitmentSource(ctx, personID, expected.MessageID)
		if err != nil {
			return nil, err
		}
		if !ok || source != expected {
			return nil, errCommitmentWindowChanged
		}
		sources[source.ID] = source
	}
	generation := request.Generation
	generation.ProgramID, generation.ProgramVersion = peoplesweep.CommitmentProgramID, peoplesweep.CommitmentProgramVersion
	generation.ProgramFingerprint = peoplesweep.CommitmentProgramFingerprint()
	generation.SourceCursors = []personfacts.SourceCursor{{Lane: "commitments", Start: strconv.FormatInt(window.BackfillMessageID, 10), End: fmt.Sprintf("%d:%d", window.ThroughSequence, window.SnapshotSequence)}}
	generation.Claims, generation.EvidenceStatusChanges = nil, nil
	aligner := make(commitmentEvidenceAligner)
	for _, promise := range result.Output.Promises {
		source, ok := sources[promise.SourceID]
		if !ok {
			return nil, errCommitmentWindowChanged
		}
		evidence := commitmentEvidence(personID, source, "commitment-promise", promise.Quote, promise.Start, promise.End)
		descriptor := personfacts.TargetDescriptor{Kind: personfacts.TargetCommitment,
			Key: promise.TargetKey, Slug: "commitment", ValueType: personfacts.ValueCommitment,
			Cardinality: personfacts.CardinalitySingle, Sensitive: true, MaxLength: 240}
		revision, err := personfacts.DescriptorRevision(descriptor)
		if err != nil {
			return nil, err
		}
		descriptor.Revision = revision
		value, err := json.Marshal(personfacts.CommitmentValue{Direction: promise.Direction, Summary: promise.Summary, DueOn: promise.DueOn})
		if err != nil {
			return nil, err
		}
		key, err := personfacts.EvidenceKey(evidence)
		if err != nil {
			return nil, err
		}
		aligner[key] = evidence
		generation.Claims = append(generation.Claims, personfacts.ProposedClaim{
			Target: descriptor, Relation: personfacts.RelationSupport, Origin: personfacts.OriginCommitment,
			SubmittedValue: value, Evidence: []personfacts.EvidenceInput{evidence},
		})
		prepared.promises = append(prepared.promises, promise)
	}
	if len(generation.Claims) != 0 {
		var err error
		prepared.generation, err = personfacts.PreparePersonFactGeneration(ctx, generation, aligner)
		if err != nil {
			return nil, err
		}
		for _, claim := range prepared.generation.Claims() {
			if claim.Failure != nil {
				return nil, fmt.Errorf("invalid prepared commitment: %s", claim.Failure.Reason)
			}
		}
	}
	return prepared, nil
}

func (s *Store) applyCommitmentSweepTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, prepared *preparedCommitmentSweep) error {
	if len(prepared.promises) > 0 {
		_, err := s.applyPreparedPersonFactGenerationTx(ctx, tx, prepared.generation)
		if err != nil {
			return err
		}
		for _, p := range prepared.promises {
			_, err := tx.ExecContext(ctx, `INSERT INTO person_commitments (person_id, target_key) VALUES (?, ?) ON CONFLICT (person_id, target_key) DO NOTHING`, request.Lease.PersonID, p.TargetKey)
			if err != nil {
				return fmt.Errorf("persist commitment decision: %w", err)
			}
		}
	}
	return s.saveCommitmentFrontierTx(ctx, tx, request, prepared)
}

func (s *Store) saveSkippedCommitmentMessagesTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, backfill int64) (int64, error) {
	window := request.Commitment.Window
	personID := request.Lease.PersonID
	if window.ResetSkipped {
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_commitment_skipped WHERE person_id = ?`, personID); err != nil {
			return 0, err
		}
	}
	for _, id := range window.RetriedMessageIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_commitment_skipped WHERE person_id = ? AND message_id = ?`, personID, id); err != nil {
			return 0, err
		}
	}
	for _, id := range window.SkippedMessageIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_commitment_skipped WHERE person_id = ? AND message_id = ? AND NOT EXISTS (SELECT 1 FROM messages WHERE id = ? AND deleted_at IS NULL)`, personID, id, id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitment_skipped (person_id, message_id, max_bytes)
			SELECT ?, id, ? FROM messages WHERE id = ? AND deleted_at IS NULL
			ON CONFLICT (person_id, message_id) DO UPDATE SET max_bytes = excluded.max_bytes`, personID, request.Commitment.Config.MaxBytes, id); err != nil {
			return 0, err
		}
	}
	if backfill == -2 {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_commitment_skipped WHERE person_id = ?)`, personID).Scan(&pending); err != nil {
			return 0, err
		}
		if !pending {
			backfill = -1
		}
	}
	return backfill, nil
}

// Save discovery progress after the fenced apply.
func (s *Store) saveCommitmentFrontierTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, prepared *preparedCommitmentSweep) error {
	backfill, err := s.saveSkippedCommitmentMessagesTx(ctx, tx, request, prepared.backfillMessageID)
	if err != nil {
		return err
	}
	through := prepared.through
	var observed any
	if prepared.observedOnly {
		var previous int64
		var scope string
		var ownerChanged bool
		err := tx.QueryRowContext(ctx, `SELECT through_sequence, scope_fingerprint, owner_scope_changed FROM person_commitment_frontiers WHERE person_id = ?`, request.Lease.PersonID).Scan(&previous, &scope, &ownerChanged)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		observed = through
		through = 0
		if len(scope) == 64 && scope[:56] == prepared.scope[:56] && !ownerChanged {
			through = previous
		}
	}
	since := prepared.selectionAt.Add(-request.Commitment.Config.Window)
	if backfill == -1 && prepared.through >= prepared.snapshot {
		since = request.Commitment.Window.Now.Add(-request.Commitment.Config.Window)
	}
	var profileSince string
	if err := tx.QueryRowContext(ctx, `SELECT source_since FROM person_inference_profiles WHERE fingerprint = ?`, request.Generation.Policy.ProviderPolicyFingerprint).Scan(&profileSince); err != nil {
		return err
	}
	if profileStart, err := time.Parse(time.DateOnly, profileSince); err == nil && profileStart.After(since) {
		since = profileStart
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO person_commitment_frontiers
 (person_id, through_sequence, processed_at, observed_sequence, backfill_message_id, scope_fingerprint, owner_scope_changed, discovery_since)
 VALUES (?, ?, ?, ?, ?, ?, 0, ?) ON CONFLICT (person_id) DO UPDATE SET
 through_sequence = excluded.through_sequence, processed_at = excluded.processed_at,
 observed_sequence = excluded.observed_sequence, backfill_message_id = excluded.backfill_message_id,
 scope_fingerprint = excluded.scope_fingerprint, owner_scope_changed = 0, discovery_since = excluded.discovery_since`, request.Lease.PersonID, through, s.dialect.TimestampParam(request.CompletedAt), observed,
		backfill, prepared.scope, s.dialect.TimestampParam(since))
	return err
}

func (s *Store) currentCommitmentSource(ctx context.Context, personID, messageID int64) (peoplesweep.CommitmentSource, bool, error) {
	owners, err := s.loopOwnerIdentities(ctx)
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	// A source merge hides a duplicate copy behind the copy it kept. A promise
	// cited at a hidden copy keeps its own citation and reads the visible one.
	cited := messageID
	messageID, err = s.visibleMergeCopy(ctx, messageID)
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	var conversation LoopConversation
	err = s.db.QueryRowContext(ctx, s.Rebind(`SELECT c.id, c.source_id, c.conversation_type
		FROM messages m JOIN sources src ON src.id = m.source_id
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ? AND `+s.loopLiveMessageSQL()+` AND `+FullMessageWhere("m")), messageID).
		Scan(&conversation.ConversationID, &conversation.SourceID, &conversation.ConversationType)
	if errors.Is(err, sql.ErrNoRows) {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	messages, err := s.loopMessages(ctx, []int64{messageID}, owners)
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	if len(messages) == 1 {
		return s.commitmentMessage(ctx, personID, conversation, messages[0], owners, cited)
	}
	return peoplesweep.CommitmentSource{}, false, nil
}

// discoverableCommitmentSource is currentCommitmentSource for discovery, which
// reads only visible messages: a hidden merge copy is found through the copy
// the merge kept.
func (s *Store) discoverableCommitmentSource(ctx context.Context, personID, messageID int64) (peoplesweep.CommitmentSource, bool, error) {
	source, ok, err := s.currentCommitmentSource(ctx, personID, messageID)
	return source, ok && source.MessageID == messageID, err
}

// visibleMergeCopy follows source merges from a hidden duplicate to the copy
// that is still visible. A later merge can hide that copy in turn, while the
// earlier duplicate keeps pointing at it.
func (s *Store) visibleMergeCopy(ctx context.Context, messageID int64) (int64, error) {
	for range maxMergeCopyHops {
		var survivor sql.NullInt64
		err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT sm.survivor_message_id
			FROM source_merge_messages sm JOIN messages m ON m.id = sm.message_id
			WHERE sm.message_id = ? AND m.deleted_at IS NOT NULL AND m.deleted_from_source_at IS NULL`), messageID).Scan(&survivor)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (!survivor.Valid || survivor.Int64 == messageID)) {
			return messageID, nil
		}
		if err != nil {
			return 0, err
		}
		messageID = survivor.Int64
	}
	return messageID, nil
}

// maxMergeCopyHops bounds the merge chain a cited copy follows.
const maxMergeCopyHops = 32

func validatePersonSweepApplyCommitment(request peoplesweep.ApplyRequest) error {
	hasCall := false
	for _, batch := range request.Batches {
		if request.CommitmentOnly && !personSweepCommitmentPurpose(batch.Purpose) {
			return errors.New("commitment-only sweep cannot apply ordinary provider calls")
		}
		hasCall = hasCall || batch.Purpose == peoplesweep.ProviderCallPurposeCommitment
	}
	if request.CommitmentOnly && (request.Brief != nil || len(request.Generation.Claims) != 0) {
		return errors.New("commitment-only sweep cannot apply ordinary provider output")
	}
	if request.CommitmentFailureClass != "" {
		if !validPersonSweepFailureClass(request.CommitmentFailureClass) ||
			!request.CommitmentRetryAt.After(request.CompletedAt) || request.Commitment != nil {
			return errors.New("invalid failed commitment result")
		}
	} else if !request.CommitmentRetryAt.IsZero() {
		return errors.New("commitment retry requires a failure")
	}
	result := request.Commitment
	if result == nil {
		if hasCall && request.CommitmentFailureClass == "" {
			return errors.New("completed commitment call requires a result or failure")
		}
		return nil
	}
	window := result.Window
	if !request.Generation.Policy.AllowSensitive || !result.Config.Enabled ||
		window.PersonID != request.Lease.PersonID || !window.Now.Equal(request.Generation.ResolvedAt) ||
		window.ThroughSequence < 0 || window.SnapshotSequence < window.ThroughSequence ||
		len(window.Sources) > result.Config.MaxItems {
		return errors.New("commitment result does not match the attempt")
	}
	if window.SelectionAt.IsZero() || window.SelectionAt.After(window.Now) || len(window.ScopeFingerprint) != 64 {
		return errors.New("invalid commitment selection bounds")
	}
	if hasCall == (len(window.Sources) == 0) ||
		(!hasCall && (len(result.Output.Promises) != 0)) {
		return errors.New("commitment result does not match its provider call")
	}
	return result.Config.Validate(request.Budget)
}

// The change journal covers message content and person identity changes between
// source alignment and the fenced apply. Window sources and person-level changes
// are watched in the conversation lane. A stale window can be retried without
// committing its frontier or discarding the ordinary result. The identity
// revision also fences owner links that change other people's eligible sources.
func (s *Store) commitmentWindowCurrentTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, prepared *preparedCommitmentSweep) (bool, error) {
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?`, identityRevisionKey).Scan(&revision); err != nil {
		return false, err
	}
	if revision != request.Commitment.Window.IdentityRevision {
		return false, nil
	}
	var latest int64
	if err := tx.QueryRowContext(ctx, `SELECT sequence FROM person_sweep_change_clock WHERE singleton = TRUE`).Scan(&latest); err != nil || prepared.snapshot > latest {
		return false, err
	}
	var ids []int64
	for _, source := range request.Commitment.Window.Sources {
		ids = append(ids, source.MessageID)
	}
	marks, binds := sortedIDPlaceholders(ids)
	if marks == "" {
		return true, nil
	}
	var changed bool
	args := append([]any{request.Lease.PersonID, prepared.snapshot, peoplesweep.SourceConversationText}, binds...)
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_sweep_changes
		WHERE person_id = ? AND sequence > ? AND (source_lane = ?
		AND (message_id IS NULL OR message_id IN (`+marks+`))))`, args...).Scan(&changed)
	return !changed, err
}
