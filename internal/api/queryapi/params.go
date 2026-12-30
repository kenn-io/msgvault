package queryapi

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

const textViewConversationsValue = "conversations"

// aggregateViewTypes are the accepted view_type values, surfaced in 400 messages.
var aggregateViewTypes = []string{
	"senders", "sender_names", "recipients", "recipient_names",
	"domains", aggregateViewLabels, aggregateViewLists, "time",
}

func InvalidAggregateViewTypeMessage() string {
	return "Invalid view_type. Must be one of: " + strings.Join(aggregateViewTypes, ", ")
}

const (
	aggregateViewLabels = "labels"
	aggregateViewLists  = "lists"
)

// ParseViewType parses a view type string into query.ViewType.
func ParseViewType(s string) (query.ViewType, bool) {
	switch strings.ToLower(s) {
	case "senders":
		return query.ViewSenders, true
	case "sender_names":
		return query.ViewSenderNames, true
	case "recipients":
		return query.ViewRecipients, true
	case "recipient_names":
		return query.ViewRecipientNames, true
	case "domains":
		return query.ViewDomains, true
	case aggregateViewLabels:
		return query.ViewLabels, true
	case aggregateViewLists:
		return query.ViewLists, true
	case "time":
		return query.ViewTime, true
	default:
		return query.ViewSenders, false
	}
}

// viewTypeString converts a query.ViewType to its API string representation.
func viewTypeString(v query.ViewType) string {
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
		return aggregateViewLabels
	case query.ViewLists:
		return aggregateViewLists
	case query.ViewTime:
		return "time"
	default:
		return "unknown"
	}
}

const messageSortDate = "date"

// Accepted values for enum query parameters, surfaced in 400 messages.
var (
	aggregateSortFields = []string{"count", "size", "attachment_size", "name"}
	messageSortFields   = []string{messageSortDate, "size", "subject"}
	textSortFields      = []string{"last_message", "count", "name"}
	sortDirections      = []string{"asc", "desc"}
	timeGranularities   = []string{"year", "month", "day"}
)

// parseSortField parses an aggregate sort field. ok is false for unknown values.
func parseSortField(s string) (query.SortField, bool) {
	switch strings.ToLower(s) {
	case "count":
		return query.SortByCount, true
	case "size":
		return query.SortBySize, true
	case "attachment_size":
		return query.SortByAttachmentSize, true
	case "name":
		return query.SortByName, true
	default:
		return query.SortByCount, false
	}
}

// parseSortDirection parses a direction string. ok is false for unknown values.
func parseSortDirection(s string) (query.SortDirection, bool) {
	switch strings.ToLower(s) {
	case "asc":
		return query.SortAsc, true
	case "desc":
		return query.SortDesc, true
	default:
		return query.SortDesc, false
	}
}

// parseTimeGranularity parses a granularity string. ok is false for unknown values.
func parseTimeGranularity(s string) (query.TimeGranularity, bool) {
	switch strings.ToLower(s) {
	case "year":
		return query.TimeYear, true
	case "month":
		return query.TimeMonth, true
	case "day":
		return query.TimeDay, true
	default:
		return query.TimeMonth, false
	}
}

func parseTextViewType(s string) (query.TextViewType, bool) {
	switch strings.ToLower(s) {
	case textViewConversationsValue:
		return query.TextViewConversations, true
	case "contacts":
		return query.TextViewContacts, true
	case "contact_names":
		return query.TextViewContactNames, true
	case "sources":
		return query.TextViewSources, true
	case aggregateViewLabels:
		return query.TextViewLabels, true
	case "time":
		return query.TextViewTime, true
	default:
		return query.TextViewContacts, false
	}
}

func textViewTypeString(v query.TextViewType) string {
	switch v {
	case query.TextViewConversations:
		return textViewConversationsValue
	case query.TextViewContacts:
		return "contacts"
	case query.TextViewContactNames:
		return "contact_names"
	case query.TextViewSources:
		return "sources"
	case query.TextViewLabels:
		return aggregateViewLabels
	case query.TextViewTime:
		return "time"
	default:
		return "unknown"
	}
}

