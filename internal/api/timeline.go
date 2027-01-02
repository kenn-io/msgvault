package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/timeline"
)

type timelineSourceProvider interface {
	TimelineSources() (timeline.Sources, error)
}

// TimelineAmbiguityResponse lets a caller choose a person without guessing.
type TimelineAmbiguityResponse struct {
	apiwire.ErrorResponse

	Candidates []timeline.Candidate `json:"candidates"`
}

func registerTimelineRoute(api huma.API) {
	op := rawAPIV1Operation("getTimeline", http.MethodGet, "/timeline", "Read bounded activity by day, person, or anchor")
	op.Tags = []string{"Timeline"}
	op.Parameters = timelineParameters()
	op.Responses = apiwire.JSONResponsesFor[timeline.Timeline](api)
	op.Responses["200"].Content["text/markdown"] = &huma.MediaType{Schema: &huma.Schema{Type: huma.TypeString}}
	op.Errors = []int{400, 401, 403, 409, 500, 503}
	apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
	op.Responses["409"].Content = apiwire.JSONResponsesFor[TimelineAmbiguityResponse](api)["200"].Content
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleTimeline))
}

func timelineParameters() []*huma.Param {
	return []*huma.Param{
		apiwire.QueryStringParam("mode", "View: day, relationship, or anchor; inferred from with or around when omitted", false),
		apiwire.QueryStringParam("date", "One local date (YYYY-MM-DD)", false),
		apiwire.QueryStringParam("from", "First local date, inclusive; requires to", false),
		apiwire.QueryStringParam("to", "Last local date, inclusive; requires from", false),
		apiwire.QueryIntegerParam("days", "Days ending today (1-31); defaults to two without other date bounds"),
		apiwire.QueryStringParam("with", "Person, participant, email, or exact display name reference", false),
		apiwire.QueryStringParam("around", "Message, conversation, event, date, or RFC3339 datetime reference", false),
		apiwire.QueryIntegerParam("before", "Anchor neighbors before the target (0-50); default five"),
		apiwire.QueryIntegerParam("after", "Anchor neighbors after the target (0-50); default five"),
		apiwire.QueryStringParam("format", "Response encoding: json (default) or markdown", false),
	}
}

func parseTimelineRequest(rawQuery string) (timeline.Request, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return timeline.Request{}, timeline.ErrInvalidRequest
	}
	for _, p := range timelineParameters() {
		if len(q[p.Name]) > 1 {
			return timeline.Request{}, timeline.ErrInvalidRequest
		}
	}
	req := timeline.Request{
		Mode:      timeline.Mode(q.Get("mode")),
		Date:      q.Get("date"),
		From:      q.Get("from"),
		To:        q.Get("to"),
		With:      q.Get("with"),
		Around:    q.Get("around"),
		Format:    q.Get("format"),
		BeforeSet: q.Has("before"),
		AfterSet:  q.Has("after"),
	}
	if req.Format == "" {
		req.Format = "json"
	}
	if req.Format != "json" && req.Format != "markdown" {
		return req, timeline.ErrInvalidRequest
	}
	for name, dst := range map[string]*int{"days": &req.Days, "before": &req.Before, "after": &req.After} {
		if !q.Has(name) {
			continue
		}
		*dst, err = strconv.Atoi(q.Get(name))
		if err != nil {
			return req, timeline.ErrInvalidRequest
		}
		if name == "days" && *dst == 0 {
			return req, timeline.ErrInvalidRequest
		}
	}
	return req, nil
}

func (s *Server) timelineSources() (timeline.Sources, error) {
	if provider, ok := s.store.(timelineSourceProvider); ok {
		return provider.TimelineSources()
	}
	if st, ok := s.store.(*store.Store); ok {
		return timeline.NewStoreSources(st, s.cfg)
	}
	return timeline.Sources{}, errors.New("timeline readers unavailable")
}

