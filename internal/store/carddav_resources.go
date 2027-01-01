package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/vcard"
)

type CardDAVApplyResult struct {
	Created int
	Updated int
	Removed int
}

// Retry only the local transaction, never the network request.
func (s *Store) withCardDAVWrite(ctx context.Context, operation string, opts *sql.TxOptions, fn func(*loggedTx) error) error {
	return retryBusyWriteErr(ctx, s, operation, func() error {
		return s.withTxOptionsContext(ctx, opts, fn)
	})
}

// ApplyCardDAVSyncPlanContext applies a fully fetched network plan in one
// transaction. Both account and book fences are checked before ledger or
// person state is read, and the network client is intentionally absent from
// this API.
func (s *Store) ApplyCardDAVSyncPlanContext(
	ctx context.Context, plan carddavrecord.SyncPlan,
) (*CardDAVApplyResult, error) {
	if err := validateCardDAVSyncPlan(plan); err != nil {
		return nil, err
	}
	var result *CardDAVApplyResult
	err := s.withCardDAVWrite(ctx, "apply CardDAV sync plan", nil, func(tx *loggedTx) error {
		result = &CardDAVApplyResult{}
		var generation int64
		if err := tx.QueryRowContext(ctx, `SELECT connection_generation
			FROM carddav_accounts WHERE id = (SELECT account_id FROM carddav_address_books WHERE id = ?)`+s.dialect.SelectForUpdate(), plan.AddressBookID).Scan(&generation); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return carddavrecord.ErrStalePlan
			}
			return fmt.Errorf("lock CardDAV account sync fence: %w", err)
		}
		if generation != plan.ConnectionGeneration {
			return carddavrecord.ErrStalePlan
		}
		var book carddavrecord.AddressBook
		if err := tx.QueryRowContext(ctx, `SELECT id, account_id, canonical_url,
			is_subscribed, is_lookup_source, sync_token, sync_revision
			FROM carddav_address_books WHERE id = ?`+s.dialect.SelectForUpdate(),
			plan.AddressBookID,
		).Scan(&book.ID, &book.AccountID, &book.CanonicalURL,
			&book.IsSubscribed, &book.IsLookupSource, &book.SyncToken, &book.SyncRevision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return carddavrecord.ErrStalePlan
			}
			return fmt.Errorf("lock CardDAV address book sync fence: %w", err)
		}
		if book.SyncRevision != plan.SyncRevision ||
			(!book.IsSubscribed && !book.IsLookupSource) {
			return carddavrecord.ErrStalePlan
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}

		type preparedUpsert struct {
			input    carddavrecord.RemoteResource
			envelope *vcard.ResourceEnvelope
		}
		var prepared []preparedUpsert
		seen := make(map[string]bool, len(plan.Upserts))
		conflicts := make(map[string]carddavrecord.ConflictCapture, len(plan.Conflicts))
		for _, capture := range plan.Conflicts {
			conflicts[capture.Href] = capture
		}
		for _, input := range plan.Upserts {
			var moveHashes cardDAVHrefMoveHashes
			if input.PreviousHref != "" {
				var moveErr error
				moveHashes, moveErr = s.moveCardDAVResourceHrefTx(ctx, tx, book.ID, input)
				if moveErr != nil {
					return moveErr
				}
				if input.EquivalentLocalHash != "" && moveHashes.hasPerson {
					if input.EquivalentLocalHash != moveHashes.currentBefore {
						return carddavrecord.ErrStalePlan
					}
					input.EquivalentLocalHash = moveHashes.currentAfter
				}
			}
			seen[input.Href] = true
			capture, supplied := conflicts[input.Href]
			if supplied && input.PreviousHref != "" && moveHashes.hasPerson {
				if capture.BaseLocalHash != moveHashes.baseBefore {
					return carddavrecord.ErrStalePlan
				}
				capture.BaseLocalHash = moveHashes.baseAfter
				if capture.LocalTombstone {
					if capture.LocalHash != moveHashes.baseBefore {
						return carddavrecord.ErrStalePlan
					}
					capture.LocalHash = moveHashes.baseAfter
				} else {
					if capture.LocalHash != moveHashes.currentBefore {
						return carddavrecord.ErrStalePlan
					}
					capture.LocalHash = moveHashes.currentAfter
				}
			}
			needsConflict, rebasedEnvelope, err := s.cardDAVResourceNeedsConflictTx(ctx, tx, book.ID, input.Href,
				input.SemanticHash, input.EquivalentLocalHash, input.RemoteBody)
			if err != nil {
				return err
			}
			if supplied != needsConflict {
				return carddavrecord.ErrStalePlan
			}
			if supplied {
				if capture.AddressBookID != book.ID || capture.RemoteTombstone ||
					capture.RemoteETag != input.RemoteETag || !bytes.Equal(capture.RemoteBody, input.RemoteBody) {
					return carddavrecord.ErrInvalidPlan
				}
				conflicts[input.Href] = capture
			}
			prepared = append(prepared, preparedUpsert{input: input, envelope: rebasedEnvelope})
		}

		removed := make(map[string]bool, len(plan.RemovedHrefs))
		for _, href := range plan.RemovedHrefs {
			removed[href] = true
		}
		if plan.ReplaceAll {
			rows, err := tx.QueryContext(ctx, `SELECT href FROM carddav_resources
				WHERE address_book_id = ? ORDER BY href`, book.ID)
			if err != nil {
				return fmt.Errorf("list CardDAV snapshot tombstones: %w", err)
			}
			for rows.Next() {
				var href string
				if err := rows.Scan(&href); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan CardDAV snapshot tombstone: %w", err)
				}
				if !seen[href] && !slices.Contains(plan.SkippedHrefs, href) {
					removed[href] = true
				}
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("close CardDAV snapshot tombstones: %w", err)
			}
		}
		for href := range removed {
			capture, supplied := conflicts[href]
			needsConflict, _, err := s.cardDAVResourceNeedsConflictTx(ctx, tx, book.ID, href, "", "", nil)
			if err != nil {
				return err
			}
			if supplied != needsConflict {
				return carddavrecord.ErrStalePlan
			}
			if supplied && (capture.AddressBookID != book.ID || !capture.RemoteTombstone) {
				return carddavrecord.ErrInvalidPlan
			}
		}
		type pendingTombstone struct {
			conflict *carddavrecord.Conflict
			mapping  *carddavrecord.Resource
		}
		var pendingTombstones []pendingTombstone
		for href, capture := range conflicts {
			if !seen[href] && !removed[href] {
				return carddavrecord.ErrInvalidPlan
			}
			if capture.RemoteTombstone {
				conflict, mapping, err := s.preparePendingCardDAVConflictTombstoneFromPullTx(ctx, tx, book, generation, capture)
				if err != nil {
					return err
				}
				if conflict != nil {
					pendingTombstones = append(pendingTombstones, pendingTombstone{conflict: conflict, mapping: mapping})
					continue
				}
			}
			if _, err := s.recordCardDAVConflictTx(ctx, tx, capture, cardDAVConflictRecordOptions{
				deferParticipantCleanup:        true,
				supersedePendingIntent:         !capture.RemoteTombstone,
				preserveExistingLocalTombstone: !capture.RemoteTombstone,
			}); err != nil {
				return err
			}
		}

		var appliedIDs []int64
		holders := &cardDAVParticipantHolders{}
		for _, item := range prepared {
			if _, supplied := conflicts[item.input.Href]; supplied {
				continue
			}
			created, changed, err := s.applyCardDAVResourceTx(ctx, tx, book, item.input, plan.CompletesFullReconcile, item.envelope, cardDAVRebaseSync, holders)
			if err != nil {
				return err
			}
			if created {
				result.Created++
			} else if changed {
				result.Updated++
			}
			if created || changed {
				resource, err := carddavrecord.FindResource(ctx, tx, book.ID, item.input.Href, s.dialect.SelectForUpdate())
				if err != nil {
					return err
				}
				if resource.PersonID != nil {
					snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *resource.PersonID, resource.AddressBookID, resource.Href)
					if err != nil {
						return err
					}
					if resource.LocalHash == snapshot.Fingerprint {
						appliedIDs = append(appliedIDs, resource.ID)
					}
				}
			}
		}
		for _, pending := range pendingTombstones {
			if _, err := s.completeCardDAVConflictLocalTombstoneTx(ctx, tx, pending.conflict, pending.mapping); err != nil {
				return err
			}
			result.Removed++
		}
		for href := range removed {
			if _, supplied := conflicts[href]; supplied {
				continue
			}
			wasRemoved, err := s.removeCardDAVResourceTx(ctx, tx, book.ID, href)
			if err != nil {
				return err
			}
			if wasRemoved {
				result.Removed++
			}
		}
		if err := s.refreshCardDAVLocalHashesTx(ctx, tx, appliedIDs); err != nil {
			return err
		}

		if err := s.reconcileCardDAVParticipantBindingsTx(ctx, tx, false); err != nil {
			return err
		}

		updated, err := tx.ExecContext(ctx, `UPDATE carddav_address_books SET
			sync_token = ?, sync_revision = sync_revision + 1,
			needs_full_reconcile = CASE WHEN ? THEN FALSE ELSE needs_full_reconcile END,
			updated_at = `+s.dialect.Now()+`
			WHERE id = ? AND sync_revision = ?`,
			plan.NextSyncToken, plan.CompletesFullReconcile, book.ID, plan.SyncRevision)
		if err != nil {
			return fmt.Errorf("advance CardDAV address book sync fence: %w", err)
		}
		affected, err := updated.RowsAffected()
		if err != nil {
			return fmt.Errorf("count CardDAV address book fence update: %w", err)
		}
		if affected != 1 {
			return carddavrecord.ErrStalePlan
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func validateCardDAVSyncPlan(plan carddavrecord.SyncPlan) error {
	if plan.AddressBookID <= 0 || plan.ConnectionGeneration <= 0 || plan.SyncRevision <= 0 {
		return carddavrecord.ErrInvalidPlan
	}
	if plan.CompletesFullReconcile && !plan.ReplaceAll {
		return carddavrecord.ErrInvalidPlan
	}
	seen := make(map[string]bool, len(plan.Upserts))
	for _, resource := range plan.Upserts {
		if strings.TrimSpace(resource.Href) == "" || strings.TrimSpace(resource.RemoteETag) == "" ||
			len(resource.RemoteBody) == 0 || strings.TrimSpace(resource.SemanticHash) == "" {
			return carddavrecord.ErrInvalidPlan
		}
		if seen[resource.Href] {
			return fmt.Errorf("%w: duplicate href", carddavrecord.ErrInvalidPlan)
		}
		if resource.PreviousHref != "" && (resource.PreviousHref == resource.Href ||
			strings.TrimSpace(resource.RemoteUID) == "") {
			return carddavrecord.ErrInvalidPlan
		}
		seen[resource.Href] = true
	}
	for _, href := range plan.RemovedHrefs {
		if strings.TrimSpace(href) == "" || seen[href] {
			return fmt.Errorf("%w: contradictory removal", carddavrecord.ErrInvalidPlan)
		}
	}
	for _, href := range plan.SkippedHrefs {
		if seen[href] || slices.Contains(plan.RemovedHrefs, href) {
			return fmt.Errorf("%w: contradictory skip", carddavrecord.ErrInvalidPlan)
		}
	}
	conflicts := make(map[string]bool, len(plan.Conflicts))
	for _, capture := range plan.Conflicts {
		if err := validateCardDAVConflictCapture(capture); err != nil {
			return err
		}
		if capture.AddressBookID != plan.AddressBookID || conflicts[capture.Href] {
			return carddavrecord.ErrInvalidPlan
		}
		conflicts[capture.Href] = true
	}
	return nil
}

type cardDAVHrefMoveHashes struct {
	hasPerson     bool
	baseBefore    string
	baseAfter     string
	currentBefore string
	currentAfter  string
}

func (s *Store) moveCardDAVResourceHrefTx(
	ctx context.Context, tx *loggedTx, bookID int64, input carddavrecord.RemoteResource,
) (cardDAVHrefMoveHashes, error) {
	hashes := cardDAVHrefMoveHashes{}
	resource, err := carddavrecord.FindResource(ctx, tx, bookID, input.PreviousHref, s.dialect.SelectForUpdate())
	if err != nil || resource.RemoteUID != input.RemoteUID {
		return hashes, carddavrecord.ErrStalePlan
	}
	var pendingConflict bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM carddav_conflicts WHERE address_book_id=? AND href=? AND status='unresolved' AND local_mutation_intent IS NOT NULL)`, bookID, input.PreviousHref).Scan(&pendingConflict); err != nil {
		return hashes, err
	}
	if pendingConflict {
		return hashes, carddavrecord.ErrPublicationPending
	}
	if _, err := carddavrecord.FindResource(ctx, tx, bookID, input.Href, s.dialect.SelectForUpdate()); err == nil {
		return hashes, carddavrecord.ErrStalePlan
	} else if !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return hashes, err
	}
	var siblings []int64
	if resource.PersonID != nil {
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *resource.PersonID, resource.AddressBookID, resource.Href)
		if err != nil {
			return hashes, err
		}
		siblings, err = s.cleanCardDAVPersonResourcesTx(ctx, tx, resource.ID, *resource.PersonID)
		if err != nil {
			return hashes, err
		}
		hashes = cardDAVHrefMoveHashes{
			hasPerson: true, baseBefore: resource.LocalHash, baseAfter: resource.LocalHash,
			currentBefore: snapshot.Fingerprint, currentAfter: snapshot.Fingerprint,
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET href = ?, updated_at = `+
		s.dialect.Now()+` WHERE id = ? AND href = ?`, input.Href, resource.ID, input.PreviousHref)
	if err != nil {
		return hashes, fmt.Errorf("move CardDAV resource href: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected != 1 {
		return hashes, carddavrecord.ErrStalePlan
	}
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	if err := s.rewriteVCardSourceResourceProvenanceTx(
		ctx, tx, sourceRef, input.PreviousHref, input.Href,
	); err != nil {
		return hashes, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes SET
		source_resource_uid = ?, href = ?, revision = revision + 1,
		updated_at = `+s.dialect.Now()+`
		WHERE source_ref = ? AND source_resource_uid = ?`,
		input.Href, input.Href, sourceRef, input.PreviousHref); err != nil {
		return hashes, fmt.Errorf("move CardDAV resource envelope href: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE carddav_publications SET href = ?, updated_at = `+
		s.dialect.Now()+` WHERE address_book_id = ? AND href = ?`,
		input.Href, bookID, input.PreviousHref); err != nil {
		return hashes, fmt.Errorf("move CardDAV publication href: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE carddav_conflicts SET review_revision = review_revision + 1, approved_local_body_sha256 = NULL, approved_local_inference_revision = NULL, approved_conflict_revision = NULL, local_envelope_metadata = NULL, href = ?, updated_at = `+
		s.dialect.Now()+` WHERE address_book_id = ? AND href = ?`,
		input.Href, bookID, input.PreviousHref); err != nil {
		return hashes, fmt.Errorf("move CardDAV conflict href: %w", err)
	}
	// The snapshot uses the publication href for consent and the envelope
	// href for the stored vCard version. Both must follow the resource first.
	if resource.PersonID != nil {
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *resource.PersonID, bookID, input.Href)
		if err != nil {
			return hashes, err
		}
		hashes.currentAfter = snapshot.Fingerprint
		if hashes.currentBefore == hashes.baseBefore {
			hashes.baseAfter = snapshot.Fingerprint
			if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources
				SET local_hash = ?, updated_at = `+s.dialect.Now()+` WHERE id = ?`,
				snapshot.Fingerprint, resource.ID); err != nil {
				return hashes, fmt.Errorf("rebase moved CardDAV resource local hash: %w", err)
			}
		}
	}
	return hashes, s.refreshCardDAVLocalHashesTx(ctx, tx, siblings)
}

func (s *Store) cardDAVResourceNeedsConflictTx(
	ctx context.Context, tx *loggedTx, bookID int64, href, remoteHash, equivalentLocalHash string, remoteBody []byte,
) (bool, *vcard.ResourceEnvelope, error) {
	resource, err := carddavrecord.FindResource(ctx, tx, bookID, href, s.dialect.SelectForUpdate())
	if errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	var unresolved int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM carddav_conflicts
		WHERE address_book_id = ? AND href = ? AND status = 'unresolved'`, bookID, href).Scan(&unresolved); err != nil {
		return false, nil, fmt.Errorf("check unresolved CardDAV mapping conflict: %w", err)
	}
	if unresolved > 0 {
		return true, nil, nil
	}
	if resource.MappingStatus != carddavrecord.MappingMapped {
		return false, nil, nil
	}
	remoteChanged := remoteHash == "" || remoteHash != resource.RemoteSemanticHash
	localChanged := resource.PersonID == nil
	localHash := ""
	if resource.PersonID != nil {
		if remoteChanged {
			var revision int64
			if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`+s.dialect.SelectForUpdate(), *resource.PersonID).Scan(&revision); err != nil {
				return false, nil, err
			}
		}
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *resource.PersonID, resource.AddressBookID, resource.Href)
		if err != nil {
			return false, nil, err
		}
		localHash = snapshot.Fingerprint
		localChanged = localHash != resource.LocalHash
	}
	if localChanged && remoteChanged {
		if resource.PersonID == nil && remoteHash == "" {
			return false, nil, nil
		}
		if equivalentLocalHash != "" && localHash == equivalentLocalHash {
			return false, nil, nil
		}
	}
	if !localChanged && remoteChanged && len(remoteBody) > 0 && resource.PersonID != nil {
		published, err := s.cardDAVImportedPersonPublishedTx(ctx, tx, bookID, *resource.PersonID, resource)
		if err != nil {
			return false, nil, err
		}
		var imported bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_names WHERE `+carddavrecord.ImportedSourceFilter+`
			UNION ALL SELECT 1 FROM person_contact_points WHERE `+carddavrecord.ImportedSourceFilter+`)
			AND EXISTS (SELECT 1 FROM carddav_address_books WHERE id = ? AND is_subscribed = TRUE)`,
			*resource.PersonID, ProvenanceCardDAVImport, fmt.Sprintf("carddav:%d", bookID), href,
			*resource.PersonID, ProvenanceCardDAVImport, fmt.Sprintf("carddav:%d", bookID), href, bookID).Scan(&imported); err != nil {
			return false, nil, err
		}
		imported = imported || resource.OwnsDisplayName
		if imported && !published && resource.PersonRevisionAtBind != nil {
			userOwned, err := s.personHasUserEditedStateTx(ctx, tx, *resource.PersonID, *resource.PersonRevisionAtBind)
			if err != nil {
				return false, nil, err
			}
			imported = !userOwned
		}
		if published || imported {
			envelope, dropped, err := s.prepareCardDAVEnvelopeTx(ctx, tx, bookID, *resource.PersonID, carddavrecord.RemoteResource{Href: href, RemoteBody: remoteBody})
			if err != nil {
				return false, nil, err
			}
			if published {
				publicationEnvelope := envelope
				publicationEnvelope.RenderMetadata.RenderRequired = true
				if _, err := publicationEnvelope.PrepareCanonicalRender(); err != nil {
					return true, nil, nil //nolint:nilerr // Unpublishable remote cards require conflict review.
				}
			}
			if published && !resource.OwnsDisplayName {
				exposed, err := s.cardDAVPublishedNameRemovalExposesLabelTx(ctx, tx, bookID, *resource.PersonID, href, envelope)
				if err != nil || exposed {
					return exposed, nil, err
				}
			}
			unsafe, err := s.cardDAVRebaseDisplacesOwnerTx(ctx, tx, bookID, *resource.PersonID, href, envelope, dropped)
			if err != nil || unsafe {
				return unsafe, nil, err
			}
			if imported || published {
				return false, &envelope, nil
			}
		}
	}
	return localChanged && remoteChanged, nil, nil
}

// CardDAVRemoteUpdateNeedsConflictContext shares the pull decision with transaction revalidation.
func (s *Store) CardDAVRemoteUpdateNeedsConflictContext(ctx context.Context, bookID int64, href string, input carddavrecord.RemoteResource) (bool, error) {
	var needed bool
	err := s.withCardDAVWrite(ctx, "check CardDAV remote update conflict", nil, func(tx *loggedTx) error {
		// Match participant reconciliation's identity-first order before this
		// preflight locks a CardDAV resource or its person.
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var err error
		needed, _, err = s.cardDAVResourceNeedsConflictTx(ctx, tx, bookID, href, input.SemanticHash, input.EquivalentLocalHash, input.RemoteBody)
		return err
	})
	return needed, err
}

const cardDAVImportedRowFilter = carddavrecord.ImportedSourceFilter + ` AND active_until IS NULL AND superseded_at IS NULL`

func (s *Store) cardDAVRebaseDisplacesOwnerTx(ctx context.Context, tx *loggedTx, bookID, personID int64, href string, incoming vcard.ResourceEnvelope, dropped []vcard.NativeMapping) (bool, error) {
	for _, mapping := range dropped {
		// Removing a published observation does not overwrite the underlying
		// participant or a curated profile field.
		if mapping.Table == "participants" {
			continue
		}
		// A remote-only deletion does not displace local chat evidence.
		if mapping.Table == "participant_contact_observations" {
			continue
		}
		// A generated scalar FN can be accepted from the address book. Typed
		// profile names and every other local owner remain protected below.
		if cardDAVScalarFullNameMapping(mapping, fmt.Sprintf("carddav:%d", bookID), personID) {
			continue
		}
		if mapping.Table != personNamesTableName && mapping.Table != personmerge.PersonContactPointsTableName {
			return true, nil
		}
		var replaceable bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+mapping.Table+`
			WHERE id = ? AND `+cardDAVImportedRowFilter+`)`, mapping.RowID, personID, ProvenanceCardDAVImport,
			fmt.Sprintf("carddav:%d", bookID), href).Scan(&replaceable); err != nil {
			return false, err
		}
		if !replaceable {
			var inactive bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+mapping.Table+`
				WHERE id = ? AND person_id = ? AND (active_until IS NOT NULL OR superseded_at IS NOT NULL))`, mapping.RowID, personID).Scan(&inactive); err != nil {
				return false, err
			}
			if !inactive {
				return true, nil
			}
		}
	}
	for _, mapping := range incoming.NativeMappings {
		if mapping.Table != personmerge.PersonContactPointsTableName && (mapping.Table != personNamesTableName || mapping.Field != "formatted") {
			continue
		}
		var protectedInactive bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+mapping.Table+` WHERE id = ? AND person_id = ?
			AND (active_until IS NOT NULL OR superseded_at IS NOT NULL)
			AND NOT (source = ? AND COALESCE(source_ref, '') = ? AND COALESCE(source_resource_uid, '') = ?))`,
			mapping.RowID, personID, ProvenanceCardDAVImport, fmt.Sprintf("carddav:%d", bookID), href).Scan(&protectedInactive); err != nil {
			return false, err
		}
		if protectedInactive {
			return true, nil
		}
	}
	return false, nil
}

