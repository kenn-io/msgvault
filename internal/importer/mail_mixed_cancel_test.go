package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestMailImportCancellationWithIndependentFailure(t *testing.T) {
	for _, kind := range []string{"mbox", "pst"} {
		t.Run(kind, func(t *testing.T) {
			st, dir := openTestStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failure := emlxRetryable(&attachmentCompletionError{errors.New("disk full")})
			fail := func() error { cancel(); return errors.Join(context.Canceled, failure) }
			if kind == "mbox" {
				path := filepath.Join(dir, "first.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: First\n\nBody\n"), 0o600))
				summary, err := ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.com", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
					return fail()
				}})
				require.NoError(t, err)
				require.True(t, summary.HardErrors)
				require.Positive(t, summary.Errors)
			} else {
				path, err := filepath.Abs("../pst/testdata/support.pst")
				require.NoError(t, err)
				summary, err := importPstWithBatchSize(ctx, st, path, PstImportOptions{Identifier: "owner@example.com", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
					return fail()
				}}, 1)
				require.NoError(t, err)
				require.True(t, summary.HardErrors)
				require.Positive(t, summary.Errors)
			}
		})
	}
}
