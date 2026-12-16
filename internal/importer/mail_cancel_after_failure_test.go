package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMboxFailureThenCancelAllowsAnotherFile(t *testing.T) {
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
	first, second := filepath.Join(dir, "first.mbox"), filepath.Join(dir, "second.mbox")
	require.NoError(t, os.WriteFile(first, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: First\n\nBody\n\nFrom b@example.com Mon Jan 1 00:00:01 2024\nSubject: Next\n\nBody\n"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("From c@example.com Mon Jan 1 00:00:02 2024\nSubject: Other\n\nBody\n"), 0o600))
	opts := MboxImportOptions{Identifier: "owner@example.com", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
		return failThenCancel()
	}}
	_, err := ImportMbox(ctx, st, first, opts)
	require.NoError(t, err)
	opts.IngestFunc = nil
	_, err = ImportMbox(t.Context(), st, second, opts)
	require.NoError(t, err)
}
