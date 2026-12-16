package query

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/filemeta"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/personscope"
)

const maxFileSearchLimit = 500

// FileMIMEFamily is a stable, presentation-oriented MIME grouping.
type FileMIMEFamily string

const (
	FileMIMEImage    FileMIMEFamily = "image"
	FileMIMEPDF      FileMIMEFamily = "pdf"
	FileMIMEAudio    FileMIMEFamily = "audio"
	FileMIMEVideo    FileMIMEFamily = "video"
	FileMIMEText     FileMIMEFamily = "text"
	FileMIMEDocument FileMIMEFamily = "document"
	FileMIMEArchive  FileMIMEFamily = "archive"
	FileMIMEOther    FileMIMEFamily = "other"
)

var fileMIMEFamilies = map[FileMIMEFamily]struct{}{
	FileMIMEImage: {}, FileMIMEPDF: {}, FileMIMEAudio: {}, FileMIMEVideo: {},
	FileMIMEText: {}, FileMIMEDocument: {}, FileMIMEArchive: {}, FileMIMEOther: {},
}

// PersonFileDirection selects how an attachment's owning message relates to
// the requested person. A person search may select several directions; the
// resulting population is their union.
type PersonFileDirection = personscope.Direction

const (
	PersonFileFromPerson = personscope.FromPerson
	PersonFileToPerson   = personscope.ToPerson
	PersonFileGroup      = personscope.Group
)

// PersonFileRole is the exact message edge that matched a member of the
// requested person's identity cluster.
type PersonFileRole = personscope.Role

const (
	PersonFileRoleFrom               = personscope.RoleFrom
	PersonFileRoleTo                 = personscope.RoleTo
	PersonFileRoleCC                 = personscope.RoleCC
	PersonFileRoleBCC                = personscope.RoleBCC
	PersonFileRoleConversationMember = personscope.RoleConversationMember
)

// PersonFileScope is an internal, already-resolved person constraint. The API
// supplies every current member of the identity cluster so linking or
// splitting identities changes membership without moving attachment rows.
type PersonFileScope = personscope.Scope

// PersonFileProvenance retains all matched cluster members and exact roles on
// an attachment's owning message. Keep this as a named public shape so the
// generated client contract remains stable while the shared resolver types
// stay internal to the retrieval lanes.
type PersonFileProvenance struct {
	ParticipantIDs []int64               `json:"participant_ids"`
	Roles          []PersonFileRole      `json:"roles" enum:"from,to,cc,bcc,conversation_member"`
	Directions     []PersonFileDirection `json:"directions" enum:"from_person,to_person,group"`
}

type FileSearchRequest struct {
	Explore       ExploreRequest   `json:"explore"`
	FilenameQuery string           `json:"filename_query,omitempty"`
	MIMEFamilies  []FileMIMEFamily `json:"mime_families,omitempty"`
	AttachmentIDs []int64          `json:"attachment_ids,omitempty"`
	Sort          SortSpec         `json:"sort"`
	Page          PageSpec         `json:"page"`
	Person        *PersonFileScope `json:"-"`
}

type FileGroupRequest struct {
	Explore       ExploreRequest   `json:"explore"`
	FilenameQuery string           `json:"filename_query,omitempty"`
	MIMEFamilies  []FileMIMEFamily `json:"mime_families,omitempty"`
	Dimension     string           `json:"dimension"`
	Sort          SortSpec         `json:"sort"`
	Page          PageSpec         `json:"page"`
}

type FileRow struct {
	SenderLabel        string                `json:"sender_label,omitempty"`
	ID                 int64                 `json:"id"`
	Key                string                `json:"key"`
	EntryKey           string                `json:"entry_key"`
	MessageID          int64                 `json:"message_id"`
	ConversationID     int64                 `json:"conversation_id"`
	OccurredAt         time.Time             `json:"occurred_at"`
	SourceID           int64                 `json:"source_id"`
	SourceType         string                `json:"source_type"`
	SourceIdentifier   string                `json:"source_identifier"`
	ContainingTitle    string                `json:"containing_title"`
	Filename           string                `json:"filename"`
	MimeType           string                `json:"mime_type"`
	MIMEFamily         FileMIMEFamily        `json:"mime_family"`
	Size               int64                 `json:"size_bytes"`
	ParticipantIDs     []int64               `json:"participant_ids,omitempty"`
	ParticipantLabels  []string              `json:"participant_labels,omitempty"`
	ParticipantDomains []string              `json:"participant_domains,omitempty"`
	PersonProvenance   *PersonFileProvenance `json:"person_provenance,omitzero" nullable:"false"`
}

