package identitycmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/identitycmd/identitytest"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type identityDiscoverFailingWriter struct {
	err error
}

func (w identityDiscoverFailingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestRenderIdentityDiscoverJSONIsStableDocument(t *testing.T) {
	const expected = `{
		"account":"primary@example.test",
		"source_id":14,
		"source_type":"imap",
		"scanned_messages":5,
		"candidates":[
			{"identifier":"known@example.test","normalized_identifier":"known@example.test","classification":"confirmed","already_confirmed":true,"signals":["is_from_me","manual"],"provider_states":["deleted","enabled"],"sent_message_count":2,"received_message_count":1,"first_seen_at":"2026-07-01T01:02:03Z","last_seen_at":"2026-07-02T04:05:06Z"},
			{"identifier":"strong@example.test","normalized_identifier":"strong@example.test","classification":"strong","already_confirmed":false,"signals":["sent-folder"],"provider_states":["enabled"],"sent_message_count":1,"received_message_count":0,"first_seen_at":"2026-07-03T01:02:03Z","last_seen_at":"2026-07-03T01:02:03Z"},
			{"identifier":"weak@example.test","normalized_identifier":"weak@example.test","classification":"weak","already_confirmed":false,"signals":[],"provider_states":["pending"],"sent_message_count":0,"received_message_count":2,"first_seen_at":"2026-07-04T01:02:03Z","last_seen_at":"2026-07-05T01:02:03Z"}
		],
		"rejected":[{"identifier":"*@example.test","reason":"wildcard address"}],
		"applied":[{"identifier":"strong@example.test","added":true,"signals":["sent-folder"]}]
	}`
	var out bytes.Buffer

	require.NoError(t, renderIdentityDiscover(&out, identitytest.DiscoverResult(), true))

	assert.JSONEq(t, expected, out.String())
	assert.Equal(t, 1, strings.Count(strings.TrimSpace(out.String()), "\n{")+1, "one JSON document")
}

func TestRenderIdentityDiscoverHumanGroupsCandidatesAndRejected(t *testing.T) {
	var out bytes.Buffer

	require.NoError(t, renderIdentityDiscover(&out, identitytest.DiscoverResult(), false))

	text := out.String()
	for _, want := range []string{
		"CONFIRMED", "STRONG", "WEAK", "REJECTED",
		"known@example.test", "signals: is_from_me,manual", "sent: 2", "received: 1",
		"*@example.test", "wildcard address", "Applied 1 identity confirmation(s).",
	} {
		assert.Contains(t, text, want)
	}
}

func TestRenderIdentityDiscoverHumanShowsProviderStates(t *testing.T) {
	var result identityops.DiscoverResult
	require.NoError(t, json.Unmarshal([]byte(`{
		"account":"primary@example.test",
		"source_id":14,
		"source_type":"imap",
		"candidates":[{
			"identifier":"alias@example.test",
			"normalized_identifier":"alias@example.test",
			"classification":"strong",
			"signals":["provider-alias"],
			"provider_states":["disabled","enabled"]
		}],
		"rejected":[],
		"applied":[]
	}`), &result))

	var out bytes.Buffer
	require.NoError(t, renderIdentityDiscover(&out, result, false))
	assert.Contains(t, out.String(), "provider states: disabled,enabled")
}

func TestRenderIdentityDiscoverProgressWritesHumanProgress(t *testing.T) {
	var out bytes.Buffer

	require.NoError(t, renderIdentityDiscoverProgress(&out, identityops.DiscoverProgress{
		Done: 2, Total: 5, Candidates: 3,
	}))
	assert.Equal(t, "Scanning identity evidence: 2/5 messages, 3 candidate(s)\n", out.String())
}

func TestRenderIdentityDiscoverProgressWrapsWriterError(t *testing.T) {
	writeErr := errors.New("write progress")

	err := renderIdentityDiscoverProgress(identityDiscoverFailingWriter{err: writeErr}, identityops.DiscoverProgress{})

	require.ErrorIs(t, err, writeErr)
	assert.ErrorContains(t, err, "render identity discovery progress")
}

func TestIdentityDiscoverRejectsExplicitZeroSourceID(t *testing.T) {
	var sourceID int64
	cmd := &cobra.Command{Use: "discover [account]", Args: identityDiscoverArgs}
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "")
	require.NoError(t, cmd.Flags().Set("source-id", "0"))

	err := identityDiscoverArgs(cmd, nil)
	if err == nil {
		_, err = identitySourceSelector(cmd, "", sourceID)
	}

	require.Error(t, err)
	assert.ErrorContains(t, err, "source ID must be positive")
}

