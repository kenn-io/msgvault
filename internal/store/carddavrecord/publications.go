package carddavrecord

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/vcard"
)

// InferenceExportState records the revision of inferred information
// that can change a person's published CardDAV representation. A missing row
// is the zero state.
type InferenceExportState struct {
	PersonID                     int64
	InferenceRevision            int64
	ApprovedRevision             int64
	ApprovedConnectionGeneration *int64
	ApprovedAddressBookID        *int64
	ApprovedVCardVersion         vcard.Version
}

type MutationOperation string

const (
	MutationCreate MutationOperation = "create"
	MutationUpdate MutationOperation = "update"
	MutationDelete MutationOperation = "delete"
)

var (
	ErrPublicationNotFound = errors.New("CardDAV publication not found")
	ErrPublicationPending  = errors.New("CardDAV publication mutation is pending")
	ErrPublicationChanged  = errors.New("CardDAV publication changed since it was read")
	ErrPublicationMismatch = errors.New("CardDAV canonical resource does not match publication intent")
	ErrResourceAmbiguous   = errors.New("multiple CardDAV resources are mapped to this person")
	ErrNoWriteTarget       = errors.New("CardDAV write target is unavailable")
	ErrRetryAfter          = errors.New("CardDAV account is throttled")
)

// RetryAfterError preserves the owning account's gate at the point a
// transaction or preflight rejects work. Callers need no second account lookup.
type RetryAfterError struct {
	AccountID int64
	Until     time.Time
}

type Publication struct {
	ConflictOwned             bool
	OutgoingEnvelopeMetadata  []byte
	ApprovedBodySHA256        *string
	ApprovedInferenceRevision *int64
	ApprovedMutationRevision  *int64
	PersonID                  int64
	Desired                   bool
	AddressBookID             int64
	Href                      string
	PendingOperation          MutationOperation
	OutgoingBody              []byte
	OutgoingSemanticHash      string
	LocalHash                 string
	RemoteETag                string
	ConnectionGeneration      int64
	BookSyncRevision          int64
	MappingRevision           int64
	PreviousMappingRevision   int64
	CreateRecoveryUsed        bool
	MutationRevision          int64
	PendingStartedAt          *time.Time
	RecoveryOnly              bool
	Noop                      bool
	ResolutionConflictID      int64
	// ExpectedConflictReviewRevision, when set, is the conflict revision an
	// owner approved; recovery refuses any other. It is never stored.
	ExpectedConflictReviewRevision *int64
	// ExpectedAddressBookID, when nonzero, is the book an owner approved
	// unpublishing from; recovery refuses any other. It is never stored.
	ExpectedAddressBookID int64
}

const autoPublishCandidates = ` FROM persons p CROSS JOIN carddav_address_books b
	WHERE b.is_write_target = TRUE AND b.is_subscribed = TRUE AND b.publish_policy = 'all'
	AND NOT EXISTS (SELECT 1 FROM carddav_publications WHERE person_id = p.id)
	AND NOT EXISTS (SELECT 1 FROM carddav_publication_optouts WHERE address_book_id = b.id AND person_id = p.id)`

// A competing edit can come from a different book. An ambiguous imported
// card has candidates instead of a person mapping until someone resolves it.
const publicationHeld = `EXISTS (
    SELECT 1 FROM carddav_resources r JOIN carddav_conflicts c
    ON c.address_book_id = r.address_book_id AND c.href = r.href
    WHERE r.person_id = p.id AND c.status = 'unresolved'
) OR EXISTS (
    SELECT 1 FROM identity_match_candidates
    WHERE left_kind = 'carddav_resource' AND right_kind = 'person' AND right_id = p.id
    AND state IN ('candidate', 'conflict')
)`

// ReviewRequired reports whether this account, book, and effective vCard
// publication version have approval for the current inference revision. A zero
// revision needs no approval scope.
func (state InferenceExportState) ReviewRequired(generation, bookID int64, publicationVersion vcard.Version) bool {
	return state.InferenceRevision > 0 && (state.ApprovedRevision != state.InferenceRevision ||
		state.ApprovedConnectionGeneration == nil || *state.ApprovedConnectionGeneration != generation ||
		state.ApprovedAddressBookID == nil || *state.ApprovedAddressBookID != bookID ||
		publicationVersion == "" || state.ApprovedVCardVersion != publicationVersion)
}

