package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/msgvault/internal/calcontrol"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	schemaTypeArray   = "array"
	schema202012      = "https://json-schema.org/draft/2020-12/schema"
	hiddenTextFlagDoc = "hidden_text_present is a best-effort flag. True means the stored HTML likely hides readable text, which includes newsletter preheaders, so it marks hidden text rather than malicious intent. False does not guarantee that text is visible. "
)

type toolSecurityClass uint8

const (
	toolSecurityRead toolSecurityClass = iota
	toolSecurityWrite
	toolSecurityProfileWrite
	toolSecurityDeliveryPolicyWrite
	toolSecurityIdentityDecision
	toolSecurityIdentityScoring
	toolSecurityPersonMerge
	toolSecurityCardDAVWrite
	toolSecurityCalendarWrite
	toolSecurityKataWrite
)

type catalogCapabilities struct {
	collections          bool
	deletionSelection    bool
	sqlQuery             bool
	semanticSearch       bool
	vectorInMessage      bool
	similarMessages      bool
	mediaSearch          bool
	people               bool
	directoryPeople      bool
	semanticPeople       bool
	organizations        bool
	chatDiscovery        bool
	visualSearch         bool
	embeddingStatus      bool
	savedViews           bool
	meetings             bool
	meetingRecords       bool
	meetingSuggestions   bool
	meetingDecisions     bool
	personAgenda         bool
	personCards          bool
	personTier           bool
	kata                 bool
	kataLookup           bool
	kataDocbank          bool
	contactRoutes        bool
	emailFamily          bool
	identityReview       bool
	personCardDAV        bool
	messageTags          bool
	messageArchive       bool
	calEvents            bool
	timeline             bool
	personCreate         bool
	personCreateIfExists bool
}

func visualSearchAvailable(capabilities catalogCapabilities) bool {
	return capabilities.visualSearch
}

func searchVisualAttachmentsDefinition() toolDefinition {
	direction := stringSchema("How the owning message relates to the person",
		"from_person", "to_person", "group")
	definition := readDefinition(
		messages.ToolSearchVisualAttachments,
		"Search the visual content of attachments and photos in email bodies by text or a bounded base64 query image. Skips email body GIFs, email body images under 240 pixels on the shorter side, and downloaded remote images. Results preserve exact attachment and owning-message provenance.",
		closedObject(map[string]*jsonschema.Schema{
			messages.BodyFormatText:   stringSchema("Natural-language visual query"),
			"image_base64":            stringSchema("Base64 JPEG, PNG, or WebP query image; not persisted"),
			contract.ArgLimit:         nonNegativeIntegerSchema("Maximum results (1-100, default 20)", 20),
			"sender_person_id":        safeIDSchema("Legacy alias for person_id with from_person direction"),
			contract.ArgPersonID:      safeIDSchema("Only attachments related to this durable person ID"),
			contract.ArgParticipantID: safeIDSchema("Only attachments related to this observed participant, translated through its durable person when bound"),
			"directions": {
				Type: schemaTypeArray, Description: "Optional union of from_person, to_person, and group; requires a person reference",
				Items: direction,
			},
			"source_id":           safeIDSchema("Only attachments from this source ID"),
			contract.ArgMessageID: safeIDSchema("Only attachments owned by this message ID"),
			"filename":            stringSchema("Case-insensitive filename substring filter"),
			"mime_prefix":         stringSchema("Case-insensitive MIME prefix filter, such as image/"),
			contract.ArgCursor:    stringSchema("Opaque next_cursor from the previous response"),
			contract.ArgAfter:     stringSchema("Only messages on or after YYYY-MM-DD"),
			contract.ArgBefore:    stringSchema("Only messages before YYYY-MM-DD"),
		}),
		outputSchemaFor[visual.SearchResponse](),
		(*handlers).SearchVisualAttachments,
	)
	definition.availability = visualSearchAvailable
	return definition
}

type catalogToolHandler func(*handlers, context.Context, contract.Request) (*contract.Result, error)

type toolDefinition struct {
	name         string
	description  string
	annotations  *sdkmcp.ToolAnnotations
	availability func(catalogCapabilities) bool
	security     toolSecurityClass
	inputSchema  *jsonschema.Schema
	outputSchema *jsonschema.Schema
	handler      catalogToolHandler
}

func (d toolDefinition) tool() *sdkmcp.Tool {
	return &sdkmcp.Tool{
		Name:         d.name,
		Description:  d.description,
		Annotations:  d.annotations,
		InputSchema:  d.inputSchema,
		OutputSchema: d.outputSchema,
	}
}

func (d toolDefinition) bind(h *handlers) func(context.Context, contract.Request) (*contract.Result, error) {
	return func(ctx context.Context, req contract.Request) (*contract.Result, error) {
		return d.handler(h, ctx, req)
	}
}

func capabilitiesFor(opts ServeOptions) catalogCapabilities {
	_, collections := opts.Engine.(query.CollectionScopeLister)
	_, getter := opts.Engine.(query.CollectionScopeGetter)
	return catalogCapabilities{
		collections:          collections && getter && opts.CollectionScopesAvailable && !opts.DelegatedOnly,
		deletionSelection:    deletionSelectionAvailable(opts),
		sqlQuery:             opts.ArchiveSQLQuerier != nil,
		semanticSearch:       opts.HybridEngine != nil || opts.HybridSearcher != nil,
		vectorInMessage:      opts.HybridEngine != nil && opts.Backend != nil,
		similarMessages:      opts.Backend != nil || opts.SimilarSearcher != nil,
		mediaSearch:          opts.MediaSearcher != nil,
		people:               opts.PeopleBackend != nil,
		directoryPeople:      opts.DirectoryBackend != nil,
		semanticPeople:       opts.SemanticPeopleBackend != nil,
		organizations:        opts.OrganizationBackend != nil,
		chatDiscovery:        opts.ChatDiscoveryBackend != nil,
		visualSearch:         opts.VisualSearcher != nil,
		embeddingStatus:      opts.EmbeddingStatus != nil,
		savedViews:           opts.SavedViews != nil,
		meetings:             opts.Meetings != nil,
		meetingRecords:       opts.Meetings != nil && opts.MeetingRecords,
		meetingSuggestions:   opts.Meetings != nil && opts.MeetingSuggestions,
		meetingDecisions:     opts.Meetings != nil && opts.MeetingDecisions,
		personAgenda:         opts.PersonAgendaBackend != nil,
		personCards:          opts.PersonCardsBackend != nil && !opts.DelegatedOnly,
		personTier:           opts.PersonTierBackend != nil,
		kata:                 opts.Kata != nil,
		kataLookup:           opts.Kata != nil && opts.KataLookup,
		kataDocbank:          opts.Kata != nil && opts.KataDocbank,
		contactRoutes:        opts.ContactRoutesBackend != nil,
		emailFamily:          opts.EmailFamilyBackend != nil,
		identityReview:       opts.IdentityReview != nil,
		personCardDAV:        opts.PersonCardDAV != nil,
		messageTags:          opts.MessageTags != nil,
		messageArchive:       opts.MessageArchive != nil,
		calEvents:            opts.CalEvents != nil,
		timeline:             opts.Timeline != nil,
		personCreate:         opts.PersonCreator != nil,
		personCreateIfExists: opts.PersonCreateIfExists,
	}
}

