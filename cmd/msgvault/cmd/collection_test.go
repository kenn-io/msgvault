package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestCollectionListUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	assert := assert.New(t)
	server, requests := collectionHTTPDaemon(t, teamCollectionJSON)
	out := runCollectionHTTPCommand(t, server, "list")

	assert.Equal(int32(1), requests.Load(), "collection endpoint calls")
	assert.Contains(out, "NAME", "table header")
	assert.Contains(out, "Team", "collection row")
	assert.Contains(out, "2", "source count")
	assert.Contains(out, "1,234", "message count")
}

func TestCollectionShowUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	assert := assert.New(t)
	server, requests := collectionHTTPDaemon(t)
	out := runCollectionHTTPCommand(t, server, "show", "Team")

	assert.Equal(int32(1), requests.Load(), "collection endpoint calls")
	assert.Contains(out, "Collection: Team")
	assert.Contains(out, "Description: Team mail")
	assert.Contains(out, "Sources: 2")
	assert.Contains(out, "Messages: 1,234 active (+56 deleted from source)")
	assert.Contains(out, "Created: 2024-01-02 03:04")
	assert.Contains(out, "Personal (id 7)")
	assert.Contains(out, "bob@example.com (id 8)")
}

func TestCollectionCreateUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := collectionHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedAccounts := collectionCreateAccounts
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		collectionCreateAccounts = savedAccounts
	})

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	collectionCreateAccounts = "alice@example.com,bob@example.com"

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:  "create <name>",
		Args: collectionCreateCmd.Args,
		RunE: runCollectionCreate,
	}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"Team"})

	err := cmd.Execute()
	require.NoError(err, "collection create")

	assert.Equal(1, int(requests.Load()), "collection endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Equal("Created collection \"Team\" with 2 source(s).\n", stdout.String())
}

func TestCollectionAddUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := collectionHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedAccounts := collectionAddAccounts
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		collectionAddAccounts = savedAccounts
	})

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	collectionAddAccounts = "alice@example.com,bob@example.com"

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:  "add <name>",
		Args: collectionAddCmd.Args,
		RunE: runCollectionAdd,
	}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"Team"})

	err := cmd.Execute()
	require.NoError(err, "collection add")

	assert.Equal(1, int(requests.Load()), "collection endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Equal("Added 2 source(s) to \"Team\".\n", stdout.String())
}

func TestCollectionRemoveUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := collectionHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedAccounts := collectionRemoveAccounts
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		collectionRemoveAccounts = savedAccounts
	})

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	collectionRemoveAccounts = "alice@example.com,bob@example.com"

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:  "remove <name>",
		Args: collectionRemoveCmd.Args,
		RunE: runCollectionRemove,
	}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"Team"})

	err := cmd.Execute()
	require.NoError(err, "collection remove")

	assert.Equal(1, int(requests.Load()), "collection endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Equal("Removed 2 source(s) from \"Team\".\n", stdout.String())
}

func TestCollectionDeleteUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := collectionHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:  "delete <name>",
		Args: collectionDeleteCmd.Args,
		RunE: runCollectionDelete,
	}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"Team"})

	err := cmd.Execute()
	require.NoError(err, "collection delete")

	assert.Equal(1, int(requests.Load()), "collection endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Equal("Deleted collection \"Team\".\n", stdout.String())
}

func runCollectionHTTPCommand(t *testing.T, server *httptest.Server, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	writeStatsHTTPDaemonRuntime(t, dir, server)
	return runCollectionCommand(t, dir, args...)
}

func runCollectionCommand(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cfg := &config.Config{
		HomeDir: dir,
		Data:    config.DataConfig{DataDir: dir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})
	cmd := cloneCommandDefinition(collectionCmd, "collection")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	child, _, err := cmd.Find(args)
	require.NoError(t, err)
	for _, name := range []string{flagJSON, "accounts"} {
		if flag := child.Flags().Lookup(name); flag != nil {
			previous := flag.Value.String()
			defer func() { assert.NoError(t, flag.Value.Set(previous)) }()
		}
	}
	require.NoError(t, cmd.ExecuteContext(ctx))
	assert.Empty(t, stderr.String())
	return stdout.String()
}