func (s *Server) handleTimeline(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	req, err := parseTimelineRequest(r.URL.RawQuery)
	if err != nil {
		s.writeTimelineError(w, err)
		return
	}
	grant := s.requestAuthentication(r).Grant
	if grant == nil {
		req.Scope = timeline.Scope{Owner: true, AllowCalendar: true}
	} else {
		if req.With != "" || req.Mode == timeline.ModeRelationship {
			apiwire.WriteHTTPError(w, agentReadDenied(agentgrant.PermissionMessageRead))
			return
		}
		ids := agentReadSourceIDs(r)
		admitted := false
		for _, id := range ids {
			admitted = admitted || id > 0
		}
		if !admitted {
			apiwire.WriteHTTPError(w, agentReadDenied(agentgrant.PermissionMessageRead))
			return
		}
		ctx = sourcescope.WithSourceIDs(ctx, ids)
		req.Scope = timeline.Scope{
			Owner:         false,
			AllowCalendar: grant.HasPermission(agentgrant.PermissionCalendarEventRead),
			OpenTools:     timelineOpenTools(*grant),
		}
	}
	src, err := s.timelineSources()
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "timeline_unavailable", "Timeline readers are unavailable")
		return
	}
	src.Clock = s.clockNow
	src.Agenda = s.personAgendaOperations
	var evidence *gatedLoopEvidence
	if src.Store != nil {
		evidence = &gatedLoopEvidence{Store: src.Store, readOnly: true}
		src.Loops = evidence
		src.LoopCache = &s.loopCache
	}
	if s.withholdsVerification(r) {
		src.MaskMessages = s.classifyVerification
		src.MaskCalendarOccurrences = s.maskCalendarOccurrencesContext
	}
	result, err := timeline.Build(ctx, src, req)
	if err != nil {
		if evidence != nil && evidence.missed {
			s.startLoopEvidence(src.Store, 0)
		}
		if errors.Is(err, timeline.ErrActivityRebuildRequired) {
			s.queueActivityRebuild()
		}
		s.writeTimelineError(w, err)
		return
	}
	if result.ActivityPending {
		s.queueActivityRebuild()
	}
	var data []byte
	contentType := "application/json; charset=utf-8"
	if req.Format == "markdown" {
		data = []byte(timeline.Markdown(result))
		contentType = "text/markdown; charset=utf-8"
	} else {
		data, err = jsonv2.Marshal(result, jsonv2.Deterministic(true), jsonv2.FormatNilSliceAsNull(false), jsontext.AllowInvalidUTF8(true))
		if err != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to encode timeline")
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- Encoded JSON or Markdown is served as non-HTML with nosniff.
	_, _ = w.Write(data)
	if result.LoopsIncomplete || result.LoopsUnchecked || (evidence != nil && evidence.missed) {
		var personID int64
		if result.Person != nil {
			personID = result.Person.PersonID
		}
		s.startLoopEvidence(src.Store, personID)
	}
}

// ActivityProjectionJob is the scheduler job that builds the activity index.
const ActivityProjectionJob = "activity-projection"

// queueActivityRebuild starts the rebuild a read is waiting on.
func (s *Server) queueActivityRebuild() {
	if s.scheduler != nil {
		if _, startErr := s.scheduler.StartJob(ActivityProjectionJob, false); startErr != nil {
			s.logger.Warn("could not queue activity rebuild", "error", startErr)
		}
	}
}

func timelineOpenTools(grant agentgrant.Grant) []string {
	tools := []string{}
	if grant.HasPermission(agentgrant.PermissionMessageRead) {
		tools = append(tools, "get_message")
		if grant.HasPermission(agentgrant.PermissionCalendarEventRead) {
			tools = append(tools, "get_meeting_record")
		}
	}
	if grant.HasPermission(agentgrant.PermissionSearchRead) {
		tools = append(tools, "list_messages")
	}
	return tools
}

func (s *Server) writeTimelineError(w http.ResponseWriter, err error) {
	if ambiguous, ok := errors.AsType[*timeline.ErrAmbiguousReference](err); ok {
		detail := apiwire.ErrorResponse{Error: "ambiguous_reference", Message: "Choose a person from candidates"}
		apiwire.WriteJSON(w, http.StatusConflict, TimelineAmbiguityResponse{ErrorResponse: detail, Candidates: ambiguous.Candidates})
		return
	}
	switch {
	case errors.Is(err, timeline.ErrVerificationUnavailable):
		apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Message content classification is unavailable"))
	case errors.Is(err, timeline.ErrActivityRebuildRequired):
		apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusServiceUnavailable, "activity_rebuild_required", err.Error()))
	case errors.Is(err, timeline.ErrForbidden):
		apiwire.WriteHTTPError(w, agentReadDenied(agentgrant.PermissionCalendarEventRead))
	case errors.Is(err, store.ErrMeetingOccurrenceRequired):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", store.ErrMeetingOccurrenceRequired.Error())
	case errors.Is(err, calendarwindow.ErrQueryTooBroad):
		apiwire.WriteError(w, http.StatusBadRequest, "query_too_broad", err.Error())
	case errors.Is(err, timeline.ErrInvalidRequest),
		errors.Is(err, timeline.ErrWindowTooLarge),
		errors.Is(err, timeline.ErrUnknownReference),
		errors.Is(err, store.ErrInvalidActivityRequest):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to build timeline")
	}
}
