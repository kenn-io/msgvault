package store

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

func (s *Store) prepareCardDAVConflictIntentTx(ctx context.Context, tx *loggedTx, source *CardDAVPublicationReviewSource, operation carddavrecord.MutationOperation, etag, semanticHash string) (*carddavrecord.Publication, error) {
	c := source.Conflict
	intent := carddavrecord.ConflictIntentV1{
		Version:                   1,
		PersonID:                  source.Person.ID,
		AddressBookID:             c.AddressBookID,
		Href:                      c.Href,
		Operation:                 operation,
		Body:                      c.LocalBody,
		SemanticHash:              semanticHash,
		LocalHash:                 c.LocalHash,
		EnvelopeMetadata:          c.LocalEnvelopeMetadata,
		BodySHA256:                carddavrecord.BodySHA256(c.LocalBody),
		InferenceRevision:         source.Inference.InferenceRevision,
		AuthorizationGeneration:   source.ConnectionGeneration,
		AuthorizationBookRevision: source.Book.SyncRevision,
		ConnectionGeneration:      source.ConnectionGeneration,
		BookSyncRevision:          source.Book.SyncRevision,
		MappingRevision:           source.Resource.MappingRevision + 1,
		PreviousMappingRevision:   source.Resource.MappingRevision,
		MutationRevision:          c.ReviewRevision + 1,
		RemoteETag:                etag,
		StartedAt:                 time.Now().UTC(),
	}
	encoded, err := json.Marshal(intent, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET mapping_revision=? WHERE id=?`, intent.MappingRevision, source.Resource.ID); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=?,review_revision=review_revision+1 WHERE id=?`, encoded, c.ID); err != nil {
		return nil, err
	}
	c.LocalMutationIntent = encoded
	return c.LocalMutationPublication()
}

func (s *Store) lockCardDAVConflictIntentTx(ctx context.Context, tx *loggedTx, pending carddavrecord.Publication) (*CardDAVPublicationReviewSource, *carddavrecord.Publication, error) {
	source, err := s.lockCardDAVConflictReviewTx(ctx, tx, pending.ResolutionConflictID)
	if err != nil {
		return nil, nil, err
	}
	current, err := source.Conflict.LocalMutationPublication()
	if err != nil {
		return nil, nil, err
	}
	if source.Conflict.Status != carddavrecord.ConflictUnresolved ||
		source.Person.ID != pending.PersonID ||
		current.PersonID != pending.PersonID ||
		current.AddressBookID != pending.AddressBookID ||
		current.Href != pending.Href ||
		current.MutationRevision != pending.MutationRevision ||
		source.Conflict.ReviewRevision != current.MutationRevision ||
		current.MappingRevision != pending.MappingRevision ||
		source.Resource.MappingRevision != current.MappingRevision ||
		current.ConnectionGeneration != pending.ConnectionGeneration ||
		current.BookSyncRevision != pending.BookSyncRevision ||
		current.RemoteETag != pending.RemoteETag ||
		current.LocalHash != pending.LocalHash ||
		current.OutgoingSemanticHash != pending.OutgoingSemanticHash ||
		!bytes.Equal(current.OutgoingEnvelopeMetadata, pending.OutgoingEnvelopeMetadata) ||
		current.PendingOperation != pending.PendingOperation ||
		!bytes.Equal(current.OutgoingBody, pending.OutgoingBody) {
		return nil, nil, carddavrecord.ErrStalePlan
	}
	return source, current, nil
}

