package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestWriteCLIPersonSanitizesTerminalControls(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	malicious := "\x1b[31mAlice\x1b[0m \x1b]8;;https://attacker.test\x07Example\x1b]8;;\x07"
	savedJSON := personJSON
	personJSON = false
	t.Cleanup(func() { personJSON = savedJSON })

	var stdout bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	require.NoError(writeCLIPerson(cmd, &generated.Person{
		ID: 7, DisplayName: &malicious, VcardUID: malicious,
	}))
	assert.NotContains(stdout.String(), "\x1b")
	assert.NotContains(stdout.String(), "https://attacker.test")
	assert.Contains(stdout.String(), "Alice Example")
}

func TestPersonGetLooksUpVCardUIDAndJSONIncludesCardDAVBindings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const uid = "urn:uuid:77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
	var requestedPath string
	var requestedUID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/people/by-uid" {
			requestedPath = r.URL.Path
			requestedUID = r.URL.Query().Get("uid")
		}
		assert.Equal(http.MethodGet, r.Method)
		if r.URL.Path == "/api/v1/people/7/contact-state" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"id":7,"vcard_uid":"person-7","revision":2,"participant_ids":[],
			"carddav_bindings":[{"connection":"personal","book":"Personal",
			"href":"https://contacts.example.test/book/person.vcf","remote_uid":"` + uid + `",
			"mapping_status":"mapped"}],
			"created_at":"2026-07-29T12:00:00Z","updated_at":"2026-07-29T12:00:00Z"
		}`))
		assert.NoError(err)
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})
	savedJSON := personJSON
	personJSON = true
	t.Cleanup(func() { personJSON = savedJSON })

	var lookupUID string
	command := &cobra.Command{
		Use: personGetCmd.Use, Args: personGetCmd.Args, RunE: personGetCmd.RunE,
	}
	command.Flags().StringVar(&lookupUID, "vcard-uid", "", "")
	command.SetContext(testCtx)
	command.SetArgs([]string{"--vcard-uid", uid})
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	require.NoError(command.Execute())
	assert.Equal(uid, lookupUID)
	assert.Equal("/api/v1/people/by-uid", requestedPath)
	assert.Equal(uid, requestedUID)
	assert.JSONEq(`{"id":7,"vcard_uid":"person-7","revision":2,"participant_ids":[],`+
		`"carddav_bindings":[{"connection":"personal","book":"Personal",`+
		`"href":"https://contacts.example.test/book/person.vcf","remote_uid":"`+uid+`",`+
		`"mapping_status":"mapped"}],"created_at":"2026-07-29T12:00:00Z",`+
		`"updated_at":"2026-07-29T12:00:00Z"}`, stdout.String())
}

func TestPersonGetRejectsInvalidIDBeforeOpeningDaemonConnection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})
	command := &cobra.Command{
		Use: personGetCmd.Use, Args: personGetCmd.Args, RunE: personGetCmd.RunE,
	}
	command.Flags().String("vcard-uid", "", "")
	command.SetContext(testCtx)
	command.SetArgs([]string{"0"})
	err := command.Execute()
	require.Error(err)
	assert.Contains(err.Error(), "person ID must be a positive integer")
	assert.Zero(requests.Load(), "invalid local input must not open the daemon connection")
}

func TestPersonPromoteAcceptsCreatedResponse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var participantID int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodPost, r.Method)
		assert.Equal("/api/v1/people", r.URL.Path)
		var body struct {
			ParticipantID int64 `json:"participant_id"`
		}
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		participantID = body.ParticipantID
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, err := w.Write([]byte(`{
			"id": 7,
			"vcard_uid": "17b0c43a-3feb-4a2d-bc47-3a87578a9abe",
			"revision": 1,
			"participant_ids": [42],
			"created_at": "2026-07-29T12:00:00Z",
			"updated_at": "2026-07-29T12:00:00Z"
		}`))
		assert.NoError(err)
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	savedJSON := personJSON
	personJSON = false
	t.Cleanup(func() { personJSON = savedJSON })

	var output bytes.Buffer
	command := &cobra.Command{
		Use:  personPromoteCmd.Use,
		Args: personPromoteCmd.Args,
		RunE: personPromoteCmd.RunE,
	}
	command.SetContext(testCtx)
	command.SetOut(&output)
	command.SetArgs([]string{"42"})

	require.NoError(command.Execute())
	assert.Equal(int64(42), participantID)
	assert.Contains(output.String(), "Person: 7")
	assert.Contains(output.String(), "Revision: 1")
}

func TestPersonSetDisplayNameClearSendsNull(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal("/api/v1/people/7", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_, err := w.Write([]byte(`{
				"id":7,"vcard_uid":"17b0c43a-3feb-4a2d-bc47-3a87578a9abe",
				"display_name":"alice","revision":3,"participant_ids":[42],
				"created_at":"2026-07-29T12:00:00Z","updated_at":"2026-07-29T12:00:00Z"
			}`))
			assert.NoError(err)
		case http.MethodPatch:
			assert.Equal(`"person-7-r3"`, r.Header.Get("If-Match"))
			var body map[string]json.RawMessage
			if assert.NoError(json.NewDecoder(r.Body).Decode(&body)) {
				assert.Equal("null", string(bytes.TrimSpace(body["display_name"])))
			}
			_, err := w.Write([]byte(`{
				"id":7,"vcard_uid":"17b0c43a-3feb-4a2d-bc47-3a87578a9abe",
				"revision":4,"participant_ids":[42],
				"created_at":"2026-07-29T12:00:00Z","updated_at":"2026-07-29T12:01:00Z"
			}`))
			assert.NoError(err)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	savedJSON, savedClear := personJSON, personClearDisplayName
	personJSON, personClearDisplayName = false, false
	t.Cleanup(func() {
		personJSON, personClearDisplayName = savedJSON, savedClear
	})

	var output bytes.Buffer
	command := &cobra.Command{
		Use:  personSetDisplayNameCmd.Use,
		Args: personSetDisplayNameCmd.Args,
		RunE: personSetDisplayNameCmd.RunE,
	}
	command.SetContext(testCtx)
	command.Flags().BoolVar(&personClearDisplayName, "clear", false, "")
	command.SetOut(&output)
	command.SetArgs([]string{"7", "--clear"})

	require.NoError(command.Execute())
	assert.Equal(int32(2), requests.Load())
	assert.Contains(output.String(), "Display name: -")

	err := personSetDisplayNameCmd.Args(command, []string{"7", "alice"})
	assert.ErrorContains(err, "--clear cannot be used with a display name")
}

func TestPersonDeleteSendsIfMatchFromLatestRead(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal("/api/v1/people/7", r.URL.Path)
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{
				"id":7,"vcard_uid":"17b0c43a-3feb-4a2d-bc47-3a87578a9abe",
				"revision":3,"participant_ids":[42],
				"created_at":"2026-07-29T12:00:00Z","updated_at":"2026-07-29T12:00:00Z"
			}`))
			assert.NoError(err)
		case http.MethodDelete:
			assert.Equal(`"person-7-r3"`, r.Header.Get("If-Match"))
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})

	var output bytes.Buffer
	command := &cobra.Command{
		Use:  personDeleteCmd.Use,
		Args: personDeleteCmd.Args,
		RunE: personDeleteCmd.RunE,
	}
	command.SetContext(testCtx)
	command.SetOut(&output)
	command.SetArgs([]string{"7"})

	require.NoError(command.Execute())
	assert.Equal(int32(2), requests.Load())
	assert.Contains(output.String(), "Deleted person 7")
}

