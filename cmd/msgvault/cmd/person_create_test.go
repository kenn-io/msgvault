package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonCreateCLIReportsPublishFailureWithRetry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var creates, publishes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/people/create":
			creates++
			var input map[string]any
			if !assert.NoError(json.NewDecoder(r.Body).Decode(&input)) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			assert.Equal("Alex Example", input["name"])
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7,"display_name":"Alex Example","vcard_uid":"new-person","revision":1,"participant_ids":[],"created_at":"2026-10-08T12:00:00Z","updated_at":"2026-10-08T12:00:00Z"}`))
		case "/api/v1/carddav/publications/7":
			publishes++
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"carddav_inference_review_required","message":"Preview and approve publication"}`))
		default:
			assert.Fail("unexpected path", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, APIKey: "test-key", AllowInsecure: true}})
	for _, publish := range []bool{false, true} {
		command := newPersonCreateCommand()
		command.SetContext(testCtx)
		var out bytes.Buffer
		command.SetOut(&out)
		args := []string{"--name", "Alex Example", "--email", "alex@example.com:work", "--phone", "+12025550123:cell", "--json"}
		if publish {
			args = append(args, "--publish")
		}
		command.SetArgs(args)
		err := command.Execute()
		if publish {
			require.Error(err)
			assert.Contains(err.Error(), "person 7 was created")
			assert.Contains(err.Error(), "person publish 7")
		} else {
			require.NoError(err)
		}
		assert.Contains(out.String(), `"id":7`)
	}
	command := newPersonCreateCommand()
	command.SetContext(testCtx)
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"--name", "Alex Example", "--publish"})
	err := command.Execute()
	require.Error(err)
	assert.Equal(1, bytes.Count(out.Bytes(), []byte("Created person 7")))
	assert.NotContains(err.Error(), "person 7 was created")
	assert.Contains(err.Error(), "CardDAV publication failed")
	assert.Contains(err.Error(), "person publish 7")
	assert.Contains(err.Error(), "--preview and --approve")
	assert.Equal(3, creates)
	assert.Equal(2, publishes)
}

func TestPersonCreateCLIProductionAdapter(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	serverCfg := &config.Config{Server: config.ServerConfig{APIKey: "test-key"}}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: serverCfg, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: httpServer.URL, APIKey: "test-key", AllowInsecure: true}})
	command := newPersonCreateCommand()
	command.SetContext(testCtx)
	command.SetOut(io.Discard)
	command.SetArgs([]string{"--name", "Alex Example", "--email", "alex@example.com:work", "--note", "Met at a conference"})
	require.NoError(command.Execute())
	people, err := st.ListPersonsContext(t.Context())
	require.NoError(err)
	require.Len(people, 1)
	assert.Empty(people[0].ParticipantIDs)
	points, err := st.ListPersonContactPointsContext(t.Context(), people[0].ID, true)
	require.NoError(err)
	require.Len(points, 1)
	assert.Equal("alex@example.com", points[0].NormalizedValue)
	duplicate := newPersonCreateCommand()
	duplicate.SetContext(testCtx)
	duplicate.SetOut(io.Discard)
	duplicate.SetArgs([]string{"--name", "Duplicate", "--email", "ALEX@example.com"})
	require.ErrorContains(duplicate.Execute(), "matches person")
}

func TestParsePersonCreateContacts(t *testing.T) {
	for _, tc := range []struct {
		raw, value, kind string
	}{
		{"alex@example.com", "alex@example.com", ""},
		{"alex@example.com:work", "alex@example.com", "work"},
		{"+12025550123", "+12025550123", ""},
		{"+12025550123:cell", "+12025550123", "cell"},
		{"+1 (202) 555-0123:x-assistant", "+1 (202) 555-0123", "x-assistant"},
	} {
		got := parsePersonCreateContacts([]string{tc.raw})
		require.Len(t, got, 1, tc.raw)
		assert.Equal(t, tc.value, got[0].Value, tc.raw)
		assert.Equal(t, tc.kind, got[0].Type, tc.raw)
	}
}