// cardDAVFullNameRemovalExposesLabelTx reports a remote edit that removes or
// blanks every usable FN of a card when publication would then upload the
// local display label in its place. Who owned the removed FN does not matter:
// a label-owned FN, this card's imported name, an unadopted legacy seed, and a
// remote-matched card's own FN all leave the label as the fallback.
func (s *Store) cardDAVFullNameRemovalExposesLabelTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, href string,
	previous, incoming vcard.ResourceEnvelope,
) (bool, error) {
	had, err := cardDAVHasUsableFullName(previous)
	if err != nil || !had {
		return false, err
	}
	usable, err := cardDAVHasUsableFullName(incoming)
	if err != nil || usable {
		return false, err
	}
	return s.cardDAVLabelRendersFullNameTx(ctx, tx, personID, fmt.Sprintf("carddav:%d", bookID), href)
}

// cardDAVPublishedNameRemovalExposesLabelTx compares an incoming card with
// the stored one for cardDAVFullNameRemovalExposesLabelTx.
func (s *Store) cardDAVPublishedNameRemovalExposesLabelTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, href string, incoming vcard.ResourceEnvelope,
) (bool, error) {
	stored, err := s.findVCardResourceEnvelopeTx(ctx, tx, fmt.Sprintf("carddav:%d", bookID), href)
	if errors.Is(err, ErrVCardResourceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load stored CardDAV envelope for FN removal: %w", err)
	}
	return s.cardDAVFullNameRemovalExposesLabelTx(ctx, tx, bookID, personID, href, stored.ResourceEnvelope, incoming)
}

// cardDAVLabelRendersFullNameTx reports whether publication would render FN
// from the display label once this card's imported names are gone. It follows
// the projector: an active formatted name with text, or a structured name with
// a component, supplies FN before the label does. A row that holds only its
// original value renders nothing, so it does not hide the label.
func (s *Store) cardDAVLabelRendersFullNameTx(
	ctx context.Context, tx *loggedTx, personID int64, sourceRef, href string,
) (bool, error) {
	var displayName sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE id = ?`, personID).Scan(&displayName); err != nil {
		return false, fmt.Errorf("load display label for CardDAV FN removal: %w", err)
	}
	if strings.TrimSpace(displayName.String) == "" {
		return false, nil
	}
	names, err := s.listPersonNamesTx(ctx, tx, personID, true)
	if err != nil {
		return false, fmt.Errorf("list names for CardDAV FN removal: %w", err)
	}
	for _, name := range names {
		source := name.Envelope
		if source.Source == ProvenanceCardDAVImport && source.SourceRef != nil && *source.SourceRef == sourceRef &&
			source.SourceResourceUID != nil && *source.SourceResourceUID == href {
			continue
		}
		if personNameRendersFullName(name) {
			return false, nil
		}
	}
	return true, nil
}

func personNameRendersFullName(name PersonName) bool {
	var components []*string
	switch name.NameKind {
	case PersonNameFormatted:
		components = []*string{name.Formatted}
	case PersonNameStructured:
		components = []*string{
			name.HonorificPrefixes, name.GivenName, name.AdditionalNames, name.FamilyName,
			name.SecondarySurname, name.Generation, name.HonorificSuffixes,
		}
	case PersonNameNickname, PersonNamePhonetic, PersonNameSort:
		return false
	}
	for _, component := range components {
		if component != nil && strings.TrimSpace(*component) != "" {
			return true
		}
	}
	return false
}

func cardDAVScalarFullNameMapping(mapping vcard.NativeMapping, sourceRef string, personID int64) bool {
	return mapping.SourceRef == sourceRef && mapping.Table == "persons" &&
		mapping.RowID == personID && mapping.Field == "display_name" &&
		strings.EqualFold(mapping.Identity.OriginalName, "FN")
}

func (s *Store) cardDAVImportedPersonPublishedTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, resource *carddavrecord.Resource,
) (bool, error) {
	publication, err := carddavrecord.GetPublication(ctx, tx, personID, "")
	if errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load CardDAV publication for imported projection: %w", err)
	}
	return publication.Desired && publication.AddressBookID == bookID && publication.Href == resource.Href && publication.PendingOperation == "", nil
}

// Only carry forward baselines that matched before the profile changed.
func (s *Store) cleanCardDAVResourcesTx(ctx context.Context, tx *loggedTx, excludeID int64, personIDs ...int64) ([]int64, error) {
	var ids []int64
	for _, personID := range personIDs {
		clean, err := s.cleanCardDAVPersonResourcesTx(ctx, tx, excludeID, personID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, clean...)
	}
	return ids, nil
}

func (s *Store) cleanCardDAVPersonResourcesTx(ctx context.Context, tx *loggedTx, excludeID, personID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.local_hash, r.address_book_id, r.href FROM carddav_resources r
			WHERE r.person_id = ? AND r.id <> ?
			AND NOT EXISTS (SELECT 1 FROM carddav_conflicts c WHERE c.address_book_id = r.address_book_id AND c.href = r.href AND c.status = 'unresolved')
			AND NOT EXISTS (SELECT 1 FROM carddav_publications p WHERE p.person_id = r.person_id AND p.href = r.href AND p.address_book_id = r.address_book_id AND (? OR p.pending_operation IS NOT NULL))`,
		personID, excludeID, excludeID == 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type candidate struct {
		id, bookID int64
		hash, href string
	}
	var candidates []candidate
	for rows.Next() {
		var card candidate
		if err := rows.Scan(&card.id, &card.hash, &card.bookID, &card.href); err != nil {
			return nil, err
		}
		candidates = append(candidates, card)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var ids []int64
	for _, card := range candidates {
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, personID, card.bookID, card.href)
		if err != nil {
			return nil, err
		}
		if card.hash == snapshot.Fingerprint {
			ids = append(ids, card.id)
		}
	}
	return ids, nil
}