func parseTextSortField(s string) (query.TextSortField, bool) {
	switch strings.ToLower(s) {
	case "last_message":
		return query.TextSortByLastMessage, true
	case "count":
		return query.TextSortByCount, true
	case "name":
		return query.TextSortByName, true
	default:
		return query.TextSortByLastMessage, false
	}
}

// parseAggregateOptions extracts common aggregate options from query parameters.
// Unparseable integers/dates and unknown enum values return a paramError so the
// handler can reject them with a 400; out-of-range limits are clamped.
func parseAggregateOptions(r *http.Request) (query.AggregateOptions, error) {
	opts := query.DefaultAggregateOptions()
	scopes, err := ParseAccountScopes(r)
	if err != nil {
		return opts, err
	}
	opts.AccountScopes = scopes

	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseSortField(v)
		if !ok {
			return opts, apiwire.EnumParamError("sort", v, aggregateSortFields)
		}
		opts.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return opts, apiwire.EnumParamError("direction", v, sortDirections)
		}
		opts.SortDirection = dir
	}
	limit, ok, err := apiwire.QueryInt(r, "limit")
	if err != nil {
		return opts, err
	}
	if ok && limit > 0 {
		opts.Limit = limit
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return opts, apiwire.EnumParamError("time_granularity", v, timeGranularities)
		}
		opts.TimeGranularity = gran
	}
	if sourceID, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceID = &sourceID
	}
	if sourceIDs, ok, err := apiwire.QueryInt64s(r, "source_ids"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceIDs = NormalizeSourceIDs(sourceIDs)
	}
	if opts.WithAttachmentsOnly, _, err = apiwire.QueryBool(r, "attachments_only"); err != nil {
		return opts, err
	}
	if opts.HideDeletedFromSource, _, err = apiwire.QueryBool(r, "hide_deleted"); err != nil {
		return opts, err
	}
	if v := r.URL.Query().Get("search_query"); v != "" {
		if parsed := search.ParseOR(v); parsed.Err() != nil {
			return opts, apiwire.NewParamError("search_query", parsed.Err().Error())
		}
		opts.SearchQuery = v
	}
	if after, ok, err := apiwire.QueryDate(r, "after"); err != nil {
		return opts, err
	} else if ok {
		opts.After = &after
	}
	if before, ok, err := apiwire.QueryDate(r, "before"); err != nil {
		return opts, err
	} else if ok {
		opts.Before = &before
	}

	return opts, nil
}

// WithoutParams returns a shallow copy of r whose URL query has the
// named parameters removed. The original request is left untouched. Used to
// hand a filter parser a request view that excludes params owned by another
// parser on the same endpoint.
func WithoutParams(r *http.Request, keys ...string) *http.Request {
	q := r.URL.Query()
	for _, k := range keys {
		q.Del(k)
	}
	clone := *r
	u := *r.URL
	u.RawQuery = q.Encode()
	clone.URL = &u
	return &clone
}

