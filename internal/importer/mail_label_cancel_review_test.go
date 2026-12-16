//go:build cgo

package importer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelInLabelContext cancels when the database begins the label lookup.
type cancelInLabelContext struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelInLabelContext) Done() <-chan struct{} {
	var pcs [32]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".(*Store).EnsureLabel") {
			c.cancel()
			break
		}
		if !more {
			break
		}
	}
	return c.Context.Done()
}

func TestReviewCancelDuringLabelCreation(t *testing.T) {
	for _, kind := range []string{"mbox", "pst"} {
		t.Run(kind, func(t *testing.T) {
			st, dir := openTestStore(t)
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := cancelInLabelContext{Context: base, cancel: cancel}
			var sourceID int64
			if kind == "mbox" {
				path := filepath.Join(dir, "mail.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
				_, err := ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.com", Labels: []string{"Inbox"}})
				require.ErrorIs(t, err, context.Canceled)
				src, err := st.GetOrCreateSource("mbox", "owner@example.com")
				require.NoError(t, err)
				sourceID = src.ID
			} else {
				summary, err := importPstWithBatchSize(ctx, st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "owner@example.com"}, 2)
				require.NoError(t, err)
				require.NotNil(t, summary)
				assert.Zero(t, summary.Errors)
				sourceID = summary.SourceID
			}
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			run, err := st.GetLatestSync(sourceID)
			require.NoError(t, err)
			assert.Equal(t, "cancelled", run.Status)
			assert.Zero(t, run.ErrorsCount)
		})
	}
}
