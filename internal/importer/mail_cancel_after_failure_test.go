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

func TestMailImportCancelAndOtherFiles(t *testing.T) {
	for _, kind := range []string{"mbox", "pst"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "mbox" {
				t.Run("clean cancel allows another file", checkImportMboxCancelThenImportAnotherFile)
				t.Run("cancel then failure blocks another file", checkImportMboxFailureAfterCancelBlocksAnotherFile)
			} else {
				t.Run("clean cancel allows another file", checkImportPstCancelThenImportAnotherFile)
				t.Run("cancel then failure blocks another file", checkImportPstFailureAfterCancelBlocksAnotherFile)
			}
			t.Run("failure then cancel allows another file", func(t *testing.T) {
				st, dir := openTestStore(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				failThenCancel := func() error {
					calls++
					if calls == 1 {
						return errors.New("disk full")
					}
					cancel()
					return context.Canceled
				}
				if kind == "mbox" {
					first, second := filepath.Join(dir, "first.mbox"), filepath.Join(dir, "second.mbox")
					require.NoError(t, os.WriteFile(first, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: First\n\nBody\n\nFrom b@example.com Mon Jan 1 00:00:01 2024\nSubject: Next\n\nBody\n"), 0o600))
					require.NoError(t, os.WriteFile(second, []byte("From c@example.com Mon Jan 1 00:00:02 2024\nSubject: Other\n\nBody\n"), 0o600))
					opts := MboxImportOptions{Identifier: "owner@example.com", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
						return failThenCancel()
					}}
					summary, err := ImportMbox(ctx, st, first, opts)
					require.NoError(t, err)
					require.True(t, summary.HardErrors)
					opts.IngestFunc = nil
					_, err = ImportMbox(t.Context(), st, second, opts)
					require.NoError(t, err)
					items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
					require.NoError(t, err)
					require.NotEmpty(t, items)
					_, err = ImportMbox(t.Context(), st, first, opts)
					require.NoError(t, err)
					items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
					require.NoError(t, err)
					for _, item := range items {
						require.NotContains(t, item.SourceMessageID, "mbox:")
					}
				} else {
					first, err := filepath.Abs("../pst/testdata/support.pst")
					require.NoError(t, err)
					second, err := filepath.Abs("../pst/testdata/32-bit.pst")
					require.NoError(t, err)
					var failedID string
					opts := PstImportOptions{Identifier: "owner@example.com", IngestFunc: func(_ context.Context, _ *store.Store, _ int64, _, _ string, _ []int64, sourceID, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
						if calls == 0 {
							failedID = sourceID
						}
						return failThenCancel()
					}}
					summary, err := importPstWithBatchSize(ctx, st, first, opts, 1)
					require.NoError(t, err)
					require.True(t, summary.HardErrors)
					items, err := st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
					require.NoError(t, err)
					require.NotEmpty(t, failedID)
					found := false
					for _, item := range items {
						if item.SourceMessageID == failedID {
							found = true
						}
					}
					require.True(t, found)
					opts.IngestFunc = nil
					_, err = ImportPst(t.Context(), st, second, opts)
					require.NoError(t, err)
					items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
					require.NoError(t, err)
					found = false
					for _, item := range items {
						if item.SourceMessageID == failedID {
							found = true
						}
					}
					require.True(t, found)
					_, err = ImportPst(t.Context(), st, first, opts)
					require.NoError(t, err)
					items, err = st.ListUnresolvedSyncItemErrors(t.Context(), summary.SourceID)
					require.NoError(t, err)
					for _, item := range items {
						require.NotEqual(t, failedID, item.SourceMessageID)
					}
				}
			})
		})
	}
}
