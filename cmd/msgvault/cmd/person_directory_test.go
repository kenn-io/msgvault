package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func personDirectoryTestResponse(t *testing.T, status int, payload string) (<-chan *http.Request, context.Context) {
	t.Helper()
	requests := make(chan *http.Request, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, fmt.Sprintf(`{"status":"ok","api_schema_version":%q}`, api.APISchemaVersion))
			return
		}
		requests <- r
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	return requests, testCtx
}

func runPersonDirectoryCommand(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault", SilenceErrors: true, SilenceUsage: true}
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		prepareInvocation(cmd)
		return nil
	}
	localFlag := rootCmd.PersistentFlags().Lookup("local")
	savedValue := localFlag.Value.String()
	savedChanged := localFlag.Changed
	_ = localFlag.Value.Set(localFlag.DefValue)
	localFlag.Changed = false
	t.Cleanup(func() {
		_ = localFlag.Value.Set(savedValue)
		localFlag.Changed = savedChanged
	})
	root.PersistentFlags().AddFlag(localFlag)
	person := &cobra.Command{Use: personValue}
	person.AddCommand(newPersonDirectoryCommand())
	root.AddCommand(person)
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{personValue, "directory"}, args...))
	err := root.ExecuteContext(ctx)
	return output.String(), err
}

func TestPersonDirectoryCommandMapsDirectoryQueryParameters(t *testing.T) {
	cfg := testConfigValue()
	_ = cfg

	for _, tc := range []struct {
		name string
		args []string
		want url.Values
	}{
		{name: "default recent ordering", want: url.Values{"sort": {"last_contact_desc"}}},
		{name: "organization scope and page size", args: []string{"--organization-id", "13", "--organization", "Example Cooperative", "--category", "colleague", "--contact-state", "active", "--limit", "2"}, want: url.Values{"organization_id": {"13"}, "organization": {"Example Cooperative"}, "category": {"colleague"}, "contact_state": {"active"}, "limit": {"2"}, "sort": {"last_contact_desc"}}},
		{
			name: "saved name and literal address",
			args: []string{"--query", "Curated École", "--address", `ÉCOLE+%_\&@example.test`},
			want: url.Values{"q": {"Curated École"}, "address": {`ÉCOLE+%_\&@example.test`}, "sort": {"last_contact_desc"}},
		},
		{
			name: "date boundary 2026-06-01T00:00:00Z",
			args: []string{
				"--last-contact-after", "2026-06-01", "--last-contact-before", "2026-07-01",
				"--sort", "last_contact_asc", "--cursor", "opaque+/=&% cursor",
			},
			want: url.Values{
				"last_contact_after": {"2026-06-01T00:00:00Z"}, "last_contact_before": {"2026-07-01T00:00:00Z"},
				"sort": {"last_contact_asc"}, "cursor": {"opaque+/=&% cursor"},
			},
		},
		{
			name: "offset and fractional timestamps",
			args: []string{
				"--last-contact-after", "2026-06-01T02:30:00.123456789+02:30",
				"--last-contact-before", "2026-06-02T01:00:00.5-04:00", "--sort", "name",
			},
			want: url.Values{
				"last_contact_after":  {"2026-06-01T00:00:00.123456789Z"},
				"last_contact_before": {"2026-06-02T05:00:00.5Z"}, "sort": {"name"},
			},
		},
		{
			name: "empty optional values",
			args: []string{"--last-contact-after=", "--last-contact-before=", "--sort=", "--cursor=", "--query=", "--address= "},
			want: url.Values{"sort": {"last_contact_desc"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			requests, testCtx := personDirectoryTestResponse(t, http.StatusOK, `{"people":[]}`)
			output, err := runPersonDirectoryCommand(testCtx, t, append(tc.args, "--json")...)
			require.NoError(err)
			require.Len(requests, 1)
			request := <-requests
			assert.Equal(http.MethodGet, request.Method)
			assert.Equal("/api/v1/people/directory", request.URL.Path)
			assert.Equal(tc.want, request.URL.Query())
			assert.JSONEq(`{"people":[]}`, output)
		})
	}
	for _, flag := range []string{"--last-contact-after", "--last-contact-before"} {
		for _, invalid := range []string{"yesterday", "2026-02-30", "2026-06-01T25:00:00Z"} {
			t.Run(flag+"="+invalid, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				requests, testCtx := personDirectoryTestResponse(t, http.StatusOK, `{"people":[]}`)
				output, err := runPersonDirectoryCommand(testCtx, t, flag, invalid, "--json")
				require.ErrorContains(err, flag+": must be YYYY-MM-DD or RFC3339")
				assert.Empty(requests)
				assert.Empty(output)
				cfg = nil
				_, err = runPersonDirectoryCommand(testCtx, t, flag, invalid)
				assert.ErrorContains(err, flag+": must be YYYY-MM-DD or RFC3339")
			})
		}
	}
}