// stableOperationCatalogs owns the immutable schemas registered with the SDK.
// The SDK schema cache keys explicit schemas by pointer identity, so reuse the
// catalog roots for capabilities that are actually served. Build each catalog
// only when used so unused combinations do not delay startup or retain schemas.
var stableOperationCatalogs operationCatalogCache

type operationCatalogCache struct {
	catalogs sync.Map // map[catalogCapabilities][]toolDefinition
}

func (c *operationCatalogCache) get(capabilities catalogCapabilities) []toolDefinition {
	if definitions, ok := c.catalogs.Load(capabilities); ok {
		if cached, ok := definitions.([]toolDefinition); ok {
			return cached
		}
	}
	definitions := buildOperationCatalog(capabilities)
	actual, _ := c.catalogs.LoadOrStore(capabilities, definitions)
	if cached, ok := actual.([]toolDefinition); ok {
		return cached
	}
	return definitions
}

func operationCatalog(opts ServeOptions, _ *handlers) []toolDefinition {
	definitions := []toolDefinition{}
	if !opts.DelegatedOnly {
		definitions = slices.Clone(stableOperationCatalogs.get(capabilitiesFor(opts)))
		if opts.DeliveryPolicies != nil {
			definitions = append(definitions, stableDeliveryPolicyDefinitions...)
		}
		if opts.IdentityScoring != nil {
			definitions = append(definitions, stableIdentityScoringDefinitions...)
		}
	}
	if opts.DelegatedOnly && opts.Engine != nil {
		for _, definition := range stableOperationCatalogs.get(capabilitiesFor(opts)) {
			if permission, ok := agentToolPermission(definition.name); ok && slices.Contains(opts.GrantPermissions, string(permission)) {
				definitions = append(definitions, definition)
			}
		}
	}
	definitions = append(definitions, calendarToolsFor(opts)...)
	if opts.Drafts != nil {
		for _, command := range opts.DraftCommands {
			if definition, ok := stableDraftDefinitions[command]; ok {
				definitions = append(definitions, definition)
			}
		}
	}
	if _, supported := opts.PeopleBackend.(NamedPersonPromoter); supported && !opts.legacyHTTP {
		for i := range definitions {
			if definitions[i].name == ToolPromotePerson {
				definitions[i] = namedPromotionDefinition()
			}
		}
	}
	definitions = slices.DeleteFunc(definitions, func(d toolDefinition) bool { return !opts.Families.allows(d.name) })
	// Metadata discovery is safe even with no archive grants or backend.
	definitions = append(definitions, stableToolDiscoveryDefinition)
	sort.Slice(definitions, func(i, j int) bool { return definitions[i].name < definitions[j].name })
	return definitions
}

func calendarToolsFor(opts ServeOptions) []toolDefinition {
	if opts.Calendar == nil {
		return nil
	}
	if !opts.DelegatedOnly {
		return stableCalendarTools()
	}
	return slices.DeleteFunc(slices.Clone(stableCalendarTools()), func(d toolDefinition) bool {
		request := calcontrol.Request{Action: strings.TrimPrefix(d.name, "calendar_")}
		for _, permission := range calcontrol.RequestPermissions(request) {
			if !slices.Contains(opts.GrantPermissions, string(permission)) {
				return true
			}
		}
		return false
	})
}

func buildOperationCatalog(capabilities catalogCapabilities) []toolDefinition {
	definitions := operationDefinitions(capabilities)
	available := definitions[:0]
	for _, definition := range definitions {
		if definition.availability(capabilities) {
			if !capabilities.collections && definition.inputSchema != nil {
				delete(definition.inputSchema.Properties, "collection")
			}
			available = append(available, definition)
		}
	}
	sort.Slice(available, func(i, j int) bool {
		return available[i].name < available[j].name
	})
	return available
}

func operationDefinitions(capabilities catalogCapabilities) []toolDefinition {
	definitions := []toolDefinition{
		listCalendarEventsDefinition(),
		timelineDefinition(),
		aggregateDefinition(nil),
		listMessageCollectionsDefinition(),
		createSavedViewDefinition(nil),
		deleteSavedViewDefinition(nil),
		exportAttachmentDefinition(nil),
		exportEMLDefinition(),
		findSimilarMessagesDefinition(nil),
		getAttachmentDefinition(nil),
		getMessageDefinition(nil),
		getMessageRecordsDefinition(),
		messageTagDefinition(false),
		messageTagDefinition(true),
		messageArchiveDefinition(),
		getIdentityMatchDefinition(),
		getPersonMergeContextDefinition(),
		getCardDAVPublicationDefinition(),
		previewCardDAVPublicationDefinition(),
		getCardDAVSyncStatusDefinition(),
		getMeetingRecordDefinition(),
		suggestMeetingLinksDefinition(),
		meetingDecisionDefinition(ToolLinkMeeting, "Link two archived meeting copies.", (*handlers).linkMeeting),
		meetingDecisionDefinition(ToolUnlinkMeeting, "Split two archived meeting copies.", (*handlers).unlinkMeeting),
		meetingDecisionDefinition(ToolResetMeetingLink, "Clear a saved meeting choice.", (*handlers).resetMeetingLink),
		getMeetingContextDefinition(nil),
		getMeetingMetricsDefinition(nil),
		getPersonNotesDefinition(nil),
		getPersonProfileDefinition(nil),
		getPersonRelationshipDefinition(nil),
		getPersonAgendaDefinition(),
		getPersonCardDefinition(),
		previewPersonTiersDefinition(),
		explainPersonTierDefinition(),
		findContactCandidatesDefinition(),
		getEmailFamilyDefinition(),
		getPersonMessagingRoutesDefinition(),
		getSavedViewDefinition(nil),
		getStatsDefinition(nil),
		listMessagesDefinition(nil),
		listThreadDefinition(),
		listIdentityMatchesDefinition(),
		listMeetingActionItemsDefinition(nil),
		listDirectoryPeopleDefinition(nil),
		searchSemanticPeopleDefinition(),
		listOrganizationsDefinition(),
		findChatDefinition(),
		listRelationshipsDefinition(nil),
		listSavedViewsDefinition(nil),
		querySQLDefinition(),
		runSavedViewDefinition(nil),
		searchByDomainsDefinition(nil),
		searchMediaDefinition(),
		searchInMessageDefinition(nil, capabilities.vectorInMessage),
		searchMessageBodiesDefinition(nil),
		searchMessagesDefinition(nil, capabilities.semanticSearch),
		searchMetadataDefinition(nil),
		searchPeopleDefinition(nil),
		searchPersonFilesDefinition(nil),
		searchVisualAttachmentsDefinition(),
		embeddingStatusDefinition(),
		semanticSearchMessagesDefinition(nil, capabilities.semanticSearch),
		stageDeletionDefinition(capabilities.deletionSelection),
		promotePersonDefinition(nil),
		createPersonDefinition(capabilities.personCreateIfExists),
		acceptIdentityMatchDefinition(),
		mergePersonDefinition(),
		approveCardDAVPublicationDefinition(),
		syncCardDAVDefinition(),
		rejectIdentityMatchDefinition(),
		updatePersonNotesDefinition(nil),
		setPersonContactListDefinition(nil),
		updateSavedViewDefinition(nil),
	}
	definitions = append(definitions, kataDefinitions(capabilities.kataDocbank)...)

	return definitions
}