func TestIdentityDiscoverRejectsAccountWithSourceID(t *testing.T) {
	cmd := &cobra.Command{Use: "discover [account]", Args: identityDiscoverArgs}
	var sourceID int64
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "")
	require.NoError(t, cmd.Flags().Set("source-id", "14"))

	err := identityDiscoverArgs(cmd, []string{"primary@example.test"})

	require.Error(t, err)
	assert.ErrorContains(t, err, "mutually exclusive")
}

func TestIdentityDiscoverPositionalAccountCompatibility(t *testing.T) {
	cmd := &cobra.Command{Use: "discover [account]", Args: identityDiscoverArgs}
	var sourceID int64
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "")

	require.NoError(t, identityDiscoverArgs(cmd, []string{"primary@example.test"}))
	selector, err := identitySourceSelector(cmd, "primary@example.test", sourceID)
	require.NoError(t, err)
	assert.Equal(t, daemonclient.CLIIdentitySourceSelector{Account: "primary@example.test"}, selector)
}

func TestIdentityImportRequiresExactlyOneInputSource(t *testing.T) {
	tests := []struct {
		name      string
		file      string
		stdin     bool
		wantError string
	}{
		{name: "neither", wantError: "exactly one of --file or --stdin"},
		{name: "both", file: "aliases.txt", stdin: true, wantError: "exactly one of --file or --stdin"},
		{name: "dash file", file: "-", wantError: `--file "-" is not supported`},
		{name: "file", file: "aliases.txt"},
		{name: "stdin", stdin: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			c := commands{importFile: test.file, importStdin: test.stdin}
			cmd := &cobra.Command{Use: "import [account]"}
			cmd.Flags().String("file", "", "")
			cmd.Flags().Bool("stdin", false, "")
			if test.file != "" {
				requirements.NoError(cmd.Flags().Set("file", test.file))
			}
			if test.stdin {
				requirements.NoError(cmd.Flags().Set("stdin", "true"))
			}

			err := c.identityImportArgs(cmd, []string{"primary@example.test"})
			if test.wantError == "" {
				requirements.NoError(err)
				return
			}
			requirements.Error(err)
			assertions.ErrorContains(err, test.wantError)
		})
	}
}

func TestIdentityImportRejectsExplicitZeroSourceID(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var c commands
	cmd := &cobra.Command{Use: "import [account]", Args: c.identityImportArgs}
	cmd.Flags().Int64Var(&c.importSourceID, "source-id", 0, "")
	cmd.Flags().StringVar(&c.importFile, "file", "", "")
	cmd.Flags().Bool("stdin", false, "")
	requirements.NoError(cmd.Flags().Set("source-id", "0"))
	requirements.NoError(cmd.Flags().Set("file", "aliases.txt"))

	err := c.identityImportArgs(cmd, nil)
	if err == nil {
		_, err = identitySourceSelector(cmd, "", c.importSourceID)
	}

	requirements.Error(err)
	assertions.ErrorContains(err, "source ID must be positive")
}

func TestMain(m *testing.M) {
	sqliteutil.SkipDiskSyncForTests()
	os.Exit(testutil.RunWithTempHome(m, nil))
}

func newIdentityCLITest(t *testing.T) (*store.Store, *cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	cfg := &config.Config{HomeDir: dir, Data: config.DataConfig{DataDir: dir}}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	root := &cobra.Command{Use: "msgvault"}
	root.SetContext(t.Context())
	root.AddCommand(New(func(context.Context) (*daemonclient.Client, error) {
		return daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	}, func(_ *cobra.Command, err error) error { return err }))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	return st, root, &stdout, &stderr
}

