package sync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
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

// imageRetryEnv archives messages whose remote image is still to be fetched.
func imageRetryEnv(t *testing.T, ids ...string) (e *TestEnv, source *store.Source, sync func(*remoteimage.Fetcher) *gmail.SyncSummary, age func(time.Duration)) {
	t.Helper()
	e = attachmentPersistenceEnv(t)
	dir := filepath.Join(e.TmpDir, "attachments")
	for _, id := range ids {
		e.Mock.AddMessage(id, revisionHTMLMIME(), []string{"INBOX"})
	}
	_, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir}).Full(t.Context(), testEmail)
	require.NoError(t, err)
	source = e.CreateSource(t)
	runID, err := e.Store.StartSync(source.ID, "incremental")
	require.NoError(t, err)
	for _, id := range ids {
		require.NoError(t, e.Store.RecordSyncRunItem(store.SyncRunItem{
			SyncRunID: runID, SourceMessageID: id, Phase: syncItemPhaseIngest, Status: store.SyncRunItemStatusError,
			ErrorKind: syncItemKindRemoteImageError, ErrorMessage: store.SyncRunItemFilesPendingMessage,
		}))
	}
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
	e, source, sync, age := imageRetryEnv(t, "with-image")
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
	assert, require := assert.New(t), require.New(t)
	previous := maxImageReplayTime
	t.Cleanup(func() { maxImageReplayTime = previous })
	e, source, sync, _ := imageRetryEnv(t, "first", "second")
	images, requests := revisionImageServer(t)
	e.Mock.AddMessage("new-mail", testMIME(), []string{"INBOX"})
	e.SetHistory(1001, historyAdded("new-mail"))

	maxImageReplayTime = 1 // Any download uses it up.
	summary := sync(images)
	assert.Zero(summary.Errors)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.EqualValues(1, requests.Load(), "the first message uses up the time for earlier images")
	debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	require.Len(debt, 1)
	assert.Equal("second", debt[0].SourceMessageID)

	assert.Zero(sync(images).Errors)
	assert.EqualValues(2, requests.Load())
	debt, err = e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(err)
	assert.Empty(debt)
}

func TestFailingAttachmentsDoNotRequestFinishedImagesAgain(t *testing.T) {
	for _, olderDebt := range []bool{false, true} {
		t.Run(fmt.Sprintf("older debt=%t", olderDebt), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			e := attachmentPersistenceEnv(t)
			source := e.CreateSourceWithHistory(t, "1000")
			dir := filepath.Join(e.TmpDir, "blocked")
			require.NoError(os.WriteFile(dir, []byte("not a folder"), 0600))
			var requests atomic.Int64
			gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNotFound)
			}))
			t.Cleanup(gone.Close)
			options := &Options{AttachmentsDir: dir, RemoteImages: revisionImageFetcher(func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(gone.URL, "http://"))
			})}
			e.Mock.AddMessage("message", revisionHTMLMIME(), []string{"INBOX"})
			e.SetHistory(1001, historyAdded("message"))
			first := *options
			if olderDebt {
				first.RemoteImages = nil
			}
			_, err := New(e.Mock, e.Store, &first).Incremental(t.Context(), source)
			require.NoError(err)
			source, err = e.Store.GetSourceByID(source.ID)
			require.NoError(err)
			for range 3 {
				summary, err := New(e.Mock, e.Store, options).Incremental(t.Context(), source)
				require.NoError(err)
				assert.EqualValues(1, summary.Errors)
			}
			assert.EqualValues(1, requests.Load())
			debt, err := e.Store.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
			require.NoError(err)
			require.Len(debt, 1)
			assert.Equal(syncItemKindAttachmentError, debt[0].ErrorKind, "the attachment stays pending")
		})
	}
}
