package clitest

import (
	"os"
	"testing"

	"go.kenn.io/kit/telemetry/posthog"
)

// SetTelemetryEnv sets the telemetry preference for a test and clears ambient opt-outs.
func SetTelemetryEnv(t *testing.T, value string) error {
	t.Helper()
	for _, name := range []string{"CI", "DO_NOT_TRACK"} {
		t.Setenv(name, os.Getenv(name))
		if err := os.Unsetenv(name); err != nil {
			return err
		}
	}
	t.Setenv(posthog.PrefixedEnabledEnv("MSGVAULT"), "")
	t.Setenv(posthog.GenericEnabledEnv, value)
	return nil
}