func TestIdentityList_NoScope(t *testing.T) {
	assert := assert.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	b, _ := s.GetOrCreateSource("imap", "bob@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "account-identifier")
	_ = s.AddAccountIdentity(b.ID, "bob@example.com", "account-identifier")

	root.SetArgs([]string{"identity", "list"})
	require.NoError(t, root.Execute())
	text := out.String()
	assert.Contains(text, "alice@example.com", "missing alice")
	assert.Contains(text, "bob@example.com", "missing bob")
	assert.Contains(text, "ACCOUNT", "missing header")
}

func TestIdentityList_AccountFilter(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_, _ = s.GetOrCreateSource("imap", "bob@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")

	root.SetArgs([]string{"identity", "list", "--account", "alice@example.com"})
	require.NoError(t, root.Execute())
	text := out.String()
	assert.Contains(t, text, "alice@example.com", "missing alice")
	assert.NotContains(t, text, "bob@example.com", "bob leaked into account-filtered output")
}

func TestIdentityList_RejectsExplicitZeroSourceID(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	_, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err)

	root.SetArgs([]string{"identity", "list", "--source-id", "0"})
	err = root.Execute()

	require.Error(t, err)
	assert.ErrorContains(t, err, "source ID must be positive")
}

func TestIdentityList_AccountWithNoneRow(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("mbox", "old-mbox-2018")

	root.SetArgs([]string{"identity", "list"})
	require.NoError(t, root.Execute())
	text := out.String()
	assert.Contains(t, text, "(none)", "expected (none) row for account with no identifiers")
}

func TestIdentityList_JSONShape(t *testing.T) {
	require := require.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")

	root.SetArgs([]string{"identity", "list", "--json"})
	require.NoError(root.Execute())
	var rows []map[string]any
	require.NoError(json.Unmarshal(out.Bytes(), &rows), "json decode (out=%s)", out.String())
	require.Len(rows, 1, "got rows %+v", rows)
	sigs, ok := rows[0]["signals"].([]any)
	require.True(ok && len(sigs) == 1 && sigs[0] == "manual", "signals=%v", rows[0]["signals"])
}

func TestIdentityList_JSONEmptySignals(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "") // empty signal

	root.SetArgs([]string{"identity", "list", "--json"})
	require.NoError(root.Execute())
	// Unmarshal into raw JSON to check the literal value (not Go nil).
	raw := out.Bytes()
	assert.Contains(string(raw), `"signals": []`, "expected signals to be [] not null")
	var rows []map[string]any
	require.NoError(json.Unmarshal(raw, &rows), "json decode (raw=%s)", raw)
	require.Len(rows, 1)
	sigs, ok := rows[0]["signals"].([]any)
	require.True(ok, "signals field is not a JSON array; got %T(%v)", rows[0]["signals"], rows[0]["signals"])
	assert.Empty(sigs, "want empty signals array")
}

func TestIdentityShow_Populated(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "account-identifier")

	root.SetArgs([]string{"identity", "show", "alice@example.com"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "alice@example.com", "missing alice")
}

func TestIdentityShow_Empty(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")

	root.SetArgs([]string{"identity", "show", "alice@example.com"})
	require.NoError(t, root.Execute())
	text := out.String()
	assert.Contains(t, text, "(none)", "missing (none) row")
	assert.Contains(t, text, "identity add", "missing hint")
}

func TestIdentityShow_SourceIDDisambiguatesDuplicateAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	gmail, err := s.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	imap, err := s.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)
	require.NoError(s.AddAccountIdentity(gmail.ID, "gmail-alias@example.test", "manual"))
	require.NoError(s.AddAccountIdentity(imap.ID, "imap-alias@example.test", "manual"))

	root.SetArgs([]string{"identity", "show", "--source-id", strconv.FormatInt(gmail.ID, 10)})
	require.NoError(root.Execute())

	assert.Contains(out.String(), "gmail-alias@example.test")
	assert.NotContains(out.String(), "imap-alias@example.test")
}

