package cmd_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/cmd/msgvault/cmd"
)

const searchDatesArgsEnv = "MSGVAULT_TEST_SEARCH_DATES_ARGS"

// Each search runs in its own process: the command's flags are package globals
// that outlive a run.
func TestSearchDatesUseDisplayZone(t *testing.T) {
	if args := os.Getenv(searchDatesArgsEnv); args != "" {
		os.Args = append([]string{"msgvault"}, strings.Split(args, "\n")...)
		require.NoError(t, cmd.ExecuteContext(t.Context()))
		return
	}

	const (
		email    = `"id":1,"subject":"Mailrow","message_type":"email","sent_at":"2026-07-01T00:15:00Z"`
		calendar = `"id":2,"subject":"Eventrow","message_type":"calendar_event","sent_at":"2026-07-01T00:00:00Z"`
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch {
		case r.URL.Path == "/api/v1/cli/search" && r.URL.Query().Get("group_by") == "conversation":
			body = `{"results":[],"conversations":[` +
				`{"message":{` + email + `},"newest_at":"2026-07-01T00:15:00Z","message_count":1,"participants":[]},` +
				`{"message":{` + calendar + `},"newest_at":"2026-07-01T00:00:00Z","message_count":1,"participants":[]}]}`
		case r.URL.Path == "/api/v1/cli/search":
			body = `{"results":[{` + email + `},{` + calendar + `}]}`
		case r.URL.Path == "/api/v1/search":
			body = `{"returned":2,"generation":{"id":1,"model":"fake","dimension":4,"fingerprint":"fake:4","state":"active"},` +
				`"results":[{` + email + `},{` + calendar + `}]}`
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(body))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
		"[activity]\ntimezone = \"America/New_York\"\n[remote]\nurl = \""+server.URL+"\"\nallow_insecure = true\n"), 0o600))

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"keyword", nil},
		{"conversations", []string{"--group-by", "conversation"}},
		{"hybrid", []string{"--mode", "hybrid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--home", home, "--no-log-file", "search", "needle"}, tc.args...)
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSearchDatesUseDisplayZone$") //nolint:gosec // test binary and fixed test selector.
			child.Env = append(os.Environ(), searchDatesArgsEnv+"="+strings.Join(args, "\n"))
			output, err := child.CombinedOutput()
			require.NoError(t, err, string(output))

			assert.Regexp(t, `2026-06-30 .*Mailrow`, string(output))
			assert.Regexp(t, `2026-07-01 .*Eventrow`, string(output))
		})
	}
}
