package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestCardDAVCommandsExposeSafeOperatorSurface(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	add := newAddCardDAVCmd()
	assertions.Nil(add.Flags().Lookup("password"), "passwords must never be accepted on argv")

	authorize, _, err := newCardDAVCmd().Find([]string{"authorize-microsoft"})
	require.NoError(err)
	assertions.Nil(authorize.Flags().Lookup("schedule"), "sign-in must not change a saved connection")
}

func TestCardDAVCLIProductionRoutes(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	var patches []map[string]any
	requests := make([]string, 0, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "PUT /api/v1/carddav/account":
			var body map[string]any
			assertions.NoError(json.NewDecoder(r.Body).Decode(&body))
			assertions.Equal("https://contacts.example/dav", body["base_url"])
			assertions.Equal("alice", body["username"])
			assertions.Equal("synthetic-password", body["password"])
			assertions.Equal("0 3 * * *", body["schedule"])
			_, _ = w.Write([]byte(`{"base_url":"https://contacts.example/dav","username":"alice","enabled":true,"schedule":"0 3 * * *","books":1}`))
		case "GET /api/v1/carddav/books":
			_, _ = w.Write([]byte(`{"books":[{"id":9,"name":"Personal","url":"https://contacts.example/books/personal/","write_target":true,"subscribed":true,"lookup_source":false,"needs_full_reconcile":false,"publish_policy":"manual"}]}`))
		case "PATCH /api/v1/carddav/books/9":
			var body map[string]any
			assertions.NoError(json.NewDecoder(r.Body).Decode(&body))
			patches = append(patches, body)
			policy, ok := body["publish_policy"].(string)
			if !ok {
				policy = "manual"
			}
			assertions.NoError(json.NewEncoder(w).Encode(map[string]any{
				"id": 9, "name": "Personal", "url": "https://contacts.example/books/personal/",
				"write_target": true, "subscribed": true, "lookup_source": true,
				"needs_full_reconcile": false, "publish_policy": policy,
			}))
		case "GET /api/v1/carddav/conflicts":
			_, _ = w.Write([]byte(`{"conflicts":[]}`))
		case "GET /api/v1/carddav/conflicts/7":
			_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"present","display_name":"Local Alice","emails":["local@example.test"],"phones":[]},"remote":{"state":"present","display_name":"Remote Alice","emails":[],"phones":["+12025550123"]},"allowed_resolutions":["keep_local","keep_remote"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
		case "POST /api/v1/carddav/conflicts/7/resolve":
			var body map[string]string
			assertions.NoError(json.NewDecoder(r.Body).Decode(&body))
			assertions.Equal("keep_remote", body["choice"])
			_, _ = w.Write([]byte(`{"id":7,"status":"resolved","resolution":"keep_remote"}`))
		case "POST /api/v1/carddav/publications/11":
			_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"}}`))
		case "GET /api/v1/carddav/publications/11/preview":
			_, _ = w.Write([]byte(`{"person_id":11,"address_book":{"id":9,"name":"Personal"},"kind":"current","vcard":"BEGIN:VCARD\r\nEND:VCARD\r\n","approval_token":"synthetic-token","review_required":true}`))
		case "POST /api/v1/carddav/publications/11/approve":
			var body map[string]string
			assertions.NoError(json.NewDecoder(r.Body).Decode(&body))
			assertions.Equal("synthetic-token", body["approval_token"])
			_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"}}`))
		case "DELETE /api/v1/carddav/publications/11":
			_, _ = w.Write([]byte(`{"person_id":11,"state":"unpublished","desired":false,"address_book":{"id":9,"name":"Personal"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})

	readEnd, writeEnd, err := os.Pipe()
	require.NoError(err)
	_, err = writeEnd.WriteString("synthetic-password\n")
	require.NoError(err)
	require.NoError(writeEnd.Close())
	originalStdin := os.Stdin
	os.Stdin = readEnd
	t.Cleanup(func() { os.Stdin = originalStdin; _ = readEnd.Close() })
	add := newAddCardDAVCmd()
	add.SetContext(testCtx)
	add.SetOut(&bytes.Buffer{})
	add.SetArgs([]string{"https://contacts.example/dav", "alice", "--schedule", "0 3 * * *"})
	require.NoError(add.Execute())
	os.Stdin = originalStdin

	for _, invocation := range []struct {
		cmd  *cobra.Command
		args []string
	}{
		{cmd: newCardDAVCmd(), args: []string{"books"}},
		{cmd: newCardDAVCmd(), args: []string{"books", "set-role", "9", "--write-target", "--subscribed", "--lookup-source"}},
		{cmd: newCardDAVCmd(), args: []string{"books", "set-role", "9", "--write-target", "--subscribed", "--lookup-source", "--publish-policy", "all"}},
		{cmd: newCardDAVCmd(), args: []string{"books", "set-role", "9", "--write-target", "--subscribed", "--chat-handles"}},
		{cmd: newCardDAVCmd(), args: []string{"books", "set-role", "9", "--write-target", "--subscribed", "--chat-handles=false"}},
		{cmd: newCardDAVCmd(), args: []string{"conflicts", "list"}},
		{cmd: newCardDAVCmd(), args: []string{"conflicts", "show", "7"}},
		{cmd: newCardDAVCmd(), args: []string{"conflicts", "resolve", "7", "keep_remote"}},
		{cmd: newPersonCardDAVCommand("publish", true), args: []string{"11"}},
		{cmd: newPersonCardDAVCommand("publish", true), args: []string{"11", "--preview"}},
		{cmd: newPersonCardDAVCommand("publish", true), args: []string{"11", "--approve", "synthetic-token"}},
		{cmd: newPersonCardDAVCommand("unpublish", false), args: []string{"11"}},
	} {
		out := &bytes.Buffer{}
		invocation.cmd.SetContext(testCtx)
		invocation.cmd.SetOut(out)
		invocation.cmd.SetErr(&bytes.Buffer{})
		invocation.cmd.SetArgs(invocation.args)
		require.NoError(invocation.cmd.Execute())
		if slices.Equal(invocation.args, []string{"books"}) {
			assertions.Contains(out.String(), "POLICY")
			assertions.Contains(out.String(), "manual")
		}
		if slices.Contains(invocation.args, "--preview") {
			assertions.Contains(out.String(), `"approval_token":"synthetic-token"`)
			assertions.Contains(out.String(), `"vcard":"BEGIN:VCARD`)
		}
	}

	assertions.Equal([]map[string]any{
		{"write_target": true, "subscribed": true, "lookup_source": true},
		{"write_target": true, "subscribed": true, "lookup_source": true, "publish_policy": "all"},
		{"write_target": true, "subscribed": true, "lookup_source": false, "chat_handles": true},
		{"write_target": true, "subscribed": true, "lookup_source": false, "chat_handles": false},
	}, patches)
	assertions.Equal([]string{
		"PUT /api/v1/carddav/account",
		"GET /api/v1/carddav/books",
		"PATCH /api/v1/carddav/books/9",
		"PATCH /api/v1/carddav/books/9",
		"PATCH /api/v1/carddav/books/9",
		"PATCH /api/v1/carddav/books/9",
		"GET /api/v1/carddav/conflicts",
		"GET /api/v1/carddav/conflicts/7",
		"POST /api/v1/carddav/conflicts/7/resolve",
		"POST /api/v1/carddav/publications/11",
		"GET /api/v1/carddav/publications/11/preview",
		"POST /api/v1/carddav/publications/11/approve",
		"DELETE /api/v1/carddav/publications/11",
	}, requests)
	assertions.NotContains(strings.Join(requests, "\n"), "synthetic-password")
}

func TestCardDAVConflictShowPrintsSafeSummariesWithoutRawVCardFields(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)
	const localRawMarker = "synthetic-local-raw-card"
	const remoteRawMarker = "synthetic-remote-raw-card"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodGet, r.Method)
		assertions.Equal("/api/v1/carddav/conflicts/7", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		assertions.NoError(json.NewEncoder(w).Encode(map[string]any{
			"id": 7, "address_book": map[string]any{"id": 9, "name": "Personal"}, "review_revision": 3,
			"status": "resolved", "resolution": "keep_remote",
			"base": map[string]any{"state": "unavailable", "emails": []string{}, "phones": []string{}},
			"local": map[string]any{
				"state": "present", "display_name": "Local Alice",
				"emails": []string{"local@example.test"}, "phones": []string{"+12025550123"},
			},
			"remote":              map[string]any{"state": "deleted", "emails": []string{}, "phones": []string{}},
			"allowed_resolutions": []string{},
			"created_at":          "2026-08-28T09:10:11Z",
			"updated_at":          "2026-08-28T10:11:12Z",
			"resolved_at":         "2026-08-28T11:12:13Z",
			"local_vcard":         localRawMarker,
			"remote_vcard":        remoteRawMarker,
		}))
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: home},
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	var stdout bytes.Buffer
	cmd := newCardDAVCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"conflicts", "show", "7"})
	require.NoError(cmd.Execute())
	assertions.JSONEq(`{
		"id":7,
		"address_book":{"id":9,"name":"Personal"},
		"review_revision":3,
		"status":"resolved",
		"resolution":"keep_remote",
		"base":{"state":"unavailable","emails":[],"phones":[]},
		"local":{"state":"present","display_name":"Local Alice","emails":["local@example.test"],"phones":["+12025550123"]},
		"remote":{"state":"deleted","emails":[],"phones":[]},
		"allowed_resolutions":[],
		"created_at":"2026-08-28T09:10:11Z",
		"updated_at":"2026-08-28T10:11:12Z",
		"resolved_at":"2026-08-28T11:12:13Z"
	}`, stdout.String())
	assertions.NotContains(stdout.String(), "local_vcard")
	assertions.NotContains(stdout.String(), "remote_vcard")
	assertions.NotContains(stdout.String(), localRawMarker)
	assertions.NotContains(stdout.String(), remoteRawMarker)
}

