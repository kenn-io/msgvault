package store

import (
	"context"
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

// The store is the sweep's brief archive and its durable brief state. Both
// assertions are compile-time so a signature change in either interface is a
// build error here rather than a nil field in the daemon.
var (
	_ peoplesweep.BriefArchive = (*Store)(nil)
	_ peoplesweep.BriefStore   = (*Store)(nil)
)

// PersonSweepLastContact reports the deterministic last-contact coordinate the
// hourly activity projection computed for one person. The person brief window
// uses it to guarantee that the brief and person_contact_state.last_contact_at
// agree on what "last time we talked" refers to.
//
// person_contact_state stores the coordinate as last_contact_message_id rather
// than a source ref, so the brief resolves the item by message ID. The second
// return value is false when the person has no contact state row yet.
func (s *Store) PersonSweepLastContact(
	ctx context.Context, personID int64,
) (peoplesweep.BriefLastContact, bool, error) {
	if personID <= 0 {
		return peoplesweep.BriefLastContact{}, false, errors.New(
			"person sweep last contact requires a positive person id")
	}
	var messageID, sourceID sql.NullInt64
	var channel sql.NullString
	err := s.db.QueryRowContext(ctx, s.Rebind(`
		SELECT last_contact_message_id, last_contact_source_id, last_contact_channel
		FROM person_contact_state WHERE person_id = ? AND (last_contact_message_id IS NULL OR EXISTS(SELECT 1 FROM messages m WHERE m.id=last_contact_message_id AND `+FullMessageWhere("m")+` AND `+LiveMessagesWhere("m", true)+`))`), personID).
		Scan(&messageID, &sourceID, &channel)
	if errors.Is(err, sql.ErrNoRows) {
		return peoplesweep.BriefLastContact{}, false, nil
	}
	if err != nil {
		return peoplesweep.BriefLastContact{}, false, fmt.Errorf(
			"read person sweep last contact: %w", err)
	}
	return peoplesweep.BriefLastContact{
		MessageID: messageID.Int64, SourceID: sourceID.Int64, Channel: channel.String,
	}, true, nil
}

// PersonSweepBriefEligibility reports one person's brief state in the sweep's
// vocabulary, and false when the person is not both enrolled and tracked. It
// reuses the same enrollment listing the scheduler uses, then reads the latest
// version for its stored input boundary, which the eligibility listing reports
// only as a sequence.
func (s *Store) PersonSweepBriefEligibility(
	ctx context.Context, personID int64,
) (peoplesweep.BriefEligibility, bool, error) {
	if personID <= 0 {
		return peoplesweep.BriefEligibility{}, false, errors.New(
			"person sweep brief eligibility requires a positive person id")
	}
	enrolled, err := s.ListBriefEligiblePeopleContext(ctx, personID-1, 1)
	if err != nil {
		return peoplesweep.BriefEligibility{}, false, err
	}
	if len(enrolled) == 0 || enrolled[0].PersonID != personID {
		return peoplesweep.BriefEligibility{}, false, nil
	}
	eligibility := peoplesweep.BriefEligibility{
		PersonID: personID, EnabledAt: enrolled[0].EnabledAt, Version: enrolled[0].Version,
		Status: enrolled[0].Status, GeneratedAt: enrolled[0].GeneratedAt,
	}
	if eligibility.Version == 0 {
		return eligibility, true, nil
	}
	versions, err := s.ListPersonBriefVersionsContext(ctx, personID, 0, 1)
	if err != nil {
		return peoplesweep.BriefEligibility{}, false, err
	}
	if len(versions) == 0 {
		return eligibility, true, nil
	}
	var boundary peoplesweep.BriefBoundary
	if err := json.Unmarshal(versions[0].Boundary, &boundary); err != nil {
		return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
			"decode person %d brief boundary: %w", personID, err)
	}
	if boundary.EventMemoryVersion != 0 && boundary.EventMemoryVersion != 1 {
		return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
			"decode person %d brief boundary: unsupported event memory version %d", personID, boundary.EventMemoryVersion)
	}
	if len(boundary.EventMemory) > 0 {
		var output peoplesweep.BriefOutput
		if err := json.Unmarshal(versions[0].Structured, &output); err != nil {
			return peoplesweep.BriefEligibility{}, false, fmt.Errorf("decode person %d brief events: %w", personID, err)
		}
		byAnchor := make(map[string]peoplesweep.BriefHighlight, len(output.Highlights))
		for _, highlight := range output.Highlights {
			if highlight.LifeEvent == nil || highlight.LifeEvent.AnchorID == "" {
				continue
			}
			if _, duplicate := byAnchor[highlight.LifeEvent.AnchorID]; duplicate {
				return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
					"decode person %d brief events: duplicate structured anchor %q", personID, highlight.LifeEvent.AnchorID)
			}
			byAnchor[highlight.LifeEvent.AnchorID] = highlight
		}
		seen := make(map[string]struct{}, len(boundary.EventMemory))
		for i := range boundary.EventMemory {
			anchorID := boundary.EventMemory[i].AnchorID
			if anchorID == "" {
				return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
					"decode person %d brief events: event memory entry %d missing anchor_id", personID, i)
			}
			if _, duplicate := seen[anchorID]; duplicate {
				return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
					"decode person %d brief events: duplicate event memory anchor %q", personID, anchorID)
			}
			highlight, ok := byAnchor[anchorID]
			if !ok {
				return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
					"decode person %d brief events: anchor %q missing from structured highlights", personID, anchorID)
			}
			seen[anchorID] = struct{}{}
			boundary.EventMemory[i].Highlight = highlight
		}
	}
	eligibility.Boundary = &boundary
	eligibility.ProgramVersion = versions[0].ProgramVersion
	eligibility.Version = versions[0].Version
	eligibility.Status = versions[0].Status
	generated := versions[0].GeneratedAt
	eligibility.GeneratedAt = &generated
	if versions[0].Status == PersonBriefStatusSuperseded && versions[0].SupersededAt != nil {
		supersededAt := versions[0].SupersededAt.UTC()
		eligibility.SupersededAt = &supersededAt
		var (
			failureClass string
			failureAt    nullableTimestamp
		)
		err := s.db.QueryRowContext(ctx, s.Rebind(`
			SELECT brief_failure_class, COALESCE(completed_at, started_at)
			FROM person_sweep_attempts
			WHERE person_id = ? AND brief_failure_class <> ''
			ORDER BY started_at DESC, id DESC
			LIMIT 1`), personID).Scan(&failureClass, &failureAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return peoplesweep.BriefEligibility{}, false, fmt.Errorf(
				"read person %d brief failure state: %w", personID, err)
		}
		if err == nil && failureAt.Valid &&
			!failureAt.Time.UTC().Truncate(time.Millisecond).Before(supersededAt.Truncate(time.Millisecond)) {
			at := failureAt.Time.UTC()
			eligibility.LastBriefFailureClass = peoplesweep.FailureClass(failureClass)
			eligibility.LastBriefFailureAt = &at
		}
	}
	return eligibility, true, nil
}

