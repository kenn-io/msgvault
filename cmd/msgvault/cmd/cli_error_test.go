package cmd

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestClassifyCLIErrorExitCodesAndHints(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	search := &cobra.Command{Use: "search"}
	root := &cobra.Command{Use: "msgvault"}
	root.AddCommand(search)

	cases := []struct {
		name     string
		cmd      *cobra.Command
		err      error
		wantExit int
		wantCode string
		wantHint string
	}{
		{
			name:     "usage error",
			cmd:      search,
			err:      usageErr(search, errors.New("unknown flag: --typo")),
			wantExit: 2,
			wantCode: "usage",
			wantHint: "run 'msgvault search --help' for flags and examples",
		},
		{
			name:     "validation error",
			cmd:      search,
			err:      validationErr(search, errors.New("invalid limit")),
			wantExit: 3,
			wantCode: "validation",
			wantHint: "run 'msgvault search --help' for flags and examples",
		},
		{
			name:     "message not found sentinel",
			cmd:      search,
			err:      store.ErrMessageNotFound,
			wantExit: 4,
			wantCode: "message_not_found",
			wantHint: "msgvault search <query> --json",
		},
		{
			name:     "vector not enabled API error",
			cmd:      search,
			err:      &daemonclient.APIError{Status: http.StatusBadRequest, Code: "vector_not_enabled", Message: "vector disabled"},
			wantExit: 5,
			wantCode: "vector_not_enabled",
			wantHint: "msgvault setup providers",
		},
		{
			name:     "draft conflict API error",
			cmd:      search,
			err:      &daemonclient.APIError{Status: http.StatusConflict, Code: "draft_conflict", Message: "conflict"},
			wantExit: 6,
			wantCode: "draft_conflict",
			wantHint: "inspect the existing provider draft",
		},
		{
			name:     "insufficient scope API error",
			cmd:      search,
			err:      &daemonclient.APIError{Status: http.StatusForbidden, Code: "insufficient_scope", Message: "denied"},
			wantExit: 7,
			wantCode: "insufficient_scope",
			wantHint: "check the provider account authorization",
		},
		{
			name:     "daemon auto-start disabled",
			cmd:      search,
			err:      errLocalDaemonAutoStartDisabled,
			wantExit: 7,
			wantCode: "unavailable",
			wantHint: "msgvault daemon status",
		},
		{
			name:     "network error",
			cmd:      search,
			err:      &net.DNSError{Err: "no such host", Name: "archive.example"},
			wantExit: 7,
			wantCode: "unavailable",
			wantHint: "msgvault daemon start",
		},
		{
			name:     "sync paused",
			cmd:      search,
			err:      ErrSyncPaused,
			wantExit: ExitCodeSyncPaused,
			wantCode: "sync_paused",
			wantHint: "msgvault account list",
		},
		{
			name:     "source command error exit code and hint",
			cmd:      search,
			err:      opserr.WithExit(opserr.NotFound(store.ErrSourceNotFound), 4, "register the profile"),
			wantExit: 4,
			wantCode: "not_found",
			wantHint: "register the profile",
		},
		{
			name:     "explicit withHint overrides default",
			cmd:      search,
			err:      withHint(opserr.Invalid(errors.New("bad input")), "pass --limit 10"),
			wantExit: 3,
			wantCode: "validation",
			wantHint: "pass --limit 10",
		},
		{
			name:     "unclassified runtime error gets no --help hint",
			cmd:      search,
			err:      errors.New("remote deletion is gated"),
			wantExit: 1,
			wantCode: "internal",
			wantHint: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyCLIError(tc.cmd, tc.err)
			assert.Equal(tc.wantExit, got.ExitCode)
			assert.Equal(tc.wantCode, got.Code)
			if tc.wantHint == "" {
				assert.Empty(got.Hint)
			} else {
				assert.Contains(got.Hint, tc.wantHint)
			}
		})
	}
}

