package carddavcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func testCommands(url string) Commands {
	return Commands{
		Open: func(ctx context.Context) (*daemonclient.Client, error) {
			return daemonclient.New(daemonclient.Config{Context: ctx, URL: url, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
		},
	}
}

func TestCardDAVCommandsExposeSafeOperatorSurface(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)

	var commands Commands
	add := commands.Add()
	assertions.Nil(add.Flags().Lookup("password"), "passwords must never be accepted on argv")

	authorize, _, err := commands.Manage().Find([]string{"authorize-microsoft"})
	require.NoError(err)
	assertions.Nil(authorize.Flags().Lookup("schedule"), "sign-in must not change a saved connection")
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
	commands := testCommands(server.URL)

	var stdout bytes.Buffer
	cmd := commands.Manage()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"conflicts", "show", "7"})
	require.NoError(cmd.ExecuteContext(t.Context()))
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
	commands := testCommands(server.URL)

	var stdout bytes.Buffer
	cmd := commands.Manage()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"books"})
	require.NoError(cmd.ExecuteContext(t.Context()))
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

	commands := testCommands(server.URL)
	var stdout bytes.Buffer
	cmd := commands.Sync()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--full"})
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	assertions.True(full)
	assertions.Equal("CardDAV sync: 1 books, 2 created, 3 updated, 4 removed\n2 CardDAV binding conflicts archive-wide at this run. Run msgvault carddav bind-participants --dry-run for details.\n", stdout.String())
	conflicts = 0
	stdout.Reset()
	cmd = commands.Sync()
	cmd.SetOut(&stdout)
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	assertions.Equal("CardDAV sync: 1 books, 2 created, 3 updated, 4 removed\n", stdout.String())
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
			commands := testCommands(server.URL)
			var out bytes.Buffer
			command := commands.Manage()
			command.SetOut(&out)
			args := []string{"bind-participants"}
			if undo {
				args = append(args, "--undo")
			} else {
				args = append(args, "--dry-run")
			}
			command.SetArgs(args)
			require.NoError(command.ExecuteContext(t.Context()))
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