func (s *Store) refreshCardDAVLocalHashesTx(ctx context.Context, tx *loggedTx, ids []int64) error {
	for _, id := range ids {
		var personID sql.NullInt64
		var bookID int64
		var href string
		if err := tx.QueryRowContext(ctx, `SELECT person_id, address_book_id, href FROM carddav_resources WHERE id = ?`, id).
			Scan(&personID, &bookID, &href); err != nil {
			return err
		}
		if !personID.Valid {
			continue
		}
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, personID.Int64, bookID, href)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET local_hash = ? WHERE id = ?`, snapshot.Fingerprint, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) applyCardDAVResourceTx(
	ctx context.Context, tx *loggedTx, book carddavrecord.AddressBook,
	input carddavrecord.RemoteResource, reconcileBinding bool, rebasedEnvelope *vcard.ResourceEnvelope,
	mode cardDAVRebaseMode, holders *cardDAVParticipantHolders,
) (bool, bool, error) {
	current, err := carddavrecord.FindResource(ctx, tx, book.ID, input.Href, s.dialect.SelectForUpdate())
	created := errors.Is(err, carddavrecord.ErrResourceNotFound)
	if err != nil && !created {
		return false, false, err
	}
	unchangedRemote := !created && current.RemoteETag == input.RemoteETag &&
		bytes.Equal(current.RemoteBody, input.RemoteBody)
	bindingNeedsReconcile := !created && (current.MappingStatus == carddavrecord.MappingUnbound ||
		current.MappingStatus == carddavrecord.MappingAmbiguous)
	if mode != cardDAVRebaseAcceptRemote && unchangedRemote && (!reconcileBinding || !bindingNeedsReconcile) {
		return false, false, nil
	}

	var personID *int64
	personRevision := (*int64)(nil)
	status := carddavrecord.MappingUnbound
	governance := carddavrecord.GovernanceNone
	var ambiguous []cardDAVPersonMatch
	projectionRebased := false
	remoteOwnsDisplay := false
	ownsDisplayName := false
	preserveLocalTombstone := !created && current.MappingStatus == carddavrecord.MappingMapped &&
		current.PersonID == nil && current.RemoteSemanticHash == input.SemanticHash
	if preserveLocalTombstone {
		status, governance = current.MappingStatus, current.Governance
	} else if !created && current.PersonID != nil {
		personID = current.PersonID
		personRevision = current.PersonRevisionAtBind
		ownsDisplayName = current.OwnsDisplayName
		status, governance = current.MappingStatus, current.Governance
	} else {
		resourceID := int64(0)
		if !created {
			resourceID = current.ID
		}
		personID, ambiguous, err = s.resolveCardDAVPersonTx(ctx, tx, resourceID, input, holders)
		if err != nil {
			return false, false, err
		}
		switch {
		case personID != nil:
			status, governance = carddavrecord.MappingMapped, carddavrecord.GovernanceLocal
			if book.IsSubscribed {
				envelope, adopted, err := s.adoptCardDAVNameForUnnamedPersonTx(ctx, tx, book.ID, *personID, input)
				if err != nil {
					return false, false, err
				}
				if adopted {
					rebasedEnvelope, ownsDisplayName = &envelope, true
				}
			}
		case len(ambiguous) > 0:
			status, governance = carddavrecord.MappingAmbiguous, carddavrecord.GovernanceNone
		case book.IsSubscribed:
			personID, personRevision, rebasedEnvelope, err = s.createCardDAVImportedPersonTx(ctx, tx, book.ID, resourceID, input)
			if err != nil {
				return false, false, err
			}
			status, governance = carddavrecord.MappingMapped, carddavrecord.GovernanceRemote
			ownsDisplayName = true
		}
	}
	var siblings []int64
	semanticRemoteChanged := !created && current.RemoteSemanticHash != input.SemanticHash
	if !created && (semanticRemoteChanged || rebasedEnvelope != nil) && current.MappingStatus == carddavrecord.MappingMapped && current.PersonID != nil {
		shouldRebase := rebasedEnvelope != nil
		if current.Governance == carddavrecord.GovernanceRemote && current.PersonRevisionAtBind != nil {
			hasUserOwnedState, err := s.personHasUserEditedStateTx(ctx, tx, *personID, *current.PersonRevisionAtBind)
			if err != nil {
				return false, false, err
			}
			shouldRebase = shouldRebase || !hasUserOwnedState
		}
		if shouldRebase {
			siblings, err = s.cleanCardDAVResourcesTx(ctx, tx, current.ID, *personID)
			if err != nil {
				return false, false, err
			}
			if rebasedEnvelope == nil {
				envelope, _, err := s.prepareCardDAVEnvelopeTx(ctx, tx, book.ID, *personID, input)
				if err != nil {
					return false, false, err
				}
				rebasedEnvelope = &envelope
			}
			remoteOwnsDisplay, err = s.rebaseCardDAVImportedProjectionTx(ctx, tx, book.ID, *personID, input, current, rebasedEnvelope, mode)
			if err != nil {
				return false, false, err
			}
			projectionRebased = true
		}
	}
	if personID != nil && personRevision == nil {
		var revision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`, *personID).Scan(&revision); err != nil {
			return false, false, fmt.Errorf("load CardDAV-bound person revision: %w", err)
		}
		personRevision = &revision
	}
	localHash := input.SemanticHash
	if !created {
		localHash = current.LocalHash
	}
	if personID != nil {
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, *personID, book.ID, input.Href)
		if err != nil {
			return false, false, fmt.Errorf("hash CardDAV-bound local person: %w", err)
		}
		if created || current.PersonID == nil || projectionRebased || snapshot.Fingerprint == input.EquivalentLocalHash || snapshot.Fingerprint == current.LocalHash {
			localHash = snapshot.Fingerprint
		}
	}

	var resourceID int64
	if created {
		err = tx.QueryRowContext(ctx, `INSERT INTO carddav_resources (
			address_book_id, href, remote_uid, remote_etag, remote_body,
			remote_semantic_hash, local_hash, mapping_status, mapping_revision,
			governance, person_id, person_revision_at_bind, owns_display_name
		) VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, 1, ?, ?, ?, ?) RETURNING id`,
			book.ID, input.Href, input.RemoteUID, input.RemoteETag, input.RemoteBody,
			input.SemanticHash, localHash, status, governance,
			nullableVCardInt64(personID), nullableVCardInt64(personRevision), ownsDisplayName,
		).Scan(&resourceID)
	} else {
		resourceID = current.ID
		_, err = tx.ExecContext(ctx, `UPDATE carddav_resources SET
			remote_uid = NULLIF(?, ''), remote_etag = ?, remote_body = ?,
			remote_semantic_hash = ?, local_hash = ?, mapping_status = ?,
			mapping_revision = mapping_revision + 1, governance = ?, person_id = ?,
			person_revision_at_bind = ?, owns_display_name = ?, updated_at = `+s.dialect.Now()+`
			WHERE id = ?`, input.RemoteUID, input.RemoteETag, input.RemoteBody,
			input.SemanticHash, localHash, status, governance,
			nullableVCardInt64(personID), nullableVCardInt64(personRevision), ownsDisplayName, resourceID)
	}
	if err != nil {
		return false, false, fmt.Errorf("save CardDAV resource ledger: %w", err)
	}
	sourceRef := fmt.Sprintf("carddav:%d", book.ID)
	if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
		WHERE source = ? AND source_ref = ?
		  AND state IN (?, ?)
		  AND decided_at IS NULL
		  AND ((left_kind = ? AND left_id = ?)
		    OR (right_kind = ? AND right_id = ?))`,
		ProvenanceCardDAVImport, sourceRef,
		IdentityMatchStateCandidate, IdentityMatchStateConflict,
		IdentityMatchCardDAVResource, resourceID,
		IdentityMatchCardDAVResource, resourceID,
	); err != nil {
		return false, false, fmt.Errorf("reconcile CardDAV identity candidates: %w", err)
	}
	if personID != nil {
		converged := false
		if rebasedEnvelope == nil && !created && localHash == input.EquivalentLocalHash {
			converged, err = s.putConvergedCardDAVPublicationEnvelopeTx(ctx, tx, book.ID, *personID, current, input)
			if err != nil {
				return false, false, err
			}
		}
		switch {
		case converged:
		case rebasedEnvelope != nil:
			err = s.putCardDAVPreparedEnvelopeTx(ctx, tx, book.ID, *personID, input.Href, *rebasedEnvelope)
		default:
			err = s.putCardDAVEnvelopeTx(ctx, tx, book.ID, *personID, input)
		}
		if err != nil {
			return false, false, err
		}
	}
	if projectionRebased && current.Governance == carddavrecord.GovernanceRemote {
		if err := s.refreshCardDAVImportedPersonBindBaselineTx(
			ctx, tx, resourceID, *personID, remoteOwnsDisplay,
		); err != nil {
			return false, false, err
		}
	}
	for _, match := range ambiguous {
		normalized := match.NormalizedValue
		_, _, err := s.upsertIdentityMatchCandidateTx(ctx, tx, IdentityMatchCandidateInput{
			LeftKind: IdentityMatchCardDAVResource, LeftID: resourceID,
			RightKind: IdentityMatchPerson, RightID: match.PersonID,
			Basis: match.Basis, NormalizedValue: &normalized,
			State: IdentityMatchStateConflict, Source: ProvenanceCardDAVImport,
			SourceRef: &sourceRef,
		}, IdentityMatchCardDAVResource, resourceID, IdentityMatchPerson,
			match.PersonID, nil, false)
		if err != nil {
			return false, false, err
		}
	}
	return created, true, s.refreshCardDAVLocalHashesTx(ctx, tx, siblings)
}

// acceptCardDAVIdentityMatchCandidateContext records the explicit review
// decision and binds the resource to the chosen person in one transaction.
// Competing generated candidates are rejected as part of the same decision;
// subsequent reconciliation preserves every accepted or rejected row.
func (s *Store) acceptCardDAVIdentityMatchCandidateContext(
	ctx context.Context, candidateID int64, decidedBy string, notes *string,
) (*IdentityMatchCandidate, int64, error) {
	return s.acceptCardDAVIdentityMatchCandidateReviewedContext(
		ctx, candidateID, decidedBy, notes, nil)
}

func (s *Store) acceptCardDAVIdentityMatchCandidateReviewedContext(
	ctx context.Context, candidateID int64, decidedBy string, notes *string, reviewToken *string,
) (*IdentityMatchCandidate, int64, error) {
	if decidedBy != string(ProvenanceUser) {
		return nil, 0, ErrIdentityMatchNotAcceptable
	}
	var accepted *IdentityMatchCandidate
	err := s.withCardDAVWrite(ctx, "accept CardDAV identity match", nil, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		candidate, err := getIdentityMatchCandidateTx(ctx, tx, candidateID)
		if err != nil {
			return err
		}
		if candidate.LeftKind != IdentityMatchCardDAVResource ||
			candidate.RightKind != IdentityMatchPerson {
			return ErrIdentityMatchEndpointUnsupported
		}
		if reviewToken != nil {
			actual, fingerprintErr := identityMatchFingerprintContext(ctx, tx, candidate, true)
			if fingerprintErr != nil {
				return fingerprintErr
			}
			if actual != *reviewToken {
				if candidate.State == IdentityMatchStateAccepted && candidate.DecidedBy != nil &&
					*candidate.DecidedBy == string(ProvenanceUser) {
					matches, receiptErr := identityMatchReviewReceiptMatchesTxContext(
						ctx, tx, candidate, IdentityMatchStateAccepted, *reviewToken)
					if receiptErr != nil {
						return receiptErr
					}
					if matches {
						accepted = candidate
						return nil
					}
				}
				return ErrIdentityMatchReviewStale
			}
			if candidate.State == IdentityMatchStateAccepted && candidate.DecidedBy != nil &&
				*candidate.DecidedBy == string(ProvenanceUser) {
				accepted = candidate
				return nil
			}
		}
		resource, err := carddavrecord.ScanResource(tx.QueryRowContext(ctx,
			carddavrecord.ResourceSelect+` WHERE id = ?`+s.dialect.SelectForUpdate(),
			candidate.LeftID,
		))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrIdentityMatchEndpointNotFound
		}
		if err != nil {
			return fmt.Errorf("lock CardDAV candidate resource: %w", err)
		}
		if resource.PersonID != nil && *resource.PersonID != candidate.RightID {
			return ErrIdentityMatchAlreadyApplied
		}
		if resource.PersonID == nil {
			current, err := cardDAVCandidateEvidenceCurrentTx(ctx, tx, resource, candidate)
			if err != nil {
				return err
			}
			if !current {
				return ErrIdentityMatchReviewStale
			}
		}
		var personRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`+
			s.dialect.SelectForUpdate(), candidate.RightID).Scan(&personRevision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrIdentityMatchEndpointNotFound
			}
			return fmt.Errorf("lock CardDAV candidate person: %w", err)
		}
		var adoptedEnvelope vcard.ResourceEnvelope
		adopted := false
		if resource.PersonID == nil {
			adoptedEnvelope, adopted, err = s.adoptCardDAVNameOnAcceptTx(ctx, tx, resource, candidate.RightID)
			if err != nil {
				return err
			}
			if adopted {
				if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`,
					candidate.RightID).Scan(&personRevision); err != nil {
					return fmt.Errorf("reload CardDAV candidate person revision: %w", err)
				}
			}
		}
		snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, candidate.RightID, resource.AddressBookID, resource.Href)
		if err != nil {
			return fmt.Errorf("hash accepted CardDAV candidate person: %w", err)
		}
		if resource.PersonID == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
				mapping_status = ?, mapping_revision = mapping_revision + 1,
				governance = ?, person_id = ?, person_revision_at_bind = ?, owns_display_name = ?,
				local_hash = ?, updated_at = `+s.dialect.Now()+` WHERE id = ?`,
				carddavrecord.MappingMapped, carddavrecord.GovernanceLocal, candidate.RightID,
				personRevision, adopted, snapshot.Fingerprint, resource.ID,
			); err != nil {
				return fmt.Errorf("bind accepted CardDAV identity candidate: %w", err)
			}
			if adopted {
				err = s.putCardDAVPreparedEnvelopeTx(ctx, tx, resource.AddressBookID,
					candidate.RightID, resource.Href, adoptedEnvelope)
			} else {
				err = s.putCardDAVEnvelopeTx(ctx, tx, resource.AddressBookID,
					candidate.RightID, carddavrecord.RemoteResource{
						Href: resource.Href, RemoteBody: resource.RemoteBody,
					})
			}
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE identity_match_candidates SET
			state = ?, decided_by = ?, decided_at = `+s.dialect.Now()+`, notes = ?,
			pre_conflict_state = NULL, application_pending = FALSE,
			updated_at = `+s.dialect.Now()+` WHERE id = ?`,
			IdentityMatchStateAccepted, decidedBy, stringValue(notes), candidate.ID,
		); err != nil {
			return fmt.Errorf("accept CardDAV identity candidate: %w", err)
		}
		peerNote := "another CardDAV identity candidate was accepted"
		if _, err := tx.ExecContext(ctx, `UPDATE identity_match_candidates SET
			state = ?, decided_by = ?, decided_at = `+s.dialect.Now()+`, notes = ?,
			pre_conflict_state = NULL, application_pending = FALSE,
			updated_at = `+s.dialect.Now()+`
			WHERE id <> ? AND source = ? AND state IN (?, ?)
			  AND left_kind = ? AND left_id = ? AND right_kind = ?`,
			IdentityMatchStateRejected, decidedBy, peerNote, candidate.ID,
			ProvenanceCardDAVImport, IdentityMatchStateCandidate,
			IdentityMatchStateConflict, IdentityMatchCardDAVResource,
			resource.ID, IdentityMatchPerson,
		); err != nil {
			return fmt.Errorf("reject competing CardDAV identity candidates: %w", err)
		}
		if reviewToken != nil {
			if err := recordIdentityMatchReviewReceiptTxContext(
				ctx, tx, candidate.ID, IdentityMatchStateAccepted, *reviewToken); err != nil {
				return err
			}
		}
		if err := s.cleanupCardDAVParticipantBindingsTx(ctx, tx); err != nil {
			return err
		}
		accepted, err = getIdentityMatchCandidateTx(ctx, tx, candidate.ID)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	revision, err := dbcore.IdentityRevision(ctx, s.db)
	if err != nil {
		return nil, 0, err
	}
	return accepted, revision, nil
}

type cardDAVPersonMatch struct {
	PersonID        int64
	Basis           IdentityMatchBasis
	NormalizedValue string
}

func (s *Store) resolveCardDAVPersonTx(
	ctx context.Context, tx *loggedTx, resourceID int64, input carddavrecord.RemoteResource,
	holders *cardDAVParticipantHolders,
) (*int64, []cardDAVPersonMatch, error) {
	rejected := map[int64]struct{}{}
	if resourceID != 0 {
		rows, err := tx.QueryContext(ctx, `SELECT right_id, state FROM identity_match_candidates
			WHERE left_kind = ? AND left_id = ? AND right_kind = ?
			  AND state IN (?, ?) ORDER BY right_id`,
			IdentityMatchCardDAVResource, resourceID, IdentityMatchPerson,
			IdentityMatchStateAccepted, IdentityMatchStateRejected)
		if err != nil {
			return nil, nil, fmt.Errorf("load reviewed CardDAV identity candidates: %w", err)
		}
		var accepted []int64
		for rows.Next() {
			var personID int64
			var state IdentityMatchState
			if err := rows.Scan(&personID, &state); err != nil {
				_ = rows.Close()
				return nil, nil, fmt.Errorf("scan reviewed CardDAV identity candidate: %w", err)
			}
			if state == IdentityMatchStateAccepted {
				accepted = append(accepted, personID)
			} else {
				rejected[personID] = struct{}{}
			}
		}
		if err := rows.Close(); err != nil {
			return nil, nil, fmt.Errorf("close reviewed CardDAV identity candidates: %w", err)
		}
		if len(accepted) > 1 {
			return nil, nil, errors.New("CardDAV resource has multiple accepted identity candidates")
		}
		if len(accepted) == 1 {
			return &accepted[0], nil, nil
		}
	}
	if uid := strings.TrimSpace(input.RemoteUID); uid != "" {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM persons WHERE vcard_uid = ?`, uid).Scan(&id)
		if err == nil {
			if _, wasRejected := rejected[id]; !wasRejected {
				return &id, nil, nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("match CardDAV canonical UID: %w", err)
		}
		var surviving sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT surviving_person_id
			FROM person_uid_aliases WHERE retired_uid = ?`, uid).Scan(&surviving)
		if err == nil && surviving.Valid {
			id = surviving.Int64
			if _, wasRejected := rejected[id]; !wasRejected {
				return &id, nil, nil
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("match CardDAV retired UID: %w", err)
		}
	}

	matches := map[int64]cardDAVPersonMatch{}
	for _, candidate := range []struct {
		kind   ContactAddressKind
		basis  IdentityMatchBasis
		values []string
	}{{ContactAddressEmail, IdentityMatchEmail, input.Emails},
		{ContactAddressPhone, IdentityMatchPhone, input.Phones}} {
		for _, raw := range candidate.values {
			value := raw
			if candidate.kind == ContactAddressPhone {
				value = vcard.TelephoneNumber(raw)
			}
			normalized, err := NormalizeServiceValue(nil, candidate.kind, value)
			if err != nil {
				continue
			}
			// An address shared by two cards does not establish that they are one person.
			rows, err := tx.QueryContext(ctx, `SELECT person_id, uri FROM person_contact_points
				WHERE address_kind = ? AND service_id IS NULL
				  AND normalized_value = ? AND active_until IS NULL AND superseded_at IS NULL
				  AND NOT EXISTS (SELECT 1 FROM carddav_resources existing
				    WHERE existing.person_id = person_contact_points.person_id AND existing.id <> ?
				    AND (existing.remote_uid IS NULL OR existing.remote_uid <> ? OR ? = ''))
				ORDER BY person_id`, candidate.kind, normalized, resourceID, input.RemoteUID, input.RemoteUID)
			if err != nil {
				return nil, nil, fmt.Errorf("match CardDAV contact point: %w", err)
			}
			for rows.Next() {
				var personID int64
				var uri sql.NullString
				if err := rows.Scan(&personID, &uri); err != nil {
					_ = rows.Close()
					return nil, nil, fmt.Errorf("scan CardDAV contact match: %w", err)
				}
				if candidate.kind == ContactAddressPhone {
					if !slices.Equal(vcard.TelephoneParameters(raw), vcard.TelephoneParameters(uri.String)) {
						continue
					}
				}
				if _, wasRejected := rejected[personID]; !wasRejected {
					matches[personID] = cardDAVPersonMatch{PersonID: personID, Basis: candidate.basis, NormalizedValue: normalized}
				}
			}
			if err := rows.Close(); err != nil {
				return nil, nil, fmt.Errorf("close CardDAV contact matches: %w", err)
			}
			// People promoted from archived history hold their addresses as
			// participant identities, not curated contact points.
			address, ok := cardDAVParticipantAddressValue(candidate.kind, raw)
			if !ok {
				continue
			}
			people, err := holders.peopleTx(ctx, tx, address, resourceID, input.RemoteUID)
			if err != nil {
				return nil, nil, err
			}
			for _, personID := range people {
				if _, wasRejected := rejected[personID]; wasRejected {
					continue
				}
				if _, found := matches[personID]; !found {
					matches[personID] = cardDAVPersonMatch{PersonID: personID, Basis: candidate.basis, NormalizedValue: address.value}
				}
			}
		}
	}
	if len(matches) == 1 {
		for id := range matches {
			return &id, nil, nil
		}
	}
	ambiguous := make([]cardDAVPersonMatch, 0, len(matches))
	for _, match := range matches {
		ambiguous = append(ambiguous, match)
	}
	slices.SortFunc(ambiguous, func(left, right cardDAVPersonMatch) int {
		return int(left.PersonID - right.PersonID)
	})
	return nil, ambiguous, nil
}

// adoptCardDAVNameForUnnamedPersonTx gives an existing person with no display
// name the card's name and contact details, such as a person promoted from
// archived history that a subscribed card now matches. The imported rows are
// tracked to the card and the resource owns the display name, so a local rename
// takes precedence. Reports false when the person already has a name, the card
// has none, or the person holds no user-owned state: imported rows on an
// otherwise empty profile would let removing the card delete it as an
// untouched imported person.
func (s *Store) adoptCardDAVNameForUnnamedPersonTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, input carddavrecord.RemoteResource,
) (vcard.ResourceEnvelope, bool, error) {
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" {
		return vcard.ResourceEnvelope{}, false, nil
	}
	var revision int64
	var named bool
	if err := tx.QueryRowContext(ctx, `SELECT revision, display_name IS NOT NULL FROM persons WHERE id = ?`,
		personID).Scan(&revision, &named); err != nil {
		return vcard.ResourceEnvelope{}, false, fmt.Errorf("load person for CardDAV name adoption: %w", err)
	}
	if named {
		return vcard.ResourceEnvelope{}, false, nil
	}
	userOwned, err := s.personHasUserOwnedStateTx(ctx, tx, personID, revision)
	if err != nil || !userOwned {
		return vcard.ResourceEnvelope{}, false, err
	}
	inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, personID)
	if err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE persons SET display_name = ?, display_name_source_name_id = NULL
		WHERE id = ? AND display_name IS NULL`, displayName, personID)
	if err != nil {
		return vcard.ResourceEnvelope{}, false, fmt.Errorf("adopt CardDAV display name: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return vcard.ResourceEnvelope{}, false, fmt.Errorf("count adopted CardDAV display name: %w", err)
	}
	if affected == 0 {
		return vcard.ResourceEnvelope{}, false, nil
	}
	if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	incoming, _, err := s.prepareCardDAVEnvelopeTx(ctx, tx, bookID, personID, input)
	if err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	if err := s.addCardDAVImportedProjectionTx(ctx, tx, bookID, personID, input, &incoming, nil); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	if err := s.bumpDisplayNameCounterpartVCardProjectionsTx(ctx, tx, personID); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	if err := s.invalidateInferenceFullNameExposureChangesTx(ctx, tx, inferenceBefore); err != nil {
		return vcard.ResourceEnvelope{}, false, err
	}
	return incoming, true, nil
}

