package importer

import (
	"bytes"
	"context"
	"errors"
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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportEmlxRemoteImageFailureIsWarning(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st, tmp := openTestStore(t)
	requirements.True(st.FTS5Available())
	var requests atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	raw := []byte("From: sender@example.test\r\nTo: owner@example.test\r\n" +
		"Message-ID: <optional-image@example.test>\r\nSubject: Optional image\r\n" +
		"Content-Type: text/html\r\n\r\n<p>optionalimageneedle</p><img src=\"http://images.example/chart\">")
	root := filepath.Join(tmp, "Inbox.mbox")
	mkMailboxDir(t, root, map[string][]byte{"1.emlx": raw})
	var logs bytes.Buffer
	opts := EmlxImportOptions{
		Identifier: "owner@example.test", RemoteImages: fetcher,
		AttachmentsDir: filepath.Join(tmp, "attachments"),
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
	}
	for _, phase := range []string{"first", "repeat", "full reconciliation"} {
		t.Run(phase, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			logs.Reset()
			opts.FullReconcile = phase == "full reconciliation"
			summary, err := ImportEmlxDir(t.Context(), st, root, opts)
			requirements.NoError(err)
			assertions.False(summary.HardErrors, "optional image fetching must remain best-effort")
			assertions.Zero(summary.Errors)
			assertions.Equal(int64(1), summary.MessagesProcessed)
			assertions.Zero(summary.FilesUnchanged, "remote image dependencies cannot authorize filesystem cache hits")
			if phase != "repeat" {
				assertions.Contains(logs.String(), "failed to archive remote image")
			}
			var messageID int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&messageID))
			saved, err := st.GetMessageRawContext(t.Context(), messageID)
			requirements.NoError(err)
			assertions.Equal(raw, saved)
			labels, err := st.MessageLabelIDsContext(t.Context(), messageID)
			requirements.NoError(err)
			assertions.Len(labels, 1)
			var indexed int
			requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'optionalimageneedle'").Scan(&indexed))
			assertions.Equal(1, indexed)
			refs, err := st.MessageRemoteImages(messageID)
			requirements.NoError(err)
			assertions.Empty(refs)
		})
	}
	assertions.Equal(int64(2), requests.Load(), "first import and forced reconciliation exercise the real failed fetch")
}

func TestRawImportRemoteImagesRequireOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "disabled"
		if enabled {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("eml", "user@example.com")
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
			err = rawMessageIngester(fetcher, nil)(t.Context(), st, src.ID, "user@example.com", t.TempDir(), nil, "message", "hash", raw, time.Time{}, slog.Default())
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

func TestImportEMLRemoteImageFailureStaysUnresolved(t *testing.T) {
	st, tmp := openTestStore(t)
	var failing atomic.Bool
	failing.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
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
	mailbox := filepath.Join(tmp, "export", "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mailbox, "1.eml"), []byte("From: a@example.test\r\nTo: b@example.test\r\nSubject: Chart\r\nContent-Type: text/html\r\n\r\n<img src=\"http://images.example/chart\">"), 0o600))
	opts := EMLImportOptions{Identifier: "me@example.test", NoResume: true, RemoteImages: fetcher, AttachmentsDir: filepath.Join(tmp, "attachments")}
	summary, err := ImportEMLDir(t.Context(), st, filepath.Join(tmp, "export"), opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{filepath.Join(mailbox, "1.eml")}}}, unresolved.Groups)

	// An import with image archiving off leaves the images missing.
	off := opts
	off.RemoteImages = nil
	_, err = ImportEMLDir(t.Context(), st, filepath.Join(tmp, "export"), off)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Len(t, unresolved.Groups, 1)
	assert.True(t, unresolved.PendingImages)

	failing.Store(false)
	_, err = ImportEMLDir(t.Context(), st, filepath.Join(tmp, "export"), opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, unresolved.Groups)
}

func TestImportMboxImageFailureSurvivesAnotherFailure(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: Chart\n\nBody\n"), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true,
		IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			return &remoteImageCompletionError{errors.New("image host unavailable")}
		}}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.IngestFunc, opts.MaxMessageBytes = nil, 1
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	opts.MaxMessageBytes = 0
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.EqualValues(t, 1, unresolved.Messages, "an import without image archiving keeps the failure")
	opts.RemoteImages, opts.AttachmentsDir = remoteimage.NewFetcher(), filepath.Join(tmp, "attachments")
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, unresolved.Groups)
}

func TestRawImportCancelledDuringImageDownloadKeepsImageFailure(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("eml", "user@example.com")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	raw := []byte("From: user@example.com\r\nTo: other@example.com\r\nSubject: Chart\r\nContent-Type: text/html\r\n\r\n<img src=\"http://images.example/chart\">")
	err = strictRawMessageIngester(fetcher, false, nil)(ctx, st, src.ID, "user@example.com", t.TempDir(), nil, "message", "hash", raw, time.Time{}, slog.Default())
	require.Error(t, err)
	assert.Equal(t, "directory_remote_image", importErrorKind("directory", err))
}