// PersonSweepCadenceDueAt reports person_contact_state's cadence due date, and
// false when the person has no contact state or the projection computed no due
// date. The brief uses it to regenerate ahead of a contact the owner owes.
func (s *Store) PersonSweepCadenceDueAt(
	ctx context.Context, personID int64, now time.Time,
) (time.Time, bool, error) {
	if personID <= 0 {
		return time.Time{}, false, errors.New(
			"person sweep cadence lookup requires a positive person id")
	}
	var state ContactState
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		state, err = s.contactStateTxContext(ctx, tx, personID, now)
		return err
	})
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read person %d contact cadence: %w", personID, err)
	}
	if state.CadenceDueAt == nil {
		return time.Time{}, false, nil
	}
	return state.CadenceDueAt.UTC(), true, nil
}

// HasPersonSweepChangesAfter reports whether the person's immutable change
// journal holds a row past a durable sequence. It is the "new activity since
// the current brief" test, evaluated against the same journal the sweep's
// cursors advance through.
func (s *Store) HasPersonSweepChangesAfter(
	ctx context.Context, personID, sequence int64,
) (bool, error) {
	if personID <= 0 {
		return false, errors.New("person sweep change lookup requires a positive person id")
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, s.Rebind(`
		SELECT EXISTS (SELECT 1 FROM person_sweep_changes
		WHERE person_id = ? AND sequence > ?)`), personID, sequence).Scan(&exists); err != nil {
		return false, fmt.Errorf("read person %d sweep change activity: %w", personID, err)
	}
	return exists, nil
}

