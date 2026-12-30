package queryapi

import (
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
)

func TextEngine(engine query.Engine, w http.ResponseWriter) (query.TextEngine, bool) {
	if engine == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return nil, false
	}
	textEngine, ok := engine.(query.TextEngine)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "text_engine_unavailable", "Text query engine not available")
		return nil, false
	}
	return textEngine, true
}

func TextSnapshotReader(
	textEngine query.TextEngine, w http.ResponseWriter,
) (query.TextSnapshotReader, bool) {
	reader, ok := textEngine.(query.TextSnapshotReader)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "text_snapshot_unavailable", "Text snapshot revision is not available")
		return nil, false
	}
	return reader, true
}

func (s *Handler) TextConversations(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := TextEngine(s.Engine(r.Context()), w)
	if !ok {
		return
	}
	snapshotReader, ok := TextSnapshotReader(textEngine, w)
	if !ok {
		return
	}

	filter, err := ParseTextFilter(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	if filter.Pagination.Limit <= 0 {
		filter.Pagination.Limit = 100
	}
	if filter.Pagination.Limit > apiwire.MaxPageSize {
		filter.Pagination.Limit = apiwire.MaxPageSize
	}

	requestLimit := filter.Pagination.Limit
	filter.Pagination.Limit = requestLimit + 1
	rows, cacheRevision, err := snapshotReader.ListConversationsSnapshot(
		r.Context(), filter,
	)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("text conversations query failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Text conversations query failed")
		return
	}

	hasMore := len(rows) > requestLimit
	if hasMore {
		rows = rows[:requestLimit]
	}

	conversations := make([]TextConversationRow, len(rows))
	for i, row := range rows {
		conversations[i] = toTextConversationRow(row)
	}

	apiwire.WriteJSON(w, http.StatusOK, TextConversationsResponse{
		CacheRevision: cacheRevision,
		Count:         len(conversations),
		HasMore:       hasMore,
		Offset:        filter.Pagination.Offset,
		Limit:         requestLimit,
		Conversations: conversations,
	})
}

func (s *Handler) TextAggregates(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := TextEngine(s.Engine(r.Context()), w)
	if !ok {
		return
	}

	viewTypeStr := r.URL.Query().Get("view_type")
	if viewTypeStr == "" {
		viewTypeStr = "contacts"
	}
	viewType, ok := parseTextViewType(viewTypeStr)
	if !ok || viewType == query.TextViewConversations {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_view_type",
			"Invalid view_type. Must be one of: contacts, contact_names, sources, labels, time")
		return
	}

	opts, err := parseTextAggregateOptions(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	rows, err := textEngine.TextAggregate(r.Context(), viewType, opts)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("text aggregate query failed", "view_type", viewTypeStr, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Text aggregate query failed")
		return
	}

	jsonRows := make([]AggregateRowJSON, len(rows))
	for i, row := range rows {
		jsonRows[i] = toAggregateRowJSON(row)
	}

	apiwire.WriteJSON(w, http.StatusOK, AggregateResponse{
		ViewType: textViewTypeString(viewType),
		Rows:     jsonRows,
	})
}

func (s *Handler) TextStats(w http.ResponseWriter, r *http.Request) {
	textEngine, ok := TextEngine(s.Engine(r.Context()), w)
	if !ok {
		return
	}

	var opts query.TextStatsOptions
	if id, ok, err := apiwire.QueryInt64(r, "source_id"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if ok {
		opts.SourceID = &id
	}
	opts.SearchQuery = r.URL.Query().Get("search_query")
	var err error
	opts.Drill, err = parseTextDrill(r)
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}

	stats, err := textEngine.GetTextStats(r.Context(), opts)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.Logger.Error("text stats query failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Text stats query failed")
		return
	}

	apiwire.WriteJSON(w, http.StatusOK, StatsResponse(stats))
}