func TestPersonDirectoryCommandForwardsCursorAndPrintsNextCursor(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const cursor = "opaque+/=&% cursor"
	var cursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/people/directory", r.URL.Path)
		cursors = append(cursors, r.URL.Query().Get("cursor"))
		w.Header().Set("Content-Type", "application/json")
		if len(cursors) == 1 {
			_, _ = io.WriteString(w, `{"people":[],"next_cursor":"`+cursor+`"}`)
		} else {
			_, _ = io.WriteString(w, `{"people":[]}`)
		}
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	first, err := runPersonDirectoryCommand(testCtx, t)
	require.NoError(err)
	assert.Contains(first, "Next cursor: "+cursor+"\n")
	second, err := runPersonDirectoryCommand(testCtx, t, "--cursor", cursor)
	require.NoError(err)
	assert.NotContains(second, "Next cursor")
	assert.Equal([]string{"", cursor}, cursors)
}

const personDirectoryCLIPayload = `{
	"people": [
		{
			"id": 9007199254740993, "revision": 9007199254740995, "display_name": "Zulu Example",
			"vcard_uid": "person-9007199254740993", "carddav_bindings": [],
			"categories": ["friend", "colleague"], "organizations": ["Example Org", "Test Org"],
			"contact_state": "active", "primary_channel": "email",
			"last_contact_at": "2026-06-01T12:34:56.123456789+02:00"
		},
		{"id": 7, "revision": 9, "vcard_uid": "person-7", "carddav_bindings": [],
			"categories": [], "organizations": [], "contact_state": "inactive"}
	],
	"next_cursor": "opaque+/=&% cursor"
}`

