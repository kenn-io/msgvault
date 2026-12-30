package cmd

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/dedupcmd"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDeduplicateLocalAndDaemonPromptDescribeDerivationFence(t *testing.T) {
	const promptNote = "This will derive 1 RFC822 Message-ID value(s) from stored MIME after confirmation. " +
		"If that reveals a different duplicate plan, no messages will be hidden; rerun deduplicate to review it."

	t.Run("local", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		cmd := newDeduplicateRoutingTestCommand()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		require.NoError(cmd.Flags().Set("no-backup", "true"))
		f := storetest.NewOn(t, lendTestArchive(t))
		messageID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"local-prompt", "local-prompt@example.test")
		require.NoError(cmd.Flags().Set("account", f.Source.Identifier))
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\n"))

		done := captureStdout(t)
		err := dedupOptions.RunLocal(cmd, f.Store, cfg, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, promptNote)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation? [y/N]:")
		assert.NotContains(out, "reversible with --undo")
		assert.Contains(out, "Aborted.")
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, messageID), "declined derivation remains unapplied")
	})

	t.Run("daemon-backed", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		f := storetest.NewOn(t, lendTestArchive(t))
		messageID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"daemon-prompt", "daemon-prompt@example.test")
		serverCfg := config.NewDefaultConfig()
		serverCfg.Data.DataDir = t.TempDir()
		apiServer := api.NewServerWithOptions(api.ServerOptions{
			Config: serverCfg,
			Store: &storeAPIAdapter{
				store:  f.Store,
				config: serverCfg,
				logger: slog.New(slog.DiscardHandler),
			},
			Logger:        slog.New(slog.DiscardHandler),
			DaemonVersion: Version,
		})
		httpServer := httptest.NewServer(apiServer.Router())
		t.Cleanup(httpServer.Close)
		testCtx := configureRemoteDaemonForTest(t, httpServer.URL)

		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(testCtx)
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetIn(strings.NewReader("n\n"))
		cmd.SetArgs([]string{"--account", f.Source.Identifier})

		require.NoError(cmd.Execute())
		assert.Contains(stdout.String(), promptNote)
		assert.Contains(stdout.String(), "Proceed with RFC822 Message-ID derivation? [y/N]:")
		assert.NotContains(stdout.String(), "reversible with --undo")
		assert.Contains(stdout.String(), "Aborted.")
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, messageID), "planning and cancellation stay read-only")
	})

	t.Run("per-source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		cmd := newDeduplicateRoutingTestCommand()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		require.NoError(cmd.Flags().Set("no-backup", "true"))
		f := storetest.NewOn(t, lendTestArchive(t))
		messageID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"per-source-prompt", "per-source-prompt@example.test")
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\n"))

		done := captureStdout(t)
		err := dedupOptions.RunLocal(cmd, f.Store, cfg, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for test@example.com? [y/N]:")
		assert.NotContains(out, "reversible with --undo")
		assert.Contains(out, "Skipped.")
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, messageID))
	})

	t.Run("multiple sources", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		cmd := newDeduplicateRoutingTestCommand()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		require.NoError(cmd.Flags().Set("no-backup", "true"))
		f := storetest.NewOn(t, lendTestArchive(t))
		firstID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"multi-first-prompt", "multi-first-prompt@example.test")
		secondSource, err := f.Store.GetOrCreateSource("mbox", "backup@example.test")
		require.NoError(err)
		secondConversation, err := f.Store.EnsureConversation(t.Context(), secondSource.ID, "prompt-thread", "Prompt")
		require.NoError(err)
		secondID := clitest.CreatePendingRFC822Message(t, f.Store, secondSource.ID, secondConversation,
			"multi-second-prompt", "multi-second-prompt@example.test")
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\nn\n"))

		done := captureStdout(t)
		err = dedupOptions.RunLocal(cmd, f.Store, cfg, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for test@example.com? [y/N]:")
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for backup@example.test? [y/N]:")
		assert.Equal(2, strings.Count(out, "Proceed with RFC822 Message-ID derivation for"))
		assert.NotContains(out, "reversible with --undo")
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, firstID))
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, secondID))
	})
}

