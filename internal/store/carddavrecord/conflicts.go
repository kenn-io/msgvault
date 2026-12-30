package carddavrecord

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

// ConflictIntentV1 is a persistence format, deliberately separate from
// the runtime publication plan. Approval scope never changes during recovery.
type ConflictIntentV1 struct {
	Version                   int               `json:"version"`
	PersonID                  int64             `json:"person_id"`
	AddressBookID             int64             `json:"address_book_id"`
	Href                      string            `json:"href"`
	Operation                 MutationOperation `json:"operation"`
	Body                      []byte            `json:"body"`
	SemanticHash              string            `json:"semantic_hash"`
	LocalHash                 string            `json:"local_hash"`
	EnvelopeMetadata          []byte            `json:"envelope_metadata"`
	BodySHA256                string            `json:"body_sha256"`
	InferenceRevision         int64             `json:"inference_revision"`
	AuthorizationGeneration   int64             `json:"authorization_generation"`
	AuthorizationBookRevision int64             `json:"authorization_book_revision"`
	ConnectionGeneration      int64             `json:"connection_generation"`
	BookSyncRevision          int64             `json:"book_sync_revision"`
	MappingRevision           int64             `json:"mapping_revision"`
	PreviousMappingRevision   int64             `json:"previous_mapping_revision"`
	MutationRevision          int64             `json:"mutation_revision"`
	RemoteETag                string            `json:"remote_etag"`
	StartedAt                 time.Time         `json:"started_at"`
}

const MaxConflictSnapshotBytes = 32 << 20

type ConflictStatus string

const (
	ConflictUnresolved ConflictStatus = "unresolved"
	ConflictResolved   ConflictStatus = "resolved"
)

type ConflictResolution string

const (
	ResolutionKeepLocal  ConflictResolution = "keep_local"
	ResolutionKeepRemote ConflictResolution = "keep_remote"
)

var (
	ErrConflictNotFound   = errors.New("CardDAV conflict not found")
	ErrConflictStale      = errors.New("CardDAV conflict is stale or already resolved")
	ErrConflictTooLarge   = errors.New("CardDAV conflict snapshots exceed 32 MiB")
	ErrConflictResolution = errors.New("invalid CardDAV conflict resolution")
	ErrRemoteProtected    = errors.New("remote card would overwrite a protected value")
	ErrRemoteInvalid      = errors.New("remote card cannot be published safely")
)

type Conflict struct {
	ReviewRevision                 int64
	LocalInferenceRevision         *int64
	ApprovedLocalBodySHA256        *string
	ApprovedLocalInferenceRevision *int64
	ApprovedConflictRevision       *int64
	LocalEnvelopeMetadata          []byte
	LocalMutationIntent            []byte
	ID                             int64
	AddressBookID                  int64
	Href                           string
	BaseLocalHash                  string
	LocalHash                      string
	BaseRemoteHash                 string
	BaseRemoteETag                 string
	RemoteETag                     string
	MappingRevision                int64
	LocalBody                      []byte
	RemoteBody                     []byte
	LocalTombstone                 bool
	RemoteTombstone                bool
	PendingOperation               MutationOperation
	ConnectionGeneration           int64
	BookSyncRevision               int64
	PreviousMappingRevision        int64
	PendingStartedAt               *time.Time
	Status                         ConflictStatus
	Resolution                     ConflictResolution
	ResolvedAt                     *time.Time
	CreatedAt                      time.Time
	UpdatedAt                      time.Time
}

type ConflictCapture struct {
	ExpectedPersonID        int64
	AddressBookID           int64
	Href                    string
	ExpectedMappingRevision int64
	BaseLocalHash           string
	LocalHash               string
	BaseRemoteHash          string
	BaseRemoteETag          string
	RemoteETag              string
	LocalBody               []byte
	RemoteBody              []byte
	LocalTombstone          bool
	RemoteTombstone         bool
}

type ConflictIdentity struct {
	AddressBookID int64
	Href          string
}

const ConflictColumns = `id, address_book_id, href, base_local_hash, local_hash,
	base_remote_hash, base_remote_etag, remote_etag, mapping_revision,
	local_body, remote_body, local_tombstone, remote_tombstone, pending_operation,
	connection_generation, book_sync_revision, previous_mapping_revision, pending_started_at, status,
	resolution, resolved_at, created_at, updated_at, review_revision, local_inference_revision, approved_local_body_sha256, approved_local_inference_revision, approved_conflict_revision, local_envelope_metadata, local_mutation_intent`

