package api

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/calcontrol"
	"go.kenn.io/msgvault/internal/gcal"
)

// Calendar, Muesli, and person tier types have short names such as Person,
// Result, and Signals. Prefix only those packages' types to preserve existing
// wire names.
func prefixedSchemaName(t reflect.Type, hint string) string {
	original := t
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	name := huma.DefaultSchemaNamer(original, hint)
	if t == reflect.TypeFor[apiwire.HTTPError]() {
		// Keep the published schema name independent of the Go package.
		return "ApiHTTPError"
	}
	switch t.PkgPath() {
	case "go.kenn.io/msgvault/internal/gcal", "go.kenn.io/msgvault/internal/gcal/gcalmodel":
		return "GCal" + name
	case "go.kenn.io/msgvault/internal/calcontrol":
		return "Calendar" + name
	case "go.kenn.io/msgvault/internal/hex", "go.kenn.io/msgvault/internal/hex/evidence":
		return "Hex" + name
	case "go.kenn.io/msgvault/internal/muesli":
		return "Muesli" + name
	case "go.kenn.io/msgvault/internal/personcard":
		if strings.HasPrefix(name, "PersonCard") {
			return name
		}
		return "PersonCard" + name
	case "go.kenn.io/msgvault/internal/persontiers":
		return "PersonTier" + name
	case "go.kenn.io/msgvault/internal/timeline":
		if name == "Timeline" {
			return "TimelineResult"
		}
		return "Timeline" + name
	case "go.kenn.io/msgvault/internal/senderauth":
		return "SenderAuth" + name
	default:
		return name
	}
}

// CalendarController is implemented by the daemon adapter. It must apply both
// configured source policy and the authenticated delegated grant before writes.
type CalendarController interface {
	ControlCalendar(ctx context.Context, request calcontrol.Request, grant *agentgrant.Grant, acquireWrite func(context.Context) (func(), error)) (*calcontrol.Result, error)
}

func registerCalendarControlRoute(api huma.API) {
	op := rawAPIV1Operation("controlCalendar", http.MethodPost, "/calendar/control", "Control a live calendar event or query availability")
	op.Tags = []string{"Calendar"}
	op.RequestBody = apiwire.JSONRequestBodyFor[calcontrol.Request](api)
	op.Responses = apiwire.JSONResponsesFor[calcontrol.Result](api)
	op.Errors = []int{400, 401, 403, 404, 409, 413, 415, 500, 502, 503}
	apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleCalendarControl))
}
func (s *Server) handleCalendarControl(w http.ResponseWriter, r *http.Request) {
	var request calcontrol.Request
	if !decodeCalendarControlRequest(w, r, &request) {
		return
	}
	if err := request.Validate(); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_calendar_request", err.Error())
		return
	}
	controller, ok := s.store.(CalendarController)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "calendar_unavailable", "Calendar control is unavailable")
		return
	}
	result, err := controller.ControlCalendar(r.Context(), request, s.requestAuthentication(r).Grant, s.beginMutation("calendar event change"))
	if err != nil {
		if errors.Is(err, errMutationGateBusy) {
			writeOperationGateBusy(w, r, s.operationGate)
			return
		}
		// A provider write can complete before its deadline or connection
		// fails. Preserve this outcome ahead of generic query retry advice.
		if errors.Is(err, gcal.ErrOutcomeUnknown) {
			apiwire.WriteError(w, http.StatusBadGateway, "calendar_outcome_unknown", "Provider outcome is unknown; reconcile the calendar state before taking further action")
			return
		}
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		var missing *gcal.NotFoundError
		var conflict *gcal.PreconditionFailedError
		switch {
		case errors.Is(err, calcontrol.ErrDenied):
			apiwire.WriteError(w, http.StatusForbidden, "calendar_denied", err.Error())
		case errors.Is(err, calcontrol.ErrInvalid):
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_calendar_request", err.Error())
		case errors.Is(err, calcontrol.ErrInternal):
			apiwire.WriteError(w, http.StatusInternalServerError, "calendar_internal", err.Error())
		case errors.Is(err, calcontrol.ErrPlanChanged):
			apiwire.WriteError(w, http.StatusConflict, "calendar_plan_changed", err.Error())
		case errors.As(err, &missing):
			apiwire.WriteError(w, http.StatusNotFound, "calendar_event_not_found", "Calendar event was not found")
		case errors.As(err, &conflict):
			apiwire.WriteError(w, http.StatusConflict, "calendar_event_conflict", err.Error())
		default:
			apiwire.WriteError(w, http.StatusBadGateway, "calendar_failed", err.Error())
		}
		return
	}
	if result == nil {
		apiwire.WriteError(w, http.StatusBadGateway, "calendar_failed", "Calendar operation returned no result")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, result)
}

func decodeCalendarControlRequest(w http.ResponseWriter, r *http.Request, destination *calcontrol.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != apiwire.JSONMediaType {
		apiwire.WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid calendar request JSON")
		return false
	}
	if len(data) > 1<<20 {
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Calendar request exceeds 1 MiB")
		return false
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Request body must contain one JSON object")
		return false
	}
	// These shared recursive validators also reject nulls and case aliases in
	// nested event fields, which could otherwise conceal a patch or guest change.
	if meetingJSONContainsNull(fields) || meetingJSONHasNoncanonicalField(fields, reflect.TypeOf(destination)) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Calendar fields must be non-null and use canonical casing")
		return false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	if err := json.UnmarshalDecode(decoder, destination, json.RejectUnknownMembers(true)); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid calendar request JSON")
		return false
	}
	if _, err := decoder.ReadValue(); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Request body must contain one JSON object")
		return false
	}
	return true
}