func TestBeeperClosedDesktopCLIHint(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close()
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	cfg.Beeper.URL = srv.URL
	cfg.Beeper.RateLimitQPS = 1000
	require.NoError(t, desktop.SaveToken(cfg.TokensDir(), "synthetic"))
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(t, err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "telegram")
	require.NoError(t, err)
	adapter := &storeAPIAdapter{store: st, config: cfg, logger: testDiscardLogger()}
	var stderr bytes.Buffer
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-beeper", "--account", "signal", "--account", "telegram"}},
		func(event api.CLIRunEvent) error {
			if event.Type == cliStreamStderr {
				stderr.WriteString(event.Data)
			}
			return nil
		})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr.String(), "2 account(s) failed to sync")
	assert.Contains(t, stderr.String(), "\ntelegram:")
	assert.Contains(t, stderr.String(), "open Beeper Desktop")
	assert.NotContains(t, stderr.String(), "daemon status")
}

func TestClassifyCLIErrorNetworkHintInBackupScanner(t *testing.T) {
	assert := assert.New(t)
	t.Setenv(backupScannerEnv, strconv.Itoa(os.Getppid()))

	got := classifyCLIError(&cobra.Command{Use: "list-folders"},
		&net.DNSError{Err: "no such host", Name: "mail.example"})

	assert.Equal(7, got.ExitCode)
	assert.Equal("unavailable", got.Code)
	assert.Empty(got.Hint)
}

func TestRenderCLIErrorTextAndJSON(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	err := &cliError{
		Kind:     "usage",
		Code:     "usage",
		Message:  "unknown flag: --typo",
		Hint:     "run 'msgvault search --help' for flags and examples",
		ExitCode: 2,
	}

	var textOut bytes.Buffer
	renderCLIError(&textOut, err, false)
	assert.Equal("Error: unknown flag: --typo\nhint: run 'msgvault search --help' for flags and examples\n", textOut.String())

	var jsonOut bytes.Buffer
	renderCLIError(&jsonOut, err, true)
	var envelope struct {
		Error cliErrorRecord `json:"error"`
	}
	require.NoError(json.Unmarshal(jsonOut.Bytes(), &envelope))
	assert.Equal("usage", envelope.Error.Code)
	assert.Equal("unknown flag: --typo", envelope.Error.Message)
	assert.Equal("run 'msgvault search --help' for flags and examples", envelope.Error.Hint)
	assert.Equal(2, envelope.Error.ExitCode)
}

func TestCLIJSONRequested(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	cmd := &cobra.Command{Use: "search"}
	cmd.Flags().Bool("json", false, "output JSON")
	cmd.Flags().StringP("account", "a", "", "account")

	assert.True(cliJSONRequested(cmd, []string{"--json", "--bogus"}))
	assert.True(cliJSONRequested(cmd, []string{"--bogus", "--json=true"}))
	assert.False(cliJSONRequested(cmd, []string{"--json=false", "--bogus"}))
	assert.False(cliJSONRequested(cmd, []string{"--", "--json"}))

	noJSON := &cobra.Command{Use: "serve"}
	assert.False(cliJSONRequested(noJSON, []string{"--json"}))
}

func TestExecuteRootContextRendersJSONErrorOnMisuse(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	args := []string{"search", "--bogus", "--json"}
	rootCmd.SetArgs(args)
	inv := newInvocation()
	inv.rawArgs = args
	err := executeRootContext(withInvocation(t.Context(), inv), rootCmd)
	require.Error(err)
	assert.Equal(2, ExitCode(err))
	assert.Empty(stdout.String())

	var envelope struct {
		Error cliErrorRecord `json:"error"`
	}
	require.NoError(json.Unmarshal(stderr.Bytes(), &envelope), "stderr: %s", stderr.String())
	assert.Equal("usage", envelope.Error.Code)
	assert.Equal(2, envelope.Error.ExitCode)
	assert.Contains(envelope.Error.Hint, "msgvault search --help")
}

