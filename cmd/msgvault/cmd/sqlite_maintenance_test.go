package cmd

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil"
)

type recordingOperationGate struct {
	*api.SerialOperationGate

	mu     sync.Mutex
	labels []string
}

func (g *recordingOperationGate) BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool) {
	done, ok := g.SerialOperationGate.BeginLabeledWorkContext(ctx, label)
	if ok {
		g.mu.Lock()
		g.labels = append(g.labels, label)
		g.mu.Unlock()
	}
	return done, ok
}

func (g *recordingOperationGate) recordedLabels() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.labels...)
}

func TestRegisterSQLiteMaintenanceJobRunsDailyMaintenance(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))

	sched := scheduler.New(func(context.Context, string) error { return nil })
	t.Cleanup(func() { <-sched.Stop().Done() })
	require.NoError(registerSQLiteMaintenanceJob(sched, s))
	require.True(sched.IsJobScheduled(sqliteMaintenanceJob))

	require.NoError(sched.TriggerJob(sqliteMaintenanceJob))
	jobs := sched.JobStatus()
	require.Len(jobs, 1)
	assert.Equal("29 4 * * *", jobs[0].Schedule)
	assert.Empty(jobs[0].LastError)
	assert.False(jobs[0].LastRun.IsZero(), "maintenance ran")
}

func TestSQLiteWALWatcherTruncatesOversizedWALThroughGate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(t.TempDir(), "archive.db"))
	_, err := s.GetOrCreateSourceContext(t.Context(), "gmail", "wal-watcher@example.com")
	require.NoError(err)

	walBefore := s.WALBytes()
	require.Positive(walBefore, "initial writes leave WAL frames")

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		gate := &recordingOperationGate{SerialOperationGate: api.NewSerialOperationGate()}
		s.SetWALTruncateThresholdForTest(walBefore + 1)

		done := make(chan struct{})
		go func() {
			defer close(done)
			runSQLiteWALWatcher(ctx, s, gate, sqliteWALCheckInterval)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})

		// Below threshold: a tick must neither acquire the operation gate nor truncate.
		time.Sleep(sqliteWALCheckInterval)
		synctest.Wait()
		assert.Empty(gate.recordedLabels(), "under-threshold WAL must not acquire the operation gate")
		assert.Equal(walBefore, s.WALBytes())

		// Above threshold: the next tick acquires the gate and truncates to 0 bytes.
		s.SetWALTruncateThresholdForTest(1)
		time.Sleep(sqliteWALCheckInterval)
		synctest.Wait()
		assert.Equal([]string{"SQLite WAL checkpoint"}, gate.recordedLabels())
		assert.Zero(s.WALBytes(), "watcher must truncate oversized WAL")
	})
}
