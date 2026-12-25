package daemonclient

import (
	"context"
	scopejson "encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// ErrNotSupported is returned for operations not available through the daemon API.
var ErrNotSupported = errors.New("operation not supported through daemon API")

const (
	apiValueCount   = "count"
	apiValueLabels  = "labels"
	apiValueSubject = "subject"
)

// Engine implements query.Engine by making HTTP calls to a msgvault daemon.
type Engine struct {
	store *Client
}

// QueryArchiveSQL uses the daemon's archive-only SQL endpoint. It never falls
// back to the owner's unrestricted SQL endpoint.
func (e *Engine) QueryArchiveSQL(ctx context.Context, sql string, fresh bool) (*query.QueryResult, *CacheBuildAccepted, error) {
	if e == nil || e.store == nil {
		return nil, nil, ErrNotSupported
	}
	return e.store.RunArchiveSQLQueryWithFresh(ctx, sql, fresh)
}

// Compile-time check that Engine implements query.Engine.
var _ query.Engine = (*Engine)(nil)
var _ query.TextEngine = (*Engine)(nil)
var _ query.CollectionScopeLister = (*Engine)(nil)
var _ query.CollectionScopeGetter = (*Engine)(nil)
var _ query.MessageBodySearcher = (*Engine)(nil)
var _ query.ConversationSearcher = (*Engine)(nil)
var _ query.SemanticMessageSearcher = (*Engine)(nil)
var _ query.DeletionTargetSearchResolver = (*Engine)(nil)
var _ query.BoundedDeletionTargetSearchResolver = (*Engine)(nil)
var _ query.DeletionTargetAggregateSearchResolver = (*Engine)(nil)

// NewEngine creates a new daemon-backed query engine.
func NewEngine(cfg Config) (*Engine, error) {
	c, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return &Engine{store: c}, nil
}

// NewEngineAdapter creates a query engine from an existing daemon client.
func NewEngineAdapter(c *Client) *Engine {
	return &Engine{store: c}
}

// IsRemote returns true because this engine is backed by HTTP rather than a
// direct local database handle.
func (e *Engine) IsRemote() bool {
	return true
}

// Close releases resources held by the engine.
func (e *Engine) Close() error {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.Close()
}

// SearchSemanticMessages runs the daemon's hybrid message search while
// preserving the TUI's exact source, drill-down, date, and attachment scope.
func (e *Engine) SearchSemanticMessages(
	ctx context.Context,
	request query.SemanticMessageSearchRequest,
) (*query.SemanticMessageSearchResult, error) {
	filter := request.Filter
	if filter.SourceIDs != nil {
		return nil, fmt.Errorf("%w: semantic TUI search does not support multi-account source scope", query.ErrSemanticSearchRefused)
	}
	if !query.SemanticMessageSearchSupportsFilter(filter) {
		return nil, fmt.Errorf("%w: semantic TUI search cannot preserve the current display-name or empty-value scope", query.ErrSemanticSearchRefused)
	}
	transportQuery := strings.TrimSpace(request.Query)
	if transportQuery == "" {
		return nil, fmt.Errorf("%w: semantic search requires a query", query.ErrSemanticSearchRefused)
	}

	parsedQuery := search.Parse(transportQuery)
	if parsedQuery.IncludeCold {
		return nil, fmt.Errorf("%w: use Fast or Deep search with include:cold", query.ErrSemanticSearchRefused)
	}
	parseErr := parsedQuery.Err()
	queryMessageTypes := parsedQuery.MessageTypes
	if parseErr != nil {
		// Semantic input is natural language. Quote the complete input so the
		// daemon parser treats operator-shaped text literally instead of
		// rejecting it before hybrid search can embed it.
		transportQuery = search.Format(&search.Query{TextTerms: []string{transportQuery}})
		queryMessageTypes = nil
	}

	messageTypes, noMessageTypeMatches := query.ScopedMessageTypes(queryMessageTypes, filter.MessageType)
	if noMessageTypeMatches {
		return &query.SemanticMessageSearchResult{}, nil
	}
	if parseErr == nil && len(parsedQuery.TextTerms) == 0 {
		return nil, fmt.Errorf("%w: semantic search requires free text", query.ErrSemanticSearchRefused)
	}
	if parseErr == nil {
		// Carry message types through the structured API parameter after
		// intersecting them with the TUI view. Removing them from q prevents
		// the daemon from combining the query and view scopes as a union.
		parsedQuery.MessageTypes = nil
		transportQuery = search.Format(parsedQuery)
	}

	response, err := e.store.GetCLIHybridSearch(ctx, CLIHybridSearchRequest{
		Query:        transportQuery,
		MessageTypes: messageTypes,
		Filter:       filter,
		Mode:         "hybrid",
		Limit:        request.Limit,
		Offset:       request.Offset,
	})
	if err != nil {
		return nil, err
	}
	messages := make([]query.MessageSummary, len(response.Results))
	for i, result := range response.Results {
		messages[i] = result.Message
	}
	return &query.SemanticMessageSearchResult{Messages: messages, HasMore: response.HasMore}, nil
}

// ============================================================================
// Helper Functions
// ============================================================================

// viewTypeToString converts a query.ViewType to its API string representation.
func viewTypeToString(v query.ViewType) string {
	switch v {
	case query.ViewSenders:
		return "senders"
	case query.ViewSenderNames:
		return "sender_names"
	case query.ViewRecipients:
		return "recipients"
	case query.ViewRecipientNames:
		return "recipient_names"
	case query.ViewDomains:
		return "domains"
	case query.ViewLabels:
		return apiValueLabels
	case query.ViewLists:
		return "lists"
	case query.ViewTime:
		return "time"
	default:
		return "senders"
	}
}

// sortFieldToString converts a query.SortField to its API string representation.
func sortFieldToString(f query.SortField) string {
	switch f {
	case query.SortByCount:
		return apiValueCount
	case query.SortBySize:
		return "size"
	case query.SortByAttachmentSize:
		return "attachment_size"
	case query.SortByName:
		return "name"
	default:
		return apiValueCount
	}
}

// sortDirectionToString converts a query.SortDirection to its API string representation.
func sortDirectionToString(d query.SortDirection) string {
	if d == query.SortAsc {
		return "asc"
	}
	return "desc"
}

// timeGranularityToString converts a query.TimeGranularity to its API string representation.
func timeGranularityToString(g query.TimeGranularity) string {
	switch g {
	case query.TimeYear:
		return "year"
	case query.TimeMonth:
		return "month"
	case query.TimeDay:
		return "day"
	default:
		return "month"
	}
}

func textViewTypeToString(v query.TextViewType) string {
	switch v {
	case query.TextViewConversations:
		return "conversations"
	case query.TextViewContacts:
		return "contacts"
	case query.TextViewContactNames:
		return "contact_names"
	case query.TextViewSources:
		return "sources"
	case query.TextViewLabels:
		return apiValueLabels
	case query.TextViewTime:
		return "time"
	default:
		return "contacts"
	}
}

func textSortFieldToString(f query.TextSortField) string {
	switch f {
	case query.TextSortByCount:
		return apiValueCount
	case query.TextSortByName:
		return "name"
	default:
		return "last_message"
	}
}

// messageSortFieldToString converts a query.MessageSortField to its API string representation.
func messageSortFieldToString(f query.MessageSortField) string {
	switch f {
	case query.MessageSortByDate:
		return "date"
	case query.MessageSortBySize:
		return "size"
	case query.MessageSortBySubject:
		return apiValueSubject
	default:
		return "date"
	}
}

func aggregateRowsFromGenerated(resp *generated.AggregateResponse) []query.AggregateRow {
	if resp == nil {
		return nil
	}
	rows := make([]query.AggregateRow, len(resp.Rows))
	for i, r := range resp.Rows {
		rows[i] = query.AggregateRow{
			Key:             r.Key,
			Count:           r.Count,
			TotalSize:       r.TotalSize,
			AttachmentSize:  r.AttachmentSize,
			AttachmentCount: r.AttachmentCount,
			TotalUnique:     r.TotalUnique,
		}
	}
	return rows
}

func optionalTimeRFC3339(value *time.Time) *string {
	if value == nil {
		return nil
	}
	out := value.UTC().Format(time.RFC3339Nano)
	return &out
}

func optionalStatsGroupBy(value query.ViewType) *string {
	if value == 0 {
		return nil
	}
	return optionalString(viewTypeToString(value))
}

func emptyValueTargetsString(filter query.MessageFilter) *string {
	if !filter.HasEmptyTargets() {
		return nil
	}
	var targets []string
	for vt, active := range filter.EmptyValueTargets {
		if active {
			targets = append(targets, viewTypeToString(vt))
		}
	}
	if len(targets) == 0 {
		return nil
	}
	out := strings.Join(targets, ",")
	return &out
}

func generatedFilterMessagesQuery(filter query.MessageFilter, paginated bool) generated.FilterMessagesQuery {
	sourceID := filter.SourceID
	if filter.SourceIDs != nil {
		sourceID = nil
	}
	out := generated.FilterMessagesQuery{
		Sender:          optionalString(filter.Sender),
		SenderName:      optionalString(filter.SenderName),
		Recipient:       optionalString(filter.Recipient),
		RecipientName:   optionalString(filter.RecipientName),
		Domain:          optionalString(filter.Domain),
		Label:           optionalString(filter.Label),
		ListID:          optionalString(filter.ListID),
		AccountScopes:   encodedAccountScopes(filter.AccountScopes),
		MessageType:     optionalString(filter.MessageType),
		TimePeriod:      optionalString(filter.TimeRange.Period),
		TimeGranularity: optionalString(timeGranularityToString(filter.TimeRange.Granularity)),
		ConversationID:  filter.ConversationID,
		SourceID:        sourceID,
		SourceIds:       copyInt64sPreserveNil(filter.SourceIDs),
		AttachmentsOnly: optionalBool(filter.WithAttachmentsOnly),
		HideDeleted:     optionalBool(filter.HideDeletedFromSource),
		After:           optionalTimeRFC3339(filter.After),
		Before:          optionalTimeRFC3339(filter.Before),
		EmptyTargets:    emptyValueTargetsString(filter),
	}
	if paginated {
		out.Offset = optionalPositiveInt64(filter.Pagination.Offset)
		out.Limit = optionalPositiveInt64(filter.Pagination.Limit)
		out.Sort = optionalString(messageSortFieldToString(filter.Sorting.Field))
		out.Direction = optionalString(sortDirectionToString(filter.Sorting.Direction))
	}
	return out
}

func gmailIDsFilterQuery(filter query.MessageFilter) *generated.GetGmailIDsByFilterQuery {
	base := generatedFilterMessagesQuery(filter, false)
	out := generated.GetGmailIDsByFilterQuery{
		Sender: base.Sender, SenderName: base.SenderName,
		Recipient: base.Recipient, RecipientName: base.RecipientName,
		Domain: base.Domain, Label: base.Label, ListID: base.ListID, AccountScopes: base.AccountScopes, MessageType: base.MessageType,
		TimePeriod: base.TimePeriod, TimeGranularity: base.TimeGranularity,
		ConversationID: base.ConversationID, SourceID: base.SourceID, SourceIds: copyInt64sPreserveNil(base.SourceIds),
		AttachmentsOnly: base.AttachmentsOnly, HideDeleted: base.HideDeleted,
		After: base.After, Before: base.Before, EmptyTargets: base.EmptyTargets,
		Offset: base.Offset, Sort: base.Sort, Direction: base.Direction,
	}
	out.Limit = optionalPositiveInt64(filter.Pagination.Limit)
	return &out
}

func filterMessagesQuery(filter query.MessageFilter) *generated.FilterMessagesQuery {
	out := generatedFilterMessagesQuery(filter, true)
	return &out
}

func textConversationsQuery(filter query.TextFilter) *generated.ListTextConversationsQuery {
	return &generated.ListTextConversationsQuery{
		SourceID:        copyInt64(filter.SourceID),
		ParticipantID:   append([]int64(nil), filter.ParticipantIDs...),
		ContactPhone:    optionalString(filter.ContactPhone),
		ContactName:     optionalString(filter.ContactName),
		SourceType:      optionalString(filter.SourceType),
		Label:           optionalString(filter.Label),
		TimePeriod:      optionalString(filter.TimeRange.Period),
		TimeGranularity: optionalString(timeGranularityToString(filter.TimeRange.Granularity)),
		After:           optionalTimeRFC3339(filter.After),
		Before:          optionalTimeRFC3339(filter.Before),
		Offset:          optionalPositiveInt64(filter.Pagination.Offset),
		Limit:           optionalPositiveInt64(filter.Pagination.Limit),
		Sort:            optionalString(textSortFieldToString(filter.SortField)),
		Direction:       optionalString(sortDirectionToString(filter.SortDirection)),
	}
}

func textConversationMessagesQuery(filter query.TextFilter) *generated.ListTextConversationMessagesQuery {
	base := textConversationsQuery(filter)
	return &generated.ListTextConversationMessagesQuery{
		SearchQuery:     optionalString(filter.SearchQuery),
		SourceID:        base.SourceID,
		ParticipantID:   append([]int64(nil), base.ParticipantID...),
		ContactPhone:    base.ContactPhone,
		ContactName:     base.ContactName,
		SourceType:      base.SourceType,
		Label:           base.Label,
		TimePeriod:      base.TimePeriod,
		TimeGranularity: base.TimeGranularity,
		After:           base.After,
		Before:          base.Before,
		Offset:          base.Offset,
		Limit:           base.Limit,
		Sort:            base.Sort,
		Direction:       base.Direction,
	}
}

func textAggregateQuery(viewType query.TextViewType, opts query.TextAggregateOptions) *generated.GetTextAggregatesQuery {
	return &generated.GetTextAggregatesQuery{
		ViewType:        optionalString(textViewTypeToString(viewType)),
		Sort:            optionalString(textSortFieldToString(opts.SortField)),
		Direction:       optionalString(sortDirectionToString(opts.SortDirection)),
		Limit:           optionalPositiveInt64(opts.Limit),
		TimeGranularity: optionalTextAggregateTimeGranularity(opts),
		SourceID:        copyInt64(opts.SourceID),
		SearchQuery:     optionalString(opts.SearchQuery),
		After:           optionalTimeRFC3339(opts.After),
		Before:          optionalTimeRFC3339(opts.Before),
		ContactPhone:    optionalString(opts.Drill.ContactPhone),
		ContactName:     optionalString(opts.Drill.ContactName),
		SourceType:      optionalString(opts.Drill.SourceType),
		Label:           optionalString(opts.Drill.Label),
		TimePeriod:      optionalString(opts.Drill.TimePeriod),
	}
}

func optionalTextAggregateTimeGranularity(opts query.TextAggregateOptions) *string {
	if !opts.HasTimeGranularity() {
		return nil
	}
	return optionalString(timeGranularityToString(opts.TimeGranularity))
}

func fastSearchQuery(queryStr string, filter query.MessageFilter, statsGroupBy query.ViewType, limit, offset int) *generated.FastSearchQuery {
	fields := generatedFilterMessagesQuery(filter, false)
	var viewType *string
	if statsGroupBy != query.ViewNoStats {
		viewType = optionalString(viewTypeToString(statsGroupBy))
	}
	return &generated.FastSearchQuery{
		Q:               queryStr,
		ViewType:        viewType,
		Sender:          fields.Sender,
		SenderName:      fields.SenderName,
		Recipient:       fields.Recipient,
		RecipientName:   fields.RecipientName,
		Domain:          fields.Domain,
		Label:           fields.Label,
		ListID:          fields.ListID,
		AccountScopes:   fields.AccountScopes,
		TimePeriod:      fields.TimePeriod,
		TimeGranularity: fields.TimeGranularity,
		ConversationID:  fields.ConversationID,
		SourceID:        fields.SourceID,
		SourceIds:       copyInt64sPreserveNil(filter.SourceIDs),
		AttachmentsOnly: fields.AttachmentsOnly,
		HideDeleted:     fields.HideDeleted,
		After:           fields.After,
		Before:          fields.Before,
		EmptyTargets:    fields.EmptyTargets,
		Offset:          int64FromInt(offset),
		Limit:           int64FromInt(limit),
		Sort:            optionalString(messageSortFieldToString(filter.Sorting.Field)),
		Direction:       optionalString(sortDirectionToString(filter.Sorting.Direction)),
	}
}

func fastSearchScopedQueryString(q *search.Query, queryStr string, filter query.MessageFilter) (string, bool) {
	baseQueryStr := queryStr
	if q != nil {
		baseQueryStr = search.Format(q)
	}
	if filter.MessageType == "" {
		return baseQueryStr, false
	}

	var queryTypes []string
	if q != nil {
		queryTypes = q.MessageTypes
	}
	messageTypes, noMatches := query.ScopedMessageTypes(queryTypes, filter.MessageType)
	if noMatches {
		return "", true
	}
	if q == nil {
		if baseQueryStr == "" {
			return "message_type:" + filter.MessageType, false
		}
		return strings.TrimSpace("message_type:" + filter.MessageType + " " + baseQueryStr), false
	}

	scoped := *q
	scoped.MessageTypes = messageTypes
	return search.Format(&scoped), false
}

func deepSearchQuery(queryStr string, q *search.Query, limit, offset int) (*generated.DeepSearchQuery, error) {
	out := &generated.DeepSearchQuery{
		Q:      queryStr,
		Offset: int64FromInt(offset),
		Limit:  int64FromInt(limit),
	}

	// Forward filter-only fields that can't be represented in the
	// query string syntax (AccountIDs, HideDeleted). The daemon API
	// accepts a single source_id; CLI/MCP layers reject collection
	// scope for this query path, but defend here against any future caller
	// that bypasses those checks rather than silently dropping IDs.
	if len(q.AccountIDs) > 1 {
		return nil, fmt.Errorf(
			"daemon search does not support multi-account scope; "+
				"got %d account IDs", len(q.AccountIDs))
	}
	if len(q.AccountIDs) == 1 {
		out.SourceID = &q.AccountIDs[0]
	}
	out.HideDeleted = optionalBool(q.HideDeleted)

	return out, nil
}

func int64FromInt(value int) *int64 {
	out := int64(value)
	return &out
}

func messageSummariesFromGenerated(msgs []generated.MessageSummary) []query.MessageSummary {
	if msgs == nil {
		return nil
	}
	result := make([]query.MessageSummary, len(msgs))
	for i, message := range msgs {
		result[i] = querySummaryFromAPIMessage(generatedMessageToAPIMessage(message), message.Recipients)
	}
	return result
}

func bodySearchSummariesFromGenerated(
	msgs []generated.MessageSummary,
	contexts []generated.BodySearchContext,
) ([]query.MessageSummary, error) {
	rows := messageSummariesFromGenerated(msgs)
	if err := attachBodyContexts(rows, contexts, func(row *query.MessageSummary) *query.MessageSummary { return row }); err != nil {
		return nil, err
	}
	return rows, nil
}

func attachBodyContexts[T any](rows []T, contexts []generated.BodySearchContext, summary func(*T) *query.MessageSummary) error {
	byID := make(map[int64]*query.MessageSummary, len(rows))
	for i := range rows {
		msg := summary(&rows[i])
		if _, duplicate := byID[msg.ID]; duplicate {
			return fmt.Errorf("daemon returned duplicate body-search message %d", msg.ID)
		}
		byID[msg.ID] = msg
	}
	for _, bodyContext := range contexts {
		msg, ok := byID[bodyContext.MessageID]
		if !ok {
			return fmt.Errorf("daemon returned body context for unknown message %d", bodyContext.MessageID)
		}
		if msg == nil {
			return fmt.Errorf("daemon returned duplicate body context for message %d", bodyContext.MessageID)
		}
		byID[bodyContext.MessageID] = nil
		msg.BodyContextSnippets = bodyContext.ContextSnippets
		msg.BodyContextSnippetsTruncated = boolValue(bodyContext.ContextSnippetsTruncated)
		if len(msg.BodyContextSnippets) == 0 && !msg.BodyContextSnippetsTruncated {
			return fmt.Errorf("daemon returned empty untruncated body context for message %d", bodyContext.MessageID)
		}
	}
	for i := range rows {
		id := summary(&rows[i]).ID
		if byID[id] != nil {
			return fmt.Errorf("daemon omitted body context for message %d", id)
		}
	}
	return nil
}

func queryAttachmentFromGenerated(att *generated.AttachmentInfo) *query.AttachmentInfo {
	if att == nil {
		return nil
	}
	return &query.AttachmentInfo{
		ID:          att.ID,
		Filename:    att.Filename,
		MimeType:    att.MimeType,
		Size:        att.SizeBytes,
		ContentHash: stringValue(att.ContentHash),
		Docbank:     docbankRefsFromGenerated(att.Docbank),
		URL:         stringValue(att.URL),
	}
}

func senderEmail(email, name, from string) string {
	if email != "" || name != "" || from == "" {
		return email
	}
	if addr, err := mail.ParseAddress(from); err == nil {
		return addr.Address
	}
	return ""
}

func querySummaryFromAPIMessage(msg store.APIMessage, recipients *generated.MessageRecipients) query.MessageSummary {
	to, cc, bcc := messageRecipients(&msg, recipients)
	return query.MessageSummary{
		IsDraft:              msg.IsDraft,
		IsEdited:             msg.IsEdited,
		Reactions:            msg.Reactions,
		ReplyToMessageID:     msg.ReplyToMessageID,
		AttachmentNames:      msg.AttachmentNames,
		ID:                   msg.ID,
		SourceID:             msg.SourceID,
		SourceMessageID:      msg.SourceMessageID,
		ConversationID:       msg.ConversationID,
		SourceConversationID: msg.SourceConversationID,
		Subject:              msg.Subject,
		MessageType:          msg.MessageType,
		FromEmail:            senderEmail(msg.FromEmail, msg.FromName, msg.From),
		FromName:             msg.FromName,
		FromPhone:            msg.FromPhone,
		To:                   to,
		Cc:                   cc,
		Bcc:                  bcc,
		SentAt:               msg.SentAt,
		DeletedAt:            msg.DeletedAt,
		Snippet:              msg.Snippet,
		Labels:               msg.Labels,
		HasAttachments:       msg.HasAttachments,
		AttachmentCount:      msg.AttachmentCount,
		HiddenTextPresent:    msg.HiddenTextPresent,
		SizeEstimate:         msg.SizeEstimate,
	}
}

func totalStatsFromGenerated(resp *generated.TotalStatsResponse) *query.TotalStats {
	if resp == nil {
		return nil
	}
	return &query.TotalStats{
		MessageCount:              resp.MessageCount,
		ActiveMessageCount:        resp.ActiveMessages,
		SourceDeletedMessageCount: resp.SourceDeletedMessages,
		TotalSize:                 resp.TotalSize,
		AttachmentCount:           resp.AttachmentCount,
		AttachmentSize:            resp.AttachmentSize,
		LabelCount:                resp.LabelCount,
		AccountCount:              resp.AccountCount,
	}
}

func textConversationRowsFromGenerated(rows []generated.TextConversationRow) []query.ConversationRow {
	if rows == nil {
		return nil
	}
	out := make([]query.ConversationRow, len(rows))
	for i, row := range rows {
		var lastMessageAt time.Time
		if row.LastMessageAt != nil {
			lastMessageAt = parseTime(*row.LastMessageAt)
		}
		out[i] = query.ConversationRow{
			ConversationID:   row.ConversationID,
			Title:            row.Title,
			SourceType:       row.SourceType,
			MessageCount:     row.MessageCount,
			ParticipantCount: row.ParticipantCount,
			LastMessageAt:    lastMessageAt,
			LastPreview:      row.LastPreview,
		}
	}
	return out
}

func (c *Client) queryMessageSummariesFromCLIGenerated(ctx context.Context, msgs []generated.CLIQueryMessageSummary) []query.MessageSummary {
	if msgs == nil {
		return nil
	}
	out := make([]query.MessageSummary, len(msgs))
	for i, msg := range msgs {
		out[i] = queryMessageSummaryFromGenerated(msg)
		out[i].WebURL = c.messageWebURL(ctx, msg.ID)
	}
	return out
}

// ============================================================================
// Engine Interface Implementation
// ============================================================================

// Aggregate performs grouping based on the provided ViewType.
func (e *Engine) Aggregate(ctx context.Context, groupBy query.ViewType, opts query.AggregateOptions) ([]query.AggregateRow, error) {
	if opts.SourceIDs != nil && len(opts.SourceIDs) == 0 {
		return []query.AggregateRow{}, nil
	}
	if err := rejectQueryAccountScopes(search.ParseOR(opts.SearchQuery)); err != nil {
		return nil, err
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetAggregatesResp, error) {
		return client.GetAggregatesWithResponse(ctx, &generated.GetAggregatesRequestOptions{
			Query: &generated.GetAggregatesQuery{
				ViewType:        optionalString(viewTypeToString(groupBy)),
				Sort:            optionalString(sortFieldToString(opts.SortField)),
				Direction:       optionalString(sortDirectionToString(opts.SortDirection)),
				Limit:           optionalPositiveInt64(opts.Limit),
				TimeGranularity: optionalString(timeGranularityToString(opts.TimeGranularity)),
				SourceID:        sourceIDForSourceIDs(opts.SourceID, opts.SourceIDs),
				SourceIds:       copyInt64sPreserveNil(opts.SourceIDs),
				AttachmentsOnly: optionalBool(opts.WithAttachmentsOnly),
				HideDeleted:     optionalBool(opts.HideDeletedFromSource),
				SearchQuery:     optionalString(opts.SearchQuery),
				AccountScopes:   encodedAccountScopes(opts.AccountScopes),
				After:           optionalTimeRFC3339(opts.After),
				Before:          optionalTimeRFC3339(opts.Before),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if err := requireAppliedSourceIDs(opts.SourceIDs, resp.JSON200.AppliedSourceIds, "aggregate"); err != nil {
		return nil, err
	}
	return aggregateRowsFromGenerated(resp.JSON200), nil
}

// SubAggregate performs aggregation on a filtered subset of messages.
func (e *Engine) SubAggregate(ctx context.Context, filter query.MessageFilter, groupBy query.ViewType, opts query.AggregateOptions) ([]query.AggregateRow, error) {
	sourceID, sourceIDs := filter.SourceID, filter.SourceIDs
	if opts.SourceIDs != nil {
		sourceID, sourceIDs = opts.SourceID, opts.SourceIDs
	} else if opts.SourceID != nil {
		sourceID, sourceIDs = opts.SourceID, nil
	}
	if sourceIDs != nil && len(sourceIDs) == 0 {
		return []query.AggregateRow{}, nil
	}
	filter.AccountScopes = append(search.CloneAccountScopes(filter.AccountScopes), search.CloneAccountScopes(opts.AccountScopes)...)
	if err := rejectQueryAccountScopes(search.ParseOR(opts.SearchQuery)); err != nil {
		return nil, err
	}
	limit := optionalPositiveInt64(filter.Pagination.Limit)
	if opts.Limit > 0 {
		limit = optionalPositiveInt64(opts.Limit)
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetSubAggregatesResp, error) {
		return client.GetSubAggregatesWithResponse(ctx, &generated.GetSubAggregatesRequestOptions{
			Query: &generated.GetSubAggregatesQuery{
				ViewType:        viewTypeToString(groupBy),
				Sender:          optionalString(filter.Sender),
				SenderName:      optionalString(filter.SenderName),
				Recipient:       optionalString(filter.Recipient),
				RecipientName:   optionalString(filter.RecipientName),
				Domain:          optionalString(filter.Domain),
				Label:           optionalString(filter.Label),
				ListID:          optionalString(filter.ListID),
				AccountScopes:   encodedAccountScopes(filter.AccountScopes),
				MessageType:     optionalString(filter.MessageType),
				TimePeriod:      optionalString(filter.TimeRange.Period),
				TimeGranularity: optionalString(timeGranularityToString(opts.TimeGranularity)),
				ConversationID:  filter.ConversationID,
				SourceID:        sourceIDForSourceIDs(sourceID, sourceIDs),
				SourceIds:       copyInt64sPreserveNil(sourceIDs),
				AttachmentsOnly: optionalBool(filter.WithAttachmentsOnly),
				HideDeleted:     optionalBool(filter.HideDeletedFromSource),
				After:           optionalTimeRFC3339(filter.After),
				Before:          optionalTimeRFC3339(filter.Before),
				EmptyTargets:    emptyValueTargetsString(filter),
				Offset:          optionalPositiveInt64(filter.Pagination.Offset),
				Limit:           limit,
				Sort:            optionalString(sortFieldToString(opts.SortField)),
				Direction:       optionalString(sortDirectionToString(opts.SortDirection)),
				SearchQuery:     optionalString(opts.SearchQuery),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if err := requireAppliedSourceIDs(sourceIDs, resp.JSON200.AppliedSourceIds, "sub-aggregate"); err != nil {
		return nil, err
	}
	return aggregateRowsFromGenerated(resp.JSON200), nil
}

// ListMessages returns messages matching the filter criteria.
func (e *Engine) ListMessages(ctx context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return []query.MessageSummary{}, nil
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.FilterMessagesResp, error) {
		return client.FilterMessagesWithResponse(ctx, &generated.FilterMessagesRequestOptions{
			Query: filterMessagesQuery(filter),
		})
	})
	if err != nil {
		return nil, err
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "message filter"); err != nil {
		return nil, err
	}
	return e.store.messageSummariesWithURLs(ctx, resp.JSON200.Messages), nil
}

// GetMessage returns a single message by ID.
func (e *Engine) GetMessage(ctx context.Context, id int64) (*query.MessageDetail, error) {
	msg, err := e.store.getMessageDetail(ctx, id)
	if errors.Is(err, store.ErrMessageNotFound) {
		return nil, nil //nolint:nilnil // engine API uses (nil, nil) for not-found
	}
	if err != nil {
		return nil, err
	}

	detail := queryDetailFromAPIMessage(generatedDetailToAPIMessage(msg), msg.Recipients)
	detail.WebURL = e.store.messageWebURL(ctx, detail.ID)
	return detail, nil
}

func queryDetailFromAPIMessage(msg *store.APIMessage, recipients *generated.MessageRecipients) *query.MessageDetail {
	to, cc, bcc := messageRecipients(msg, recipients)
	detail := &query.MessageDetail{
		ImportedRecords:      msg.ImportedRecords,
		LinkedMessageIDs:     msg.LinkedMessageIDs,
		ReplyToMessageID:     msg.ReplyToMessageID,
		IsDraft:              msg.IsDraft,
		IsEdited:             msg.IsEdited,
		Reactions:            msg.Reactions,
		RawVersions:          msg.RawVersions,
		RelatedMessageID:     msg.RelatedMessageID,
		ID:                   msg.ID,
		IsFromMe:             msg.IsFromMe,
		SenderAuth:           msg.SenderAuth,
		Readout:              msg.Readout,
		Calendar:             msg.Calendar,
		SourceID:             msg.SourceID,
		SourceMessageID:      msg.SourceMessageID,
		ConversationID:       msg.ConversationID,
		SourceConversationID: msg.SourceConversationID,
		Subject:              msg.Subject,
		ConversationTitle:    msg.ConversationTitle,
		ConversationType:     msg.ConversationType,
		MessageType:          msg.MessageType,
		Snippet:              msg.Snippet,
		SentAt:               msg.SentAt,
		DeletedAt:            msg.DeletedAt,
		SizeEstimate:         msg.SizeEstimate,
		HasAttachments:       msg.HasAttachments,
		HiddenTextPresent:    msg.HiddenTextPresent,
		Labels:               msg.Labels,
		BodyText:             msg.BodyText,
		BodyHTML:             msg.BodyHTML,
		From:                 apiMessageFromAddress(msg),
		To:                   to,
		Cc:                   cc,
		Bcc:                  bcc,
	}
	for _, att := range msg.Attachments {
		detail.Attachments = append(detail.Attachments, query.AttachmentInfo{
			ID:          att.ID,
			Filename:    att.Filename,
			MimeType:    att.MimeType,
			Size:        att.Size,
			ContentHash: att.ContentHash,
			Docbank:     att.Docbank,
			URL:         att.URL,
		})
	}
	if len(detail.Attachments) > 0 {
		detail.HasAttachments = true
	}
	return detail
}

func apiMessageFromAddress(msg *store.APIMessage) []query.Address {
	identifier := msg.FromEmail
	if identifier == "" {
		identifier = msg.FromPhone
	}
	if identifier == "" {
		identifier = senderEmail("", msg.FromName, msg.From)
	}
	if identifier == "" && msg.FromName == "" {
		return nil
	}
	return []query.Address{{Email: identifier, Name: msg.FromName}}
}

func messageRecipients(msg *store.APIMessage, recipients *generated.MessageRecipients) (to, cc, bcc []query.Address) {
	if recipients == nil {
		return queryAddressesFromStrings(msg.To), queryAddressesFromStrings(msg.Cc), queryAddressesFromStrings(msg.Bcc)
	}
	return queryAddressesFromGenerated(recipients.To), queryAddressesFromGenerated(recipients.Cc), queryAddressesFromGenerated(recipients.Bcc)
}

// GetMessageBySourceID returns a message by its source message ID.
// This operation is not supported through the daemon API.
func (e *Engine) GetMessageBySourceID(ctx context.Context, sourceMessageID string, sourceIDs []int64) (*query.MessageDetail, error) {
	return nil, ErrNotSupported
}

// GetMessageSummariesByIDs loops GetMessage over the supplied IDs.
// The daemon API pays one HTTP round-trip per id; a future endpoint
// could add /messages?ids=... to collapse this into a single call.
// For now, this method exists to satisfy the query.Engine contract
// — the local SQLite/DuckDB engines are the ones doing the bulk
// optimization for vector/hybrid search hydration.
func (e *Engine) GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]query.MessageSummary, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]query.MessageSummary, 0, len(ids))
	for _, id := range ids {
		md, err := e.GetMessage(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("get message %d: %w", id, err)
		}
		if md == nil {
			continue
		}
		summary := query.MessageSummary{
			IsDraft:              md.IsDraft,
			IsEdited:             md.IsEdited,
			Reactions:            md.Reactions,
			ReplyToMessageID:     md.ReplyToMessageID,
			ID:                   md.ID,
			WebURL:               md.WebURL,
			SourceID:             md.SourceID,
			SourceMessageID:      md.SourceMessageID,
			ConversationID:       md.ConversationID,
			SourceConversationID: md.SourceConversationID,
			Subject:              md.Subject,
			Snippet:              md.Snippet,
			SentAt:               md.SentAt,
			DeletedAt:            md.DeletedAt,
			SizeEstimate:         md.SizeEstimate,
			HasAttachments:       md.HasAttachments,
			HiddenTextPresent:    md.HiddenTextPresent,
			AttachmentCount:      len(md.Attachments),
			Labels:               md.Labels,
		}
		for _, file := range md.Attachments {
			if file.Filename != "" {
				summary.AttachmentNames = append(summary.AttachmentNames, file.Filename)
			}
		}
		// Carry sender details from the first From address so daemon-backed
		// MCP search_messages/find_similar_messages responses don't
		// silently drop who sent each hit. FromPhone is omitted — the
		// daemon API does not expose it today; callers that need
		// it must fall back to a local engine.
		if len(md.From) > 0 {
			summary.FromEmail = md.From[0].Email
			summary.FromName = md.From[0].Name
		}
		out = append(out, summary)
	}
	return out, nil
}

// GetMessageRaw returns raw MIME data for a message.
func (e *Engine) GetMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	original, err := e.ReadOriginalMessage(ctx, query.MessageRef{ID: id}, 0)
	if errors.Is(err, query.ErrOriginalMIMEUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return original.MIME, nil
}

// GetAttachment returns attachment metadata by ID.
func (e *Engine) GetAttachment(ctx context.Context, id int64) (*query.AttachmentInfo, error) {
	resp, err := APIResponseWithNotFound(
		e.store,
		func(client *apiclient.Client) (*generated.GetAttachmentResp, error) {
			return client.GetAttachmentWithResponse(ctx, &generated.GetAttachmentRequestOptions{
				PathParams: &generated.GetAttachmentPath{ID: id},
			})
		},
		func(*generated.GetAttachmentResp) error {
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.JSON200 == nil {
		return nil, nil //nolint:nilnil // query.Engine.GetAttachment uses nil,nil for not found
	}
	return queryAttachmentFromGenerated(resp.JSON200), nil
}

// GetAttachmentsByHash is not exposed through the daemon query adapter. Raw
// attachment downloads use the daemon client's dedicated binary store path.
func (e *Engine) GetAttachmentsByHash(context.Context, string) ([]query.AttachmentInfo, error) {
	return nil, ErrNotSupported
}

// Search performs full-text search including message body.
func (e *Engine) Search(ctx context.Context, q *search.Query, limit, offset int) ([]query.MessageSummary, error) {
	if err := validateParsedSearchQuery(q); err != nil {
		return nil, err
	}
	q, scoped, err := hoistQueryScopes(q, query.MessageFilter{})
	if err != nil {
		return nil, err
	}
	if err := rejectQueryAccountScopes(q); err != nil {
		return nil, err
	}
	if hasExplicitEmptyAccountScope(q) {
		return []query.MessageSummary{}, nil
	}
	queryStr := search.Format(q)
	if queryStr == "" {
		return nil, nil
	}

	queryParams, err := deepSearchQuery(queryStr, q, limit, offset)
	if err != nil {
		return nil, err
	}
	queryParams.AccountScopes = encodedAccountScopes(scoped.AccountScopes)
	queryParams.Label = optionalString(scoped.Label)

	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.DeepSearchResp, error) {
		return client.DeepSearchWithResponse(ctx, &generated.DeepSearchRequestOptions{
			Query: queryParams,
		})
	})
	if err != nil {
		return nil, err
	}
	return e.store.messageSummariesWithURLs(ctx, resp.JSON200.Messages), nil
}

// SearchDeep preserves the TUI's complete view filter across the daemon
// boundary instead of reducing it to search.Query fields.
func (e *Engine) SearchDeep(
	ctx context.Context, q *search.Query, filter query.MessageFilter, limit, offset int,
) ([]query.MessageSummary, error) {
	result, err := e.SearchDeepWithStats(ctx, q, filter, limit, offset)
	if err != nil {
		return nil, err
	}
	return result.Messages, nil
}

// SearchDeepWithStats preserves the TUI's complete view filter and returns the
// daemon's metrics for that same match set.
func (e *Engine) SearchDeepWithStats(
	ctx context.Context, q *search.Query, filter query.MessageFilter, limit, offset int,
) (*query.SearchFastResult, error) {
	if err := rejectQueryAccountScopes(q); err != nil {
		return nil, err
	}
	if err := validateParsedSearchQuery(q); err != nil {
		return nil, err
	}
	q, filter, err := hoistQueryScopes(q, filter)
	if err != nil {
		return nil, err
	}
	if filter.SourceIDs != nil {
		if len(filter.SourceIDs) == 0 {
			return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
		}
		if len(filter.SourceIDs) > 1 {
			return nil, errors.New("daemon deep search does not support multiple source IDs")
		}
		filter.SourceID = &filter.SourceIDs[0]
		filter.SourceIDs = nil
	}

	transportScope := query.MergeFilterIntoQuery(q, filter)
	if hasExplicitEmptyAccountScope(transportScope) {
		return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
	}
	queryStr := search.Format(q)
	if queryStr == "" {
		return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
	}
	queryParams, err := deepSearchQuery(queryStr, transportScope, limit, offset)
	if err != nil {
		return nil, err
	}
	fields := generatedFilterMessagesQuery(filter, false)
	queryParams.Sender = fields.Sender
	queryParams.SenderName = fields.SenderName
	queryParams.Recipient = fields.Recipient
	queryParams.RecipientName = fields.RecipientName
	queryParams.Domain = fields.Domain
	queryParams.Label = fields.Label
	queryParams.ListID = fields.ListID
	queryParams.AccountScopes = fields.AccountScopes
	queryParams.MessageType = fields.MessageType
	queryParams.TimePeriod = fields.TimePeriod
	queryParams.TimeGranularity = fields.TimeGranularity
	queryParams.ConversationID = fields.ConversationID
	queryParams.AttachmentsOnly = fields.AttachmentsOnly
	queryParams.HideDeleted = optionalBool(q.HideDeleted || filter.HideDeletedFromSource)
	queryParams.After = fields.After
	queryParams.Before = fields.Before
	queryParams.EmptyTargets = fields.EmptyTargets

	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.DeepSearchResp, error) {
		return client.DeepSearchWithResponse(ctx, &generated.DeepSearchRequestOptions{Query: queryParams})
	})
	if err != nil {
		return nil, err
	}
	return &query.SearchFastResult{
		Messages:   e.store.messageSummariesWithURLs(ctx, resp.JSON200.Messages),
		TotalCount: resp.JSON200.TotalCount,
		Stats:      totalStatsFromGenerated(resp.JSON200.Stats),
	}, nil
}

// SearchMessageBodies requests the daemon's exact body-only search scope and
// requires the response to echo that scope. Requiring the echo fails closed
// against older daemons that ignore the additive query parameter and would
// otherwise return generic composite-search false positives.
func (e *Engine) SearchMessageBodies(ctx context.Context, q *search.Query, limit, offset int) (*query.SearchFastResult, error) {
	return e.searchMessageBodies(ctx, q, limit, offset, "")
}

func (e *Engine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*query.SearchFastResult, error) {
	return e.searchMessageBodies(ctx, q, limit, offset, "conversation")
}

func (e *Engine) searchMessageBodies(ctx context.Context, q *search.Query, limit, offset int, groupBy string) (*query.SearchFastResult, error) {
	if err := validateParsedSearchQuery(q); err != nil {
		return nil, err
	}
	q, scoped, err := hoistQueryScopes(q, query.MessageFilter{})
	if err != nil {
		return nil, err
	}
	if err := rejectQueryAccountScopes(q); err != nil {
		return nil, err
	}
	if q == nil || len(q.TextTerms) == 0 {
		return nil, errors.New("message body search requires at least one free-text term")
	}
	if hasExplicitEmptyAccountScope(q) {
		return &query.SearchFastResult{Messages: []query.MessageSummary{}}, nil
	}
	queryStr := search.Format(q)
	queryParams, err := deepSearchQuery(queryStr, q, limit, offset)
	if err != nil {
		return nil, err
	}
	queryParams.Scope = optionalString("body")
	queryParams.GroupBy = optionalString(groupBy)
	queryParams.AccountScopes = encodedAccountScopes(scoped.AccountScopes)
	queryParams.Label = optionalString(scoped.Label)

	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.DeepSearchResp, error) {
		return client.DeepSearchWithResponse(ctx, &generated.DeepSearchRequestOptions{Query: queryParams})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200.Scope == nil || *resp.JSON200.Scope != "body" {
		return nil, errors.New("daemon did not confirm body-only search scope; upgrade the daemon to API schema 1.3.0 or newer")
	}
	if groupBy != "" {
		hits, err := e.store.conversationsFromGenerated(ctx, resp.JSON200.Conversations)
		if err != nil {
			return nil, err
		}
		if err := attachBodyContexts(hits, resp.JSON200.BodyContexts, func(hit *query.ConversationHit) *query.MessageSummary { return &hit.MessageSummary }); err != nil {
			return nil, err
		}
		return &query.SearchFastResult{Conversations: hits, HasMore: resp.JSON200.HasMore, TotalCount: -1, IndexState: stringValue(resp.JSON200.IndexState)}, nil
	}
	messages, err := bodySearchSummariesFromGenerated(resp.JSON200.Messages, resp.JSON200.BodyContexts)
	for i := range messages {
		messages[i].WebURL = e.store.messageWebURL(ctx, messages[i].ID)
	}
	if err != nil {
		return nil, err
	}
	return &query.SearchFastResult{Messages: messages, IndexState: stringValue(resp.JSON200.IndexState)}, nil
}

// SearchFast searches message metadata only (no body text).
func (e *Engine) SearchFast(ctx context.Context, q *search.Query, filter query.MessageFilter, limit, offset int) ([]query.MessageSummary, error) {
	if limit == 0 {
		limit = 100 // SearchFast retains the native engines' default page size.
	}
	result, err := e.SearchFastWithStats(ctx, q, "", filter, query.ViewNoStats, limit, offset)
	if err != nil {
		return nil, err
	}
	return result.Messages, nil
}

// SearchFastCount returns the total count of messages matching a search query.
func (e *Engine) SearchFastCount(ctx context.Context, q *search.Query, filter query.MessageFilter) (int64, error) {
	// Use SearchFastWithStats with limit 0 to get count only
	result, err := e.SearchFastWithStats(ctx, q, "", filter, query.ViewNoStats, 0, 0)
	if err != nil {
		return 0, err
	}
	return result.TotalCount, nil
}

func emptyMetadataSearchResult(statsGroupBy query.ViewType) *query.SearchFastResult {
	result := &query.SearchFastResult{}
	if statsGroupBy != query.ViewNoStats {
		result.Stats = &query.TotalStats{}
	}
	return result
}

// SearchFastWithStats performs a fast metadata search and returns paginated results,
// total count, and aggregate stats in a single operation.
func (e *Engine) SearchFastWithStats(ctx context.Context, q *search.Query, queryStr string,
	filter query.MessageFilter, statsGroupBy query.ViewType, limit, offset int) (*query.SearchFastResult, error) {
	return e.searchFast(ctx, q, queryStr, filter, statsGroupBy, limit, offset, "")
}

func (e *Engine) SearchFastConversations(ctx context.Context, q *search.Query, filter query.MessageFilter, limit, offset int) (*query.SearchFastResult, error) {
	return e.searchFast(ctx, q, "", filter, query.ViewNoStats, limit, offset, "conversation")
}

func (e *Engine) searchFast(ctx context.Context, q *search.Query, queryStr string,
	filter query.MessageFilter, statsGroupBy query.ViewType, limit, offset int, groupBy string) (*query.SearchFastResult, error) {
	q, filter, err := hoistQueryScopes(q, filter)
	if err != nil {
		return nil, err
	}
	if err := rejectQueryAccountScopes(q); err != nil {
		return nil, err
	}
	if err := validateParsedSearchQuery(q); err != nil {
		return nil, err
	}
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return emptyMetadataSearchResult(statsGroupBy), nil
	}
	scopedQueryStr, noMatches := fastSearchScopedQueryString(q, queryStr, filter)
	if noMatches {
		return emptyMetadataSearchResult(statsGroupBy), nil
	}

	params := fastSearchQuery(scopedQueryStr, filter, statsGroupBy, limit, offset)
	params.GroupBy = optionalString(groupBy)
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.FastSearchResp, error) {
		return client.FastSearchWithResponse(ctx, &generated.FastSearchRequestOptions{Query: params})
	})
	if err != nil {
		return nil, err
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "fast-search"); err != nil {
		return nil, err
	}
	var hits []query.ConversationHit
	if groupBy != "" {
		hits, err = e.store.conversationsFromGenerated(ctx, resp.JSON200.Conversations)
		if err != nil {
			return nil, err
		}
	}
	return &query.SearchFastResult{
		Conversations: hits,
		HasMore:       boolValue(resp.JSON200.HasMore),
		IndexState:    stringValue(resp.JSON200.IndexState),
		Messages:      e.store.messageSummariesWithURLs(ctx, resp.JSON200.Messages),
		TotalCount:    resp.JSON200.TotalCount,
		Stats:         totalStatsFromGenerated(resp.JSON200.Stats),
		Hints:         searchHintsFromGenerated(resp.JSON200.Hints),
	}, nil
}