func TestCollectionMutationPathSegments(t *testing.T) {
	dir := t.TempDir()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "alice@example.test")
	require.NoError(t, err)
	team, err := st.CreateCollection("Team", "", []int64{src.ID})
	require.NoError(t, err)
	_, err = st.CreateCollection("sources", "", []int64{src.ID})
	require.NoError(t, err)
	startStoreAPIDaemon(t, dir, st, nil)

	ctx := testInvocationContext(t.Context(), lifecycleTestConfig(dir), invocationOptions{useLocal: true})
	client, _, err := OpenHTTPStore(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	_, err = client.RemoveCLICollectionSources(ctx, "", daemonclient.CLICollectionSourcesRequest{Accounts: []string{src.Identifier}})
	require.ErrorIs(t, err, store.ErrCollectionNameRequired)

	out := runCollectionCommand(t, dir, "rename", " Team ", " . ")
	assert.Equal(t, "Renamed collection \"Team\" to \".\".\n", out)
	runCollectionCommand(t, dir, "remove", ".", "--accounts", src.Identifier)
	other, err := st.GetCollectionByName("sources")
	require.NoError(t, err)
	assert.Equal(t, []int64{src.ID}, other.SourceIDs)
	var shown daemonclient.CLICollection
	out = runCollectionCommand(t, dir, "show", ".", "--json")
	require.NoError(t, json.Unmarshal([]byte(out), &shown))
	assert.Equal(t, team.ID, shown.ID)
	assert.Equal(t, []int64{}, shown.SourceIDs)
	assert.Empty(t, shown.Sources)

	cmd := &cobra.Command{}
	cmd.SetContext(testInvocationContext(t.Context(), lifecycleTestConfig(dir), invocationOptions{useLocal: true}))
	cmd.SetOut(failingSearchWriter{})
	err = runCollectionRename(cmd, []string{".", ".."})
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorContains(t, err, `collection renamed to ".."`)
	runCollectionCommand(t, dir, "add", "..", "--accounts", src.Identifier)
	target, err := st.GetCollectionByName("..")
	require.NoError(t, err)
	assert.Equal(t, team.ID, target.ID)
	assert.Equal(t, []int64{src.ID}, target.SourceIDs)
	runCollectionCommand(t, dir, "delete", "..")
	_, err = st.GetCollectionByName("..")
	require.ErrorIs(t, err, store.ErrCollectionNotFound)
}

const teamCollectionJSON = `{
	"id":10, "name":"Team", "description":"Team mail", "created_at":"2024-01-02T03:04:05Z",
	"source_ids":[7,8], "message_count":1234, "source_deleted_count":56,
	"sources":[
		{"id":7,"identifier":"alice@example.com","display_name":"Personal"},
		{"id":8,"identifier":"bob@example.com"}
	]
}`

func TestCollectionJSON(t *testing.T) {
	server, requests := collectionHTTPDaemon(t, teamCollectionJSON)
	assert.JSONEq(t, "["+teamCollectionJSON+"]", runCollectionHTTPCommand(t, server, "list", "--json"))
	assert.JSONEq(t, teamCollectionJSON, runCollectionHTTPCommand(t, server, "show", "Team", "--json"))
	assert.Equal(t, int32(2), requests.Load())
}

func TestCollectionListEmptyJSON(t *testing.T) {
	server, _ := collectionHTTPDaemon(t)
	assert.JSONEq(t, "[]", runCollectionHTTPCommand(t, server, "list", "--json"))
}