func TestPersonCreateCLIRejectsTitleWithoutOrg(t *testing.T) {
	command := newPersonCreateCommand()
	command.SetContext(t.Context())
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--name", "Alex Example", "--title", "Engineer"})
	require.ErrorContains(t, command.Execute(), "title requires org")
}

func TestPersonCreateCLIIfExistsPublishBoundary(t *testing.T) {
	for _, status := range []string{"created", "matched_existing"} {
		t.Run(status, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var publishes int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"5.26.0"}`))
				case "/api/v1/people/create":
					var input map[string]any
					if !assert.NoError(json.NewDecoder(r.Body).Decode(&input)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					assert.Equal("return", input["if_exists"])
					code, basis := http.StatusCreated, `[]`
					if status == "matched_existing" {
						code = http.StatusOK
						basis = `[{"kind":"email","value":"alex@example.test","matched":"contact_point","person_id":12,"participant_id":null}]`
					}
					w.WriteHeader(code)
					_, _ = fmt.Fprintf(w, `{"id":12,"display_name":"Alex Example","vcard_uid":"existing-person","revision":1,"participant_ids":[],"created_at":"2026-10-08T12:00:00Z","updated_at":"2026-10-08T12:00:00Z","ensure":{"status":%q,"match_basis":%s,"unapplied_contacts":[]}}`, status, basis)
				case "/api/v1/carddav/publications/12":
					publishes++
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"error":"carddav_inference_review_required","message":"Preview and approve publication"}`))
				default:
					assert.Fail("unexpected path", r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)
			home := t.TempDir()
			ctx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, APIKey: "test-key", AllowInsecure: true}})
			cmd := newPersonCreateCommand()
			silenceUsageInRunE(cmd)
			cmd.SetContext(ctx)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--name", "Ignored Name", "--email", "alex@example.test", "--if-exists", "return", "--publish"})
			err := cmd.Execute()
			if status == "created" {
				require.ErrorContains(err, "publication failed")
				assert.Equal(1, publishes)
			} else {
				require.NoError(err)
				assert.Equal("Matched person 12 (Alex Example) by email alex@example.test\n", out.String())
				assert.Zero(publishes)
			}
		})
	}
}

func TestPersonCreateCLIIfExistsProduction(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "test-key"}}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	home := t.TempDir()
	ctx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Remote: config.RemoteConfig{URL: server.URL, APIKey: "test-key", AllowInsecure: true}})
	run := func(email string) (map[string]any, error) {
		command := newPersonCreateCommand()
		silenceUsageInRunE(command)
		command.SetContext(ctx)
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(io.Discard)
		command.SetArgs([]string{"--name", "Alex Example", "--email", email, "--if-exists", "return", "--json"})
		err := command.Execute()
		var body map[string]any
		require.NoError(json.Unmarshal(out.Bytes(), &body))
		if err != nil {
			return body, fmt.Errorf("execute person create: %w", err)
		}
		return body, nil
	}
	first, err := run("alex@example.test")
	require.NoError(err)
	firstEnsure, ok := first["ensure"].(map[string]any)
	require.True(ok)
	assert.Equal("created", firstEnsure["status"])
	second, err := run("alex@example.test")
	require.NoError(err)
	assert.Equal(first["id"], second["id"])
	secondEnsure, ok := second["ensure"].(map[string]any)
	require.True(ok)
	assert.Equal("matched_existing", secondEnsure["status"])
	_, err = st.EnsureParticipant("observed@example.test", "Observed Example", "example.test")
	require.NoError(err)
	conflict, err := run("observed@example.test")
	require.ErrorContains(err, "person_matches_participant")
	assert.Equal("person_matches_participant", conflict["error"])
	assert.Contains(conflict["details"], "next")
}

func TestPersonCreateCLIIfExistsRejectsInvalid(t *testing.T) {
	cmd := newPersonCreateCommand()
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--name", "Alex Example", "--if-exists", "bogus"})
	require.ErrorContains(t, cmd.Execute(), "if_exists must be error or return")
}

