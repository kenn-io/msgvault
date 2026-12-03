package cmd

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// Re-running add-beeper (for example to install a new token) must keep names
// the user set, while sources that are new or still carry add-beeper's own
// default get the account's current default name.
func TestAddBeeperKeepsCustomDisplayNamesOnReregistration(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv(clirun.EnvBeeperToken, "synthetic-beeper-token")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body string
		switch r.URL.Path {
		case "/v1/accounts":
			body = `[
				{"accountID":"slack-work","network":"Slack","user":{"id":"@slack_work:beeper.local"}},
				{"accountID":"slack-club","network":"Slack","user":{"id":"@slack_club:beeper.local"}},
				{"accountID":"discord-main","network":"Discord","user":{"id":"@discord_main:beeper.local"}},
				{"accountID":"signal","network":"Signal","user":{"id":"@signal:beeper.local"}}
			]`
		case "/v1/chats/search":
			body = `{"items":[],"hasMore":false}`
		default:
			http.NotFound(w, r)
			return
		}
		_, err := w.Write([]byte(body))
		assert.NoError(err)
	}))
	defer server.Close()

	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Beeper.URL = server.URL
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	existing := map[string]string{
		"slack-work":   "Work Slack",
		"slack-club":   "Beeper Slack",
		"discord-main": "Beeper discord-main",
	}
	for identifier, name := range existing {
		source, err := st.GetOrCreateSource(sourceTypeBeeper, identifier)
		require.NoError(err)
		require.NoError(st.UpdateSourceDisplayName(source.ID, name))
	}
	require.NoError(st.Close())

	t.Cleanup(func() { noDefaultIdentityAddBeeper = false })
	cmd := newAddBeeperCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--no-default-identity"})
	require.NoError(cmd.Execute(), output.String())

	assert.Contains(output.String(), "Added slack-work (Work Slack; kept existing display name)")
	assert.Contains(output.String(), "Added slack-club (Beeper Slack)")
	assert.Contains(output.String(), "Beeper Desktop added: 4 account(s).")

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	defer func() { assert.NoError(st.Close()) }()
	want := map[string]string{
		"slack-work":   "Work Slack",
		"slack-club":   "Beeper Slack",
		"discord-main": "Beeper Discord",
		"signal":       "Beeper Signal",
	}
	for identifier, name := range want {
		source, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeBeeper, identifier)
		require.NoError(err, identifier)
		assert.Equal(name, source.DisplayName.String, identifier)
	}
}
