package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/vcard"
)

const (
	// CardDAVUnpublishedEnvelopeSourcePrefix namespaces vCard envelopes
	// retained locally after unpublishing a person from a specific address book
	// ("carddav-unpublished:<bookID>"), so extra address-book details survive
	// unpublish/merge/republish workflows on that book without leaking across
	// address books or colliding with active hrefs.
	CardDAVUnpublishedEnvelopeSourcePrefix = "carddav-unpublished:"

	// CardDAVUnpublishedConsumedSourcePrefix marks archived unpublished
	// envelopes that were already applied to a post-merge publication but must
	// remain intact until any referencing person merge is split.
	CardDAVUnpublishedConsumedSourcePrefix = "carddav-unpublished-consumed:"
)

func cardDAVUnpublishedSourceRef(bookID int64) string {
	return fmt.Sprintf("%s%d", CardDAVUnpublishedEnvelopeSourcePrefix, bookID)
}

func cardDAVUnpublishedConsumedSourceRef(bookID int64) string {
	return fmt.Sprintf("%s%d", CardDAVUnpublishedConsumedSourcePrefix, bookID)
}

var (
	ErrVCardResourceNotFound       = errors.New("vCard resource envelope not found")
	ErrVCardResourceInvalid        = errors.New("invalid vCard resource envelope")
	ErrVCardResourceIdentityExists = errors.New("vCard resource identity already exists")
	ErrVCardResourceWriteConflict  = errors.New("vCard resource envelope write conflict")
	ErrVCardProjectionConflict     = errors.New("vCard semantic projection changed")
)

// VCardResourceWriteConflictError reports that another writer changed a
// resource after the caller read it.
type VCardResourceWriteConflictError struct {
	SourceRef         string
	SourceResourceUID string
	ExpectedRevision  int64
}

func (e *VCardResourceWriteConflictError) Error() string {
	return fmt.Sprintf(
		"%s: source %q resource %q no longer has revision %d",
		ErrVCardResourceWriteConflict, e.SourceRef, e.SourceResourceUID,
		e.ExpectedRevision,
	)
}

func (e *VCardResourceWriteConflictError) Unwrap() error {
	return ErrVCardResourceWriteConflict
}