func executePersonMergeCLI(ctx context.Context, t *testing.T, command *cobra.Command, args ...string) string {
	t.Helper()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(args)
	command.SetContext(ctx)
	require.NoError(t, command.Execute(), output.String())
	return output.String()
}

func TestPersonMergeCommandsUseConfiguredRemote(t *testing.T) {
	assertions := assert.New(t)
	requests := map[string]int{}
	splitParticipants := [][]int64{}
	personJSON := `{
		"id":7,"vcard_uid":"survivor-uid","revision":4,"participant_ids":[70,90],
		"created_at":"2026-08-19T00:00:00Z","updated_at":"2026-08-19T00:01:00Z"}`
	mergeJSON := `{
		"id":12,"survivor_person_id":7,"absorbed_person_id":9,"current_person_id":7,
		"survivor_vcard_uid":"survivor-uid","absorbed_vcard_uid":"absorbed-uid",
		"survivor_revision_before":3,"absorbed_revision_before":2,
		"survivor_revision_after":4,"actor":"api","snapshot_version":1,
		"snapshot_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"created_at":"2026-08-19T00:01:00Z"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		requests[key]++
		w.Header().Set("Content-Type", "application/json")
		switch key {
		case "POST /api/v1/people/7/merge":
			assertions.Equal(`"person-7-r3", "person-9-r2"`, r.Header.Get("If-Match"))
			assertions.Equal("remote-merge", r.Header.Get("Idempotency-Key"))
			var body struct {
				AbsorbedPersonID int64 `json:"absorbed_person_id"`
			}
			if !assertions.NoError(json.NewDecoder(r.Body).Decode(&body)) {
				http.Error(w, "invalid merge request", http.StatusBadRequest)
				return
			}
			assertions.Equal(int64(9), body.AbsorbedPersonID)
			_, _ = fmt.Fprintf(w, `{"person":%s,"merge":%s,"review_candidates":[],
				"identity_revision":42,"cache_state":"ready","carddav_publish_opt_out":true}`,
				personJSON, mergeJSON)
		case "POST /api/v1/people/7/split":
			assertions.Equal(`"person-7-r4"`, r.Header.Get("If-Match"))
			var body struct {
				MergeID        int64   `json:"merge_id"`
				ParticipantIDs []int64 `json:"participant_ids"`
			}
			if !assertions.NoError(json.NewDecoder(r.Body).Decode(&body)) {
				http.Error(w, "invalid split request", http.StatusBadRequest)
				return
			}
			assertions.Equal(int64(12), body.MergeID)
			splitParticipants = append(splitParticipants, body.ParticipantIDs)
			if len(body.ParticipantIDs) == 0 {
				assertions.Equal("remote-root-split", r.Header.Get("Idempotency-Key"))
			} else {
				assertions.Equal("remote-split", r.Header.Get("Idempotency-Key"))
			}
			_, _ = fmt.Fprintf(w, `{
				"source_person":%s,
				"new_person":{"id":10,"vcard_uid":"new-uid","revision":1,
					"participant_ids":[90],"created_at":"2026-08-19T00:02:00Z",
					"updated_at":"2026-08-19T00:02:00Z"},
				"split":{"id":13,"merge_id":12,"source_person_id":7,"new_person_id":10,
					"new_person_uid":"new-uid","source_revision_before":4,
					"source_revision_after":5,"actor":"api","exact_reversal":true,
					"created_at":"2026-08-19T00:02:00Z"},
				"exact_reversal":true,"uid_alias_disposition":"retargeted","ambiguous_rows":[],
				"identity_revision":43,"cache_state":"stale"}`,
				personJSON)
		case "GET /api/v1/people/7/merges":
			_, _ = w.Write([]byte(`{"merges":[]}`))
		case "GET /api/v1/person-merges/12":
			_, _ = fmt.Fprintf(w, `{"merge":%s,"participants":[],"rows":[],"splits":[],"review_candidates":[]}`,
				mergeJSON)
		case "GET /api/v1/person-merges/12/snapshot":
			_, _ = w.Write([]byte(`{
				"version":1,
				"sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"snapshot":{"persons":[{"id":7}],"rows":{"person_names":[1]}}
			}`))
		case "POST /api/v1/person-merge-candidates/21/decision":
			assertions.Equal(`"person-7-r4"`, r.Header.Get("If-Match"))
			var body struct {
				PersonID int64  `json:"person_id"`
				Decision string `json:"decision"`
			}
			if !assertions.NoError(json.NewDecoder(r.Body).Decode(&body)) {
				http.Error(w, "invalid candidate request", http.StatusBadRequest)
				return
			}
			assertions.Equal(int64(7), body.PersonID)
			assertions.Equal("reject", body.Decision)
			w.Header().Set("ETag", `"person-7-r5"`)
			_, _ = w.Write([]byte(`{
				"id":21,"merge_id":12,"person_id":7,"definition_id":4,
				"survivor_value_id":31,"absorbed_value_id":32,"state":"rejected",
				"reviewed_by":"api","reviewed_at":"2026-08-19T00:03:00Z",
				"created_at":"2026-08-19T00:01:00Z"}`))
		default:
			http.Error(w, key, http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})
	mergeJSONOutput := executePersonMergeCLI(testCtx, t, newPersonMergeCommand(), "7", "9",
		"--survivor-revision", "3", "--absorbed-revision", "2",
		"--idempotency-key", "remote-merge", "--json")
	assertions.Contains(mergeJSONOutput, `"review_candidates":[]`)
	mergeOutput := executePersonMergeCLI(testCtx, t, newPersonMergeCommand(), "7", "9",
		"--survivor-revision", "3", "--absorbed-revision", "2",
		"--idempotency-key", "remote-merge")
	assertions.Contains(mergeOutput, "Merge: 12")
	assertions.Contains(mergeOutput, "CardDAV sync won't add or update the merged person. To publish them, run msgvault person publish 7")
	assertions.Contains(mergeOutput, "Absorbed UID: absorbed-uid")
	assertions.Contains(mergeOutput, "Identity revision: 42")
	assertions.Contains(mergeOutput, "Cache state: ready")
	splitJSONOutput := executePersonMergeCLI(testCtx, t, newPersonSplitCommand(), "7", "--merge-id", "12",
		"--participant", "90", "--revision", "4",
		"--idempotency-key", "remote-split", "--json")
	assertions.Contains(splitJSONOutput, `"ambiguous_rows":[]`)
	splitOutput := executePersonMergeCLI(testCtx, t, newPersonSplitCommand(), "7", "--merge-id", "12",
		"--participant", "90", "--revision", "4",
		"--idempotency-key", "remote-split")
	assertions.Contains(splitOutput, "Split: 13")
	assertions.Contains(splitOutput, "Exact reversal: true")
	assertions.Contains(splitOutput, "Identity revision: 43")
	assertions.Contains(splitOutput, "Cache state: stale")
	rootSplitOutput := executePersonMergeCLI(testCtx, t, newPersonSplitCommand(), "7", "--merge-id", "12",
		"--revision", "4", "--idempotency-key", "remote-root-split", "--json")
	assertions.Contains(rootSplitOutput, `"exact_reversal":true`)
	assertions.Equal([][]int64{{90}, {90}, nil}, splitParticipants)
	executePersonMergeCLI(testCtx, t, newPersonMergeHistoryCommand(), "7", "--json")
	assertions.Contains(executePersonMergeCLI(testCtx, t, newPersonMergeHistoryCommand(), "7"), "MERGE")
	detailJSONOutput := executePersonMergeCLI(testCtx, t, newPersonMergeShowCommand(), "12", "--json")
	for _, field := range []string{"participants", "rows", "splits", "review_candidates"} {
		assertions.Contains(detailJSONOutput, `"`+field+`":[]`)
	}
	assertions.Contains(executePersonMergeCLI(testCtx, t, newPersonMergeShowCommand(), "12"), "Merge: 12")
	snapshot := executePersonMergeCLI(testCtx, t, newPersonMergeShowCommand(), "12", "--snapshot", "--json")
	assertions.JSONEq(`{"persons":[{"id":7}],"rows":{"person_names":[1]}}`,
		string(extractPersonMergeSnapshot(t, snapshot)))
	assertions.Contains(
		executePersonMergeCLI(testCtx, t, newPersonMergeShowCommand(), "12", "--snapshot"),
		`Snapshot: {"persons":[{"id":7}],"rows":{"person_names":[1]}}`)
	executePersonMergeCLI(testCtx, t, newPersonMergeCandidateCommand(), "21",
		"--person-id", "7", "--revision", "4", "--decision", "rejected", "--json")
	candidateOutput := executePersonMergeCLI(testCtx, t, newPersonMergeCandidateCommand(), "21",
		"--person-id", "7", "--revision", "4", "--decision", "rejected")
	assertions.Contains(candidateOutput, "State: rejected")
	assertions.Contains(candidateOutput, `Person ETag: "person-7-r5"`)

	for _, key := range []string{
		"POST /api/v1/people/7/merge", "POST /api/v1/people/7/split",
		"GET /api/v1/people/7/merges", "GET /api/v1/person-merges/12",
		"GET /api/v1/person-merges/12/snapshot",
		"POST /api/v1/person-merge-candidates/21/decision",
	} {
		want := 2
		if key == "POST /api/v1/people/7/split" {
			want = 3
		}
		assertions.Equal(want, requests[key], key)
	}
}

func extractPersonMergeSnapshot(t *testing.T, payload string) json.RawMessage {
	t.Helper()
	var decoded struct {
		Snapshot json.RawMessage `json:"snapshot"`
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &decoded))
	return decoded.Snapshot
}

func TestPersonMergeCommandUsesExistingLocalDaemon(t *testing.T) {
	requests := 0
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService, Version: Version,
	}))
	mux.HandleFunc("/api/v1/people/7/merges", func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, http.MethodGet, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"merges":[]}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	runtime := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(""))
	_, err := daemonRuntimeStore(dataDir).Write(runtime.Record)
	require.NoError(t, err)
	stubStartServeBackgroundProcess(t,
		func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
			require.FailNow(t, "existing local daemon must not trigger autostart")
			return nil, errors.New("unreachable")
		})

	output := executePersonMergeCLI(testCtx, t, newPersonMergeHistoryCommand(), "7", "--json")
	assert.JSONEq(t, `[]`, output)
	assert.Equal(t, 1, requests)
}

func TestPersonMergeCLIValidationHappensBeforeOpeningStore(t *testing.T) {
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	tests := []struct {
		name    string
		command *cobra.Command
		args    []string
		want    string
	}{
		{
			name: "merge revisions", command: newPersonMergeCommand(),
			args: []string{"1", "2", "--survivor-revision", "0",
				"--absorbed-revision", "1", "--idempotency-key", "merge-key"},
			want: "survivor revision must be a positive integer",
		},
		{
			name: "candidate decision", command: newPersonMergeCandidateCommand(),
			args: []string{"1", "--person-id", "1", "--revision", "1",
				"--decision", "maybe"},
			want: "decision must be accepted or rejected",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.command.SetArgs(test.args)
			test.command.SetContext(testCtx)
			err := test.command.Execute()
			require.ErrorContains(t, err, test.want)
		})
	}
	entries, err := os.ReadDir(dataDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "invalid commands must not initialize the archive")
}

func TestPersonPromoteSeedsNameThroughDaemonAdapter(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	id, err := st.EnsureParticipant("promotion@example.com", "Alex Example", "example.com")
	require.NoError(err)
	srv := api.NewServer(&config.Config{}, &storeAPIAdapter{store: st}, nil, slog.New(slog.DiscardHandler))
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	savedJSON := personJSON
	personJSON = false
	t.Cleanup(func() { personJSON = savedJSON })
	var output bytes.Buffer
	promote := &cobra.Command{Use: personPromoteCmd.Use, Args: personPromoteCmd.Args, RunE: personPromoteCmd.RunE}
	promote.SetOut(&output)
	promote.SetArgs([]string{strconv.FormatInt(id, 10)})
	require.NoError(promote.ExecuteContext(testCtx))
	assert.Contains(output.String(), "Display name: Alex Example")
	person, err := st.PersonForParticipants([]int64{id})
	require.NoError(err)
	require.NotNil(person)
	directory, err := runPersonDirectoryCommand(testCtx, t)
	require.NoError(err)
	assert.Contains(directory, "Alex Example")
	output.Reset()
	get := &cobra.Command{Use: personGetCmd.Use, Args: personGetCmd.Args, RunE: personGetCmd.RunE}
	get.Flags().String("vcard-uid", "", "")
	get.SetOut(&output)
	get.SetArgs([]string{strconv.FormatInt(person.ID, 10)})
	require.NoError(get.ExecuteContext(testCtx))
	assert.Contains(output.String(), "Display name: Alex Example")
}

func TestPersonPromoteReportsGateHolderWhileWaiting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	participantID, err := st.EnsureParticipant("queued-promotion@example.com", "Queued Person", "example.com")
	require.NoError(err)
	t.Cleanup(api.SetOperationGateWaitLimitForTest(50 * time.Millisecond))
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "person merge")
	require.True(ok)
	release = sync.OnceFunc(release)
	defer release()
	router := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: &storeAPIAdapter{store: st},
		Logger: slog.New(slog.DiscardHandler), OperationGate: gate,
	}).Router()
	// Let the real gate produce its timed busy response before releasing it.
	// The retry then runs the actual promote handler against the test archive.
	var busy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, r)
		if response.Code == http.StatusServiceUnavailable {
			busy.Store(true)
			release()
		}
		maps.Copy(w.Header(), response.Header())
		w.WriteHeader(response.Code)
		_, writeErr := w.Write(response.Body.Bytes())
		assert.NoError(writeErr)
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	savedJSON := personJSON
	personJSON = true
	t.Cleanup(func() { personJSON = savedJSON })
	var output bytes.Buffer
	promote := &cobra.Command{Use: personPromoteCmd.Use, Args: personPromoteCmd.Args, RunE: personPromoteCmd.RunE}
	promote.SetOut(&output)
	promote.SetArgs([]string{strconv.FormatInt(participantID, 10)})
	stderr := captureStderrDuring(t, func() { require.NoError(promote.ExecuteContext(ctx)) })
	assert.True(busy.Load())
	assert.Contains(stderr, "Waiting:")
	assert.Contains(stderr, "person merge")
	assert.Contains(stderr, "Ctrl+C to cancel")
	assert.True(json.Valid(output.Bytes()), "wait notices must leave JSON stdout intact")
	person, err := st.PersonForParticipants([]int64{participantID})
	require.NoError(err)
	require.NotNil(person)
}

func TestPersonMergeShowUnavailableValue(t *testing.T) {
	var output bytes.Buffer
	cmd := newPersonMergeShowCommand()
	cmd.SetOut(&output)
	empty := ""
	detail := &generated.PersonMergeDetail{ReviewCandidates: []generated.PersonMergeReviewCandidate{
		{ID: 1, State: "pending", AbsorbedValue: &empty},
	}}
	require.NoError(t, writePersonMergeCandidates(cmd, detail))
	assert.Regexp(t, `(?m)survivor +\(unavailable\)$`, output.String())
	assert.Regexp(t, `(?m)absorbed +""$`, output.String())
}

func TestPersonMergeShowNamesReviewCandidates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	httpServer := mcpDraftTestDaemon(t, &storeAPIAdapter{store: st}, nil)
	home := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home},
		Remote: config.RemoteConfig{URL: httpServer.URL, APIKey: "owner-test-key", AllowInsecure: true}})

	person := func(email, location string) *store.Person {
		participantID, err := st.EnsureParticipantByIdentifier("email", email, "Alex Example")
		require.NoError(err)
		created, _, err := st.CreatePersonFromParticipant(participantID)
		require.NoError(err)
		_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID: created.ID, DefinitionSlug: store.AttributeSlugLocation, Source: store.ProvenanceUser,
			Value: store.AttributeValue{Type: store.AttributeValueText, Text: &location},
		})
		require.NoError(err)
		current, err := st.GetPersonContext(t.Context(), created.ID)
		require.NoError(err)
		return current
	}
	merge := func(name, survivorLocation, absorbedLocation string) (*store.PersonMergeResult, []int64) {
		survivor := person(name+"-survivor@example.com", survivorLocation)
		absorbed := person(name+"-absorbed@example.com", absorbedLocation)
		merged, err := st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
			SurvivorID: survivor.ID, AbsorbedID: absorbed.ID, ExpectedSurvivorRevision: survivor.Revision,
			ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: name, Actor: "test",
		})
		require.NoError(err)
		require.Len(merged.ReviewCandidates, 1)
		return merged, absorbed.ParticipantIDs
	}
	show := func(mergeID int64) string {
		return executePersonMergeCLI(testCtx, t, newPersonMergeShowCommand(), strconv.FormatInt(mergeID, 10))
	}
	row := func(candidateID int64, state, side, value string) *regexp.Regexp {
		return regexp.MustCompile(fmt.Sprintf(`(?m)^%d +Location +%s +%s +%s$`,
			candidateID, state, side, regexp.QuoteMeta(value)))
	}

	whitespace, _ := merge("whitespace", "New York", "New\nYork")
	output := show(whitespace.Merge.ID)
	id := whitespace.ReviewCandidates[0].ID
	assert.Regexp(row(id, "pending", "survivor", `"New York"`), output)
	assert.Regexp(row(id, "pending", "absorbed", `"New\nYork"`), output)

	long := "Lyon, " + strings.Repeat("near the river ", 12) + "end"
	decided, _ := merge("decided", "Paris", "first line\n\tsecond line of "+long)
	candidateID := decided.ReviewCandidates[0].ID
	quoted := `"first line\n\tsecond line of ` + long + `"`
	output = show(decided.Merge.ID)
	assert.Regexp(row(candidateID, "pending", "survivor", `"Paris"`), output)
	assert.Regexp(row(candidateID, "pending", "absorbed", quoted), output)

	executePersonMergeCLI(testCtx, t, newPersonMergeCandidateCommand(), strconv.FormatInt(candidateID, 10),
		"--person-id", strconv.FormatInt(decided.Person.ID, 10),
		"--revision", strconv.FormatInt(decided.Person.Revision, 10), "--decision", "accepted")
	output = show(decided.Merge.ID)
	assert.Regexp(row(candidateID, "accepted", "survivor", `"Paris"`), output)
	assert.Regexp(row(candidateID, "accepted", "absorbed", quoted), output)

	// An exact split rejects the candidate and moves the absorbed value to the new person.
	undone, participantIDs := merge("undone", "Paris", "Lyon")
	split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: undone.Person.ID, MergeID: undone.Merge.ID, ParticipantIDs: participantIDs,
		ExpectedSourceRevision: undone.Person.Revision, IdempotencyKey: "undo", Actor: "test",
	})
	require.NoError(err)
	output = show(undone.Merge.ID)
	assert.Regexp(row(undone.ReviewCandidates[0].ID, "rejected", "survivor", `"Paris"`), output)
	assert.Regexp(row(undone.ReviewCandidates[0].ID, "rejected", "absorbed", `"Lyon"`), output)

	// The original merge still shows Lyon after another merge moves it elsewhere.
	third := person("third@example.com", "Nice")
	moved, err := st.GetPersonContext(t.Context(), split.NewPerson.ID)
	require.NoError(err)
	_, err = st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: third.ID, AbsorbedID: moved.ID, ExpectedSurvivorRevision: third.Revision,
		ExpectedAbsorbedRevision: moved.Revision, IdempotencyKey: "moved", Actor: "test",
	})
	require.NoError(err)
	output = show(undone.Merge.ID)
	assert.Regexp(row(undone.ReviewCandidates[0].ID, "rejected", "survivor", `"Paris"`), output)
	assert.Regexp(row(undone.ReviewCandidates[0].ID, "rejected", "absorbed", `"Lyon"`), output)
}
