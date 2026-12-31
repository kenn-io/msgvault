package daemonjobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/attachmentjournal"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/docbanktest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDocbankAttachmentJobReportsUploadFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fault  int
		folder bool
		stop   bool
	}{
		{name: "success"},
		{name: "upload failure", fault: http.StatusServiceUnavailable},
		{name: "folder rejected", folder: true, fault: http.StatusUnauthorized},
		{name: "shutdown", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
			dir := t.TempDir()
			blobs, err := attachmentstore.New(packcatalog.New(f.Store), dir)
			require.NoError(err)
			t.Cleanup(func() { assert.NoError(blobs.Close()) })
			uploads := docbanktest.NewUploadHandler(t)
			for i := range 2 {
				data := fmt.Appendf(nil, "synthetic document %d", i)
				hash := fmt.Sprintf("%x", sha256.Sum256(data))
				path := filepath.Join(dir, hash[:2], hash)
				require.NoError(os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(os.WriteFile(path, data, 0o600))
				require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), f.CreateMessage(strconv.Itoa(i)), store.AttachmentWrite{ContentHash: hash, StoragePath: hash[:2] + "/" + hash, State: "stored"}))
				if i == 0 && !tc.folder && tc.fault != 0 {
					uploads.UploadFaults.Store(hash, tc.fault)
				}
			}
			sched := scheduler.New(nil)
			t.Cleanup(func() { <-sched.Stop().Done() })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/path" {
					if tc.stop {
						sched.Stop()
						<-r.Context().Done()
						return
					}
					if tc.folder {
						w.WriteHeader(tc.fault)
						return
					}
					_, _ = io.WriteString(w, `{"id":7,"kind":"dir"}`)
					return
				}
				uploads.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			cfg := config.DocbankIntegrationConfig{Enabled: true, AttachmentUploadConsent: true, URL: server.URL, APIKeyEnv: docbanktest.MediaKeyEnv}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			require.NoError(configureDocbankAttachmentJob(t.Context(), sched, nil, f.Store, blobs, dir, cfg, logger))
			err = sched.TriggerJob(api.DocbankAttachmentMirrorJob)
			if tc.stop {
				require.ErrorIs(err, context.Canceled)
				assert.NotContains(logs.String(), "Docbank attachment mirror failed")
				return
			}
			if !tc.folder {
				assert.Equal(int32(2), uploads.Uploads.Load(), "one failed upload does not stop the next file")
			}
			if tc.fault != 0 {
				var httpErr *docbankmedia.HTTPError
				require.ErrorAs(err, &httpErr)
				assert.Equal(tc.fault, httpErr.Status)
				assert.Equal(err.Error(), sched.JobStatus()[0].LastError)
				assert.Contains(logs.String(), err.Error())
				if tc.folder {
					assert.Zero(uploads.Uploads.Load())
					return
				}
				uploads.UploadFaults.Clear()
				_, err = f.Store.DB().ExecContext(t.Context(), `UPDATE docbank_attachment_deliveries SET next_action_at=NULL WHERE state='sending'`)
				require.NoError(err)
				require.NoError(sched.TriggerJob(api.DocbankAttachmentMirrorJob))
			} else {
				require.NoError(err)
			}
			assert.Empty(sched.JobStatus()[0].LastError)
			status, err := docbank.New(f.Store).DocbankAttachmentStatus(t.Context(), mustDocbankAttachmentDestination(t, f.Store, cfg))
			require.NoError(err)
			assert.Equal(int64(2), status.Delivered)
		})
	}
}

func mustDocbankAttachmentDestination(t *testing.T, st *store.Store, cfg config.DocbankIntegrationConfig) string {
	t.Helper()
	destination, err := AttachmentDestination(t.Context(), st, cfg)
	require.NoError(t, err)
	return destination
}

func TestDocbankAttachmentConsumerLifecycle(t *testing.T) {
	for _, change := range []string{"consent", "disabled", "folder", "endpoint"} {
		t.Run(change, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := storetest.New(t).Store
			sched := scheduler.New(nil)
			t.Cleanup(func() { <-sched.Stop().Done() })
			cfg := config.DocbankIntegrationConfig{Enabled: true, AttachmentUploadConsent: true, URL: "https://example.com", AttachmentSearchProfile: "existing-profile"}
			require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, nil, t.TempDir(), t.TempDir(), cfg, nil))
			assert.True(sched.IsJobScheduled(api.DocbankAttachmentMirrorJob))
			recordings, err := NewMessageRecordingReader(t.Context(), st, cfg)
			require.NoError(err)
			reader, err := NewDocbankAttachmentReader(t.Context(), st, cfg, recordings.Client)
			require.NoError(err)
			require.NotNil(reader)
			if change == "consent" {
				assert.Equal("existing-profile", reader.SearchProfile)
			}
			destination, err := AttachmentDestination(t.Context(), st, cfg)
			require.NoError(err)
			key := docbank.DocbankAttachmentConsumerKey(destination)
			page, err := docbank.New(st).NextDocbankAttachmentPage(t.Context(), destination)
			require.NoError(err)
			require.NoError(docbank.New(st).FinishDocbankAttachmentPage(t.Context(), destination, page))
			require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, nil, t.TempDir(), t.TempDir(), cfg, nil))
			_, err = st.GetAttachmentChangeConsumer(t.Context(), key)
			require.NoError(err)
			consumer, _, err := st.RegisterAttachmentChangeConsumer(t.Context(), "other-feature")
			require.NoError(err)
			require.NoError(st.CompleteAttachmentChangeReconciliation(t.Context(), consumer.ConsumerKey, consumer.BaselineSequence))
			switch change {
			case "consent":
				cfg.AttachmentUploadConsent = false
			case "disabled":
				cfg.Enabled = false
			case "folder":
				cfg.AttachmentFolder = "/other"
			case "endpoint":
				cfg.URL = "https://other.example.com"
			}
			gate := api.NewSerialOperationGate()
			require.NoError(ConfigureStoredMedia(t.Context(), sched, gate, st, nil, t.TempDir(), t.TempDir(), cfg, nil))
			if change == "consent" || change == "disabled" {
				reader, err = NewDocbankAttachmentReader(t.Context(), nil, cfg, nil)
				require.NoError(err)
				assert.False(sched.IsJobScheduled(api.DocbankAttachmentMirrorJob))
				assert.Nil(reader)
			} else {
				assert.True(sched.IsJobScheduled(api.DocbankAttachmentMirrorJob))
			}
			_, err = st.GetAttachmentChangeConsumer(t.Context(), key)
			require.ErrorIs(err, attachmentjournal.ErrConsumerMissing)
			_, err = st.GetAttachmentChangeConsumer(t.Context(), consumer.ConsumerKey)
			assert.NoError(err)
		})
	}
}

func TestDocbankAttachmentGateDrain(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	sched := scheduler.New(nil)
	t.Cleanup(func() { <-sched.Stop().Done() })
	cfg := config.DocbankIntegrationConfig{URL: "https://example.com", AttachmentUploadConsent: true}
	gate := api.NewSerialOperationGate()
	gate.StartDrain()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	err := ConfigureStoredMedia(t.Context(), sched, gate, st, nil, t.TempDir(), t.TempDir(), cfg, logger)
	require.Error(err)
	assert.NotContains(err.Error(), docbankAttachmentGateLabel)
	assert.Equal(1, strings.Count(logs.String(), "Docbank attachment mirror unavailable"))
	assert.Contains(logs.String(), "operation gate unavailable for "+docbankAttachmentGateLabel)
}
