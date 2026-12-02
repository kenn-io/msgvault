package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSourceSyncSettings(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), source.ID, "Mail Alias"))
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"mail alias\"\nsource_type = \"gmail\"\nsource = \"person@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	sched := newMockScheduler()
	sched.statuses = []AccountStatus{{Email: "gmail:person@example.test", NextRun: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)}}
	srv.scheduler = sched
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, 200, get.Code, get.Body.String())
	var settings MailSyncSettings
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &settings))
	assert.Equal(t, "0 2 * * *", settings.Schedule)
	require.NotNil(t, settings.NextSyncAt)
	assert.Equal(t, "2026-01-01T02:00:00Z", *settings.NextSyncAt)
	etag := get.Header().Get("ETag")
	for _, tc := range []struct {
		name, body, etag string
		status           int
	}{
		{"missing etag", `{"enabled":true,"schedule":"0 3 * * *"}`, "", 428},
		{"stale", `{"enabled":true,"schedule":"0 3 * * *"}`, `"old"`, 412},
		{"invalid schedule", `{"enabled":true,"schedule":"bad"}`, etag, 422},
		{"wrong rule", `{"enabled":true,"schedule":"0 3 * * *","skip_folders":["Junk"]}`, etag, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			response := performSettingsRequest(t, srv, http.MethodPut, route, []byte(tc.body), tc.etag, "")
			assert.Equal(t, tc.status, response.Code, response.Body.String())
			after, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.Equal(t, before, after)
		})
	}
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 3 * * *","skip_spam_trash":true}`), etag, "")
	require.Equal(t, 200, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"pending_restart":true`)
	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(written), `email = "mail alias"`)
	assert.Contains(t, string(written), `gmail_skip_spam_trash = true`)
}

func TestSourceSyncSettingsIMAPWithSharedName(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imaps://reader@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), source.ID, "Shared name"))
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"Shared name\"\nsource_type = \"imap\"\nsource = \"imaps://reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, 200, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":false,"schedule":"ignored","skip_folders":["Junk","Lists, Work"]}`), get.Header().Get("ETag"), "")
	require.Equal(t, 200, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"schedule":"0 2 * * *"`)
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"Junk", "Lists, Work"}, cfg.Sync.IMAPSkipFolders[source.Identifier])
	other, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imaps://other@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), other.ID, "Shared name"))
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	get = performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	assert.Equal(t, 200, get.Code, get.Body.String())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestSourceSyncSettingsRejectsNonMail(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "slack", "workspace-example")
	require.NoError(t, err)
	srv, _ := newSettingsTestServer(t, "")
	srv.store = st
	response := performSettingsRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID), nil, "", "")
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "source_not_mail")
}

func TestSourceSyncSettingsThenAddAccountPreservesPendingChanges(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imaps://reader@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"imaps://reader@example.test\"\nsource_type = \"imap\"\nsource = \"imaps://reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 3 * * *","skip_folders":["Junk"]}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	add := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/accounts", []byte(`{"email":"other@example.test","schedule":"0 4 * * *"}`), "", "")
	require.Equal(t, http.StatusCreated, add.Code, add.Body.String())
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, saved.Accounts, 2)
	assert.Equal(t, "0 3 * * *", saved.Accounts[0].Schedule)
	assert.Equal(t, []string{"Junk"}, saved.Sync.IMAPSkipFolders[source.Identifier])
	assert.Equal(t, "0 2 * * *", srv.cfg.Accounts[0].Schedule)
	assert.Empty(t, srv.cfg.Sync.IMAPSkipFolders)
}

func TestSourceSyncSettingsFolderOnlyDoesNotCreateAccount(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imaps://reader@example.test")
	require.NoError(t, err)
	// The folder map applies only to IMAP sources, even when another provider
	// uses the same identifier.
	_, err = st.GetOrCreateSourceContext(t.Context(), "gmail", source.Identifier)
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_folders":["Junk"]}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	assert.Empty(t, saved.Accounts)
	assert.Equal(t, []string{"Junk"}, saved.Sync.IMAPSkipFolders[source.Identifier])
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_folders":[]}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "imap_skip_folders")
	assert.NotContains(t, string(content), "[[accounts]]")
}

func TestSourceSyncSettingsUsesUniqueDisplayName(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "shared@example.test")
	require.NoError(t, err)
	microsoft, err := st.GetOrCreateSourceContext(t.Context(), "msmail", source.Identifier)
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), source.ID, "Personal mail"))
	srv, path := newSettingsTestServer(t, "")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 2 * * *","skip_spam_trash":true}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, saved.Accounts, 1)
	assert.Equal(t, source.Identifier, saved.Accounts[0].Email)
	get = performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	assert.Equal(t, http.StatusOK, get.Code, get.Body.String())
	get = performSettingsRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/sources/%d/sync-settings", microsoft.ID), nil, "", "")
	assert.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"enabled":false`)
}

func TestSourceSyncSettingsIgnoresImportedSourcesWithSameIdentifier(t *testing.T) {
	for _, tc := range []struct {
		name, initial string
	}{
		{"existing schedule", "[[accounts]]\nemail = \"shared@example.test\"\nsource_type = \"gmail\"\nsource = \"shared@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n"},
		{"new schedule", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "shared@example.test")
			require.NoError(t, err)
			_, err = st.GetOrCreateSourceContext(t.Context(), "mbox", source.Identifier)
			require.NoError(t, err)
			srv, path := newSettingsTestServer(t, tc.initial)
			srv.store = st
			route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
			get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
			require.Equal(t, http.StatusOK, get.Code, get.Body.String())
			put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 3 * * *","skip_spam_trash":true}`), get.Header().Get("ETag"), "")
			require.Equal(t, http.StatusOK, put.Code, put.Body.String())
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			require.Len(t, saved.Accounts, 1)
			assert.Equal(t, source.Identifier, saved.Accounts[0].Email)
			assert.Equal(t, "0 3 * * *", saved.Accounts[0].Schedule)
			assert.True(t, saved.Accounts[0].GmailSkipSpamTrash)
		})
	}
}