type FileSearchResponse struct {
	Files            []FileRow        `json:"files"`
	TotalCount       int64            `json:"total_count"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}

// SearchFiles projects attachment facts only from the committed analytical cache.
func (e *DuckDBEngine) SearchFiles(ctx context.Context, request FileSearchRequest) (*FileSearchResponse, error) {
	if e.analyticsDir == "" {
		return nil, &CacheUnavailableError{Readiness: CacheAbsent}
	}
	if request.Page.Offset < 0 || request.Page.Limit < 0 || request.Page.Limit > maxFileSearchLimit {
		return nil, fmt.Errorf("%w: file page is outside the supported range", ErrInvalidExploreRequest)
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	order, err := fileSearchOrder(request.Sort)
	if err != nil {
		return nil, err
	}
	if err := validateFileMIMEFamilies(request.MIMEFamilies); err != nil {
		return nil, err
	}
	if err := validatePersonFileScope(request.Person); err != nil {
		return nil, err
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	explore, err := e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	exploreConditions, exploreArgs := fileExploreConditions(explore)
	fileConditions, fileArgs := buildFileConditions(request.FilenameQuery, request.MIMEFamilies)
	if len(request.AttachmentIDs) > 0 {
		if len(request.AttachmentIDs) > maxFileSearchLimit {
			return nil, fmt.Errorf("%w: too many attachment IDs", ErrInvalidExploreRequest)
		}
		placeholders := make([]string, len(request.AttachmentIDs))
		for i, id := range request.AttachmentIDs {
			if id <= 0 {
				return nil, fmt.Errorf("%w: attachment IDs must be positive", ErrInvalidExploreRequest)
			}
			placeholders[i] = "?"
			fileArgs = append(fileArgs, id)
		}
		fileConditions += " AND attachment_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = 100
	}
	args := append(append([]any{}, exploreArgs...), fileArgs...)
	args = append(args, limit, request.Page.Offset)
	var queryText string
	if request.Person != nil {
		personCTEs, personArgs := personFileMatchCTEs(*request.Person)
		if !e.exploreFastPathDisabled {
			queryText = buildPersonFileSearchFastSQL(personCTEs, exploreConditions, fileConditions, order)
		} else {
			queryText = personFileSearchSQL(
				personFilePopulationSQL(personCTEs, exploreConditions, fileConditions), order,
			)
		}
		args = append(append(personArgs, exploreArgs...), fileArgs...)
		args = append(args, limit, request.Page.Offset)
	} else if !e.exploreFastPathDisabled {
		queryText = buildFileSearchFastSQL(exploreConditions, fileConditions, order)
		args = append(args, exploreArgs...) // total-count scan
		args = append(args, fileArgs...)
	} else {
		queryText = fileSearchSQL(filePopulationSQL(exploreConditions, fileConditions), order)
	}
	rows, err := e.db.QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("search analytical files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &FileSearchResponse{Files: make([]FileRow, 0), CacheRevision: state.Revision(), SearchProvenance: provenance}
	for rows.Next() {
		var row FileRow
		var rawSnippet, participantIDsJSON, participantLabelsJSON, participantDomainsJSON string
		var personParticipantIDsJSON string
		var personFrom, personTo, personCC, personBCC, personGroup bool
		scanTargets := []any{
			&row.ID, &row.Key, &row.EntryKey, &row.MessageID, &row.ConversationID,
			&row.OccurredAt, &row.SourceID, &row.SourceType, &row.SourceIdentifier,
			&row.ContainingTitle, &rawSnippet, &row.Filename, &row.MimeType, &row.MIMEFamily, &row.Size,
			&participantIDsJSON, &participantLabelsJSON, &participantDomainsJSON, &row.SenderLabel,
		}
		if request.Person != nil {
			scanTargets = append(scanTargets, &personParticipantIDsJSON,
				&personFrom, &personTo, &personCC, &personBCC, &personGroup)
		}
		scanTargets = append(scanTargets, &response.TotalCount)
		if err := rows.Scan(scanTargets...); err != nil {
			return nil, fmt.Errorf("scan analytical file: %w", err)
		}
		if err := json.Unmarshal([]byte(participantIDsJSON), &row.ParticipantIDs); err != nil {
			return nil, fmt.Errorf("decode file participant IDs: %w", err)
		}
		if err := json.Unmarshal([]byte(participantLabelsJSON), &row.ParticipantLabels); err != nil {
			return nil, fmt.Errorf("decode file participant labels: %w", err)
		}
		if err := json.Unmarshal([]byte(participantDomainsJSON), &row.ParticipantDomains); err != nil {
			return nil, fmt.Errorf("decode file participant domains: %w", err)
		}
		if request.Person != nil {
			provenance := PersonFileProvenance{}
			if err := json.Unmarshal([]byte(personParticipantIDsJSON), &provenance.ParticipantIDs); err != nil {
				return nil, fmt.Errorf("decode person file participant IDs: %w", err)
			}
			if personFrom {
				provenance.Roles = append(provenance.Roles, PersonFileRoleFrom)
				provenance.Directions = append(provenance.Directions, PersonFileFromPerson)
			}
			if personTo {
				provenance.Roles = append(provenance.Roles, PersonFileRoleTo)
			}
			if personCC {
				provenance.Roles = append(provenance.Roles, PersonFileRoleCC)
			}
			if personBCC {
				provenance.Roles = append(provenance.Roles, PersonFileRoleBCC)
			}
			if personTo || personCC || personBCC {
				provenance.Directions = append(provenance.Directions, PersonFileToPerson)
			}
			if personGroup {
				provenance.Roles = append(provenance.Roles, PersonFileRoleConversationMember)
				provenance.Directions = append(provenance.Directions, PersonFileGroup)
			}
			row.PersonProvenance = &provenance
		}
		if row.ContainingTitle == rawSnippet {
			row.ContainingTitle = FlattenSnippet(row.ContainingTitle)
		}
		response.Files = append(response.Files, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical files: %w", err)
	}
	return response, nil
}

// GroupFiles aggregates the same filtered attachment population returned by
// SearchFiles. Counts and estimated bytes therefore describe files, not their
// containing messages.
func (e *DuckDBEngine) GroupFiles(ctx context.Context, request FileGroupRequest) (*ExploreGroupResponse, error) {
	if e.analyticsDir == "" {
		return nil, &CacheUnavailableError{Readiness: CacheAbsent}
	}
	if err := validateExploreAnalysisPage(request.Page, maxFileSearchLimit); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	if err := validateFileMIMEFamilies(request.MIMEFamilies); err != nil {
		return nil, err
	}
	spec, err := fileGroupExpressions(request.Dimension, e.parquetPath(identityindex.DatasetActivity),
		e.parquetPath(identityindex.DatasetPeople), e.parquetPath(datasetParticipants),
		e.parquetPath(datasetParticipantClusters), e.parquetPath(datasetPersonDisplayNames))
	if err != nil {
		return nil, err
	}
	order, err := exploreGroupOrder(request.Sort)
	if err != nil {
		return nil, err
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	explore, err := e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	population, args := filteredFilePopulationSQL(explore, request.FilenameQuery, request.MIMEFamilies)
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	queryText := population + spec.cte + `
, grouped AS (
	SELECT ` + spec.key + ` AS group_key, ` + spec.label + ` AS group_label,
		COUNT(*)::BIGINT AS group_count,
		COALESCE(SUM(size), 0)::BIGINT AS estimated_bytes,
		MAX(occurred_at) AS latest_at
	FROM ` + spec.source + spec.fromSuffix + spec.whereSuffix + `
	GROUP BY ` + spec.groupBy + `
), counted AS (
	SELECT *, COUNT(*) OVER () AS total_count FROM grouped
` + analyticalGroupPageSQL(spec.pageLabel, order, "")
	args = append(args, limit, request.Page.Offset)
	rows, err := e.db.QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("group analytical files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &ExploreGroupResponse{
		Rows: make([]ExploreGroupRow, 0), CacheRevision: state.Revision(), SearchProvenance: provenance,
	}
	for rows.Next() {
		var row ExploreGroupRow
		if err := rows.Scan(&row.Key, &row.Label, &row.Count, &row.EstimatedBytes, &row.LatestAt, &response.TotalCount); err != nil {
			return nil, fmt.Errorf("scan analytical file group: %w", err)
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical file groups: %w", err)
	}
	return response, nil
}

func validateFileMIMEFamilies(families []FileMIMEFamily) error {
	for _, family := range families {
		if _, ok := fileMIMEFamilies[family]; !ok {
			return fmt.Errorf("%w: unknown MIME family %q", ErrInvalidExploreRequest, family)
		}
	}
	return nil
}

func validatePersonFileScope(scope *PersonFileScope) error {
	if scope == nil {
		return nil
	}
	for _, participantID := range scope.ParticipantIDs {
		if participantID <= 0 {
			return fmt.Errorf("%w: person file participant IDs must be positive", ErrInvalidExploreRequest)
		}
	}
	if len(scope.Directions) == 0 {
		return fmt.Errorf("%w: person file directions are required", ErrInvalidExploreRequest)
	}
	for _, direction := range scope.Directions {
		switch direction {
		case PersonFileFromPerson, PersonFileToPerson, PersonFileGroup:
		default:
			return fmt.Errorf("%w: unknown person file direction %q", ErrInvalidExploreRequest, direction)
		}
	}
	return nil
}

// Files use the message's original room for membership. The cached Explore
// domain index includes the whole replacement chain, so use the physical
// roster predicate for domains as well as participants.
func fileExploreConditions(request ExploreRequest) (string, []any) {
	dialect := duckDBExploreDialect()
	dialect.roster = "physical_conversation_participants"
	dialect.rosterID = "physical_conversation_id"
	return buildExploreConditionsWithDialect(request, dialect)
}

func filteredFilePopulationSQL(
	explore ExploreRequest,
	filenameQuery string,
	mimeFamilies []FileMIMEFamily,
) (string, []any) {
	conditions, args := fileExploreConditions(explore)
	fileConditions, fileArgs := buildFileConditions(filenameQuery, mimeFamilies)
	return fileNarrowFilteredCTE(conditions, fileConditions) + ", file_population AS (SELECT * FROM filtered)", append(args, fileArgs...)
}

// personFileMatchCTEs adds an exact, message-level person relation. It seeds
// role matching from attachment-bearing messages, then reads the same exported
// base facts as analytical_entries: explicit envelope roles, direct sender IDs,
// and conversation roster membership. The GROUP BY guarantees one match row
// per message even when several linked aliases or roles match.
func personFileMatchCTEs(scope PersonFileScope) (string, []any) {
	participantRows := make([]string, len(scope.ParticipantIDs))
	args := make([]any, len(scope.ParticipantIDs))
	for i, participantID := range scope.ParticipantIDs {
		participantRows[i] = "(CAST(? AS BIGINT))"
		args[i] = participantID
	}
	personIDRows := "VALUES " + strings.Join(participantRows, ",")
	if len(participantRows) == 0 {
		personIDRows = "SELECT CAST(NULL AS BIGINT) WHERE FALSE"
	}
	selectedDirections := make([]string, 0, len(scope.Directions))
	for _, direction := range scope.Directions {
		switch direction {
		case PersonFileFromPerson:
			selectedDirections = append(selectedDirections, "has_from")
		case PersonFileToPerson:
			selectedDirections = append(selectedDirections, "(has_to OR has_cc OR has_bcc)")
		case PersonFileGroup:
			selectedDirections = append(selectedDirections, "has_group")
		}
	}
	directChatDirectionEvidence := `(m.is_from_me
	OR m.sender_id IS NOT NULL
	OR EXISTS (
		SELECT 1 FROM message_recipients known_from
		WHERE known_from.message_id = m.id
		  AND lower(known_from.recipient_type) = 'from'
	))`
	rosterConversationCondition := "lower(coalesce(c.conversation_type, '')) IN ('group_chat', 'channel')"
	if scope.IncludeUnclassifiedRosterRows {
		rosterConversationCondition = "(lower(coalesce(c.conversation_type, '')) <> 'direct_chat' OR NOT " + directChatDirectionEvidence + ")"
	}

	return `attachment_message_ids AS MATERIALIZED (
	SELECT message_id FROM attachments GROUP BY message_id
), person_ids(participant_id) AS (
	` + personIDRows + `
), person_edges AS (
	SELECT mr.message_id, mr.participant_id, lower(mr.recipient_type) AS role
	FROM attachment_message_ids ami
	JOIN message_recipients mr ON mr.message_id = ami.message_id
	JOIN person_ids p ON p.participant_id = mr.participant_id
	WHERE lower(mr.recipient_type) IN ('from', 'to', 'cc', 'bcc')

	UNION ALL

	SELECT m.id AS message_id, m.sender_id AS participant_id, 'from' AS role
	FROM attachment_message_ids ami
	JOIN messages m ON m.id = ami.message_id
	JOIN person_ids p ON p.participant_id = m.sender_id

	UNION ALL

	SELECT m.id AS message_id, cp.participant_id, 'to' AS role
	FROM attachment_message_ids ami
	JOIN messages m ON m.id = ami.message_id
	JOIN conversations c ON c.id = m.conversation_id
	JOIN physical_conversation_participants cp ON cp.conversation_id = m.conversation_id
	JOIN person_ids p ON p.participant_id = cp.participant_id
	WHERE lower(coalesce(c.conversation_type, '')) = 'direct_chat'
	  AND ` + directChatDirectionEvidence + `
	  AND NOT EXISTS (
		SELECT 1 FROM person_ids sender_person
		WHERE sender_person.participant_id = m.sender_id
		   OR (
			m.sender_id IS NULL
			AND EXISTS (
				SELECT 1 FROM message_recipients mr_from
				WHERE mr_from.message_id = m.id
				  AND lower(mr_from.recipient_type) = 'from'
				  AND mr_from.participant_id = sender_person.participant_id
			)
		   )
	  )

	UNION ALL

	SELECT m.id AS message_id, cp.participant_id, 'conversation_member' AS role
	FROM attachment_message_ids ami
	JOIN messages m ON m.id = ami.message_id
	JOIN conversations c ON c.id = m.conversation_id
	JOIN physical_conversation_participants cp ON cp.conversation_id = m.conversation_id
	JOIN person_ids p ON p.participant_id = cp.participant_id
	WHERE ` + rosterConversationCondition + `
), person_matches_unfiltered AS (
	SELECT message_id,
		list_sort(list_distinct(list(participant_id))) AS person_participant_ids,
		bool_or(role = 'from') AS has_from,
		bool_or(role = 'to') AS has_to,
		bool_or(role = 'cc') AS has_cc,
		bool_or(role = 'bcc') AS has_bcc,
		bool_or(role = 'conversation_member') AS has_group
	FROM person_edges
	GROUP BY message_id
), person_matches AS (
	SELECT * FROM person_matches_unfiltered
	WHERE ` + strings.Join(selectedDirections, " OR ") + `
)
`, args
}

// personFilePopulationSQL retains the legacy single-pass query for
// equivalence tests.
func personFilePopulationSQL(personCTEs, exploreConditions, fileConditions string) string {
	return "WITH " + personCTEs + `, selected AS (
	SELECT analytical_entries.*, person_matches.person_participant_ids,
		person_matches.has_from, person_matches.has_to, person_matches.has_cc,
		person_matches.has_bcc, person_matches.has_group
	FROM (` + sqlAnalyticalEntries("physical_conversation_participants", "m.conversation_id") + `) AS analytical_entries
	JOIN person_matches USING (message_id)
	WHERE ` + exploreConditions + `
	  AND NOT internally_deleted
), classified AS (
	SELECT
		a.attachment_id, a.message_id, COALESCE(a.size, 0)::BIGINT AS size,
		COALESCE(a.filename, '') AS filename, COALESCE(a.mime_type, '') AS mime_type,
		` + sqlFileMIMEFamilyExpr() + ` AS mime_family,
		s.*
	FROM selected s JOIN attachments a ON a.message_id = s.message_id
), filtered AS (
	SELECT * FROM classified WHERE ` + fileConditions + `
), file_population AS (
	SELECT *,
		list_sort(list_distinct(list_concat(participant_ids, conversation_participant_ids))) AS file_participant_ids,
		list_sort(list_distinct(list_concat(participant_domains, conversation_participant_domains))) AS file_participant_domains
	FROM filtered
)
`
}

// buildFileConditions renders the attachment-level predicates (filename
// substring, MIME family) applied on top of the explore conditions. The
// returned SQL references the filename and mime_family columns of the
// classified attachment population.
func buildFileConditions(filenameQuery string, mimeFamilies []FileMIMEFamily) (string, []any) {
	conditions := []string{"true"}
	var args []any
	if query := strings.TrimSpace(filenameQuery); query != "" {
		conditions = append(conditions, "contains(lower(filename), lower(?))")
		args = append(args, query)
	}
	if len(mimeFamilies) > 0 {
		parts := make([]string, len(mimeFamilies))
		for i, family := range mimeFamilies {
			parts[i] = "?"
			args = append(args, family)
		}
		conditions = append(conditions, "mime_family IN ("+strings.Join(parts, ",")+")")
	}
	return strings.Join(conditions, " AND "), args
}

// Use direct activity edges (including relay domains) and expand only
// each attachment's physical roster. UNION counts aliases and overlapping
// direct and roster evidence once per attachment and group.
func fileMembershipCTE(column, key, activityGlob, clustersGlob string) string {
	canon := identityindex.CanonicalParticipantsSQL("participants", "read_parquet('"+quoteIdentitySQLPath(clustersGlob)+"')")
	return `
, file_members AS (
	SELECT f.attachment_id, a.` + column + ` AS ` + key + `, f.occurred_at, f.size
	FROM file_population f
	JOIN read_parquet('` + quoteIdentitySQLPath(activityGlob) + `', hive_partitioning=true, union_by_name=true) a ON a.message_id = f.message_id
	WHERE a.is_direct AND a.canonical_id IS NOT NULL
	UNION
	SELECT f.attachment_id, c.` + column + `, f.occurred_at, f.size
	FROM file_population f
	JOIN physical_conversation_participants cp ON cp.conversation_id = f.physical_conversation_id
	JOIN (` + canon + `) c ON c.participant_id = cp.participant_id
)`
}

// Draft-only and non-chat roster-only participants have no sent-activity
// directory row. Resolve their shared cluster label after pagination.
func fileGroupExpressions(
	dimension, activityGlob, peopleGlob, participantsGlob, clustersGlob, personDisplayNamesGlob string,
) (groupExpressions, error) {
	simple := func(key string) groupExpressions {
		return groupExpressions{key: key, label: key, groupBy: key, source: "file_population"}
	}
	switch dimension {
	case "source":
		return groupExpressions{
			key: "CAST(source_id AS VARCHAR)", label: "arg_max(source_identifier, occurred_at)",
			groupBy: "CAST(source_id AS VARCHAR)", source: "file_population",
		}, nil
	case "participant":
		return groupExpressions{
			key: "CAST(person_id AS VARCHAR)", label: sqlIndexedPersonGroupLabelExpr(peopleGlob), groupBy: "person_id",
			pageLabel: "COALESCE(group_label, " + sqlPersonGroupLabelExpr(participantsGlob, clustersGlob, personDisplayNamesGlob) + ", 'Unknown person #' || group_key)",
			cte:       fileMembershipCTE("canonical_id", "person_id", activityGlob, clustersGlob),
			source:    "file_members",
		}, nil
	case "domain":
		return groupExpressions{
			key: "group_value", label: "group_value", groupBy: "group_value",
			cte:         fileMembershipCTE("participant_domain", "group_value", activityGlob, clustersGlob),
			source:      "file_members",
			whereSuffix: " WHERE group_value <> ''",
		}, nil
	case messageTypeDimension:
		return simple(sqlMessageTypeGroupExpr()), nil
	case "mailing_list":
		return groupExpressions{
			key: "MIN(list_id)", label: "MIN(list_id)", groupBy: "LOWER(list_id)",
			source: "file_population", whereSuffix: " WHERE list_id IS NOT NULL AND list_id <> ''",
		}, nil
	case "kind":
		return simple("'file'"), nil
	case "year":
		return simple("strftime(occurred_at, '%Y')"), nil
	case timeGranularityMonth:
		return simple("strftime(occurred_at, '%Y-%m')"), nil
	case timeGranularityDay:
		return simple("strftime(occurred_at, '%Y-%m-%d')"), nil
	default:
		return groupExpressions{}, fmt.Errorf("%w: unknown file group dimension %q", ErrInvalidExploreRequest, dimension)
	}
}

func fileSearchOrder(sort SortSpec) (string, error) {
	if sort.Field == "" {
		sort = SortSpec{Field: sortFieldOccurredAt, Direction: sortDirectionDesc}
	}
	direction, ok := sqlSortDirections[sort.Direction]
	if !ok {
		return "", fmt.Errorf("%w: invalid file sort direction %q", ErrInvalidExploreRequest, sort.Direction)
	}
	switch sort.Field {
	case sortFieldOccurredAt:
		return "occurred_at " + direction + ", message_id ASC, attachment_id ASC", nil
	case "filename":
		return "lower(filename) " + direction + ", filename " + direction + ", occurred_at DESC, attachment_id ASC", nil
	case "size":
		return "size " + direction + ", lower(filename) ASC, occurred_at DESC, attachment_id ASC", nil
	default:
		return "", fmt.Errorf("%w: unknown file sort field %q", ErrInvalidExploreRequest, sort.Field)
	}
}

// sqlFileMIMEFamilyExpr renders the attachment MIME-type → mime_family
// mapping for attachment alias a. Shared by the population
// CTE and the fast-path count scan so classifications cannot drift.
func sqlFileMIMEFamilyExpr() string {
	return filemeta.MIMEFamilySQL("a.mime_type")
}

// fileFilteredCTE renders the selected → classified → filtered CTE chain
// shared by filePopulationSQL and buildFileSearchFastSQL: the analytical
// population narrowed by explore conditions, joined to attachments, with
// attachment-level predicates applied. The WITH clause is left open for the
// caller to append further CTEs.
func fileFilteredCTE(exploreConditions, fileConditions string) string {
	return `
WITH selected AS (
	SELECT * FROM (` + sqlAnalyticalEntries("physical_conversation_participants", "m.conversation_id") + `) AS analytical_entries WHERE ` + exploreConditions + `
), classified AS (
	SELECT
		a.attachment_id, a.message_id, COALESCE(a.size, 0)::BIGINT AS size,
		COALESCE(a.filename, '') AS filename, COALESCE(a.mime_type, '') AS mime_type,
		` + sqlFileMIMEFamilyExpr() + ` AS mime_family,
		s.*
	FROM selected s JOIN attachments a ON a.message_id = s.message_id
), filtered AS (
	SELECT * FROM classified WHERE ` + fileConditions + `
)`
}

// fileNarrowFilteredCTE is the default-listing counterpart to fileFilteredCTE.
// It carries only scalar entry metadata through the attachment sort; page_facts
// adds participant lists after LIMIT/OFFSET has bounded the rows.
func fileNarrowFilteredCTE(exploreConditions, fileConditions string) string {
	return "WITH " + buildNarrowFileEntriesCTE("entry_core") + `,
selected AS (
	SELECT * FROM entry_core AS analytical_entries WHERE ` + exploreConditions + `
), classified AS (
	SELECT
		a.attachment_id, a.message_id, COALESCE(a.size, 0)::BIGINT AS size,
		COALESCE(a.filename, '') AS filename, COALESCE(a.mime_type, '') AS mime_type,
		` + sqlFileMIMEFamilyExpr() + ` AS mime_family,
		s.*
	FROM selected s JOIN attachments a ON a.message_id = s.message_id
), filtered AS (
	SELECT * FROM classified WHERE ` + fileConditions + `
)`
}

func filePopulationSQL(exploreConditions, fileConditions string) string {
	return fileFilteredCTE(exploreConditions, fileConditions) + `, file_population AS (
	SELECT *,
		list_sort(list_distinct(list_concat(participant_ids, conversation_participant_ids))) AS file_participant_ids,
		list_sort(list_distinct(list_concat(participant_domains, conversation_participant_domains))) AS file_participant_domains
	FROM filtered
)
`
}

func fileSearchSQL(population, order string) string {
	return population + `
, counted AS (
	SELECT *, COUNT(*) OVER () AS total_count FROM file_population
), page AS MATERIALIZED (
    SELECT * FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
), page_senders AS (
    ` + sqlPageSenderLabels("SELECT message_id FROM page") + `
)
SELECT
	attachment_id,
	` + sqlEntryKeyExpr("") + ` || ':file:' || CAST(attachment_id AS VARCHAR),
	` + sqlEntryKeyExpr("") + `,
	message_id, physical_conversation_id, occurred_at, source_id, source_type, source_identifier,
	COALESCE(NULLIF(subject, ''), NULLIF(conversation_title, ''), snippet, ''),
	snippet,
	filename, mime_type, mime_family, size,
	CAST(COALESCE(to_json(file_participant_ids), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(list_sort(list_distinct(list_concat(participant_labels, conversation_participant_labels)))), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_domains), '[]') AS VARCHAR),
	COALESCE(sender_label, ''),
	total_count
FROM page
LEFT JOIN page_senders senders ON senders.sender_message_id = page.message_id
ORDER BY ` + order
}

func personFileSearchSQL(population, order string) string {
	return population + `
, counted AS (
	SELECT *, COUNT(*) OVER () AS total_count FROM file_population
), page AS MATERIALIZED (
    SELECT * FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
), page_senders AS (
    ` + sqlPageSenderLabels("SELECT message_id FROM page") + `
)
SELECT
	attachment_id,
	` + sqlEntryKeyExpr("") + ` || ':file:' || CAST(attachment_id AS VARCHAR),
	` + sqlEntryKeyExpr("") + `,
	message_id, physical_conversation_id, occurred_at, source_id, source_type, source_identifier,
	COALESCE(NULLIF(subject, ''), NULLIF(conversation_title, ''), snippet, ''),
	snippet,
	filename, mime_type, mime_family, size,
	CAST(COALESCE(to_json(file_participant_ids), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(list_sort(list_distinct(list_concat(participant_labels, conversation_participant_labels)))), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_domains), '[]') AS VARCHAR),
	COALESCE(sender_label, ''),
	CAST(COALESCE(to_json(person_participant_ids), '[]') AS VARCHAR),
	has_from, has_to, has_cc, has_bcc, has_group,
	total_count
