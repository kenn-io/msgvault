package matrix

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"maunium.net/go/mautrix/event"
)

func TestEventTimeIgnoresFarFuture(t *testing.T) {
	for _, tc := range []struct {
		name  string
		at    time.Time
		dated bool
	}{
		{"ordinary", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), true},
		{"early", time.UnixMilli(3000), true},
		{"missing", time.UnixMilli(0), false},
		{"far future", time.Date(40000, 1, 1, 0, 0, 0, 0, time.UTC), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			when, dated := eventTime(&event.Event{Timestamp: tc.at.UnixMilli()})
			assert.Equal(t, tc.dated, dated)
			assert.True(t, when.Equal(tc.at))
		})
	}
}