func querySQLDefinition() toolDefinition {
	result := outputSchemaFor[query.QueryResult]()
	result.Schema = ""
	accepted := outputSchemaFor[daemonclient.CacheBuildAccepted]()
	accepted.Schema = ""
	definition := readDefinition(
		ToolQuerySQL,
		"Run read-only SQL against the analytics cache. Files outside the cache and network access are unavailable. Set fresh to request a coalesced background refresh; an accepted build returns a job ID instead of rows.",
		closedObject(map[string]*jsonschema.Schema{
			"sql":   stringSchema("One read-only SQL statement"),
			"fresh": booleanSchema("Request a background cache check including writes committed before this request"),
		}, "sql"),
		&jsonschema.Schema{Schema: schema202012, Type: "object", OneOf: []*jsonschema.Schema{result, accepted}},
		(*handlers).querySQL,
	)
	definition.availability = func(capabilities catalogCapabilities) bool { return capabilities.sqlQuery }
	return definition
}

func readDefinition(
	name, description string,
	inputSchema, outputSchema *jsonschema.Schema,
	handler catalogToolHandler,
) toolDefinition {
	return toolDefinition{
		name:         name,
		description:  description,
		annotations:  toolAnnotations(true),
		availability: alwaysAvailable,
		security:     toolSecurityRead,
		inputSchema:  inputSchema,
		outputSchema: outputSchema,
		handler:      handler,
	}
}

func writeDefinition(
	name, description string,
	inputSchema, outputSchema *jsonschema.Schema,
	handler catalogToolHandler,
) toolDefinition {
	return toolDefinition{
		name:         name,
		description:  description,
		annotations:  toolAnnotations(false),
		availability: alwaysAvailable,
		security:     toolSecurityWrite,
		inputSchema:  inputSchema,
		outputSchema: outputSchema,
		handler:      handler,
	}
}

func profileWriteDefinition(
	name, description string,
	inputSchema, outputSchema *jsonschema.Schema,
	handler catalogToolHandler,
) toolDefinition {
	definition := writeDefinition(name, description, inputSchema, outputSchema, handler)
	definition.security = toolSecurityProfileWrite
	return definition
}

func destructiveWriteDefinition(
	name, description string,
	inputSchema, outputSchema *jsonschema.Schema,
	handler catalogToolHandler,
) toolDefinition {
	definition := writeDefinition(name, description, inputSchema, outputSchema, handler)
	trueValue := true
	definition.annotations.DestructiveHint = &trueValue
	return definition
}

func explicitlyConfirmedWriteDefinition(
	name, description string,
	inputSchema, outputSchema *jsonschema.Schema,
	handler catalogToolHandler,
	security toolSecurityClass,
) toolDefinition {
	definition := destructiveWriteDefinition(name, description, inputSchema, outputSchema, handler)
	definition.security = security
	return definition
}

func alwaysAvailable(catalogCapabilities) bool { return true }

func similarMessagesAvailable(c catalogCapabilities) bool { return c.similarMessages }

func peopleAvailable(c catalogCapabilities) bool { return c.people }

func directoryPeopleAvailable(c catalogCapabilities) bool { return c.directoryPeople }

func savedViewsAvailable(c catalogCapabilities) bool { return c.savedViews }

func meetingsAvailable(c catalogCapabilities) bool { return c.meetings }

func meetingRecordsAvailable(c catalogCapabilities) bool { return c.meetingRecords }

func meetingSuggestionsAvailable(c catalogCapabilities) bool { return c.meetingSuggestions }

func meetingDecisionsAvailable(c catalogCapabilities) bool { return c.meetingDecisions }

func personAgendaAvailable(c catalogCapabilities) bool { return c.personAgenda }

func toolAnnotations(readOnly bool) *sdkmcp.ToolAnnotations {
	falseValue := false
	return &sdkmcp.ToolAnnotations{
		DestructiveHint: &falseValue,
		OpenWorldHint:   &falseValue,
		ReadOnlyHint:    readOnly,
	}
}

func closedObject(properties map[string]*jsonschema.Schema, required ...string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Schema:               schema202012,
		Type:                 "object",
		Properties:           properties,
		Required:             required,
		AdditionalProperties: rejectAllSchema(),
	}
}

func rejectAllSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Not: &jsonschema.Schema{}}
}

func stringSchema(description string, values ...string) *jsonschema.Schema {
	schema := &jsonschema.Schema{Type: "string", Description: description}
	if len(values) > 0 {
		schema.Enum = make([]any, len(values))
		for i, value := range values {
			schema.Enum[i] = value
		}
	}
	return schema
}

func booleanSchema(description string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "boolean", Description: description}
}

func safeIDSchema(description string) *jsonschema.Schema {
	return boundedIntegerSchema(description, 1, contract.MaxJSONSafeInteger)
}

func nonNegativeIntegerSchema(description string, defaultValue int) *jsonschema.Schema {
	schema := boundedIntegerSchema(description, 0, contract.MaxJSONSafeInteger)
	schema.Default = jsontext.Value([]byte(jsontext.Value(defaultValueString(defaultValue))))
	return schema
}

