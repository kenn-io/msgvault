package calendarwindow

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUniqueMeetingOccurrencesOrder(t *testing.T) {
	start := time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)
	items := []CalendarOccurrence{{Ref: "evt:10", MessageID: 10, Start: start}, {Ref: "evt:9", MessageID: 9, Start: start}, {Ref: "evt:11", MessageID: 11, Start: start.Add(-time.Hour)}, {Ref: "evt:9", MessageID: 9, Start: start}, {Ref: "evt:1", MessageID: 1}}
	got := Unique(items)
	require.Len(t, got, 4)
	assert.Equal(t, []string{"evt:1", "evt:11", "evt:9", "evt:10"}, []string{got[0].Ref, got[1].Ref, got[2].Ref, got[3].Ref})
}