func (e *Engine) GetDeletionTargetsByFilter(ctx context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return []query.DeletionTarget{}, nil
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetGmailIDsByFilterResp, error) {
		return client.GetGmailIDsByFilterWithResponse(ctx, &generated.GetGmailIDsByFilterRequestOptions{
			Query: gmailIDsFilterQuery(filter),
		})
	})
	if err != nil {
		return nil, err
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "deletion-target"); err != nil {
		return nil, err
	}
	return deletionTargetsFromGenerated(resp.JSON200)
}

func (e *Engine) GetDeletionTargetsBySearch(
	ctx context.Context,
	searchQuery *search.Query,
	filter query.MessageFilter,
	mode query.DeletionSearchMode,
) ([]query.DeletionTarget, error) {
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return []query.DeletionTarget{}, nil
	}
	if err := validateParsedSearchQuery(searchQuery); err != nil {
		return nil, err
	}
	if err := rejectQueryAccountScopes(searchQuery); err != nil {
		return nil, err
	}
	searchQuery, filter, err := hoistQueryScopes(searchQuery, filter)
	if err != nil {
		return nil, err
	}
	queryString := search.Format(searchQuery)
	if queryString == "" {
		return e.GetDeletionTargetsByFilter(ctx, filter)
	}
	modeString := string(mode)
	params := gmailIDsFilterQuery(filter)
	params.Q = &queryString
	params.SearchMode = &modeString
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetGmailIDsByFilterResp, error) {
		return client.GetGmailIDsByFilterWithResponse(ctx, &generated.GetGmailIDsByFilterRequestOptions{Query: params})
	})
	if err != nil {
		return nil, err
	}
	if stringValue(resp.JSON200.SearchQuery) != queryString || stringValue(resp.JSON200.SearchMode) != modeString {
		return nil, errors.New("daemon did not confirm the deletion search scope; upgrade the daemon and retry")
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "deletion-target"); err != nil {
		return nil, err
	}
	return deletionTargetsFromGenerated(resp.JSON200)
}