func TestImportContentFailureNeedsStorageThroughLaterFailures(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "export")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "Chart")
	unresolved := func(opts EMLImportOptions) store.UnresolvedSummary {
		t.Helper()
		opts.Identifier, opts.NoResume = "me@example.test", true
		summary, err := ImportEMLDir(t.Context(), st, root, opts)
		require.NoError(t, err)
		got, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
		require.NoError(t, err)
		return got
	}
	// Attachments and images both fail, then a later import can't read the file.
	unresolved(EMLImportOptions{IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
		return errors.Join(&attachmentCompletionError{errors.New("disk full")}, &remoteImageCompletionError{errors.New("image host unavailable")})
	}})
	got := unresolved(EMLImportOptions{MaxMessageBytes: 1})
	require.Equal(t, store.UnresolvedCauseTooLarge, got.Groups[0].Cause)
	assert.True(t, got.PendingImages, "the file still needs its images")

	attachments := filepath.Join(tmp, "attachments")
	require.EqualValues(t, 1, unresolved(EMLImportOptions{}).Messages, "a clean read without image archiving or attachment storage")
	require.EqualValues(t, 1, unresolved(EMLImportOptions{RemoteImages: remoteimage.NewFetcher()}).Messages, "a clean read without attachment storage")
	require.EqualValues(t, 1, unresolved(EMLImportOptions{AttachmentsDir: attachments}).Messages, "a clean read without image archiving")
	assert.Empty(t, unresolved(EMLImportOptions{RemoteImages: remoteimage.NewFetcher(), AttachmentsDir: attachments}).Groups)
}

func imageServerFetcher(t *testing.T) *remoteimage.Fetcher {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\nsynthetic"))
	}))
	t.Cleanup(upstream.Close)
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	return fetcher
}

func TestImportWithoutAttachmentStorageRecordsNoImageFailure(t *testing.T) {
	st, tmp := openTestStore(t)
	mailbox := filepath.Join(tmp, "export", "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "Plain")
	summary, err := ImportEMLDir(t.Context(), st, filepath.Join(tmp, "export"), EMLImportOptions{Identifier: "me@example.test", NoResume: true, RemoteImages: imageServerFetcher(t)})
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, unresolved.Groups)
}

func TestImportMboxRetryKeepsArchivedImageCount(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "export.mbox")
	html := "From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nTo: b@example.com\nSubject: Chart\nContent-Type: text/html\n\n<img src=\"http://images.example/chart\">\n\n"
	large := "From a@example.com Mon Jan 1 00:00:01 2024\nSubject: " + strings.Repeat("x", 1000) + "\n\nBody\n"
	require.NoError(t, os.WriteFile(path, []byte(html+large), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, MaxMessageBytes: 500, RemoteImages: imageServerFetcher(t), AttachmentsDir: filepath.Join(tmp, "attachments")}
	_, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	count := func() int {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT attachment_count FROM messages WHERE subject = 'Chart'`).Scan(&n))
		return n
	}
	archived := count()
	require.Positive(t, archived)
	opts.MaxMessageBytes, opts.RemoteImages = 0, nil
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	assert.Equal(t, archived, count())
}

func TestImportMboxRemoteImageFailureStaysUnresolved(t *testing.T) {
	st, tmp := openTestStore(t)
	var failing atomic.Bool
	failing.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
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
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nTo: b@example.com\nSubject: Chart\nContent-Type: text/html\n\n<img src=\"http://images.example/chart\">\n"), 0o600))
	opts := MboxImportOptions{Identifier: "me@example.com", NoResume: true, RemoteImages: fetcher, AttachmentsDir: filepath.Join(tmp, "attachments")}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"export.mbox, message 1"}}}, unresolved.Groups)

	failing.Store(false)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	assert.Empty(t, unresolved.Groups)
}

func TestPstIngestCancelledDuringImageDownloadKeepsThreadingFacts(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "user@example.com")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	fetcher := remoteimage.NewFetcher()
	fetcher.LookupNetIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	fetcher.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(upstream.URL, "http://"))
	}
	// The reply names an absent ancestor first and its archived parent second.
	raw := []byte("From: user@example.com\r\nTo: other@example.com\r\nSubject: Re: Chart\r\nMessage-ID: <reply@example.com>\r\nIn-Reply-To: <parent@example.com>\r\nReferences: <root@example.com> <parent@example.com>\r\nContent-Type: text/html\r\n\r\n<img src=\"http://images.example/chart\">")
	err = pstMessageIngester(fetcher, nil)(ctx, st, src.ID, "user@example.com", t.TempDir(), nil, "pst-a-1", "hash", raw, time.Time{}, slog.Default())
	require.Error(t, err)
	var metadata string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE source_message_id = 'pst-a-1'`).Scan(&metadata))
	assert.Contains(t, metadata, "root@example.com", "the saved reply keeps its PST thread key")
}