func TestCardDAVBooksSanitizesTerminalControls(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)
	type bookResponse struct {
		ID                 int64  `json:"id"`
		Name               string `json:"name"`
		URL                string `json:"url"`
		WriteTarget        bool   `json:"write_target"`
		Subscribed         bool   `json:"subscribed"`
		LookupSource       bool   `json:"lookup_source"`
		NeedsFullReconcile bool   `json:"needs_full_reconcile"`
	}
	malicious := "\x1b[31mPersonal\x1b[0m \x1b]8;;https://attacker.test\x07link\x1b]8;;\x07"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodGet, r.Method)
		assertions.Equal("/api/v1/carddav/books", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		assertions.NoError(json.NewEncoder(w).Encode(struct {
			Books []bookResponse `json:"books"`
		}{
			Books: []bookResponse{{
				ID: 9, Name: malicious, URL: "https://contacts.example/books/personal/",
				WriteTarget: true, Subscribed: true,
			}},
		}))
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: home},
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	var stdout bytes.Buffer
	cmd := newCardDAVCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"books"})
	require.NoError(cmd.Execute())
	assertions.NotContains(stdout.String(), "\x1b")
	assertions.NotContains(stdout.String(), "https://attacker.test")
	assertions.Contains(stdout.String(), "Personal link")
}

