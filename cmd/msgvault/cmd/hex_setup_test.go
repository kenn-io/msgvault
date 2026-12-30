package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/hex"
)

func TestHexSetupBeforeFirstMeeting(t *testing.T) {
	t.Setenv("HEX_APPLICATION_SUPPORT_DIR", t.TempDir())
	source := config.HexSource{}
	path := source.EffectiveMeetingsDir()
	require.NoError(t, probeHexMeetings(t.Context(), source))
	assert.False(t, hexImportOptions(source).RequireMeetingsDir)

	// Naming even the platform default explicitly makes it required.
	source.MeetingsDir = path
	err := probeHexMeetings(t.Context(), source)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, path)
	_, err = hex.ScanRemote(t.Context(), hexImportOptions(source), nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, recorderWatchFailureReason("hex", err, hexRecordErrors, hex.ErrRemoteTooLarge), path)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, probeHexMeetings(t.Context(), source))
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