FROM page
LEFT JOIN page_senders senders ON senders.sender_message_id = page.message_id
ORDER BY ` + order
}

// buildFileSearchFastSQL builds the two-phase file page query used unless
// the fast path is disabled for equivalence tests. Phase one orders and
// limits the filtered attachment population without referencing any
// participant list column, so the whole-archive per-message list assembly
// inside analytical_entries is pruned; phase two rebuilds the participant
// facts for the ≤limit page rows only from the base tables, with the same
// union the view's per-message lists concatenated with the conversation
// lists reduce to: recipients plus sender (message_participant_links in
// sqlAnalyticalEntries) plus the message's conversation participants.
//
// The total count runs as its own slim aggregate: COUNT(*) OVER () on the
// page pipeline would materialize every pre-LIMIT row with its string
// columns (measured 3x slower on a 208k-attachment archive). Bind order:
// explore condition args (selected), file condition args (filtered), limit,
// offset (page), explore condition args again and file condition args again
// (total).
//
// Output columns, ordering, and pagination are identical to fileSearchSQL;
// TestSearchFilesFastPathMatchesLegacy pins the equivalence.
func buildFileSearchFastSQL(exploreConditions, fileConditions, order string) string {
	return fileNarrowFilteredCTE(exploreConditions, fileConditions) + `, page AS (
	SELECT * FROM filtered
	ORDER BY ` + order + ` LIMIT ? OFFSET ?
), total AS (
	SELECT COUNT(*) AS total_count FROM (
		SELECT a.attachment_id, COALESCE(a.filename, '') AS filename, ` + sqlFileMIMEFamilyExpr() + ` AS mime_family
		FROM (SELECT message_id FROM entry_core AS analytical_entries WHERE ` + exploreConditions + `) s
		JOIN attachments a ON a.message_id = s.message_id
	) WHERE ` + fileConditions + `
), page_senders AS (
    ` + sqlPageSenderLabels("SELECT message_id FROM page") + `
), page_ids AS (
	SELECT DISTINCT message_id, physical_conversation_id FROM page
), page_links AS (
	SELECT pid.message_id, mr.participant_id
	FROM page_ids pid JOIN message_recipients mr ON mr.message_id = pid.message_id
	UNION ALL
	SELECT pid.message_id, msg.sender_id AS participant_id
	FROM page_ids pid JOIN messages msg ON msg.id = pid.message_id
	WHERE msg.sender_id IS NOT NULL
	UNION ALL
	SELECT pid.message_id, cp.participant_id
	FROM page_ids pid JOIN physical_conversation_participants cp ON cp.conversation_id = pid.physical_conversation_id
), page_facts AS (
	SELECT links.message_id,
		list_sort(list_distinct(list(links.participant_id))) AS file_participant_ids,
		list_sort(list_distinct(list(` + sqlAnalyticalEntriesParticipantLabel("pt") + `))) AS file_participant_labels,
		list_sort(list_distinct(list(COALESCE(pt.domain, '')))) AS file_participant_domains
	FROM page_links links
	JOIN participants pt ON pt.id = links.participant_id
	GROUP BY links.message_id
), enriched AS (
	SELECT page.*, f.file_participant_ids, f.file_participant_labels, f.file_participant_domains, senders.sender_label,
		(SELECT total_count FROM total) AS total_count
	FROM page LEFT JOIN page_facts f ON f.message_id = page.message_id
	LEFT JOIN page_senders senders ON senders.sender_message_id = page.message_id
)
SELECT
	attachment_id,
	` + sqlEntryKeyExpr("") + ` || ':file:' || CAST(attachment_id AS VARCHAR),
	` + sqlEntryKeyExpr("") + `,
	message_id, physical_conversation_id, occurred_at, source_id, source_type, source_identifier,
	COALESCE(NULLIF(subject, ''), NULLIF(conversation_title, ''), snippet, ''),
	snippet,
	filename, mime_type, mime_family, size,
	CAST(COALESCE(to_json(file_participant_ids), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_labels), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_domains), '[]') AS VARCHAR),
	COALESCE(sender_label, ''),
	total_count