func (e *Engine) GetDeletionTargetsBySearchBounded(
	ctx context.Context,
	searchQuery *search.Query,
	filter query.MessageFilter,
	mode query.DeletionSearchMode,
	maxResults int,
) ([]query.DeletionTarget, int, error) {
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return []query.DeletionTarget{}, 0, nil
	}
	if mode != query.DeletionSearchFast && mode != query.DeletionSearchDeep {
		return nil, 0, fmt.Errorf("unsupported bounded deletion search mode %q", mode)
	}
	if err := validateParsedSearchQuery(searchQuery); err != nil {
		return nil, 0, err
	}
	searchQuery, filter, err := hoistQueryScopes(searchQuery, filter)
	if err != nil {
		return nil, 0, err
	}
	queryString := search.Format(searchQuery)
	if queryString == "" {
		return nil, 0, errors.New("bounded deletion search requires a nonempty query")
	}
	modeString := string(mode)
	limit := int64(maxResults)
	params := gmailIDsFilterQuery(filter)
	params.Q = &queryString
	params.SearchMode = &modeString
	params.MaxResults = &limit
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetGmailIDsByFilterResp, error) {
		return client.GetGmailIDsByFilterWithResponse(ctx, &generated.GetGmailIDsByFilterRequestOptions{Query: params})
	})
	if err != nil {
		return nil, 0, err
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "deletion-target"); err != nil {
		return nil, 0, err
	}
	targets, err := deletionTargetsFromGenerated(resp.JSON200)
	return targets, intValue(resp.JSON200.MatchedCount), err
}