func TestPersonCreateGitHubForwardsToDaemon(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal(t, []string{"person", "create", "--github=Octo-Cat", "--if-exists=return"}, req.Args)
	}, `{"type":"complete"}`)
	root := &cobra.Command{Use: "msgvault"}
	parent := &cobra.Command{Use: "person"}
	command := newPersonCreateCommand()
	root.AddCommand(parent)
	parent.AddCommand(command)
	root.SetArgs([]string{"person", "create", "--github", "Octo-Cat", "--if-exists", "return"})
	require.NoError(t, root.ExecuteContext(configureRemoteDaemonForTest(t, server.URL)))
	assert.Equal(t, 1, int(requests.Load()))
}

func TestPersonCreateGitHubRejectsOtherContentFlags(t *testing.T) {
	for _, flags := range [][]string{
		{"--name", "Alex Example"}, {"--email", "alex@example.com"}, {"--phone", "+12025550123"},
		{"--org", "Example Org"}, {"--title", "Engineer"}, {"--address", "1 Example Way"},
		{"--note", "note"}, {"--publish"},
	} {
		t.Run(flags[0], func(t *testing.T) {
			server, requests := newDaemonCLIRunnerTestServer(t, nil)
			command := newPersonCreateCommand()
			command.SetContext(configureRemoteDaemonForTest(t, server.URL))
			command.SetErr(io.Discard)
			command.SetArgs(append([]string{"--github", "octo-cat"}, flags...))
			err := command.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "github")
			assert.Contains(t, err.Error(), flags[0][2:])
			assert.Zero(t, requests.Load())
		})
	}
}

func TestPersonCreateGitHubRejectsInvalidLoginBeforeForwarding(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil)
	command := newPersonCreateCommand()
	command.SetContext(configureRemoteDaemonForTest(t, server.URL))
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--github", "../octo"})
	err := command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid GitHub login")
	assert.Zero(t, requests.Load())
}

// githubPersonCreate runs `person create --github` the way the daemon does,
// against a fake GitHub API and a temporary archive.
func githubPersonCreate(t *testing.T, cfg *config.Config, args ...string) (string, error) {
	t.Helper()
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	command := newPersonCreateCommand()
	command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

// fakeGitHubProfiles answers GET /users/<login> in process by replacing
// http.DefaultTransport, which go-github uses when it is given no client. It
// never dials: a request to any other host fails the test, so nothing can fall
// through to a live provider. Callers must not run in parallel.
func fakeGitHubProfiles(t *testing.T, users map[string]string) (requests *int) {
	t.Helper()
	requests = new(int)
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		if !assert.Equal(t, "api.github.com", req.URL.Host, "unexpected request to %s", req.URL) {
			return nil, fmt.Errorf("blocked request to %s", req.URL.Host)
		}
		*requests++
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/json")
		user, ok := users[strings.TrimPrefix(req.URL.Path, "/users/")]
		if !ok {
			recorder.WriteHeader(http.StatusNotFound)
			user = `{"message":"Not Found"}`
		}
		_, _ = recorder.WriteString(user)
		response := recorder.Result()
		response.Request = req
		return response, nil
	})
	t.Setenv(config.DefaultGitHubTokenEnv, "synthetic")
	return requests
}

func githubPersonConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Analytics.AutoBuildCache = false
	return cfg
}

func TestPersonCreateGitHubRequiresToken(t *testing.T) {
	requests := fakeGitHubProfiles(t, map[string]string{"octo-cat": `{"login":"octo-cat","type":"User"}`})
	t.Setenv(config.DefaultGitHubTokenEnv, "")
	_, err := githubPersonCreate(t, githubPersonConfig(t), "--github", "octo-cat")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GitHub token")
	assert.Zero(t, *requests, "no request goes out without a token")
}