// LocalMutationPublication decodes the exact conflict-owned operation for
// execution or recovery; it never renders from the current person snapshot.
func (c *Conflict) LocalMutationPublication() (*Publication, error) {
	if len(c.LocalMutationIntent) == 0 {
		return nil, ErrPublicationNotFound
	}
	var intent ConflictIntentV1
	if err := json.Unmarshal(c.LocalMutationIntent, &intent); err != nil {
		return nil, fmt.Errorf("decode CardDAV conflict intent: %w", err)
	}
	if intent.Version != 1 ||
		intent.PersonID <= 0 ||
		intent.AddressBookID != c.AddressBookID ||
		intent.Href != c.Href ||
		(intent.Operation != MutationCreate && intent.Operation != MutationUpdate) ||
		len(intent.Body) == 0 ||
		intent.BodySHA256 != BodySHA256(intent.Body) ||
		intent.MappingRevision <= 0 ||
		intent.MutationRevision <= 0 {
		return nil, ErrInvalidPlan
	}
	return &Publication{
		ConflictOwned:             true,
		ResolutionConflictID:      c.ID,
		PersonID:                  intent.PersonID,
		AddressBookID:             intent.AddressBookID,
		Href:                      intent.Href,
		PendingOperation:          intent.Operation,
		OutgoingBody:              intent.Body,
		OutgoingSemanticHash:      intent.SemanticHash,
		LocalHash:                 intent.LocalHash,
		OutgoingEnvelopeMetadata:  intent.EnvelopeMetadata,
		ApprovedBodySHA256:        &intent.BodySHA256,
		ApprovedInferenceRevision: &intent.InferenceRevision,
		ApprovedMutationRevision:  &intent.MutationRevision,
		ConnectionGeneration:      intent.ConnectionGeneration,
		BookSyncRevision:          intent.BookSyncRevision,
		MappingRevision:           intent.MappingRevision,
		PreviousMappingRevision:   intent.PreviousMappingRevision,
		MutationRevision:          intent.MutationRevision,
		RemoteETag:                intent.RemoteETag,
		PendingStartedAt:          &intent.StartedAt,
	}, nil
}

func GetConflictIdentity(
	ctx context.Context, q dbcore.Querier, conflictID int64,
) (ConflictIdentity, error) {
	var identity ConflictIdentity
	err := q.QueryRowContext(ctx, `SELECT address_book_id, href
		FROM carddav_conflicts WHERE id = ?`, conflictID).Scan(
		&identity.AddressBookID, &identity.Href)
	if errors.Is(err, sql.ErrNoRows) {
		return ConflictIdentity{}, ErrConflictNotFound
	}
	if err != nil {
		return ConflictIdentity{}, fmt.Errorf("get CardDAV conflict identity: %w", err)
	}
	return identity, nil
}

func LockConflictBook(
	ctx context.Context, q dbcore.Querier, addressBookID int64, suffix string,
) (AddressBook, error) {
	var book AddressBook
	err := q.QueryRowContext(ctx, `SELECT id, account_id, canonical_url,
		is_write_target, is_subscribed, is_lookup_source, chat_handles, sync_revision,
		can_create, can_update, can_delete
		FROM carddav_address_books WHERE id = ?`+
		suffix, addressBookID).Scan(
		&book.ID, &book.AccountID, &book.CanonicalURL,
		&book.IsWriteTarget, &book.IsSubscribed, &book.IsLookupSource, &book.IsChatHandles, &book.SyncRevision,
		&book.CanCreate, &book.CanUpdate, &book.CanDelete)
	if errors.Is(err, sql.ErrNoRows) {
		return AddressBook{}, ErrConflictStale
	}
	if err != nil {
		return AddressBook{}, fmt.Errorf("lock CardDAV conflict book: %w", err)
	}
	return book, nil
}

func BookAllowsMutation(book AddressBook, operation MutationOperation) bool {
	if !book.IsSubscribed {
		return false
	}
	var capability *bool
	switch operation {
	case MutationCreate:
		capability = book.CanCreate
	case MutationUpdate:
		capability = book.CanUpdate
	case MutationDelete:
		capability = book.CanDelete
	default:
		return false
	}
	// A missing privilege advertisement is not a denial. The remote mutation
	// still enforces capability through its HTTP result.
	return capability == nil || *capability
}

// RemoteChanged reports whether the card in the address book is another one than
// the user compared, so that their choice does not apply to it.
func (c *Conflict) RemoteChanged(etag string, tombstone bool) bool {
	return tombstone != c.RemoteTombstone || !tombstone && etag != c.RemoteETag
}

func ValidatePendingTombstone(
	ctx context.Context, q dbcore.Querier, conflict *Conflict, suffix string,
) (*Resource, error) {
	if conflict == nil || conflict.Status != ConflictUnresolved ||
		!conflict.LocalTombstone || conflict.PendingOperation != MutationDelete ||
		conflict.ConnectionGeneration <= 0 || conflict.BookSyncRevision < 0 ||
		conflict.PreviousMappingRevision <= 0 || conflict.MappingRevision <= conflict.PreviousMappingRevision {
		return nil, ErrConflictStale
	}
	mapping, err := FindResource(ctx, q, conflict.AddressBookID, conflict.Href, suffix)
	if err != nil || mapping.MappingRevision != conflict.MappingRevision {
		return nil, ErrConflictStale
	}
	if err := ValidateTombstoneMapping(ctx, q, conflict, mapping, suffix); err != nil {
		return nil, err
	}
	return mapping, nil
}

