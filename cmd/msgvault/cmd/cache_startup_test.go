package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/daemonanalytics"
)

func TestStartupCacheBuildIntentFromEnv(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, string(daemonanalytics.IntentFull))

	intent, err := startupCacheBuildIntentFromEnv()

	require.NoError(t, err)
	assert.Equal(t, daemonanalytics.IntentFull, intent)
}

func TestStartupCacheBuildIntentFromEnvRejectsUnknownValue(t *testing.T) {
	t.Setenv(daemonStartupCacheBuildEnv, "surprise")

	_, err := startupCacheBuildIntentFromEnv()

	require.ErrorContains(t, err, "invalid daemon startup cache build intent")
}

func TestWithStartupCacheBuildIntentReplacesStaleValue(t *testing.T) {
	base := []string{"KEEP=1", daemonStartupCacheBuildEnv + "=default", "TAIL=2"}

	got := withStartupCacheBuildIntent(base, daemonanalytics.IntentFull)

	assert.Equal(t, []string{
		"KEEP=1",
		daemonStartupCacheBuildEnv + "=full",
		"TAIL=2",
	}, got)
}

func TestStartupCacheBuildOutcomeFromRuntime(t *testing.T) {
	rt := &DaemonRuntime{Record: daemon.RuntimeRecord{Metadata: map[string]string{
		runtimeStartupCacheBuildOutcome: string(daemonanalytics.OutcomeFailed),
	}}}

	assert.Equal(t, daemonanalytics.OutcomeFailed, startupCacheBuildOutcomeFromRuntime(rt))
	assert.Equal(t, daemonanalytics.OutcomeNone, startupCacheBuildOutcomeFromRuntime(nil))
}