func collectionHTTPDaemon(t *testing.T, collections ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/collections", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"collections":[` + strings.Join(collections, ",") + `]}`))
		case http.MethodPost:
			var req struct {
				Name     string   `json:"name"`
				Accounts []string `json:"accounts"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode collection create") {
				http.Error(w, "bad create request", http.StatusBadRequest)
				return
			}
			assert.Equal(t, "Team", req.Name, "create name")
			assert.Equal(t, []string{"alice@example.com", "bob@example.com"}, req.Accounts, "create accounts")
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"Team","source_count":2}`))
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	})
	mux.HandleFunc("/api/v1/cli/collections/Team", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"Team"}`))
	})
	mux.HandleFunc("/api/v1/cli/collections/Team/sources", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch, http.MethodDelete:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Accounts []string `json:"accounts"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode collection accounts") {
			http.Error(w, "bad accounts request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, []string{"alice@example.com", "bob@example.com"}, req.Accounts, "accounts")
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"Team","source_count":2}`))
	})
	mux.HandleFunc("/api/v1/cli/collection", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("name") != "Team" {
			http.Error(w, "missing collection name", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"collection":` + teamCollectionJSON + `}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}

func TestCollectionShowPrintsReadableSourceNames(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	}()

	tmpDir := t.TempDir()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	dbPath := filepath.Join(tmpDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)

	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create alice source")
	require.NoError(st.UpdateSourceDisplayName(alice.ID, "Personal"), "set display name")
	bob, err := st.GetOrCreateSource("imap", "bob@example.com")
	require.NoError(err, "create bob source")
	_, err = st.CreateCollection("team", "", []int64{alice.ID, bob.ID})
	require.NoError(err, "create collection")
	startStoreAPIDaemon(t, tmpDir, st, nil)

	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	coll, err := runCollectionShow(cmd, []string{"team"})
	require.NoError(err, "runCollectionShow")
	var output bytes.Buffer
	require.NoError(renderCollectionShow(&output, coll))
	out := output.String()

	assert.Contains(out, "Personal (id ", "missing display name in output")
	assert.Contains(out, "bob@example.com (id ", "missing identifier in output")
}

func TestResolveAccountListRejectsMissingNumericID(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")

	ids, err := collectionops.ResolveAccountList(t.Context(), st, []string{strconv.FormatInt(src.ID, 10)})
	require.NoError(err, "resolveAccountList(existing id)")
	require.Equal([]int64{src.ID}, ids, "resolveAccountList(existing id)")

	// "999999" is neither an existing source ID nor an existing
	// identifier/display name, so resolveAccountList errors via the
	// final ResolveAccountFlag fall-through. Iter12 codex flagged that
	// the prior shape errored *before* the fall-through, so a numeric
	// identifier (e.g. unprefixed phone "15551234567") that wasn't a
	// source ID would never get a chance to match by identifier. The
	// test below asserts the fall-through path is reachable.
	_, err = collectionops.ResolveAccountList(t.Context(), st, []string{"999999"})
	require.Error(err, "expected error for missing numeric source ID")
}

// TestResolveAccountListNumericFallthroughResolvesIdentifier verifies
// that a plain-digit token that does NOT match a source ID falls
// through to identifier resolution. Regression test for iter12 codex
// Low: previously, a numeric identifier (e.g. an unprefixed phone
// number) that happened to not match a source ID would error
// immediately instead of being looked up by identifier.
func TestResolveAccountListNumericFallthroughResolvesIdentifier(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	// Create a source with a numeric identifier that is unlikely to
	// collide with the auto-assigned source ID. Use a 12-digit string
	// (way past any plausible primary-key value) so the test stays
	// stable.
	phoneIdentifier := "987654321098"
	src, err := st.GetOrCreateSource("whatsapp", phoneIdentifier)
	require.NoError(err, "create source")
	require.NotEqual(phoneIdentifier, strconv.FormatInt(src.ID, 10),
		"test assumption broken: source id %d collides with identifier", src.ID)

	ids, err := collectionops.ResolveAccountList(t.Context(), st, []string{phoneIdentifier})
	require.NoError(err, "resolveAccountList(numeric identifier)")
	require.Equal([]int64{src.ID}, ids, "resolveAccountList(numeric identifier)")
}

func TestCollectionListAlignsWideNames(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, renderCollectionList(&out, []daemonclient.CLICollection{
		{Name: "仕事のメール", SourceIDs: []int64{1, 2}, MessageCount: 12},
		{Name: "Family", SourceIDs: []int64{3}, MessageCount: 3},
	}))

	assert.Equal(t, "NAME          SOURCES  MESSAGES\n"+
		"仕事のメール  2        12\n"+
		"Family        1        3\n", out.String())
}
