package importer

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMboxCancelDuringRemoteImageDownloadThenResume(t *testing.T) {
	st, tmp := openTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first atomic.Bool
	first.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.Swap(false) {
			cancel()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nsynthetic"))
	}))
	defer upstream.Close()
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	path := filepath.Join(tmp, "export.mbox")
	body := "From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nTo: b@example.com\nSubject: Chart\nContent-Type: text/html\n\n<img src=\"http://images.example/chart\">\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", RemoteImages: fetcher, AttachmentsDir: filepath.Join(tmp, "attachments")}
	summary, err := ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.False(t, summary.HardErrors)
	require.Zero(t, summary.Errors)

	resumed, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.True(t, resumed.WasResumed)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE subject = 'Chart'`).Scan(&id))
	refs, err := st.MessageRemoteImages(id)
	require.NoError(t, err)
	require.NotEmpty(t, refs, "the resumed import must archive the image the cancel interrupted")
}

func TestImportMboxCancelDuringInterruptedImageRepair(t *testing.T) {
	st, tmp := openTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first atomic.Bool
	first.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if first.Swap(false) {
			cancel()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nsynthetic"))
	}))
	defer upstream.Close()
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	path := filepath.Join(tmp, "export.mbox")
	body := "From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nSubject: Chart\nContent-Type: text/html\n\n<img src=\"http://images.example/chart\">\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, RemoteImages: fetcher, AttachmentsDir: filepath.Join(tmp, "attachments")}
	crash := opts
	crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
		require.NoError(t, ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, msg, log))
		panic("interrupted")
	}
	require.Panics(t, func() { _, _ = ImportMbox(t.Context(), st, path, crash) })
	var sourceID, messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT source_id, id FROM messages`).Scan(&sourceID, &messageID))
	_, err := ImportMbox(ctx, st, path, opts)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	unresolved, err := st.SummarizeUnresolved(t.Context(), sourceID)
	require.NoError(t, err)
	require.EqualValues(t, 1, unresolved.Messages)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), sourceID)
	require.NoError(t, err)
	require.Zero(t, unresolved.Messages)
	refs, err := st.MessageRemoteImages(messageID)
	require.NoError(t, err)
	require.NotEmpty(t, refs)
}
