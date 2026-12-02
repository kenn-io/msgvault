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
	for _, tc := range []struct {
		name    string
		account config.AccountSchedule
	}{
		{"bound", config.AccountSchedule{Email: "user@example.com", SourceType: "gmail", Source: "user@example.com", GmailSkipSpamTrash: true}},
		{"unconverted", config.AccountSchedule{Email: "user@example.com", GmailSkipSpamTrash: true}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkSyncFullGmailSkipSpamTrash(t, tc.account) })
	}
}

func checkSyncFullGmailSkipSpamTrash(t *testing.T, account config.AccountSchedule) {
	t.Helper()
	resetSyncFullFlagsForTest(t)
	const email = "user@example.com"
	_, state := setupCommandOAuth(t)
	state.cfg.Analytics.AutoBuildCache = false
	state.cfg.Accounts = []config.AccountSchedule{account}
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

func TestGmailSkipsSpamTrashWhenConversionCannotWrite(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	src, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), src.ID, "Personal mail"))
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"Personal mail\"\ngmail_skip_spam_trash = true\n"), 0600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dir, 0500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	require.Error(t, bindAccountSchedules(t.Context(), st, cfg))
	manualConfig, err := config.Load(path, "")
	require.NoError(t, err)
	skip, err := gmailSkipsSpamTrash(t.Context(), manualConfig, st, src)
	require.NoError(t, err)
	assert.True(t, skip)
}

func TestGmailSkipsSpamTrashResolvesEntriesLikeSchedules(t *testing.T) {
	dir := t.TempDir()
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	src, err := s.GetOrCreateSource(sourceTypeGmail, "user@example.com")
	require.NoError(t, err)
	require.NoError(t, s.UpdateSourceDisplayName(src.ID, "Work Mail"))
	_, err = s.GetOrCreateSource(sourceTypeGmail, "other@example.com")
	require.NoError(t, err)

	tests := []struct {
		name, entries string
		want          bool
	}{
		{"matching source", `email = "work mail"` + "\nsource_type = \"gmail\"\nsource = \"user@example.com\"\ngmail_skip_spam_trash = true", true},
		{"another source", `email = "other@example.com"` + "\nsource_type = \"gmail\"\nsource = \"other@example.com\"\ngmail_skip_spam_trash = true", false},
		{"setting off", `email = "user@example.com"` + "\nsource_type = \"gmail\"\nsource = \"user@example.com\"", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			configPath := filepath.Join(configDir, "config.toml")
			require.NoError(t, os.WriteFile(configPath, []byte("[[accounts]]\n"+tt.entries+"\n"), 0o600))
			cfg, err := config.Load(configPath, configDir)
			require.NoError(t, err)

			got, err := gmailSkipsSpamTrash(t.Context(), cfg, s, src)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
	t.Run("saved from account settings", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[[accounts]]\nemail = \"work mail\"\n"), 0o600))
		snapshot, err := config.ReadConfigFile(path)
		require.NoError(t, err)
		skip := true
		written, err := config.EditMailAccountSync(path, snapshot.ETag, "gmail", src.Identifier, config.MailAccountSync{SkipSpamTrash: &skip})
		require.NoError(t, err)
		cfg, err := config.LoadConfigFile(written, "")
		require.NoError(t, err)
		got, err := gmailSkipsSpamTrash(t.Context(), cfg, s, src)
		require.NoError(t, err)
		assert.True(t, got)
	})
}

func TestGmailSkipsSpamTrashAppliesToLegacyEmptyTypeSource(t *testing.T) {
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	legacy, err := st.GetOrCreateSource(sourceTypeGmail, "legacy@example.test")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET source_type = '' WHERE id = ?`), legacy.ID)
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), legacy.ID, "Legacy mail"))
	legacy, err = st.GetSourceByIDContext(t.Context(), legacy.ID)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	skip := true
	written, err := config.EditMailAccountSync(path, snapshot.ETag, "gmail", legacy.Identifier, config.MailAccountSync{SkipSpamTrash: &skip})
	require.NoError(t, err)
	cfg, err := config.LoadConfigFile(written, "")
	require.NoError(t, err)
	got, err := gmailSkipsSpamTrash(t.Context(), cfg, st, legacy)
	require.NoError(t, err)
	assert.True(t, got)
	secondPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(secondPath, nil, 0o600))
	snapshot, err = config.ReadConfigFile(secondPath)
	require.NoError(t, err)
	written, err = config.EditMailAccountSync(secondPath, snapshot.ETag, "gmail", legacy.Identifier, config.MailAccountSync{SkipSpamTrash: &skip})
	require.NoError(t, err)
	cfg, err = config.LoadConfigFile(written, "")
	require.NoError(t, err)
	_, err = st.GetOrCreateSource(sourceTypeGmail, legacy.Identifier)
	require.NoError(t, err)
	got, err = gmailSkipsSpamTrash(t.Context(), cfg, st, legacy)
	require.NoError(t, err)
	assert.True(t, got)
	other, err := st.GetOrCreateSource(sourceTypeGmail, "other@example.test")
	require.NoError(t, err)
	got, err = gmailSkipsSpamTrash(t.Context(), cfg, st, other)
	require.NoError(t, err)
	assert.False(t, got)
}
