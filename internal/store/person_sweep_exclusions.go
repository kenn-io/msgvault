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
func (s *Store) RecheckPersonSweepEvidence(ctx context.Context, lease peoplesweep.Lease, g personfacts.GenerationInput) error {
	if len(g.Claims) != 0 || len(g.EvidenceStatusChanges) != 0 || g.Provider != peoplesweep.StatusOnlyProvider {
		return errors.New("sweep evidence recheck requires an empty host generation")
	}
	if g.PersonID != lease.PersonID {
		return peoplesweep.ErrLeaseLost
	}
	stored, err := s.personSweepStoredEvidence(ctx, lease.PersonID)
	if err != nil {
		return err
	}
	byMessage := map[int64][]*personfacts.Evidence{}
	var ids []int64
	for i := range stored {
		e := &stored[i]
		if e.Input.SourceClass != personfacts.EvidenceArchive || (!e.Supported && (e.LatestStatus == nil || e.LatestStatus.Reason != personfacts.EvidenceStatusScopeUnlinked)) {
			continue
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(e.Input.SourceRef)
		if err != nil {
			return err
		}
		if ref.MessageID <= 0 {
			continue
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
		return err
	}
	var withdrawn []int64
	for _, id := range ids {
		skip, exists := blocked[id]
		if !exists {
			continue
		}
		for _, e := range byMessage[id] {
			if e.Supported == !skip {
				continue
			}
			reason := personfacts.EvidenceStatusScopeUnlinked
			if skip {
				withdrawn = append(withdrawn, e.ID)
			} else {
				alignment, err := (PersonSweepEvidenceAligner{Store: s}).Align(ctx, e.Input)
				if errors.Is(err, peoplesweep.ErrSourceTextUnavailable) {
					continue
				}
				if err != nil {
					return err
				}
				if !alignment.Accepted {
					continue
				}
				reason = personfacts.EvidenceStatusScopeRelinked
			}
			g.EvidenceStatusChanges = append(g.EvidenceStatusChanges, personfacts.EvidenceStatusChange{
				EvidenceKey: e.Key, SourceVersion: e.Input.SourceVersion, Supported: !skip, Reason: reason,
			})
		}
	}
	if len(g.EvidenceStatusChanges) == 0 {
		return nil
	}
	return s.applySweepExclusions(ctx, lease, g, withdrawn)
}

func (s *Store) applySweepExclusions(ctx context.Context, lease peoplesweep.Lease, g personfacts.GenerationInput, withdrawn []int64) error {
	return s.withConversationPolicyPublicationLogged(ctx, func(tx *loggedTx) error {
		current, err := s.lockPersonSweepWorkRowTx(ctx, tx, lease)
		if err != nil {
			return err
		}
		if !current {
			return peoplesweep.ErrLeaseLost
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
		if _, _, err := s.applyPreparedPersonFactGenerationDetailedTx(ctx, tx, prepared, nil); err != nil {
			return err
		}
		return execInChunksContext(ctx, tx, withdrawn, []any{g.PersonID},
			`UPDATE person_briefs SET status='superseded', superseded_at=`+s.dialect.Now()+`
			 WHERE status='current' AND person_id=? AND EXISTS (
			   SELECT 1 FROM person_brief_evidence be
			   WHERE be.brief_id=person_briefs.id AND be.evidence_id IN (%s))`)
	})
}
