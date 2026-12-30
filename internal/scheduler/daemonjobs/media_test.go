package daemonjobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/testutil/docbanktest"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func retentionRows(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT destination_key, retention_state || ':' || error_code || ':' || source_id
		FROM beeper_media_occurrences`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	result := map[string]string{}
	for rows.Next() {
		var destination, value string
		require.NoError(t, rows.Scan(&destination, &value))
		result[destination] = value
	}
	require.NoError(t, rows.Err())
	return result
}

func consumerRegistered(t *testing.T, st *store.Store) bool {
	t.Helper()
	_, err := st.GetAttachmentChangeConsumer(t.Context(), docbank.BeeperMediaAttachmentConsumerKey)
	return err == nil
}

func TestBeeperMediaConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	server, httpServer := docbanktest.NewRetentionServer(t)
	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	destination := docbankmedia.DestinationKey(httpServer.URL, archiveUID)
	sched := scheduler.New(nil)
	defer func() { <-sched.Stop().Done() }()

	// Absent configuration registers nothing.
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{}, nil))
	assert.False(sched.IsJobScheduled(MediaSubmitJob))
	assert.False(consumerRegistered(t, st))

	// Remote plaintext is refused before any job exists.
	require.Error(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{
		Enabled: true, URL: "http://docbank.example.com", APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}, nil))
	assert.False(sched.IsJobScheduled(MediaSubmitJob))

	// Without upload consent the job records local discovery only.
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{
		Enabled: true, URL: httpServer.URL, APIKeyEnv: docbanktest.MediaKeyEnv}, nil))
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	assert.Equal(map[string]string{destination: "pending::"}, retentionRows(t, st))
	assert.Zero(server.RequestCount())
	assert.True(consumerRegistered(t, st))

	// A missing credential blocks the operation without scheduling a retry.
	t.Setenv(docbanktest.MediaKeyEnv, "")
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{
		Enabled: true, URL: httpServer.URL, APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}, nil))
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	var state, code, operationID string
	var scheduled bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT retention_state, error_code, retention_operation_id, next_action_at IS NOT NULL
		FROM beeper_media_occurrences WHERE destination_key = ?`), destination).
		Scan(&state, &code, &operationID, &scheduled))
	assert.Equal("blocked", state)
	assert.Equal("credential_unavailable", code)
	assert.False(scheduled)
	assert.Zero(server.RequestCount())
	blockedOperationID := operationID

	// Startup reconsideration reopens the same operation. A failing peer still retries.
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{
		Enabled: true, URL: httpServer.URL, APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}, nil))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT retention_state, error_code, retention_operation_id, next_action_at IS NOT NULL
		FROM beeper_media_occurrences WHERE destination_key = ?`), destination).
		Scan(&state, &code, &operationID, &scheduled))
	assert.Equal("pending", state)
	assert.Equal("credential_unavailable", code)
	assert.Equal(blockedOperationID, operationID)
	assert.True(scheduled)

	server.FailStatus.Store(http.StatusServiceUnavailable)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE beeper_media_occurrences SET next_action_at = '2000-01-01 00:00:00.000'`)
	require.NoError(err)
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	assert.Equal(map[string]string{destination: "pending:server_error:"}, retentionRows(t, st))
	var retryScheduled bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT next_action_at IS NOT NULL FROM beeper_media_occurrences WHERE destination_key = ?`), destination).
		Scan(&retryScheduled))
	assert.True(retryScheduled)
	assert.Equal(1, server.RequestCount())

	// Disabling removes the job and its journal consumer but keeps receipts.
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{}, nil))
	assert.False(sched.IsJobScheduled(MediaSubmitJob))
	assert.False(consumerRegistered(t, st))
	assert.Len(retentionRows(t, st), 1)
}

// TestBeeperMediaInvalidConfigUnregisters keeps a failed reconfiguration from
// leaving an idle journal consumer that holds change log cleanup.
func TestBeeperMediaInvalidConfigUnregisters(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	_, httpServer := docbanktest.NewRetentionServer(t)
	sched := scheduler.New(nil)
	defer func() { <-sched.Stop().Done() }()
	cfg := config.DocbankIntegrationConfig{Enabled: true, URL: httpServer.URL,
		APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg, nil))
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	require.True(consumerRegistered(t, st))
	require.Len(retentionRows(t, st), 1)

	// An invalid endpoint removes the job and consumer but keeps receipts.
	invalid := cfg
	invalid.URL = "http://docbank.example.com"
	require.Error(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), invalid, nil))
	assert.False(sched.IsJobScheduled(MediaSubmitJob))
	assert.False(consumerRegistered(t, st))
	assert.Len(retentionRows(t, st), 1)

	// A valid restart registers the consumer again.
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg, nil))
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	assert.True(consumerRegistered(t, st))
}

func TestBeeperMediaScheduledRoute(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	server, httpServer := docbanktest.NewRetentionServer(t)
	gate := api.NewSerialOperationGate()
	sched := scheduler.New(nil).WithWorkTracker(Label(gate, "media")).WithYieldPollInterval(10 * time.Millisecond)
	defer func() { <-sched.Stop().Done() }()
	cfg := config.DocbankIntegrationConfig{Enabled: true, URL: httpServer.URL,
		APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg, nil))
	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	destination := docbankmedia.DestinationKey(httpServer.URL, archiveUID)

	// A waiting operation interrupts the upload; the saved request survives.
	server.Hang.Store(true)
	done := make(chan error, 1)
	go func() { done <- sched.TriggerJob(MediaSubmitJob) }()
	<-server.Arrived
	requestAcquired := make(chan func(), 1)
	go func() {
		release, ok := gate.BeginRequestWorkContext(t.Context(), "request")
		if !ok {
			release = nil
		}
		requestAcquired <- release
	}()
	select {
	case err := <-done:
		require.NoError(err)
	case <-time.After(time.Minute):
		require.FailNow("scheduled job did not yield")
	}
	releaseRequest := <-requestAcquired
	require.NotNil(releaseRequest)
	defer releaseRequest()
	assert.Equal(map[string]string{destination: "pending::"}, retentionRows(t, st))

	// The queued follow-up resumes with the same operation ID after the request.
	server.Hang.Store(false)
	releaseRequest()
	require.Eventually(func() bool {
		status := sched.JobStatus()[0]
		return !status.Running && !status.Queued && !status.Pending && !status.LastRun.IsZero()
	}, time.Minute, 10*time.Millisecond)
	assert.Equal(map[string]string{destination: "retained::source"}, retentionRows(t, st))
	server.Mu.Lock()
	require.Len(server.Operations, 2)
	assert.Equal(server.Operations[0], server.Operations[1])
	server.Mu.Unlock()

	// A new destination starts its own delivery scope.
	otherServer, otherHTTP := docbanktest.NewRetentionServer(t)
	cfg.URL = otherHTTP.URL
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg, nil))
	otherDestination := docbankmedia.DestinationKey(otherHTTP.URL, archiveUID)
	otherServer.Hang.Store(true)
	stopped := make(chan error, 1)
	go func() { stopped <- sched.TriggerJob(MediaSubmitJob) }()
	<-otherServer.Arrived
	select {
	case <-sched.Stop().Done():
	case <-time.After(time.Minute):
		require.FailNow("scheduler did not drain the running job")
	}
	<-stopped
	assert.Equal(map[string]string{
		destination: "retained::source", otherDestination: "pending::",
	}, retentionRows(t, st))
	require.Error(sched.TriggerJob(MediaSubmitJob))
}

func TestStoredMediaSchedulerUsesOtherSourceProfile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE attachments SET attachment_role = 'preview'
		WHERE message_id = (SELECT id FROM messages WHERE source_message_id = 'voice1')`)
	require.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "rod@example.com")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "mail-thread-1", "Mail")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversation, SourceID: source.ID, SourceMessageID: "mail-audio-1",
		MessageType: "gmail", SizeEstimate: int64(len(mediafixture.VoiceNoteWAV())),
	})
	require.NoError(err)
	wav := mediafixture.VoiceNoteWAV()
	digest := sha256.Sum256(wav)
	hash := hex.EncodeToString(digest[:])
	require.NoError(st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "meeting.wav", MIMEType: "application/octet-stream", StoragePath: hash[:2] + "/" + hash,
		ContentHash: hash, Size: int64(len(wav)), SourceAttachmentID: "mail:attachment:1",
		SourcePartKey: "mime:1.2", State: attachmentpolicy.StateStored,
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	_, httpServer := docbanktest.NewRetentionServer(t)
	sched := scheduler.New(nil)
	cfg := config.DocbankIntegrationConfig{Enabled: true, URL: httpServer.URL,
		APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true, ASRProfile: "asr"}
	require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg, nil))
	require.NoError(sched.TriggerJob(MediaSubmitJob))
	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	destination := docbankmedia.DestinationKey(httpServer.URL, archiveUID)
	var provider, profile string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT provider, profile FROM beeper_media_deliveries
		WHERE destination_key = ?`), destination).Scan(&provider, &profile))
	assert.Equal("gmail", provider)
	assert.Equal("asr", profile)
}

func TestStoredMediaRequiresAllSourcesConsent(t *testing.T) {
	for _, provider := range []string{"beeper", "gmail"} {
		t.Run(provider, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			st, blobs := mediafixture.StoredBeeperVoiceNote(t)
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET source_type = ?`), provider)
			require.NoError(err)
			t.Setenv("MSGVAULT_HOME", t.TempDir())
			t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
			server, httpServer := docbanktest.NewRetentionServer(t)
			sched := scheduler.New(nil)
			t.Cleanup(func() { <-sched.Stop().Done() })
			path := filepath.Join(t.TempDir(), "config.toml")
			content := fmt.Sprintf(`[integrations.docbank]
enabled = true
url = %q
api_key_env = %q
upload_consent = true
`, httpServer.URL, docbanktest.MediaKeyEnv)
			require.NoError(os.WriteFile(path, []byte(content), 0o600))
			cfg, err := config.Load(path, "")
			require.NoError(err)
			require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg.Integrations.Docbank, nil))
			require.NoError(sched.TriggerJob(MediaSubmitJob))
			assert.Zero(server.RequestCount(), "existing consent must keep all audio local")

			content += "all_sources_upload_consent = true\n"
			require.NoError(os.WriteFile(path, []byte(content), 0o600))
			cfg, err = config.Load(path, "")
			require.NoError(err)
			require.NoError(ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), cfg.Integrations.Docbank, nil))
			require.NoError(sched.TriggerJob(MediaSubmitJob))
			assert.Equal(1, server.RequestCount(), "new consent must allow the stored audio upload")
			archiveUID, err := st.ArchiveUIDContext(t.Context())
			require.NoError(err)
			assert.Equal(map[string]string{docbankmedia.DestinationKey(httpServer.URL, archiveUID): "retained::source"}, retentionRows(t, st))
		})
	}
}

