package carddavrecord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

type MappingStatus string

const (
	MappingMapped    MappingStatus = "mapped"
	MappingUnbound   MappingStatus = "unbound"
	MappingAmbiguous MappingStatus = "ambiguous"
)

type Governance string

const (
	GovernanceRemote Governance = "remote"
	GovernanceLocal  Governance = "local"
	GovernanceNone   Governance = "none"
)

var (
	ErrResourceNotFound = errors.New("CardDAV resource not found")
	ErrStalePlan        = errors.New("CardDAV sync plan is stale")
	ErrInvalidPlan      = errors.New("invalid CardDAV sync plan")
)

type Resource struct {
	ID                   int64
	AddressBookID        int64
	Href                 string
	RemoteUID            string
	RemoteETag           string
	RemoteBody           []byte
	RemoteSemanticHash   string
	LocalHash            string
	MappingStatus        MappingStatus
	MappingRevision      int64
	Governance           Governance
	LocallyPublished     bool
	PersonID             *int64
	PersonRevisionAtBind *int64
	OwnsDisplayName      bool
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// RemoteResource is one complete network result. Contact values are
// already decoded from the same body and are used only for safe person
// binding; RemoteBody remains the authoritative lossless payload.
type RemoteResource struct {
	Href         string
	PreviousHref string
	RemoteUID    string
	RemoteETag   string
	RemoteBody   []byte
	SemanticHash string
	DisplayName  string
	Emails       []string
	Phones       []string
	// EquivalentLocalHash is sync-plan evidence that the current local
	// projection and this remote body have the same CardDAV semantic hash.
	EquivalentLocalHash string
	// EquivalentLocalBody and EquivalentLocalMetadata are that local
	// projection and its ownership metadata. A published card rebinds them onto
	// the remote body so values both sides changed alike keep their local owner.
	EquivalentLocalBody     []byte
	EquivalentLocalMetadata []byte
}

type SyncPlan struct {
	AddressBookID        int64
	ConnectionGeneration int64
	SyncRevision         int64
	ReplaceAll           bool
	NextSyncToken        string
	Upserts              []RemoteResource
	RemovedHrefs         []string
	// SkippedHrefs are contacts the server still has but this sync could not
	// use. They keep their stored state, also when ReplaceAll is set.
	SkippedHrefs           []string
	Conflicts              []ConflictCapture
	CompletesFullReconcile bool
}

// ImportedProvenance is the source recorded on person values that came from a
// CardDAV resource.
const ImportedProvenance = "carddav_import"

// ImportedSourceFilter selects person values imported from one resource. Bind
// the person ID, ImportedProvenance, the book's source ref and the href.
const ImportedSourceFilter = `person_id = ? AND source = ? AND source_ref = ? AND source_resource_uid = ?`

const ResourceSelect = `SELECT id, address_book_id, href, remote_uid,
	remote_etag, remote_body, remote_semantic_hash, local_hash, mapping_status,
	mapping_revision, governance, locally_published, person_id, person_revision_at_bind, owns_display_name,
	created_at, updated_at FROM carddav_resources`

func HasImportedNameHistory(ctx context.Context, q dbcore.Querier, bookID, personID int64, href string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_names WHERE `+ImportedSourceFilter+`)`,
		personID, ImportedProvenance, fmt.Sprintf("carddav:%d", bookID), href).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("load CardDAV imported-name history: %w", err)
	}
	return found, nil
}

func FindResourceForPerson(
	ctx context.Context, queryer dbcore.Querier,
	bookID, personID int64, suffix string,
) (*Resource, error) {
	var count int
	if err := queryer.QueryRowContext(ctx, `SELECT COUNT(*) FROM carddav_resources
		WHERE address_book_id = ? AND person_id = ?`, bookID, personID).Scan(&count); err != nil {
		return nil, fmt.Errorf("count CardDAV resources for person: %w", err)
	}
	if count > 1 {
		return nil, ErrResourceAmbiguous
	}
	resource, err := ScanResource(queryer.QueryRowContext(ctx,
		ResourceSelect+` WHERE address_book_id = ? AND person_id = ?`+suffix,
		bookID, personID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find CardDAV resource for person: %w", err)
	}
	return resource, nil
}

func FindResource(
	ctx context.Context, q dbcore.Querier, bookID int64, href, suffix string,
) (*Resource, error) {
	resource, err := ScanResource(q.QueryRowContext(ctx,
		ResourceSelect+` WHERE address_book_id = ? AND href = ?`+
			suffix, bookID, href))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResourceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("find CardDAV resource: %w", err)
	}
	return resource, nil
}

func ScanResource(row dbcore.Scanner) (*Resource, error) {
	var resource Resource
	var uid sql.NullString
	var personID, personRevision sql.NullInt64
	if err := row.Scan(&resource.ID, &resource.AddressBookID, &resource.Href, &uid,
		&resource.RemoteETag, &resource.RemoteBody, &resource.RemoteSemanticHash,
		&resource.LocalHash, &resource.MappingStatus, &resource.MappingRevision,
		&resource.Governance, &resource.LocallyPublished, &personID, &personRevision, &resource.OwnsDisplayName,
		&resource.CreatedAt, &resource.UpdatedAt); err != nil {
		return nil, err
	}
	resource.RemoteUID = uid.String
	if personID.Valid {
		resource.PersonID = &personID.Int64
	}
	if personRevision.Valid {
		resource.PersonRevisionAtBind = &personRevision.Int64
	}
	resource.RemoteBody = append([]byte(nil), resource.RemoteBody...)
	return &resource, nil
}