func TestExecuteRootContextValidationAndNotFoundExitCodes(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"` + api.APISchemaVersion + `"}`))
		case "/api/v1/messages/9999/tags":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"message_not_found","message":"not found"}`))
		case "/api/v1/messages/7/tags":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"stale_identity","message":"stale"}`))
		case "/api/v1/messages/8/tags":
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte(`{"error":"unsupported_provider","message":"unsupported provider"}`))
		case "/api/v1/messages/9/tags":
			assert.Equal(http.MethodPost, r.Method)
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte(`{"error":"unsupported_keywords","message":"unsupported keywords"}`))
		case "/api/v1/messages/10/archive":
			assert.Equal(http.MethodPost, r.Method)
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = w.Write([]byte(`{"error":"archive_unsupported","message":"archive unsupported"}`))
		case "/api/v1/cli/message", "/api/v1/cli/attachment":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found","message":"not found"}`))
		case "/api/v1/cli/draft":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(`{"type":"error","error":"revision_mismatch"}` + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.toml")
	require.NoError(os.WriteFile(cfgPath, []byte("[remote]\nurl = \""+server.URL+"\"\nallow_insecure = true\n"), 0o600))

	run := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		rootCmd.SetOut(&stdout)
		rootCmd.SetErr(&stderr)
		full := append([]string{"--home", home, "--config", cfgPath, "--no-log-file"}, args...)
		rootCmd.SetArgs(full)
		inv := newInvocation()
		inv.rawArgs = full
		err := executeRootContext(withInvocation(t.Context(), inv), rootCmd)
		return stderr.String(), err
	}

	t.Run("archive without a message ID exits 2", func(t *testing.T) {
		stderr, err := run("archive")
		assert.Equal(2, ExitCode(err))
		assert.Contains(stderr, `required flag(s) "message" not set`)
	})

	t.Run("invalid message id exits 3 with JSON diagnostic", func(t *testing.T) {
		stderr, err := run("show", "42.5", "--json")
		require.Error(err)
		assert.Equal(3, ExitCode(err))
		var env struct {
			Error cliErrorRecord `json:"error"`
		}
		require.NoError(json.Unmarshal([]byte(stderr), &env), "stderr: %s", stderr)
		assert.Equal("validation", env.Error.Code)
		assert.Equal(3, env.Error.ExitCode)
		assert.Contains(env.Error.Hint, "msgvault show --help")
	})

	t.Run("invalid attachment hash exits 3", func(t *testing.T) {
		stderr, err := run("export", "attachment", "not-a-hash")
		require.Error(err)
		assert.Equal(3, ExitCode(err))
		assert.Contains(stderr, "hint: run 'msgvault export attachment --help'")
	})

	t.Run("explicit invalid log level exits 3", func(t *testing.T) {
		stderr, err := run("--log-level", "bogus", "stats")
		require.Error(err)
		assert.Equal(3, ExitCode(err))
		assert.Contains(stderr, "hint: choose one of: debug, info, warn, error")
	})

	t.Run("missing message exits 4 with JSON diagnostic", func(t *testing.T) {
		stderr, err := run("show", "999999", "--json")
		require.Error(err)
		assert.Equal(4, ExitCode(err))
		var env struct {
			Error cliErrorRecord `json:"error"`
		}
		require.NoError(json.Unmarshal([]byte(stderr), &env), "stderr: %s", stderr)
		assert.Equal("message_not_found", env.Error.Code)
		assert.Equal(4, env.Error.ExitCode)
		assert.Contains(env.Error.Hint, "msgvault search")
	})

	for _, tc := range []struct {
		args string
		exit int
		code string
		hint string
	}{
		{"message tags 9999", 4, "message_not_found", "msgvault search"},
		{"message tags 7", 6, "stale_identity", ""},
		{"message tags 8", 7, "unsupported_provider", "msgvault account list"},
		{"message tags 9 --add work", 7, "unsupported_keywords", "msgvault message tags <id> --json"},
		{"archive --message 10", 7, "archive_unsupported", "msgvault account list"},
		{"archive --message 0", 3, "validation", "--help"},
		{"unarchive --message -1", 3, "validation", "--help"},
		{"message tags 0", 3, "validation", "--help"},
		{"message tags 7 --dry-run", 2, "usage", "--help"},
		{"sender list --limit 0", 2, "usage", "--help"},
		{"domain list --after 2026-13-01", 3, "validation", "--help"},
		{"label list --before 2026-13-01", 3, "validation", "--help"},
		{"media search words --limit 0", 2, "usage", "--help"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			aggLimit, aggAfter, aggBefore = 50, "", ""
			if tc.code == "unsupported_keywords" {
				tags, _, err := rootCmd.Find([]string{"message", "tags"})
				require.NoError(err)
				add := tags.Flags().Lookup("add")
				values, ok := add.Value.(pflag.SliceValue)
				require.True(ok, "--add must implement pflag.SliceValue")
				t.Cleanup(func() {
					assert.NoError(values.Replace(nil))
					add.Changed = false
				})
			}
			stderr, err := run(strings.Fields(tc.args + " --json")...)
			require.Error(err)
			assert.Equal(tc.exit, ExitCode(err))
			var env struct {
				Error cliErrorRecord `json:"error"`
			}
			require.NoError(json.Unmarshal([]byte(stderr), &env), "stderr: %s", stderr)
			assert.Equal(tc.code, env.Error.Code)
			assert.Contains(env.Error.Hint, tc.hint)
		})
	}

	t.Run("missing collection exits 4", func(t *testing.T) {
		_, err := run("collection", "show", "nope")
		require.Error(err)
		assert.Equal(4, ExitCode(err))
	})

	t.Run("missing attachment exits 4 with hint", func(t *testing.T) {
		hash := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		stderr, err := run("export", "attachment", hash)
		require.Error(err)
		assert.Equal(4, ExitCode(err))
		assert.Contains(stderr, "attachments[].content_hash")
	})

	t.Run("streamed draft revision_mismatch exits 6 with reload hint", func(t *testing.T) {
		stderr, err := run("draft", "edit", "draft-1", "--revision", "1", "--body", "updated")
		require.Error(err)
		assert.Equal(6, ExitCode(err))
		assert.Contains(stderr, "msgvault draft get <draft-id> --json")
	})

	t.Run("invalid draft flags exit 2 with the draft error code", func(t *testing.T) {
		for _, args := range [][]string{
			{"draft", "get", "draft-1", "--json=false"},
			{"draft", "reply", "42", "--body=test", "--all=false"},
			{"draft", "delete", "--revision=1", "--", "draft-1"},
		} {
			_, err := run(args...)
			require.Error(err)
			assert.Equal(2, ExitCode(err))
			assert.Equal("invalid_args", classifyCLIError(nil, err).Code)
		}
	})
}