// TestBeeperMediaGatedStoreWrites composes the daemon schedulers. A long
// upload holds no operation gate, while every media Store write waits for it,
// so a backup freeze sees no writer.
func TestBeeperMediaGatedStoreWrites(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	wait := beeperMediaGateWait
	beeperMediaGateWait = 100 * time.Millisecond
	t.Cleanup(func() { beeperMediaGateWait = wait })
	server, httpServer := docbanktest.NewRetentionServer(t)
	gate := api.NewSerialOperationGate()
	logger := slog.New(slog.DiscardHandler)
	sched, media := New(nil, logger, nil, gate, nil)
	require.NoError(sched.AddJob(scheduler.Job{Name: "test-gated-job", Schedule: "0 0 1 1 *",
		Run: func(context.Context) error { return nil }}))
	cfg := config.DocbankIntegrationConfig{Enabled: true, URL: httpServer.URL,
		APIKeyEnv: docbanktest.MediaKeyEnv, AllSourcesUploadConsent: true}
	require.NoError(ConfigureStoredMedia(t.Context(), media, gate, st, blobs, t.TempDir(), t.TempDir(), cfg, logger))
	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	destination := docbankmedia.DestinationKey(httpServer.URL, archiveUID)
	waitCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// While a backup freeze holds the gate, the pass ends before any write.
	freeze, ok := gate.BeginLabeledWorkContext(waitCtx, "backup freeze")
	require.True(ok)
	require.NoError(media.TriggerJob(MediaSubmitJob))
	assert.Empty(retentionRows(t, st))
	assert.False(consumerRegistered(t, st))
	assert.Zero(server.RequestCount())
	freeze()

	// An upload in flight holds no gate, so the freeze starts at once.
	server.Hang.Store(true)
	done := make(chan error, 1)
	go func() { done <- media.TriggerJob(MediaSubmitJob) }()
	<-server.Arrived
	_, _, held := gate.Holder()
	assert.False(held, "an upload in flight holds no operation gate")
	assert.Equal(map[string]string{destination: "pending::"}, retentionRows(t, st))
	freeze, ok = gate.BeginLabeledWorkContext(waitCtx, "backup freeze")
	require.True(ok)

	// The finished upload can't record its receipt under the freeze.
	close(server.Release)
	select {
	case err := <-done:
		require.NoError(err)
	case <-waitCtx.Done():
		require.FailNow("upload pass did not end while the gate was held")
	}
	assert.Equal(map[string]string{destination: "pending::"}, retentionRows(t, st))
	freeze()

	// The next pass replays the saved operation ID and records the receipt.
	require.NoError(media.TriggerJob(MediaSubmitJob))
	assert.Equal(map[string]string{destination: "retained::source"}, retentionRows(t, st))
	server.Mu.Lock()
	require.Len(server.Operations, 2)
	assert.Equal(server.Operations[0], server.Operations[1])
	server.Mu.Unlock()

	// Daemon shutdown cancels an upload in flight and drains both schedulers.
	otherServer, otherHTTP := docbanktest.NewRetentionServer(t)
	cfg.URL = otherHTTP.URL
	require.NoError(ConfigureStoredMedia(t.Context(), media, gate, st, blobs, t.TempDir(), t.TempDir(), cfg, logger))
	otherServer.Hang.Store(true)
	stopped := make(chan error, 1)
	go func() { stopped <- media.TriggerJob(MediaSubmitJob) }()
	<-otherServer.Arrived
	require.NoError(Shutdown(waitCtx, io.Discard, nil, Group{sched, media}, gate, false))
	shutdownWait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case err := <-stopped:
		require.ErrorIs(err, context.Canceled)
	case <-shutdownWait.Done():
		require.FailNow("shutdown returned before the upload stopped")
	}
	assert.Equal(map[string]string{
		destination: "retained::source", docbankmedia.DestinationKey(otherHTTP.URL, archiveUID): "pending::",
	}, retentionRows(t, st))
	assert.True(gate.Draining())
	require.Error(media.TriggerJob(MediaSubmitJob))
	require.Error(sched.TriggerJob("test-gated-job"))
}

