package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/api"
)

func TestFailingSourceStatusLines(t *testing.T) {
	since := time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)
	lines := failingSourceStatusLines(&api.HealthResponse{
		Status: api.HealthStatusDegraded,
		FailingSources: []api.FailingSourceHealth{{
			SourceType: "beeper", Identifier: "acct-1", ConsecutiveFailures: 180,
			FailingSince: since, LastError: "unauthorized (401): mint a new token",
		}},
	})
	assert.Equal(t, []string{
		"  failing: beeper acct-1, 180 failed syncs in a row since " + since.Local().Format(time.DateTime),
		"           unauthorized (401): mint a new token",
	}, lines)

	assert.Equal(t, []string{"  sync:    sources are failing; details need the daemon API key"},
		failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusDegraded}))
	assert.Empty(t, failingSourceStatusLines(&api.HealthResponse{Status: api.HealthStatusOK}))
}