func signedSafeIntegerSchema(description string, defaultValue int) *jsonschema.Schema {
	schema := boundedIntegerSchema(description, -contract.MaxJSONSafeInteger, contract.MaxJSONSafeInteger)
	schema.Default = jsontext.Value([]byte(jsontext.Value(defaultValueString(defaultValue))))
	return schema
}

func boundedIntegerSchema(description string, minimum, maximum float64) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "integer",
		Description: description,
		Minimum:     &minimum,
		Maximum:     &maximum,
	}
}

func scoreSchema(description string) *jsonschema.Schema {
	minimum, maximum := float64(0), float64(1)
	return &jsonschema.Schema{
		Type:        "number",
		Description: description,
		Minimum:     &minimum,
		Maximum:     &maximum,
		Default:     jsontext.Value("0"),
	}
}

func defaultValueString(value int) string {
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return string(data)
}

func outputSchemaFor[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	schema.Schema = schema202012
	return schema
}

// successOrFailureOutputSchema keeps success references relative to the root
// without modifying either reusable input schema.
func successOrFailureOutputSchema(output, failure *jsonschema.Schema) *jsonschema.Schema {
	success := *output
	success.Schema = ""
	success.Defs = nil
	success.Definitions = nil
	refusal := *failure
	refusal.Schema = ""
	return &jsonschema.Schema{
		Schema:      schema202012,
		Type:        "object",
		Defs:        output.Defs,
		Definitions: output.Definitions,
		AnyOf:       []*jsonschema.Schema{&success, &refusal},
	}
}

func searchMessagesOutputSchema() *jsonschema.Schema {
	metadata := outputSchemaFor[messages.SearchMetadataResponse]()
	metadata.Schema = ""
	semantic := outputSchemaFor[messages.SearchMessageBodiesResponse]()
	semantic.Schema = ""
	return &jsonschema.Schema{
		Schema: schema202012,
		Type:   "object",
		OneOf:  []*jsonschema.Schema{metadata, semantic},
	}
}

func sourceIDProperty() *jsonschema.Schema {
	return safeIDSchema("Limit results to one source, by its ID from get_stats. Cannot be combined with account or collection.")
}

func accountProperty() *jsonschema.Schema {
	return stringSchema("Filter by account: a source email or display name in any letter case (the whole source), a virtual account key from get_stats (identity:... or unattributed:...), or another confirmed address (mail attributed to it on every source)")
}

func afterProperty() *jsonschema.Schema {
	return stringSchema("Only messages after this date (YYYY-MM-DD)")
}

func beforeProperty() *jsonschema.Schema {
	return stringSchema("Only messages before this date (YYYY-MM-DD)")
}

func searchLimitProperty() *jsonschema.Schema {
	return nonNegativeIntegerSchema("Maximum results to return (default 20)", 20)
}

func offsetProperty() *jsonschema.Schema {
	return nonNegativeIntegerSchema("Number of results to skip for pagination (default 0)", 0)
}

const (
	searchOperatorDoc = "Supported operators: from:, to:, cc:, bcc:, subject:, label: (or l:), list:, message_type:, conversation_id:, filename: (attachment name substring), has:attachment, " +
		"before:/after: (YYYY-MM-DD), older_than:/newer_than: (e.g. 7d, 2w, 1m, 1y), larger:/smaller: (e.g. 5M), " +
		"account:, received: (exact addresses; received: excludes sent mail and calendar events). " +
		"from: matches full email addresses exactly, domains by suffix, and other values within sender names, addresses, or phone numbers. Bare domains on to: match any address at that domain. " +
		"from:me finds messages the owner sent (Gmail and IMAP mail only from addresses confirmed with msgvault identity add), to:me/cc:me/bcc:me their confirmed identities by field. " +
		"Different operators are ANDed; " +
		"repeated from: values are ANDed; repeated account: or received: values are ORed. " +
		"Put - before a term or filter to exclude its matches: plan -annual finds messages with plan but without annual. Parentheses do not group terms."
	searchMetadataOperatorDoc = searchOperatorDoc + " " +
		"Full-text message search accepts a standalone unquoted | between complete alternatives for OR; other modes read pipes as text."
	searchMetadataFreeTextDoc = "Free text matches subject, snippet, and sender/recipient metadata only (not bodies). " +
		"Use search_message_bodies for body keywords or semantic_search_messages for vector/hybrid search."
	searchMetadataPaginationDoc = "Results are newest-first and exclude messages deleted from their source; " +
		"use before:/after: to scope a date range. " +
		"Paginate with offset/limit (default limit 20, max 50). " +
		"Response: data, total, returned, offset, has_more."
)

const searchMirroredFilesDoc = "For mirrored file content use search_media when available."

func conversationProperty() *jsonschema.Schema {
	return stringSchema("Page by newest match. list_thread(id) opens the best match. newest_at, count, and participants (From, To, Cc) cover all visible messages.", "conversation")
}

func searchMetadataDefinition(_ *handlers) toolDefinition {
	searchIntro := "Search message metadata using a subset of Gmail query syntax (not full Gmail compatibility). " +
		searchMetadataOperatorDoc + " " + searchMetadataFreeTextDoc + " "
	queryDesc := "Free text, operators, or both: 'budget from:alice subject:meeting after:2024-01-01'. " +
		"from: takes a name, address, or domain."
	return readDefinition(
		messages.ToolSearchMetadata,
		searchIntro+searchMetadataPaginationDoc+
			"For body keywords use search_message_bodies; for vector/hybrid search use semantic_search_messages. "+searchMirroredFilesDoc,
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgQuery:    stringSchema(queryDesc),
			"group_by":           conversationProperty(),
			contract.ArgSourceID: sourceIDProperty(),
			contract.ArgAccount:  accountProperty(),
			"collection":         collectionProperty(),
			contract.ArgLimit:    searchLimitProperty(),
			contract.ArgOffset:   offsetProperty(),
		}, contract.ArgQuery),
		outputSchemaFor[messages.MetadataPage[messages.MetadataItem]](),
		(*handlers).SearchMetadata,
	)
}

