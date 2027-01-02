package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/testutil"
)

// A canceled mail import that also failed must not look merely interrupted, or
// the caller would exit as if a resume were enough.
func TestMailImportCancellationOutcomes(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject a write failure")
	path := filepath.Join(t.TempDir(), "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From sender@example.com Mon Jan 1 00:00:00 2024\nFrom: sender@example.com\nTo: archive@example.com\nSubject: test\n\nBody\n"), 0o600))
	for command, file := range map[string]string{"import-mbox": path, "import-pst": supportPST} {
		t.Run(command, func(t *testing.T) {
			t.Run("stopped before it started", func(t *testing.T) {
				f := newDaemonImportFixture(t)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				stdout, _, err := f.run(ctx, command, "archive@example.com", file)
				require.True(t, importer.OnlyErrorsOf(err, context.Canceled), "%v", err)
				require.Zero(t, f.count(t, "messages"))
				require.NotContains(t, stdout, "Import complete")
			})
			t.Run("stopped after a failure", func(t *testing.T) {
				f := newDaemonImportFixture(t)
				_, err := f.store.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages WHEN NEW.subject = 'test' BEGIN SELECT RAISE(FAIL, 'disk full'); END`)
				require.NoError(t, err)
				_, _, canceled, err := f.runCanceled(t, func(_, data string) bool {
					return strings.Contains(data, "failed to ingest message")
				}, command, "--checkpoint-interval=1", "--no-attachments", "archive@example.com", file)
				require.True(t, canceled)
				require.ErrorContains(t, err, "import completed with")
				require.NotErrorIs(t, err, context.Canceled)
			})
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
