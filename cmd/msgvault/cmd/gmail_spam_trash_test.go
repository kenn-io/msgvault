package cmd

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncFullGmailSkipsSpamTrashBeforeAccountRegistration(t *testing.T) {
	resetSyncFullFlagsForTest(t)
	const email = "user@example.com"
	_, state := setupCommandOAuth(t)
	state.cfg.Analytics.AutoBuildCache = false
	state.cfg.Accounts = []config.AccountSchedule{{Email: "user@example.com", SourceType: "gmail", Source: "user@example.com", GmailSkipSpamTrash: true}}
	putCommandToken(t, state, email, []string{oauth.ScopeGmailReadonly})

	// Only Gmail HTTP responses are simulated. The command starts with a
	// token and no registered source in its disposable archive.
	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	var includeSpamTrash []string
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.Method + " " + req.URL.Host + req.URL.Path {
		case "GET gmail.googleapis.com/gmail/v1/users/me/profile":
			body = `{"emailAddress":"user@example.com","historyId":"100"}`
		case "GET gmail.googleapis.com/gmail/v1/users/me/labels":
			body = `{"labels":[]}`
		case "GET gmail.googleapis.com/gmail/v1/users/me/messages":
			includeSpamTrash = append(includeSpamTrash, req.URL.Query().Get("includeSpamTrash"))
			body = `{"messages":[]}`
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	cmd := &cobra.Command{Use: "sync-full [account]", RunE: runSyncFullLocalForTest}
	cmd.SetArgs([]string{email})
	require.NoError(t, cmd.ExecuteContext(withInvocation(t.Context(), state)))
	assert.Equal(t, []string{"false"}, includeSpamTrash)

	s, err := store.Open(state.cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	source, err := s.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeGmail, email)
	require.NoError(t, err)
	assert.Equal(t, "100", source.SyncCursor.String)
}

func TestGmailSkipsSpamTrashResolvesEntriesLikeSchedules(t *testing.T) {
	dir := t.TempDir()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	src, err := s.GetOrCreateSource(sourceTypeGmail, "user@example.com")
	require.NoError(t, err)
	require.NoError(t, s.UpdateSourceDisplayName(src.ID, "Work Mail"))
	_, err = s.GetOrCreateSource(sourceTypeGmail, "other@example.com")
	require.NoError(t, err)
	legacy, err := s.GetOrCreateSource(sourceTypeGmail, "legacy@example.test")
	require.NoError(t, err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE sources SET source_type = '' WHERE id = ?`), legacy.ID)
	require.NoError(t, err)
	legacy, err = s.GetSourceByIDContext(t.Context(), legacy.ID)
	require.NoError(t, err)

	tests := []struct {
		name, entries string
		want          bool
		source        *store.Source
	}{
		{"unconverted identifier in another case", `email = "User@Example.com"` + "\ngmail_skip_spam_trash = true", true, src},
		{"unconverted display name", `email = "work mail"` + "\ngmail_skip_spam_trash = true", true, src},
		{"matching source", `email = "work mail"` + "\nsource_type = \"gmail\"\nsource = \"user@example.com\"\ngmail_skip_spam_trash = true", true, src},
		{"another source", `email = "other@example.com"` + "\nsource_type = \"gmail\"\nsource = \"other@example.com\"\ngmail_skip_spam_trash = true", false, src},
		{"setting off", `email = "user@example.com"` + "\nsource_type = \"gmail\"\nsource = \"user@example.com\"", false, src},
		{"legacy duplicates aggregate", `email = "work mail"` + "\ngmail_skip_spam_trash = true\n[[accounts]]\nemail = \"user@example.com\"", true, src},
		{"bound false overrides legacy", `email = "user@example.com"` + "\nsource_type = \"gmail\"\nsource = \"user@example.com\"\n[[accounts]]\nemail = \"work mail\"\ngmail_skip_spam_trash = true", false, src},
		{"legacy empty source type", `email = "legacy@example.test"` + "\nsource_type = \"gmail\"\nsource = \"legacy@example.test\"\ngmail_skip_spam_trash = true", true, legacy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			configPath := filepath.Join(configDir, "config.toml")
			require.NoError(t, os.WriteFile(configPath, []byte("[[accounts]]\n"+tt.entries+"\n"), 0o600))
			cfg, err := config.Load(configPath, configDir)
			require.NoError(t, err)

			got, err := gmailSkipsSpamTrash(t.Context(), cfg, s, tt.source)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
