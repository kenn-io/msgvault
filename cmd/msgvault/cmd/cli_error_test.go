package cmd

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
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
			err:      &sourceCommandError{err: opserr.NotFound(store.ErrSourceNotFound), code: 4, hint: "register the profile"},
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
