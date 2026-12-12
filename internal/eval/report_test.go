package eval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestLatencyTracker_Summary(t *testing.T) {
	assert := assert.New(t)
	var l LatencyTracker
	// Odd count -> median is the middle sample.
	for _, ms := range []int{30, 10, 20} {
		l.Add(time.Duration(ms) * time.Millisecond)
	}
	s := l.Summary()
	assert.Equal(3, s.Queries)
	assert.InDelta(20.0, s.MedianMS, 1e-6)
	assert.InDelta(60.0, s.TotalMS, 1e-6)
	// Nearest-rank p95 on 3 samples is the slowest one.
	assert.InDelta(30.0, s.P95MS, 1e-6)
}

func TestLatencyTracker_EvenCountMedian(t *testing.T) {
	assert := assert.New(t)
	var l LatencyTracker
	for _, ms := range []int{40, 10, 30, 20} {
		l.Add(time.Duration(ms) * time.Millisecond)
	}
	s := l.Summary()
	assert.Equal(4, s.Queries)
	assert.InDelta(25.0, s.MedianMS, 1e-6) // (20+30)/2
	assert.InDelta(100.0, s.TotalMS, 1e-6)
	assert.InDelta(40.0, s.P95MS, 1e-6)
}

func TestLatencyTracker_Empty(t *testing.T) {
	var l LatencyTracker
	assert.Equal(t, Latency{}, l.Summary())
}

func TestLatencyTracker_P95NearestRank(t *testing.T) {
	var l LatencyTracker
	// 100 samples, 1..100 ms: nearest-rank p95 is the 95th slowest.
	for i := 1; i <= 100; i++ {
		l.Add(time.Duration(i) * time.Millisecond)
	}
	s := l.Summary()
	assert.InDelta(t, 95.0, s.P95MS, 1e-6)
	assert.InDelta(t, 50.5, s.MedianMS, 1e-6)
}

// TestFormatIDList pins the cap: enough ids to recognise the pattern, then a
// count, so a diagnostic naming hundreds of unmatched qids stays readable.
func TestFormatIDList(t *testing.T) {
	assert := assert.New(t)
	assert.Empty(FormatIDList(nil, 3))
	assert.Equal("q1", FormatIDList([]string{"q1"}, 3))
	assert.Equal("q1, q2, q3", FormatIDList([]string{"q1", "q2", "q3"}, 3))
	assert.Equal("q1, q2, q3, and 2 more", FormatIDList([]string{"q1", "q2", "q3", "q4", "q5"}, 3))
	// A non-positive cap is not a cap; list everything rather than nothing.
	assert.Equal("q1, q2", FormatIDList([]string{"q1", "q2"}, 0))
}
