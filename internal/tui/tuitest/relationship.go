package tuitest

import (
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
)

// RelationshipCalendar is a calendar with one day at each heat level.
func RelationshipCalendar() *query.RelationshipCalendarResponse {
	return &query.RelationshipCalendarResponse{
		CanonicalID: 7,
		Year:        2026,
		Timezone:    "UTC",
		Days: []query.RelationshipCalendarDay{
			{Date: "2026-01-01", Level: identityindex.HeatNone},
			{Date: "2026-01-02", Total: 1, Level: identityindex.HeatFirstQuartile},
			{Date: "2026-01-03", Total: 2, Level: identityindex.HeatSecondQuartile},
			{Date: "2026-01-04", Total: 3, Level: identityindex.HeatThirdQuartile},
			{Date: "2026-01-05", Total: 4, Level: identityindex.HeatFourthQuartile},
		},
		Current:          identityindex.TemperatureSummary{Temperature: 62},
		PeakTemperature:  87,
		PeakYear:         2018,
		CacheRevision:    "cache-1",
		IdentityRevision: 4,
	}
}