func searchMessagesDefinition(_ *handlers, vectorAvailable bool) toolDefinition {
	description := "Deprecated compatibility tool; use search_metadata when mode is omitted and semantic_search_messages for mode=vector or mode=hybrid. " + searchMirroredFilesDoc + " " +
		searchMetadataOperatorDoc + " " + searchMetadataFreeTextDoc + " " + searchMetadataPaginationDoc
	properties := map[string]*jsonschema.Schema{
		contract.ArgQuery: stringSchema(
			"Search query; omit mode for metadata search or set mode=vector|hybrid for semantic search",
		),
		contract.ArgSourceID: sourceIDProperty(),
		contract.ArgAccount:  accountProperty(),
		"collection":         collectionProperty(),
		contract.ArgLimit:    searchLimitProperty(),
		contract.ArgOffset:   offsetProperty(),
	}
	if vectorAvailable {
		properties[contract.ArgMode] = stringSchema("Search mode: vector or hybrid. Omit for metadata search.", messages.SearchModeVector, messages.SearchModeHybrid)
		properties["explain"] = booleanSchema("Include per-signal scores for vector/hybrid results")
		properties[contract.ArgMinScore] = scoreSchema("Minimum semantic score for returned chunk excerpts; does not filter ranked messages")
	}
	return readDefinition(
		messages.ToolSearchMessages,
		description,
		closedObject(properties, contract.ArgQuery),
		searchMessagesOutputSchema(),
		(*handlers).SearchMessages,
	)
}

func searchMessageBodiesDefinition(_ *handlers) toolDefinition {
	searchIntro := "Keyword full-text search over message bodies. " + searchMirroredFilesDoc + " " +
		"Returns messages whose body text contains the query terms, newest-first, " +
		"each with matches — up to 5 excerpt snippets centered on matched terms. " +
		hiddenTextFlagDoc +
		"Backend excerpts may omit char_offset and line when efficient source locations are unavailable; use search_in_message when exact locations are needed. " +
		"When matches_truncated is true on a hit, more than 5 excerpts matched — use search_in_message or get_message to read the full body. " +
		"Known Gmail operators (from:, subject:, label:, etc.) apply as metadata filters only and do not satisfy the free-text requirement. " +
		"Filter-only queries such as from:alice are rejected — use search_metadata for filter-only queries. " +
		"Unrecognized word:value tokens (e.g. RXD2:V2) are treated as literal body text, not filters. " +
		"Query syntax: space-separated words are ANDed (each must appear somewhere in the body); " +
		"a double-quoted phrase is one exact phrase (e.g. \"RXD2 V2\"); OR and | are not supported, so run one search for each alternative. " +
		searchOperatorDoc + " "
	queryDesc := "Body search query with at least one free-text term (bare word or quoted phrase). " +
		"Gmail operators (from:, subject:, etc.) are metadata filters, not body search — " +
		"subject:test alone is rejected; combine with body terms (from:alice budget) or use search_metadata for filter-only queries. " +
		"Unrecognized word:value tokens (RXD2:V2) are literal text. " +
		"Space-separated words are ANDed; double quotes match an exact phrase; OR and | are not supported."
	return readDefinition(
		messages.ToolSearchMessageBodies,
		searchIntro+
			"Messages deleted from their source are excluded. "+
			"Paginate with offset/limit (default limit 20, max 50). Response: data, returned, offset, has_more. "+
			"Body search does not return a total; use has_more to detect more pages. "+
			"Delegated body search requires one selected account; pass account when the grant covers several accounts.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgQuery:    stringSchema(queryDesc),
			"group_by":           conversationProperty(),
			contract.ArgSourceID: sourceIDProperty(),
			contract.ArgAccount:  accountProperty(),
			"collection":         collectionProperty(),
			contract.ArgLimit:    searchLimitProperty(),
			contract.ArgOffset:   offsetProperty(),
		}, contract.ArgQuery),
		outputSchemaFor[messages.BodySearchPage[messages.KeywordItem]](),
		(*handlers).SearchMessageBodies,
	)
}

func semanticSearchMessagesDefinition(_ *handlers, vectorAvailable bool) toolDefinition {
	if !vectorAvailable {
		return readDefinition(
			messages.ToolSemanticSearchMessages,
			"Semantic (embedding) search over message bodies is unavailable: vector search is not configured on this server. "+searchMirroredFilesDoc,
			closedObject(map[string]*jsonschema.Schema{
				contract.ArgQuery: stringSchema("Free-text query to embed (requires at least one free-text term)"),
			}, contract.ArgQuery),
			outputSchemaFor[messages.SearchMessageBodiesResponse](),
			(*handlers).SemanticSearchMessages,
		)
	}
	searchIntro := "Semantic (embedding) search over each preprocessed message subject and body. " +
		"Returns messages ranked by similarity to the query — there is no exact total, so page on has_more. " +
		"Each hit includes matches — embedded subject/body chunks ranked by semantic similarity (up to 5 per message), each with a score. " +
		"Vector char_offset and line locations may be omitted because preprocessing usually prevents exact raw-body mapping; use snippet terms with search_in_message keyword mode when navigation is needed. " +
		"min_score filters chunk excerpts only; it does not remove or reorder ranked messages. " +
		"Requires at least one free-text term (used to embed); filter-only queries must use search_metadata. " +
		"Known Gmail operators (from:, subject:, label:, etc.) apply as metadata filters only. " +
		"Vector and hybrid modes read pipes as text. " +
		searchOperatorDoc + " "
	queryDesc := "Free-text query to embed (requires at least one free-text term). Vector and hybrid modes read pipes as text. " +
		"Gmail operators are metadata filters, not body search; combine with body terms or use search_metadata for filter-only queries."
	mode := stringSchema("Search mode: vector (semantic only) or hybrid (BM25 + vector fused via RRF). Defaults to hybrid when omitted.", messages.SearchModeVector, messages.SearchModeHybrid)
	mode.Default = jsontext.Value(`"hybrid"`)
	return readDefinition(
		messages.ToolSemanticSearchMessages,
		searchIntro+
			"mode=vector for pure semantic search or mode=hybrid to fuse BM25 and vector ranking via RRF. "+
			"Paginate with offset/limit (default limit 20, max 50). Response: data, returned, offset, has_more, mode, pool_saturated, generation. "+
			"total is not available; use has_more to page. "+searchMirroredFilesDoc,
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgQuery:    stringSchema(queryDesc),
			contract.ArgSourceID: sourceIDProperty(),
			contract.ArgAccount:  accountProperty(),
			"collection":         collectionProperty(),
			contract.ArgLimit:    searchLimitProperty(),
			contract.ArgOffset:   offsetProperty(),
			contract.ArgMode:     mode,
			"explain":            booleanSchema("Include per-signal scores in the response (for debugging or ranking inspection)"),
			contract.ArgMinScore: scoreSchema("Minimum chunk similarity score for included match excerpts (default 0); does not filter ranked messages"),
			contract.ArgRerank: booleanSchema("Rescore top hits with the server's configured [vector.rerank] provider. " +
				"Omit to use the server default. Sends the query and top candidates' text to the configured provider. " +
				"Returns rerank_unavailable if no reranker is configured; rerank.fallback reports a provider failure while keeping retrieval order."),
		}, contract.ArgQuery),
		outputSchemaFor[messages.SearchMessageBodiesResponse](),
		(*handlers).SemanticSearchMessages,
	)
}