// cardDAVCandidateEvidenceCurrentTx reports whether the candidate's person
// still holds the matched address, as a current contact point or through a
// bound participant, and is not mapped to a different card. The review
// fingerprint covers neither participant identifiers nor other cards' bindings,
// so acceptance rechecks the evidence before binding.
func cardDAVCandidateEvidenceCurrentTx(
	ctx context.Context, tx *loggedTx, resource *carddavrecord.Resource, candidate *IdentityMatchCandidate,
) (bool, error) {
	var kind ContactAddressKind
	switch candidate.Basis {
	case IdentityMatchEmail:
		kind = ContactAddressEmail
	case IdentityMatchPhone:
		kind = ContactAddressPhone
	default:
		return true, nil
	}
	if candidate.NormalizedValue == nil {
		return true, nil
	}
	value := *candidate.NormalizedValue
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_contact_points
		WHERE person_id = ? AND address_kind = ? AND service_id IS NULL AND normalized_value = ?
		  AND active_until IS NULL AND superseded_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM carddav_resources existing
		  WHERE existing.person_id = ? AND existing.id <> ?
		  AND (existing.remote_uid IS NULL OR existing.remote_uid <> ? OR ? = ''))`,
		candidate.RightID, kind, value, candidate.RightID, resource.ID,
		resource.RemoteUID, resource.RemoteUID).Scan(&held); err != nil {
		return false, fmt.Errorf("recheck CardDAV candidate contact point: %w", err)
	}
	if held {
		return true, nil
	}
	people, err := (&cardDAVParticipantHolders{}).peopleTx(ctx, tx,
		cardDAVParticipantAddress{kind: kind, value: value}, resource.ID, resource.RemoteUID)
	if err != nil {
		return false, err
	}
	return slices.Contains(people, candidate.RightID), nil
}

// adoptCardDAVNameOnAcceptTx applies name adoption when a reviewer accepts a
// subscribed card's identity candidate, reading the card's first non-blank FN
// the same way a pull does.
func (s *Store) adoptCardDAVNameOnAcceptTx(
	ctx context.Context, tx *loggedTx, resource *carddavrecord.Resource, personID int64,
) (vcard.ResourceEnvelope, bool, error) {
	var subscribed bool
	if err := tx.QueryRowContext(ctx, `SELECT is_subscribed FROM carddav_address_books WHERE id = ?`,
		resource.AddressBookID).Scan(&subscribed); err != nil {
		return vcard.ResourceEnvelope{}, false, fmt.Errorf("load accepted CardDAV candidate book: %w", err)
	}
	if !subscribed {
		return vcard.ResourceEnvelope{}, false, nil
	}
	envelope, err := vcard.ParseResourceEnvelope(resource.RemoteBody)
	if err != nil {
		return vcard.ResourceEnvelope{}, false, fmt.Errorf("parse accepted CardDAV candidate card: %w", err)
	}
	input := carddavrecord.RemoteResource{Href: resource.Href, RemoteBody: resource.RemoteBody}
	for _, occurrence := range envelope.PropertyTree {
		if strings.EqualFold(occurrence.Property.Name, "FN") {
			value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
			if err != nil {
				return vcard.ResourceEnvelope{}, false, fmt.Errorf("decode accepted CardDAV candidate FN: %w", err)
			}
			if input.DisplayName = strings.TrimSpace(value); input.DisplayName != "" {
				break
			}
		}
	}
	if input.DisplayName == "" {
		input.DisplayName = envelope.FallbackFullName()
	}
	return s.adoptCardDAVNameForUnnamedPersonTx(ctx, tx, resource.AddressBookID, personID, input)
}

func (s *Store) createCardDAVImportedPersonTx(
	ctx context.Context, tx *loggedTx, bookID, resourceID int64, input carddavrecord.RemoteResource,
) (*int64, *int64, *vcard.ResourceEnvelope, error) {
	uid, err := s.cardDAVImportedPersonUIDTx(ctx, tx, resourceID, input)
	if err != nil {
		return nil, nil, nil, err
	}
	var personID int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, NULLIF(?, '')) RETURNING id`, uid, input.DisplayName).Scan(&personID); err != nil {
		return nil, nil, nil, fmt.Errorf("create CardDAV imported person: %w", err)
	}
	if strings.TrimSpace(input.DisplayName) != "" {
		if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
			return nil, nil, nil, err
		}
	}
	incoming, _, err := s.prepareCardDAVEnvelopeTx(ctx, tx, bookID, personID, input)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := s.addCardDAVImportedProjectionTx(ctx, tx, bookID, personID, input, &incoming, nil); err != nil {
		return nil, nil, nil, err
	}
	revision := int64(1)
	return &personID, &revision, &incoming, nil
}

func (s *Store) addCardDAVImportedProjectionTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, input carddavrecord.RemoteResource, incoming *vcard.ResourceEnvelope, skipped map[string]bool,
) error {
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	baseEnvelope := ValueEnvelopeInput{
		Source: ProvenanceCardDAVImport, SourceRef: &sourceRef,
		SourceResourceUID: &input.Href,
	}
	nameAdded := false
	for _, occurrence := range incoming.PropertyTree {
		property := occurrence.Property
		name := strings.ToUpper(property.Name)
		if name != "EMAIL" && name != "TEL" && name != "FN" {
			continue
		}
		var value, uri string
		var err error
		if name == "FN" {
			value, err = vcard.FullNameValue(incoming.RenderMetadata.StoredVersion, property)
		} else {
			// Legacy cards may quoted-printable encode addresses; an
			// undecodable value is skipped, as participant binding does.
			decoded, decodeErr := vcard.DecodeLegacyRawValue(property)
			if decodeErr != nil {
				continue
			}
			property.RawValue = decoded
			value, uri, decodeErr = vcard.ContactPointValue(incoming.RenderMetadata.StoredVersion, property)
			if decodeErr != nil {
				continue
			}
		}
		if err != nil {
			return fmt.Errorf("decode CardDAV %s: %w", name, err)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if skipped[occurrence.Identity.Key()] || occurrence.GeneratedFullName {
			nameAdded = nameAdded || name == "FN"
			continue
		}
		envelope := baseEnvelope
		envelope.VCard = VCardIdentity{
			Property: name, PropID: occurrence.Identity.PropID,
			PID: occurrence.Identity.PID, AltID: occurrence.Identity.AltID,
		}
		if occurrence.Identity.Group != "" {
			envelope.VCard.Group = &occurrence.Identity.Group
		}
		if name == "FN" {
			if !nameAdded {
				nameInput := PersonNameInput{
					NameKind: PersonNameFormatted, Formatted: &value,
					OriginalValue: value, Envelope: envelope,
				}
				copyCardDAVNameParameters(property, &nameInput)
				added, err := s.addPersonNameTx(ctx, tx, personID, nameInput)
				if err != nil {
					return err
				}
				incoming.NativeMappings = slices.DeleteFunc(incoming.NativeMappings, func(mapping vcard.NativeMapping) bool { return mapping.Identity.Equal(occurrence.Identity) })
				incoming.NativeMappings = append(incoming.NativeMappings, vcard.NativeMapping{
					Identity: occurrence.Identity, SourceRef: incoming.SourceRef, Table: personNamesTableName,
					RowID: added.Envelope.ID, Field: "formatted", Kind: vcard.HandlingNative,
				})
				nameAdded = true
			}
			continue
		}
		point := PersonContactPointInput{AddressKind: ContactAddressEmail, OriginalValue: value, Envelope: envelope}
		if name == "TEL" {
			point.AddressKind = ContactAddressPhone
		}
		if uri != "" {
			point.URI = &uri
		}
		added, err := s.addPersonContactPointTx(ctx, tx, personID, point)
		if err != nil {
			if point.AddressKind == ContactAddressPhone && errors.Is(err, ErrNormalizationRejected) {
				continue
			}
			return err
		}
		identity := occurrence.Identity
		incoming.NativeMappings = slices.DeleteFunc(incoming.NativeMappings, func(mapping vcard.NativeMapping) bool { return mapping.Identity.Equal(identity) })
		incoming.NativeMappings = append(incoming.NativeMappings, vcard.NativeMapping{
			Identity: identity, SourceRef: incoming.SourceRef, Table: personmerge.PersonContactPointsTableName,
			RowID: added.Envelope.ID, Field: "original_value", Kind: vcard.HandlingNative,
		})
	}
	incoming.Residue = vcard.ResidueWithMappings(incoming.PropertyTree, incoming.NativeMappings)
	return nil
}

// copyCardDAVNameParameters keeps the parameters that name projection renders
// from typed fields. Without them, publishing the imported name would strip
// them from the card, for example LANGUAGE on FN.
func copyCardDAVNameParameters(property vcard.Property, input *PersonNameInput) {
	joined := func(name string) *string {
		var values []string
		for _, parameter := range property.ParametersNamed(name) {
			for _, value := range parameter.Values {
				values = append(values, value.Decoded)
			}
		}
		value := strings.Join(values, ",")
		// vCard 4 can encode a line break in a parameter; a typed field cannot
		// hold one. The stored card still has it.
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n\x00") {
			return nil
		}
		return &value
	}
	input.Language = joined("LANGUAGE")
	input.Script = joined("SCRIPT")
	input.PhoneticSystem = joined("PHONETIC")
	input.SortAs = joined("SORT-AS")
}

// putConvergedCardDAVPublicationEnvelopeTx stores a published card that
// matches the local projection with that projection's ownership. Rebinding
// the stored envelope instead would drop owners of values both sides changed
// alike, such as an FN renamed to the same value, and later local edits would
// stop reaching the card. It reports false when the evidence does not apply.
func (s *Store) putConvergedCardDAVPublicationEnvelopeTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, resource *carddavrecord.Resource, input carddavrecord.RemoteResource,
) (bool, error) {
	if input.EquivalentLocalHash == "" || len(input.EquivalentLocalMetadata) == 0 ||
		resource.PersonID == nil || *resource.PersonID != personID {
		return false, nil
	}
	published, err := s.cardDAVImportedPersonPublishedTx(ctx, tx, bookID, personID, resource)
	if err != nil || !published {
		return false, err
	}
	err = s.putCardDAVPublicationEnvelopeTx(ctx, tx, bookID, personID, input.Href,
		input.EquivalentLocalBody, input.EquivalentLocalMetadata, input.RemoteBody)
	if errors.Is(err, carddavrecord.ErrPublicationMismatch) {
		return false, nil
	}
	return err == nil, err
}

// cardDAVRebaseMode separates automatic pulls from an explicit keep-remote
// choice. Only the user's choice may clear the local display label.
type cardDAVRebaseMode int

const (
	cardDAVRebaseSync cardDAVRebaseMode = iota
	cardDAVRebaseAcceptRemote
)

func cardDAVHasUsableFullName(envelope vcard.ResourceEnvelope) (bool, error) {
	for _, occurrence := range envelope.PropertyTree {
		if !strings.EqualFold(occurrence.Property.Name, "FN") {
			continue
		}
		value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
		if err != nil {
			return false, fmt.Errorf("decode CardDAV FN: %w", err)
		}
		if strings.TrimSpace(value) != "" {
			return true, nil
		}
	}
	return false, nil
}

