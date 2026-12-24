package store

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func (s *Store) personSweepEligibleSQL(ctx context.Context) (string, []any) {
	excluded, args := s.personSweepExcludedSQL(ctx)
	return LiveMessagesWhere("m", true) + " AND " + FullMessageWhere("m") + " AND NOT (" + excluded + ")", args
}

// The caller joins messages m to sources src. Keep these exclusions separate
// from deletion and room policy, which have their own support lifecycles.
func (s *Store) personSweepExcludedSQL(ctx context.Context) (string, []any) {
	predicate := s.activityUnsentSQL() + `
		OR (COALESCE(m.draft_authored,FALSE) AND NOT ` + sentConfirmedSQL(s.dialect, "", "m", "src") + `)
		OR COALESCE(m.hidden_text_present,FALSE) OR COALESCE(m.list_id,'') <> ''`
	var matches []string
	var args []any
	for _, pattern := range peoplesweep.SweepAddressPatterns(ctx) {
		value := escapeLike(strings.TrimSuffix(pattern, "*"))
		if strings.HasSuffix(pattern, "*") {
			value += "%"
		}
		matches = append(matches, `LOWER(COALESCE(NULLIF(fr.email_address,''),fp.email_address)) LIKE ? ESCAPE '\'`)
		args = append(args, value+"@%")
	}
	if len(matches) > 0 {
		predicate += ` OR (` + emailMessagePredicate + ` AND EXISTS (
			SELECT 1 FROM message_recipients fr LEFT JOIN participants fp ON fp.id=fr.participant_id
			WHERE fr.message_id=m.id AND fr.recipient_type='from' AND (` + strings.Join(matches, " OR ") + `)))`
	}
	return predicate, args
}

// RecheckPersonSweepEvidence covers pre-upgrade citations and changes to
// message flags that do not advance the sweep journal.
func (s *Store) RecheckPersonSweepEvidence(ctx context.Context, lease peoplesweep.Lease, g personfacts.GenerationInput) (peoplesweep.ApplyMutationMetadata, error) {
	var counts peoplesweep.ApplyMutationMetadata
	stored, err := s.personSweepStoredEvidence(ctx, lease.PersonID)
	if err != nil {
		return counts, err
	}
	byMessage := map[int64][]*personfacts.Evidence{}
	var ids []int64
	for i := range stored {
		e := &stored[i]
		if e.Input.SourceClass != personfacts.EvidenceArchive {
			continue
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(e.Input.SourceRef)
		if err != nil {
			return counts, err
		}
		if _, ok := byMessage[ref.MessageID]; !ok {
			ids = append(ids, ref.MessageID)
		}
		byMessage[ref.MessageID] = append(byMessage[ref.MessageID], e)
	}
	excluded, args := s.personSweepExcludedSQL(ctx)
	blocked := map[int64]bool{}
	err = queryInChunksContext(ctx, s.db, ids, args, `SELECT m.id, (`+strings.ReplaceAll(excluded, "%", "%%")+`) FROM messages m JOIN sources src ON src.id=m.source_id WHERE m.id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		var skip bool
		if err := rows.Scan(&id, &skip); err != nil {
			return err
		}
		blocked[id] = skip
		return nil
	})
	if err != nil {
		return counts, err
	}
	var withdrawn []int64
	for _, id := range ids {
		skip, exists := blocked[id]
		if !exists {
			continue
		}
		for _, e := range byMessage[id] {
			status := e.LatestStatus
			// Room policy can mask support without recording a withdrawal.
			recorded := status == nil || status.Supported
			if skip {
				withdrawn = append(withdrawn, e.ID)
			}
			if recorded == !skip {
				continue
			}
			reason := personfacts.EvidenceStatusScopeUnlinked
			if !skip {
				switch status.Reason {
				case personfacts.EvidenceStatusScopeUnlinked:
					reason = personfacts.EvidenceStatusScopeRelinked
				case personfacts.EvidenceStatusSourceDeleted:
					// Leave a journaled reimport to its own generation.
					pending, err := s.personSweepReimportPending(ctx, g, id)
					if err != nil {
						return counts, err
					}
					if pending {
						continue
					}
					reason = personfacts.EvidenceStatusSourceReimported
				default:
					continue
				}
				alignment, err := (PersonSweepEvidenceAligner{Store: s}).Align(ctx, e.Input)
				if errors.Is(err, peoplesweep.ErrSourceTextUnavailable) {
					continue
				}
				if err != nil {
					return counts, err
				}
				if !alignment.Accepted {
					continue
				}
			}
			g.EvidenceStatusChanges = append(g.EvidenceStatusChanges, personfacts.EvidenceStatusChange{
				EvidenceKey: e.Key, SourceVersion: e.Input.SourceVersion, Supported: !skip, Reason: reason,
			})
		}
	}
	if len(g.EvidenceStatusChanges) == 0 && len(withdrawn) == 0 {
		return counts, nil
	}
	return s.applySweepExclusions(ctx, lease, g, withdrawn)
}

func (s *Store) personSweepReimportPending(ctx context.Context, g personfacts.GenerationInput, messageID int64) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS (
		SELECT 1 FROM person_sweep_changes ch JOIN person_sweep_cursors c
		  ON c.person_id = ch.person_id AND c.source_lane = ch.source_lane
		WHERE ch.person_id = ? AND ch.message_id = ? AND ch.evidence_effect = ?
		  AND c.program_fingerprint = ? AND c.catalog_fingerprint = ?
		  AND ch.sequence > c.optimistic_sequence)`), g.PersonID, messageID,
		peoplesweep.EvidenceEffectSourceReimported, g.ProgramFingerprint, g.CatalogFingerprint).Scan(&pending)
	return pending, err
}

func (s *Store) applySweepExclusions(ctx context.Context, lease peoplesweep.Lease, g personfacts.GenerationInput, withdrawn []int64) (peoplesweep.ApplyMutationMetadata, error) {
	var counts peoplesweep.ApplyMutationMetadata
	err := s.withConversationPolicyPublicationLogged(ctx, func(tx *loggedTx) error {
		current, err := s.lockPersonSweepWorkRowTx(ctx, tx, lease)
		if err != nil {
			return err
		}
		if !current {
			return peoplesweep.ErrLeaseLost
		}
		if err := s.supersedeBriefsCitingEvidenceTx(ctx, tx, g.PersonID, withdrawn); err != nil || len(g.EvidenceStatusChanges) == 0 {
			return err
		}
		if err := s.lockProfileIdentityKeyTxContext(ctx, tx, "person-fact-generation", g.PersonID); err != nil {
			return err
		}
		// A later send and withdrawal can repeat an identical set of changes.
		var latest int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM person_fact_generations WHERE person_id=?`, g.PersonID).Scan(&latest); err != nil {
			return err
		}
		cursor := strconv.FormatInt(latest, 10)
		g.SourceCursors = []personfacts.SourceCursor{{Lane: "sweep-exclusions", Start: cursor, End: cursor}}
		prepared, err := personfacts.PreparePersonFactGeneration(ctx, g, nil)
		if err != nil {
			return err
		}
		_, facts, err := s.applyPreparedPersonFactGenerationDetailedTx(ctx, tx, prepared, nil)
		if err != nil {
			return err
		}
		counts.DecisionRowsInserted = facts.decisionRowsInserted
		counts.ProjectionRowsWritten = facts.projectionRowsWritten
		return nil
	})
	return counts, err
}
