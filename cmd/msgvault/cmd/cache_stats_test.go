package cmd

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/config"
)

func TestPrintCacheStatsInterrupted(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	err := printCacheStats(&stdout, &stderr, &cacheops.CacheStats{Status: cacheops.StatusInterrupted})
	require.NoError(t, err)
	assert.Empty(t, stderr.String())
	assert.Equal(t, "Analytics cache publication was interrupted.\nRun 'msgvault build-cache' to repair it.\n", stdout.String())
}

func TestPrintCacheStatsRequiresFullRebuildForInvalidPublication(t *testing.T) {
	tests := []struct {
		status string
		want   string
	}{
		{status: cacheops.StatusStaleSchema, want: "Analytics cache schema is stale.\nRun 'msgvault build-cache --full-rebuild' to upgrade it.\n"},
		{status: cacheops.StatusDrifted, want: "Analytics cache files do not match the committed publication.\nRun 'msgvault build-cache --full-rebuild' to repair them.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			err := printCacheStats(&stdout, &stderr, &cacheops.CacheStats{Status: tt.status})
			require.NoError(t, err)
			assert.Empty(t, stderr.String())
			assert.Equal(t, tt.want, stdout.String())
		})
	}
}

func TestCacheStatsUsesConfiguredRemoteHTTPAndPreservesOutput(t *testing.T) {
	logger := testLoggerValue()

	assert := assert.New(t)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodGet, r.Method, "method")
		assert.Equal("/api/v1/cli/cache-stats", r.URL.Path, "path")
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "ready",
			"total_messages": 42,
			"sources": 3,
			"unique_senders": 9,
			"unique_domains": 4,
			"min_year": 2020,
			"max_year": 2024,
			"total_size_bytes": 10485760,
			"attachment_size_bytes": 2199023255552,
			"last_sync_at": "2026-06-29T15:30:17Z",
			"last_message_id": 99
		}`))
	}))
	t.Cleanup(server.Close)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote: config.RemoteConfig{
			URL:           server.URL,
			AllowInsecure: true,
		},
	})
	oldLogger := logger
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	t.Cleanup(func() { logger = oldLogger })

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{Use: cacheStatsCmd.Use, RunE: cacheStatsCmd.RunE}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := cmd.Execute()
	require.NoError(t, err, "cache-stats command")
	assert.Equal(int32(1), requests.Load(), "HTTP requests")
	assert.Empty(stderr.String(), "stderr")
	assert.Equal(`Cache Statistics:
  Total messages:    42 (includes messages deleted from source)
  Accounts:          3
  Unique senders:    9
  Unique domains:    4
  Year range:        2020-2024
  Total size:        10.00 MB
  Attachment size:   2.00 TB
  Last sync:         2026-06-29 15:30:17
  Last message ID:   99
`, stdout.String())
}