func TestSyncCardDAVUsesTheDaemonServiceRoute(t *testing.T) {
	assertions := assert.New(t)

	var full bool
	conflicts := 2
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodPost, r.Method)
		assertions.Equal("/api/v1/carddav/sync", r.URL.Path)
		var body struct {
			Full bool `json:"full"`
		}
		assertions.NoError(json.NewDecoder(r.Body).Decode(&body))
		full = body.Full
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"books":1,"created":2,"updated":3,"removed":4,"binding_conflicts":%d}`, conflicts)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: home,
		Data:    config.DataConfig{DataDir: home},
		Remote:  config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})
	var stdout bytes.Buffer
	cmd := newSyncCardDAVCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--full"})
	require.NoError(t, cmd.Execute())
	assertions.True(full)
	assertions.Equal("CardDAV sync: 1 books, 2 created, 3 updated, 4 removed\n2 CardDAV binding conflicts archive-wide at this run. Run msgvault carddav bind-participants --dry-run for details.\n", stdout.String())
	conflicts = 0
	stdout.Reset()
	cmd = newSyncCardDAVCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	require.NoError(t, cmd.Execute())
	assertions.Equal("CardDAV sync: 1 books, 2 created, 3 updated, 4 removed\n", stdout.String())
}

func TestCardDAVCLISelectsConnectionsAndReportsAggregateFailures(t *testing.T) {
	for _, state := range []string{"succeeded", "partial", "failed"} {
		t.Run(state, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.RequestURI())
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/carddav/connections":
					_, _ = w.Write([]byte(`{"connections":[{"connection":"work","account_id":2,"orphaned":false,"status":{"enabled":true,"available":true}},{"connection":"old","account_id":3,"orphaned":true,"status":{"enabled":false,"available":false}}]}`))
				case "/api/v1/carddav/books":
					assertions.Equal("work", r.URL.Query().Get("connection"))
					_, _ = w.Write([]byte(`{"books":[{"id":9,"account_id":2,"connection":"work","name":"Work contacts","url":"https://contacts.example/books/","write_target":false,"subscribed":true,"lookup_source":false,"needs_full_reconcile":false}]}`))
				case "/api/v1/carddav/sync":
					var body map[string]any
					if !assertions.NoError(json.NewDecoder(r.Body).Decode(&body)) {
						http.Error(w, "invalid synthetic request", http.StatusBadRequest)
						return
					}
					if body["connection"] != nil {
						assertions.Equal("work", body["connection"])
						_, _ = w.Write([]byte(`{"books":1,"created":0,"updated":0,"removed":0}`))
						return
					}
					_, _ = w.Write([]byte(`{"books":1,"created":0,"updated":0,"removed":0,"status":"` + state + `","connections":[{"connection":"work","status":"` + state + `","error_code":"connection_unavailable","error_message":"Connection unavailable","books":0,"created":0,"updated":0,"removed":0}]}`))
				case "/api/v1/carddav/account":
					var body map[string]any
					if !assertions.NoError(json.NewDecoder(r.Body).Decode(&body)) {
						http.Error(w, "invalid synthetic request", http.StatusBadRequest)
						return
					}
					assertions.Equal("work", body["connection"])
					assertions.Equal("google", body["provider"])
					_, _ = w.Write([]byte(`{"base_url":"https://www.googleapis.com/carddav/v1/principals/person@example.com/lists/","username":"person@example.com","enabled":true,"books":1}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			home := t.TempDir()
			ctx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
			for _, invocation := range []struct {
				cmd     *cobra.Command
				args    []string
				failure bool
			}{
				{newCardDAVCmd(), []string{"connections"}, false},
				{newCardDAVCmd(), []string{"books", "--connection", "work"}, false},
				{newAddCardDAVCmd(), []string{"--google", "person@example.com", "--connection", "work"}, false},
				{newSyncCardDAVCmd(), []string{"--connection", "work"}, false},
				{newSyncCardDAVCmd(), nil, state != "succeeded"},
			} {
				var out, stderr bytes.Buffer
				invocation.cmd.SetContext(ctx)
				invocation.cmd.SetOut(&out)
				invocation.cmd.SetErr(&stderr)
				invocation.cmd.SetArgs(invocation.args)
				err := invocation.cmd.Execute()
				if slices.Equal(invocation.args, []string{"connections"}) {
					assertions.Contains(out.String(), "orphaned (restore configuration)")
				}
				if invocation.failure {
					require.Error(err)
					assertions.Contains(stderr.String(), "work")
					assertions.Contains(stderr.String(), "connection_unavailable")
				} else {
					require.NoError(err)
				}
				if len(invocation.args) > 0 && (invocation.args[0] == "books" || invocation.args[0] == "connections") {
					assertions.Contains(out.String(), "work")
				}
			}
			assertions.Len(requests, 5)
		})
	}
}

