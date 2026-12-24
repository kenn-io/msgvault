package query

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/identityindex"
)

var (
	ErrRelationshipPersonNotFound  = errors.New("relationship person not found")
	ErrInvalidRelationshipYear     = errors.New("invalid relationship year")
	ErrInvalidRelationshipTimezone = errors.New("invalid relationship timezone")
)

const RelationshipScoringTimezone = "UTC"

// RelationshipCalendarAnalyzer is a dedicated cache-only capability. Live
// transactional query engines do not implement it and must not become an
// unbounded fallback.
type RelationshipCalendarAnalyzer interface {
	RelationshipCalendar(ctx context.Context, request RelationshipCalendarRequest) (*RelationshipCalendarResponse, error)
}

type RelationshipCanonicalResolver interface {
	ResolveCanonicalParticipant(ctx context.Context, participantID int64) (int64, error)
}

type RelationshipCalendarRequest struct {
	CanonicalID int64
	Year        int
	Timezone    string
}

type RelationshipCalendarDay struct {
	Date         string                  `json:"date"`
	Sent         int64                   `json:"sent"`
	Received     int64                   `json:"received"`
	Email        int64                   `json:"email"`
	Chat         int64                   `json:"chat"`
	Meetings     int64                   `json:"meetings"`
	Total        int64                   `json:"total"`
	ModalityMask uint8                   `json:"modality_mask"`
	Level        identityindex.HeatLevel `json:"level" enum:"NONE,FIRST_QUARTILE,SECOND_QUARTILE,THIRD_QUARTILE,FOURTH_QUARTILE"`
}

type RelationshipCalendarResponse struct {
	CanonicalID      int64                                    `json:"canonical_id"`
	Year             int                                      `json:"year"`
	Timezone         string                                   `json:"timezone"`
	Days             []RelationshipCalendarDay                `json:"days"`
	Current          identityindex.TemperatureSummary         `json:"current"`
	Annual           []identityindex.AnnualTemperatureSummary `json:"annual"`
	PeakTemperature  int                                      `json:"peak_temperature"`
	PeakYear         int                                      `json:"peak_year"`
	ScoringTimezone  string                                   `json:"scoring_timezone"`
	ScoreVersion     int                                      `json:"score_version"`
	EffectiveDate    string                                   `json:"effective_date"`
	CacheRevision    string                                   `json:"cache_revision"`
	IdentityRevision int64                                    `json:"identity_revision"`
}

func (r RelationshipCalendarRequest) TimezoneOrUTC() string {
	if r.Timezone == "" {
		return RelationshipScoringTimezone
	}
	return r.Timezone
}