func TestPersonDirectoryCommandJSONPreservesAbsentLastContact(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{name: "full envelope", payload: personDirectoryCLIPayload},
		{name: "empty page without cursor", payload: `{"people":[]}`},
		{name: "present empty cursor", payload: `{"people":[],"next_cursor":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			_, testCtx := personDirectoryTestResponse(t, http.StatusOK, tc.payload)
			output, err := runPersonDirectoryCommand(testCtx, t, "--json")
			require.NoError(err)
			decode := func(raw string) any {
				decoder := json.NewDecoder(strings.NewReader(raw))
				decoder.UseNumber()
				var value any
				require.NoError(decoder.Decode(&value))
				return value
			}
			assert.Equal(decode(tc.payload), decode(output))
		})
	}
}

func TestPersonDirectoryCommandHumanOutputShowsRecentContactFields(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	_, testCtx := personDirectoryTestResponse(t, http.StatusOK, personDirectoryCLIPayload)
	savedJSON := personJSON
	personJSON = true
	t.Cleanup(func() { personJSON = savedJSON })
	output, err := runPersonDirectoryCommand(testCtx, t)
	require.NoError(err)
	assert.True(personJSON)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	require.Len(lines, 4)
	columns := regexp.MustCompile(` {2,}`)
	assert.Equal([]string{"ID", "DISPLAY NAME", "LIST", "LAST CONTACT", "DUE", "STATUS"}, columns.Split(lines[0], -1))
	assert.Equal([]string{"9007199254740993", "Zulu Example", "-", "2026-06-01T10:34:56Z", "-", "unknown"}, columns.Split(lines[1], -1))
	assert.Equal([]string{"7", "-", "-", "-", "-", "unknown"}, columns.Split(lines[2], -1))
	assert.Equal("Next cursor: opaque+/=&% cursor", lines[3])
}

func TestPersonDirectoryCommandSanitizesDaemonSuppliedText(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const payload = `{
		"people": [{
			"id": 7, "revision": 9, "display_name": "\u001b[31mAlice\u001b[0m\r\n\u0007\u009b Example",
			"vcard_uid": "", "carddav_bindings": [],
			"categories": [], "organizations": [], "contact_state": "active"
		}],
		"next_cursor": "\u001b]8;;https://example.test\u0007opaque\u001b]8;;\u0007\u001b[31m-cursor\u001b[0m\r\n"
	}`
	_, testCtx := personDirectoryTestResponse(t, http.StatusOK, payload)
	output, err := runPersonDirectoryCommand(testCtx, t)
	require.NoError(err)
	for _, control := range []string{"\x1b", "\r", "\a", "\u009b"} {
		assert.NotContains(output, control)
	}
	assert.NotContains(output, "https://example.test")
	assert.Contains(strings.Join(strings.Fields(output), " "), "Alice Example")
	assert.True(strings.HasSuffix(strings.TrimSpace(output), "Next cursor: opaque-cursor"))
	assert.Len(strings.Split(strings.TrimSpace(output), "\n"), 3)
	jsonOutput, err := runPersonDirectoryCommand(testCtx, t, "--json")
	require.NoError(err)
	assert.JSONEq(payload, jsonOutput)
}

func personDirectoryLocalTestDaemon(t *testing.T, handler http.HandlerFunc) *config.Config {
	t.Helper()
	localCfg := lifecycleTestConfig(t.TempDir())
	localCfg.Server.APIKey = "local-directory-secret"
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, localCfg.Server.APIKey, r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/api/v1/people/directory", handler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	runtime := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(localCfg.Server.APIKey))
	runtime.Record.Metadata[runtimeShutdownToken] = "local-directory-runtime-token"
	_, err := daemonRuntimeStore(localCfg.Data.DataDir).Write(runtime.Record)
	require.NoError(t, err)
	return localCfg
}

func TestPersonDirectoryCLIDaemonRouting(t *testing.T) {
	for _, mode := range []string{"configured remote", "local default", "local override", "unreachable remote"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var localRequests, remoteRequests, starts atomic.Int32
			handler := func(key string, count *atomic.Int32) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					count.Add(1)
					assert.Equal(http.MethodGet, r.Method)
					assert.Equal("/api/v1/people/directory", r.URL.Path)
					assert.Equal(apiprotocol.ClientClassCLI, r.Header.Get(apiprotocol.ClientClassHeader))
					assert.Equal(key, r.Header.Get("X-Api-Key"))
					assert.Equal("application/json", r.Header.Get("Accept"))
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"people":[]}`)
				}
			}
			localCfg := personDirectoryLocalTestDaemon(t, handler("local-directory-secret", &localRequests))
			remote := httptest.NewServer(handler("remote-directory-secret", &remoteRequests))
			t.Cleanup(remote.Close)
			if mode != "local default" {
				localCfg.Remote = config.RemoteConfig{URL: remote.URL, APIKey: "remote-directory-secret", AllowInsecure: true}
			}
			testCtx := withStoreResolverConfig(t, localCfg)
			stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
				starts.Add(1)
				return nil, errors.New("unexpected daemon start")
			})
			args := []string{"--json"}
			if mode == "local override" {
				args = append(args, "--local")
			}
			if mode == "unreachable remote" {
				remote.Close()
			}
			output, err := runPersonDirectoryCommand(testCtx, t, args...)
			switch mode {
			case "unreachable remote":
				require.Error(err)
				assert.Empty(output)
				assert.Zero(localRequests.Load())
				assert.Zero(remoteRequests.Load())
			case "configured remote":
				require.NoError(err)
				assert.Zero(localRequests.Load())
				assert.Equal(int32(1), remoteRequests.Load())
			default:
				require.NoError(err)
				assert.Equal(int32(1), localRequests.Load())
				assert.Zero(remoteRequests.Load())
			}
			assert.Zero(starts.Load())
		})
	}
}