// VCardResourceEnvelopeRecord is one durable native resource and its database
// concurrency metadata.
type VCardResourceEnvelopeRecord struct {
	vcard.ResourceEnvelope

	ID                    int64     `json:"id"`
	PersonID              int64     `json:"person_id"`
	ProjectionFingerprint string    `json:"projection_fingerprint,omitempty"`
	Revision              int64     `json:"revision"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type VCardResourceEnvelopeInput struct {
	PersonID              int64
	ExpectedRevision      *int64
	ProjectionFingerprint string
	Envelope              vcard.ResourceEnvelope
}

// PutVCardResourceEnvelopeContext inserts a resource or replaces its complete
// envelope with optimistic concurrency. Updates never replace the original raw
// bytes captured by the first insert.
func (s *Store) PutVCardResourceEnvelopeContext(
	ctx context.Context, input VCardResourceEnvelopeInput,
) (*VCardResourceEnvelopeRecord, error) {
	if input.PersonID <= 0 {
		return nil, fmt.Errorf("%w: person ID must be positive", ErrVCardResourceInvalid)
	}
	if input.ExpectedRevision != nil && *input.ExpectedRevision <= 0 {
		return nil, fmt.Errorf("%w: expected revision must be positive", ErrVCardResourceInvalid)
	}
	envelope, err := prepareVCardEnvelope(input.Envelope)
	if err != nil {
		return nil, err
	}

	// Read-then-write: on SQLite an unrelated write that commits between
	// this transaction's reads and its first write fails it with SQLITE_BUSY
	// rather than waiting, and the retry starts over from the reads.
	return retryContendedWrite(ctx, s, "write vCard resource envelope",
		func() (*VCardResourceEnvelopeRecord, error) {
			return s.writeVCardResourceEnvelopeOnce(ctx, input, envelope)
		})
}

func (s *Store) writeVCardResourceEnvelopeOnce(
	ctx context.Context,
	input VCardResourceEnvelopeInput,
	envelope vcard.ResourceEnvelope,
) (*VCardResourceEnvelopeRecord, error) {
	var result *VCardResourceEnvelopeRecord
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		canonicalUID, err := vcardCanonicalUIDTx(ctx, tx, input.PersonID)
		if err != nil {
			return err
		}
		if envelope.CanonicalPersonUID != "" &&
			envelope.CanonicalPersonUID != canonicalUID {
			return fmt.Errorf(
				"%w: canonical UID does not match person %d",
				ErrVCardResourceInvalid, input.PersonID,
			)
		}
		envelope.CanonicalPersonUID = canonicalUID

		current, err := s.findVCardResourceEnvelopeTx(
			ctx, tx, envelope.SourceRef, envelope.SourceResourceUID,
		)
		switch {
		case errors.Is(err, ErrVCardResourceNotFound):
			result, err = s.insertVCardResourceEnvelopeTx(ctx, tx, input, envelope)
			return err
		case err != nil:
			return err
		}
		result, err = s.updateVCardResourceEnvelopeTx(ctx, tx, input, envelope, current)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// insertVCardResourceEnvelopeTx captures a resource the store has not seen.
// The insert is the one write that records the original raw bytes.
func (s *Store) insertVCardResourceEnvelopeTx(
	ctx context.Context, tx *loggedTx,
	input VCardResourceEnvelopeInput, envelope vcard.ResourceEnvelope,
) (*VCardResourceEnvelopeRecord, error) {
	if input.ExpectedRevision != nil {
		return nil, newVCardResourceWriteConflict(
			envelope.SourceRef, envelope.SourceResourceUID,
			*input.ExpectedRevision,
		)
	}
	metadata, err := vcard.MarshalResourceMetadata(envelope)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrVCardResourceInvalid, err)
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO vcard_resource_envelopes (
		person_id, canonical_person_uid, source_ref, source_resource_uid,
		href, original_raw_bytes, stored_body, resource_metadata,
		projection_fingerprint, content_hash, etag, revision,
		created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, `+s.dialect.JSONBindExpr()+`, ?, ?, ?, 1, `+
		s.dialect.Now()+`, `+s.dialect.Now()+`)
	RETURNING id`,
		input.PersonID, envelope.CanonicalPersonUID, envelope.SourceRef,
		envelope.SourceResourceUID, nullableVCardString(envelope.Href),
		envelope.OriginalRawBytes, envelope.StoredBody, string(metadata),
		nullableVCardString(input.ProjectionFingerprint),
		envelope.ContentHash, envelope.ETag,
	).Scan(&id)
	if err != nil {
		if s.dialect.IsConflictError(err) {
			return nil, ErrVCardResourceIdentityExists
		}
		return nil, fmt.Errorf("insert vCard resource envelope: %w", err)
	}
	return s.getVCardResourceEnvelopeTx(ctx, tx, id)
}