// ParseMessageFilter extracts filter parameters from query parameters.
// Unparseable integers/dates and unknown enum values return a parameter error so the
// handler can reject them with a 400 instead of silently ignoring the filter.
func ParseMessageFilter(r *http.Request) (query.MessageFilter, error) {
	var filter query.MessageFilter
	scopes, err := ParseAccountScopes(r)
	if err != nil {
		return filter, err
	}
	filter.AccountScopes = scopes
	filter.Pagination.Limit = -1 // sentinel: "not provided"

	filter.Sender = r.URL.Query().Get("sender")
	filter.SenderName = r.URL.Query().Get("sender_name")
	filter.Recipient = r.URL.Query().Get("recipient")
	filter.RecipientName = r.URL.Query().Get("recipient_name")
	filter.Domain = r.URL.Query().Get("domain")
	filter.Label = r.URL.Query().Get("label")
	filter.ListID = r.URL.Query().Get("list_id")
	filter.MessageType = r.URL.Query().Get("message_type")

	period, err := queryTimePeriod(r)
	if err != nil {
		return filter, err
	}
	filter.TimeRange.Period = period
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return filter, apiwire.EnumParamError("time_granularity", v, timeGranularities)
		}
		filter.TimeRange.Granularity = gran
	}
	if id, ok, err := apiwire.QueryInt64(r, "conversation_id"); err != nil {
		return filter, err
	} else if ok {
		filter.ConversationID = &id
	}
	if id, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceID = &id
	}
	if ids, ok, err := apiwire.QueryInt64s(r, "source_ids"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceIDs = NormalizeSourceIDs(ids)
	}
	if filter.WithAttachmentsOnly, _, err = apiwire.QueryBool(r, "attachments_only"); err != nil {
		return filter, err
	}
	if filter.HideDeletedFromSource, _, err = apiwire.QueryBool(r, "hide_deleted"); err != nil {
		return filter, err
	}

	if after, ok, err := apiwire.QueryDate(r, "after"); err != nil {
		return filter, err
	} else if ok {
		filter.After = &after
	}
	if before, ok, err := apiwire.QueryDate(r, "before"); err != nil {
		return filter, err
	} else if ok {
		filter.Before = &before
	}

	// EmptyValueTargets — comma-separated view type names
	if v := r.URL.Query().Get("empty_targets"); v != "" {
		for name := range strings.SplitSeq(v, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			vt, ok := ParseViewType(name)
			if !ok {
				return filter, apiwire.EnumParamError("empty_targets", name, aggregateViewTypes)
			}
			filter.SetEmptyTarget(vt)
		}
	}

	// Pagination. A non-numeric value is rejected; a negative offset/limit is
	// clamped (limit=0 has a count-only meaning on some endpoints). The -1
	// limit sentinel means "not provided" — callers apply their own default.
	if offset, ok, err := apiwire.QueryInt(r, "offset"); err != nil {
		return filter, err
	} else if ok && offset >= 0 {
		filter.Pagination.Offset = offset
	}
	if limit, ok, err := apiwire.QueryInt(r, "limit"); err != nil {
		return filter, err
	} else if ok && limit >= 0 {
		filter.Pagination.Limit = limit
	}

	// Sorting
	if v := r.URL.Query().Get("sort"); v != "" {
		switch strings.ToLower(v) {
		case messageSortDate:
			filter.Sorting.Field = query.MessageSortByDate
		case "size":
			filter.Sorting.Field = query.MessageSortBySize
		case "subject":
			filter.Sorting.Field = query.MessageSortBySubject
		default:
			return filter, apiwire.EnumParamError("sort", v, messageSortFields)
		}
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return filter, apiwire.EnumParamError("direction", v, sortDirections)
		}
		filter.Sorting.Direction = dir
	}

	return filter, nil
}

func ParseTextFilter(r *http.Request) (query.TextFilter, error) {
	drill, err := parseTextDrill(r)
	if err != nil {
		return query.TextFilter{}, err
	}
	filter := drill.Filter()

	if id, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		return filter, err
	} else if ok {
		filter.SourceID = &id
	}
	if ids, ok, err := apiwire.QueryInt64s(r, "participant_id"); err != nil {
		return filter, err
	} else if ok {
		for _, id := range ids {
			if id <= 0 {
				return filter, apiwire.NewParamError("participant_id", "query parameter \"participant_id\" must contain only positive integers")
			}
		}
		filter.ParticipantIDs = ids
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return filter, apiwire.EnumParamError("time_granularity", v, timeGranularities)
		}
		filter.TimeRange.Granularity = gran
	}
	if after, ok, err := apiwire.QueryDate(r, "after"); err != nil {
		return filter, err
	} else if ok {
		filter.After = &after
	}
	if before, ok, err := apiwire.QueryDate(r, "before"); err != nil {
		return filter, err
	} else if ok {
		filter.Before = &before
	}
	if offset, ok, err := apiwire.QueryInt(r, "offset"); err != nil {
		return filter, err
	} else if ok && offset >= 0 {
		filter.Pagination.Offset = offset
	}
	if limit, ok, err := apiwire.QueryInt(r, "limit"); err != nil {
		return filter, err
	} else if ok && limit >= 0 {
		filter.Pagination.Limit = limit
	}
	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseTextSortField(v)
		if !ok {
			return filter, apiwire.EnumParamError("sort", v, textSortFields)
		}
		filter.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return filter, apiwire.EnumParamError("direction", v, sortDirections)
		}
		filter.SortDirection = dir
	}

	return filter, nil
}

