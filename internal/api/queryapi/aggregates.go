package queryapi

import (
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
)

// Aggregates returns aggregate data for a view type.
// GET /api/v1/aggregates?view_type=senders&sort=count&direction=desc&limit=100.
func (s *Handler) Aggregates(w http.ResponseWriter, r *http.Request) {
	if s.WriteIfInitializing(r.Context(), w) {
		return
	}
	engine := s.Engine(r.Context())
	if engine == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		viewTypeStr = "senders" // Default
	}
	viewType, ok := ParseViewType(viewTypeStr)
	if !ok {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_view_type",
			InvalidAggregateViewTypeMessage())
		return
	}

	opts, err := parseAggregateOptions(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	opts.SearchLocation = s.SearchLocation

	rows, err := engine.Aggregate(r.Context(), viewType, opts)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("aggregate query failed", "view_type", viewTypeStr, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	apiwire.WriteJSON(w, http.StatusOK, AggregateResponse{
		IndexState:       s.IndexState(r),
		ViewType:         viewTypeString(viewType),
		Rows:             jsonRows,
		AppliedSourceIDs: append([]int64(nil), opts.SourceIDs...),
	})
}

// SubAggregates returns sub-aggregate data after drill-down.
// GET /api/v1/aggregates/sub?view_type=labels&sender=foo@example.com.
func (s *Handler) SubAggregates(w http.ResponseWriter, r *http.Request) {
	if s.WriteIfInitializing(r.Context(), w) {
		return
	}
	engine := s.Engine(r.Context())
	if engine == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_view_type", "view_type parameter is required")
		return
	}
	viewType, ok := ParseViewType(viewTypeStr)
	if !ok {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_view_type",
			InvalidAggregateViewTypeMessage())
		return
	}

	// The sub-aggregate endpoint reuses the message-filter parser for
	// drill-down scope, but sort/direction/limit/offset are owned by
	// parseAggregateOptions. Aggregate sort values (count, name,
	// attachment_size) are not valid message sorts, so parse the filter from
	// a request view with those aggregate-owned params removed to avoid a
	// spurious 400 from ParseMessageFilter's message-sort validation.
	filter, err := ParseMessageFilter(WithoutParams(r, "sort", "direction", "limit", "offset"))
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	opts, err := parseAggregateOptions(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	opts.SearchLocation = s.SearchLocation

	rows, err := engine.SubAggregate(r.Context(), filter, viewType, opts)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("sub-aggregate query failed", "view_type", viewTypeStr, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Sub-aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	apiwire.WriteJSON(w, http.StatusOK, AggregateResponse{
		IndexState:       s.IndexState(r),
		ViewType:         viewTypeString(viewType),
		Rows:             jsonRows,
		AppliedSourceIDs: append([]int64(nil), filter.SourceIDs...),
	})
}

// TotalStats returns detailed stats with optional filters.
// GET /api/v1/stats/total?source_id=1&attachments_only=true.
func (s *Handler) TotalStats(w http.ResponseWriter, r *http.Request) {
	if s.WriteIfInitializing(r.Context(), w) {
		return
	}
	engine := s.Engine(r.Context())
	if engine == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}

	filter, err := ParseMessageFilter(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	var opts query.StatsOptions
	for _, name := range []string{
		"sender", "sender_name", "recipient", "recipient_name", "domain", "label", "list_id",
		"message_type", "time_period", "time_granularity", "conversation_id", "after", "before", "empty_targets",
		"account_scopes",
	} {
		if _, present := r.URL.Query()[name]; present {
			opts.Filter = &filter
			break
		}
	}

	if id, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceID = &id
	}
	if ids, ok, err := apiwire.QueryInt64s(r, "source_ids"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceIDs = NormalizeSourceIDs(ids)
	}
	opts.WithAttachmentsOnly = filter.WithAttachmentsOnly
	opts.HideDeletedFromSource = filter.HideDeletedFromSource
	if v := r.URL.Query().Get("search_query"); v != "" {
		q := search.ParseORInLocation(v, s.SearchLocation)
		if err := q.Err(); err != nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", err.Error())
			return
		}
		opts.SearchQuery = v
		opts.SearchLocation = s.SearchLocation
	}
	if enabled, ok, err := apiwire.QueryBool(r, "search_scope"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if ok {
		opts.SearchScope = enabled
	}
	if v := r.URL.Query().Get("group_by"); v != "" {
		viewType, ok := ParseViewType(v)
		if !ok {
			apiwire.RejectBadParam(w, apiwire.EnumParamError("group_by", v, aggregateViewTypes))
			return
		}
		opts.GroupBy = viewType
	}

	stats, err := engine.GetTotalStats(r.Context(), opts)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("total stats query failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Stats query failed")
		return
	}

	response := StatsResponse(stats)
	if response != nil {
		response.IndexState = s.IndexState(r)
		if opts.SearchScope {
			response.AppliedSearchScope = &opts.SearchScope
		}
		if opts.SourceIDs != nil {
			response.AppliedSourceIDs = append([]int64(nil), opts.SourceIDs...)
		}
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}
