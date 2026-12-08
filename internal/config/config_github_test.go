package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGitHubConfigSchedule(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.GitHub.Schedule = "0 * * * *"
	require.NoError(t, validateEditableCandidate(cfg))
	cfg.GitHub.Schedule = "not cron"
	require.ErrorContains(t, validateEditableCandidate(cfg), "github.schedule")
}