func TestPersonCreateGitHubCreatesAndReturnsExisting(t *testing.T) {
	// GitHub resolves a login in any case, so both spellings answer with the profile.
	const profile = `{"login":"Octo-Cat","type":"User","name":"Octo Cat","company":"@Example Org","blog":"cat.example.test"}`
	requests := fakeGitHubProfiles(t, map[string]string{
		"Octo-Cat": profile, "octo-cat": profile,
		"octo-org": `{"login":"octo-org","type":"Organization"}`,
	})
	cfg := githubPersonConfig(t)

	out, err := githubPersonCreate(t, cfg, "--github", "Octo-Cat")
	require.NoError(t, err)
	assert.Equal(t, "Created person 1: Octo Cat\n", out)

	// The login is stored lower-cased and the profile's company and blog reach the card.
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	var login string
	require.NoError(t, st.DB().QueryRowContext(t.Context(),
		`SELECT identifier_value FROM participant_identifiers WHERE identifier_type = 'github'`).Scan(&login))
	assert.Equal(t, "octo-cat", login)
	employments, err := st.ListEmploymentsContext(t.Context(), store.EmploymentFilter{PersonID: 1})
	require.NoError(t, err)
	require.Len(t, employments, 1)
	org, err := st.GetOrganizationContext(t.Context(), employments[0].OrganizationID)
	require.NoError(t, err)
	assert.Equal(t, "Example Org", org.Name)
	points, err := st.ListPersonContactPointsContext(t.Context(), 1, true)
	require.NoError(t, err)
	require.Len(t, points, 2)
	assert.ElementsMatch(t, []string{"https://github.com/Octo-Cat", "https://cat.example.test"}, []string{points[0].OriginalValue, points[1].OriginalValue})

	// A second run finds the same person, whatever the login's case.
	beforeLookup := *requests
	t.Setenv(config.DefaultGitHubTokenEnv, "")
	_, err = githubPersonCreate(t, cfg, "--github", "octo-cat")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already belongs to person 1")
	assert.Contains(t, err.Error(), "--if-exists return")
	out, err = githubPersonCreate(t, cfg, "--github", "octo-cat", "--json")
	require.Error(t, err)
	assert.Contains(t, out, `"error":"person_contact_exists"`)

	out, err = githubPersonCreate(t, cfg, "--github", "octo-cat", "--if-exists", "return")
	require.NoError(t, err)
	assert.Equal(t, "Matched person 1 (Octo Cat)\n", out)

	out, err = githubPersonCreate(t, cfg, "--github", "octo-cat", "--if-exists", "return", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"matched_existing"`)
	assert.Equal(t, beforeLookup, *requests, "existing logins do not require GitHub")

	t.Setenv(config.DefaultGitHubTokenEnv, "synthetic")
	_, err = githubPersonCreate(t, cfg, "--github", "octo-org")
	require.ErrorContains(t, err, "not a person")
	before := *requests
	_, err = githubPersonCreate(t, cfg, "--github", "octo-cat", "--if-exists", "bogus")
	require.ErrorContains(t, err, "if_exists must be error or return")
	assert.Equal(t, before, *requests, "a bad --if-exists is never requested")
}

func TestPersonCreateGitHubReportsLeftOutEmail(t *testing.T) {
	fakeGitHubProfiles(t, map[string]string{
		"octo-cat": `{"login":"octo-cat","type":"User","name":"Octo Cat","email":"shared@example.test"}`,
		"octo-dog": `{"login":"octo-dog","type":"User","email":"shared@example.test"}`,
	})
	cfg := githubPersonConfig(t)
	_, err := githubPersonCreate(t, cfg, "--github", "octo-cat")
	require.NoError(t, err)
	out, err := githubPersonCreate(t, cfg, "--github", "octo-dog")
	require.NoError(t, err)
	assert.Equal(t, "Created person 2: octo-dog\n"+
		"Left out email shared@example.test: another person or participant already holds it\n", out)
}

func TestPersonCreateGitHubReportsLeftOutCompany(t *testing.T) {
	company := strings.Repeat("x", store.MaxPersonCreateOrgLength+1)
	fakeGitHubProfiles(t, map[string]string{
		"octo-cat": fmt.Sprintf(`{"login":"octo-cat","type":"User","company":%q}`, company),
	})
	out, err := githubPersonCreate(t, githubPersonConfig(t), "--github", "octo-cat")
	require.NoError(t, err)
	assert.Contains(t, out, "Left out company "+company)
}