func (e *Engine) GetDeletionTargetsByAggregateSearch(
	ctx context.Context,
	searchQuery string,
	filter query.MessageFilter,
	groupBy query.ViewType,
	key string,
) ([]query.DeletionTarget, error) {
	if filter.SourceIDs != nil && len(filter.SourceIDs) == 0 {
		return []query.DeletionTarget{}, nil
	}
	parsed := search.ParseOR(searchQuery)
	if err := validateParsedSearchQuery(parsed); err != nil {
		return nil, err
	}
	queryString := search.Format(parsed)
	if queryString == "" {
		return e.GetDeletionTargetsByFilter(ctx, filter)
	}
	if err := rejectQueryAccountScopes(parsed); err != nil {
		return nil, err
	}

	modeString := string(query.DeletionSearchAggregate)
	viewType := viewTypeToString(groupBy)
	params := gmailIDsFilterQuery(filter)
	params.Q = &queryString
	params.SearchMode = &modeString
	params.ViewType = &viewType
	params.AggregateKey = &key
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetGmailIDsByFilterResp, error) {
		return client.GetGmailIDsByFilterWithResponse(ctx, &generated.GetGmailIDsByFilterRequestOptions{Query: params})
	})
	if err != nil {
		return nil, err
	}
	if stringValue(resp.JSON200.SearchQuery) != queryString || stringValue(resp.JSON200.SearchMode) != modeString {
		return nil, errors.New("daemon did not confirm the aggregate deletion search scope; upgrade the daemon and retry")
	}
	if err := requireAppliedSourceIDs(filter.SourceIDs, resp.JSON200.AppliedSourceIds, "deletion-target"); err != nil {
		return nil, err
	}
	return deletionTargetsFromGenerated(resp.JSON200)
}

