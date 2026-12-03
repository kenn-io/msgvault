package api

import (
	"encoding/json"
	"fmt"
	"net/http"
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
	srv, _ := newSettingsTestServer(t, "[[accounts]]\nemail = \"mail alias\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	sched := newMockScheduler()
	sched.statuses = []AccountStatus{{Email: "mail alias", NextRun: time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)}}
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
			response := performSettingsRequest(t, srv, http.MethodPut, route, []byte(tc.body), tc.etag, "")
			assert.Equal(t, tc.status, response.Code, response.Body.String())
			after := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
			require.Equal(t, http.StatusOK, after.Code, after.Body.String())
			assert.Contains(t, after.Body.String(), `"schedule":"0 2 * * *"`)
		})
	}
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"enabled":true,"schedule":"0 3 * * *","skip_spam_trash":true}`), etag, "")
	require.Equal(t, 200, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"pending_restart":true`)
	assert.Contains(t, put.Body.String(), `"schedule":"0 3 * * *"`)
	t.Run("default Gmail rule", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "reader@example.test")
		require.NoError(t, err)
		srv, _ := newSettingsTestServer(t, "# keep\n")
		srv.store = st
		route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
		get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
		require.Equal(t, http.StatusOK, get.Code, get.Body.String())
		assert.Contains(t, get.Body.String(), `"skip_spam_trash":false`)
		put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_spam_trash":false}`), get.Header().Get("ETag"), "")
		require.Equal(t, http.StatusOK, put.Code, put.Body.String())
		assert.Contains(t, put.Body.String(), `"pending_restart":false`)
		put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_spam_trash":true}`), put.Header().Get("ETag"), "")
		require.Equal(t, http.StatusOK, put.Code, put.Body.String())
		assert.Contains(t, put.Body.String(), `"pending_restart":true`)
	})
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

func TestSourceSyncSettingsDisableUnscheduled(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "# retain\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"","enabled":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	assert.Equal(t, get.Header().Get("ETag"), put.Header().Get("ETag"))
	assert.Contains(t, put.Body.String(), `"pending_restart":false`)
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	assert.Empty(t, cfg.Accounts)
}

func TestSourceSyncSettingsDisableEmptyExistingSchedule(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"person@example.test\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"","enabled":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.Accounts, 1)
	assert.False(t, cfg.Accounts[0].Enabled)
}

func TestSourceSyncSettingsThenAddAccountPreservesPendingChanges(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imaps://reader@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"imaps://reader@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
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

func TestSourceSyncSettingsSharedSchedule(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail, err := st.GetOrCreateSourceContext(t.Context(), "imap", "imap://example.test")
	require.NoError(t, err)
	teams, err := st.GetOrCreateSourceContext(t.Context(), "teams", "team@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), mail.ID, "Work"))
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), teams.ID, "Work"))
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"Work\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[sync]\nimap_skip_folders = {}\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", mail.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"shared_schedule":["Teams"]`)
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"skip_folders":["Junk"]}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"0 3 * * *","enabled":true}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.Accounts, 1)
	assert.Equal(t, "Work", cfg.Accounts[0].Email)
	assert.Equal(t, "0 3 * * *", cfg.Accounts[0].Schedule)
	assert.Equal(t, []string{"Junk"}, cfg.Sync.IMAPSkipFolders[mail.Identifier])
	get = performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"schedule":"0 3 * * *"`)
	assert.Contains(t, get.Body.String(), `"shared_schedule":["Teams"]`)
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"ignored","enabled":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	get = performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"schedule":"0 3 * * *"`)
	assert.Contains(t, get.Body.String(), `"enabled":false`)
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"0 4 * * *","enabled":true}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err = config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.Accounts, 1)
	assert.Equal(t, "Work", cfg.Accounts[0].Email)
	assert.Equal(t, "0 4 * * *", cfg.Accounts[0].Schedule)
	assert.True(t, cfg.Accounts[0].Enabled)
}

func TestSourceSyncSettingsMatchesScheduledSources(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "first@example.test")
	require.NoError(t, err)
	second, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "second@example.test")
	require.NoError(t, err)
	for _, source := range []int64{first.ID, second.ID} {
		require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), source, "Work"))
	}
	srv, _ := newSettingsTestServer(t, "[[accounts]]\nemail = \"Work\"\nschedule = \"0 2 * * *\"\nenabled = true\ngmail_skip_spam_trash = true\n")
	srv.store = st
	get := performSettingsRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/sources/%d/sync-settings", first.ID), nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"skip_spam_trash":true`)
	get = performSettingsRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/sources/%d/sync-settings", second.ID), nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"schedule":""`)
	assert.Contains(t, get.Body.String(), `"skip_spam_trash":false`)
	put := performSettingsRequest(t, srv, http.MethodPut, fmt.Sprintf("/api/v1/sources/%d/sync-settings", second.ID), []byte(`{"skip_spam_trash":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	get = performSettingsRequest(t, srv, http.MethodGet, fmt.Sprintf("/api/v1/sources/%d/sync-settings", first.ID), nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"skip_spam_trash":true`)
}