func getMessageDefinition(_ *handlers) toolDefinition {
	bodyFormat := stringSchema("Which body representation to page: auto (default, plain text when available, HTML fallback), text, or html.", messages.BodyFormatAuto, messages.BodyFormatText, messages.BodyFormatHTML)
	bodyFormat.Default = jsontext.Value(`"auto"`)
	return readDefinition(
		messages.ToolGetMessage,
		"Get message details including recipients, labels, attachments, and a slice of the message body. "+
			"sender_auth.verified covers only the sender domain; empty results mean the pinned receiver reported nothing. "+
			"Returns plain text when available; HTML-only messages return a body_html slice with body_format=html. "+
			"Set include_segments to return authored, quoted, forwarded, and signature byte ranges overlapping the body window, with absolute offsets and depth on quoted ranges. "+
			"With include_segments, auto pages HTML lacking stored text as converted text (body_format=html_text); offsets refer to it, not raw HTML. "+
			"Authored means no relay marker was recognized; markers are recognized in English, plus Thunderbird's German, French, Spanish (Spain), Italian, and Portuguese (Brazil and Portugal) separators and single-line dated reply headers, so other languages' history can appear authored. "+
			"Non-email messages get one authored range. "+
			hiddenTextFlagDoc+
			"Body paging mirrors search pagination: body_length=total bytes, offset=where this chunk starts, body_returned=bytes in this chunk, has_more=more body follows. "+
			"To read sequentially: call again with offset += body_returned. "+
			"To jump to a known match location: use center_at=<byte offset> to center the window on that location. "+
			"Note: snippet is pre-stored source metadata (may be empty for non-Gmail sources).",
		closedObject(map[string]*jsonschema.Schema{
			"id":                 safeIDSchema("Message ID"),
			"collection":         collectionProperty(),
			contract.ArgOffset:   nonNegativeIntegerSchema("Byte offset from the start of the selected body to begin reading (default 0). Ignored when center_at is provided.", 0),
			"center_at":          signedSafeIntegerSchema("Byte offset from the start of the selected body to center the window on. Takes precedence over offset.", -1),
			contract.ArgMaxChars: signedSafeIntegerSchema("Maximum selected-body bytes to return (default 2000, max 4000). Values above 4000 are clamped to 4000; zero or negative values use the default.", 2000),
			"body_format":        bodyFormat,
			"full_body":          booleanSchema("Return the complete selected body in one response, ignoring offset, center_at, and max_chars. Use only when the full content is explicitly needed."),
			"include_segments":   booleanSchema("Include body ranges; body_format=html returns segments_unavailable=unsupported_format."),
		}, "id"),
		outputSchemaFor[messages.GetMessageResponse](),
		(*handlers).GetMessage,
	)
}

func chunkInputSchemas(object string) (offset, length *jsonschema.Schema) {
	offset = nonNegativeIntegerSchema("Byte offset of the "+object+" to start this chunk at (default 0). Request offset += length until complete is true.", 0)
	length = boundedIntegerSchema(fmt.Sprintf("Maximum bytes in this chunk (1-%d, default %d)", download.MaxChunkBytes, download.DefaultChunkBytes), 1, download.MaxChunkBytes)
	length.Default = jsontext.Value(defaultValueString(download.DefaultChunkBytes))
	return offset, length
}

const chunkDownloadDescription = " Start at offset 0, then pass the returned sha256 with every nonzero offset and keep the same identifier and account. " +
	"Downloads retain a snapshot for 5 minutes, with at most 8 snapshots and 256 MiB total per server (256 MiB per object). " +
	"If the snapshot expires or is evicted, restart at offset 0 without sha256."

func exportEMLDefinition() toolDefinition {
	offset, length := chunkInputSchemas("message")
	return readDefinition(
		ToolExportEML,
		"Export one archived email as its original .eml bytes, exactly as the provider delivered them, in base64 chunks. "+
			"Pass exactly one of id (msgvault message ID) or source_message_id (provider ID, such as a Gmail message ID); "+
			"add account when a provider ID exists in more than one account. "+
			"Call from offset 0, then offset += length until complete is true; concatenate the decoded chunks and verify them against size and sha256 (of the whole message). "+
			"last_sync_at is the account's latest sync activity: provider messages newer than it may not be archived yet. "+
			"Messages without stored original MIME (chat and calendar sources, some imports) return raw_mime_unavailable. "+
			"Gmail, IMAP (including Outlook over IMAP), and mbox/eml/emlx/maildir imports hold the bytes msgvault received; "+
			"PST imports hold MIME rebuilt from Outlook data (source_type pst)."+chunkDownloadDescription,
		closedObject(map[string]*jsonschema.Schema{
			"id":                    safeIDSchema("msgvault message ID"),
			contract.ArgSourceMsgID: stringSchema("Provider message ID"),
			contract.ArgAccount:     stringSchema("Account identifier (email address) that narrows a source_message_id lookup"),
			contract.ArgOffset:      offset,
			contract.ArgLength:      length,
			"sha256":                stringSchema("Whole-object sha256 returned by the first chunk; required for offset greater than zero"),
		}),
		outputSchemaFor[exportEMLResponse](),
		(*handlers).exportEML,
	)
}

func listThreadDefinition() toolDefinition {
	limit := boundedIntegerSchema(fmt.Sprintf("Messages per page (1-%d, default %d)", query.ThreadMaxLimit, query.ThreadDefaultLimit), 1, query.ThreadMaxLimit)
	limit.Default = jsontext.Value(defaultValueString(query.ThreadDefaultLimit))
	return readDefinition(
		ToolListThread,
		"List visible archived messages in one conversation in chronological order (sent_at, undated last, then id). "+
			"SQLite compares instants to the millisecond, with ties in message-ID order. "+
			"Pass exactly one of id or source_message_id (any message in the thread) or thread_id (provider conversation ID, such as a Gmail threadId); "+
			"add account when a provider ID exists in more than one account. "+
			"Page with offset until has_more is false; total counts the whole conversation. "+
			"has_raw marks messages whose original .eml can be fetched with export_eml. "+
			"Messages deleted from the provider stay listed with deleted_from_source_at. "+
			"last_sync_at is the account's latest sync activity: newer replies may not be archived yet. "+
			"Hidden duplicates are excluded; last_sync_at does not establish conversation completeness.",
		closedObject(map[string]*jsonschema.Schema{
			"id":                    safeIDSchema("msgvault ID of any message in the conversation"),
			contract.ArgSourceMsgID: stringSchema("Provider ID of any message in the conversation"),
			contract.ArgThreadID:    stringSchema("Provider conversation ID"),
			contract.ArgAccount:     stringSchema("Account identifier (email address) that narrows a provider-ID lookup"),
			contract.ArgOffset:      nonNegativeIntegerSchema("Messages to skip (default 0)", 0),
			contract.ArgLimit:       limit,
		}),
		outputSchemaFor[query.ThreadPage](),
		(*handlers).listThread,
	)
}

