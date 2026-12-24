package query

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/store"
)

const (
	maxPeopleSearchLimit      = 500
	identityDisplayLabelField = "display_label"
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

// observedIdentifiersJSONSQL keeps stored identifiers over matching fields on
// the same participant. Strip phone formatting only for comparison: search and
// copy use the archived spelling, including optional trunk prefixes like (0).
func observedIdentifiersJSONSQL(participants, identifiers, memberFilter string) string {
	phone := store.StrippedPhoneSQL("trim(coalesce(raw.phone_number, ''))")
	storedPhone := store.StrippedPhoneSQL("trim(coalesce(pi.identifier_value, ''))")
	return `COALESCE(CAST((SELECT to_json(list(struct_pack(
		type := obs.type, value := obs.value, display_value := obs.display_value,
		is_primary := obs.is_primary, provenance := obs.provenance, participant_id := obs.participant_id)
		ORDER BY obs.is_primary DESC, obs.type, obs.value, obs.participant_id)) FROM (
		SELECT pi.identifier_type AS type, pi.identifier_value AS value, pi.display_value,
			pi.is_primary, 'participant_identifiers' AS provenance, try_cast(pi.participant_id AS BIGINT) AS participant_id
		FROM ` + identifiers + ` pi
		UNION ALL
		SELECT 'email', lower(trim(raw.email_address)), '', true, 'participants', try_cast(raw.id AS BIGINT)
		FROM ` + participants + ` raw WHERE trim(coalesce(raw.email_address, '')) <> '' AND NOT ` + identityindex.RoomDomainSQL("lower(coalesce(raw.domain, ''))") + `
		AND NOT EXISTS (SELECT 1 FROM ` + identifiers + ` pi WHERE try_cast(pi.participant_id AS BIGINT) = try_cast(raw.id AS BIGINT)
			AND pi.identifier_type = 'email'
			AND lower(trim(pi.identifier_value)) = lower(trim(raw.email_address)))
		UNION ALL
		SELECT 'phone', trim(raw.phone_number), '', true, 'participants', try_cast(raw.id AS BIGINT)
		FROM ` + participants + ` raw WHERE trim(coalesce(raw.phone_number, '')) <> '' AND NOT ` + identityindex.RoomDomainSQL("lower(coalesce(raw.domain, ''))") + `
		AND NOT EXISTS (SELECT 1 FROM ` + identifiers + ` pi WHERE try_cast(pi.participant_id AS BIGINT) = try_cast(raw.id AS BIGINT)
			AND pi.identifier_type = 'phone'
			AND ` + storedPhone + ` = ` + phone + `)
	) obs WHERE ` + memberFilter + `) AS VARCHAR), '[]')`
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

func (e *DuckDBEngine) SearchPeople(ctx context.Context, request PersonSearchRequest) (*PersonSearchResponse, error) {
	return e.searchPeople(ctx, request)
}

// GetPerson returns one participant's analytical summary. clusterMemberIDs,
// when it has two or more entries, widens the whole summary to span every
// listed participant: Identifiers carry each member's own ParticipantID, and
// the row metrics (ActivityCount, FileCount, SourceCounts, FirstAt/LastAt)
// aggregate activity owned by any member — matching what the cluster-aware
// relationship timeline and files search report for the same identity. The
// caller (the person-detail HTTP handler) resolves cluster membership from
// the store and passes it in, keeping this query layer free of a store
// dependency. A nil/single-element list leaves everything scoped to id
// alone, matching the pre-cluster-aware behavior.
func (e *DuckDBEngine) GetPerson(ctx context.Context, id int64, analyticalContext Context, clusterMemberIDs []int64) (*PersonSummary, error) {
	if id < 1 {
		return nil, fmt.Errorf("%w: person ID must be positive", ErrInvalidExploreRequest)
	}
	// The unfiltered detail lookup (every person click) reads the
	// relationship_people rollup directly — the same precomputed row the
	// people list serves — instead of assembling the whole-archive entry
	// population. The dataset row must describe the SAME cluster the caller
	// resolved from the live store: clusterMemberIDs can be newer than the
	// committed cache (an identity linked or unlinked since the last
	// build), and the legacy aggregation honors the caller's membership, so
	// a membership mismatch or a person with no activity falls through to
	// it. A resolved alias reads the canonical rollup, then retains the
	// requested alias ID in the response contract. The lookup is not
	// gated on a query slot: it is a point read over the compact rollup, so
	// it can answer while the timeline occupies the slot.
	unfiltered := identityRequestIsUnfiltered(ExploreRequest{Context: analyticalContext})
	if unfiltered {
		lookupID := id
		if len(clusterMemberIDs) > 1 {
			lookupID = slices.Min(clusterMemberIDs)
		}
		row, found, err := e.indexedPersonSummary(ctx, lookupID, clusterMemberIDs)
		if err != nil {
			return nil, err
		}
		if found {
			row.ID = id
			return row, nil
		}
	}
	result, err := e.searchPeopleLegacy(ctx, PersonSearchRequest{Explore: ExploreRequest{Context: analyticalContext}, Page: PageSpec{Limit: 1}}, &id, clusterMemberIDs, unfiltered)
	if err != nil || len(result.Rows) == 0 {
		return nil, err
	}
	return &result.Rows[0], nil
}

// indexedPersonSummary returns one canonical identity's precomputed summary
// row from the relationship_people dataset. found is false when the dataset
// has no row for id or its baked cluster membership differs from the
// caller's (memberIDs nil/empty means the requested ID alone). The shared
// cache-read lock is held across the marker read and both dataset queries so
// a concurrent cache publication cannot swap files mid-lookup; the lock is
// shared, so this stays a point read that never waits on the query slot.
func (e *DuckDBEngine) indexedPersonSummary(ctx context.Context, id int64, memberIDs []int64) (row *PersonSummary, found bool, err error) {
	if e.analyticsDir == "" {
		return nil, false, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		return nil, false, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, false, fmt.Errorf("read committed cache state: %w", err)
	}
	directory := parquetviews.QuotePath(e.parquetPath(identityindex.DatasetPeople))
	matches, err := e.indexedPersonClusterMatches(ctx, directory, id, memberIDs)
	if err != nil || !matches {
		return nil, false, err
	}
	candidates := `
		SELECT d.*, d.canonical_id AS person_id
		FROM read_parquet('` + directory + `') d
		WHERE d.canonical_id = ?
	`
	queryText := e.unfilteredPeopleSQL(candidates, "person_id ASC")
	rows, err := e.db.QueryContext(ctx, queryText, id, 1, 0)
	if err != nil {
		return nil, false, fmt.Errorf("read indexed person summary: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, false, fmt.Errorf("iterate indexed person summary: %w", err)
		}
		return nil, false, nil
	}
	var summary PersonSummary
	var identifiersJSON, sourceCountsJSON string
	var totalCount int64
	if err := rows.Scan(
		&summary.ID, &summary.DisplayLabel, &summary.DisplayName, &summary.PartialLabel,
		&identifiersJSON, &summary.ActivityCount, &summary.MeetingCount, &summary.FileCount,
		&summary.CurrentRelationshipTemperature, &summary.PeakRelationshipTemperature,
		&summary.PeakRelationshipYear,
		&sourceCountsJSON, &summary.FirstAt, &summary.LastAt, &totalCount,
	); err != nil {
		return nil, false, fmt.Errorf("scan indexed person summary: %w", err)
	}
	if err := json.Unmarshal([]byte(identifiersJSON), &summary.Identifiers); err != nil {
		return nil, false, fmt.Errorf("decode indexed person identifiers: %w", err)
	}
	if err := json.Unmarshal([]byte(sourceCountsJSON), &summary.SourceCounts); err != nil {
		return nil, false, fmt.Errorf("decode indexed person source counts: %w", err)
	}
	summary.CacheRevision = state.Revision()
	return &summary, true, nil
}

// indexedPersonClusterMatches reports whether the relationship_people row for
// id exists and bakes exactly the caller-resolved cluster membership.
func (e *DuckDBEngine) indexedPersonClusterMatches(
	ctx context.Context, directory string, id int64, memberIDs []int64,
) (bool, error) {
	var membersJSON string
	err := e.db.QueryRowContext(ctx, `
		SELECT CAST(to_json(member_ids) AS VARCHAR)
		FROM read_parquet('`+directory+`')
		WHERE canonical_id = ?
	`, id).Scan(&membersJSON)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read indexed person members: %w", err)
	}
	var baked []int64
	if err := json.Unmarshal([]byte(membersJSON), &baked); err != nil {
		return false, fmt.Errorf("decode indexed person members: %w", err)
	}
	resolved := memberIDs
	if len(resolved) == 0 {
		resolved = []int64{id}
	}
	resolved = slices.Clone(resolved)
	slices.Sort(resolved)
	return slices.Equal(baked, slices.Compact(resolved)), nil
}

// GetPersonSummary returns contextual metrics for one durable identity. Unlike
// GetPerson, its population is the exact resolved canonical Explore predicate.
// clusterMemberIDs widens the summary across a linked identity cluster exactly
// as GetPerson documents: metrics aggregate activity owned by any member, the
// label follows the shared cluster best-name policy, and identifiers span every
// member — so a predicate matching only alias-owned activity still reports it
// instead of returning an empty (not-found) summary.
func (e *DuckDBEngine) GetPersonSummary(ctx context.Context, id int64, explore ExploreRequest, clusterMemberIDs []int64) (*PersonSearchResponse, error) {
	if id < 1 {
		return nil, fmt.Errorf("%w: person ID must be positive", ErrInvalidExploreRequest)
	}
	return e.searchPeopleLegacy(ctx, PersonSearchRequest{Explore: explore, Page: PageSpec{Limit: 1}}, &id, clusterMemberIDs, false)
}

func (e *DuckDBEngine) searchPeopleLegacy(
	ctx context.Context, request PersonSearchRequest, exactID *int64, clusterMemberIDs []int64, keepInactive bool,
) (*PersonSearchResponse, error) {
	if e.analyticsDir == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateIdentityRequest(request.Explore.Context, request.Page); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	order, err := identitySearchOrder(request.Sort, identityDisplayLabelField, "person_id")
	if err != nil {
		return nil, err
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	// Widen any secondary participant filter (Context.ParticipantIDs) across
	// its identity cluster before rendering conditions, matching Explore/Files.
	// The row's own identity flows through personEntriesCTE/clusterMemberIDs
	// below and is left untouched.
	request.Explore, err = e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	conditions, args := e.exploreConditions(request.Explore)
	conditions, err = e.sentIdentityConditions(conditions)
	if err != nil {
		return nil, err
	}
	if exactID != nil && len(clusterMemberIDs) == 0 {
		clusterMemberIDs = []int64{*exactID}
	}
	entriesCTE, entryArgs := personEntriesCTE(exactID, clusterMemberIDs,
		e.parquetPath(parquetviews.DatasetParticipantClusters))
	args = append(args, entryArgs...)
	// bestNameExpr is the shared cluster label policy (see person_label.go).
	// Listing/search rows are canonical identities, so the label evaluates
	// every member of the row's cluster (resolved through the canon CTE that
	// personEntriesCTE emits), exactly as the ranked relationships list does.
	// With a caller-supplied cluster the members bind as placeholders here, before the personWhere and
	// identifier args, matching their position inside person_population;
	// otherwise the row participant's own name applies.
	// Curated-name member args follow observed-name args in person_population.
	bestNameExpr := "NULLIF(TRIM(p.display_name), '')"
	switch {
	case exactID == nil:
		bestNameExpr = sqlClusterBestNameExpr("pbn.id IN (SELECT cnl.participant_id FROM canon cnl WHERE cnl.canonical_id = p.id)")
	case len(clusterMemberIDs) > 1:
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clusterMemberIDs)), ",")
		bestNameExpr = sqlClusterBestNameExpr("pbn.id IN (" + placeholders + ")")
		for _, memberID := range clusterMemberIDs {
			args = append(args, memberID)
		}
	}
	personDisplayNamesGlob := parquetviews.QuotePath(e.parquetPath(parquetviews.DatasetPersonDisplayNames))
	overrideFilter := "pnv.participant_id = p.id"
	switch {
	case exactID == nil:
		overrideFilter = "pnv.participant_id IN (SELECT cno.participant_id FROM canon cno WHERE cno.canonical_id = p.id)"
	case len(clusterMemberIDs) > 1:
		overrideFilter = "pnv.participant_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(clusterMemberIDs)), ",") + ")"
		for _, memberID := range clusterMemberIDs {
			args = append(args, memberID)
		}
	}
	overrideExpr := sqlPersonNameOverrideExpr(e.parquetPath(parquetviews.DatasetPersonDisplayNames), overrideFilter)
	personWhere := []string{"true"}
	populationFrom := "FROM person_entries pe JOIN participants p ON p.id = pe.person_id"
	if keepInactive {
		populationFrom = "FROM participants p LEFT JOIN person_entries pe ON pe.person_id = p.id"
	}
	if exactID != nil {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(clusterMemberIDs)), ",")
		personWhere = append(personWhere, "person_id = ?", "EXISTS (SELECT 1 FROM participants eligible WHERE eligible.id IN ("+placeholders+") AND NOT "+identityindex.RoomDomainSQL("lower(coalesce(eligible.domain, ''))")+")")
		args = append(args, *exactID)
		for _, memberID := range clusterMemberIDs {
			args = append(args, memberID)
		}
	}
	if searchText := strings.TrimSpace(request.Query); searchText != "" {
		// Listing/search rows key on the canonical identity, so a term must
		// match when it matches ANY cluster member's name, address, phone, or
		// stored identifier evidence — otherwise a linked alias would be
		// unfindable by the identifier it was linked under.
		matchExpr := `(EXISTS (SELECT 1 FROM canon cq JOIN participants pq ON pq.id = cq.participant_id
			WHERE cq.canonical_id = person_id
				AND (contains(lower(COALESCE(pq.display_name, '')), lower(?))
					OR contains(lower(COALESCE(pq.email_address, '')), lower(?))
					OR contains(lower(COALESCE(pq.phone_number, '')), lower(?))))
			OR EXISTS (SELECT 1 FROM participant_identifiers pi
				JOIN canon cq ON cq.participant_id = pi.participant_id
				WHERE cq.canonical_id = person_id AND (contains(lower(pi.identifier_value), lower(?))
					OR contains(lower(pi.display_value), lower(?)))))`
		if exactID != nil {
			matchExpr = `(contains(lower(display_name), lower(?))
			OR contains(lower(email_address), lower(?)) OR contains(lower(phone_number), lower(?))
			OR EXISTS (SELECT 1 FROM participant_identifiers pi
				WHERE pi.participant_id = person_id AND (contains(lower(pi.identifier_value), lower(?))
					OR contains(lower(pi.display_value), lower(?)))))`
		}
		curatedMatch := "contains(lower(COALESCE(person_display_name, '')), lower(?))"
		if exactID == nil {
			curatedMatch = "EXISTS (SELECT 1 FROM read_parquet('" + personDisplayNamesGlob + "') pnq JOIN canon cq2 ON cq2.participant_id = pnq.participant_id WHERE cq2.canonical_id = person_population.person_id AND contains(lower(pnq.display_name), lower(?)))"
		}
		matchExpr = "(" + matchExpr + " OR " + curatedMatch + ")"
		personWhere = append(personWhere, matchExpr)
		args = append(args, searchText, searchText, searchText, searchText, searchText, searchText)
	}
	// identifierFilter scopes the per-row identifiers subquery below. For
	// listing/search rows the canonical identity's identifiers span its whole
	// cluster (via canon), matching what the person-detail endpoint returns
	// for the same row. GetPerson passes every cluster member explicitly so
	// a linked participant's identifiers span the whole cluster; an exact-ID
	// lookup without members stays scoped to the row's own person_id.
	identifierFilter := "obs.participant_id = counted.person_id"
	switch {
	case exactID == nil:
		identifierFilter = "obs.participant_id IN (SELECT cni.participant_id FROM canon cni WHERE cni.canonical_id = counted.person_id)"
	case len(clusterMemberIDs) > 1:
		placeholders := make([]string, len(clusterMemberIDs))
		for i, memberID := range clusterMemberIDs {
			placeholders[i] = "?"
			args = append(args, memberID)
		}
		identifierFilter = "obs.participant_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	// Exact detail rows retain the requested participant ID, but the compact
	// relationship scores are keyed by the resolved cluster canonical ID.
	relationshipPersonExpr := "counted.person_id"
	if exactID != nil && len(clusterMemberIDs) > 1 {
		relationshipPersonExpr = "?"
		canonicalID := slices.Min(clusterMemberIDs)
		args = append(args, canonicalID, canonicalID, canonicalID)
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	args = append(args, limit, request.Page.Offset)
	peopleRollup := parquetviews.QuotePath(e.parquetPath(identityindex.DatasetPeople))
	queryText := buildExploreLogicalSQLNoLists(conditions) + entriesCTE + `
), person_population AS (
	SELECT p.id AS person_id, COALESCE(p.display_name, '') AS display_name,
		COALESCE(p.email_address, '') AS email_address, COALESCE(p.phone_number, '') AS phone_number,
		` + bestNameExpr + ` AS best_display_name,
		` + overrideExpr + ` AS person_display_name,
		` + sqlPersonIdentifierFallbackExpr("p") + ` AS fallback_label,
		COUNT(pe.person_id)::BIGINT AS activity_count,
		COUNT(DISTINCT coalesce(g.group_id, pe.anchor_message_id)) FILTER (WHERE pe.message_type = 'meeting_transcript')::BIGINT AS meeting_count,
		COALESCE(SUM(pe.attachment_count), 0)::BIGINT AS file_count,
		MIN(pe.occurred_at) AS first_at, MAX(pe.occurred_at) AS last_at
	` + populationFrom + `
	LEFT JOIN read_parquet('` + parquetviews.QuotePath(e.parquetPath(identityindex.DatasetMeetingGroups)) + `') g ON g.message_id = pe.anchor_message_id
	GROUP BY p.id, p.display_name, p.email_address, p.phone_number
), filtered_people AS (
	SELECT *, COALESCE(person_display_name, best_display_name, fallback_label) AS display_label,
		(person_display_name IS NULL AND best_display_name IS NULL) AS partial_label
	FROM person_population WHERE ` + strings.Join(personWhere, " AND ") + `
), counted AS (
	SELECT *, COUNT(*) OVER () AS total_count FROM filtered_people
)
SELECT person_id, display_label, display_name,
	partial_label,
	` + observedIdentifiersJSONSQL("participants", "participant_identifiers", identifierFilter) + `,
	activity_count, meeting_count, file_count,
	COALESCE((SELECT rp.current_temperature FROM read_parquet('` + peopleRollup + `') rp
		WHERE rp.canonical_id = ` + relationshipPersonExpr + `), 0),
	COALESCE((SELECT rp.peak_temperature FROM read_parquet('` + peopleRollup + `') rp
		WHERE rp.canonical_id = ` + relationshipPersonExpr + `), 0),
	COALESCE((SELECT rp.peak_year FROM read_parquet('` + peopleRollup + `') rp
		WHERE rp.canonical_id = ` + relationshipPersonExpr + `), 0),
	COALESCE(CAST((SELECT to_json(list(struct_pack(source_type := source_type, count := source_count)
		ORDER BY source_type)) FROM (SELECT source_type, COUNT(*)::BIGINT AS source_count
		FROM person_entries pe WHERE pe.person_id = counted.person_id GROUP BY source_type)) AS VARCHAR), '[]'),
	first_at, last_at, total_count
FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	rows, err := e.db.QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("search analytical people: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &PersonSearchResponse{Rows: make([]PersonSummary, 0), CacheRevision: state.Revision(), SearchProvenance: provenance}
	for rows.Next() {
		var row PersonSummary
		var firstAt, lastAt sql.NullTime
		var identifiersJSON, sourceCountsJSON string
		if err := rows.Scan(&row.ID, &row.DisplayLabel, &row.DisplayName, &row.PartialLabel,
			&identifiersJSON, &row.ActivityCount, &row.MeetingCount, &row.FileCount,
			&row.CurrentRelationshipTemperature, &row.PeakRelationshipTemperature,
			&row.PeakRelationshipYear, &sourceCountsJSON,
			&firstAt, &lastAt, &response.TotalCount); err != nil {
			return nil, fmt.Errorf("scan analytical person: %w", err)
		}
		row.FirstAt, row.LastAt = firstAt.Time, lastAt.Time
		if err := json.Unmarshal([]byte(identifiersJSON), &row.Identifiers); err != nil {
			return nil, fmt.Errorf("decode person identifiers: %w", err)
		}
		if err := json.Unmarshal([]byte(sourceCountsJSON), &row.SourceCounts); err != nil {
			return nil, fmt.Errorf("decode person source counts: %w", err)
		}
		row.CacheRevision = state.Revision()
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical people: %w", err)
	}
	return response, nil
}

// personEntriesCTE returns the person_entries CTE (appended directly after
// buildExploreLogicalSQLNoLists, so it opens by closing the logical_entries
// CTE) plus the parameter values it binds. person_entries always projects exactly
// the columns the aggregates in searchPeople consume: it is referenced more
// than once, so DuckDB materializes it, and carrying logical_entries.* would
// materialize every wide list/text column per row.
//
// For exact-ID lookups, memberIDs is the caller's live cluster, defaulted to
// the requested ID alone. It widens membership so an entry owned by
// any linked alias counts once toward the requested person's metrics — every
// matched entry projects exactID as its person_id, so the aggregates and the
// participants join downstream still key on the requested row.
//
// Exact-ID lookup uses raw participant links within the analytical context so
// live membership can differ from the cached identity clusters.
// Listing/search aggregates edges by canonical ID, so linked aliases count once.
func personEntriesCTE(exactID *int64, memberIDs []int64, clustersGlob string) (string, []any) {
	if exactID == nil {
		return fmt.Sprintf(`
), clusters AS (
	SELECT participant_id, canonical_id FROM read_parquet('%s')
), canon AS (
	SELECT p.id AS participant_id, COALESCE(c.canonical_id, p.id) AS canonical_id
	FROM participants p LEFT JOIN clusters c ON c.participant_id = p.id
), person_entries AS (`, parquetviews.QuotePath(clustersGlob)) +
			sqlActivityEntryEdges(
				"a.canonical_id AS person_id, le.anchor_message_id, le.occurred_at, le.message_type, le.attachment_count, le.source_type",
				"a.is_direct", "(a.is_direct OR a.is_conversation_member)"), nil
	}
	memberList := "(" + strings.TrimSuffix(strings.Repeat("?,", len(memberIDs)), ",") + ")"
	args := make([]any, 0, len(memberIDs)*3+1)
	for range 3 {
		for _, memberID := range memberIDs {
			args = append(args, memberID)
		}
	}
	args = append(args, *exactID)
	return `
), person_message_ids AS (
	SELECT mr.message_id FROM message_recipients mr WHERE mr.participant_id IN ` + memberList + `
	UNION
	SELECT m.id AS message_id FROM messages m WHERE m.sender_id IN ` + memberList + `
), person_chat_conversation_ids AS (
	SELECT cp.conversation_id FROM conversation_participants cp WHERE cp.participant_id IN ` + memberList + `
	UNION
	SELECT f.conversation_id FROM classified f
	WHERE f.is_chat AND f.message_id IN (SELECT message_id FROM person_message_ids)
), person_entries AS (
	SELECT ?::BIGINT AS person_id, anchor_message_id, occurred_at, message_type, attachment_count, source_type
	FROM logical_entries le
	WHERE (le.entry_kind <> 'conversation'
	       AND le.anchor_message_id IN (SELECT message_id FROM person_message_ids))
	   OR (le.entry_kind = 'conversation'
	       AND le.conversation_id IN (SELECT conversation_id FROM person_chat_conversation_ids))`, args
}

func (e *DuckDBEngine) SearchDomains(ctx context.Context, request DomainSearchRequest) (*DomainSearchResponse, error) {
	return e.searchDomains(ctx, request)
}

func (e *DuckDBEngine) GetDomain(ctx context.Context, domain string, analyticalContext Context) (*DomainSummary, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return nil, fmt.Errorf("%w: domain is required", ErrInvalidExploreRequest)
	}
	if identityRequestIsUnfiltered(ExploreRequest{Context: analyticalContext}) && len(analyticalContext.MailingLists) == 0 && len(analyticalContext.AdditionalMailingListGroups) == 0 {
		return e.indexedDomainSummary(ctx, domain)
	}
	result, err := e.searchDomainsLegacy(ctx, DomainSearchRequest{Explore: ExploreRequest{Context: analyticalContext}, Page: PageSpec{Limit: 1}}, domain)
	if err != nil || len(result.Rows) == 0 {
		return nil, err
	}
	return &result.Rows[0], nil
}

func (e *DuckDBEngine) indexedDomainSummary(ctx context.Context, domain string) (*DomainSummary, error) {
	if e.analyticsDir == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.acquireCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	rows, err := e.db.QueryContext(ctx, e.unfilteredDomainsSQL("domain = ?", "domain ASC"), domain, 1, 0)
	if err != nil {
		return nil, fmt.Errorf("read indexed domain: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	row, _, err := scanIndexedDomain(rows, state.Revision())
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// GetDomainSummary returns contextual metrics for one exact normalized domain.
func (e *DuckDBEngine) GetDomainSummary(ctx context.Context, domain string, explore ExploreRequest) (*DomainSearchResponse, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return nil, fmt.Errorf("%w: domain is required", ErrInvalidExploreRequest)
	}
	return e.searchDomainsLegacy(ctx, DomainSearchRequest{Explore: explore, Page: PageSpec{Limit: 1}}, domain)
}

func (e *DuckDBEngine) searchDomainsLegacy(ctx context.Context, request DomainSearchRequest, exactDomain string) (*DomainSearchResponse, error) {
	if e.analyticsDir == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateIdentityRequest(request.Explore.Context, request.Page); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	order, err := identitySearchOrder(request.Sort, "domain", "domain")
	if err != nil {
		return nil, err
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	// Widen any participant filter (Context.ParticipantIDs) across its identity
	// cluster before rendering conditions, matching Explore/Files, so a domain
	// scoped to a canonical person also counts alias-owned activity.
	request.Explore, err = e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	conditions, args := e.exploreConditions(request.Explore)
	conditions, err = e.sentIdentityConditions(conditions)
	if err != nil {
		return nil, err
	}
	domainWhere := []string{"domain <> ''"}
	// An exact lookup reads only that domain's activity edges. Filtering after
	// domain_population would first expand and aggregate every domain in the
	// archive, which exhausts the interactive memory budget on large archives.
	edgePredicate := "a.participant_domain <> ''"
	if exactDomain != "" {
		edgePredicate = "a.participant_domain = ?"
		args = append(args, exactDomain, exactDomain)
	}
	if searchText := strings.TrimSpace(request.Query); searchText != "" {
		domainWhere = append(domainWhere, "contains(lower(domain), lower(?))")
		args = append(args, searchText)
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	args = append(args, limit, request.Page.Offset)
	// person_count counts identities with at least one address on the domain:
	// each relationship_activity edge pairs the participant's OWN address
	// domain with its baked cluster canonical_id, so counting distinct
	// canonical IDs per domain matches the cluster-aware People and
	// Relationships views — linked aliases on the same domain count once, and
	// a cluster whose canonical member lives on another domain still counts.
	// The dedup only counts direct edges for non-chat entries (chat entries
	// keep conversation-roster edges), mirroring the relationship_domains
	// person-domain pairing so opening a domain cannot change its person
	// count; the domain activity rows themselves keep roster domains exactly
	// as the index's domain entries do.
	queryText := buildExploreLogicalSQLNoLists(conditions) + `
), domain_edges AS (` +
		sqlActivityEntryEdges(
			"a.participant_domain AS domain, a.canonical_id AS person_id, "+
				"a.is_direct AS is_direct, "+
				"(le.entry_kind = 'conversation') AS is_chat_entry, "+
				"le.occurred_at, le.attachment_count, le.source_type",
			edgePredicate, edgePredicate) + `
), domain_entries AS (
	SELECT DISTINCT entry_key, domain, occurred_at, attachment_count, source_type
	FROM domain_edges
), domain_population AS (
	SELECT domain, COUNT(*)::BIGINT AS activity_count,
		COALESCE(SUM(attachment_count), 0)::BIGINT AS file_count,
		MIN(occurred_at) AS first_at, MAX(occurred_at) AS last_at
	FROM domain_entries GROUP BY domain
), filtered_domains AS (
	SELECT * FROM domain_population WHERE ` + strings.Join(domainWhere, " AND ") + `
), counted AS (
	SELECT *, COUNT(*) OVER () AS total_count FROM filtered_domains
)
SELECT domain, activity_count,
	(SELECT COUNT(DISTINCT de.person_id)::BIGINT
		FROM domain_edges de WHERE de.domain = counted.domain
		  AND (de.is_chat_entry OR de.is_direct)) AS person_count,
	file_count,
	COALESCE(CAST((SELECT to_json(list(struct_pack(source_type := source_type, count := source_count)
		ORDER BY source_type)) FROM (SELECT source_type, COUNT(*)::BIGINT AS source_count
		FROM domain_entries de WHERE de.domain = counted.domain GROUP BY source_type)) AS VARCHAR), '[]'),
	first_at, last_at, total_count
FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?`
	rows, err := e.db.QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("search analytical domains: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &DomainSearchResponse{Rows: make([]DomainSummary, 0), CacheRevision: state.Revision(), SearchProvenance: provenance}
	for rows.Next() {
		var row DomainSummary
		var sourceCountsJSON string
		if err := rows.Scan(&row.Domain, &row.ActivityCount, &row.PersonCount, &row.FileCount,
			&sourceCountsJSON, &row.FirstAt, &row.LastAt, &response.TotalCount); err != nil {
			return nil, fmt.Errorf("scan analytical domain: %w", err)
		}
		if err := json.Unmarshal([]byte(sourceCountsJSON), &row.SourceCounts); err != nil {
			return nil, fmt.Errorf("decode domain source counts: %w", err)
		}
		row.CacheRevision = state.Revision()
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical domains: %w", err)
	}
	return response, nil
}

func validateIdentityRequest(analyticalContext Context, page PageSpec) error {
	if page.Offset < 0 || page.Limit < 0 || page.Limit > maxPeopleSearchLimit {
		return fmt.Errorf("%w: identity page is outside the supported range", ErrInvalidExploreRequest)
	}
	if analyticalContext.Deletion != DeletionAny && analyticalContext.Deletion != DeletionActive && analyticalContext.Deletion != DeletionDeleted {
		return fmt.Errorf("%w: unknown deletion filter %q", ErrInvalidExploreRequest, analyticalContext.Deletion)
	}
	return nil
}

func identitySearchOrder(sort SortSpec, labelField, tieField string) (string, error) {
	if sort.Field == "" {
		sort = SortSpec{Field: "activity_count", Direction: sortDirectionDesc}
	}
	direction, ok := sqlSortDirections[sort.Direction]
	if !ok {
		return "", fmt.Errorf("%w: unknown identity sort direction %q", ErrInvalidExploreRequest, sort.Direction)
	}
	var column string
	switch sort.Field {
	case "activity_count":
		column = "activity_count"
	case "latest_at":
		column = "last_at"
	case identityDisplayLabelField:
		column = labelField
	default:
		return "", fmt.Errorf("%w: unknown identity sort field %q", ErrInvalidExploreRequest, sort.Field)
	}
	return column + " " + direction + ", " + tieField + " ASC", nil
}
