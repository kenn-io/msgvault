package vector

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBoostSubjects(t *testing.T) {
	for _, tc := range []struct {
		subject, term string
		want          bool
	}{
		{"明天的会议安排", "会议", true},
		{"Forecast", "a", false}, {"Picnic list", "is", false}, {"Budget report", "budget", true}, {"New budget!", "budget?", true}, {"Annual: plan", "annual plan", true}, {"Plan is annual", "annual plan", false}, {"CAFÉ", "café", true},
	} {
		t.Run(tc.subject, func(t *testing.T) {
			hits := []FusedHit{{MessageID: 1, RRFScore: 1.5}, {MessageID: 2, RRFScore: 1}}
			BoostSubjects(hits, map[int64]string{2: tc.subject}, []string{tc.term}, 2)
			assert.Equal(t, tc.want, hits[0].SubjectBoosted)
			assert.Equal(t, tc.want, hits[0].MessageID == 2)
		})
	}
}
