package relationship

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func TestPeopleRelationshipYearBoundsUseRequestTimezone(t *testing.T) {
	now := time.Date(2026, time.December, 31, 10, 30, 0, 0, time.UTC)
	kiritimati, err := time.LoadLocation("Pacific/Kiritimati")
	require.NoError(t, err)
	for _, tt := range []struct {
		name          string
		location      *time.Location
		wantFirstYear int
		wantYear      int
	}{
		{name: "opaque UTC plus 14", location: time.FixedZone("Local", 14*60*60), wantFirstYear: 2020, wantYear: 2026},
		{name: "named UTC plus 14", location: kiritimati, wantFirstYear: 2021, wantYear: 2027},
	} {
		t.Run(tt.name, func(t *testing.T) {
			model := Model{}
			_, location := Zone(tt.location, "")
			model.InitializeYears(&query.PersonSummary{
				FirstAt: time.Date(2020, time.December, 31, 12, 0, 0, 0, time.UTC),
			}, now, location)
			assert.Equal(t, tt.wantFirstYear, model.FirstYear)
			assert.Equal(t, tt.wantYear, model.Year)
		})
	}
}