// releaseStaleCardDAVNamesTx drops the ownership of imported names that no
// longer match the text of their unchanged FN, so the rebase replaces them. An
// earlier version stored encoded vCard 2.1 names without decoding them. Imported
// rows are never edited in place, so a mismatch is never a local change.
func (s *Store) releaseStaleCardDAVNamesTx(
	ctx context.Context, tx *loggedTx, personID int64, href string, incoming *vcard.ResourceEnvelope,
) error {
	for _, occurrence := range incoming.PropertyTree {
		if !strings.EqualFold(occurrence.Property.Name, "FN") {
			continue
		}
		value, err := vcard.FullNameValue(incoming.RenderMetadata.StoredVersion, occurrence.Property)
		if err != nil {
			return fmt.Errorf("decode CardDAV FN: %w", err)
		}
		for index, mapping := range incoming.NativeMappings {
			if mapping.Table != personNamesTableName || mapping.Field != "formatted" || !mapping.Identity.Equal(occurrence.Identity) {
				continue
			}
			var stale bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_names
				WHERE id = ? AND `+cardDAVImportedRowFilter+` AND formatted <> ?)`,
				mapping.RowID, personID, ProvenanceCardDAVImport, incoming.SourceRef, href,
				strings.TrimSpace(value)).Scan(&stale); err != nil {
				return fmt.Errorf("compare imported CardDAV name: %w", err)
			}
			if stale {
				incoming.NativeMappings = slices.Delete(incoming.NativeMappings, index, index+1)
			}
			break
		}
	}
	return nil
}

// Rebase replaces changed source rows while retaining unchanged and protected owners.
func (s *Store) rebaseCardDAVImportedProjectionTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, input carddavrecord.RemoteResource,
	resource *carddavrecord.Resource, incoming *vcard.ResourceEnvelope, mode cardDAVRebaseMode,
) (bool, error) {
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	previous, previousErr := s.findVCardResourceEnvelopeTx(ctx, tx, sourceRef, input.Href)
	if previousErr != nil && !errors.Is(previousErr, ErrVCardResourceNotFound) {
		return false, fmt.Errorf("load previous CardDAV resource envelope: %w", previousErr)
	}
	// Sync raises a conflict before an FN removal would expose the label, so
	// only an accepted remote choice clears the label here. Only a published
	// card would upload the exposed label.
	clearLocalFullName := false
	if mode == cardDAVRebaseAcceptRemote && previous != nil {
		publication, err := carddavrecord.GetPublication(ctx, tx, personID, "")
		switch {
		case errors.Is(err, carddavrecord.ErrPublicationNotFound):
		case err != nil:
			return false, err
		case publication.AddressBookID == bookID && publication.Href == input.Href:
			clearLocalFullName, err = s.cardDAVFullNameRemovalExposesLabelTx(ctx, tx, bookID, personID, input.Href, previous.ResourceEnvelope, *incoming)
			if err != nil {
				return false, err
			}
		}
	}
	var remoteOwnsDisplay bool
	if err := tx.QueryRowContext(ctx, `SELECT owns_display_name FROM carddav_resources
		WHERE address_book_id = ? AND href = ? AND person_id = ?`, bookID, input.Href, personID).Scan(&remoteOwnsDisplay); err != nil {
		return false, fmt.Errorf("load CardDAV display-name ownership: %w", err)
	}
	inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, personID)
	if err != nil {
		return false, err
	}

	if err := s.releaseStaleCardDAVNamesTx(ctx, tx, personID, input.Href, incoming); err != nil {
		return false, err
	}
	for _, table := range []string{personNamesTableName, personmerge.PersonContactPointsTableName} {
		var query strings.Builder
		query.WriteString(`UPDATE ` + table + ` SET superseded_at = ` + s.dialect.Now() + `, updated_at = ` + s.dialect.Now() + `
			WHERE ` + cardDAVImportedRowFilter)
		args := []any{personID, ProvenanceCardDAVImport, sourceRef, input.Href}
		for _, mapping := range incoming.NativeMappings {
			if mapping.Table == table {
				query.WriteString(" AND id <> ?")
				args = append(args, mapping.RowID)
			}
		}
		if _, err := tx.ExecContext(ctx, query.String(), args...); err != nil {
			return false, fmt.Errorf("supersede %s CardDAV projection: %w", table, err)
		}
	}
	// Rows still active after superseding this import retain their matched occurrences.
	skipped := make(map[string]bool)
	for _, mapping := range incoming.NativeMappings {
		// An unchanged participant address remains observed evidence even
		// when another property changed on the remote card.
		if mapping.Table == "participants" ||
			mapping.Table == "persons" && mapping.Field == "display_name" ||
			mapping.Table == personNamesTableName && mapping.Field == "derived_fn" {
			skipped[mapping.Identity.Key()] = true
			continue
		}
		if mapping.Table != personNamesTableName && mapping.Table != personmerge.PersonContactPointsTableName {
			continue
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+mapping.Table+`
			WHERE id = ? AND person_id = ? AND active_until IS NULL AND superseded_at IS NULL)`,
			mapping.RowID, personID).Scan(&active); err != nil {
			return false, fmt.Errorf("load CardDAV occurrence owner: %w", err)
		}
		if active {
			skipped[mapping.Identity.Key()] = true
		}
	}
	legacyFullName, err := s.legacyCardDAVPublicationFullNameTx(ctx, tx, bookID, personID, input, resource, previous, incoming, mode)
	if err != nil {
		return false, err
	}
	if legacyFullName != "" {
		skipped[legacyFullName] = true
	}
	if err := s.addCardDAVImportedProjectionTx(ctx, tx, bookID, personID, input, incoming, skipped); err != nil {
		return false, err
	}
	if mode == cardDAVRebaseAcceptRemote {
		if err := s.recordKeepRemoteSuppressionsTx(ctx, tx, bookID, personID, input.Href, sourceRef, incoming); err != nil {
			return false, err
		}
	}
	displayChanged := false
	if remoteOwnsDisplay || clearLocalFullName {
		acceptedDisplayName := strings.TrimSpace(input.DisplayName)
		if _, err := tx.ExecContext(ctx,
			`UPDATE persons SET display_name_source_name_id = NULL WHERE id = ?`, personID,
		); err != nil {
			return false, fmt.Errorf("clear local display name source during CardDAV rebase: %w", err)
		}
		result, err := tx.ExecContext(ctx, `UPDATE persons SET display_name = NULLIF(?, '')
			WHERE id = ? AND display_name IS DISTINCT FROM NULLIF(?, '')`,
			acceptedDisplayName, personID, acceptedDisplayName)
		if err != nil {
			return false, fmt.Errorf("rebase CardDAV display label: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("count rebased CardDAV display label: %w", err)
		}
		displayChanged = affected > 0
		if displayChanged {
			if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
				return false, err
			}
		}
	}
	if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
		return false, err
	}
	if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID); err != nil {
		return false, err
	}
	if displayChanged {
		if err := s.bumpDisplayNameCounterpartVCardProjectionsTx(ctx, tx, personID); err != nil {
			return false, err
		}
	}
	return remoteOwnsDisplay, s.invalidateInferenceFullNameExposureChangesTx(ctx, tx, inferenceBefore)
}

// recordKeepRemoteSuppressionsTx releases stale local-owner mappings on the
// accepted remote envelope and records SuppressedOwners for every active local
// profile field whose value was rejected (replaced or removed) by keep_remote.
// Future syncs leave the accepted remote card intact without touching
// unrelated lines, and any later local edit automatically lifts suppression.
func (s *Store) recordKeepRemoteSuppressionsTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, href, sourceRef string,
	incoming *vcard.ResourceEnvelope,
) error {
	snapshot, err := s.loadPersonVCardSnapshotTx(ctx, tx, personID, bookID, href)
	if err != nil {
		return err
	}
	var (
		conflictLocalHash      sql.NullString
		conflictLocalBody      []byte
		conflictLocalTombstone bool
		conflictLocalMetadata  []byte
		hasConflict            bool
	)
	err = tx.QueryRowContext(ctx, `SELECT local_hash, local_body, local_tombstone, local_envelope_metadata
		FROM carddav_conflicts
		WHERE address_book_id = ? AND href = ? AND resolution IS NULL`,
		bookID, href).Scan(&conflictLocalHash, &conflictLocalBody, &conflictLocalTombstone, &conflictLocalMetadata)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("load unresolved conflict for keep_remote suppression: %w", err)
	default:
		hasConflict = true
	}

	type activeOwner struct {
		table        string
		rowID        int64
		field        string
		propertyName string
		rawValue     string
		matchValue   string
	}
	keyFor := func(table string, rowID int64, field string) string {
		return fmt.Sprintf("%s\x1f%d\x1f%s", table, rowID, field)
	}
	managedTables := map[string]struct{}{
		personNamesTableName:                       {},
		personmerge.PersonContactPointsTableName:   {},
		personAddressesTableName:                   {},
		"person_dates":                             {},
		"person_categories":                        {},
		"person_media":                             {},
		personmerge.PersonAttributeValuesTableName: {},
		"employments":                              {},
	}
	active := make(map[string]activeOwner)
	addActive := func(owner activeOwner) {
		owner.propertyName = strings.ToUpper(strings.TrimSpace(owner.propertyName))
		active[keyFor(owner.table, owner.rowID, owner.field)] = owner
	}
	for _, name := range snapshot.Profile.Names {
		proj, renders := name.VCardProjection()
		if !renders {
			continue
		}
		var field string
		switch name.NameKind {
		case PersonNameFormatted:
			field = "formatted"
		case PersonNameStructured:
			field = "structured"
		case PersonNamePhonetic:
			field = "phonetic"
		case PersonNameNickname:
			field = "nickname"
		default:
			continue
		}
		addActive(activeOwner{
			table:        personNamesTableName,
			rowID:        name.Envelope.ID,
			field:        field,
			propertyName: proj.Property,
			matchValue:   proj.Value,
		})
		if name.NameKind == PersonNameStructured {
			addActive(activeOwner{
				table:        personNamesTableName,
				rowID:        name.Envelope.ID,
				field:        "derived_fn",
				propertyName: "FN",
				matchValue:   vcard.EscapeText(strings.TrimSpace(name.OriginalValue)),
			})
		}
	}
	for _, point := range snapshot.Profile.ContactPoints {
		proj, ok := point.VCardProjection()
		if !ok {
			continue
		}
		addActive(activeOwner{
			table:        personmerge.PersonContactPointsTableName,
			rowID:        point.Envelope.ID,
			field:        "original_value",
			propertyName: proj.Property,
			matchValue:   proj.Value,
		})
	}
	for _, address := range snapshot.Profile.Addresses {
		proj, ok, projErr := address.VCardProjection()
		if projErr != nil || !ok {
			continue
		}
		addActive(activeOwner{
			table:        personAddressesTableName,
			rowID:        address.Envelope.ID,
			field:        "value",
			propertyName: proj.Property,
			matchValue:   proj.Value,
		})
	}
	for _, date := range snapshot.Profile.Dates {
		var propName string
		switch date.DateKind {
		case PersonDateBirthday:
			propName = "BDAY"
		case PersonDateAnniversary:
			propName = "ANNIVERSARY"
		case PersonDateDeath:
			propName = "DEATHDATE"
		default:
			continue
		}
		matchVal := strings.TrimSpace(date.OriginalValue)
		if matchVal == "" && date.DateText != nil {
			matchVal = vcard.EscapeText(strings.TrimSpace(*date.DateText))
		}
		addActive(activeOwner{
			table:        "person_dates",
			rowID:        date.Envelope.ID,
			field:        "date",
			propertyName: propName,
			matchValue:   matchVal,
		})
	}
	for _, cat := range snapshot.Profile.Categories {
		addActive(activeOwner{
			table:        "person_categories",
			rowID:        cat.Envelope.ID,
			field:        "value",
			propertyName: "CATEGORIES",
			matchValue:   vcard.EscapeText(strings.TrimSpace(cat.OriginalValue)),
		})
	}
	for _, media := range snapshot.Profile.Media {
		var propName string
		switch media.MediaKind {
		case PersonMediaPhoto:
			propName = "PHOTO"
		case PersonMediaLogo:
			propName = "LOGO"
		case PersonMediaSound:
			propName = "SOUND"
		case PersonMediaKey:
			propName = "KEY"
		default:
			continue
		}
		addActive(activeOwner{
			table:        "person_media",
			rowID:        media.Envelope.ID,
			field:        "value",
			propertyName: propName,
			matchValue:   strings.TrimSpace(derefString(media.URI)),
		})
	}
	for _, attr := range snapshot.Attributes {
		if attr.Definition.VCardProperty == nil {
			continue
		}
		prop := strings.TrimSpace(*attr.Definition.VCardProperty)
		if prop == "" || vcard.IsReservedProperty(prop) || vcard.IsManagedVCardProperty(prop) {
			continue
		}
		for _, val := range attr.Values {
			if val.Value.Type == AttributeValueJSON || val.Value.Type == AttributeValueRecordReference {
				continue
			}
			matchVal := ""
			if canonical, canonErr := val.Value.CanonicalString(); canonErr == nil {
				switch val.Value.Type {
				case AttributeValueText:
					matchVal = vcard.EscapeText(canonical)
				case AttributeValueDate:
					matchVal = strings.ReplaceAll(canonical, "-", "")
				case AttributeValueTimestamp:
					if val.Value.Timestamp != nil {
						matchVal = val.Value.Timestamp.UTC().Format("20060102T150405Z")
					}
				default:
					matchVal = canonical
				}
			}
			addActive(activeOwner{
				table:        personmerge.PersonAttributeValuesTableName,
				rowID:        val.ID,
				field:        "value",
				propertyName: prop,
				matchValue:   matchVal,
			})
		}
	}
	for _, item := range snapshot.Employments {
		if !item.Employment.IsCurrent || !item.Employment.IsPrimary {
			continue
		}
		var dept, title, role string
		if item.Employment.Department != nil {
			dept = *item.Employment.Department
		}
		if item.Employment.Title != nil {
			title = *item.Employment.Title
		}
		if item.Employment.Role != nil {
			role = *item.Employment.Role
		}
		if org := vcard.JoinStructuredText(vcard.OrganizationComponents(item.Organization.Organization.Name, dept)); org != "" {
			addActive(activeOwner{
				table: "employments", rowID: item.Employment.ID,
				field: "organization_id", propertyName: "ORG", rawValue: org, matchValue: org,
			})
		}
		if t := vcard.EscapeText(strings.TrimSpace(title)); t != "" {
			addActive(activeOwner{
				table: "employments", rowID: item.Employment.ID,
				field: "title", propertyName: "TITLE", rawValue: t, matchValue: t,
			})
		}
		if r := vcard.EscapeText(strings.TrimSpace(role)); r != "" {
			addActive(activeOwner{
				table: "employments", rowID: item.Employment.ID,
				field: "role", propertyName: "ROLE", rawValue: r, matchValue: r,
			})
		}
	}

	occByKey := make(map[string]vcard.PropertyOccurrence, len(incoming.PropertyTree))
	for _, occ := range incoming.PropertyTree {
		occByKey[occ.Identity.Key()] = occ
	}
	keptMappings := make([]vcard.NativeMapping, 0, len(incoming.NativeMappings))
	mappedActive := make(map[string]struct{}, len(incoming.NativeMappings))
	releasedByField := make(map[string][]vcard.PropertyIdentity)
	mappingsChanged := false
	for _, m := range incoming.NativeMappings {
		if m.SourceRef != sourceRef {
			keptMappings = append(keptMappings, m)
			continue
		}
		if _, managed := managedTables[m.Table]; !managed {
			keptMappings = append(keptMappings, m)
			continue
		}
		k := keyFor(m.Table, m.RowID, m.Field)
		owner, isActive := active[k]
		occ, hasOcc := occByKey[m.Identity.Key()]
		propKey := ""
		if hasOcc {
			propKey = strings.ToUpper(strings.TrimSpace(occ.Property.Name))
		}
		if !isActive {
			// Release mappings to superseded/inactive local rows so the
			// accepted remote occurrence stays as preserved remote data
			// instead of being deleted on the next sync. Remember the exact
			// occurrence keyed by property name so a later local edit reclaims
			// it instead of an unrelated line or custom attribute.
			fieldKey := m.Table + "\x1f" + m.Field + "\x1f" + propKey
			releasedByField[fieldKey] = append(releasedByField[fieldKey], m.Identity)
			mappingsChanged = true
			continue
		}
		if owner.rawValue != "" {
			if !hasOcc || occ.Property.RawValue != owner.rawValue {
				// In-place local edit (such as employment ORG/TITLE/ROLE)
				// diverged from the accepted remote line; release ownership
				// and suppress the rejected local value below.
				fieldKey := m.Table + "\x1f" + m.Field + "\x1f" + propKey
				releasedByField[fieldKey] = append(releasedByField[fieldKey], m.Identity)
				mappingsChanged = true
				continue
			}
		}
		keptMappings = append(keptMappings, m)
		mappedActive[k] = struct{}{}
	}
	if mappingsChanged {
		incoming.NativeMappings = keptMappings
		incoming.Residue = vcard.ResidueWithMappings(incoming.PropertyTree, incoming.NativeMappings)
	}

	// Only suppress local owners that were actually part of the reviewed
	// conflict. If the user made additional local edits after the conflict was
	// captured, those unreviewed edits must remain unsuppressed so the next
	// sync publishes them.
	if hasConflict && conflictLocalTombstone {
		return nil
	}
	var reviewedMappedOwners map[string]string
	var reviewedProps map[string][]string
	filterByReviewed := false
	if hasConflict && conflictLocalHash.Valid && conflictLocalHash.String != "" && snapshot.Fingerprint != conflictLocalHash.String {
		if len(conflictLocalMetadata) > 0 {
			if reviewedEnv, parseErr := vcard.UnmarshalResourceMetadata(conflictLocalMetadata); parseErr == nil {
				filterByReviewed = true
				reviewedMappedOwners = make(map[string]string, len(reviewedEnv.NativeMappings))
				reviewedOcc := make(map[string]vcard.PropertyOccurrence, len(reviewedEnv.PropertyTree))
				for _, occ := range reviewedEnv.PropertyTree {
					reviewedOcc[occ.Identity.Key()] = occ
				}
				for _, m := range reviewedEnv.NativeMappings {
					raw := ""
					if occ, ok := reviewedOcc[m.Identity.Key()]; ok {
						raw = occ.Property.RawValue
					}
					reviewedMappedOwners[keyFor(m.Table, m.RowID, m.Field)] = raw
				}
			}
		}
		if !filterByReviewed && len(conflictLocalBody) > 0 {
			if reviewedCard, parseErr := vcard.ParseResourceEnvelope(conflictLocalBody); parseErr == nil {
				filterByReviewed = true
				reviewedProps = make(map[string][]string)
				for _, occ := range reviewedCard.PropertyTree {
					name := strings.ToUpper(strings.TrimSpace(occ.Property.Name))
					reviewedProps[name] = append(reviewedProps[name], occ.Property.RawValue)
				}
			}
		}
	}
	ownerInReviewedConflict := func(k string, owner activeOwner) bool {
		if !filterByReviewed {
			return true
		}
		if reviewedMappedOwners != nil {
			raw, ok := reviewedMappedOwners[k]
			if !ok {
				return false
			}
			return owner.rawValue == "" || raw == owner.rawValue
		}
		candidates := reviewedProps[owner.propertyName]
		if len(candidates) == 0 {
			return false
		}
		if owner.matchValue == "" {
			return true
		}
		for _, candidate := range candidates {
			if candidate == owner.matchValue || strings.EqualFold(candidate, owner.matchValue) {
				return true
			}
			if owner.propertyName == "CATEGORIES" {
				for token := range strings.SplitSeq(candidate, ",") {
					if strings.EqualFold(strings.TrimSpace(token), owner.matchValue) {
						return true
					}
				}
			}
		}
		return false
	}

	suppressedKey := func(s vcard.SuppressedOwner) string {
		return fmt.Sprintf("%s\x1f%d\x1f%s\x1f%s\x1f%s", s.Table, s.RowID, s.Field, s.PropertyName, s.RawValue)
	}
	existingSuppressed := make(map[string]int, len(incoming.SuppressedOwners))
	for i, s := range incoming.SuppressedOwners {
		existingSuppressed[suppressedKey(s)] = i
	}
	// Deterministic iteration order so released occurrences bind stably.
	activeKeys := make([]string, 0, len(active))
	for k := range active {
		activeKeys = append(activeKeys, k)
	}
	slices.Sort(activeKeys)
	for _, k := range activeKeys {
		owner := active[k]
		if _, matched := mappedActive[k]; matched {
			continue
		}
		if !ownerInReviewedConflict(k, owner) {
			continue
		}
		entry := vcard.SuppressedOwner{
			Table:        owner.table,
			RowID:        owner.rowID,
			Field:        owner.field,
			PropertyName: owner.propertyName,
			RawValue:     owner.rawValue,
		}
		fieldKey := owner.table + "\x1f" + owner.field + "\x1f" + owner.propertyName
		if released := releasedByField[fieldKey]; len(released) > 0 {
			id := released[0]
			entry.ReleasedIdentity = &id
			releasedByField[fieldKey] = released[1:]
		}
		sk := suppressedKey(entry)
		if idx, exists := existingSuppressed[sk]; exists {
			if incoming.SuppressedOwners[idx].ReleasedIdentity == nil && entry.ReleasedIdentity != nil {
				incoming.SuppressedOwners[idx].ReleasedIdentity = entry.ReleasedIdentity
			}
		} else {
			existingSuppressed[sk] = len(incoming.SuppressedOwners)
			incoming.SuppressedOwners = append(incoming.SuppressedOwners, entry)
		}
	}
	slices.SortFunc(incoming.SuppressedOwners, func(a, b vcard.SuppressedOwner) int {
		if c := strings.Compare(a.Table, b.Table); c != 0 {
			return c
		}
		if a.RowID != b.RowID {
			if a.RowID < b.RowID {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.Field, b.Field); c != 0 {
			return c
		}
		if c := strings.Compare(a.PropertyName, b.PropertyName); c != 0 {
			return c
		}
		return strings.Compare(a.RawValue, b.RawValue)
	})
	return nil
}

// legacyCardDAVPublicationFullNameTx protects an unchanged, unowned FN from
// becoming imported-name history before publication reconciliation can adopt
// the legacy local seed. The origin marker and settled publication checks keep
// remote matches and pending or imported resources outside this path.
//
// keep_remote resolves a conflict whose publication may still record the
// rejected upload, so that path does not require a settled publication. It
// keeps the seed only while the display label still equals it: a pending local
// rename is rejected by keep_remote, so the accepted FN is imported instead.
func (s *Store) legacyCardDAVPublicationFullNameTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64, input carddavrecord.RemoteResource,
	resource *carddavrecord.Resource, previous *VCardResourceEnvelopeRecord, incoming *vcard.ResourceEnvelope,
	mode cardDAVRebaseMode,
) (string, error) {
	if resource == nil || previous == nil {
		return "", nil
	}
	if resource.Governance != carddavrecord.GovernanceLocal || !resource.LocallyPublished {
		return "", nil
	}
	publication, err := carddavrecord.GetPublication(ctx, tx, personID, "")
	if errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load CardDAV publication for legacy FN: %w", err)
	}
	settled := publication.PendingOperation == "" || mode == cardDAVRebaseAcceptRemote
	if !publication.Desired || !settled || publication.AddressBookID != bookID || publication.Href != resource.Href {
		return "", nil
	}
	hasHistory, err := carddavrecord.HasImportedNameHistory(ctx, tx, bookID, personID, input.Href)
	if err != nil || hasHistory {
		return "", err
	}
	current, ok, err := LegacyCardDAVPublicationFullName(*incoming, previous.OriginalRawBytes)
	if err != nil || !ok {
		return "", err
	}
	if mode == cardDAVRebaseAcceptRemote {
		seed, err := vcard.FullNameValue(incoming.RenderMetadata.StoredVersion, current.Property)
		if err != nil {
			return "", fmt.Errorf("decode legacy CardDAV FN: %w", err)
		}
		var label sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE id = ?`, personID).Scan(&label); err != nil {
			return "", fmt.Errorf("load display label for legacy CardDAV FN: %w", err)
		}
		if strings.TrimSpace(label.String) != strings.TrimSpace(seed) {
			return "", nil
		}
	}
	return current.Identity.Key(), nil
}