func TestSourceSyncSettingsDisablesAllMatchingSchedules(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), source.ID, "Work"))
	teams, err := st.GetOrCreateSourceContext(t.Context(), "teams", "team@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), teams.ID, "Work"))
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"Work\"\nschedule = \"0 1 * * *\"\nenabled = true\n\n[[accounts]]\nemail = \"person@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[[accounts]]\nemail = \"other@example.test\"\nschedule = \"0 3 * * *\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", source.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"shared_schedule":["Teams"]`)
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"0 2 * * *","enabled":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.ScheduledAccounts(), 1)
	assert.Equal(t, "other@example.test", cfg.ScheduledAccounts()[0].Email)
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"0 4 * * *","enabled":true}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"shared_schedule":["Teams"]`)
	get = performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"shared_schedule":["Teams"]`)
	cfg, err = config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.ScheduledAccounts(), 3)
	assert.Equal(t, "Work", cfg.ScheduledAccounts()[0].Email)
	assert.Equal(t, "0 4 * * *", cfg.ScheduledAccounts()[0].Schedule)
	assert.Equal(t, "person@example.test", cfg.ScheduledAccounts()[1].Email)
	assert.Equal(t, "0 4 * * *", cfg.ScheduledAccounts()[1].Schedule)
}

func TestSourceSyncSettingsMultipleSchedulesAndRuleOnly(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
	require.NoError(t, err)
	teams, err := st.GetOrCreateSourceContext(t.Context(), "teams", "team@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), mail.ID, "Work"))
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), teams.ID, "Work"))
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"Work\"\nschedule = \"0 1 * * *\"\nenabled = true\n\n[[accounts]]\nemail = \"person@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[[accounts]]\nemail = \"person@example.test\"\nenabled = true\ngmail_skip_spam_trash = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", mail.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"0 4 * * *","enabled":true}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.ScheduledAccounts(), 2)
	for _, entry := range cfg.ScheduledAccounts() {
		assert.Equal(t, "0 4 * * *", entry.Schedule)
	}
	put = performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"","enabled":false}`), put.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	cfg, err = config.Load(path, "")
	require.NoError(t, err)
	assert.Empty(t, cfg.ScheduledAccounts())
	assert.True(t, cfg.Accounts[2].GmailSkipSpamTrash)
	assert.True(t, cfg.Accounts[2].Enabled)
}

func TestSourceSyncSettingsRejectsAmbiguousNewSelector(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "first@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), first.ID, "second@example.test"))
	second, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "second@example.test")
	require.NoError(t, err)
	srv, _ := newSettingsTestServer(t, "")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", second.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	for _, body := range []string{`{"schedule":"0 2 * * *","enabled":true}`, `{"skip_spam_trash":true}`} {
		put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(body), get.Header().Get("ETag"), "")
		assert.Equal(t, http.StatusConflict, put.Code, put.Body.String())
	}
}

func TestSourceSyncSettingsDisableUnscheduledWithConflictingDisplayName(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "first@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), first.ID, "second@example.test"))
	second, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "second@example.test")
	require.NoError(t, err)
	srv, path := newSettingsTestServer(t, "[[accounts]]\nemail = \"second@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n")
	srv.store = st
	route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", second.ID)
	get := performSettingsRequest(t, srv, http.MethodGet, route, nil, "", "")
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	assert.Contains(t, get.Body.String(), `"enabled":false`)
	put := performSettingsRequest(t, srv, http.MethodPut, route, []byte(`{"schedule":"","enabled":false}`), get.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	assert.Equal(t, get.Header().Get("ETag"), put.Header().Get("ETag"))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	require.Len(t, cfg.Accounts, 1)
	assert.True(t, cfg.Accounts[0].Enabled)
	assert.Equal(t, "0 2 * * *", cfg.Accounts[0].Schedule)
}
