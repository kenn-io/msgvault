package slack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSlackMediaFailureDetails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		transport      *recordingTransport
		reason         string
		storageFailure bool
		skip           bool
		retry          bool
	}{
		{name: "server error", transport: &recordingTransport{status: http.StatusServiceUnavailable}, reason: "slack file GET: status 503", skip: true},
		{name: "successful retry", transport: &recordingTransport{status: http.StatusServiceUnavailable}, reason: "slack file GET: status 503", retry: true},
		{name: "download URL stripped", transport: &recordingTransport{err: errors.New("dial tcp: i/o timeout")}, reason: "dial tcp: i/o timeout"},
		{name: "long reason", transport: &recordingTransport{err: errors.New(strings.Repeat("界", 250))}, reason: strings.Repeat("界", 250)},
		{name: "invalid UTF-8 storage path", transport: &recordingTransport{body: "pdf bytes"}, storageFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.storageFailure && runtime.GOOS != "linux" {
				t.Skip("requires a filesystem that accepts invalid UTF-8 filenames")
			}
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			fileURL := "https://files.slack.com/files-pri/T01-F_FAILURE/" + strings.Repeat("x", 400)
			f.conv("C01").Msgs[6].Files = []map[string]any{{
				"id": "F_FAILURE", "name": "report.pdf", "mimetype": "application/pdf", "size": 5,
				"url_private": fileURL, "permalink": "https://testers.slack.com/files/F_FAILURE",
			}}
			srv := f.serve()
			defer srv.Close()
			client := NewClient(srv.URL, "xoxp-test")
			client.disableRateLimits()
			client.mediaTransport = tc.transport
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, client, "T01")
			dir := t.TempDir()
			if tc.storageFailure {
				blocker := filepath.Join(dir, string([]byte{0xff}))
				require.NoError(os.WriteFile(blocker, []byte("block"), 0600))
				dir = filepath.Join(blocker, "attachments")
			}
			opts := ImportOptions{TeamID: "T01", UserID: "UME", AttachmentsDir: dir}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.Equal(1, sum.Errors)
			assert.Equal([]string{fileURL}, tc.transport.requests)
			var state, reason, metadata string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT attachment_state, attachment_skip_reason, COALESCE(CAST(attachment_metadata AS TEXT), '{}')
				FROM attachments WHERE source_attachment_id = ?
			`), "slack:F_FAILURE").Scan(&state, &reason, &metadata))
			assert.Equal("failed", state)
			assert.Equal("fetch_failure", reason)
			var detail map[string]string
			require.NoError(json.Unmarshal([]byte(metadata), &detail))
			var itemError string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT error_message FROM sync_run_items WHERE error_kind = 'slack_media_error'`).Scan(&itemError))
			if tc.storageFailure {
				assert.Contains(detail["fetch_error"], "\ufffd")
				assert.True(utf8.ValidString(itemError))
				assert.True(utf8.ValidString(sum.FirstMediaError))
				assert.Equal("F_FAILURE: "+detail["fetch_error"], itemError)
			} else {
				assert.Equal(tc.reason, detail["fetch_error"])
				assert.Equal("F_FAILURE: "+tc.reason, itemError)
				if tc.name == "long reason" {
					assert.Equal("F_FAILURE: "+strings.Repeat("界", 186)+"...", sum.FirstMediaError)
				} else {
					assert.Equal("F_FAILURE: "+tc.reason, sum.FirstMediaError)
				}
			}
			if tc.retry {
				client.mediaTransport = &recordingTransport{body: "pdf bytes"}
				backfill, err := imp.BackfillMedia(t.Context(), opts)
				require.NoError(err)
				assert.Equal(1, backfill.AttachmentsDownloaded)
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT attachment_state, COALESCE(CAST(attachment_metadata AS TEXT), '{}')
					FROM attachments WHERE source_attachment_id = ?
				`), "slack:F_FAILURE").Scan(&state, &metadata))
				assert.Equal("stored", state)
				assert.NotContains(metadata, "fetch_error")
			}
			if !tc.skip {
				return
			}

			opts.NoMedia, opts.Full = true, true
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT CAST(attachment_metadata AS TEXT) FROM attachments WHERE source_attachment_id = ?
			`), "slack:F_FAILURE").Scan(&metadata))
			assert.Contains(metadata, tc.reason, "deferring media keeps the last fetch reason")
			opts.NoMedia, opts.Full = false, false
			opts.MaxMediaBytes = 2
			_, err = imp.BackfillMedia(t.Context(), opts)
			require.NoError(err)
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT attachment_state, attachment_skip_reason, COALESCE(CAST(attachment_metadata AS TEXT), '{}')
				FROM attachments WHERE source_attachment_id = ?
			`), "slack:F_FAILURE").Scan(&state, &reason, &metadata))
			assert.Equal("skipped", state)
			assert.Equal("size_cap", reason)
			assert.NotContains(metadata, "fetch_error")
		})
	}
}

func TestFetchableURLHostRestriction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		url  string
		ok   bool
	}{
		{"real host", "https://files.slack.com/files-pri/T01-F01/a.png", true},
		{"case-insensitive host", "https://FILES.SLACK.COM/files-pri/T01-F01/a.png", true},
		{"attacker host", "https://attacker.example/files-pri/T01-F01/a.png", false},
		{"subdomain spoof", "https://files.slack.com.attacker.example/a.png", false},
		{"http downgrade", "http://files.slack.com/a.png", false},
		{"userinfo trick", "https://files.slack.com@attacker.example/a.png", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fetchableURL(tt.url)
			if tt.ok {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// recordingTransport serves canned bodies for files.slack.com and records
// every request it sees (it must never see an off-host one).
type recordingTransport struct {
	err      error
	requests []string
	// authHeaders records the Authorization header of each request, in the
	// same order as requests, so tests can prove the token's exact reach.
	authHeaders []string
	body        string
	// bodyByPath overrides body per URL path (distinct content hashes:
	// the store dedupes same-hash rows per message).
	bodyByPath map[string]string
	redirect   string // when set, answer 302 to this location
	// redirectOnce clears redirect after answering it, so a followed
	// redirect reaches the body instead of looping.
	redirectOnce bool
	status       int
	statusByPath map[string]int
}

type cancelSecondMediaTransport struct {
	recording recordingTransport
	cancel    context.CancelFunc
}

func (rt *cancelSecondMediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(rt.recording.requests) == 1 {
		rt.recording.requests = append(rt.recording.requests, req.URL.String())
		rt.cancel()
		return nil, context.Canceled
	}
	return rt.recording.RoundTrip(req)
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.requests = append(rt.requests, req.URL.String())
	rt.authHeaders = append(rt.authHeaders, req.Header.Get("Authorization"))
	if rt.err != nil {
		return nil, rt.err
	}
	if rt.redirect != "" {
		location := rt.redirect
		if rt.redirectOnce {
			rt.redirect = ""
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {location}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	status := rt.status
	if pathStatus, ok := rt.statusByPath[req.URL.Path]; ok {
		status = pathStatus
	}
	if status == 0 {
		status = http.StatusOK
	}
	body := rt.body
	if b, ok := rt.bodyByPath[req.URL.Path]; ok {
		body = b
	}
	return &http.Response{
		StatusCode:    status,
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

func TestDownloadFileRefusesOffHostAndFollowsRedirect(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	rt := &recordingTransport{body: "bytes"}
	c := NewClient("", "xoxp-test")
	c.mediaTransport = rt

	// Off-host: rejected before any request is made.
	_, err := c.DownloadFile(t.Context(), "https://attacker.example/x", 100)
	require.ErrorIs(err, errOffHost)
	assert.Empty(rt.requests, "the token must never travel to an off-host URL")

	// On-host succeeds and carries the token.
	data, err := c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.png", 100)
	require.NoError(err)
	assert.Equal("bytes", string(data))
	require.Len(rt.requests, 1)
	assert.Equal("Bearer xoxp-test", rt.authHeaders[0])

	// Slack redirects file downloads to a signed URL on a delivery host. The
	// hop is followed so the bytes arrive.
	rt.requests, rt.authHeaders = nil, nil
	rt.redirect = "https://slack-files.com/files-pri-safe/a.png?c=signed"
	rt.redirectOnce = true
	data, err = c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F02/b.png", 100)
	require.NoError(err)
	assert.Equal("bytes", string(data), "the redirect target must serve the file")
	require.Len(rt.requests, 2, "the redirect must be followed")

	// A same-host redirect keeps the token: it never leaves files.slack.com.
	rt.requests, rt.authHeaders = nil, nil
	rt.redirect = "https://files.slack.com/files-pri/T01-F03/moved.png"
	rt.redirectOnce = true
	_, err = c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F03/c.png", 100)
	require.NoError(err)
	require.Len(rt.authHeaders, 2)
	assert.Equal("Bearer xoxp-test", rt.authHeaders[1])
}

// TestDownloadFileRequestsIdentityEncoding runs the real HTTP transport
// against a TLS server standing in for both Slack hosts. The transport adds
// "Accept-Encoding: gzip" on its own unless the request names an encoding, and
// Slack's delivery host drops gzip downloads of large text files partway.
func TestDownloadFileRequestsIdentityEncoding(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var mu sync.Mutex
	encodings := map[string]string{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		encodings[r.Host] = r.Header.Get("Accept-Encoding")
		mu.Unlock()
		if r.Host == mediaHost {
			http.Redirect(w, r, "https://slack-files.com/files-pri-safe/a.html?c=signed", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("<html>saved page</html>"))
	}))
	t.Cleanup(srv.Close)

	// Send both hostnames to the test server, whose certificate names
	// example.com.
	base, ok := srv.Client().Transport.(*http.Transport)
	require.True(ok, "httptest client transport")
	tr := base.Clone()
	tr.TLSClientConfig.ServerName = "example.com"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	c := NewClient("", "xoxp-test")
	c.mediaTransport = tr

	data, err := c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.html", 100)
	require.NoError(err)
	assert.Equal("<html>saved page</html>", string(data))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(map[string]string{
		mediaHost:         "identity",
		"slack-files.com": "identity",
	}, encodings)
}

func TestDownloadFileRefusesCleartextRedirect(t *testing.T) {
	t.Parallel()
	// A same-host hop keeps the bearer token, so an http:// redirect to
	// files.slack.com would send it in cleartext. The signed delivery URL is
	// a credential too. Both are refused before the target is fetched.
	for _, host := range []string{"files.slack.com", "slack-files.com"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			rt := &recordingTransport{body: "bytes"}
			rt.redirect = "http://" + host + "/files-pri/T01-F01/a.png"
			rt.redirectOnce = true
			c := NewClient("", "xoxp-test")
			c.mediaTransport = rt

			_, err := c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.png", 100)
			require.ErrorContains(t, err, "refusing non-HTTPS redirect")
			assert.Equal(t, []string{"https://files.slack.com/files-pri/T01-F01/a.png"}, rt.requests,
				"the cleartext redirect target must never be requested")
		})
	}
}

func TestDownloadFileStopsRedirectLoop(t *testing.T) {
	t.Parallel()
	rt := &recordingTransport{body: "bytes"}
	// redirectOnce stays false, so the transport answers every request with
	// another redirect.
	rt.redirect = "https://slack-files.com/loop"
	c := NewClient("", "xoxp-test")
	c.mediaTransport = rt

	_, err := c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.png", 100)
	require.ErrorContains(t, err, "stopped after")
	assert.LessOrEqual(t, len(rt.requests), maxMediaRedirects+1,
		"a redirect loop must not fetch without bound")
}

func TestDownloadFileSizeCap(t *testing.T) {
	rt := &recordingTransport{body: strings.Repeat("x", 64)}
	c := NewClient("", "xoxp-test")
	c.mediaTransport = rt
	_, err := c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.png", 10)
	require.ErrorIs(t, err, ErrAssetTooLarge)

	rt.body = ""
	_, err = c.DownloadFile(t.Context(), "https://files.slack.com/files-pri/T01-F01/a.png", 10)
	assert.ErrorContains(t, err, "empty response body")
}

func TestImportWithoutFileScopeDefersDownloads(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	f := testWorkspace(t)
	f.convs = f.convs[:1]
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs[0].Msgs[0].Files = []map[string]any{{
		"id": "F01", "name": "example.txt", "mimetype": "text/plain", "size": 5,
		"url_private": "https://files.slack.com/files-pri/T01-F01/example.txt",
	}}
	imp, opts := testImporter(t, f)
	transport := &recordingTransport{body: "hello"}
	imp.client.mediaTransport = transport
	opts.NoMedia = false
	opts.NoThreads = true
	opts.AttachmentsDir = t.TempDir()
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assertions.Empty(transport.requests)
	assertions.Equal(1, sum.AttachmentsPending)
	assertions.Zero(sum.AttachmentsDownloaded)
}

func TestPersistFilesRecordsStreamedOversizeForRetryPolicy(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{{
		"id": "F_STREAM_BIG", "name": "large.bin", "mimetype": "application/octet-stream",
		"url_private": "https://files.slack.com/files-pri/T01-F_STREAM_BIG/large.bin",
		"permalink":   "https://testers.slack.com/files/F_STREAM_BIG",
	}}
	srv := f.serve()
	defer srv.Close()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	transport := &recordingTransport{body: "12345678901"}
	client.mediaTransport = transport
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	opts := ImportOptions{
		TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(), MaxMediaBytes: 10,
		MediaPolicy: attachmentpolicy.Policy{MaxBytes: 10},
	}

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, sum.AttachmentsSkipped)
	var size int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT size FROM attachments WHERE source_attachment_id = 'slack:F_STREAM_BIG'
	`).Scan(&size))
	assert.Greater(size, int64(10))
	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.MessagesProcessed)
	assert.Len(transport.requests, 1, "unchanged cap must not retry streamed oversize media")
}