func TestIdentityShow_UnknownAccount(t *testing.T) {
	_, root, _, _ := newIdentityCLITest(t) //nolint:dogsled // helper returns 4 values; test needs only root
	root.SetArgs([]string{"identity", "show", "ghost@example.com"})
	err := root.Execute()
	require.Error(t, err)
}

func TestIdentityShow_JSONShape(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")

	root.SetArgs([]string{"identity", "show", "alice@example.com", "--json"})
	require.NoError(root.Execute())
	var rows []map[string]any
	require.NoError(json.Unmarshal(out.Bytes(), &rows), "json decode (out=%s)", out.String())
	require.Len(rows, 1, "got rows %+v", rows)
	assert.Equal("alice@example.com", rows[0]["account"], "account")
	assert.Equal("alice@example.com", rows[0]["identifier"], "identifier")
	sigs, ok := rows[0]["signals"].([]any)
	require.True(ok, "signals field is not a JSON array; got %T(%v)", rows[0]["signals"], rows[0]["signals"])
	require.Len(sigs, 1, "signals=%v", sigs)
	assert.Equal("manual", sigs[0], "signals[0]")
}

func TestIdentityShow_JSONEmpty(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")

	root.SetArgs([]string{"identity", "show", "alice@example.com", "--json"})
	require.NoError(t, root.Execute())
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &rows), "json decode (out=%s)", out.String())
	require.Empty(t, rows, "got rows %+v", rows)
}

func TestIdentityAdd_FirstTime(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")

	root.SetArgs([]string{"identity", "add", "alice@example.com", "extra@example.com"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Added extra@example.com", "missing add confirmation")
}

func TestIdentityAdd_SourceIDDisambiguatesDuplicateAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, _, _ := newIdentityCLITest(t)
	gmail, err := s.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	imap, err := s.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)

	root.SetArgs([]string{
		"identity", "add", "--source-id", strconv.FormatInt(gmail.ID, 10), "alias@example.test",
	})
	require.NoError(root.Execute())

	gmailIdentities, err := s.ListAccountIdentities(gmail.ID)
	require.NoError(err)
	assert.Len(gmailIdentities, 1)
	assert.Equal("alias@example.test", gmailIdentities[0].Address)
	imapIdentities, err := s.ListAccountIdentities(imap.ID)
	require.NoError(err)
	assert.Empty(imapIdentities)
}

func TestIdentityAdd_RejectsAccountWithSourceID(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	source, err := s.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(t, err)

	root.SetArgs([]string{
		"identity", "add", "--source-id", strconv.FormatInt(source.ID, 10),
		"shared@example.test", "alias@example.test",
	})
	err = root.Execute()
	require.Error(t, err)
	assert.ErrorContains(t, err, "mutually exclusive")
}

func TestIdentityAdd_IdempotentSameSignal(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "extra@example.com", "manual")

	root.SetArgs([]string{"identity", "add", "alice@example.com", "extra@example.com"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "already confirmed", "missing idempotent confirmation")
}

func TestIdentityAdd_AdditionalSignal(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "extra@example.com", "manual")

	root.SetArgs([]string{"identity", "add", "alice@example.com", "extra@example.com",
		"--signal", "account-identifier"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "additional signal", "missing additional-signal confirmation")
}

func TestIdentityAdd_RejectsCommaInSignal(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")
	root.SetArgs([]string{"identity", "add", "alice@example.com", "foo@example.com",
		"--signal", "a,b"})
	err := root.Execute()
	require.Error(t, err, "want comma error")
	require.ErrorContains(t, err, "comma")
}

func TestIdentityAdd_RejectsEmptyIdentifier(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")
	root.SetArgs([]string{"identity", "add", "alice@example.com", "   "})
	err := root.Execute()
	require.Error(t, err, "want empty-identifier error")
	require.ErrorContains(t, err, "empty")
}

func TestIdentityAdd_RejectsCollectionAsAccount(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_, _ = s.CreateCollectionContext(t.Context(), "team", "", []int64{a.ID})

	root.SetArgs([]string{"identity", "add", "team", "extra@example.com"})
	err := root.Execute()
	require.Error(t, err, "want collection-rejection error")
	require.ErrorContains(t, err, "collection")
}

