package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestHexSetupBeforeFirstMeeting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hex", "meetings")
	require.NoError(t, probeHexMeetings(t.Context(), path))
	_, err := os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestHexCaptureNextStepNamesMissingScheduleSettings(t *testing.T) {
	for _, tt := range []struct {
		name     string
		source   config.HexSource
		remote   bool
		want     []string
		unwanted []string
	}{
		{"scheduled daemon", config.HexSource{Identifier: "mac", Enabled: true, Schedule: "*/5 * * * *"}, false, []string{"Keep the daemon running for scheduled capture.", "msgvault daemon restart"}, []string{"off", "--watch"}},
		{"scheduled recorder", config.HexSource{Identifier: "mac", Enabled: true, Schedule: "*/5 * * * *"}, true, []string{"msgvault sync-hex mac --watch"}, []string{"off", "restart"}},
		{"default config", config.HexSource{Identifier: "mac"}, false, []string{"Scheduled capture is off.", "enabled = true and a schedule", "msgvault daemon restart"}, []string{"--watch"}},
		{"disabled recorder", config.HexSource{Identifier: "mac", Schedule: "*/5 * * * *"}, true, []string{"Scheduled capture is off.", "Add enabled = true to", "msgvault sync-hex mac --watch"}, []string{"a schedule", "restart"}},
		{"unscheduled daemon", config.HexSource{Identifier: "mac", Enabled: true}, false, []string{"Add a schedule to", "msgvault daemon restart"}, []string{"enabled = true"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := hexCaptureNextStep(tt.source, tt.remote)
			for _, want := range tt.want {
				assert.Contains(t, got, want)
			}
			for _, unwanted := range tt.unwanted {
				assert.NotContains(t, got, unwanted)
			}
		})
	}
}
