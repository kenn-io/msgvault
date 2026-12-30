package directory

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

const (
	activityDateField        = "date"
	maxDailyNoteRequestBytes = 1 << 20
)

// ActivityStore is the optional dated-activity capability used by the person
// and calendar route families.
type ActivityStore interface {
	ContactStateContext(
		ctx context.Context, personID int64, now time.Time,
	) (store.ContactState, error)
	PersonDaysContext(
		ctx context.Context, request store.PersonDaysRequest,
	) (*store.PersonDaysPage, error)
	PersonDayContext(
		ctx context.Context, request store.PersonDayRequest,
	) (*store.PersonDayPage, error)
	DayContext(
		ctx context.Context, request store.DayRequest,
	) (*store.DayPage, error)
	ListDailyNoteEntriesContext(
		ctx context.Context, localDate string, limit, offset int,
	) ([]store.DailyNoteEntry, error)
	CreateDailyNoteEntryContext(
		ctx context.Context, input store.DailyNoteEntryInput,
	) (*store.DailyNoteEntry, error)
	DeleteDailyNoteEntryContext(ctx context.Context, id int64) error
}

type DailyNoteEntriesResponse struct {
	Entries []store.DailyNoteEntry `json:"entries"`
}

type CreateDailyNoteEntryRequest struct {
	Body      string  `json:"body"`
	Author    string  `json:"author,omitempty"`
	PersonIDs []int64 `json:"person_ids,omitempty"`
}

func (resolve Routes) RegisterActivityRoutes(api huma.API) {
	operations := []struct {
		id, method, path, summary string
		handler                   http.HandlerFunc
		response                  func(huma.API) map[string]*huma.Response
		errors                    []int
	}{
		{
			"getPersonContactState", http.MethodGet, "/people/{id}/contact-state",
			"Get computed contact state for a person", resolve.bind((*Handler).handlePersonContactState),
			func(api huma.API) map[string]*huma.Response {
				return apiwire.JSONResponsesFor[store.ContactState](api)
			},
			[]int{400, 401, 403, 404, 500, 503},
		},
		{
			"listPersonActivityDays", http.MethodGet, "/people/{id}/days",
			"List calendar days intersecting a person", resolve.bind((*Handler).handlePersonDays),
			func(api huma.API) map[string]*huma.Response {
				return apiwire.JSONResponsesFor[store.PersonDaysPage](api)
			},
			[]int{400, 401, 403, 404, 500, 503},
		},
		{
			"getPersonActivityDay", http.MethodGet, "/people/{id}/days/{date}",
			"Get one person's activity and notes for a day", resolve.bind((*Handler).handlePersonDay),
			func(api huma.API) map[string]*huma.Response {
				return apiwire.JSONResponsesFor[store.PersonDayPage](api)
			},
			[]int{400, 401, 403, 404, 500, 503},
		},
		{
			"getActivityDay", http.MethodGet, "/days/{date}",
			"Get people, activity, and notes for a day", resolve.bind((*Handler).handleDay),
			func(api huma.API) map[string]*huma.Response {
				return apiwire.JSONResponsesFor[store.DayPage](api)
			},
			[]int{400, 401, 403, 500, 503},
		},
		{
			"listDayEntries", http.MethodGet, "/days/{date}/entries",
			"List authored entries for a day", resolve.bind((*Handler).handleDayEntries),
			func(api huma.API) map[string]*huma.Response {
				return apiwire.JSONResponsesFor[DailyNoteEntriesResponse](api)
			},
			[]int{400, 401, 403, 500, 503},
		},
	}
	for _, route := range operations {
		op := apiwire.NewOperation(route.id, route.method, route.path, route.summary)
		op.Errors = route.errors
		op.Responses = route.response(api)
		apiwire.AddErrorResponses(api, op.Responses, route.errors...)
		op.Parameters = activityRouteParameters(route.id)
		apiwire.RegisterRawRoute(api, op, route.handler)
	}

	create := apiwire.NewOperation(
		"createDayEntry", http.MethodPost, "/days/{date}/entries",
		"Create an authored entry for a day")
	create.Errors = []int{400, 401, 403, 404, 413, 415, 500, 503}
	create.RequestBody = apiwire.JSONRequestBodyFor[CreateDailyNoteEntryRequest](api)
	create.Responses = apiwire.JSONResponsesFor[store.DailyNoteEntry](api, http.StatusCreated)
	apiwire.AddErrorResponses(api, create.Responses, create.Errors...)
	create.Parameters = activityRouteParameters(create.OperationID)
	apiwire.RegisterRawRoute(api, create, resolve.bind((*Handler).handleCreateDayEntry))

	remove := apiwire.NewOperation(
		"deleteDayEntry", http.MethodDelete, "/days/entries/{id}",
		"Delete an authored daily entry")
	remove.Errors = []int{400, 401, 403, 404, 500, 503}
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	apiwire.AddErrorResponses(api, remove.Responses, remove.Errors...)
	remove.Parameters = activityRouteParameters(remove.OperationID)
	apiwire.RegisterRawRoute(api, remove, resolve.bind((*Handler).handleDeleteDayEntry))
}