func parseTextAggregateOptions(r *http.Request) (query.TextAggregateOptions, error) {
	opts := query.TextAggregateOptions{
		SortField:       query.TextSortByCount,
		SortDirection:   query.SortDesc,
		Limit:           100,
		TimeGranularity: query.TimeMonth,
	}

	if id, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		return opts, err
	} else if ok {
		opts.SourceID = &id
	}
	if v := r.URL.Query().Get("sort"); v != "" {
		field, ok := parseTextSortField(v)
		if !ok {
			return opts, apiwire.EnumParamError("sort", v, textSortFields)
		}
		opts.SortField = field
	}
	if v := r.URL.Query().Get("direction"); v != "" {
		dir, ok := parseSortDirection(v)
		if !ok {
			return opts, apiwire.EnumParamError("direction", v, sortDirections)
		}
		opts.SortDirection = dir
	}
	if limit, ok, err := apiwire.QueryInt(r, "limit"); err != nil {
		return opts, err
	} else if ok && limit > 0 {
		opts.Limit = limit
	}
	if v := r.URL.Query().Get("time_granularity"); v != "" {
		gran, ok := parseTimeGranularity(v)
		if !ok {
			return opts, apiwire.EnumParamError("time_granularity", v, timeGranularities)
		}
		opts.TimeGranularity = gran
		opts.TimeGranularitySet = true
	}
	if opts.SearchQuery = r.URL.Query().Get("search_query"); search.Parse(opts.SearchQuery).Err() != nil {
		return opts, apiwire.NewParamError("search_query", "search_query: "+search.Parse(opts.SearchQuery).Err().Error())
	}
	if after, ok, err := apiwire.QueryDate(r, "after"); err != nil {
		return opts, err
	} else if ok {
		opts.After = &after
	}
	if before, ok, err := apiwire.QueryDate(r, "before"); err != nil {
		return opts, err
	} else if ok {
		opts.Before = &before
	}
	var err error
	opts.Drill, err = parseTextDrill(r)
	return opts, err
}

func queryTimePeriod(r *http.Request) (string, error) {
	if v := r.URL.Query().Get("time_period"); v != "" {
		if _, _, ok := query.ParseTimePeriodBounds(v); !ok {
			return "", apiwire.NewParamError("time_period",
				fmt.Sprintf("query parameter %q must be YYYY, YYYY-MM, or YYYY-MM-DD, got %q", "time_period", v))
		}
		return v, nil
	}
	return "", nil
}

func parseTextDrill(r *http.Request) (query.TextDrill, error) {
	period, err := queryTimePeriod(r)
	if err != nil {
		return query.TextDrill{}, err
	}
	q := r.URL.Query()
	return query.TextDrill{
		ContactPhone: q.Get("contact_phone"),
		ContactName:  q.Get("contact_name"),
		SourceType:   q.Get("source_type"),
		Label:        q.Get("label"),
		TimePeriod:   period,
	}, nil
}

func NormalizeSourceIDs(ids []int64) []int64 {
	if ids == nil {
		return nil
	}
	normalized := append([]int64(nil), ids...)
	slices.Sort(normalized)
	return slices.Compact(normalized)
}