// updateVCardResourceEnvelopeTx replaces the stored envelope of a resource
// under revision compare-and-swap, keeping the raw bytes the insert captured.
// An update that would change nothing still claims the row at the expected
// revision, so success always means the caller's revision is the live one.
func (s *Store) updateVCardResourceEnvelopeTx(
	ctx context.Context, tx *loggedTx,
	input VCardResourceEnvelopeInput, envelope vcard.ResourceEnvelope,
	current *VCardResourceEnvelopeRecord,
) (*VCardResourceEnvelopeRecord, error) {
	if input.ExpectedRevision == nil {
		return nil, fmt.Errorf(
			"%w: expected revision is required for an update",
			ErrVCardResourceInvalid,
		)
	}
	if current.Revision != *input.ExpectedRevision {
		return nil, newVCardResourceWriteConflict(
			envelope.SourceRef, envelope.SourceResourceUID,
			*input.ExpectedRevision,
		)
	}
	if current.PersonID != input.PersonID {
		return nil, fmt.Errorf(
			"%w: an existing resource cannot change persons",
			ErrVCardResourceInvalid,
		)
	}
	envelope.OriginalRawBytes = append(
		[]byte(nil), current.OriginalRawBytes...,
	)
	metadata, err := vcard.MarshalResourceMetadata(envelope)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrVCardResourceInvalid, err)
	}
	if sameVCardEnvelopeRecord(
		current, input.PersonID, envelope, metadata,
		input.ProjectionFingerprint,
	) {
		// Nothing to write, but success still has to mean the caller's
		// revision is the live one. Claim the row under that revision
		// without changing it, so a replacement committed after the read
		// above fails this call exactly as it would fail a real update.
		if err := s.claimVCardResourceRevisionTx(
			ctx, tx, current.ID, envelope, *input.ExpectedRevision,
		); err != nil {
			return nil, err
		}
		return current, nil
	}
	nextRevision := *input.ExpectedRevision + 1
	if nextRevision <= 1 {
		return nil, fmt.Errorf("%w: expected revision is too large", ErrVCardResourceInvalid)
	}
	updated, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes SET
		href = ?,
		stored_body = ?, resource_metadata = `+s.dialect.JSONBindExpr()+`,
		projection_fingerprint = ?, content_hash = ?, etag = ?, revision = ?,
		updated_at = `+s.dialect.Now()+`
		WHERE id = ? AND revision = ?`,
		nullableVCardString(envelope.Href),
		envelope.StoredBody, string(metadata),
		nullableVCardString(input.ProjectionFingerprint),
		envelope.ContentHash, envelope.ETag, nextRevision,
		current.ID, *input.ExpectedRevision,
	)
	if err := s.vcardResourceCASOutcome(
		updated, err, "update vCard resource envelope",
		envelope, *input.ExpectedRevision,
	); err != nil {
		return nil, err
	}
	return s.getVCardResourceEnvelopeTx(ctx, tx, current.ID)
}

// GetVCardResourceEnvelopeContext loads one resource by its source identity.
func (s *Store) GetVCardResourceEnvelopeContext(
	ctx context.Context, sourceRef, sourceUID string,
) (*VCardResourceEnvelopeRecord, error) {
	record, err := s.scanVCardResourceEnvelope(s.db.QueryRowContext(
		ctx, vcardResourceEnvelopeSelect+
			` WHERE source_ref = ? AND source_resource_uid = ?`,
		sourceRef, sourceUID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrVCardResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get vCard resource envelope: %w", err)
	}
	return record, nil
}

func (s *Store) GetVCardResourceEnvelopeByCanonicalUIDContext(
	ctx context.Context, canonicalUID string,
) ([]VCardResourceEnvelopeRecord, error) {
	rows, err := s.db.QueryContext(
		ctx, vcardResourceEnvelopeSelect+
			` WHERE canonical_person_uid = ? ORDER BY id`,
		canonicalUID,
	)
	if err != nil {
		return nil, fmt.Errorf("list vCard resources by canonical UID: %w", err)
	}
	defer func() { _ = rows.Close() }()

	records := make([]VCardResourceEnvelopeRecord, 0)
	for rows.Next() {
		record, scanErr := s.scanVCardResourceEnvelope(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan vCard resource by canonical UID: %w", scanErr)
		}
		records = append(records, *record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate vCard resources by canonical UID: %w", err)
	}
	return records, nil
}

func (s *Store) RenderVCardResourceViewContext(
	ctx context.Context,
	sourceRef, sourceUID string,
	version vcard.Version,
) ([]byte, error) {
	record, err := s.GetVCardResourceEnvelopeContext(ctx, sourceRef, sourceUID)
	if err != nil {
		return nil, err
	}
	return record.RenderView(version)
}

func prepareVCardEnvelope(
	input vcard.ResourceEnvelope,
) (vcard.ResourceEnvelope, error) {
	envelope := input
	if strings.TrimSpace(envelope.SourceRef) == "" {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: source reference is required", ErrVCardResourceInvalid,
		)
	}
	if strings.TrimSpace(envelope.SourceResourceUID) == "" {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: source resource UID is required", ErrVCardResourceInvalid,
		)
	}
	if len(envelope.OriginalRawBytes) == 0 || len(envelope.StoredBody) == 0 {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: original and stored bodies are required",
			ErrVCardResourceInvalid,
		)
	}
	if envelope.RenderMetadata.RenderRequired {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: envelope must be prepared before persistence",
			ErrVCardResourceInvalid,
		)
	}
	parsed, err := vcard.ParseResourceEnvelope(envelope.StoredBody)
	if err != nil {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: %w", ErrVCardResourceInvalid, err,
		)
	}
	if envelope.RenderMetadata.StoredVersion != parsed.RenderMetadata.StoredVersion {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: metadata version %q does not match body version %q",
			ErrVCardResourceInvalid, envelope.RenderMetadata.StoredVersion,
			parsed.RenderMetadata.StoredVersion,
		)
	}
	if len(envelope.PropertyTree) != len(parsed.PropertyTree) {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: property tree length does not match stored body",
			ErrVCardResourceInvalid,
		)
	}
	for index := range envelope.PropertyTree {
		if !reflect.DeepEqual(
			envelope.PropertyTree[index].Property,
			parsed.PropertyTree[index].Property,
		) {
			return vcard.ResourceEnvelope{}, fmt.Errorf(
				"%w: property tree occurrence %d does not match stored body",
				ErrVCardResourceInvalid, index,
			)
		}
	}
	wantHash := vcard.ContentHash(envelope.StoredBody)
	wantETag := vcard.ETagForBody(envelope.StoredBody)
	if envelope.ContentHash != "" && envelope.ContentHash != wantHash {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: content hash does not match stored body",
			ErrVCardResourceInvalid,
		)
	}
	if envelope.ETag != "" && envelope.ETag != wantETag {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: ETag does not match stored body", ErrVCardResourceInvalid,
		)
	}
	envelope.ContentHash = wantHash
	envelope.ETag = wantETag
	if _, err := vcard.MarshalResourceMetadata(envelope); err != nil {
		return vcard.ResourceEnvelope{}, fmt.Errorf(
			"%w: %w", ErrVCardResourceInvalid, err,
		)
	}
	return envelope, nil
}

// claimVCardResourceRevisionTx asserts, with a write, that a resource row is
// still at expectedRevision. The statement changes nothing, but as a
// revision-qualified UPDATE it fails the same way a real one does when another
// writer got there first: SQLite refuses the writer lock to a transaction whose
// read snapshot is stale (SQLITE_BUSY, retried from the reads), PostgreSQL
// re-evaluates the WHERE against the replaced row and matches nothing, or under
// REPEATABLE READ reports a serialization failure. Reads alone can commit
// successfully against a row that has already moved on; this cannot.
func (s *Store) claimVCardResourceRevisionTx(
	ctx context.Context, tx *loggedTx, id int64,
	envelope vcard.ResourceEnvelope, expectedRevision int64,
) error {
	claimed, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes
		SET revision = revision
		WHERE id = ? AND revision = ?`,
		id, expectedRevision,
	)
	return s.vcardResourceCASOutcome(
		claimed, err, "claim vCard resource envelope revision",
		envelope, expectedRevision,
	)
}