// LegacyCardDAVPublicationFullName finds the FN a legacy local publication
// seeded without an owner. It is the first FN, bare, unowned, non-blank, and
// equal to the first FN of the original card. An equal unowned duplicate makes
// the seed ambiguous, so successive passes cannot consume secondary residue.
// Callers must establish local publication origin before using the result.
func LegacyCardDAVPublicationFullName(envelope vcard.ResourceEnvelope, originalRaw []byte) (vcard.PropertyOccurrence, bool, error) {
	original, err := vcard.ParseResourceEnvelope(originalRaw)
	if err != nil {
		return vcard.PropertyOccurrence{}, false, fmt.Errorf("parse original CardDAV publication for legacy FN: %w", err)
	}
	_, initialValue, ok, err := firstBareCardDAVFullName(original)
	if err != nil || !ok {
		return vcard.PropertyOccurrence{}, false, err
	}
	current, currentValue, ok, err := firstBareCardDAVFullName(envelope)
	if err != nil || !ok || currentValue != initialValue {
		return vcard.PropertyOccurrence{}, false, err
	}
	owned := func(occurrence vcard.PropertyOccurrence) bool {
		return slices.ContainsFunc(envelope.NativeMappings, func(mapping vcard.NativeMapping) bool {
			return mapping.Identity.Equal(occurrence.Identity)
		})
	}
	if owned(current) {
		return vcard.PropertyOccurrence{}, false, nil
	}
	for _, occurrence := range envelope.PropertyTree {
		if occurrence.Identity.Equal(current.Identity) || !bareCardDAVFullName(occurrence) || owned(occurrence) {
			continue
		}
		value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
		if err != nil {
			return vcard.PropertyOccurrence{}, false, fmt.Errorf("decode duplicate CardDAV FN: %w", err)
		}
		if value == initialValue {
			return vcard.PropertyOccurrence{}, false, nil
		}
	}
	return current, true, nil
}

func firstBareCardDAVFullName(envelope vcard.ResourceEnvelope) (vcard.PropertyOccurrence, string, bool, error) {
	for _, occurrence := range envelope.PropertyTree {
		if !strings.EqualFold(occurrence.Property.Name, "FN") {
			continue
		}
		if !bareCardDAVFullName(occurrence) {
			return vcard.PropertyOccurrence{}, "", false, nil
		}
		value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
		if err != nil {
			return vcard.PropertyOccurrence{}, "", false, fmt.Errorf("decode CardDAV FN: %w", err)
		}
		if strings.TrimSpace(value) == "" {
			return vcard.PropertyOccurrence{}, "", false, nil
		}
		return occurrence, value, true, nil
	}
	return vcard.PropertyOccurrence{}, "", false, nil
}

func bareCardDAVFullName(occurrence vcard.PropertyOccurrence) bool {
	return strings.EqualFold(occurrence.Property.Name, "FN") && occurrence.Property.Group == "" &&
		len(occurrence.Property.Parameters) == 0 && !occurrence.GeneratedFullName
}

// retireCardDAVImportedProjectionTx retains source history and clears only the resource-owned scalar.
func (s *Store) retireCardDAVImportedProjectionTx(
	ctx context.Context, tx *loggedTx, resource *carddavrecord.Resource,
) error {
	bookID, personID, href := resource.AddressBookID, *resource.PersonID, resource.Href
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	remoteOwnsDisplay := resource.OwnsDisplayName
	inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, personID)
	if err != nil {
		return err
	}

	for _, table := range []string{personNamesTableName, personmerge.PersonContactPointsTableName} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET
			superseded_at = `+s.dialect.Now()+`, updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND source = ? AND source_ref = ? AND source_resource_uid = ?
			  AND active_until IS NULL AND superseded_at IS NULL`,
			personID, ProvenanceCardDAVImport, sourceRef, href); err != nil {
			return fmt.Errorf("retire %s CardDAV projection: %w", table, err)
		}
	}
	if remoteOwnsDisplay {
		result, err := tx.ExecContext(ctx, `UPDATE persons SET display_name = NULL,
			display_name_source_name_id = NULL
			WHERE id = ?`, personID)
		if err != nil {
			return fmt.Errorf("clear retired CardDAV display label: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count cleared CardDAV display label: %w", err)
		}
		if affected > 0 {
			if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
				return err
			}
		}
	}
	if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
		return err
	}
	if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID); err != nil {
		return err
	}
	if remoteOwnsDisplay {
		if err := s.bumpDisplayNameCounterpartVCardProjectionsTx(ctx, tx, personID); err != nil {
			return err
		}
	}
	return s.invalidateInferenceFullNameExposureChangesTx(ctx, tx, inferenceBefore)
}

// refreshCardDAVImportedPersonBindBaselineTx records the revision produced by
// a remote-owned rebase only when the rebase left no user-owned state behind.
// A locally changed display label has no separate provenance row, so the
// caller supplies whether the imported display still owned that scalar.
func (s *Store) refreshCardDAVImportedPersonBindBaselineTx(
	ctx context.Context, tx *loggedTx, resourceID, personID int64, remoteOwnsDisplay bool,
) error {
	if !remoteOwnsDisplay {
		return nil
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`+
		s.dialect.SelectForUpdate(), personID).Scan(&revision); err != nil {
		return fmt.Errorf("load rebased CardDAV person revision: %w", err)
	}
	hasUserOwnedState, err := s.personHasUserEditedStateTx(ctx, tx, personID, revision)
	if err != nil {
		return err
	}
	if hasUserOwnedState {
		return nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE carddav_resources
		SET person_revision_at_bind = ?
		WHERE id = ? AND person_id = ? AND governance = ?`,
		revision, resourceID, personID, carddavrecord.GovernanceRemote)
	if err != nil {
		return fmt.Errorf("refresh rebased CardDAV person revision: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count refreshed CardDAV person revision: %w", err)
	}
	if affected != 1 {
		return carddavrecord.ErrConflictStale
	}
	return nil
}

func (s *Store) putCardDAVEnvelopeTx(ctx context.Context, tx *loggedTx, bookID, personID int64, input carddavrecord.RemoteResource) error {
	envelope, _, err := s.prepareCardDAVEnvelopeTx(ctx, tx, bookID, personID, input)
	if err != nil {
		return err
	}
	return s.putCardDAVPreparedEnvelopeTx(ctx, tx, bookID, personID, input.Href, envelope)
}

func (s *Store) prepareCardDAVEnvelopeTx(
	ctx context.Context, tx *loggedTx, bookID, personID int64,
	input carddavrecord.RemoteResource,
) (vcard.ResourceEnvelope, []vcard.NativeMapping, error) {
	envelope, err := vcard.ParseResourceEnvelope(input.RemoteBody)
	if err != nil {
		return envelope, nil, fmt.Errorf("parse CardDAV resource envelope: %w", err)
	}
	envelope.SourceRef = fmt.Sprintf("carddav:%d", bookID)
	envelope.SourceResourceUID = input.Href
	envelope.Href = input.Href
	canonicalUID, err := vcardCanonicalUIDTx(ctx, tx, personID)
	if err != nil {
		return envelope, nil, err
	}
	envelope.CanonicalPersonUID = canonicalUID
	current, loadErr := s.findVCardResourceEnvelopeTx(ctx, tx, envelope.SourceRef, input.Href)
	if loadErr != nil && !errors.Is(loadErr, ErrVCardResourceNotFound) {
		return envelope, nil, loadErr
	}
	var dropped []vcard.NativeMapping
	if current != nil {
		envelope, err = vcard.RebindResourceOwnership(current.ResourceEnvelope, envelope, false)
		if err != nil {
			return envelope, nil, err
		}
		firstNameSeen := false
		for _, occurrence := range envelope.PropertyTree {
			if !strings.EqualFold(occurrence.Property.Name, "FN") {
				continue
			}
			value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
			if err != nil {
				return envelope, nil, err
			}
			if strings.TrimSpace(value) == "" {
				continue
			}
			if !firstNameSeen {
				firstNameSeen = true
				continue
			}
			for _, mapping := range envelope.NativeMappings {
				if mapping.Table != personNamesTableName || mapping.Field != "formatted" || !mapping.Identity.Equal(occurrence.Identity) {
					continue
				}
				var imported bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_names WHERE id = ? AND `+cardDAVImportedRowFilter+`)`,
					mapping.RowID, personID, ProvenanceCardDAVImport, envelope.SourceRef, input.Href).Scan(&imported); err != nil {
					return envelope, nil, err
				}
				if imported {
					envelope.NativeMappings = slices.DeleteFunc(envelope.NativeMappings, func(candidate vcard.NativeMapping) bool {
						return candidate.Identity.Equal(mapping.Identity)
					})
				}
			}
		}
		envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
		for _, previous := range current.NativeMappings {
			if !slices.ContainsFunc(envelope.NativeMappings, func(mapping vcard.NativeMapping) bool {
				return mapping.Table == previous.Table && mapping.RowID == previous.RowID && mapping.Field == previous.Field
			}) {
				dropped = append(dropped, previous)
			}
		}
	}
	return envelope, dropped, nil
}

