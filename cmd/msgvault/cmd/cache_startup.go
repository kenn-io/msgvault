package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/daemonanalytics"
)

const daemonStartupCacheBuildEnv = "MSGVAULT_DAEMON_STARTUP_CACHE_BUILD"

func startupCacheBuildIntentFromEnv() (daemonanalytics.Intent, error) {
	intent := daemonanalytics.Intent(os.Getenv(daemonStartupCacheBuildEnv))
	switch intent {
	case daemonanalytics.IntentNone,
		daemonanalytics.IntentDefault,
		daemonanalytics.IntentFull:
		return intent, nil
	default:
		return daemonanalytics.IntentNone,
			fmt.Errorf("invalid daemon startup cache build intent %q", intent)
	}
}

func withStartupCacheBuildIntent(base []string, intent daemonanalytics.Intent) []string {
	prefix := daemonStartupCacheBuildEnv + "="
	out := make([]string, 0, len(base)+1)
	replaced := false
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			if !replaced && intent != daemonanalytics.IntentNone {
				out = append(out, prefix+string(intent))
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced && intent != daemonanalytics.IntentNone {
		out = append(out, prefix+string(intent))
	}
	return out
}

func startupCacheBuildOutcomeFromRuntime(rt *DaemonRuntime) daemonanalytics.Outcome {
	if rt == nil || rt.Record.Metadata == nil {
		return daemonanalytics.OutcomeNone
	}
	return daemonanalytics.Outcome(rt.Record.Metadata[runtimeStartupCacheBuildOutcome])
}

// durableStartupCacheBuildOutcomePath identifies the one-shot result for an
// exact daemon process. A fatal required-DuckDB failure shuts the daemon down,
// so its normal runtime record can disappear before the parent polls again.
func durableStartupCacheBuildOutcomePath(dataDir string, rec daemon.RuntimeRecord) string {
	return filepath.Join(dataDir, fmt.Sprintf(
		".daemon.%d.%d.startup-cache-outcome",
		rec.PID, rec.StartedAt.UnixNano(),
	))
}

func writeDurableStartupCacheBuildOutcome(
	dataDir string,
	rec daemon.RuntimeRecord,
	outcome daemonanalytics.Outcome,
) error {
	path := durableStartupCacheBuildOutcomePath(dataDir, rec)
	if err := atomicfile.WriteFile(path, []byte(string(outcome)+"\n")); err != nil {
		return fmt.Errorf("publish startup cache outcome: %w", err)
	}
	return nil
}

func consumeDurableStartupCacheBuildOutcome(
	dataDir string,
	rec daemon.RuntimeRecord,
) (daemonanalytics.Outcome, bool, error) {
	path := durableStartupCacheBuildOutcomePath(dataDir, rec)
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return daemonanalytics.OutcomeNone, false, nil
	}
	if err != nil {
		return daemonanalytics.OutcomeNone, false,
			fmt.Errorf("read startup cache outcome: %w", err)
	}
	outcome := daemonanalytics.Outcome(strings.TrimSpace(string(body)))
	if outcome != daemonanalytics.OutcomeFatal {
		return daemonanalytics.OutcomeNone, false,
			fmt.Errorf("invalid durable startup cache outcome %q", outcome)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return daemonanalytics.OutcomeNone, false,
			fmt.Errorf("consume startup cache outcome: %w", err)
	}
	return outcome, true, nil
}
