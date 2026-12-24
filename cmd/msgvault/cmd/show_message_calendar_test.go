package cmd

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func TestShowMessageCalendar(t *testing.T) {
	msg := func(calendar *store.CalendarProjection) *query.MessageDetail {
		return &query.MessageDetail{ID: 42, Subject: "Budget review", SentAt: time.Date(2025, 4, 1, 14, 0, 0, 0, time.UTC), Calendar: calendar}
	}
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
			want: "Date:    Tue, 01 Apr 2025 14:00:00 UTC\n" +
				"Status:  cancelled\n" +
				"Start:   Tue, 01 Apr 2025 10:00:00 -0400\n" +
				"End:     Tue, 01 Apr 2025 10:30:00 -0400\n" +
				"Zone:    America/New_York\n" +
				"Size:    ",
		},
		{
			name: "three-day all-day event",
			calendar: &store.CalendarProjection{
				Status: new("confirmed"), AllDay: new(true),
				Start: new("2025-04-01"), End: new("2025-04-04"),
			},
			want: "Status:  confirmed\nStart:   2025-04-01 (all day)\nEnd:     2025-04-03 (all day)\nSize:    ",
		},
		{
			name:     "cancellation with only a status",
			calendar: &store.CalendarProjection{Status: new("cancelled")},
			want:     "Date:    Tue, 01 Apr 2025 14:00:00 UTC\nStatus:  cancelled\nSize:    ",
		},
		{
			name: "email",
			want: "Date:    Tue, 01 Apr 2025 14:00:00 UTC\nSize:    ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var text, encoded bytes.Buffer
			require.NoError(outputMessageText(&text, msg(tt.calendar)))
			assert.Contains(text.String(), tt.want)

			require.NoError(outputMessageJSON(&encoded, msg(tt.calendar)))
			var got struct {
				Calendar *store.CalendarProjection `json:"calendar"`
			}
			require.NoError(json.Unmarshal(encoded.Bytes(), &got))
			assert.Equal(tt.calendar, got.Calendar)
			if tt.calendar == nil {
				assert.NotContains(encoded.String(), `"calendar"`)
			}
		})
	}
}