func TestCardDAVCLIRejectsInvalidConnectionBeforeRequest(t *testing.T) {
	for _, command := range []*cobra.Command{newAddCardDAVCmd(), newSyncCardDAVCmd(), newCardDAVCmd()} {
		args := []string{"--connection", "../invalid"}
		switch command.Name() {
		case "add-carddav":
			args = append(args, "https://contacts.example/dav", "person")
		case "carddav":
			args = append([]string{"books"}, args...)
		}
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(args)
		err := command.Execute()
		require.Error(t, err)
		assert.ErrorContains(t, err, "connection")
	}
}

func TestAddCardDAVMicrosoftFlagsAreCheckedBeforeSignIn(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--google", "--microsoft", "person@example.com"}, "--google and --microsoft cannot be combined"},
		{[]string{"--headless", "https://contacts.example/dav", "person"}, "--headless requires --microsoft"},
		{[]string{"--microsoft", "--oauth-app", "contacts", "person@example.com"}, "--oauth-app requires --google"},
	} {
		command := newAddCardDAVCmd()
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(tc.args)
		require.ErrorContains(t, command.Execute(), tc.want)
	}
}

func TestCardDAVParticipantBindingCLIUsesDaemonAndPrintsCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		undo bool
	}{{"dry run", false}, {"undo", true}} {
		t.Run(tc.name, func(t *testing.T) {
			undo := tc.undo
			assert := assert.New(t)
			require := require.New(t)
			var seen bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = true
				assert.Equal(http.MethodPost, r.Method)
				assert.Equal("/api/v1/carddav/participant-bindings", r.URL.Path)
				var body map[string]bool
				assert.NoError(json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(!undo, body["dry_run"])
				assert.Equal(undo, body["undo"])
				w.Header().Set("Content-Type", "application/json")
				if undo {
					_, _ = w.Write([]byte(`{"cards_scanned":0,"participants_bound":0,"participants_unbound":3,"conflicts":0,"conflict_details":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"cards_scanned":2,"participants_bound":0,"participants_unbound":0,"conflicts":2,"conflict_details":[{"participant_id":7,"person_ids":[1,2],"reason":"shared_address"},{"participant_id":8,"person_ids":[2,3],"reason":"existing_person"}]}`))
			}))
			t.Cleanup(server.Close)
			home := t.TempDir()
			testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
			var out bytes.Buffer
			command := newCardDAVCmd()
			command.SetContext(testCtx)
			command.SetOut(&out)
			args := []string{"bind-participants"}
			if undo {
				args = append(args, "--undo")
			} else {
				args = append(args, "--dry-run")
			}
			command.SetArgs(args)
			require.NoError(command.Execute())
			assert.True(seen)
			if undo {
				assert.Contains(out.String(), "CardDAV bindings: 0 cards scanned, 0 participants bound, 3 participants unbound, 0 conflicts")
				return
			}
			assert.Contains(out.String(), "CardDAV bindings (dry run): 2 cards scanned, 0 participants bound, 0 participants unbound, 2 conflicts")
			assert.Contains(out.String(), "participant 7, people [1 2]: address shared by multiple people")
			assert.Contains(out.String(), "participant 8, people [2 3]: participant already belongs to another person")
		})
	}
}