type briefEmailCitation struct {
	ref     peoplesweep.EvidenceRef
	version string
	current bool
}

// CheckPersonSweepBriefEmails revalidates saved citations in one batch.
// Profile refusal can retire prose without changing source support.
func (s *Store) CheckPersonSweepBriefEmails(
	ctx context.Context, personID int64, version int, now time.Time, allowed bool,
) (peoplesweep.BriefEmailCheck, error) {
	var check peoplesweep.BriefEmailCheck
	citations, err := s.briefEmailCitations(ctx, personID, version, now)
	if err != nil || len(citations) == 0 {
		return check, err
	}
	pins := peoplesweep.BriefEmailPins(ctx)
	var ids []int64
	for _, item := range citations {
		check.CurrentCitesEmail = check.CurrentCitesEmail || item.current
		if len(pins[item.ref.SourceID]) > 0 {
			ids = append(ids, item.ref.MessageID)
		}
	}
	if !allowed {
		return check, nil
	}
	aligned, err := s.alignedBriefEmailKeys(ctx, personID, ids)
	if err != nil {
		return check, err
	}
	for key, item := range citations {
		if !aligned[key] {
			check.RetireCurrent = check.RetireCurrent || item.current
			check.Withdrawn = append(check.Withdrawn, personfacts.EvidenceStatusChange{
				EvidenceKey: key, SourceVersion: item.version, Reason: personfacts.EvidenceStatusScopeUnlinked,
			})
		}
	}
	return check, nil
}