// RefreshCardDAVConflictLocalIntentContext advances read-only recovery fences
// while preserving the original authorization scope for any conditional retry.
func (s *Store) RefreshCardDAVConflictLocalIntentContext(ctx context.Context, pending carddavrecord.Publication) (*carddavrecord.Publication, error) {
	var current *carddavrecord.Publication
	err := s.withCardDAVWrite(ctx, "refresh CardDAV conflict intent", nil, func(tx *loggedTx) error {
		source, p, err := s.lockCardDAVConflictIntentTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		if !carddavrecord.ReviewRevisionMatches(source.Conflict, pending.ExpectedConflictReviewRevision) {
			return carddavrecord.ErrConflictStale
		}
		var intent carddavrecord.ConflictIntentV1
		if err = json.Unmarshal(source.Conflict.LocalMutationIntent, &intent); err != nil {
			return err
		}
		intent.ConnectionGeneration, intent.BookSyncRevision = source.ConnectionGeneration, source.Book.SyncRevision
		encoded, err := json.Marshal(intent, json.Deterministic(true))
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=? WHERE id=?`, encoded, source.Conflict.ID); err != nil {
			return err
		}
		p.ConnectionGeneration, p.BookSyncRevision = source.ConnectionGeneration, source.Book.SyncRevision
		current = p
		return nil
	})
	return current, err
}

func (s *Store) ValidateCardDAVConflictCreateRetryContext(ctx context.Context, pending carddavrecord.Publication) error {
	return s.withCardDAVWrite(ctx, "validate CardDAV conflict create retry", nil, func(tx *loggedTx) error {
		source, current, err := s.lockCardDAVConflictIntentTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		var intent carddavrecord.ConflictIntentV1
		if err = json.Unmarshal(source.Conflict.LocalMutationIntent, &intent); err != nil {
			return err
		}
		// Current inference may have advanced; approval belongs to the captured
		// bytes and never advances the ordinary inference ledger here.
		if current.PendingOperation != carddavrecord.MutationCreate || !current.HasExactBodyApproval() {
			return ErrCardDAVInferenceReviewRequired
		}
		if intent.AuthorizationGeneration != source.ConnectionGeneration ||
			intent.AuthorizationBookRevision != source.Book.SyncRevision {
			return ErrCardDAVReviewStale
		}
		if !carddavrecord.BookAllowsMutation(source.Book, carddavrecord.MutationCreate) {
			return carddavrecord.ErrNoWriteTarget
		}
		return nil
	})
}

// CommitCardDAVConflictLocalIntentContext records a matching canonical GET; it
// neither sends a write nor grants approval. Use the current recovery fences
// here so a later sync does not strand an already completed remote write.
// ValidateCardDAVConflictCreateRetryContext checks the immutable authorization
// fences before any retry after canonical absence.
func (s *Store) CommitCardDAVConflictLocalIntentContext(ctx context.Context, input CardDAVCanonicalMutation) error {
	return s.withCardDAVWrite(ctx, "commit CardDAV conflict intent", nil, func(tx *loggedTx) error {
		source, current, err := s.lockCardDAVConflictIntentTx(ctx, tx, input.Publication)
		if err != nil {
			return err
		}
		if source.ConnectionGeneration != current.ConnectionGeneration || source.Book.SyncRevision != current.BookSyncRevision {
			return carddavrecord.ErrStalePlan
		}
		if !input.confirmsWrite(current) {
			return carddavrecord.ErrPublicationMismatch
		}
		// Canonical confirmation settles only captured evidence, even if inference
		// advanced after the write. It never approves that newer inference or W.
		if len(current.OutgoingEnvelopeMetadata) > 0 {
			if err = s.putCardDAVPublicationEnvelopeTx(ctx, tx, current.AddressBookID, current.PersonID, current.Href, current.OutgoingBody, current.OutgoingEnvelopeMetadata, input.Remote.RemoteBody); err != nil {
				return err
			}
		} else if err = s.putCardDAVEnvelopeTx(ctx, tx, current.AddressBookID, current.PersonID, input.Remote); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET remote_uid=NULLIF(?,''), remote_etag=?, remote_body=?, remote_semantic_hash=?, local_hash=?, mapping_status=?, governance=?, updated_at=`+s.dialect.Now()+` WHERE id=?`, input.Remote.RemoteUID, input.Remote.RemoteETag, input.Remote.RemoteBody, input.Remote.SemanticHash, current.LocalHash, carddavrecord.MappingMapped, carddavrecord.GovernanceLocal, source.Resource.ID)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=NULL WHERE id=?`, source.Conflict.ID); err != nil {
			return err
		}
		_, err = s.resolveCardDAVConflictAuditTx(ctx, tx, s.dialect, source.Conflict.ID, carddavrecord.ResolutionKeepLocal)
		return err
	})
}

// RollbackCardDAVConflictLocalIntentContext clears only the fenced rejected intent. It restores the mapping's
// preflight revision so an explicit fresh preview/approval can replace it.
func (s *Store) RollbackCardDAVConflictLocalIntentContext(ctx context.Context, pending carddavrecord.Publication) error {
	return s.withCardDAVWrite(ctx, "roll back CardDAV conflict intent", nil, func(tx *loggedTx) error {
		source, current, err := s.lockCardDAVConflictIntentTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET mapping_revision=? WHERE id=?`, current.PreviousMappingRevision, source.Resource.ID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=NULL WHERE id=?`, source.Conflict.ID)
		return err
	})
}

// ResetCardDAVConflictLocalIntentContext records a divergent canonical outcome
// under the exact intent fences, retaining historical local bytes for review.
func (s *Store) ResetCardDAVConflictLocalIntentContext(ctx context.Context, pending carddavrecord.Publication, remote carddavrecord.RemoteResource, tombstone bool) error {
	if len(remote.RemoteBody)+len(pending.OutgoingBody) > carddavrecord.MaxConflictSnapshotBytes {
		return carddavrecord.ErrConflictTooLarge
	}
	return s.withCardDAVWrite(ctx, "reset CardDAV conflict intent", nil, func(tx *loggedTx) error {
		source, current, err := s.lockCardDAVConflictIntentTx(ctx, tx, pending)
		if err != nil {
			return err
		}
		if source.ConnectionGeneration != current.ConnectionGeneration || source.Book.SyncRevision != current.BookSyncRevision {
			return carddavrecord.ErrStalePlan
		}
		if !tombstone && (remote.Href != current.Href || remote.RemoteETag == "" || len(remote.RemoteBody) == 0) {
			return carddavrecord.ErrInvalidPlan
		}
		next := current.MappingRevision + 1
		if _, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET mapping_revision=? WHERE id=?`, next, source.Resource.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE carddav_conflicts SET local_mutation_intent=NULL, mapping_revision=?, local_body=?,local_hash=?,local_inference_revision=?, remote_body=?,remote_etag=NULLIF(?,''),remote_tombstone=?, review_revision=review_revision+1, approved_local_body_sha256=NULL,approved_local_inference_revision=NULL,approved_conflict_revision=NULL,local_envelope_metadata=NULL,updated_at=`+s.dialect.Now()+` WHERE id=?`, next, current.OutgoingBody, current.LocalHash, current.ApprovedInferenceRevision, nullableCardDAVMetadata(remote.RemoteBody), remote.RemoteETag, tombstone, source.Conflict.ID); err != nil {
			return err
		}
		return s.cleanupCardDAVParticipantBindingsTx(ctx, tx)
	})
}