// vcardResourceCASOutcome translates the result of a revision-qualified UPDATE
// on vcard_resource_envelopes. Exactly one affected row is success. Zero rows,
// or PostgreSQL's serialization failure under REPEATABLE READ, both mean
// another writer replaced the row after the caller read it, and become the
// write conflict; a unique-index violation is an identity collision. Busy
// errors pass through untranslated so retryContendedWrite restarts the
// transaction from its reads.
func (s *Store) vcardResourceCASOutcome(
	res sql.Result, err error, operation string,
	envelope vcard.ResourceEnvelope, expectedRevision int64,
) error {
	if err != nil {
		switch {
		case s.dialect.IsConflictError(err):
			return ErrVCardResourceIdentityExists
		case s.dialect.IsSerializationFailureError(err):
			return newVCardResourceWriteConflict(
				envelope.SourceRef, envelope.SourceResourceUID, expectedRevision,
			)
		}
		return fmt.Errorf("%s: %w", operation, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: count affected rows: %w", operation, err)
	}
	if affected != 1 {
		return newVCardResourceWriteConflict(
			envelope.SourceRef, envelope.SourceResourceUID, expectedRevision,
		)
	}
	return nil
}

func sameVCardEnvelopeRecord(
	current *VCardResourceEnvelopeRecord,
	personID int64,
	envelope vcard.ResourceEnvelope,
	metadata []byte,
	projectionFingerprint string,
) bool {
	currentMetadata, err := vcard.MarshalResourceMetadata(
		current.ResourceEnvelope,
	)
	return err == nil &&
		current.PersonID == personID &&
		current.CanonicalPersonUID == envelope.CanonicalPersonUID &&
		current.Href == envelope.Href &&
		bytes.Equal(current.StoredBody, envelope.StoredBody) &&
		bytes.Equal(currentMetadata, metadata) &&
		current.ProjectionFingerprint == projectionFingerprint &&
		current.ContentHash == envelope.ContentHash &&
		current.ETag == envelope.ETag
}

func vcardCanonicalUIDTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (string, error) {
	var uid string
	err := tx.QueryRowContext(
		ctx, `SELECT vcard_uid FROM persons WHERE id = ?`, personID,
	).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrPersonNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load person %d canonical vCard UID: %w", personID, err)
	}
	return uid, nil
}