func deletionTargetsFromGenerated(resp *generated.GmailIDsResponse) ([]query.DeletionTarget, error) {
	if len(resp.Targets) == 0 && len(resp.GmailIds) > 0 {
		return nil, errors.New("daemon did not return deletion source provenance; upgrade the daemon and retry")
	}
	targets := make([]query.DeletionTarget, len(resp.Targets))
	for i, target := range resp.Targets {
		targets[i] = query.DeletionTarget{
			MessageID: target.MessageID, SourceID: target.SourceID,
			SourceType: target.SourceType, SourceIdentifier: target.SourceIdentifier,
			SourceMessageID: target.SourceMessageID,
		}
	}
	return targets, nil
}

// rejectQueryAccountScopes refuses account scopes parsed from query text:
// the query text cannot carry them, so callers pass them in the message filter.
func rejectQueryAccountScopes(q *search.Query) error {
	if q != nil && len(q.AccountScopes) > 0 {
		return errors.New("account scopes must travel in the message filter, not the query")
	}
	return nil
}

func (e *Engine) SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (query.DomainSearchResult, error) {
	if sourceIDs != nil && len(sourceIDs) == 0 {
		return query.DomainSearchResult{Messages: []query.MessageSummary{}}, nil
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.SearchMessagesByDomainsResp, error) {
		return client.SearchMessagesByDomainsWithResponse(ctx, &generated.SearchMessagesByDomainsRequestOptions{
			Query: &generated.SearchMessagesByDomainsQuery{
				SourceIds: copyInt64sPreserveNil(sourceIDs),
				Domains:   strings.Join(domains, ","),
				After:     optionalTimeRFC3339(after),
				Before:    optionalTimeRFC3339(before),
				Limit:     optionalPositiveInt64(limit),
				Offset:    optionalPositiveInt64(offset),
			},
		})
	})
	if err != nil {
		return query.DomainSearchResult{}, err
	}
	if resp.JSON200 == nil {
		return query.DomainSearchResult{}, nil
	}
	return query.DomainSearchResult{
		Messages: e.store.messageSummariesWithURLs(ctx, resp.JSON200.Messages),
		HasMore:  resp.JSON200.HasMore,
	}, nil
}