// Always check the latest and preceding version. Rotate through older
// versions by UTC day so a long history never requires an unbounded scan.
func (s *Store) briefEmailCitations(
	ctx context.Context, personID int64, version int, now time.Time,
) (map[string]briefEmailCitation, error) {
	older := 0
	if version > 2 {
		older = 1 + int(now.Unix()/86400%int64(version-2))
	}
	rows, err := s.db.QueryContext(ctx, s.Rebind(`
		SELECT b.status, evidence.source_ref, evidence.evidence_key, evidence.source_version,
		       `+personBriefEvidenceSupportSQL+`
		FROM person_briefs b
		JOIN person_brief_evidence pointer ON pointer.brief_id = b.id
		JOIN person_fact_evidence evidence ON evidence.id = pointer.evidence_id
		WHERE b.person_id = ? AND b.version IN (?, ?, ?) AND evidence.source_version LIKE ?`),
		personID, version, version-1, older, briefEmailVersionFamily+"%")
	if err != nil {
		return nil, fmt.Errorf("read brief email citations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	citations := make(map[string]briefEmailCitation)
	for rows.Next() {
		var status, sourceRef, key, sourceVersion string
		var supported sql.NullBool
		if err := rows.Scan(&status, &sourceRef, &key, &sourceVersion, &supported); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(sourceVersion, briefEmailVersionPrefix) {
			return nil, errors.New("unsupported verified email evidence version")
		}
		current := status == PersonBriefStatusCurrent
		if !current && supported.Valid && !supported.Bool {
			continue
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef)
		if err != nil {
			return nil, err
		}
		citations[key] = briefEmailCitation{ref: ref, version: sourceVersion, current: current || citations[key].current}
	}
	return citations, rows.Err()
}

// Rebuild the same immutable evidence keys used at apply. Packet IDs omit
// the event and recording times, so they cannot detect date corrections.
func (s *Store) alignedBriefEmailKeys(ctx context.Context, personID int64, ids []int64) (map[string]bool, error) {
	aligned := make(map[string]bool)
	for batch := range slices.Chunk(uniquePersonSweepMessageIDs(ids), maxPersonSweepEvidenceRows) {
		items, _, err := s.hydratePersonSweepMessageSet(ctx, personID, peoplesweep.SourceConversationText, batch, 0)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.SubjectPersonID == nil {
				continue
			}
			input, err := peoplesweep.PersonFactEvidenceInput(item)
			if err != nil {
				return nil, err
			}
			key, err := personfacts.EvidenceKey(input)
			if err != nil {
				return nil, err
			}
			aligned[key] = true
		}
	}
	return aligned, nil
}

// ApplyPersonSweepBriefWithdrawal records lost support under the person
// lease. Only loss affecting the current version also retires its prose.
func (s *Store) ApplyPersonSweepBriefWithdrawal(
	ctx context.Context, lease peoplesweep.Lease, expectedVersion int, at time.Time,
	retire bool, changes []personfacts.EvidenceStatusChange,
) error {
	if expectedVersion <= 0 || at.IsZero() {
		return errors.New("retire person brief requires a version and timestamp")
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		current, err := s.lockPersonSweepWorkRowTx(ctx, tx, lease)
		if err != nil {
			return err
		}
		if !current {
			return peoplesweep.ErrLeaseLost
		}
		if len(changes) > 0 {
			if err := s.lockProfileIdentityKeyTxContext(ctx, tx, "person-fact-generation", lease.PersonID); err != nil {
				return err
			}
		}
		var briefID, generationID int64
		if retire {
			err = tx.QueryRowContext(ctx, `UPDATE person_briefs SET status = ?, superseded_at = ?
				WHERE person_id = ? AND version = ? AND status = ? RETURNING id, generation_id`,
				PersonBriefStatusSuperseded, at.UTC(), lease.PersonID, expectedVersion, PersonBriefStatusCurrent).
				Scan(&briefID, &generationID)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT id, generation_id FROM person_briefs
				WHERE person_id = ? AND version = ?`, lease.PersonID, expectedVersion).Scan(&briefID, &generationID)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("current person brief changed before event retirement")
		}
		if err != nil {
			return fmt.Errorf("retire person brief: %w", err)
		}
		if len(changes) == 0 {
			return nil
		}
		return s.recordBriefEmailSupportTx(ctx, tx, briefID, generationID, at, changes)
	})
}

// Pin changes have no journal range. Bind their status events to the brief
// version that withdrew or re-verified the citation, in the same transaction.
// Verified email is brief-only, so no profile claim needs re-resolution.
func (s *Store) recordBriefEmailSupportTx(
	ctx context.Context, tx *loggedTx, briefID, generationID int64, at time.Time, changes []personfacts.EvidenceStatusChange,
) error {
	// Only freshly aligned citations in a new version can restore support.
	if changes == nil {
		pointers, err := s.personBriefEvidence(ctx, tx, briefID)
		if err != nil {
			return err
		}
		for _, pointer := range pointers {
			if !pointer.Supported && strings.HasPrefix(pointer.sourceVersion, briefEmailVersionPrefix) {
				changes = append(changes, personfacts.EvidenceStatusChange{
					EvidenceKey: pointer.EvidenceKey, SourceVersion: pointer.sourceVersion,
					Supported: true, Reason: personfacts.EvidenceStatusScopeRelinked,
				})
			}
		}
	}
	if len(changes) == 0 {
		return nil
	}
	source, err := s.loadPersonFactGenerationByIDTx(ctx, tx, generationID)
	if err != nil {
		return err
	}
	cursor := strconv.FormatInt(briefID, 10)
	prepared, err := personfacts.PreparePersonFactGeneration(ctx, personfacts.GenerationInput{
		PersonID: source.PersonID, ResolvedAt: at.UTC(), Policy: source.Policy,
		SourceCursors: []personfacts.SourceCursor{{Lane: "brief-email", Start: cursor, End: cursor}},
		ProgramID:     peoplesweep.BriefProgramID, ProgramVersion: peoplesweep.BriefProgramVersion,
		ProgramFingerprint: peoplesweep.BriefProgramFingerprint(), CatalogFingerprint: source.CatalogFingerprint,
		Provider: peoplesweep.StatusOnlyProvider, ProviderVersion: peoplesweep.StatusOnlyProviderVersion,
		Model: peoplesweep.StatusOnlyModel, ModelVersion: peoplesweep.StatusOnlyModelVersion,
		EvidenceStatusChanges: changes,
	}, nil)
	if err != nil {
		return err
	}
	generation, _, err := s.insertPersonFactGenerationTx(ctx, tx, prepared)
	if err != nil {
		return err
	}
	return s.insertPersonFactEvidenceStatusEventsTx(ctx, tx, generation, prepared.EvidenceStatusChanges())
}