func TestPersistFilesLinkRowsAndPendingMarkers(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	general := f.conv("C01")
	general.Msgs[6].Files = []map[string]any{
		{"id": "F_OK", "name": "a.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_OK/a.png",
			"permalink":   "https://testers.slack.com/files/F_OK"},
		{"id": "F_EXT", "name": "doc.pdf", "mimetype": "application/pdf", "is_external": true,
			"url_private": "https://ext.example/doc.pdf",
			"permalink":   "https://testers.slack.com/files/F_EXT"},
		{"id": "F_BIG", "name": "video.mp4", "mimetype": "video/mp4", "size": 1 << 40,
			"url_private": "https://files.slack.com/files-pri/T01-F_BIG/video.mp4",
			"permalink":   "https://testers.slack.com/files/F_BIG"},
	}

	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	client.mediaTransport = &recordingTransport{body: "png01"}
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	opts := ImportOptions{
		TeamID: "T01", UserID: "UME",
		AttachmentsDir: t.TempDir(), MaxMediaBytes: 1 << 20,
	}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT a.source_attachment_id, COALESCE(a.content_hash, ''), COALESCE(a.media_type, ''),
		       a.attachment_role, a.role_source
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "C01:"+ts(6))
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	got := map[string][4]string{}
	for rows.Next() {
		var id, hash, mediaType, role, roleSource string
		require.NoError(rows.Scan(&id, &hash, &mediaType, &role, &roleSource))
		got[id] = [4]string{hash, mediaType, role, roleSource}
	}
	require.NoError(rows.Err())

	require.Len(got, 3)
	assert.NotEmpty(got["slack:F_OK"][0], "on-host file downloads into content-addressed storage")
	assert.Equal("image", got["slack:F_OK"][1])
	assert.Equal("standalone", got["slack:F_OK"][2])
	assert.Equal("provider_explicit", got["slack:F_OK"][3])
	assert.Empty(got["slack:F_EXT"][0])
	assert.Equal("link", got["slack:F_EXT"][1], "external file records metadata only")
	assert.Equal("unknown", got["slack:F_EXT"][2])
	assert.Empty(got["slack:F_BIG"][0])
	assert.Empty(got["slack:F_BIG"][1], "over-cap file leaves a policy marker")
	assert.Equal("unknown", got["slack:F_BIG"][2])

	// A policy skip is not ordinary retry debt while the cap is unchanged.
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	require.Empty(pending)

	// Raising the cap and backfilling re-evaluates and repairs the download (the
	// declared size in the archived raw JSON no longer exceeds it).
	opts.MaxMediaBytes = 1 << 50
	sum, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, sum.AttachmentsDownloaded)
	pending, err = st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	assert.Empty(pending)
}