// ListAccounts returns all archive source accounts.
func (e *Engine) ListAccounts(ctx context.Context) ([]query.AccountInfo, error) {
	accounts, err := e.store.GetCLIAccounts(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]query.AccountInfo, len(accounts))
	for i, acc := range accounts {
		result[i] = query.AccountInfo{
			ID:          acc.ID,
			SourceType:  acc.Type,
			Identifier:  acc.Email,
			DisplayName: acc.DisplayName,
			LastSyncAt:  copyTime(acc.LastSync),
			// Children ride along even when the catalog is stale, so pickers
			// keep them when ListVirtualAccounts reports it unavailable.
			VirtualAccounts: acc.VirtualAccounts,
		}
	}
	return result, nil
}

// ListCollectionScopes returns the user-managed collection projections used
// by the TUI. The daemon-owned All collection is not a selectable scope.
func (e *Engine) ListCollectionScopes(ctx context.Context) ([]query.CollectionScope, error) {
	collections, err := e.store.GetCLICollections(ctx)
	if err != nil {
		return nil, err
	}
	scopes := make([]query.CollectionScope, 0, len(collections))
	for _, collection := range collections {
		if !selectableCollection(collection.Name) {
			continue
		}
		scopes = append(scopes, query.CollectionScope{
			Name:      collection.Name,
			SourceIDs: append([]int64{}, collection.SourceIDs...),
		})
	}
	return scopes, nil
}