func TestDeduplicateNonInteractiveFormsUseDaemonRunner(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		want   []string
		stdout string
	}{
		{
			name:   "dry-run",
			args:   []string{"--account", "alice@example.com", "--dry-run"},
			want:   []string{deduplicateCommandName, "--account=alice@example.com", "--dry-run"},
			stdout: "Dry run complete. No changes made.\n",
		},
		{
			name:   "yes",
			args:   []string{"--account", "alice@example.com", "--yes"},
			want:   []string{deduplicateCommandName, "--account=alice@example.com", "--yes"},
			stdout: "Deduplication complete.\n",
		},
		{
			name:   "undo",
			args:   []string{"--undo", "batch-a", "--undo", "batch-b"},
			want:   []string{deduplicateCommandName, "--undo=batch-a", "--undo=batch-b"},
			stdout: "Restored 2 messages.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			resetDeduplicateRoutingGlobals(t)

			stdoutJSON, err := json.Marshal(tt.stdout)
			require.NoError(err, "marshal stdout")
			server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
				assert.Equal(tt.want, req.Args, "args")
			}, `{"type":"stdout","data":`+string(stdoutJSON)+`}`, `{"type":"complete"}`)
			testCtx := configureRemoteDaemonForTest(t, server.URL)

			cmd := newDeduplicateRoutingTestCommand()
			cmd.SetContext(testCtx)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetArgs(tt.args)

			require.NoError(cmd.Execute(), "deduplicate")
			assert.Equal(1, int(requests.Load()), "runner endpoint calls")
			assert.Equal(tt.stdout, stdout.String(), "stdout")
		})
	}
}

func TestDeduplicateInteractiveAccountPlansPromptsAndExecutesThroughDaemon(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, func(req daemonCLIDeduplicatePlanTestRequest) {
		assert.Equal("alice@example.com", req.Account, "account")
		assert.Empty(req.Collection, "collection")
	}, map[string]any{
		"items": []map[string]any{
			{
				"stdout":              "Scanning for duplicate messages...\n\n=== Deduplication Report ===\nDuplicate groups found: 1\nMessages to prune:      2\n",
				"duplicate_messages":  2,
				"plan_fingerprint":    "fp-account",
				"needs_confirmation":  true,
				"scope_label":         "alice@example.com",
				"source_id":           0,
				"scope_is_collection": false,
			},
		},
	}, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			deduplicateCommandName,
			"--account=alice@example.com",
			"--dedup-plan-confirmed",
			"--dedup-plan-fingerprint=fp-account",
			"--yes",
		}, req.Args, "runner args")
	}, `{"type":"stdout","data":"Merging duplicates...\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetArgs([]string{"--account", "alice@example.com"})

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(1, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Scanning for duplicate messages...", "plan stdout")
	assert.Contains(stdout.String(), "Proceed with deduplication? This will hide 2 duplicates", "prompt")
	assert.Contains(stdout.String(), "Merging duplicates...", "runner stdout")
}

func TestDeduplicateInteractiveAccountCancelDoesNotExecute(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, nil, map[string]any{
		"items": []map[string]any{
			{
				"stdout":             "Scanning for duplicate messages...\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-account",
				"needs_confirmation": true,
			},
		},
	}, nil)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetArgs([]string{"--account", "alice@example.com"})

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(0, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Aborted.", "cancel output")
}

func TestDeduplicateInteractivePerSourcePromptsShareInput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, nil, map[string]any{
		"prefix_stdout": "No --account specified; deduping each source independently.\n\n",
		"items": []map[string]any{
			{
				"stdout":             "--- alice@example.com (gmail) ---\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-alice",
				"needs_confirmation": true,
				"source_id":          101,
				"scope_label":        "alice@example.com",
			},
			{
				"stdout":             "--- bob@example.com (gmail) ---\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-bob",
				"needs_confirmation": true,
				"source_id":          202,
				"scope_label":        "bob@example.com",
			},
		},
	}, func(req daemonCLIRunTestRequest) {
		assert.Contains(req.Args, "--dedup-source-plan=101:fp-alice", "alice approval")
		assert.Contains(req.Args, "--dedup-source-plan=202:fp-bob", "bob approval")
	}, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("y\ny\n"))

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(1, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "alice@example.com", "first prompt")
	assert.Contains(stdout.String(), "bob@example.com", "second prompt")
}

func resetDeduplicateRoutingGlobals(t *testing.T) {
	t.Helper()
	saved := dedupOptions
	dedupOptions = dedupcmd.Options{}
	t.Cleanup(func() { dedupOptions = saved })
}

func newDeduplicateRoutingTestCommand() *cobra.Command {
	cmd := &cobra.Command{Use: deduplicateCommandName, RunE: runDeduplicate}
	dedupOptions.BindFlags(cmd)
	return cmd
}
