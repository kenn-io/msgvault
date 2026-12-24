package sync

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncRemoteImagesRequireOptIn(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("gmail", "user@example.com")
			require.NoError(err)
			var requests atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nsynthetic"))
			}))
			defer upstream.Close()
			var fetcher *remoteimage.Fetcher
			if enabled {
				fetcher = remoteimage.NewFetcher()
				fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
				}
			}
			raw := []byte("From: user@example.com\r\nTo: other@example.com\r\nSubject: Receipt\r\nContent-Type: text/html\r\n\r\n<img src=\"http://images.example/chart\">")
			syncer := New(nil, st, &Options{AttachmentsDir: t.TempDir(), RemoteImages: fetcher})
			runID, err := st.StartSync(src.ID, "full")
			require.NoError(err)
			syncer.setAcquisitionReplay(runID, nil)
			_, err = syncer.ingestMessage(t.Context(), src.ID, &gmail.RawMessage{ID: "message", Raw: raw}, "thread", nil)
			require.NoError(err)
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&id))
			refs, err := st.MessageRemoteImages(id)
			require.NoError(err)
			if enabled {
				assert.Len(refs, 1)
				assert.Equal(int64(1), requests.Load())
			} else {
				assert.Empty(refs)
				assert.Zero(requests.Load())
			}
			saved, err := st.GetMessageRaw(id)
			require.NoError(err)
			assert.Equal(raw, saved)
		})
	}
}

// imageRetryEnv archives a message whose remote image cannot be fetched.
func imageRetryEnv(t *testing.T) (e *TestEnv, source *store.Source, sync func(*remoteimage.Fetcher) *gmail.SyncSummary, age func(time.Duration)) {
	t.Helper()
	e = attachmentPersistenceEnv(t)
	dir := filepath.Join(e.TmpDir, "attachments")
	e.Mock.AddMessage("with-image", revisionHTMLMIME(), []string{"INBOX"})
	_, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir}).Full(t.Context(), testEmail)
	require.NoError(t, err)
	source = e.CreateSource(t)
	runID, err := e.Store.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, e.Store.RecordSyncRunItem(store.SyncRunItem{
		SyncRunID: runID, SourceMessageID: "with-image", Phase: syncItemPhaseIngest, Status: store.SyncRunItemStatusError,
		ErrorKind: syncItemKindRemoteImageError, ErrorMessage: store.SyncRunItemFilesPendingMessage,
	}))
	require.NoError(t, e.Store.FailSync(runID, "interrupted"))
	sync = func(images *remoteimage.Fetcher) *gmail.SyncSummary {
		summary, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir, RemoteImages: images}).Incremental(t.Context(), source)
		require.NoError(t, err)
		return summary
	}
	age = func(by time.Duration) {
		_, err := e.Store.DB().ExecContext(t.Context(), e.Store.Rebind(`UPDATE sync_run_items SET created_at = ?`), time.Now().UTC().Add(-by))
		require.NoError(t, err)
	}
	return e, source, sync, age
}

func TestFailingRemoteImagesAreRetriedLessOftenAndThenDropped(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	e, source, sync, age := imageRetryEnv(t)
	attempts := 0
	down := revisionImageFetcher(func(context.Context, string, string) (net.Conn, error) {
		attempts++
		return nil, errors.New("host is down")
	})
	for range 3 {
		assert.EqualValues(1, sync(nil).Errors)
	}
	assert.EqualValues(1, sync(down).Errors)
	assert.EqualValues(1, sync(down).Errors)
	assert.Equal(2, attempts, "the first retry does not wait, and runs with downloads turned off do not count")
	for range 3 {
		assert.Zero(sync(down).Errors)
	}
	assert.Equal(2, attempts, "the next retry waits an hour")
	debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	require.Len(debt, 1, "postponed work must stay pending")

	for range 12 {
		age(100 * time.Hour)
		sync(down)
	}
	assert.Equal(maxImageAttempts, attempts)
	debt, err = e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	assert.Empty(debt)
}

// serial: changes maxImageReplayTime.
func TestRemoteImageRetriesLeaveTimeForNewMail(t *testing.T) {
	previous := maxImageReplayTime
	t.Cleanup(func() { maxImageReplayTime = previous })
	e, source, sync, _ := imageRetryEnv(t)
	images, requests := revisionImageServer(t)

	maxImageReplayTime = 0
	assert.Zero(t, sync(images).Errors)
	assert.Zero(t, requests.Load(), "this run has no time left for earlier images")

	maxImageReplayTime = previous
	assert.Zero(t, sync(images).Errors)
	assert.EqualValues(t, 1, requests.Load())
	debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Empty(t, debt)
}