func TestClassifyCLIErrorMissingFileNotUnavailable(t *testing.T) {
	missing := fmt.Errorf("open archive: %w", &os.PathError{Op: "lstat", Path: "missing.zip", Err: syscall.ENOENT})
	got := classifyCLIError(&cobra.Command{Use: "import-tiktok"}, missing)
	assert.Equal(t, 4, got.ExitCode)
	assert.Equal(t, "not_found", got.Code)
	assert.Empty(t, got.Hint)

	denied := &os.PathError{Op: "open", Path: "secret.zip", Err: syscall.EACCES}
	gotDenied := classifyCLIError(&cobra.Command{Use: "import-tiktok"}, denied)
	assert.NotEqual(t, 7, gotDenied.ExitCode)
	assert.NotEqual(t, "unavailable", gotDenied.Code)

	personNotFound := &daemonclient.APIError{Status: http.StatusNotFound, Code: "person_not_found", Message: "Person profile not found"}
	assert.Equal(t, 4, ExitCode(personNotFound))
}

func TestProxiedChildPreservesExitCode(t *testing.T) {
	t.Run("exit_code stream event", func(t *testing.T) {
		server, _ := newDaemonCLIRunnerTestServer(t, nil,
			`{"type":"stderr","data":"{\"error\":{\"code\":\"not_found\",\"message\":\"open archive: lstat missing.zip: no such file or directory\",\"exit_code\":4}}\n"}`,
			`{"type":"exit_code","data":"4"}`,
			`{"type":"error","error":"`+cliSubprocessExitSentinel+`"}`,
		)
		dataDir := t.TempDir()
		writeStatsHTTPDaemonRuntime(t, dataDir, server)
		cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})

		var stderr bytes.Buffer
		cmd := newImportTikTokCmd(forwardImport)
		cmd.SetContext(ctx)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"someone", "missing.zip", "--json"})
		err := cmd.Execute()
		require.ErrorIs(t, err, errCLISubprocessProxied)
		assert.Equal(t, 4, ExitCode(err))
		var payload struct {
			Error cliErrorRecord `json:"error"`
		}
		require.NoError(t, json.Unmarshal(stderr.Bytes(), &payload))
		assert.Equal(t, payload.Error.ExitCode, ExitCode(err))
	})

	t.Run("fallback to json stderr from older daemon", func(t *testing.T) {
		server, _ := newDaemonCLIRunnerTestServer(t, nil,
			`{"type":"stderr","data":"{\"error\":{\"code\":\"validation\",\"message\":\"bad flag\",\"exit_code\":3}}\n"}`,
			`{"type":"error","error":"`+cliSubprocessExitSentinel+`"}`,
		)
		dataDir := t.TempDir()
		writeStatsHTTPDaemonRuntime(t, dataDir, server)
		cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})

		var stderr bytes.Buffer
		cmd := newImportTikTokCmd(forwardImport)
		cmd.SetContext(ctx)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"someone", "missing.zip", "--json"})
		err := cmd.Execute()
		require.ErrorIs(t, err, errCLISubprocessProxied)
		assert.Equal(t, 3, ExitCode(err))
	})
}

