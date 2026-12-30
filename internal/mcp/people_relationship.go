package mcp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

type getPersonRelationshipResponse struct {
	store.SenderCeilingReadout

	ParticipantID   int64                                    `json:"participant_id"`
	CanonicalID     int64                                    `json:"canonical_id"`
	DisplayLabel    string                                   `json:"display_label"`
	Current         identityindex.TemperatureSummary         `json:"current"`
	Annual          []identityindex.AnnualTemperatureSummary `json:"annual"`
	PeakTemperature int                                      `json:"peak_temperature"`
	PeakYear        int                                      `json:"peak_year"`
	// The scoring fields and identity_revision are omitted for a contact with
	// no sent or received messages, which has no relationship score.
	ScoringTimezone  string                          `json:"scoring_timezone,omitempty"`
	ScoreVersion     int                             `json:"score_version,omitzero"`
	EffectiveDate    string                          `json:"effective_date,omitempty"`
	CacheRevision    string                          `json:"cache_revision"`
	IdentityRevision *int64                          `json:"identity_revision,omitzero"`
	Year             *int                            `json:"year,omitzero"`
	Timezone         string                          `json:"timezone,omitempty"`
	Days             []query.RelationshipCalendarDay `json:"days,omitempty"`
}

func getPersonRelationshipDefinition(_ *handlers) toolDefinition {
	definition := readDefinition(
		ToolGetPersonRelationship,
		"Read graph-relative relationship temperature and optional daily activity for any observed contact. Temperature is inferred from archived interaction patterns; it is not emotional truth, consent, or authorization to contact the person.",
		closedObject(map[string]*jsonschema.Schema{
			contract.ArgParticipantID: safeIDSchema("Observed participant ID or canonical contact ID"),
			"year": boundedIntegerSchema(
				"Optional local calendar year; when omitted, daily rows are not returned", 1970, contract.MaxJSONSafeInteger,
			),
			"timezone": stringSchema("IANA timezone for calendar-day boundaries; defaults to UTC"),
		}, contract.ArgParticipantID),
		outputSchemaFor[getPersonRelationshipResponse](),
		func(h *handlers, ctx context.Context, req contract.Request) (*contract.Result, error) {
			return h.getPersonRelationship(ctx, req)
		},
	)
	definition.availability = peopleAvailable
	return definition
}

func (h *handlers) getPersonRelationship(
	ctx context.Context, req contract.Request,
) (*contract.Result, error) {
	args := req.GetArguments()
	participantID, err := requiredPeopleID(args, contract.ArgParticipantID)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	timezone, _ := args["timezone"].(string)
	if timezone == "" {
		timezone = "UTC"
	}
	location, err := time.LoadLocation(timezone)
	if err != nil {
		return contract.ErrorResult(fmt.Sprintf("timezone must be a valid IANA timezone: %v", err)), nil
	}
	year, hasYear, err := optionalPeopleID(args, "year")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if !hasYear {
		year = int64(time.Now().In(location).Year())
	}
	if year < 1970 || year > int64(time.Now().In(location).Year()) {
		return contract.ErrorResult("year must be between 1970 and the current local year"), nil
	}

	contact, err := h.peopleBackend.GetContact(ctx, participantID)
	if err != nil {
		if errors.Is(err, peoplebrowser.ErrContactNotFound) {
			return contract.ErrorResult("observed contact was not found"), nil
		}
		return nil, contract.NewInternalError("get person relationship contact", err)
	}
	if contact == nil {
		return nil, contract.NewInternalError("get person relationship contact", errors.New("empty response"))
	}
	if contact.ActivityCount == 0 {
		response := getPersonRelationshipResponse{
			SenderCeilingReadout: contact.SenderCeilingReadout,
			ParticipantID:        participantID, CanonicalID: contact.CanonicalID(),
			DisplayLabel: contact.DisplayLabel,
			Annual:       []identityindex.AnnualTemperatureSummary{}, CacheRevision: contact.CacheRevision,
		}
		if hasYear {
			response.Year, response.Timezone = new(int(year)), timezone
		}
		return contract.JSONResult(response)
	}
	calendar, err := h.peopleBackend.RelationshipCalendar(ctx, peoplebrowser.CalendarRequest{
		ParticipantID: participantID,
		Year:          int(year),
		Timezone:      timezone,
	})
	if err != nil {
		return nil, contract.NewInternalError("get person relationship", err)
	}
	if calendar == nil {
		return nil, contract.NewInternalError("get person relationship", errors.New("empty response"))
	}
	annual := calendar.Annual
	if annual == nil {
		annual = []identityindex.AnnualTemperatureSummary{}
	}
	response := getPersonRelationshipResponse{
		SenderCeilingReadout: contact.SenderCeilingReadout,
		ParticipantID:        participantID, CanonicalID: calendar.CanonicalID,
		DisplayLabel: contact.DisplayLabel, Current: calendar.Current, Annual: annual,
		PeakTemperature: calendar.PeakTemperature, PeakYear: calendar.PeakYear,
		ScoringTimezone: calendar.ScoringTimezone, ScoreVersion: calendar.ScoreVersion,
		EffectiveDate: calendar.EffectiveDate, CacheRevision: calendar.CacheRevision,
		IdentityRevision: new(calendar.IdentityRevision),
	}
	if hasYear {
		selectedYear := int(year)
		response.Year = &selectedYear
		response.Timezone = calendar.Timezone
		response.Days = calendar.Days
		if response.Days == nil {
			response.Days = []query.RelationshipCalendarDay{}
		}
	}
	return contract.JSONResult(response)
}