func TestPersonDirectoryCLICancellation(t *testing.T) {
	for _, mode := range []string{"remote", "local"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			started := make(chan struct{})
			canceled := make(chan struct{})
			var localRequests atomic.Int32
			handler := func(_ http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(canceled)
			}
			localHandler := handler
			if mode == "remote" {
				localHandler = func(w http.ResponseWriter, _ *http.Request) {
					localRequests.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"people":[]}`)
				}
			}
			localCfg := personDirectoryLocalTestDaemon(t, localHandler)
			if mode == "remote" {
				remote := httptest.NewServer(http.HandlerFunc(handler))
				t.Cleanup(remote.Close)
				localCfg.Remote = config.RemoteConfig{URL: remote.URL, AllowInsecure: true}
			}
			testCtx := withStoreResolverConfig(t, localCfg)
			ctx, cancel := context.WithTimeout(testCtx, 30*time.Second)
			defer cancel()
			go func() {
				select {
				case <-started:
					cancel()
				case <-ctx.Done():
				}
			}()
			output, err := runPersonDirectoryCommand(ctx, t, "--json")
			require.ErrorIs(err, context.Canceled)
			assert.Empty(output)
			select {
			case <-canceled:
			case <-time.After(30 * time.Second):
				require.FailNow("daemon did not observe request cancellation")
			}
			assert.Zero(localRequests.Load())
		})
	}
}

func TestPersonDirectoryCommandRejectsInvalidSortBeforeRequest(t *testing.T) {
	assert := assert.New(t)
	requests, testCtx := personDirectoryTestResponse(t, http.StatusOK, `{"people":[]}`)
	output, err := runPersonDirectoryCommand(testCtx, t, "--sort", "oldest", "--json")
	require.ErrorContains(t, err, "--sort: must be name, last_contact_desc, last_contact_asc, most_overdue, or next_due")
	assert.Empty(requests)
	assert.Empty(output)

	state := invocationFromContext(testCtx)
	require.NotNil(t, state)
	state.cfg = nil
	_, err = runPersonDirectoryCommand(testCtx, t, "--sort", "oldest")
	assert.ErrorContains(err, "--sort:")
}

func TestPersonDirectoryCommandReturnsDaemonQueryErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		query  url.Values
		status int
		code   string
	}{
		{
			name: "inverted range",
			args: []string{"--last-contact-after", "2026-07-01", "--last-contact-before", "2026-06-01"},
			query: url.Values{
				"sort": {"last_contact_desc"}, "last_contact_after": {"2026-07-01T00:00:00Z"},
				"last_contact_before": {"2026-06-01T00:00:00Z"},
			},
			status: http.StatusBadRequest, code: "invalid_query",
		},
		{
			name: "invalid cursor", args: []string{"--cursor", "not-a-cursor"},
			query:  url.Values{"sort": {"last_contact_desc"}, "cursor": {"not-a-cursor"}},
			status: http.StatusBadRequest, code: "invalid_cursor",
		},
		{
			name: "stale projection", query: url.Values{"sort": {"last_contact_desc"}},
			status: http.StatusServiceUnavailable, code: "directory_projection_stale",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			requests, testCtx := personDirectoryTestResponse(t, tc.status, `{"error":"`+tc.code+`","message":"Daemon rejected Directory query"}`)
			output, err := runPersonDirectoryCommand(testCtx, t, append(tc.args, "--json")...)
			var apiErr *daemonclient.APIError
			require.ErrorAs(err, &apiErr)
			assert.Equal(tc.status, apiErr.Status)
			assert.Equal(tc.code, apiErr.Code)
			assert.Equal("Daemon rejected Directory query", apiErr.Message)
			assert.Empty(output)
			require.Len(requests, 1)
			assert.Equal(tc.query, (<-requests).URL.Query())
		})
	}
}

func TestPersonDirectoryCommandReturnsResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		payload string
	}{
		{name: "missing route", status: http.StatusNotFound, payload: `{"error":"not_found","message":"Route unavailable"}`},
		{name: "malformed response", status: http.StatusOK, payload: `{"people":`},
		{name: "invalid timestamp", status: http.StatusOK, payload: `{"people":[{"last_contact_at":"\u001b[31mnow"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests, testCtx := personDirectoryTestResponse(t, tc.status, tc.payload)
			output, err := runPersonDirectoryCommand(testCtx, t, "--json")
			require.Error(t, err)
			assert.Empty(t, output)
			assert.Len(t, requests, 1)
		})
	}
}

func TestPersonDirectoryCadence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			_, _ = io.WriteString(w, fmt.Sprintf(`{"status":"ok","api_schema_version":%q}`, api.APISchemaVersion))
			return
		}
		assert.Equal("due", r.URL.Query().Get("cadence"))
		assert.Equal("7", r.URL.Query().Get("due_within_days"))
		assert.Equal("most_overdue", r.URL.Query().Get("sort"))
		_, _ = io.WriteString(w, `{"people":[]}`)
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	_, err := runPersonDirectoryCommand(ctx, t, "--cadence", "due", "--due-within-days", "7", "--sort", "most_overdue")
	require.NoError(err)
	for _, args := range [][]string{{"--due-within-days", "7"}, {"--cadence", "due", "--due-within-days", "-1"}, {"--cadence", "bad"}} {
		_, err := runPersonDirectoryCommand(ctx, t, args...)
		require.Error(err)
	}
}

func TestPersonDirectoryCadenceHumanColumns(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	_, ctx := personDirectoryTestResponse(t, http.StatusOK, `{"people":[{"id":7,"display_name":"Cadence Example","cadence":{"list":"A","frequency_days":21,"status":"overdue","stale":false,"due_at":"2026-08-01T00:00:00Z"}}]}`)
	output, err := runPersonDirectoryCommand(ctx, t)
	require.NoError(err)
	assert.Contains(output, "LIST")
	assert.Contains(output, "DUE")
	assert.Contains(output, "STATUS")
	assert.Contains(output, "overdue")
	assert.Regexp(`Cadence Example\s+A\s+`, output)
}

func TestPersonDirectoryLocation(t *testing.T) {
	requests, ctx := personDirectoryTestResponse(t, http.StatusOK, `{"location":{"near_latitude":43.65,"near_longitude":-79.38,"radius_km":40},"location_coverage":{"total":3,"matched":1,"no_coordinates":2},"people":[{"id":7,"display_name":"Alex","location_matches":[{"locality":"King City","region":"Ontario","country_code":"CA","distance_km":33.1234,"kind":"home","presence":"open"}]}]}`)
	output, err := runPersonDirectoryCommand(ctx, t, "--near", "43.65,-79.38", "--radius-km", "40", "--present-from", "2020-03-01", "--present-until", "2020-03-31")
	require.NoError(t, err)
	assert.Equal(t, url.Values{"sort": {"last_contact_desc"}, "near_latitude": {"43.65"}, "near_longitude": {"-79.38"}, "radius_km": {"40"}, "present_from": {"2020-03-01T00:00:00Z"}, "present_until": {"2020-03-31T23:59:59.999999999Z"}}, (<-requests).URL.Query())
	for _, want := range []string{"LOCALITY", "DIST", "King City, Ontario, CA", "33.1 km", "2 missing coordinates"} {
		assert.Contains(t, output, want)
	}
	_, err = runPersonDirectoryCommand(ctx, t, "--locality", "Toronto", "--region", "Ontario", "--country", "CA", "--json")
	require.NoError(t, err)
	assert.Equal(t, url.Values{"sort": {"last_contact_desc"}, "locality": {"Toronto"}, "region": {"Ontario"}, "country": {"CA"}}, (<-requests).URL.Query())
	for _, args := range [][]string{{"--near", "0"}, {"--near", "0,0"}, {"--radius-km", "40"}, {"--locality", "Toronto", "--present-from", "2020-03-01"}, {"--near", "0,0", "--radius-km", "40", "--locality", "Toronto"}} {
		_, err = runPersonDirectoryCommand(ctx, t, args...)
		require.Error(t, err, args)
	}
	assert.Empty(t, requests)
}

func TestPersonDirectoryLocationRejectsOldDaemon(t *testing.T) {
	healthRequests, ctx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","api_schema_version":"5.124.0"}`)
	})
	out, err := runPersonDirectoryCommand(ctx, t, "--locality", "Toronto")
	require.ErrorContains(t, err, "older than this CLI")
	assert.Equal(t, int32(1), healthRequests.Load())
	assert.Empty(t, out)
}

func TestPersonDirectoryAmbiguousLocality(t *testing.T) {
	_, ctx := personDirectoryTestResponse(t, http.StatusBadRequest, `{"error":"ambiguous_locality","message":"Multiple places match this locality. Specify region or country to narrow the search."}`)
	out, err := runPersonDirectoryCommand(ctx, t, "--locality", "Toronto")
	require.ErrorContains(t, err, "region or country")
	assert.Empty(t, out)
}