func getAttachmentDefinition(_ *handlers) toolDefinition {
	// No defaults here: the SDK applies schema defaults to arguments, and
	// either argument being present selects chunk mode.
	offset, length := chunkInputSchemas("attachment")
	offset.Default, length.Default = nil, nil
	return readDefinition(
		ToolGetAttachment,
		"Get attachment content by attachment ID. Returns metadata as text and the file content as an embedded resource blob. Use get_message first to find attachment IDs. "+
			"Pass offset or length to download in base64 chunks instead (no embedded resource): call from offset 0, then offset += length until complete is true, "+
			"and verify the decoded concatenation against size and sha256. Full embedded responses are limited to 50 MiB."+chunkDownloadDescription,
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgAttachmentID: safeIDSchema("Attachment ID (from get_message response)"),
			contract.ArgOffset:       offset,
			contract.ArgLength:       length,
			"sha256":                 stringSchema("Whole-object sha256 returned by the first chunk; required for offset greater than zero"),
		}, contract.ArgAttachmentID),
		outputSchemaFor[getAttachmentResponse](),
		(*handlers).getAttachment,
	)
}

func exportAttachmentDefinition(_ *handlers) toolDefinition {
	return writeDefinition(
		ToolExportAttachment,
		"Save an attachment to the local filesystem. Use this for file types that cannot be displayed inline (e.g. PDFs, documents). Returns the saved file path.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgAttachmentID: safeIDSchema("Attachment ID (from get_message response)"),
			contract.ArgDestination:  stringSchema("Directory to save the file to (default: ~/Downloads)"),
		}, contract.ArgAttachmentID),
		outputSchemaFor[exportAttachmentResponse](),
		(*handlers).exportAttachment,
	)
}

func searchInMessageDefinition(_ *handlers, vectorAvailable bool) toolDefinition {
	description := "Find matches within one message body. Default mode=keyword finds literal term occurrences. " +
		"Each match includes char_offset (byte offset into the plain-text body, or the raw HTML body for HTML-only mail), snippet, and line. " +
		"This is the same body get_message returns with the automatic body format. " +
		"Use char_offset with get_message center_at to read a larger window around any match."
	properties := map[string]*jsonschema.Schema{
		"id":               safeIDSchema("Message ID"),
		contract.ArgQuery:  stringSchema("Search query (keyword term, or semantic query when mode=vector)"),
		contract.ArgLimit:  nonNegativeIntegerSchema("Maximum matches to return (default 10)", 10),
		contract.ArgOffset: offsetProperty(),
	}
	if vectorAvailable {
		description = "Find matches within one message body. Default mode=keyword finds literal term occurrences. " +
			"mode=vector scores each embedded chunk by semantic similarity to the query (best first, with score on each match). " +
			"Keyword matches include raw-body char_offset and line. Vector matches always include snippet and score; char_offset and line may be omitted after preprocessing. " +
			"Use a present char_offset with get_message center_at to read a larger window around the match."
		mode := stringSchema("Search mode: keyword (default, literal term) or vector (semantic chunk scoring)", messages.SearchModeKeyword, messages.SearchModeVector)
		mode.Default = jsontext.Value(`"keyword"`)
		properties[contract.ArgMode] = mode
		properties[contract.ArgMinScore] = scoreSchema("Minimum chunk similarity score (0–1) when mode=vector (default 0)")
	}
	return readDefinition(
		messages.ToolSearchInMessage,
		description+" "+hiddenTextFlagDoc,
		closedObject(properties, "id", contract.ArgQuery),
		outputSchemaFor[messages.SearchInMessageResponse](),
		(*handlers).SearchInMessage,
	)
}

func listMessagesDefinition(_ *handlers) toolDefinition {
	return readDefinition(
		messages.ToolListMessages,
		"List messages with optional filters, newest-first. "+
			"Pass conversation_id to enumerate a thread's messages, then call get_message(id) per message to read bodies — "+
			"there is deliberately no bulk body fetch, to avoid loading huge threads into the context window. "+
			"Paginate with offset/limit (default limit 20, max 50). Response: data, total, returned, offset, has_more. "+
			"total=-1 because the full count is not computed; use has_more for paging.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgSourceID: sourceIDProperty(),
			contract.ArgAccount:  accountProperty(),
			"collection":         collectionProperty(),
			contract.ArgFrom:     stringSchema("Filter by sender email address"),
			"to":                 stringSchema("Filter by recipient email address"),
			"label":              stringSchema("Filter by Gmail label"),
			contract.ArgAfter:    afterProperty(),
			contract.ArgBefore:   beforeProperty(),
			"has_attachment":     booleanSchema("Only messages with attachments"),
			"conversation_id":    safeIDSchema("Filter by conversation/thread ID"),
			contract.ArgLimit:    searchLimitProperty(),
			contract.ArgOffset:   offsetProperty(),
		}),
		outputSchemaFor[messages.ListMessagesResponse](),
		(*handlers).ListMessages,
	)
}

func getStatsDefinition(_ *handlers) toolDefinition {
	return readDefinition(
		messages.ToolGetStats,
		"Get archive overview: total messages, size, attachment count, and accounts.",
		closedObject(map[string]*jsonschema.Schema{}),
		outputSchemaFor[messages.GetStatsResponse](),
		(*handlers).GetStats,
	)
}

func aggregateDefinition(_ *handlers) toolDefinition {
	return readDefinition(
		messages.ToolAggregate,
		"Get grouped statistics (top senders, recipients, domains, labels, mailing lists, or message volume by calendar year). "+
			"Returns an object with a data array containing objects with fields Key, Count, TotalSize, AttachmentSize, AttachmentCount, and TotalUnique.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgGroupBy:  stringSchema("Dimension to group by. When 'time', buckets are by calendar year only (Key is a year string like \"2024\").", contract.ArgSender, "recipient", "domain", "label", contract.ArgList, "time"),
			contract.ArgSourceID: sourceIDProperty(),
			contract.ArgAccount:  accountProperty(),
			"collection":         collectionProperty(),
			contract.ArgLimit:    nonNegativeIntegerSchema("Maximum results to return (default 50)", 50),
			contract.ArgAfter:    afterProperty(),
			contract.ArgBefore:   beforeProperty(),
		}, contract.ArgGroupBy),
		outputSchemaFor[messages.AggregateResponse](),
		(*handlers).Aggregate,
	)
}