func ValidateTombstoneMapping(
	ctx context.Context, q dbcore.Querier, conflict *Conflict, mapping *Resource, suffix string,
) error {
	if conflict == nil || mapping == nil || mapping.AddressBookID != conflict.AddressBookID ||
		mapping.Href != conflict.Href {
		return ErrConflictStale
	}
	if mapping.PersonID == nil {
		return nil
	}
	publication, err := GetPublication(ctx, q, *mapping.PersonID,
		suffix)
	if errors.Is(err, ErrPublicationNotFound) {
		return ErrConflictStale
	}
	if err != nil {
		return err
	}
	if publication.Desired || publication.PendingOperation != "" ||
		publication.AddressBookID != conflict.AddressBookID || publication.Href != conflict.Href {
		return ErrConflictStale
	}
	return nil
}

func GetConflict(
	ctx context.Context, queryer dbcore.Querier, id int64, suffix string,
) (*Conflict, error) {
	conflict, err := ScanConflict(queryer.QueryRowContext(ctx,
		`SELECT `+ConflictColumns+` FROM carddav_conflicts WHERE id = ?`+suffix, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrConflictNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load CardDAV conflict: %w", err)
	}
	return conflict, nil
}

func ScanConflict(row dbcore.Scanner) (*Conflict, error) {
	var conflict Conflict
	var remoteETag, resolution sql.NullString
	var pendingOperation sql.NullString
	var connectionGeneration, bookSyncRevision, previousMappingRevision sql.NullInt64
	var localBody, remoteBody []byte
	var localInference, approvedInference, approvedRevision sql.NullInt64
	var approvedBody sql.NullString
	var pendingStartedAt, resolvedAt sql.NullTime
	if err := row.Scan(&conflict.ID, &conflict.AddressBookID, &conflict.Href,
		&conflict.BaseLocalHash, &conflict.LocalHash, &conflict.BaseRemoteHash, &conflict.BaseRemoteETag,
		&remoteETag, &conflict.MappingRevision, &localBody, &remoteBody,
		&conflict.LocalTombstone, &conflict.RemoteTombstone, &pendingOperation,
		&connectionGeneration, &bookSyncRevision, &previousMappingRevision, &pendingStartedAt,
		&conflict.Status,
		&resolution, &resolvedAt, &conflict.CreatedAt, &conflict.UpdatedAt, &conflict.ReviewRevision, &localInference, &approvedBody, &approvedInference, &approvedRevision, &conflict.LocalEnvelopeMetadata, &conflict.LocalMutationIntent); err != nil {
		return nil, err
	}
	conflict.LocalInferenceRevision = nullInt64(localInference)
	conflict.ApprovedLocalInferenceRevision = nullInt64(approvedInference)
	conflict.ApprovedConflictRevision = nullInt64(approvedRevision)
	if approvedBody.Valid {
		conflict.ApprovedLocalBodySHA256 = &approvedBody.String
	}
	conflict.RemoteETag = remoteETag.String
	conflict.PendingOperation = MutationOperation(pendingOperation.String)
	conflict.ConnectionGeneration = connectionGeneration.Int64
	conflict.BookSyncRevision = bookSyncRevision.Int64
	conflict.PreviousMappingRevision = previousMappingRevision.Int64
	if pendingStartedAt.Valid {
		value := pendingStartedAt.Time.UTC()
		conflict.PendingStartedAt = &value
	}
	conflict.Resolution = ConflictResolution(resolution.String)
	conflict.LocalBody = append([]byte(nil), localBody...)
	conflict.RemoteBody = append([]byte(nil), remoteBody...)
	if resolvedAt.Valid {
		value := resolvedAt.Time.UTC()
		conflict.ResolvedAt = &value
	}
	return &conflict, nil
}

// ReviewRevisionMatches reports whether a locked conflict still
// has the review revision a caller approved, when the caller sent one.
func ReviewRevisionMatches(conflict *Conflict, expected *int64) bool {
	return expected == nil || conflict.ReviewRevision == *expected
}

func (c *Conflict) HasExactLocalApproval(state InferenceExportState, generation, bookRevision int64) bool {
	return c.ApprovedLocalBodySHA256 != nil && c.ApprovedLocalInferenceRevision != nil && c.ApprovedConflictRevision != nil && c.LocalInferenceRevision != nil &&
		*c.ApprovedLocalBodySHA256 == BodySHA256(c.LocalBody) && *c.ApprovedLocalInferenceRevision == state.InferenceRevision && *c.LocalInferenceRevision == state.InferenceRevision && *c.ApprovedConflictRevision == c.ReviewRevision && c.ConnectionGeneration == generation && c.BookSyncRevision == bookRevision
}