func TestClassifyUnixSocketNotExistAsUnavailable(t *testing.T) {
	t.Parallel()
	sockErr := &net.OpError{
		Op:  "dial",
		Net: "unix",
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ENOENT},
	}
	got := classifyCLIError(nil, sockErr)
	assert.Equal(t, 7, got.ExitCode)
	assert.Equal(t, "unavailable", got.Code)
}

func TestSyncHTTPPreservesDaemonExitCodeWithoutDuplicateError(t *testing.T) {
	for _, tc := range []struct {
		name string
		full bool
		path string
	}{
		{name: "sync", full: false, path: "/api/v1/cli/sync"},
		{name: "sync-full", full: true, path: "/api/v1/cli/sync-full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService,
				Version: Version,
			}))
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"2.4.0"}`))
			})
			mux.HandleFunc("/api/v1/cli/accounts", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"accounts":[]}`))
			})
			mux.HandleFunc(tc.path, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprintln(w, `{"type":"stderr","data":"Error: source 999999 not found\n"}`)
				_, _ = fmt.Fprintln(w, `{"type":"exit_code","data":"4"}`)
				_, _ = fmt.Fprintf(w, "{\"type\":\"error\",\"error\":%q}\n", cliSubprocessExitSentinel)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			dataDir := t.TempDir()
			writeStatsHTTPDaemonRuntime(t, dataDir, server)
			cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})

			var stderr bytes.Buffer
			cmd := &cobra.Command{Use: tc.name}
			cmd.SetContext(ctx)
			cmd.SetErr(&stderr)

			err := runSyncHTTP(cmd, daemonclient.CLISyncRequest{
				Full:        tc.full,
				SourceID:    999999,
				SourceIDSet: true,
			})
			require.ErrorIs(t, err, errCLISubprocessProxied)
			assert.Equal(t, 4, ExitCode(err))
			assert.True(t, cmd.SilenceErrors, "proxied sync error must silence duplicate cobra error output")
			assert.Contains(t, stderr.String(), "source 999999 not found")
			assert.NotContains(t, stderr.String(), cliSubprocessExitSentinel)
		})
	}
}