func activityRouteParameters(operationID string) []*huma.Param {
	id := activityPathIDParam()
	date := activityDateParam(activityDateField, "Exact local calendar date")
	limit := activityLimitParam("limit", "Maximum primary rows to return")
	offset := activityOffsetParam("offset", "Zero-based primary row offset")
	entryLimit := activityLimitParam(
		"entry_limit", "Maximum authored entries to return independently")
	entryOffset := activityOffsetParam(
		"entry_offset", "Zero-based authored-entry offset")
	switch operationID {
	case "getPersonContactState":
		return []*huma.Param{id}
	case "listPersonActivityDays":
		return []*huma.Param{
			id,
			activityDateParam("from", "Inclusive first local calendar date"),
			activityDateParam("to", "Inclusive last local calendar date"),
			limit, offset,
		}
	case "getPersonActivityDay":
		return []*huma.Param{id, date, limit, offset, entryLimit, entryOffset}
	case "getActivityDay":
		return []*huma.Param{
			date, limit, offset, entryLimit, entryOffset,
			activityLimitParam(
				"activity_limit_per_person",
				"Maximum activity references previewed for each person"),
		}
	case "listDayEntries":
		return []*huma.Param{date, limit, offset}
	case "createDayEntry":
		return []*huma.Param{date}
	case "deleteDayEntry":
		return []*huma.Param{id}
	default:
		return nil
	}
}

func activityPathIDParam() *huma.Param {
	parameter := apiwire.PathIntegerParam("Positive durable identifier")
	minimum := float64(1)
	parameter.Schema.Minimum = &minimum
	return parameter
}

func activityDateParam(name, description string) *huma.Param {
	location := apiwire.QueryParamLocation
	required := false
	if name == activityDateField {
		location = apiwire.PathKey
		required = true
	}
	parameter := apiwire.Param(name, location, huma.TypeString, description, required)
	parameter.Schema.Pattern = `^[0-9]{4}-[0-9]{2}-[0-9]{2}$`
	return parameter
}

func activityLimitParam(name, description string) *huma.Param {
	parameter := apiwire.QueryIntegerParam(name, description)
	minimum := float64(1)
	maximum := float64(store.ActivityMaxLimit)
	parameter.Schema.Minimum = &minimum
	parameter.Schema.Maximum = &maximum
	parameter.Schema.Default = store.ActivityDefaultLimit
	return parameter
}

func activityOffsetParam(name, description string) *huma.Param {
	parameter := apiwire.QueryIntegerParam(name, description)
	minimum := float64(0)
	parameter.Schema.Minimum = &minimum
	parameter.Schema.Default = 0
	return parameter
}

func (s *Handler) activityStore(w http.ResponseWriter) (ActivityStore, bool) {
	activityStore, ok := s.Store.(ActivityStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "service_unavailable",
			"dated activity is unavailable")
	}
	return activityStore, ok
}

func positivePathID(r *http.Request) (int64, error) {
	value, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || value <= 0 {
		return 0, store.ErrInvalidActivityRequest
	}
	return value, nil
}

// BoundedActivityQuery accepts a single integer within the activity or loop page bounds.
func BoundedActivityQuery(
	r *http.Request, name string, defaultValue, minimum, maximum int,
) (int, error) {
	values, supplied := r.URL.Query()[name]
	if !supplied {
		return defaultValue, nil
	}
	if len(values) != 1 || values[0] == "" {
		return 0, store.ErrInvalidActivityRequest
	}
	value, err := strconv.Atoi(values[0])
	if err != nil || value < minimum || value > maximum {
		return 0, store.ErrInvalidActivityRequest
	}
	return value, nil
}

func activityDate(value string) (string, error) {
	if !store.IsValidLocalDate(value) {
		return "", store.ErrInvalidActivityRequest
	}
	return value, nil
}

func optionalActivityDateQuery(r *http.Request, name string) (string, error) {
	values, supplied := r.URL.Query()[name]
	if !supplied {
		return "", nil
	}
	if len(values) != 1 {
		return "", store.ErrInvalidActivityRequest
	}
	return activityDate(values[0])
}

func (s *Handler) handlePersonContactState(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	id, err := positivePathID(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	state, err := activityStore.ContactStateContext(r.Context(), id, s.ClockNow())
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, state)
}