// TestBeeperMediaJobStatus shows the API's scheduler adapter lists and runs
// the media job alongside the gated daemon jobs.
func TestBeeperMediaJobStatus(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	t.Setenv(docbanktest.MediaKeyEnv, "synthetic-key")
	_, httpServer := docbanktest.NewRetentionServer(t)
	gate := api.NewSerialOperationGate()
	logger := slog.New(slog.DiscardHandler)
	sched, media := New(nil, logger, nil, gate, nil)
	defer func() { <-Group{sched, media}.Stop().Done() }()
	require.NoError(sched.AddJob(scheduler.Job{Name: "test-gated-job", Schedule: "0 0 1 1 *",
		Run: func(context.Context) error { return nil }}))
	require.NoError(ConfigureStoredMedia(t.Context(), media, gate, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{
		Enabled: true, URL: httpServer.URL, APIKeyEnv: docbanktest.MediaKeyEnv}, logger))
	var adapter api.SyncScheduler = &Adapter{Primary: sched, Media: media}

	assert.True(adapter.IsJobScheduled(MediaSubmitJob))
	assert.True(adapter.IsJobScheduled("test-gated-job"))
	require.NoError(adapter.TriggerJob(MediaSubmitJob))
	jobs := map[string]api.JobStatus{}
	for _, job := range adapter.JobStatus() {
		jobs[job.Name] = job
	}
	require.Contains(jobs, MediaSubmitJob)
	require.Contains(jobs, "test-gated-job")
	assert.Equal(beeperMediaSubmitCron, jobs[MediaSubmitJob].Schedule)
	assert.False(jobs[MediaSubmitJob].LastRun.IsZero())
	assert.Empty(jobs[MediaSubmitJob].LastError)
	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	assert.Equal(map[string]string{docbankmedia.DestinationKey(httpServer.URL, archiveUID): "pending::"},
		retentionRows(t, st))
}

func TestBeeperMediaDoesNotPreventIdleShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		idleShutdown := make(chan struct{})
		idle := idletrack.New(3*time.Minute, func() { close(idleShutdown) })
		logger := slog.New(slog.DiscardHandler)
		gate := api.NewSerialOperationGate()
		sched, media := New(nil, logger, idle, gate, nil)
		defer func() { <-Group{sched, media}.Stop().Done() }()
		// Exercise scheduler activity without bringing PostgreSQL's shared pool
		// and background readers into the synctest bubble.
		var passes atomic.Int32
		require.NoError(t, media.AddJob(scheduler.Job{
			Name: MediaSubmitJob, Schedule: beeperMediaSubmitCron,
			Run: func(context.Context) error {
				passes.Add(1)
				return nil
			},
		}))
		go idle.Run(t.Context())
		media.Start()

		// Repeated media passes must leave an unused daemon free to stop.
		synctest.Sleep(3*time.Minute + time.Second)
		require.GreaterOrEqual(t, passes.Load(), int32(2), "scheduled media passes must have run repeatedly")
		select {
		case <-idleShutdown:
		default:
			assert.Fail(t, "background media passes prevented idle shutdown")
		}
	})
}

func TestNewMessageRecordingReader(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store

	reader, err := NewMessageRecordingReader(t.Context(), st, config.DocbankIntegrationConfig{URL: "https://docbank.example.com"})
	require.NoError(err)
	require.NotNil(reader)
	assert.Same(st, reader.Store)
	assert.Nil(reader.Client)

	reader, err = NewMessageRecordingReader(t.Context(), st, config.DocbankIntegrationConfig{Enabled: true, URL: "ftp://x"})
	require.Error(err)
	require.NotNil(reader)
	assert.Nil(reader.Client)
	assert.False(reader.UploadConsent)

	archiveUID, err := st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	for _, consent := range []bool{false, true} {
		reader, err = NewMessageRecordingReader(t.Context(), st, config.DocbankIntegrationConfig{
			Enabled: true, URL: "https://docbank.example.com/", APIKeyEnv: docbanktest.MediaKeyEnv,
			AllSourcesUploadConsent: consent,
		})
		require.NoError(err)
		require.NotNil(reader)
		assert.Equal(docbankmedia.DestinationKey("https://docbank.example.com", archiveUID), reader.Destination)
		assert.Equal(consent, reader.UploadConsent)
		assert.NotNil(reader.Client)
		assert.Same(st, reader.Store)
	}
}

