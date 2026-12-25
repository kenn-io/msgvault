package query

import (
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// PersonIdentifier is observed identity evidence from participants or
// participant_identifiers. Provenance names the canonical read model; it does
// not imply that two values are interchangeable.
// ParticipantID names which raw participant this evidence was stored against
// — for a linked cluster's person detail, identifiers span every member, so
// this is the only field that tells the caller which chip belongs to which
// member (see PersonSummary.Cluster).
type PersonIdentifier struct {
	Type                   string `json:"type"`
	Value                  string `json:"value"`
	DisplayValue           string `json:"display_value,omitempty"`
	IsPrimary              bool   `json:"is_primary"`
	Provenance             string `json:"provenance"`
	ParticipantID          int64  `json:"participant_id"`
	ServiceSlug            string `json:"service_slug,omitempty"`
	ServiceLabel           string `json:"service_label,omitempty"`
	ScopeKind              string `json:"scope_kind,omitempty"`
	ScopeValue             string `json:"scope_value,omitempty"`
	ParticipantDisplayName string `json:"participant_display_name,omitempty"`
}

// PersonClusterEdge is one participant_links edge within a person's cluster,
// as recorded by the store (the query layer has no edge data of its own —
// see internal/store/participant_links.go's LinkEdge).
type PersonClusterEdge struct {
	ParticipantA int64                    `json:"participant_a"`
	ParticipantB int64                    `json:"participant_b"`
	LinkOrigin   *PersonClusterLinkOrigin `json:"link_origin,omitempty"`
}

type PersonClusterLinkOrigin struct {
	Kind   string `json:"kind"`
	Source string `json:"source,omitempty"`
	Basis  string `json:"basis,omitempty"`
}

type PersonClusterMember struct {
	ParticipantID int64  `json:"participant_id"`
	DisplayName   string `json:"display_name,omitempty"`
	Email         string `json:"email,omitempty"`
	Phone         string `json:"phone,omitempty"`
}

// PersonCluster describes the identity-link cluster a person detail belongs
// to. CanonicalID is the cluster's smallest member ID, matching the store's
// link-graph convention (see ParticipantClusters/rebuildClusterAsStar in
// internal/store/participant_links.go). Populated only when the requested
// participant is linked to at least one other participant; a nil Cluster on
// PersonSummary means the participant is unlinked.
type PersonCluster struct {
	CanonicalID int64                 `json:"canonical_id"`
	MemberIDs   []int64               `json:"member_ids"`
	Edges       []PersonClusterEdge   `json:"edges"`
	Members     []PersonClusterMember `json:"members,omitempty"`
}

// PersonProfile references the durable curated person (see /api/v1/people)
// covering this detail's identity cluster, when one has been promoted.
// Revision is the person's optimistic-concurrency counter, so clients can
// PATCH or DELETE the profile straight from a detail view. Populated at the
// HTTP layer from the live store, like PersonSummary.Cluster. The cache
// carries curated labels only, never profile revisions.
type PersonProfile struct {
	ID          int64   `json:"id"`
	DisplayName *string `json:"display_name,omitzero" nullable:"false"`
	Revision    int64   `json:"revision"`
}

type SourceCount struct {
	SourceType string `json:"source_type"`
	Count      int64  `json:"count"`
}

type PersonSearchRequest struct {
	Explore ExploreRequest `json:"explore"`
	Query   string         `json:"query,omitempty"`
	Sort    SortSpec       `json:"sort"`
	Page    PageSpec       `json:"page"`
}

type PersonSummary struct {
	store.SenderCeilingReadout

	ID                             int64              `json:"id"`
	DisplayLabel                   string             `json:"display_label"`
	DisplayName                    string             `json:"display_name,omitempty"`
	PartialLabel                   bool               `json:"partial_label"`
	Identifiers                    []PersonIdentifier `json:"identifiers"`
	ActivityCount                  int64              `json:"activity_count"`
	MeetingCount                   int64              `json:"meeting_count"`
	FileCount                      int64              `json:"file_count"`
	CurrentRelationshipTemperature int                `json:"current_relationship_temperature"`
	PeakRelationshipTemperature    int                `json:"peak_relationship_temperature"`
	PeakRelationshipYear           int                `json:"peak_relationship_year"`
	SourceCounts                   []SourceCount      `json:"source_counts"`
	FirstAt                        time.Time          `json:"first_at,omitzero"`
	LastAt                         time.Time          `json:"last_at,omitzero"`
	CacheRevision                  string             `json:"cache_revision"`
	Cluster                        *PersonCluster     `json:"cluster,omitzero" nullable:"false"`
	Profile                        *PersonProfile     `json:"profile,omitzero" nullable:"false"`
	// SharedProfile marks a list row whose saved person also covers another row.
	SharedProfile bool `json:"shared_profile,omitempty"`
}

// CanonicalID returns the ID of the contact's identity cluster, or its own ID
// when it has no linked aliases.
func (p PersonSummary) CanonicalID() int64 {
	if p.Cluster != nil {
		return p.Cluster.CanonicalID
	}
	return p.ID
}

type PersonSearchResponse struct {
	Rows             []PersonSummary  `json:"rows"`
	TotalCount       int64            `json:"total_count"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}

type DomainSearchRequest struct {
	Explore ExploreRequest `json:"explore"`
	Query   string         `json:"query,omitempty"`
	Sort    SortSpec       `json:"sort"`
	Page    PageSpec       `json:"page"`
}

type DomainSummary struct {
	Domain        string        `json:"domain"`
	ActivityCount int64         `json:"activity_count"`
	PersonCount   int64         `json:"person_count"`
	FileCount     int64         `json:"file_count"`
	SourceCounts  []SourceCount `json:"source_counts"`
	FirstAt       time.Time     `json:"first_at"`
	LastAt        time.Time     `json:"last_at"`
	CacheRevision string        `json:"cache_revision"`
}

type DomainSearchResponse struct {
	Rows             []DomainSummary  `json:"rows"`
	TotalCount       int64            `json:"total_count"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}