func searchByDomainsDefinition(_ *handlers) toolDefinition {
	return readDefinition(
		messages.ToolSearchByDomains,
		"Find messages where any participant (from, to, or cc) belongs to one of the given domains. Searches all accounts available to this session. "+
			"Useful for finding all communication with a company regardless of direction. Returns data, returned, offset, has_more, and total (always -1); page with offset while has_more is true.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgDomains: stringSchema("Comma-separated domain names (e.g. 'gobright.com,ascentae.com')"),
			contract.ArgLimit:   nonNegativeIntegerSchema("Maximum results to return (default 100, max 500)", 100),
			contract.ArgOffset:  offsetProperty(),
			contract.ArgAfter:   afterProperty(),
			contract.ArgBefore:  beforeProperty(),
		}, contract.ArgDomains),
		outputSchemaFor[messages.SearchByDomainsResponse](),
		(*handlers).SearchByDomains,
	)
}

func stageDeletionDefinition(selection bool) toolDefinition {
	input := closedObject(map[string]*jsonschema.Schema{
		contract.ArgSourceID: sourceIDProperty(),
		contract.ArgAccount:  accountProperty(),
		contract.ArgQuery:    stringSchema("Gmail-style search query (e.g. 'from:linkedin subject:job alert'). Cannot be combined with structured filters."),
		contract.ArgFrom:     stringSchema("Filter by sender email address"),
		"domain":             stringSchema("Filter by sender domain (e.g. 'linkedin.com')"),
		"label":              stringSchema("Filter by Gmail label (e.g. 'CATEGORY_PROMOTIONS')"),
		contract.ArgAfter:    afterProperty(),
		contract.ArgBefore:   beforeProperty(),
		"has_attachment":     booleanSchema("Only messages with attachments"),
	})
	description := fmt.Sprintf("Stage deletion without deleting immediately. Queries select Gmail, Microsoft Graph, and IMAP mail, report undeletable matches in skipped_count, and refuse above %d matches or when none are deletable. Structured filters select eligible Gmail and Microsoft Graph mail. ", maxStageDeletionResults) +
		"Use EITHER 'query' (Gmail-style search) OR structured filters (from, domain, label, etc.), not both. "
	output := outputSchemaFor[stageDeletionResponse]()
	if selection {
		input.Properties["selection"] = selectionProperty(input)
		description += "Alternatively pass only a 'selection' built from explore_deletion_selection; the client must confirm its query, filters, exclusions, counts, and sample message IDs. "
		output = operationalOutputSchema(output)
	}
	description += "To execute, set '[deletion] remote_enabled = true' in the invoking CLI's config.toml for durable consent, then run 'msgvault deletion execute <batch_id>'. One-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault deletion execute <batch_id>."
	return writeDefinition(ToolStageDeletion, description, input, output, (*handlers).stageDeletion)
}

func findSimilarMessagesDefinition(_ *handlers) toolDefinition {
	definition := readDefinition(
		messages.ToolFindSimilarMessages,
		"Find messages whose embeddings are closest to the given message. Requires vector search to be configured and an active index generation.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgMessageID: safeIDSchema("Seed message ID; its embedding is used as the query vector"),
			contract.ArgLimit:     nonNegativeIntegerSchema("Maximum results to return (default 20)", 20),
			contract.ArgSourceID:  sourceIDProperty(),
			contract.ArgAccount:   accountProperty(),
			"message_type":        stringSchema("Restrict results to one message type, such as email, sms, mms, fbmessenger, or calendar_event"),
			contract.ArgAfter:     afterProperty(),
			contract.ArgBefore:    beforeProperty(),
			"has_attachment":      booleanSchema("Only messages with attachments"),
		}, contract.ArgMessageID),
		outputSchemaFor[messages.SimilarMessagesResponse](),
		(*handlers).FindSimilarMessages,
	)
	definition.availability = similarMessagesAvailable
	return definition
}

func searchPersonFilesDefinition(_ *handlers) toolDefinition {
	limit := boundedIntegerSchema("Maximum metadata results to return (default 100, max 100)", 1, 100)
	limit.Default = jsontext.Value("100")
	direction := stringSchema("How the owning message relates to the person",
		"from_person", "to_person", "group")
	mimeFamily := stringSchema("Stable MIME family",
		"image", "pdf", "audio", "video", messages.BodyFormatText, "document", "archive", "other")
	return readDefinition(
		messages.ToolSearchPersonFiles,
		"Search authoritative attachment metadata for one durable person. Results preserve exact attachment occurrence, owning message, conversation, source, matched participant, role, and direction provenance.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgPersonID: safeIDSchema("Durable person ID"),
			"directions": {
				Type: schemaTypeArray, Description: "Optional union of from_person, to_person, and group",
				Items: direction,
			},
			contract.ArgAfter:  stringSchema("Only messages on or after YYYY-MM-DD"),
			contract.ArgBefore: stringSchema("Only messages before YYYY-MM-DD"),
			"filename":         stringSchema("Case-insensitive filename substring filter"),
			"mime_families": {
				Type: schemaTypeArray, Description: "Optional stable MIME-family filter",
				Items: mimeFamily,
			},
			contract.ArgLimit:  limit,
			contract.ArgCursor: stringSchema("Opaque cursor from the previous metadata page"),
		}, contract.ArgPersonID),
		outputSchemaFor[generated.PersonFileSearchHTTPResponse](),
		(*handlers).SearchPersonFiles,
	)
}

type getAttachmentResponse struct {
	Docbank  []ledger.DocbankAttachmentRef `json:"docbank,omitempty"`
	Filename string                        `json:"filename"`
	MIMEType string                        `json:"mime_type"`
	Size     int64                         `json:"size"`
	// Chunk fields are present only when the call passed offset or length.
	Offset     *int64  `json:"offset,omitzero"`
	Length     *int64  `json:"length,omitzero"`
	SHA256     *string `json:"sha256,omitzero"`
	Complete   *bool   `json:"complete,omitzero"`
	DataBase64 *string `json:"data_base64,omitzero"`
}

type exportAttachmentResponse struct {
	Path     string `json:"path"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	Warning  string `json:"warning,omitempty"`
}

type stageDeletionResponse struct {
	SkippedCount int    `json:"skipped_count,omitzero"`
	BatchID      string `json:"batch_id"`
	MessageCount int    `json:"message_count"`
	Status       string `json:"status"`
	NextStep     string `json:"next_step"`
}
