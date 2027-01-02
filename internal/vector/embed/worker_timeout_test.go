//go:build sqlite_vec

package embed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/jobctx"
)

// Record each batch before letting the virtual clock advance to the HTTP deadline.
func workerTimeoutTransport(t *testing.T, stall func(int) bool) http.RoundTripper {
	t.Helper()
	return embeddingRoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		size := len(decodeRequest(t, r).Input)
		if stall(size) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		vectors := make([][]float32, size)
		for i := range vectors {
			vectors[i] = []float32{1, 0, 0, 0}
		}
		w := httptest.NewRecorder()
		writeEmbeddings(t, w, vectors)
		return w.Result(), nil
	})
}

func TestWorkerEmbeddingTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allTimeout bool
		wantCalls  []int
	}{
		{"split succeeds", false, []int{4, 2, 2}},
		{"singleton timeout stops pass", true, []int{4, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkerFixture(t, 4)
			synctest.Test(t, func(t *testing.T) {
				var calls []int
				client := NewClient(Config{Endpoint: "https://example.com/v1", Model: "test-model", Dimension: 4, MaxRetries: 1})
				client.http.Transport = workerTimeoutTransport(t, func(size int) bool {
					calls = append(calls, size)
					return tc.allTimeout || size > 2
				})
				worker := NewWorker(WorkerDeps{Backend: f.Backend, VectorsDB: f.VectorsDB, MainDB: f.MainDB, Store: f.Store, Client: client, BatchSize: 4, Recorder: f.Recorder})
				_, err := worker.RunOnce(t.Context(), f.BuildingGen, testEmbeddingPassScope())
				if tc.allTimeout {
					require.ErrorContains(t, err, "embed request timed out")
					assert.Equal(t, 4, countMissing(t, f.MainDB, int64(f.BuildingGen)))
				} else {
					require.NoError(t, err)
					assert.Zero(t, countMissing(t, f.MainDB, int64(f.BuildingGen)))
				}
				assert.Equal(t, tc.wantCalls, calls)
			})
		})
	}
}

func TestWorkerSavesProgressAcrossYieldedLocalPasses(t *testing.T) {
	f := newWorkerFixture(t, 8)
	synctest.Test(t, func(t *testing.T) {
		client := NewClient(Config{Endpoint: "https://example.com/v1", Model: "test-model", Dimension: 4, MaxRetries: 1, Builtin: true})
		worker := NewWorker(WorkerDeps{Backend: f.Backend, VectorsDB: f.VectorsDB, MainDB: f.MainDB, Store: f.Store, Client: client, BatchSize: 8, Recorder: f.Recorder})
		for _, wantMissing := range []int{8, 4, 0} {
			ctx, cancelPass := context.WithCancelCause(t.Context())
			calls := 0
			client.http.Transport = workerTimeoutTransport(t, func(size int) bool {
				calls++
				if size == 8 {
					return true
				}
				if calls == 2 {
					cancelPass(jobctx.ErrYieldedToWaiter)
					return true
				}
				return false
			})
			_, err := worker.RunOnce(ctx, f.BuildingGen, testEmbeddingPassScope())
			cancelPass(nil)
			require.NoError(t, err)
			assert.Equal(t, wantMissing, countMissing(t, f.MainDB, int64(f.BuildingGen)))
		}
	})
}
