//go:build sqlite_vec

package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/operationlog"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

type kitEmbeddingClient struct{ *embedclient.Client }

func (c kitEmbeddingClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	vectors, err := c.EmbedTexts(ctx, embedconfig.RoleDocument, inputs)
	if err != nil {
		return nil, fmt.Errorf("embed texts: %w", err)
	}
	return vectors, nil
}

func TestAutomaticEmbeddingPassRetriesTimeoutAndSavesProgress(t *testing.T) {
	bodies := []string{"body zero", "body one", "body two", "body three", "body four", "body five", "body six", "body seven"}
	st, backend, gen := newIndexingGateFixture(t, "mail@example.com", bodies)
	synctest.Test(t, func(t *testing.T) {
		var callsMu sync.Mutex
		var calls []int
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Input []string `json:"input"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
				return
			}
			callsMu.Lock()
			calls = append(calls, len(request.Input))
			callsMu.Unlock()
			if len(request.Input) > 1 {
				<-r.Context().Done()
				return
			}
			time.Sleep(4 * time.Minute)
			_, _ = fmt.Fprint(w, `{"data":[{"index":0,"embedding":[1,0,0,0]}]}`)
		}))
		httpClient := server.Client()
		httpClient.Timeout = 5 * time.Minute
		client, err := embedclient.New(embedclient.Options{
			Model:      embedconfig.Model{Name: "test", Dimensions: 4, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
			Deployment: embedconfig.Deployment{BaseURL: "http://example.com/v1", TrustPrivateNetwork: true},
			HTTP:       httpClient, Retry: embedclient.Retry{MaxAttempts: 1},
		})
		require.NoError(t, err)
		worker := embed.NewWorker(embed.WorkerDeps{Backend: backend, VectorsDB: backend.DB(), MainDB: st.DB(), Store: st, Client: kitEmbeddingClient{client}, BatchSize: 8, Recorder: operationlog.New(st)})
		job := &scheduler.EmbedJob{Worker: worker, Backend: backend, Store: st, Fingerprint: "synthetic:4", BackstopInterval: -1, RequestTimeout: 5 * time.Minute, BatchSize: 8}
		s := scheduler.New(nil)
		defer func() { <-s.Stop().Done() }()
		require.NoError(t, s.SetEmbedJob(job, "", false))
		require.NoError(t, s.TriggerJob(jobctx.ScheduledEmbeddingLabel))
		callsMu.Lock()
		assert.Equal(t, []int{8, 4, 2, 1, 1, 2, 1, 1, 4, 2, 1, 1, 2, 1, 1}, calls)
		callsMu.Unlock()
		missing, err := st.ScanForEmbedding(t.Context(), int64(gen), 0, 10)
		require.NoError(t, err)
		assert.Empty(t, missing)
	})
}

// slowEmbeddingClient takes 70 seconds per request.
type slowEmbeddingClient struct {
	mu        sync.Mutex
	completed map[string]int
}

func (c *slowEmbeddingClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	select {
	case <-time.After(70 * time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.mu.Lock()
	c.completed[strings.Join(inputs, "\x00")]++
	c.mu.Unlock()
	out := make([][]float32, len(inputs))
	for i, input := range inputs {
		out[i] = []float32{float32(len(input)%4 + 1), 0, 0, 0}
	}
	return out, nil
}

func newIndexingGateFixture(t *testing.T, email string, bodies []string) (*store.Store, *sqlitevec.Backend, vector.GenerationID) {
	t.Helper()
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	st, err := store.OpenForTest(t.Context(), mainPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchema())
	source, err := st.GetOrCreateSource("gmail", email)
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(t, err)
	for i, body := range bodies {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID: conversation, SourceID: source.ID,
			SourceMessageID: fmt.Sprintf("indexed-%d", i), MessageType: "email",
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
	}
	require.NoError(t, sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 4,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	gen, err := backend.CreateGeneration(t.Context(), "synthetic", 4, "synthetic:4")
	require.NoError(t, err)
	return st, backend, gen
}

func TestPostSyncIndexingYieldsToWaitingSyncsAndResumes(t *testing.T) {
	bodies := make([]string, 4)
	for i := range bodies {
		bodies[i] = strings.Repeat(fmt.Sprintf("body %d ", i), 15)
	}
	st, backend, gen := newIndexingGateFixture(t, "mail-a@example.com", bodies)
	client := &slowEmbeddingClient{completed: make(map[string]int)}
	newWorker := func() scheduler.EmbedRunner {
		// Each message spans three requests in a two-message batch.
		return embed.NewWorker(embed.WorkerDeps{Backend: backend, VectorsDB: backend.DB(), MainDB: st.DB(), Store: st,
			Client: client, BatchSize: 2, MaxInputChars: 50, Recorder: operationlog.New(st)})
	}
	embedJob := &scheduler.EmbedJob{
		Worker: newWorker(), Backend: backend, Store: st,
		Fingerprint: "synthetic:4", BackstopInterval: -1,
	}

	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var mu sync.Mutex
		var events []string
		record := func(event string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, fmt.Sprintf("%s at %s", event, time.Duration(time.Now().Unix()-946684800)*time.Second))
		}
		var restarted sync.Once
		s := scheduler.New(func(_ context.Context, email string) error {
			if email == "mail-b@example.com" {
				// The gate has released the previous pass. Rebuild its worker
				// before the follow-up to require durable request reuse.
				restarted.Do(func() { embedJob.Worker = newWorker() })
			}
			record("sync " + email)
			return nil
		}).WithWorkTracker(api.NewSerialOperationGate())
		defer func() { <-s.Stop().Done() }()
		require.NoError(s.SetEmbedJob(embedJob, "", true))
		require.NoError(s.AddAccount("mail-a@example.com", "0 0 1 1 *"))
		require.NoError(s.AddAccount("mail-b@example.com", "0 0 1 1 *"))
		require.NoError(s.AddJob(scheduler.Job{Name: "carddav:work", Schedule: "0 0 1 1 *", Run: func(context.Context) error {
			record("carddav")
			return nil
		}}))

		require.NoError(s.TriggerSync("mail-a@example.com", false))
		time.Sleep(time.Second)
		require.NoError(s.TriggerSync("mail-b@example.com", false))
		_, err := s.StartJob("carddav:work", false)
		require.NoError(err)

		go func() {
			for range 14 {
				time.Sleep(time.Minute)
				_ = s.TriggerSync("mail-b@example.com", false)
			}
		}()
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		require.GreaterOrEqual(len(events), 3)
		assert.Equal("sync mail-a@example.com at 0s", events[0])
		assert.ElementsMatch([]string{"sync mail-b@example.com at 1m10s", "carddav at 1m10s"}, events[1:3],
			"waiting syncs run after the pass yields, not after all indexing")
		assert.Equal("idle", s.EmbeddingStatus().Job.State)
	})

	require.Len(t, client.completed, 6, "all unique provider requests eventually finish after repeated sync yields")
	for request, completions := range client.completed {
		assert.Equal(t, 1, completions, "provider request %q must complete exactly once", request)
	}
	missing, err := st.ScanForEmbedding(t.Context(), int64(gen), 0, 10)
	require.NoError(t, err)
	assert.Empty(t, missing, "the continuation publishes every message")
}