func newVCardResourceWriteConflict(
	sourceRef, sourceUID string, expectedRevision int64,
) error {
	return &VCardResourceWriteConflictError{
		SourceRef: sourceRef, SourceResourceUID: sourceUID,
		ExpectedRevision: expectedRevision,
	}
}

const vcardResourceEnvelopeSelect = `SELECT
	id, person_id, canonical_person_uid, source_ref, source_resource_uid, href,
	original_raw_bytes, stored_body, resource_metadata, projection_fingerprint,
	content_hash, etag, revision, created_at, updated_at
	FROM vcard_resource_envelopes`

func (s *Store) findVCardResourceEnvelopeTx(
	ctx context.Context, tx *loggedTx, sourceRef, sourceUID string,
) (*VCardResourceEnvelopeRecord, error) {
	record, err := s.scanVCardResourceEnvelope(tx.QueryRowContext(
		ctx, vcardResourceEnvelopeSelect+
			` WHERE source_ref = ? AND source_resource_uid = ?`,
		sourceRef, sourceUID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrVCardResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find vCard resource envelope: %w", err)
	}
	return record, nil
}

// LoadCardDAVMappingPreservedStateContext returns book-scoped archived
// unpublished envelopes and initial participant contacts for a mapped person
// so conflict refresh renders the exact same local body as conflict review.
func (s *Store) LoadCardDAVMappingPreservedStateContext(
	ctx context.Context, personID, bookID int64, contactPoints []PersonContactPoint,
) ([]VCardResourceEnvelopeRecord, []CardDAVParticipantContact, error) {
	var preserved []VCardResourceEnvelopeRecord
	var initialContacts []CardDAVParticipantContact
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var loadErr error
		preserved, loadErr = s.listCardDAVUnpublishedEnvelopesTx(ctx, tx, personID, bookID)
		if loadErr != nil || len(preserved) == 0 {
			return loadErr
		}
		initialContacts, loadErr = s.initialCardDAVContactsTx(ctx, tx, personID, contactPoints)
		return loadErr
	})
	return preserved, initialContacts, err
}