func BodySHA256(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (e *RetryAfterError) Error() string { return ErrRetryAfter.Error() }

func (e *RetryAfterError) Unwrap() error { return ErrRetryAfter }

func SetRetryAfter(
	ctx context.Context, q dbcore.Querier, retryAfter time.Time, accountID int64, now string,
) error {
	if accountID <= 0 {
		return errors.New("CardDAV account ID must be positive")
	}
	gate := retryAfter.UTC()
	_, err := q.ExecContext(ctx, `INSERT INTO carddav_retry_gate (account_id, retry_after_at, updated_at)
		VALUES (?, ?, `+now+`) ON CONFLICT(account_id) DO UPDATE SET
		retry_after_at = CASE
			WHEN carddav_retry_gate.retry_after_at < excluded.retry_after_at THEN excluded.retry_after_at
			ELSE carddav_retry_gate.retry_after_at
		END,
		updated_at = `+now, accountID, gate)
	return err
}

func AutoPublishEligible(ctx context.Context, q dbcore.Querier, bookID, personID int64) (bool, error) {
	var eligible bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1`+autoPublishCandidates+`
		AND b.id = ? AND p.id = ? AND NOT (`+publicationHeld+`))`, bookID, personID).Scan(&eligible)
	return eligible, err
}

func GetRetryAfter(ctx context.Context, queryer dbcore.Querier, accountID int64) (*time.Time, error) {
	if accountID <= 0 {
		return nil, errors.New("CardDAV account ID must be positive")
	}
	var value sql.NullTime
	err := queryer.QueryRowContext(ctx, `SELECT retry_after_at FROM carddav_retry_gate WHERE account_id = ?`, accountID).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // No retry-gate row means synchronization is not throttled.
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV retry gate: %w", err)
	}
	if !value.Valid {
		return nil, nil //nolint:nilnil // A cleared nullable gate is equivalent to no throttle.
	}
	gate := value.Time.UTC()
	return &gate, nil
}

func GetPublication(
	ctx context.Context, queryer dbcore.Querier, personID int64, suffix string,
) (*Publication, error) {
	var result Publication
	var bookID, generation, bookRevision, mappingRevision, previousMapping sql.NullInt64
	var href, operation, outgoingHash, localHash, remoteETag sql.NullString
	var approvedBody sql.NullString
	var approvedInference, approvedMutation sql.NullInt64
	var outgoing []byte
	var pendingAt sql.NullTime
	err := queryer.QueryRowContext(ctx, `SELECT person_id, desired, address_book_id, href,
		pending_operation, outgoing_body, outgoing_semantic_hash, local_hash,
		remote_etag, connection_generation, book_sync_revision, mapping_revision,
		previous_mapping_revision, create_recovery_used, mutation_revision,
		pending_started_at, approved_body_sha256, approved_inference_revision, approved_mutation_revision, outgoing_envelope_metadata FROM carddav_publications WHERE person_id = ?`+suffix, personID).Scan(
		&result.PersonID, &result.Desired, &bookID, &href, &operation, &outgoing,
		&outgoingHash, &localHash, &remoteETag, &generation, &bookRevision,
		&mappingRevision, &previousMapping, &result.CreateRecoveryUsed,
		&result.MutationRevision, &pendingAt, &approvedBody, &approvedInference, &approvedMutation, &result.OutgoingEnvelopeMetadata)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPublicationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get CardDAV publication: %w", err)
	}
	if approvedBody.Valid {
		result.ApprovedBodySHA256 = &approvedBody.String
	}
	result.ApprovedInferenceRevision = nullInt64(approvedInference)
	result.ApprovedMutationRevision = nullInt64(approvedMutation)
	result.AddressBookID, result.Href = bookID.Int64, href.String
	result.PendingOperation = MutationOperation(operation.String)
	result.OutgoingBody = append([]byte(nil), outgoing...)
	result.OutgoingSemanticHash, result.LocalHash, result.RemoteETag = outgoingHash.String, localHash.String, remoteETag.String
	result.ConnectionGeneration, result.BookSyncRevision = generation.Int64, bookRevision.Int64
	result.MappingRevision, result.PreviousMappingRevision = mappingRevision.Int64, previousMapping.Int64
	if pendingAt.Valid {
		value := pendingAt.Time.UTC()
		result.PendingStartedAt = &value
	}
	return &result, nil
}

func (p *Publication) HasExactBodyApproval() bool {
	return p != nil && p.ApprovedBodySHA256 != nil && p.ApprovedInferenceRevision != nil && p.ApprovedMutationRevision != nil &&
		*p.ApprovedMutationRevision == p.MutationRevision && *p.ApprovedBodySHA256 == BodySHA256(p.OutgoingBody)
}

// ListAutoPublishPersonIDs returns the people an account's write target would
// enroll by itself.
func ListAutoPublishPersonIDs(ctx context.Context, q dbcore.Querier, accountID int64) ([]int64, error) {
	return dbcore.QueryIDs(ctx, q, nil, `SELECT p.id`+autoPublishCandidates+`
		AND b.account_id = ? AND NOT (`+publicationHeld+`) ORDER BY p.id`, accountID)
}

func nullInt64(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	return &value.Int64
}
