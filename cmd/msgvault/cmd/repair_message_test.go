package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestRepairMessageCommandValidatesModeAndSourceScope(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing repair reference", want: "requires exactly one message reference unless --audit is set"},
		{name: "multiple repair references", args: []string{"one", "two"}, want: "requires exactly one message reference unless --audit is set"},
		{name: "audit rejects reference", args: []string{"--audit", "one"}, want: "--audit does not accept a message reference"},
		{name: "zero source", args: []string{"one", "--source-id", "0"}, want: "--source-id must be a positive integer"},
		{name: "negative source", args: []string{"--audit", "--source-id", "-1"}, want: "--source-id must be a positive integer"},
		{name: "repair rejects json", args: []string{"one", "--json"}, want: "--json requires --audit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opened := false
			command := repaircmd.Message(func(*cobra.Command) repaircmd.MessageRuntime {
				open := func(context.Context) (*store.Store, func(), error) {
					opened = true
					return nil, func() {}, errors.New("must not open store")
				}
				return repaircmd.MessageRuntime{
					OpenWritable: open,
					IsSubprocess: true, UsageError: usageErr, OpenReadOnly: open,
				}
			})
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs(test.args)

			err := command.Execute()
			require.ErrorContains(t, err, test.want)
			assert.False(t, opened)
			assert.Equal(t, 2, ExitCode(err), "invocation errors classify as usage errors")
		})
	}
}

func TestRepairMessageCommandUsesDedicatedRemoteEndpoint(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantBody   generated.CLIRepairMessageRequest
		stdoutLine string
		stderrLine string
	}{
		{
			name: "repair",
			args: []string{"gmail-42", "--source-id", "7"},
			wantBody: generated.CLIRepairMessageRequest{
				Reference: new("gmail-42"),
				SourceID:  new(int64(7)),
			},
			stdoutLine: "repaired remote message\n",
			stderrLine: "repair warning\n",
		},
		{
			name: "audit JSON",
			args: []string{"--audit", "--source-id", "7", "--json"},
			wantBody: generated.CLIRepairMessageRequest{
				Audit:    new(true),
				JSON:     new(true),
				SourceID: new(int64(7)),
			},
			stdoutLine: `{"internal_id":42,"status":"mismatch"}` + "\n",
			stderrLine: "audit warning\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var paths []string
			var preflightCalls atomic.Int32
			var readOnlyCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/api/v1/cli/repair-message":
					assert.Equal(http.MethodPost, r.Method)
					assert.Empty(r.URL.RawQuery)
					var got generated.CLIRepairMessageRequest
					if !assert.NoError(json.NewDecoder(r.Body).Decode(&got)) {
						return
					}
					assert.Equal(test.wantBody, got)
					w.Header().Set("Content-Type", "application/x-ndjson")
					_, _ = w.Write([]byte(`{"type":"stdout","data":` + string(marshalRepairCommandJSON(t, test.stdoutLine)) + `}` + "\n"))
					_, _ = w.Write([]byte(`{"type":"stderr","data":` + string(marshalRepairCommandJSON(t, test.stderrLine)) + `}` + "\n"))
					_, _ = w.Write([]byte(`{"type":"complete"}` + "\n"))
				default:
					http.Error(w, "unexpected endpoint", http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			testCtx := configureRemoteSyncTest(t, server.URL)
			command := repaircmd.Message(func(cmd *cobra.Command) repaircmd.MessageRuntime {
				rt := repairMessageRuntime(cmd)
				open := rt.OpenDaemon
				rt.OpenDaemon = func(ctx context.Context) (repaircmd.MessageDaemon, error) {
					daemon, err := open(ctx)
					daemon.Preflight = func(context.Context, int64) error {
						preflightCalls.Add(1)
						return errors.New("configured remote must not run local OAuth preflight")
					}
					return daemon, err
				}
				rt.OpenReadOnly = func(context.Context) (*store.Store, func(), error) {
					readOnlyCalls.Add(1)
					return nil, func() {}, errors.New("configured remote must not require the local archive")
				}
				return rt
			})
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			command.SetContext(testCtx)
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			command.SetArgs(test.args)

			require.NoError(command.Execute())
			assert.Equal([]string{"/api/v1/cli/repair-message"}, paths)
			assert.Equal(test.stdoutLine, stdout.String())
			assert.Equal(test.stderrLine, stderr.String())
			assert.Zero(preflightCalls.Load())
			assert.Zero(readOnlyCalls.Load())
		})
	}
}

func marshalRepairCommandJSON(t *testing.T, value string) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return encoded
}