func TestSourceSyncSettingsDefaultGmailRuleDoesNotCreateEntry(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "# keep\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"skip_spam_trash":false`)
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_spam_trash":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"pending_restart":false`)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "# keep\n", string(content))
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_spam_trash":true}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"pending_restart":true`)
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_spam_trash":false}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	content, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(content), "gmail_skip_spam_trash = false")
}

func TestSourceSyncSettingsLegacyGmailAndTypedTwin(t *testing.T) {
	st := testutil.NewTestStore(t)
	legacy, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET source_type = '' WHERE id = ?`), legacy.ID)
	require.NoError(t, err)
	_, err = st.GetOrCreateSourceContext(t.Context(), "gmail", legacy.Identifier)
	require.NoError(t, err)
	srv, _ := newSettingsTestServer(t, "[[accounts]]\nemail = \"reader@example.test\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", legacy.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"skip_spam_trash":false`)
	invalid := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_folders":["Junk"]}`), get.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 3 * * *","skip_spam_trash":true}`), get.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusOK, put.Code, put.Body.String())
}

func TestSourceSyncSettingsKeepsOtherSourceSchedule(t *testing.T) {
	for _, mailType := range []string{"gmail", "imap"} {
		t.Run(mailType, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			mail, err := st.GetOrCreateSourceContext(t.Context(), mailType, "shared@example.test")
			require.NoError(t, err)
			_, err = st.GetOrCreateSourceContext(t.Context(), "teams", mail.Identifier)
			require.NoError(t, err)
			initial := "[[accounts]]\nemail = \"shared@example.test\"\nsource_type = \"" + mailType + "\"\nsource = \"shared@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[[accounts]]\nemail = \"shared@example.test\"\nsource_type = \"teams\"\nsource = \"shared@example.test\"\nschedule = \"0 4 * * *\"\nenabled = true\n"
			srv, path := newSettingsTestServer(t, initial)
			srv.store = st
			route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", mail.ID)
			get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
			require.Equal(t, http.StatusOK, get.Code, get.Body.String())
			if mailType == "imap" {
				put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_folders":["Junk"]}`), get.Header().Get("ETag"), "")
				require.Equal(t, http.StatusOK, put.Code, put.Body.String())
				saved, err := config.Load(path, "")
				require.NoError(t, err)
				assert.Equal(t, []string{"Junk"}, saved.Sync.IMAPSkipFolders[mail.Identifier])
				assert.Equal(t, "0 2 * * *", saved.Accounts[0].Schedule)
				get = put
			}
			put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":false,"schedule":"0 2 * * *"}`), get.Header().Get("ETag"), "")
			require.Equal(t, http.StatusOK, put.Code, put.Body.String())
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			require.Len(t, saved.Accounts, 2)
			assert.False(t, saved.Accounts[0].Enabled)
			assert.True(t, saved.Accounts[1].Enabled)
			assert.Equal(t, "0 4 * * *", saved.Accounts[1].Schedule)
		})
	}
}

func TestSourceSyncSettingsPendingScheduleConversion(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"Reader\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	srv.cfg.Accounts = []config.AccountSchedule{{Email: "Reader", SourceType: "gmail", Source: source.Identifier, Schedule: "0 2 * * *", Enabled: true}}
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"enabled":true`)
	assert.Contains(t, get.Body.String(), `"schedule":"0 2 * * *"`)
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":false,"schedule":"0 2 * * *"}`), get.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, put.Code, put.Body.String())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(content), "source_type")
}

func TestSourceSyncSettingsDuplicateSchedule(t *testing.T) {
	for _, initial := range []string{
		"[[accounts]]\nemail = \"Reader\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n[[accounts]]\nemail = \"Reader\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = true\n",
		"accounts = [{ email = \"Reader\", source_type = \"gmail\", source = \"reader@example.test\", schedule = \"0 2 * * *\", enabled = true }, { email = \"Reader\", source_type = \"gmail\", source = \"reader@example.test\", gmail_skip_spam_trash = true }]\n",
	} {
		t.Run(initial[:8], func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
			require.NoError(t, err)
			srv, path := newSettingsTestServer(t, initial)
			srv.store = st
			route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
			get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
			require.Equal(t, http.StatusOK, get.Code, get.Body.String())
			assert.Contains(t, get.Body.String(), `"enabled":true`)
			assert.Contains(t, get.Body.String(), `"schedule":"0 2 * * *"`)
			assert.Contains(t, get.Body.String(), `"skip_spam_trash":true`)
			put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":false,"schedule":"0 2 * * *"}`), get.Header().Get("ETag"), "")
			require.Equal(t, http.StatusOK, put.Code, put.Body.String())
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			require.Len(t, saved.Accounts, 2)
			assert.False(t, saved.Accounts[0].Enabled)
			assert.False(t, saved.Accounts[1].Enabled)
			assert.True(t, saved.Accounts[1].GmailSkipSpamTrash)
		})
	}
}