func TestPersistFilesTreatsGoneDownloadsAsTerminalLinks(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			f.conv("C01").Msgs[6].Files = []map[string]any{
				{"id": "F_GONE", "name": "deleted.png", "mimetype": "image/png", "size": 123,
					"url_private": "https://files.slack.com/files-pri/T01-F_GONE/deleted.png",
					"permalink":   "https://testers.slack.com/files/F_GONE"},
			}

			srv := f.serve()
			client := NewClient(srv.URL, "xoxp-test")
			client.disableRateLimits()
			client.mediaTransport = &recordingTransport{status: status}
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, client, "T01")
			imp.checkpointMinInterval = 0

			opts := ImportOptions{
				TeamID: "T01", UserID: "UME",
				NoMedia: true, AttachmentsDir: t.TempDir(), MaxMediaBytes: 1 << 20,
			}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			require.Equal(1, sum.AttachmentsPending)

			src, err := st.GetOrCreateSource("slack", "T01:UME")
			require.NoError(err)
			pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
			require.NoError(err)
			require.Len(pending, 1, "media-disabled import must create genuine pending debt")

			opts.NoMedia = false
			sum, err = imp.BackfillMedia(t.Context(), opts)
			require.NoError(err)
			assert.Zero(sum.AttachmentsPending)
			assert.Zero(sum.Errors)

			pending, err = st.ListSlackPendingAttachmentMessages(src.ID)
			require.NoError(err)
			assert.Empty(pending, "a deleted Slack file must not remain pending")

			var messageID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT id FROM messages WHERE source_message_id = ?`), "C01:"+ts(6)).Scan(&messageID))
			refs, err := st.MessageSlackAttachments(messageID)
			require.NoError(err)
			require.Contains(refs, "slack:F_GONE")
			assert.Equal(store.AttachmentRef{
				Filename:           "deleted.png",
				MimeType:           "image/png",
				StoragePath:        "https://testers.slack.com/files/F_GONE",
				Size:               123,
				SourceAttachmentID: "slack:F_GONE",
				MediaType:          "link",
				Role:               store.AttachmentRoleUnknown,
				RoleSource:         store.AttachmentRoleSourceUnknown,
				SourcePartKey:      "slack:F_GONE",
			}, refs["slack:F_GONE"])
		})
	}
}

func TestPersistFilesPreservesTombstonedAndOmittedDownloads(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_TOMB", "name": "t.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_TOMB/t.png",
			"permalink":   "https://testers.slack.com/files/F_TOMB"},
		{"id": "F_GONE", "name": "g.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_GONE/g.png",
			"permalink":   "https://testers.slack.com/files/F_GONE"},
		{"id": "F_PEND", "name": "big.mp4", "mimetype": "video/mp4", "size": 1 << 40,
			"url_private": "https://files.slack.com/files-pri/T01-F_PEND/big.mp4",
			"permalink":   "https://testers.slack.com/files/F_PEND"},
		{"id": "F_LINK", "name": "doc.pdf", "mimetype": "application/pdf", "is_external": true,
			"url_private": "https://ext.example/doc.pdf",
			"permalink":   "https://testers.slack.com/files/F_LINK"},
	}

	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	client.mediaTransport = &recordingTransport{body: "png03", bodyByPath: map[string]string{
		"/files-pri/T01-F_GONE/g.png": "png04",
	}}
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	opts := ImportOptions{
		TeamID: "T01", UserID: "UME",
		AttachmentsDir: t.TempDir(), MaxMediaBytes: 1 << 20,
	}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The source deletes one downloaded file (tombstone) and an edit drops
	// the others from the message entirely. Deletions at the source must
	// never reach into the archive: downloaded rows survive, and a pending
	// row becomes terminal metadata so the file remains discoverable without
	// wedging the retry queue forever.
	f.mu.Lock()
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_TOMB", "mode": "tombstone"},
	}
	f.mu.Unlock()

	full := opts
	full.Full = true
	_, err = imp.Import(t.Context(), full)
	require.NoError(err)

	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT a.source_attachment_id, COALESCE(a.content_hash, ''), COALESCE(a.media_type, '')
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "C01:"+ts(6))
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	got := map[string][2]string{}
	for rows.Next() {
		var id, hash, mediaType string
		require.NoError(rows.Scan(&id, &hash, &mediaType))
		got[id] = [2]string{hash, mediaType}
	}
	require.NoError(rows.Err())

	assert.NotEmpty(got["slack:F_TOMB"][0], "a tombstoned file keeps its archived attachment row")
	assert.NotEmpty(got["slack:F_GONE"][0], "a file dropped by an edit keeps its archived attachment row")
	assert.Equal("link", got["slack:F_LINK"][1], "an omitted external file keeps its metadata-only link row")
	assert.Equal("link", got["slack:F_PEND"][1],
		"a pending file omitted at the source must become terminal metadata rather than disappear")
}

func TestPersistFilesKeepsAliasRowsForDuplicateContent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	// Two distinct Slack files whose bytes are identical (the transport
	// serves one body for every path): the schema's (message_id,
	// content_hash) uniqueness must not silently drop the second file ID.
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_DUP1", "name": "a.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_DUP1/a.png",
			"permalink":   "https://testers.slack.com/files/F_DUP1"},
		{"id": "F_DUP2", "name": "copy-of-a.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_DUP2/copy-of-a.png",
			"permalink":   "https://testers.slack.com/files/F_DUP2"},
	}

	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	rt := &recordingTransport{body: "png05"}
	client.mediaTransport = rt
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	opts := ImportOptions{
		TeamID: "T01", UserID: "UME",
		AttachmentsDir: t.TempDir(), MaxMediaBytes: 1 << 20,
	}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Both file IDs keep a row: one carries the hash, the duplicate is an
	// alias (same CAS path, hash re-derived on read).
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "C01:"+ts(6)).Scan(&messageID))
	refs, err := st.MessageSlackAttachments(messageID)
	require.NoError(err)
	require.Len(refs, 2, "duplicate-content file IDs must both keep attachment rows")
	assert.NotEmpty(refs["slack:F_DUP1"].ContentHash)
	assert.NotEmpty(refs["slack:F_DUP2"].ContentHash, "the alias row must read back as downloaded")
	assert.Equal(refs["slack:F_DUP1"].StoragePath, refs["slack:F_DUP2"].StoragePath)

	// Aliases are downloaded, not pending — and repairs must not re-fetch.
	pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	assert.Empty(pending, "alias rows are downloaded, never pending work")

	full := opts
	full.Full = true
	_, err = imp.Import(t.Context(), full)
	require.NoError(err)
	assert.Len(rt.requests, 2, "a repair pass must not re-download duplicate-content files")
	refs, err = st.MessageSlackAttachments(messageID)
	require.NoError(err)
	assert.Len(refs, 2)
}

func TestNoMediaDefersFilesAsPendingNotLinks(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{
		{"id": "F_DEFER", "name": "b.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_DEFER/b.png",
			"permalink":   "https://testers.slack.com/files/F_DEFER"},
	}

	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	client.mediaTransport = &recordingTransport{body: "png02"}
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0

	// Sync with media disabled: the hosted file must become a PENDING
	// marker — a link row would hide it from backfill forever.
	opts := ImportOptions{TeamID: "T01", UserID: "UME", NoMedia: true, AttachmentsDir: t.TempDir()}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, sum.AttachmentsPending)

	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(err)
	pending, err := st.ListSlackPendingAttachmentMessages(src.ID)
	require.NoError(err)
	require.Len(pending, 1, "a --no-media deferred hosted file must stay discoverable")
	var conversationID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT conversation_id FROM messages WHERE source_id = ? AND source_message_id = ?`,
	), src.ID, "C01:"+ts(6)).Scan(&conversationID))
	assert.Equal(conversationID, pending[0].ConversationID)

	// Enabling media and backfilling downloads it.
	opts.NoMedia = false
	bsum, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, bsum.AttachmentsDownloaded)
	var hash string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(a.content_hash,'') FROM attachments a
		WHERE a.source_attachment_id = ?`), "slack:F_DEFER").Scan(&hash))
	assert.NotEmpty(hash)
}

func TestMediaPolicySkipsChannelWithoutDownload(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{{
		"id": "F_POLICY", "name": "policy.png", "mimetype": "image/png", "size": 5,
		"url_private": "https://files.slack.com/files-pri/T01-F_POLICY/policy.png",
		"permalink":   "https://testers.slack.com/files/F_POLICY",
	}}
	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	transport := &recordingTransport{body: "must not download"}
	client.mediaTransport = transport
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")

	sum, err := imp.Import(t.Context(), ImportOptions{
		TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeDirect, MaxBytes: 100 << 20},
	})
	require.NoError(err)
	assert.Equal(1, sum.AttachmentsSkipped)
	assert.Empty(transport.requests)

	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
		WHERE source_attachment_id = 'slack:F_POLICY'
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipPolicyScope), reason)
}

// TestBackfillMediaOverridesProviderMediaToggle verifies that an explicit
// backfill downloads media the provider-level [slack].media = false toggle
// deferred, while an account-level opt-out still holds. The toggle's
// documented workflow is "sync without media, backfill later", so honoring it
// inside the backfill would make backfill-slack-media a no-op for exactly the
// configuration that depends on it.
func TestBackfillMediaOverridesProviderMediaToggle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		disabled      attachmentpolicy.SkipReason
		wantDownloads int
		wantReason    string
	}{
		{
			name:     "provider toggle defers to the explicit backfill",
			disabled: attachmentpolicy.SkipPolicyScope, wantDownloads: 1,
		},
		{
			name:       "account opt-out still declines",
			disabled:   attachmentpolicy.SkipAccountPolicy,
			wantReason: string(attachmentpolicy.SkipAccountPolicy),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			f.conv("C01").Msgs[6].Files = []map[string]any{{
				"id": "F_TOGGLE", "name": "toggle.png", "mimetype": "image/png", "size": 5,
				"url_private": "https://files.slack.com/files-pri/T01-F_TOGGLE/toggle.png",
				"permalink":   "https://testers.slack.com/files/F_TOGGLE",
			}}

			srv := f.serve()
			defer srv.Close()
			client := NewClient(srv.URL, "xoxp-test")
			client.disableRateLimits()
			transport := &recordingTransport{body: "png06"}
			client.mediaTransport = transport
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, client, "T01")
			imp.checkpointMinInterval = 0

			opts := ImportOptions{
				TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(),
				MediaPolicy: attachmentpolicy.Policy{
					Scope: attachmentpolicy.ScopeAll, MaxBytes: 1 << 20, DisabledReason: tc.disabled,
				},
			}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			require.Equal(1, sum.AttachmentsSkipped)
			require.Empty(transport.requests, "a disabled media policy must not download during sync")

			backfill, err := imp.BackfillMedia(t.Context(), opts)
			require.NoError(err)
			assert.Equal(tc.wantDownloads, backfill.AttachmentsDownloaded)
			assert.Len(transport.requests, tc.wantDownloads)

			var contentHash, reason string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(content_hash, ''), COALESCE(attachment_skip_reason, '')
				FROM attachments WHERE source_attachment_id = ?
			`), "slack:F_TOGGLE").Scan(&contentHash, &reason))
			assert.Equal(tc.wantReason, reason)
			if tc.wantDownloads > 0 {
				assert.NotEmpty(contentHash, "the backfill must archive the deferred file")
			} else {
				assert.Empty(contentHash)
			}
		})
	}
}

