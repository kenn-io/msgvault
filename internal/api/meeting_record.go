package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/verification"
)

type MeetingRecordStore interface {
	MeetingRecordContext(ctx context.Context, ref meetinglink.Ref) (store.MeetingRecord, error)
}

type MeetingNotesStore interface {
	MeetingNotesContext(ctx context.Context, ref meetinglink.Ref) (store.MeetingRecord, error)
}

func registerMeetingRecordRoute(api huma.API) {
	op := rawAPIV1Operation("getMeetingRecord", http.MethodGet, "/meetings/record", "Read an archived meeting from a note or event")
	op.Tags = []string{"Meetings"}
	op.Parameters = []*huma.Param{{Name: "ref", In: "query", Required: true, Schema: &huma.Schema{Type: huma.TypeString}}}
	op.Responses = apiwire.JSONResponsesFor[store.MeetingRecord](api)
	op.Errors = []int{400, 401, 403, 404, 500, 503}
	apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleMeetingRecord))
}

func parseMeetingLinkRef(value string) (meetinglink.Ref, error) {
	ref, err := meetinglink.Parse(value)
	if err != nil {
		return ref, err
	}
	if ref.MessageID > maxPublicMeetingID {
		return meetinglink.Ref{}, errors.New("invalid meeting reference")
	}
	return ref, nil
}

func (s *Server) writeMeetingLinkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		apiwire.WriteError(w, 404, "meeting_not_found", "Meeting or event occurrence not found; use msg:<id> for notes or copy REF from calendar events.")
	case errors.Is(err, store.ErrMeetingOccurrenceRequired):
		apiwire.WriteError(w, 400, "invalid_argument", err.Error())
	case errors.Is(err, calendarwindow.ErrQueryTooBroad):
		apiwire.WriteError(w, 400, "query_too_broad", err.Error())
	default:
		s.writeMeetingError(w, err)
	}
}

func (s *Server) handleMeetingRecord(w http.ResponseWriter, r *http.Request) {
	ref, err := parseMeetingLinkRef(r.URL.Query().Get("ref"))
	if err != nil {
		apiwire.WriteError(w, 400, "invalid_argument", err.Error())
		return
	}
	backend, ok := s.store.(MeetingRecordStore)
	if !ok {
		apiwire.WriteError(w, 503, "meetings_unavailable", "Meeting links are unavailable")
		return
	}
	var record store.MeetingRecord
	grant := s.requestAuthentication(r).Grant
	if grant != nil && !grant.HasPermission(agentgrant.PermissionCalendarEventRead) {
		if ref.Kind == "evt" {
			apiwire.WriteHTTPError(w, agentReadDenied(agentgrant.PermissionCalendarEventRead))
			return
		}
		notes, ok := s.store.(MeetingNotesStore)
		if !ok {
			apiwire.WriteError(w, 503, "meetings_unavailable", "Meeting links are unavailable")
			return
		}
		record, err = notes.MeetingNotesContext(r.Context(), ref)
	} else {
		record, err = backend.MeetingRecordContext(r.Context(), ref)
	}
	if err != nil {
		s.writeMeetingLinkError(w, err)
		return
	}
	ids := make([]int64, 0, len(record.Links)*2)
	for _, link := range record.Links {
		ids = append(ids, link.MessageID)
		if link.SubjectOriginID != 0 {
			ids = append(ids, link.SubjectOriginID)
		}
	}
	withheld, ok := s.verificationWithheld(w, r, ids)
	if !ok {
		return
	}
	for i := range record.Links {
		link := &record.Links[i]
		if withheld[link.MessageID] || withheld[link.SubjectOriginID] {
			link.Subject = verification.Masked
		}
	}
	apiwire.WriteJSON(w, 200, record)
}
