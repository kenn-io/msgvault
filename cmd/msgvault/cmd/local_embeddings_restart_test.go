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

func TestLocalEmbeddingEndpointRestartingStopsAnOlderServerOnce(t *testing.T) {
	var stops []int
	calls := 0
	stubLocalEmbeddings(t, func(context.Context, embedlocal.Options) (string, error) {
		if calls++; calls == 1 {
			return "", &embedlocal.RestartRequiredError{PID: 42}
		}
		return "http://127.0.0.1:1/v1", nil
	}, func(_ context.Context, _ string, pid int) error {
		stops = append(stops, pid)
		return nil
	})
	endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: t.TempDir(), Model: embedlocal.ArcticXSModel})
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:1/v1", endpoint)
	assert.Equal(t, []int{42}, stops)
	assert.Equal(t, 2, calls)
}

func TestLocalEmbeddingEndpointRestartingStopsOnlyOnce(t *testing.T) {
	stops, calls := 0, 0
	stubLocalEmbeddings(t, func(context.Context, embedlocal.Options) (string, error) {
		calls++
		return "", &embedlocal.RestartRequiredError{PID: 42}
	}, func(context.Context, string, int) error {
		stops++
		return nil
	})
	_, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: t.TempDir()})
	var old *embedlocal.RestartRequiredError
	require.ErrorAs(t, err, &old)
	assert.Equal(t, 1, stops)
	assert.Equal(t, 2, calls)
}

func TestLocalEmbeddingEndpointRestartingReportsAFailedStop(t *testing.T) {
	calls := 0
	stubLocalEmbeddings(t, func(context.Context, embedlocal.Options) (string, error) {
		calls++
		return "", &embedlocal.RestartRequiredError{PID: 42}
	}, func(context.Context, string, int) error { return errors.New("embeddings server changed; try again") })
	_, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: t.TempDir()})
	require.ErrorContains(t, err, "changed")
	assert.Equal(t, 1, calls)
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
	var stops []int
	calls := 0
	stubLocalEmbeddings(t, func(_ context.Context, opts embedlocal.Options) (string, error) {
		models = append(models, opts.Model)
		if calls++; calls == 1 {
			return "", &embedlocal.RestartRequiredError{PID: 7}
		}
		return "http://127.0.0.1:2/v1", nil
	}, func(_ context.Context, gotDir string, pid int) error {
		assert.Equal(t, dir, gotDir)
		stops = append(stops, pid)
		return nil
	})
	for _, model := range []string{embedlocal.ArcticXSModel, "nomic-embed-text"} {
		calls, models, stops = 0, nil, nil
		dimension := 384
		if model == "nomic-embed-text" {
			dimension = 768
		}
		cfg := vector.Config{Enabled: true, Embeddings: vector.EmbeddingsConfig{LocalOnly: true, Model: model, Dimension: dimension}}
		resolved, err := resolveLocalVectorConfig(t.Context(), cfg)
		require.NoError(t, err)
		assert.Equal(t, "http://127.0.0.1:2/v1", resolved.Embeddings.Endpoint)
		assert.Equal(t, []string{model, model}, models)
		assert.Equal(t, []int{7}, stops)
	}
}