// membershipRecord returns the roster the fixture channel's provider metadata
// records: the exact member count, and whether the roster is marked unreadable.
func membershipRecord(t *testing.T, st *store.Store) (count int, unknown bool) {
	t.Helper()

	var metadata string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(metadata AS TEXT), '') FROM conversations
		WHERE source_conversation_id = ?
	`), "C01").Scan(&metadata))
	if metadata == "" {
		return 0, false
	}
	var record struct {
		MemberCount        int  `json:"member_count"`
		MemberCountUnknown bool `json:"member_count_unknown"`
	}
	require.NoError(t, json.Unmarshal([]byte(metadata), &record))
	return record.MemberCount, record.MemberCountUnknown
}

// TestMediaPolicyFailsClosedOnLaterMembershipOutage covers a members listing
// that succeeded once and then fails. The count read earlier is kept for
// reference, but the roster is unresolved: a backfill must not trust the stale
// count to release a deferred download until a sync reads the roster again.
func TestMediaPolicyFailsClosedOnLaterMembershipOutage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.conv("C01").Msgs[6].Files = []map[string]any{{
		"id": "F_LATER", "name": "later.png", "mimetype": "image/png", "size": 5,
		"url_private": "https://files.slack.com/files-pri/T01-F_LATER/later.png",
		"permalink":   "https://testers.slack.com/files/F_LATER",
	}}

	srv := f.serve()
	defer srv.Close()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	transport := &recordingTransport{body: "png07", status: http.StatusInternalServerError}
	client.mediaTransport = transport
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0
	opts := ImportOptions{
		TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{
			Scope: attachmentpolicy.ScopeAll, MaxParticipants: 5, MaxBytes: 1 << 20,
		},
	}
	fileOutcome := func() (state, contentHash string) {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(attachment_state, ''), COALESCE(content_hash, '')
			FROM attachments WHERE source_attachment_id = ?
		`), "slack:F_LATER").Scan(&state, &contentHash))
		return state, contentHash
	}

	// The roster reads fine; only the download itself fails, leaving a
	// retryable marker the backfill will decide on later.
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	count, unknown := membershipRecord(t, st)
	require.Equal(3, count)
	require.False(unknown)
	state, contentHash := fileOutcome()
	require.Equal(string(attachmentpolicy.StateFailed), state)
	require.Empty(contentHash)
	require.NotEmpty(transport.requests)
	transport.requests = nil
	transport.status = 0

	f.failMembers["C01"] = true
	_, err = imp.Import(t.Context(), opts)
	require.Error(err, "a members-listing outage leaves the run partial")
	count, unknown = membershipRecord(t, st)
	assert.Equal(3, count, "the count read earlier stays for reference")
	assert.True(unknown, "a later failed listing must be archived, not hidden behind the earlier count")

	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.AttachmentsDownloaded)
	assert.Empty(transport.requests, "a stale count must not release a download while the roster is unresolved")
	state, _ = fileOutcome()
	assert.Equal(string(attachmentpolicy.StateSkipped), state)

	f.failMembers["C01"] = false
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	count, unknown = membershipRecord(t, st)
	assert.Equal(3, count)
	assert.False(unknown)
	_, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	state, contentHash = fileOutcome()
	assert.Equal(string(attachmentpolicy.StateStored), state)
	assert.NotEmpty(contentHash, "a readable roster releases the deferred download")
	assert.Len(transport.requests, 1)
}