func TestPrivateNetworkDocbankRuntime(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	for _, trust := range []bool{false, true} {
		cfg := config.DocbankIntegrationConfig{Enabled: true, URL: "http://docbank:8485", TrustPrivateNetwork: trust, AttachmentUploadConsent: true, ReferenceConsent: true}
		sched := scheduler.New(nil)
		reader, err := NewMessageRecordingReader(t.Context(), st, cfg)
		if trust {
			requirements.NoError(err)
			assertions.NotNil(reader.Client)
		} else {
			requirements.Error(err)
		}
		err = configureDocbankAttachmentJob(t.Context(), sched, nil, st, blobs, t.TempDir(), cfg, nil)
		if trust {
			requirements.NoError(err)
			assertions.True(sched.IsJobScheduled(api.DocbankAttachmentMirrorJob))
		} else {
			requirements.Error(err)
		}
		err = ConfigureRecordingReferences(t.Context(), sched, nil, st, cfg, nil)
		if trust {
			requirements.NoError(err)
			assertions.True(sched.IsJobScheduled(recordingReferenceJob))
		} else {
			requirements.Error(err)
		}
		<-sched.Stop().Done()
	}
}

func TestVoiceTranscriptSearchDisabledWhenDocbankOff(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, blobs := mediafixture.StoredBeeperVoiceNote(t)
	sched := scheduler.New(nil)
	defer func() { <-sched.Stop().Done() }()
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), true))
	err := ConfigureStoredMedia(t.Context(), sched, nil, st, blobs, t.TempDir(), t.TempDir(), config.DocbankIntegrationConfig{VoiceTranscriptSearch: true}, nil)
	require.NoError(err)
	var value string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='voice_transcript_search_enabled'`).Scan(&value))
	assert.Equal("0", value)
}