func selectableCollection(name string) bool { return name != store.DefaultCollectionName }

func (e *Engine) GetCollectionScope(ctx context.Context, name string) (query.CollectionScope, error) {
	if !selectableCollection(name) {
		return query.CollectionScope{}, store.ErrCollectionNotFound
	}
	collection, err := e.store.GetCLICollectionMembers(ctx, name)
	if err != nil {
		return query.CollectionScope{}, err
	}
	return query.CollectionScope{Name: collection.Name, SourceIDs: append([]int64{}, collection.SourceIds...)}, nil
}

func (e *Engine) ListConversations(ctx context.Context, filter query.TextFilter) ([]query.ConversationRow, error) {
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.ListTextConversationsResp, error) {
		return client.ListTextConversationsWithResponse(ctx, &generated.ListTextConversationsRequestOptions{
			Query: textConversationsQuery(filter),
		})
	})
	if err != nil {
		return nil, err
	}
	return textConversationRowsFromGenerated(resp.JSON200.Conversations), nil
}

func (e *Engine) TextAggregate(ctx context.Context, viewType query.TextViewType, opts query.TextAggregateOptions) ([]query.AggregateRow, error) {
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetTextAggregatesResp, error) {
		return client.GetTextAggregatesWithResponse(ctx, &generated.GetTextAggregatesRequestOptions{
			Query: textAggregateQuery(viewType, opts),
		})
	})
	if err != nil {
		return nil, err
	}
	return aggregateRowsFromGenerated(resp.JSON200), nil
}