// TestMediaPolicyFailsClosedOnUnreadableMembership covers a members-listing
// outage under a participant threshold. The count is unknown, not zero, so the
// channel's media must not download as if it were a small conversation — and
// the outage must be archived, because the backfill evaluates the archive
// rather than the run that wrote it.
func TestMediaPolicyFailsClosedOnUnreadableMembership(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.failMembers["C01"] = true
	f.conv("C01").Msgs[6].Files = []map[string]any{{
		"id": "F_ROSTER", "name": "roster.png", "mimetype": "image/png", "size": 5,
		"url_private": "https://files.slack.com/files-pri/T01-F_ROSTER/roster.png",
		"permalink":   "https://testers.slack.com/files/F_ROSTER",
	}}

	srv := f.serve()
	defer srv.Close()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	transport := &recordingTransport{body: "png07"}
	client.mediaTransport = transport
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0
	opts := ImportOptions{
		TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{
			Scope: attachmentpolicy.ScopeAll, MaxParticipants: 5, MaxBytes: 1 << 20,
		},
	}

	_, err := imp.Import(t.Context(), opts)
	require.Error(err, "a members-listing outage leaves the run partial")
	assert.Empty(transport.requests, "unknown membership must not read as a channel under the limit")

	fileOutcome := func() (reason, contentHash string) {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(attachment_skip_reason, ''), COALESCE(content_hash, '')
			FROM attachments WHERE source_attachment_id = ?
		`), "slack:F_ROSTER").Scan(&reason, &contentHash))
		return reason, contentHash
	}
	reason, contentHash := fileOutcome()
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
	assert.Empty(contentHash)
	count, unknown := membershipRecord(t, st)
	assert.True(unknown, "the failed members listing must be archived, not left absent")
	assert.Zero(count)

	// The backfill reads the same archive, so it stays closed until a sync can
	// read the roster again.
	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.AttachmentsDownloaded)
	assert.Empty(transport.requests)

	f.failMembers["C01"] = false
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	count, unknown = membershipRecord(t, st)
	assert.Equal(3, count)
	assert.False(unknown)

	_, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	reason, contentHash = fileOutcome()
	assert.Empty(reason)
	assert.NotEmpty(contentHash, "a readable roster releases the deferred download")
	assert.Len(transport.requests, 1)
}

func TestInterruptedMediaPageCommitsPrefixAndRetriesTail(t *testing.T) {
	f := testWorkspace(t)
	for _, i := range []int{7, 6} {
		id := []string{"first", "second"}[7-i]
		f.conv("C01").Msgs[i].Files = []map[string]any{{"id": id, "name": id + ".pdf", "mimetype": "application/pdf", "size": 5, "url_private": "https://files.slack.com/files-pri/" + id}}
	}
	imp, opts := testImporter(t, f)
	opts.NoMedia, opts.NoThreads = false, true
	opts.AttachmentsDir = t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt := &cancelSecondMediaTransport{recording: recordingTransport{body: "bytes"}, cancel: cancel}
	imp.client.mediaTransport = rt
	source, err := imp.store.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := imp.store.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	state := NewSyncState()
	cs := state.EnsureConv("C01")
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", cs: cs, opts: opts}
	imp.now = func() time.Time { return tsBase.Add(24 * time.Hour) }
	sum := &ImportSummary{}
	err = imp.walkWindow(ctx, cc, state, sum)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, cs.BackfillCursor)
	assert.Empty(t, cs.Cursor)
	assert.False(t, cs.Done)
	ids, err := imp.store.MessageExistsBatch(source.ID, []string{"C01:" + ts(7), "C01:" + ts(6)})
	require.NoError(t, err)
	assert.Contains(t, ids, "C01:"+ts(7))
	assert.NotContains(t, ids, "C01:"+ts(6))
	assert.Equal(t, 1, sum.MessagesAdded)
	retry := &recordingTransport{body: "bytes"}
	imp = NewImporter(imp.store, imp.client, "T01")
	imp.client.mediaTransport = retry
	imp.now = func() time.Time { return tsBase.Add(24 * time.Hour) }
	require.NoError(t, imp.walkWindow(t.Context(), cc, state, &ImportSummary{}))
	assert.NotContains(t, retry.requests, "https://files.slack.com/files-pri/first")
	assert.Contains(t, retry.requests, "https://files.slack.com/files-pri/second")
}

func TestInterruptedMediaPageRollsBackFailingPrefix(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rt := &cancelSecondMediaTransport{recording: recordingTransport{body: "bytes"}, cancel: cancel}
	client := NewClient("", "xoxp-test")
	client.mediaTransport = rt
	imp := NewImporter(st, client, "T01")
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{AttachmentsDir: t.TempDir()}}
	file := func(id string) []File {
		return []File{{ID: id, Name: id, Size: 5, URLPrivate: "https://files.slack.com/files-pri/" + id}}
	}
	msgs := []Message{{Type: "message", TS: "100.000001", Raw: []byte(`{"type":"message"}`), Files: file("first")}, {Type: "message", TS: "101.000001"}, {Type: "message", TS: "102.000001", Raw: []byte(`{"type":"message"}`), Files: file("second")}}
	sum := &ImportSummary{}
	err = imp.processPage(ctx, cc, msgs, sum)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "no raw JSON archive")
	ids, err := st.MessageExistsBatch(source.ID, []string{"C01:100.000001", "C01:101.000001", "C01:102.000001"})
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Zero(t, sum.MessagesAdded)
}

func TestPageDoesNotDownloadArchivedTombstoneFiles(t *testing.T) {
	f, rootTS, _ := tombstoneWorkspace(t)
	imp, opts := testImporter(t, f)
	transport := &recordingTransport{body: "pdf bytes"}
	imp.client.mediaTransport = transport
	opts.NoMedia = false
	opts.AttachmentsDir = t.TempDir()
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	f.mu.Lock()
	f.conv("C80").tombstone(rootTS)
	// Inject a file to exercise prefetch's guard for an archived tombstone.
	f.conv("C80").findRoot(rootTS).Files = []map[string]any{{"id": "F01", "name": "a.pdf", "mimetype": "application/pdf", "size": 9, "url_private": "https://files.slack.com/files-pri/T01-F01/a.pdf"}}
	f.mu.Unlock()
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Empty(t, transport.requests, "page prefetch must skip files on an archived tombstone")
}

func TestImportRetriesSharedFileAfterFailedOccurrence(t *testing.T) {
	t.Parallel()
	f := testWorkspace(t)
	firstPath := "/files-pri/T01-F_SHARED/unavailable.pdf"
	secondPath := "/files-pri/T01-F_SHARED/available.pdf"
	file := func(path string) map[string]any {
		return map[string]any{"id": "F_SHARED", "name": "plan.pdf", "mimetype": "application/pdf", "size": 5,
			"url_private": "https://files.slack.com" + path, "permalink": "https://workspace.example/files/F_SHARED"}
	}
	// History pages serve newest first.
	f.conv("C01").Msgs[7].Files = []map[string]any{file(firstPath)}
	f.conv("C01").Msgs[6].Files = []map[string]any{file(secondPath)}
	srv := f.serve()
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	rt := &recordingTransport{body: "pdf05", statusByPath: map[string]int{firstPath: http.StatusNotFound}}
	client.mediaTransport = rt
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, client, "T01")
	imp.checkpointMinInterval = 0
	_, err := imp.Import(t.Context(), ImportOptions{TeamID: "T01", UserID: "UME", AttachmentsDir: t.TempDir(), MaxMediaBytes: 1 << 20})
	require.NoError(t, err)
	for _, tc := range []struct {
		message int
		stored  bool
	}{{7, false}, {6, true}} {
		var messageID int64
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), "C01:"+ts(tc.message)).Scan(&messageID)
		require.NoError(t, err)
		refs, err := st.MessageSlackAttachments(messageID)
		require.NoError(t, err)
		if tc.stored {
			assert.NotEmpty(t, refs["slack:F_SHARED"].ContentHash)
		} else {
			assert.Equal(t, "link", refs["slack:F_SHARED"].MediaType)
			assert.Empty(t, refs["slack:F_SHARED"].ContentHash)
		}
	}
}
