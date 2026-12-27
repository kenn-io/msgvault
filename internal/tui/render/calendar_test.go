package render

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/store"
)

func TestWriteCalendarLines(t *testing.T) {
	tests := []struct {
		name     string
		calendar *store.CalendarProjection
		want     string
	}{
		{
			name: "cancelled timed event",
			calendar: &store.CalendarProjection{
				Status: new("cancelled"), AllDay: new(false), TimeZone: new("America/New_York"),
				Start: new("2025-04-01T10:00:00-04:00"), End: new("2025-04-01T10:30:00-04:00"),
			},
			want: "Status:  cancelled\n" +
				"Start:   2025-04-01T10:00:00-04:00\n" +
				"End:     2025-04-01T10:30:00-04:00\n" +
				"Zone:    America/New_York\n",
		},
		{
			name: "three-day all-day event",
			calendar: &store.CalendarProjection{
				Status: new("confirmed"), AllDay: new(true),
				Start: new("2025-04-01"), End: new("2025-04-04"),
			},
			want: "Status:  confirmed\nStart:   2025-04-01 (all day)\nEnd:     2025-04-03 (all day)\n",
		},
		{
			name:     "cancellation with only a status",
			calendar: &store.CalendarProjection{Status: new("cancelled")},
			want:     "Status:  cancelled\n",
		},
		{name: "email"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			WriteCalendarLines(&out, tt.calendar)
			assert.Equal(t, tt.want, out.String())
		})
	}
}