FROM enriched ORDER BY ` + order
}

// buildPersonFileSearchFastSQL keeps person matching and attachment filtering
// on scalar entry rows. Participant lists are assembled only after pagination
// has bounded the set of messages that need enrichment.
func buildPersonFileSearchFastSQL(personCTEs, exploreConditions, fileConditions, order string) string {
	return "WITH " + personCTEs + ", " + buildNarrowFileEntriesCTE("entry_core") + `,
selected AS (
	SELECT analytical_entries.*, person_matches.person_participant_ids,
		person_matches.has_from, person_matches.has_to, person_matches.has_cc,
		person_matches.has_bcc, person_matches.has_group
	FROM entry_core AS analytical_entries
	JOIN person_matches USING (message_id)
	WHERE ` + exploreConditions + `
	  AND NOT internally_deleted
), classified AS (
	SELECT
		a.attachment_id, a.message_id, COALESCE(a.size, 0)::BIGINT AS size,
		COALESCE(a.filename, '') AS filename, COALESCE(a.mime_type, '') AS mime_type,
		` + sqlFileMIMEFamilyExpr() + ` AS mime_family,
		s.*
	FROM selected s JOIN attachments a ON a.message_id = s.message_id
), filtered AS (
	SELECT * FROM classified WHERE ` + fileConditions + `
), page AS (
	SELECT * FROM filtered
	ORDER BY ` + order + ` LIMIT ? OFFSET ?
), total AS (
	SELECT COUNT(*) AS total_count FROM filtered
), page_senders AS (
    ` + sqlPageSenderLabels("SELECT message_id FROM page") + `
), page_ids AS (
	SELECT DISTINCT message_id, physical_conversation_id FROM page
), page_links AS (
	SELECT pid.message_id, mr.participant_id
	FROM page_ids pid JOIN message_recipients mr ON mr.message_id = pid.message_id
	UNION ALL
	SELECT pid.message_id, msg.sender_id AS participant_id
	FROM page_ids pid JOIN messages msg ON msg.id = pid.message_id
	WHERE msg.sender_id IS NOT NULL
	UNION ALL
	SELECT pid.message_id, cp.participant_id
	FROM page_ids pid JOIN physical_conversation_participants cp ON cp.conversation_id = pid.physical_conversation_id
), page_facts AS (
	SELECT links.message_id,
		list_sort(list_distinct(list(links.participant_id))) AS file_participant_ids,
		list_sort(list_distinct(list(` + sqlAnalyticalEntriesParticipantLabel("pt") + `))) AS file_participant_labels,
		list_sort(list_distinct(list(COALESCE(pt.domain, '')))) AS file_participant_domains
	FROM page_links links
	JOIN participants pt ON pt.id = links.participant_id
	GROUP BY links.message_id
), enriched AS (
	SELECT page.*, f.file_participant_ids, f.file_participant_labels, f.file_participant_domains, senders.sender_label,
		(SELECT total_count FROM total) AS total_count
	FROM page LEFT JOIN page_facts f ON f.message_id = page.message_id
	LEFT JOIN page_senders senders ON senders.sender_message_id = page.message_id
)
SELECT
	attachment_id,
	` + sqlEntryKeyExpr("") + ` || ':file:' || CAST(attachment_id AS VARCHAR),
	` + sqlEntryKeyExpr("") + `,
	message_id, physical_conversation_id, occurred_at, source_id, source_type, source_identifier,
	COALESCE(NULLIF(subject, ''), NULLIF(conversation_title, ''), snippet, ''),
	snippet,
	filename, mime_type, mime_family, size,
	CAST(COALESCE(to_json(file_participant_ids), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_labels), '[]') AS VARCHAR),
	CAST(COALESCE(to_json(file_participant_domains), '[]') AS VARCHAR),
	COALESCE(sender_label, ''),
	CAST(COALESCE(to_json(person_participant_ids), '[]') AS VARCHAR),
	has_from, has_to, has_cc, has_bcc, has_group,
	total_count
FROM enriched ORDER BY ` + order
}