func (s *Handler) handlePersonDays(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	id, err := positivePathID(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	limit, err := BoundedActivityQuery(
		r, "limit", store.ActivityDefaultLimit, 1, store.ActivityMaxLimit)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	offset, err := BoundedActivityQuery(r, "offset", 0, 0, int(^uint(0)>>1))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	from, err := optionalActivityDateQuery(r, "from")
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	to, err := optionalActivityDateQuery(r, "to")
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	if from != "" && to != "" && from > to {
		s.writeActivityError(w, store.ErrInvalidActivityRequest)
		return
	}
	page, err := activityStore.PersonDaysContext(r.Context(), store.PersonDaysRequest{
		PersonID: id, From: from, To: to, Limit: limit, Offset: offset,
	})
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, page)
}

func (s *Handler) handlePersonDay(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	id, err := positivePathID(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	date, err := activityDate(r.PathValue(activityDateField))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	limit, offset, entryLimit, entryOffset, err := activityDualPages(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	page, err := activityStore.PersonDayContext(r.Context(), store.PersonDayRequest{
		PersonID: id, LocalDate: date, Limit: limit, Offset: offset,
		EntryLimit: entryLimit, EntryOffset: entryOffset,
	})
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, page)
}

func activityDualPages(r *http.Request) (int, int, int, int, error) {
	limit, err := BoundedActivityQuery(
		r, "limit", store.ActivityDefaultLimit, 1, store.ActivityMaxLimit)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	offset, err := BoundedActivityQuery(r, "offset", 0, 0, int(^uint(0)>>1))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	entryLimit, err := BoundedActivityQuery(
		r, "entry_limit", store.ActivityDefaultLimit, 1, store.ActivityMaxLimit)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	entryOffset, err := BoundedActivityQuery(
		r, "entry_offset", 0, 0, int(^uint(0)>>1))
	return limit, offset, entryLimit, entryOffset, err
}

func (s *Handler) handleDay(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	date, err := activityDate(r.PathValue(activityDateField))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	limit, offset, entryLimit, entryOffset, err := activityDualPages(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	preview, err := BoundedActivityQuery(
		r, "activity_limit_per_person", store.ActivityDefaultLimit,
		1, store.ActivityMaxLimit)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	page, err := activityStore.DayContext(r.Context(), store.DayRequest{
		LocalDate: date, Limit: limit, Offset: offset,
		EntryLimit: entryLimit, EntryOffset: entryOffset,
		ActivityLimitPerPerson: preview,
	})
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, page)
}

func (s *Handler) handleDayEntries(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	date, err := activityDate(r.PathValue(activityDateField))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	limit, err := BoundedActivityQuery(
		r, "limit", store.ActivityDefaultLimit, 1, store.ActivityMaxLimit)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	offset, err := BoundedActivityQuery(r, "offset", 0, 0, int(^uint(0)>>1))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	entries, err := activityStore.ListDailyNoteEntriesContext(
		r.Context(), date, limit, offset)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	if entries == nil {
		entries = []store.DailyNoteEntry{}
	}
	apiwire.WriteJSON(w, http.StatusOK, DailyNoteEntriesResponse{Entries: entries})
}

func (s *Handler) handleCreateDayEntry(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	date, err := activityDate(r.PathValue(activityDateField))
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	if r.ContentLength > maxDailyNoteRequestBytes {
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large",
			"daily entry request is too large")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDailyNoteRequestBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large",
				"daily entry request is too large")
			return
		}
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "invalid daily entry request")
		return
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	var request *CreateDailyNoteEntryRequest
	if err := json.UnmarshalDecode(decoder, &request); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "invalid daily entry request")
		return
	}
	if request == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "invalid daily entry request")
		return
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			"daily entry request must contain one JSON object")
		return
	}
	for _, personID := range request.PersonIDs {
		if personID <= 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
				"person_ids must contain only positive IDs")
			return
		}
	}
	entry, err := activityStore.CreateDailyNoteEntryContext(
		r.Context(), store.DailyNoteEntryInput{
			LocalDate: date, Body: request.Body, Author: request.Author,
			PersonIDs: request.PersonIDs,
		})
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusCreated, entry)
}

func (s *Handler) handleDeleteDayEntry(w http.ResponseWriter, r *http.Request) {
	activityStore, ok := s.activityStore(w)
	if !ok {
		return
	}
	id, err := positivePathID(r)
	if err != nil {
		s.writeActivityError(w, err)
		return
	}
	if err := activityStore.DeleteDailyNoteEntryContext(r.Context(), id); err != nil {
		s.writeActivityError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Handler) writeActivityError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrPersonNotFound),
		errors.Is(err, store.ErrDailyNoteEntryNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "not_found", "resource not found")
	case errors.Is(err, store.ErrInvalidActivityRequest),
		errors.Is(err, store.ErrDailyNoteDateRequired),
		errors.Is(err, store.ErrDailyNoteBodyRequired):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "invalid activity request")
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error",
			"dated activity request failed")
	}
}