func (s *Store) putCardDAVPreparedEnvelopeTx(ctx context.Context, tx *loggedTx, bookID, personID int64, href string, envelope vcard.ResourceEnvelope) error {
	canonicalUID, err := vcardCanonicalUIDTx(ctx, tx, personID)
	if err != nil {
		return err
	}
	if envelope.SourceRef != fmt.Sprintf("carddav:%d", bookID) || envelope.SourceResourceUID != href || envelope.CanonicalPersonUID != canonicalUID {
		return carddavrecord.ErrPublicationMismatch
	}
	prepared, err := prepareVCardEnvelope(envelope)
	if err != nil {
		return err
	}
	current, err := s.findVCardResourceEnvelopeTx(ctx, tx, envelope.SourceRef, href)
	if errors.Is(err, ErrVCardResourceNotFound) {
		_, err = s.insertVCardResourceEnvelopeTx(ctx, tx,
			VCardResourceEnvelopeInput{PersonID: personID}, prepared)
		return err
	}
	if err != nil {
		return err
	}
	expected := current.Revision
	_, err = s.updateVCardResourceEnvelopeTx(ctx, tx, VCardResourceEnvelopeInput{
		PersonID: personID, ExpectedRevision: &expected,
	}, prepared, current)
	return err
}

func (s *Store) removeCardDAVResourceTx(
	ctx context.Context, tx *loggedTx, bookID int64, href string,
) (bool, error) {
	return s.removeCardDAVResourceWithModeTx(ctx, tx, bookID, href, false, cardDAVRemovalRemoteDelete)
}

func (s *Store) removeCardDAVResourceWithPersonRetentionTx(
	ctx context.Context, tx *loggedTx, bookID int64, href string, retainPerson bool,
) (bool, error) {
	return s.removeCardDAVResourceWithModeTx(
		ctx, tx, bookID, href, retainPerson, cardDAVRemovalPreserveProjection,
	)
}

type cardDAVResourceRemovalMode uint8

const (
	cardDAVRemovalPreserveProjection cardDAVResourceRemovalMode = iota
	cardDAVRemovalRetireProjection
	cardDAVRemovalRemoteDelete
)

func (s *Store) removeCardDAVResourceWithModeTx(
	ctx context.Context, tx *loggedTx, bookID int64, href string, retainPerson bool,
	mode cardDAVResourceRemovalMode,
) (bool, error) {
	resource, err := carddavrecord.FindResource(ctx, tx, bookID, href, s.dialect.SelectForUpdate())
	if errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	cleanupImportedPerson := false
	personHasUserOwnedState := false
	if !retainPerson && resource.PersonID != nil && resource.PersonRevisionAtBind != nil {
		cleanupImportedPerson, err = s.personHasCardDAVImportedProjectionTx(
			ctx, tx, *resource.PersonID,
		)
		if err != nil {
			return false, err
		}
	}
	if cleanupImportedPerson {
		personHasUserOwnedState, err = s.personHasUserOwnedStateTx(
			ctx, tx, *resource.PersonID, *resource.PersonRevisionAtBind,
		)
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
		WHERE left_kind = ? AND left_id = ?`, IdentityMatchCardDAVResource, resource.ID); err != nil {
		return false, fmt.Errorf("delete CardDAV identity candidates: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes
		WHERE source_ref = ? AND source_resource_uid = ?`, fmt.Sprintf("carddav:%d", bookID), href); err != nil {
		return false, fmt.Errorf("delete CardDAV resource envelope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM carddav_resources WHERE id = ?`, resource.ID); err != nil {
		return false, fmt.Errorf("delete CardDAV resource ledger row: %w", err)
	}
	if err := s.transferCardDAVImportedPersonCleanupBaselineTx(
		ctx, tx, resource, personHasUserOwnedState,
	); err != nil {
		return false, err
	}
	if mode == cardDAVRemovalRetireProjection && personHasUserOwnedState {
		if err := s.retireCardDAVImportedProjectionTx(
			ctx, tx, resource,
		); err != nil {
			return false, err
		}
	}
	if !retainPerson {
		if err := s.deleteUntouchedCardDAVImportedPersonTx(
			ctx, tx, resource, cleanupImportedPerson, personHasUserOwnedState,
		); err != nil {
			return false, err
		}
	}
	// A publication protects an imported person from deletion during cleanup above.
	if mode != cardDAVRemovalRemoteDelete || resource.PersonID == nil {
		return true, nil
	}
	var removedLastCard bool
	if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (
		SELECT 1 FROM carddav_resources WHERE address_book_id = ? AND person_id = ?
	)`, bookID, *resource.PersonID).Scan(&removedLastCard); err != nil {
		return false, err
	}
	if removedLastCard {
		if err := recordCardDAVPublishOptOutTx(ctx, tx, bookID, *resource.PersonID); err != nil {
			return false, err
		}
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM carddav_publications
		WHERE person_id = ? AND address_book_id = ? AND href = ?`, *resource.PersonID, bookID, href)
	if err != nil {
		return false, fmt.Errorf("clear publication for deleted CardDAV resource: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if deleted > 0 {
		if err := s.clearPersonCardDAVInferenceApprovalTx(ctx, tx, *resource.PersonID); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *Store) demoteCardDAVBookResourcesTx(ctx context.Context, tx *loggedTx, bookID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT href FROM carddav_resources
		WHERE address_book_id = ? ORDER BY href`, bookID)
	if err != nil {
		return fmt.Errorf("list CardDAV resources for demotion: %w", err)
	}
	var hrefs []string
	for rows.Next() {
		var href string
		if err := rows.Scan(&href); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan CardDAV resource for demotion: %w", err)
		}
		hrefs = append(hrefs, href)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate CardDAV resources for demotion: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close CardDAV resources for demotion: %w", err)
	}
	for _, href := range hrefs {
		resource, err := carddavrecord.FindResource(ctx, tx, bookID, href, s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		cleanupImportedPerson := false
		personHasUserOwnedState := false
		if resource.PersonID != nil && resource.PersonRevisionAtBind != nil {
			cleanupImportedPerson, err = s.personHasCardDAVImportedProjectionTx(
				ctx, tx, *resource.PersonID,
			)
			if err != nil {
				return err
			}
		}
		if cleanupImportedPerson {
			personHasUserOwnedState, err = s.personHasUserOwnedStateTx(
				ctx, tx, *resource.PersonID, *resource.PersonRevisionAtBind,
			)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
			WHERE left_kind = ? AND left_id = ? AND source = ?
			  AND state IN (?, ?) AND decided_at IS NULL`,
			IdentityMatchCardDAVResource, resource.ID, ProvenanceCardDAVImport,
			IdentityMatchStateCandidate, IdentityMatchStateConflict); err != nil {
			return fmt.Errorf("delete demoted CardDAV identity candidates: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes
			WHERE source_ref = ? AND source_resource_uid = ?`, fmt.Sprintf("carddav:%d", bookID), href); err != nil {
			return fmt.Errorf("delete demoted CardDAV resource envelope: %w", err)
		}
		demotedStatus := carddavrecord.MappingUnbound
		if resource.MappingStatus == carddavrecord.MappingMapped && resource.PersonID == nil {
			demotedStatus = carddavrecord.MappingMapped
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET
			mapping_status = ?, mapping_revision = mapping_revision + 1,
			governance = ?, person_id = NULL, person_revision_at_bind = NULL, owns_display_name = FALSE,
			updated_at = `+s.dialect.Now()+` WHERE id = ?`,
			demotedStatus, carddavrecord.GovernanceNone, resource.ID); err != nil {
			return fmt.Errorf("demote CardDAV resource: %w", err)
		}
		if err := s.transferCardDAVImportedPersonCleanupBaselineTx(
			ctx, tx, resource, personHasUserOwnedState,
		); err != nil {
			return err
		}
		if err := s.deleteUntouchedCardDAVImportedPersonTx(
			ctx, tx, resource, cleanupImportedPerson, personHasUserOwnedState,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) dropCardDAVBookResourcesTx(ctx context.Context, tx *loggedTx, bookID int64) error {
	return s.dropCardDAVBookResourcesWithModeTx(
		ctx, tx, bookID, cardDAVRemovalPreserveProjection,
	)
}

func (s *Store) dropCardDAVBookResourcesForIdentityChangeTx(
	ctx context.Context, tx *loggedTx, bookID int64,
) error {
	return s.dropCardDAVBookResourcesWithModeTx(
		ctx, tx, bookID, cardDAVRemovalRetireProjection,
	)
}

func (s *Store) dropCardDAVBookResourcesWithModeTx(
	ctx context.Context, tx *loggedTx, bookID int64, mode cardDAVResourceRemovalMode,
) error {
	rows, err := tx.QueryContext(ctx, `SELECT href FROM carddav_resources
		WHERE address_book_id = ? ORDER BY href`, bookID)
	if err != nil {
		return fmt.Errorf("list ignored CardDAV resources: %w", err)
	}
	var hrefs []string
	for rows.Next() {
		var href string
		if err := rows.Scan(&href); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan ignored CardDAV resource: %w", err)
		}
		hrefs = append(hrefs, href)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate ignored CardDAV resources: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close ignored CardDAV resources: %w", err)
	}
	for _, href := range hrefs {
		if _, err := s.removeCardDAVResourceWithModeTx(
			ctx, tx, bookID, href, false, mode,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) deleteUntouchedCardDAVImportedPersonTx(
	ctx context.Context, tx *loggedTx, resource *carddavrecord.Resource,
	cleanupImportedPerson, personHasUserOwnedState bool,
) error {
	if resource.PersonID == nil || resource.PersonRevisionAtBind == nil ||
		!cleanupImportedPerson || personHasUserOwnedState {
		return nil
	}
	var revision, otherMappings int64
	var hasMemberships bool
	err := tx.QueryRowContext(ctx, `SELECT revision,
		(SELECT COUNT(*) FROM carddav_resources WHERE person_id = persons.id),
		EXISTS (SELECT 1 FROM person_participants WHERE person_id = persons.id AND carddav_owned = FALSE)
		FROM persons WHERE id = ?`, *resource.PersonID).Scan(&revision, &otherMappings, &hasMemberships)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check CardDAV imported person tombstone: %w", err)
	}
	// Membership removal must pass through revision and enrichment bookkeeping,
	// rather than disappear through the profile's foreign-key cascade.
	if revision != *resource.PersonRevisionAtBind || otherMappings != 0 || hasMemberships {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT participant_id FROM person_participants WHERE person_id = ? AND carddav_owned = TRUE`, *resource.PersonID)
	if err != nil {
		return err
	}
	plan := &cardDAVParticipantBindingPlan{}
	for rows.Next() {
		var participantID int64
		if err := rows.Scan(&participantID); err != nil {
			_ = rows.Close()
			return err
		}
		plan.remove = append(plan.remove, cardDAVParticipantBinding{personID: *resource.PersonID, participantID: participantID, owned: true})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if err := s.applyCardDAVParticipantBindingsTx(ctx, tx, plan); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`, *resource.PersonID).Scan(&revision); err != nil {
		return err
	}
	if err := s.deleteIdentityMatchCandidatesForPersonTx(ctx, tx, *resource.PersonID); err != nil {
		return err
	}
	var deletedUID string
	if err := tx.QueryRowContext(ctx,
		`DELETE FROM persons WHERE id = ? AND revision = ? RETURNING vcard_uid`,
		*resource.PersonID, revision).Scan(&deletedUID); err != nil {
		return fmt.Errorf("delete untouched CardDAV imported person: %w", err)
	}
	return retireDeletedPersonUIDTx(ctx, tx, deletedUID)
}

func (s *Store) personHasCardDAVImportedProjectionTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (bool, error) {
	var imported bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_names WHERE person_id = ? AND source = ?
		UNION ALL
		SELECT 1 FROM person_contact_points WHERE person_id = ? AND source = ?
	)`, personID, ProvenanceCardDAVImport, personID, ProvenanceCardDAVImport).Scan(&imported)
	if err != nil {
		return false, fmt.Errorf("check CardDAV imported person projection: %w", err)
	}
	return imported, nil
}

// When a remotely governed resource disappears before another mapping for the
// same imported person, carry its cleanup baseline forward. A nil baseline is
// deliberately sticky once user-owned state is observed, so removing the last
// duplicate cannot later erase that state using a newer local bind revision.
func (s *Store) transferCardDAVImportedPersonCleanupBaselineTx(
	ctx context.Context, tx *loggedTx, resource *carddavrecord.Resource, personHasUserOwnedState bool,
) error {
	if resource.PersonID == nil || resource.Governance != carddavrecord.GovernanceRemote ||
		resource.PersonRevisionAtBind == nil {
		return nil
	}
	var baseline any = *resource.PersonRevisionAtBind
	if personHasUserOwnedState {
		baseline = nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources
		SET person_revision_at_bind = ?, updated_at = `+s.dialect.Now()+`
		WHERE person_id = ?`, baseline, *resource.PersonID); err != nil {
		return fmt.Errorf("transfer CardDAV imported person cleanup baseline: %w", err)
	}
	return nil
}
