package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/vector"
)

// stubLocalEmbeddings replaces the endpoint lookup and the stop, recording both.
func stubLocalEmbeddings(t *testing.T, endpoint func(context.Context, embedlocal.Options) (string, error), stop func(context.Context, string, int) error) {
	t.Helper()
	oldEndpoint, oldStop := localEmbeddingEndpoint, stopLocalEmbeddingServer
	localEmbeddingEndpoint, stopLocalEmbeddingServer = endpoint, stop
	t.Cleanup(func() { localEmbeddingEndpoint, stopLocalEmbeddingServer = oldEndpoint, oldStop })
}

func TestLocalEmbeddingEndpointRestarting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		restarts  int // lookups that still ask for a restart
		stopErr   error
		wantErr   bool
		wantStops int
		wantCalls int
	}{
		{"restarts then succeeds", 1, nil, false, 1, 2},
		{"still restart-required after one stop", 2, nil, true, 1, 2},
		{"stop error propagates", 1, errors.New("stop failed"), true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stops, calls := 0, 0
			stubLocalEmbeddings(t, func(context.Context, embedlocal.Options) (string, error) {
				if calls++; calls <= tc.restarts {
					return "", &embedlocal.RestartRequiredError{PID: 42}
				}
				return "http://127.0.0.1:1/v1", nil
			}, func(_ context.Context, _ string, pid int) error {
				assert.Equal(t, 42, pid)
				stops++
				return tc.stopErr
			})
			endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: t.TempDir()})
			assert.Equal(t, tc.wantStops, stops)
			assert.Equal(t, tc.wantCalls, calls)
			if !tc.wantErr {
				require.NoError(t, err)
				assert.Equal(t, "http://127.0.0.1:1/v1", endpoint)
				return
			}
			require.Error(t, err)
			if tc.stopErr != nil {
				assert.ErrorIs(t, err, tc.stopErr)
				return
			}
			var old *embedlocal.RestartRequiredError
			assert.ErrorAs(t, err, &old)
		})
	}
}

func TestStopLocalEmbeddingServerRefusesWhenNoServerMatches(t *testing.T) {
	err := stopLocalEmbeddingServerInDir(t.Context(), t.TempDir(), 42)
	require.ErrorContains(t, err, "changed")
}

func TestResolveLocalVectorConfigAsksForTheConfiguredModel(t *testing.T) {
	dir := t.TempDir()
	oldDir := localEmbeddingsDir
	localEmbeddingsDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { localEmbeddingsDir = oldDir })
	var models []string
	calls := 0
	stubLocalEmbeddings(t, func(_ context.Context, opts embedlocal.Options) (string, error) {
		models = append(models, opts.Model)
		if calls++; calls == 1 {
			return "", &embedlocal.RestartRequiredError{PID: 7}
		}
		return "http://127.0.0.1:2/v1", nil
	}, func(context.Context, string, int) error { return nil })
	for _, model := range []string{embedlocal.ArcticXSModel, "nomic-embed-text"} {
		calls, models = 0, nil
		dimension := 384
		if model == "nomic-embed-text" {
			dimension = 768
		}
		cfg := vector.Config{Enabled: true, Embeddings: vector.EmbeddingsConfig{LocalOnly: true, Model: model, Dimension: dimension}}
		resolved, err := resolveLocalVectorConfig(t.Context(), cfg)
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:2/v1", resolved.Embeddings.Endpoint)
		assert.Equal(t, []string{model, model}, models)
	}
}
