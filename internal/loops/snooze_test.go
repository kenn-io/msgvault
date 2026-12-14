package loops

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSnoozeUntil(t *testing.T) {
	location := time.FixedZone("UTC+2", 2*60*60)
	now := time.Date(2026, 10, 17, 12, 0, 0, 0, location)
	for _, tc := range []struct {
		input string
		want  time.Time
	}{
		{"48h", now.Add(48 * time.Hour)},
		{"2026-10-18", time.Date(2026, 10, 18, 0, 0, 0, 0, location)},
		{"2026-10-18T12:30:00.123Z", time.Date(2026, 10, 18, 12, 30, 0, 123000000, time.UTC)},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseSnoozeUntil(tc.input, now)
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(got))
		})
	}
	for _, input := range []string{"", "tomorrow", "0s", "-1h", "2026-10-17", "2026-02-30", "2026-10-17T10:00:00Z", "2020-01-01T00:00:00Z"} {
		t.Run("invalid "+input, func(t *testing.T) {
			_, err := ParseSnoozeUntil(input, now)
			require.Error(t, err)
		})
	}
}

func TestParseSnoozeUntilCivilDate(t *testing.T) {
	for _, tc := range []struct {
		zone, date, now, want string
	}{
		// These midnight gaps made nominal midnight resolve before now.
		{"America/Santiago", "2026-09-06", "2026-09-06T03:30:00Z", "2026-09-06T04:00:00Z"},
		{"America/Havana", "2026-03-08", "2026-03-08T04:30:00Z", "2026-03-08T05:00:00Z"},
		// Midnight repeats, and the first occurrence starts the date.
		{"Asia/Jerusalem", "2000-10-06", "2000-10-05T20:30:00Z", "2000-10-05T21:00:00Z"},
		// This entire date was skipped.
		{"Pacific/Apia", "2011-12-30", "2011-12-29T00:00:00Z", ""},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			now, err := time.Parse(time.RFC3339, tc.now)
			require.NoError(t, err)

			got, err := ParseSnoozeUntil(tc.date, now.In(loc))
			if tc.want == "" {
				require.ErrorIs(t, err, errSnoozeDateSkipped)
				assert.EqualError(t, err, "snooze date does not exist in this time zone")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.UTC().Format(time.RFC3339))
			assert.Equal(t, tc.date, got.Format(time.DateOnly))
		})
	}
}