func (s *Store) listCardDAVUnpublishedEnvelopesTx(
	ctx context.Context, tx *loggedTx, personID, bookID int64,
) ([]VCardResourceEnvelopeRecord, error) {
	if bookID <= 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(
		ctx, vcardResourceEnvelopeSelect+
			` WHERE person_id = ? AND source_ref = ? ORDER BY updated_at ASC, id ASC`,
		personID, cardDAVUnpublishedSourceRef(bookID),
	)
	if err != nil {
		return nil, fmt.Errorf("list preserved unpublished CardDAV envelopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	records := make([]VCardResourceEnvelopeRecord, 0)
	for rows.Next() {
		record, scanErr := s.scanVCardResourceEnvelope(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan preserved unpublished CardDAV envelope: %w", scanErr)
		}
		records = append(records, *record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate preserved unpublished CardDAV envelopes: %w", err)
	}
	return records, nil
}

func (s *Store) archiveCardDAVUnpublishedEnvelopeTx(
	ctx context.Context, tx *loggedTx, bookID int64, href string,
) error {
	sourceRef := fmt.Sprintf("carddav:%d", bookID)
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM vcard_resource_envelopes
		WHERE source_ref = ? AND source_resource_uid = ?`+s.dialect.SelectForUpdate(),
		sourceRef, href).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load CardDAV envelope for unpublish archive: %w", err)
	}
	archivedUID := fmt.Sprintf("carddav:%d:%d:%s", bookID, id, href)
	if _, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes
		SET source_ref = ?, source_resource_uid = ?, href = NULL,
		    revision = revision + 1, updated_at = `+s.dialect.Now()+`
		WHERE id = ?`,
		cardDAVUnpublishedSourceRef(bookID), archivedUID, id); err != nil {
		return fmt.Errorf("archive unpublished CardDAV envelope: %w", err)
	}
	return nil
}

// consumeCardDAVUnpublishedEnvelopesTx retires archived unpublished envelopes
// for bookID once a fresh publication commits. Envelopes referenced by an
// unsplit person merge are moved to the consumed namespace rather than deleted
// so reversing the merge can still restore each side's original card residue.
func (s *Store) consumeCardDAVUnpublishedEnvelopesTx(
	ctx context.Context, tx *loggedTx, personID, bookID int64,
) error {
	sourceRef := cardDAVUnpublishedSourceRef(bookID)
	consumedRef := cardDAVUnpublishedConsumedSourceRef(bookID)
	var hasUnsplitMerge bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_merges pm
		WHERE pm.current_person_id = ?
		  AND NOT EXISTS (
			SELECT 1 FROM person_splits ps
			WHERE ps.merge_id = pm.id AND ps.is_exact_reversal = TRUE
		  )
	)`, personID).Scan(&hasUnsplitMerge); err != nil {
		return fmt.Errorf("check unsplit person merges for CardDAV envelope consumption: %w", err)
	}
	if hasUnsplitMerge {
		if _, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes
			SET source_ref = ?, revision = revision + 1, updated_at = `+s.dialect.Now()+`
			WHERE person_id = ? AND source_ref = ?`,
			consumedRef, personID, sourceRef); err != nil {
			return fmt.Errorf("retain merge-referenced unpublished CardDAV envelopes: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vcard_resource_envelopes
		WHERE person_id = ? AND source_ref = ?`,
		personID, sourceRef); err != nil {
		return fmt.Errorf("clear consumed unpublished CardDAV envelopes: %w", err)
	}
	return nil
}

func (s *Store) getVCardResourceEnvelopeTx(
	ctx context.Context, tx *loggedTx, id int64,
) (*VCardResourceEnvelopeRecord, error) {
	record, err := s.scanVCardResourceEnvelope(tx.QueryRowContext(
		ctx, vcardResourceEnvelopeSelect+` WHERE id = ?`, id,
	))
	if err != nil {
		return nil, fmt.Errorf("get vCard resource envelope %d: %w", id, err)
	}
	return record, nil
}

func (s *Store) scanVCardResourceEnvelope(
	row scanner,
) (*VCardResourceEnvelopeRecord, error) {
	const (
		// CardDAVUnpublishedEnvelopeSourceRef identifies vCard envelopes retained
		// locally after unpublishing a person so extra address-book details survive
		// unpublish/merge/republish workflows without colliding with active hrefs.
		CardDAVUnpublishedEnvelopeSourceRef = "carddav-unpublished"
	)

	var (
		record                             VCardResourceEnvelopeRecord
		href, fingerprint                  sql.NullString
		canonicalUID, sourceRef, sourceUID string
		original, stored, raw              []byte
		storedHash, storedETag             string
	)
	if err := row.Scan(
		&record.ID, &record.PersonID, &canonicalUID,
		&sourceRef, &sourceUID, &href,
		&original, &stored, &raw, &fingerprint,
		&storedHash, &storedETag, &record.Revision,
		&record.CreatedAt, &record.UpdatedAt,
	); err != nil {
		return nil, err
	}
	metadata, err := vcard.UnmarshalResourceMetadata(raw)
	if err != nil {
		return nil, fmt.Errorf("decode vCard resource metadata: %w", err)
	}
	record.ResourceEnvelope = metadata
	record.CanonicalPersonUID = canonicalUID
	record.SourceRef = sourceRef
	record.SourceResourceUID = sourceUID
	record.Href = href.String
	record.OriginalRawBytes = append([]byte(nil), original...)
	record.StoredBody = append([]byte(nil), stored...)
	record.ContentHash = storedHash
	if storedHash != vcard.ContentHash(stored) {
		return nil, fmt.Errorf("%w: stored content hash is corrupt", ErrVCardResourceInvalid)
	}
	record.ETag = storedETag
	if storedETag != vcard.ETagForBody(stored) {
		return nil, fmt.Errorf("%w: stored ETag is corrupt", ErrVCardResourceInvalid)
	}
	record.ProjectionFingerprint = fingerprint.String
	validated, err := prepareVCardEnvelope(record.ResourceEnvelope)
	if err != nil {
		return nil, err
	}
	record.ResourceEnvelope = validated
	return &record, nil
}

func nullableVCardString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableVCardInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