func TestIdentityRemove_Hit(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")
	_ = s.AddAccountIdentity(a.ID, "extra@example.com", "manual")

	root.SetArgs([]string{"identity", "remove", "alice@example.com", "extra@example.com"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "Removed extra@example.com", "missing remove confirmation")
}

func TestIdentityRemove_SourceIDDisambiguatesDuplicateAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, _, _ := newIdentityCLITest(t)
	gmail, err := s.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	imap, err := s.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)
	require.NoError(s.AddAccountIdentity(gmail.ID, "shared-alias@example.test", "manual"))
	require.NoError(s.AddAccountIdentity(imap.ID, "shared-alias@example.test", "manual"))

	root.SetArgs([]string{
		"identity", "remove", "--source-id", strconv.FormatInt(gmail.ID, 10), "shared-alias@example.test",
	})
	require.NoError(root.Execute())

	gmailIdentities, err := s.ListAccountIdentities(gmail.ID)
	require.NoError(err)
	assert.Empty(gmailIdentities)
	imapIdentities, err := s.ListAccountIdentities(imap.ID)
	require.NoError(err)
	require.Len(imapIdentities, 1)
	assert.Equal("shared-alias@example.test", imapIdentities[0].Address)
}

func TestIdentityRemove_Miss(t *testing.T) {
	s, root, out, errOut := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")

	root.SetArgs([]string{"identity", "remove", "alice@example.com", "ghost@example.com"})
	err := root.Execute()
	require.Error(t, err, "expected error on miss")
	combined := out.String() + errOut.String() + err.Error()
	assert.Contains(t, combined, "Currently confirmed:", "error should hint at present identifiers")
}

func TestIdentityRemove_MissOnEmptyAccount(t *testing.T) {
	s, root, _, _ := newIdentityCLITest(t)
	_, _ = s.GetOrCreateSource("gmail", "alice@example.com")

	root.SetArgs([]string{"identity", "remove", "alice@example.com", "ghost@example.com"})
	err := root.Execute()
	require.Error(t, err, "expected error on miss")
	assert.ErrorContains(t, err, "no confirmed identifiers")
}

func TestIdentityRemove_WhitespaceIdentifier(t *testing.T) {
	_, root, _, _ := newIdentityCLITest(t) //nolint:dogsled // helper returns 4 values; test needs only root

	root.SetArgs([]string{"identity", "remove", "alice@example.com", "   "})
	err := root.Execute()
	require.Error(t, err, "expected error for whitespace identifier")
	assert.ErrorContains(t, err, "identifier must not be empty")
}

func TestIdentityRemove_LastIdentifierWarns(t *testing.T) {
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "manual")

	root.SetArgs([]string{"identity", "remove", "alice@example.com", "alice@example.com"})
	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "no confirmed identity", "missing degraded-dedup warning")
}

func TestIdentityList_CollectionFilter(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s, root, out, _ := newIdentityCLITest(t)
	a, _ := s.GetOrCreateSource("gmail", "alice@example.com")
	b, _ := s.GetOrCreateSource("gmail", "bob@example.com")
	c, _ := s.GetOrCreateSource("gmail", "carol@example.com")
	_ = s.AddAccountIdentity(a.ID, "alice@example.com", "account-identifier")
	_ = s.AddAccountIdentity(b.ID, "bob@example.com", "account-identifier")
	_ = s.AddAccountIdentity(c.ID, "carol@example.com", "account-identifier")

	_, err := s.CreateCollectionContext(t.Context(), "team", "", []int64{a.ID, b.ID})
	require.NoError(err)

	root.SetArgs([]string{"identity", "list", "--collection", "team"})
	require.NoError(root.Execute())
	text := out.String()
	assert.Contains(text, "alice@example.com", "missing alice in collection output")
	assert.Contains(text, "bob@example.com", "missing bob in collection output")
	assert.NotContains(text, "carol@example.com", "carol leaked into collection-filtered output")
}
