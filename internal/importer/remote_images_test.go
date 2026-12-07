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
	"go.kenn.io/msgvault/internal/testutil/email"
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

func TestImportImageFailureNeedsImageArchiving(t *testing.T) {
	imageFailure := func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
		return &remoteImageCompletionError{errors.New("image host unavailable")}
	}
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, st *store.Store, root, message string)
	}{
		{"deleted file", func(t *testing.T, _ *store.Store, _, message string) {
			t.Helper()
			require.NoError(t, os.Remove(message))
		}},
		{"renamed file", func(t *testing.T, _ *store.Store, _, message string) {
			t.Helper()
			require.NoError(t, os.Rename(message, message+"S"))
		}},
		{"another failure in between", func(t *testing.T, st *store.Store, root, _ string) {
			t.Helper()
			_, err := ImportMaildir(t.Context(), st, root, EMLImportOptions{Identifier: "me@example.test", NoResume: true, MaxMessageBytes: 1})
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Maildir")
			email.Maildir(t, root)
			message := filepath.Join(root, "cur", "one:2,")
			writeTestEML(t, message, "Chart")
			summary, err := ImportMaildir(t.Context(), st, root, EMLImportOptions{Identifier: "me@example.test", NoResume: true, IngestFunc: imageFailure})
			require.NoError(t, err)
			tc.change(t, st, root, message)
			count := func(opts EMLImportOptions) int64 {
				opts.Identifier, opts.NoResume = "me@example.test", true
				_, err := ImportMaildir(t.Context(), st, root, opts)
				require.NoError(t, err)
				unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
				require.NoError(t, err)
				return unresolved.Messages
			}
			require.EqualValues(t, 1, count(EMLImportOptions{}), "an import without image archiving keeps the failure")
			require.Zero(t, count(EMLImportOptions{RemoteImages: remoteimage.NewFetcher(), AttachmentsDir: filepath.Join(tmp, "attachments")}))
		})
	}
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
	err = strictRawMessageIngester(fetcher, nil)(ctx, st, src.ID, "user@example.com", t.TempDir(), nil, "message", "hash", raw, time.Time{}, slog.Default())
	require.Error(t, err)
	assert.Equal(t, "directory_remote_image", importErrorKind("directory", err))
}
