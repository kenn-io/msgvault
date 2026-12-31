// Package lockcheck prepares a test that runs a go2tla lock check.
package lockcheck

import (
	"os"
	"testing"
)

// Package variables are set before TestMain, which in several packages
// replaces the home directory and clears CI.
var (
	inheritedCI   = os.Getenv("CI")
	inheritedHome = map[string]string{
		"HOME":        os.Getenv("HOME"),
		"USERPROFILE": os.Getenv("USERPROFILE"),
	}
)

// Prepare gives the check the caller's home directory, which holds the Go
// caches and the downloaded checker. It also makes a missing checker fail the
// test in CI. A check reads source code and does not run it, so no msgvault
// code sees this home.
func Prepare(t *testing.T) {
	t.Helper()
	for key, value := range inheritedHome {
		if value != "" {
			t.Setenv(key, value)
		}
	}
	if inheritedCI != "" {
		t.Setenv("GO2TLA_REQUIRE_EVERYSTATE", "1")
	}
}