func TestPersonUnpublishCLIWarnsAndConfirmsUnsavedCardDetails(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *[]string) {
		t.Helper()
		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/carddav/publications/11":
				_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"},"unsaved_card_details":["birthday","address","photo","note"],"unsaved_card_details_etag":"\"etag-1\""}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/carddav/publications/11":
				if r.URL.Query().Get("discard_unsaved_details") == "true" && r.URL.Query().Get("expected_card_etag") == `"etag-1"` {
					_, _ = w.Write([]byte(`{"person_id":11,"state":"unpublished","desired":false,"address_book":{"id":9,"name":"Personal"}}`))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Unpublishing deletes card details that msgvault does not keep in this profile: birthday, address, photo, note. Export or copy them from your address book first, or read unsaved_card_details_etag and retry with discard_unsaved_details=true and expected_card_etag."}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		return server, &requests
	}

	t.Run("non-interactive fails without --yes and names details", func(t *testing.T) {
		server, requests := newServer(t)
		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		cmd := newPersonCardDAVCommand("unpublish", false)
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"11"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "birthday, address, photo, note")
		assert.Contains(t, err.Error(), "--yes")
		assert.Equal(t, []string{
			"DELETE /api/v1/carddav/publications/11",
			"GET /api/v1/carddav/publications/11",
		}, *requests)
	})

	t.Run("non-interactive succeeds with --yes and pins card etag", func(t *testing.T) {
		server, requests := newServer(t)
		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		var out bytes.Buffer
		cmd := newPersonCardDAVCommand("unpublish", false)
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader(""))
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"11", "--yes"})
		require.NoError(t, cmd.Execute())
		assert.Contains(t, out.String(), "Person 11 CardDAV publication updated")
		assert.Equal(t, []string{
			"GET /api/v1/carddav/publications/11",
			"DELETE /api/v1/carddav/publications/11?discard_unsaved_details=true&expected_card_etag=%22etag-1%22",
		}, *requests)
	})

	t.Run("interactive cancel leaves card published", func(t *testing.T) {
		orig := cardDAVInputIsTerminal
		cardDAVInputIsTerminal = func(io.Reader) bool { return true }
		t.Cleanup(func() { cardDAVInputIsTerminal = orig })

		server, requests := newServer(t)
		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		var out, errOut bytes.Buffer
		cmd := newPersonCardDAVCommand("unpublish", false)
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader("n\n"))
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"11"})
		require.NoError(t, cmd.Execute())
		assert.Empty(t, out.String())
		assert.Contains(t, errOut.String(), "birthday, address, photo, note")
		assert.Contains(t, errOut.String(), "Publishing again will not restore them")
		assert.Contains(t, errOut.String(), "Cancelled.")
		assert.Equal(t, []string{
			"DELETE /api/v1/carddav/publications/11",
			"GET /api/v1/carddav/publications/11",
		}, *requests)
	})

	t.Run("interactive confirm pins etag and re-prompts if synced card changed", func(t *testing.T) {
		orig := cardDAVInputIsTerminal
		cardDAVInputIsTerminal = func(io.Reader) bool { return true }
		t.Cleanup(func() { cardDAVInputIsTerminal = orig })

		var requests []string
		getCount := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/carddav/publications/11":
				getCount++
				if getCount == 1 {
					_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"},"unsaved_card_details":["note"],"unsaved_card_details_etag":"\"etag-1\""}`))
					return
				}
				_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"},"unsaved_card_details":["birthday","note"],"unsaved_card_details_etag":"\"etag-2\""}`))
			case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/carddav/publications/11":
				if r.URL.Query().Get("discard_unsaved_details") == "true" && r.URL.Query().Get("expected_card_etag") == `"etag-2"` {
					_, _ = w.Write([]byte(`{"person_id":11,"state":"unpublished","desired":false,"address_book":{"id":9,"name":"Personal"}}`))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Unpublishing deletes card details that msgvault does not keep in this profile: birthday, note."}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)

		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		var out, errOut bytes.Buffer
		cmd := newPersonCardDAVCommand("unpublish", false)
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader("yes\nyes\n"))
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"11"})
		require.NoError(t, cmd.Execute())
		assert.Contains(t, errOut.String(), "The synced card changed while waiting for confirmation.")
		assert.Contains(t, errOut.String(), "birthday, note")
		assert.Contains(t, out.String(), "Person 11 CardDAV publication updated")
		assert.Equal(t, []string{
			"DELETE /api/v1/carddav/publications/11",
			"GET /api/v1/carddav/publications/11",
			"DELETE /api/v1/carddav/publications/11?discard_unsaved_details=true&expected_card_etag=%22etag-1%22",
			"GET /api/v1/carddav/publications/11",
			"DELETE /api/v1/carddav/publications/11?discard_unsaved_details=true&expected_card_etag=%22etag-2%22",
		}, requests)
	})

	t.Run("refuses older 9.0.0 daemon before issuing delete", func(t *testing.T) {
		previousCheck := remoteAPISchemaCheckEnabled
		remoteAPISchemaCheckEnabled = true
		t.Cleanup(func() { remoteAPISchemaCheckEnabled = previousCheck })

		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/health" {
				_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"9.0.0"}`))
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(server.Close)

		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		cmd := newPersonCardDAVCommand("unpublish", false)
		cmd.SetContext(testCtx)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"11"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "9.0.0")
		assert.Equal(t, []string{"GET /api/v1/health"}, requests)
	})
}

func TestCardDAVResolveKeepLocalWarnsAndConfirmsUnsavedCardDetails(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *[]string) {
		t.Helper()
		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/carddav/conflicts/7":
				_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"review_revision":3,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"deleted","emails":[],"phones":[]},"remote":{"state":"present","display_name":"Remote Alice","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"unsaved_card_details":["birthday","note"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/carddav/conflicts/7/resolve":
				var body struct {
					Choice                 string `json:"choice"`
					ExpectedReviewRevision *int64 `json:"expected_review_revision"`
					DiscardUnsavedDetails  bool   `json:"discard_unsaved_details"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if body.Choice == "keep_local" && body.DiscardUnsavedDetails && body.ExpectedReviewRevision != nil && *body.ExpectedReviewRevision == 3 {
					_, _ = w.Write([]byte(`{"id":7,"status":"resolved","resolution":"keep_local"}`))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Keeping the local version deletes card details that msgvault does not keep in this profile: birthday, note."}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)
		return server, &requests
	}

	t.Run("non-interactive fails without --yes and names details", func(t *testing.T) {
		server, requests := newServer(t)
		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		cmd := newCardDAVCmd()
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader("y\n"))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"conflicts", "resolve", "7", "keep_local"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "birthday, note")
		assert.Contains(t, err.Error(), "--yes")
		assert.Equal(t, []string{
			"POST /api/v1/carddav/conflicts/7/resolve",
			"GET /api/v1/carddav/conflicts/7",
		}, *requests)
	})

	t.Run("non-interactive succeeds with --yes and pins review revision", func(t *testing.T) {
		server, requests := newServer(t)
		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		cmd := newCardDAVCmd()
		cmd.SetContext(testCtx)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"conflicts", "resolve", "7", "keep_local", "--yes"})
		require.NoError(t, cmd.Execute())
		assert.Equal(t, []string{
			"GET /api/v1/carddav/conflicts/7",
			"POST /api/v1/carddav/conflicts/7/resolve",
		}, *requests)
	})

	t.Run("interactive confirm re-prompts if conflict revision changes", func(t *testing.T) {
		orig := cardDAVInputIsTerminal
		cardDAVInputIsTerminal = func(io.Reader) bool { return true }
		t.Cleanup(func() { cardDAVInputIsTerminal = orig })

		getCount := 0
		var seenRevisions []int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/carddav/conflicts/7":
				getCount++
				if getCount == 1 {
					_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"review_revision":3,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"deleted","emails":[],"phones":[]},"remote":{"state":"present","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"unsaved_card_details":["note"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"review_revision":4,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"deleted","emails":[],"phones":[]},"remote":{"state":"present","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"unsaved_card_details":["birthday","note"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/carddav/conflicts/7/resolve":
				var body struct {
					ExpectedReviewRevision *int64 `json:"expected_review_revision"`
					DiscardUnsavedDetails  bool   `json:"discard_unsaved_details"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if body.ExpectedReviewRevision != nil {
					seenRevisions = append(seenRevisions, *body.ExpectedReviewRevision)
				}
				if body.DiscardUnsavedDetails && body.ExpectedReviewRevision != nil && *body.ExpectedReviewRevision == 4 {
					_, _ = w.Write([]byte(`{"id":7,"status":"resolved","resolution":"keep_local"}`))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Keeping the local version deletes card details that msgvault does not keep in this profile: birthday, note."}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(server.Close)

		home := t.TempDir()
		testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
		var errOut bytes.Buffer
		cmd := newCardDAVCmd()
		cmd.SetContext(testCtx)
		cmd.SetIn(strings.NewReader("yes\nyes\n"))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"conflicts", "resolve", "7", "keep_local"})
		require.NoError(t, cmd.Execute())
		assert.Contains(t, errOut.String(), "The synced card changed while waiting for confirmation.")
		assert.Contains(t, errOut.String(), "birthday, note")
		assert.Equal(t, []int64{3, 4}, seenRevisions)
	})
}
