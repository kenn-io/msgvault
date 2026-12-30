package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMailImportCancellationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command *cobra.Command
		restore func(*testing.T) func()
	}{
		{"mbox", importMboxCmd, saveImportMboxState},
		{"pst", importPstCmd, saveImportPstState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			markDaemonCLISubprocessForTest(t)
			t.Cleanup(tc.restore(t))
			t.Run("canceled start returns the interrupted error", func(t *testing.T) {
				cfg := lifecycleTestConfig(t.TempDir())
				testCtx := withStoreResolverConfig(t, cfg)
				ctx, cancel := context.WithCancel(testCtx)
				cancel()
				command := &cobra.Command{Use: "import-" + tc.name}
				command.SetContext(ctx)
				var out bytes.Buffer
				command.SetOut(&out)
				command.SetErr(io.Discard)
				err := tc.command.RunE(command, []string{"archive@example.com", filepath.Join(t.TempDir(), "archive."+tc.name)})
				var interrupted *mailImportInterruptedError
				require.ErrorAs(t, err, &interrupted)
				require.Equal(t, "Import interrupted. Run again to resume.\n", out.String())
			})
			tmp := t.TempDir()
			cfg := lifecycleTestConfig(tmp)
			testCtx := withStoreResolverConfig(t, cfg)
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`)
			require.NoError(t, err)
			require.NoError(t, st.Close())
			var path string
			if tc.name == "pst" {
				path, err = filepath.Abs("../../../internal/pst/testdata/support.pst")
				require.NoError(t, err)
				importPstSourceType, importPstNoResume, importPstCheckpointInterval, importPstNoAttachments = "pst", true, 200, true
				importPstSkipFolders = []string{"Drafts"}
			} else {
				path = filepath.Join(tmp, "export.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nTo: archive@example.com\nSubject: test\n\nBody\n"), 0o600))
				importMboxSourceType, importMboxNoResume, importMboxCheckpointInterval, importMboxNoAttachments = "mbox", true, 1, true
				importMboxLabels = nil
			}
			ctx, cancel := context.WithCancel(testCtx)
			defer cancel()
			invocationFromContext(testCtx).logger = slog.New(&cancelOnLogMessageHandler{Handler: slog.DiscardHandler, message: "failed to ingest message", cancel: cancel})
			var stdout bytes.Buffer
			command := &cobra.Command{Use: "import-" + tc.name}
			command.SetContext(ctx)
			command.SetOut(&stdout)
			command.SetErr(io.Discard)
			err = tc.command.RunE(command, []string{"archive@example.com", path})
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.Error(t, err)
			require.ErrorContains(t, err, "import completed with")
		})
	}
}

func TestMailImportMixedCancellationAndFailureExit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		err         error
		cancelRoot  bool
		interrupted bool
		wantStderr  string
	}{
		{"request", fmt.Errorf("request failed: %w", &url.Error{Op: "Post", URL: "http://127.0.0.1/api/v1/cli/run", Err: context.Canceled}), true, true, "Error: Interrupted\n"},
		{"stream", fmt.Errorf("decode CLI run stream: %w", context.Canceled), true, true, "Error: Interrupted\n"},
		{"mixed", errors.Join(context.Canceled, errors.New("disk full")), true, false, "disk full"},
		{"interrupted", &mailImportInterruptedError{}, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newTestRootCmd()
			root.SilenceUsage = true
			var stderr bytes.Buffer
			root.SetErr(&stderr)
			root.SetOut(io.Discard)
			root.AddCommand(&cobra.Command{Use: "import-mbox", RunE: func(*cobra.Command, []string) error { return tc.err }})
			root.SetArgs([]string{"import-mbox"})
			ctx := t.Context()
			if tc.cancelRoot {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := executeRootContext(ctx, root)
			require.Error(t, err)
			if tc.interrupted {
				require.Equal(t, tc.wantStderr, stderr.String())
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, ExitCodeInterrupted, ExitCode(err))
			} else {
				require.Contains(t, stderr.String(), tc.wantStderr)
				require.NotEqual(t, ExitCodeInterrupted, ExitCode(err))
			}
		})
	}
}