func (e *Engine) ListConversationMessages(ctx context.Context, convID int64, filter query.TextFilter) ([]query.MessageSummary, error) {
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.ListTextConversationMessagesResp, error) {
		return client.ListTextConversationMessagesWithResponse(ctx, &generated.ListTextConversationMessagesRequestOptions{
			PathParams: &generated.ListTextConversationMessagesPath{ID: convID},
			Query:      textConversationMessagesQuery(filter),
		})
	})
	if err != nil {
		return nil, err
	}
	return e.store.queryMessageSummariesFromCLIGenerated(ctx, resp.JSON200.Messages), nil
}

func (e *Engine) TextSearch(ctx context.Context, queryStr string, sourceID *int64, limit, offset int) ([]query.MessageSummary, error) {
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.SearchTextMessagesResp, error) {
		return client.SearchTextMessagesWithResponse(ctx, &generated.SearchTextMessagesRequestOptions{
			Query: &generated.SearchTextMessagesQuery{
				Q:        queryStr,
				SourceID: copyInt64(sourceID),
				Limit:    optionalPositiveInt64(limit),
				Offset:   optionalPositiveInt64(offset),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if sourceID != nil && (resp.JSON200.AppliedSourceID == nil || *resp.JSON200.AppliedSourceID != *sourceID) {
		return nil, errors.New("daemon did not confirm text-search source ID; upgrade the daemon and retry")
	}
	return e.store.queryMessageSummariesFromCLIGenerated(ctx, resp.JSON200.Messages), nil
}

func (e *Engine) GetTextStats(ctx context.Context, opts query.TextStatsOptions) (*query.TotalStats, error) {
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetTextStatsResp, error) {
		return client.GetTextStatsWithResponse(ctx, &generated.GetTextStatsRequestOptions{
			Query: &generated.GetTextStatsQuery{
				SourceID:     copyInt64(opts.SourceID),
				SearchQuery:  optionalString(opts.SearchQuery),
				ContactPhone: optionalString(opts.Drill.ContactPhone),
				ContactName:  optionalString(opts.Drill.ContactName),
				SourceType:   optionalString(opts.Drill.SourceType),
				Label:        optionalString(opts.Drill.Label),
				TimePeriod:   optionalString(opts.Drill.TimePeriod),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return totalStatsFromGenerated(resp.JSON200), nil
}

// GetTotalStats returns overall database statistics.
func (e *Engine) GetTotalStats(ctx context.Context, opts query.StatsOptions) (*query.TotalStats, error) {
	var filter query.MessageFilter
	if opts.Filter != nil {
		filter = opts.Filter.Clone()
	}
	sourceID, sourceIDs := opts.SourceID, opts.SourceIDs
	if opts.SourceIDs == nil && opts.SourceID == nil && opts.Filter != nil {
		sourceID, sourceIDs = filter.SourceID, filter.SourceIDs
	}
	if sourceIDs != nil && len(sourceIDs) == 0 {
		return &query.TotalStats{}, nil
	}
	if err := rejectQueryAccountScopes(search.ParseOR(opts.SearchQuery)); err != nil {
		return nil, err
	}
	params := &generated.GetTotalStatsQuery{
		SourceID:        sourceIDForSourceIDs(sourceID, sourceIDs),
		SourceIds:       copyInt64sPreserveNil(sourceIDs),
		AttachmentsOnly: optionalBool(opts.WithAttachmentsOnly),
		HideDeleted:     optionalBool(opts.HideDeletedFromSource),
		SearchQuery:     optionalString(opts.SearchQuery),
		SearchScope:     optionalBool(opts.SearchScope),
		GroupBy:         optionalStatsGroupBy(opts.GroupBy),
	}
	if opts.Filter != nil {
		fields := generatedFilterMessagesQuery(filter, false)
		params.Sender = fields.Sender
		params.SenderName = fields.SenderName
		params.Recipient = fields.Recipient
		params.RecipientName = fields.RecipientName
		params.Domain = fields.Domain
		params.Label = fields.Label
		params.ListID = fields.ListID
		params.AccountScopes = fields.AccountScopes
		params.MessageType = fields.MessageType
		params.TimePeriod = fields.TimePeriod
		params.TimeGranularity = fields.TimeGranularity
		params.ConversationID = fields.ConversationID
		params.After = fields.After
		params.Before = fields.Before
		params.EmptyTargets = fields.EmptyTargets
		params.SourceID = sourceIDForSourceIDs(sourceID, sourceIDs)
		params.SourceIds = copyInt64sPreserveNil(sourceIDs)
		params.AttachmentsOnly = optionalBool(opts.WithAttachmentsOnly || filter.WithAttachmentsOnly)
		params.HideDeleted = optionalBool(opts.HideDeletedFromSource || filter.HideDeletedFromSource)
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetTotalStatsResp, error) {
		return client.GetTotalStatsWithResponse(ctx, &generated.GetTotalStatsRequestOptions{
			Query: params,
		})
	})
	if err != nil {
		return nil, err
	}
	if opts.SearchScope && (resp.JSON200.AppliedSearchScope == nil || !*resp.JSON200.AppliedSearchScope) {
		return nil, errors.New("daemon did not confirm total-stats search scope; upgrade the daemon to API schema 1.5.0 or newer")
	}
	if err := requireAppliedSourceIDs(sourceIDs, resp.JSON200.AppliedSourceIds, "total-stats"); err != nil {
		return nil, err
	}
	return totalStatsFromGenerated(resp.JSON200), nil
}

func validateParsedSearchQuery(q *search.Query) error {
	if q == nil {
		return nil
	}
	if err := q.Err(); err != nil {
		return fmt.Errorf("invalid search query: %w", err)
	}
	return nil
}

func normalizedSourceIDs(ids []int64) []int64 {
	if ids == nil {
		return nil
	}
	normalized := append(make([]int64, 0, len(ids)), ids...)
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func copyInt64sPreserveNil(ids []int64) []int64 {
	if ids == nil {
		return nil
	}
	return append(make([]int64, 0, len(ids)), ids...)
}

func sourceIDForSourceIDs(sourceID *int64, sourceIDs []int64) *int64 {
	if sourceIDs != nil {
		return nil
	}
	return sourceID
}

func requireAppliedSourceIDs(requested, applied []int64, surface string) error {
	if requested == nil {
		return nil
	}
	if applied == nil {
		return fmt.Errorf("daemon did not confirm %s source IDs; upgrade the daemon to API schema 2.17.0 or newer", surface)
	}
	if !slices.Equal(normalizedSourceIDs(requested), normalizedSourceIDs(applied)) {
		return fmt.Errorf("daemon did not confirm %s source IDs; upgrade the daemon to API schema 2.17.0 or newer", surface)
	}
	return nil
}

// hoistQueryScopes moves a query's account scopes and exact label into the
// filter, which the daemon transport carries as account_scopes and label;
// query text can't. The transport holds one exact label, so more are an error
// rather than a silently wider match.
func hoistQueryScopes(q *search.Query, filter query.MessageFilter) (*search.Query, query.MessageFilter, error) {
	if q == nil || len(q.AccountScopes) == 0 && len(q.ExactLabels) == 0 {
		return q, filter, nil
	}
	stripped := *q
	stripped.AccountScopes = nil
	filter.AccountScopes = append(search.CloneAccountScopes(filter.AccountScopes), search.CloneAccountScopes(q.AccountScopes)...)
	stripped.ExactLabels = nil
	for _, label := range q.ExactLabels {
		if filter.Label != "" && !strings.EqualFold(filter.Label, label) {
			return nil, filter, fmt.Errorf("daemon search supports one exact label; got %q and %q", filter.Label, label)
		}
		filter.Label = label
		// The daemon needs query text. An exact label also matches as typed
		// text, so repeating it there narrows nothing.
		stripped.Labels = append(slices.Clone(stripped.Labels), label)
	}
	return &stripped, filter, nil
}

func hasExplicitEmptyAccountScope(q *search.Query) bool {
	return q != nil && q.AccountIDs != nil && len(q.AccountIDs) == 0
}

// encodedAccountScopes sends scopes as the account_scopes JSON parameter,
// which keeps intersections between separate scopes.
func encodedAccountScopes(scopes []search.AccountScope) *string {
	if len(scopes) == 0 {
		return nil
	}
	data, err := scopejson.Marshal(scopes)
	if err != nil {
		// AccountScope holds only JSON scalars and slices of strings.
		panic(err)
	}
	value := string(data)
	return &value
}

// ListVirtualAccounts reads the virtual account catalog from /cli/accounts.
func (e *Engine) ListVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	return e.store.GetCLIVirtualAccounts(ctx)
}
