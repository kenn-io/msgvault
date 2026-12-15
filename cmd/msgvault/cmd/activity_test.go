package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestRunActivityBuildLocalUsesConfigAndBackstop(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	markDaemonCLISubprocessForTest(t)
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.Activity.Timezone = "Pacific/Kiritimati"
	cfg.Activity.BatchSize = 1
	cfg.Activity.MaxDirectCounterparts = 1

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "activity-cli@example.com")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(
		source.ID, "activity-cli@example.com", "manual"))
	conversationID, err := st.EnsureConversation(
		t.Context(),
		source.ID, "activity-cli-thread", "Activity CLI")
	require.NoError(err)
	ownerID, err := st.EnsureParticipant(
		"activity-cli@example.com", "Activity Owner", "example.com")
	require.NoError(err)
	firstCounterpart, err := st.EnsureParticipant(
		"activity-first@example.com", "Activity First", "example.com")
	require.NoError(err)
	secondCounterpart, err := st.EnsureParticipant(
		"activity-second@example.com", "Activity Second", "example.com")
	require.NoError(err)
	_, created, err := st.CreatePersonFromParticipant(firstCounterpart)
	require.NoError(err)
	require.True(created)
	_, created, err = st.CreatePersonFromParticipant(secondCounterpart)
	require.NoError(err)
	require.True(created)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "activity-cli-message",
		MessageType:     "email",
		SentAt: sql.NullTime{
			Time:  time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC),
			Valid: true,
		},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		messageID, "from", []int64{ownerID}, []string{"Activity Owner"}))
	require.NoError(st.ReplaceMessageRecipients(
		messageID, "to",
		[]int64{firstCounterpart, secondCounterpart},
		[]string{"Activity First", "Activity Second"}))
	_, err = st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        source.ID,
		SourceMessageID: "activity-cli-second",
		MessageType:     "email",
		SentAt: sql.NullTime{
			Time:  time.Date(2026, 8, 1, 0, 30, 0, 0, time.UTC),
			Valid: true,
		},
	})
	require.NoError(err)
	require.NoError(st.Close())

	var output bytes.Buffer
	command := newActivityCommand()
	command.SetContext(testCtx)
	command.SetContext(testCtx)
	command.SetOut(&output)
	command.SetArgs([]string{"build"})
	require.NoError(command.Execute())
	assert.Contains(output.String(), "Projected 2 event(s) in 2 batch(es)")

	st, err = store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	var timezone, localDate string
	require.NoError(st.DB().QueryRowContext(testCtx, st.Rebind(`
		SELECT timezone, local_date
		FROM activity_events
		WHERE message_id = ?
	`), messageID).Scan(&timezone, &localDate))
	assert.Equal("Pacific/Kiritimati", timezone)
	assert.Equal("2026-08-01", localDate)
	func() {
		rows, queryErr := st.DB().QueryContext(t.Context(), st.Rebind(`
			SELECT evidence
			FROM activity_event_persons
			WHERE message_id = ?
			ORDER BY person_id
		`), messageID)
		require.NoError(queryErr)
		defer func() { require.NoError(rows.Close()) }()

		var evidence []string
		for rows.Next() {
			var value string
			require.NoError(rows.Scan(&value))
			evidence = append(evidence, value)
		}
		require.NoError(rows.Err())
		assert.Equal([]string{"co_presence", "co_presence"}, evidence,
			"configured max_direct_counterparts=1 must classify two recipients as broadcast")
	}()
	_, err = st.DB().ExecContext(testCtx, st.Rebind(
		`DELETE FROM activity_events WHERE message_id = ?`), messageID)
	require.NoError(err)
	require.NoError(st.Close())

	output.Reset()
	command = newActivityCommand()
	command.SetContext(testCtx)
	command.SetContext(testCtx)
	command.SetOut(&output)
	command.SetArgs([]string{"build"})
	require.NoError(command.Execute())
	st, err = store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(testCtx, st.Rebind(
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`),
		messageID).Scan(&count))
	assert.Zero(count, "ordinary build must not force-scan below the watermark")
	require.NoError(st.Close())

	output.Reset()
	command = newActivityCommand()
	command.SetContext(testCtx)
	command.SetContext(testCtx)
	command.SetOut(&output)
	command.SetArgs([]string{"build", "--backstop"})
	require.NoError(command.Execute())
	assert.Contains(output.String(), "Projected 1 event(s)")
	st, err = store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.DB().QueryRowContext(testCtx, st.Rebind(
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`),
		messageID).Scan(&count))
	assert.Equal(1, count)
}

func TestActivityBuildProxiesThroughDaemonCLIRunner(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal([]string{"activity", "build", "--backstop"}, req.Args, "args")
		},
		`{"type":"stdout","data":"Projected 2 event(s) in 1 batch(es); touched 1 and recomputed 1 person(s); watermark 2.\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	cfg.Data.DataDir = t.TempDir()

	var stdout bytes.Buffer
	root := &cobra.Command{Use: "msgvault"}
	root.SetContext(testCtx)
	root.AddCommand(newActivityCommand())
	root.SetOut(&stdout)
	root.SetArgs([]string{"activity", "build", "--backstop"})

	require.NoError(root.Execute(), "activity build")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Equal(
		"Projected 2 event(s) in 1 batch(es); touched 1 and recomputed 1 person(s); watermark 2.\n",
		stdout.String(),
		"stdout",
	)
}

func TestRegisterActivityProjectionJobRunsConfiguredProjector(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	messageID := f.NewMessage().
		WithSourceMessageID("activity-job-message").
		WithSentAt(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)).
		Create(t, f.Store)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	sched := scheduler.New(nil)
	activityConfig := config.ActivityConfig{
		Timezone:              "UTC",
		MaxDirectCounterparts: 25,
		BatchSize:             1,
		Schedule:              "17 * * * *",
	}

	require.NoError(registerActivityProjectionJob(
		sched, f.Store, activityConfig, log))
	assert.True(sched.IsJobScheduled(activityProjectionJob))
	require.NoError(sched.TriggerJob(activityProjectionJob))
	assert.Contains(logs.String(), "activity projection complete")
	assert.Contains(logs.String(), "events_projected=")
	assert.NotContains(logs.String(), "activity-job-message")

	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`),
		messageID).Scan(&count))
	assert.Equal(1, count)
}

func TestRegisterActivityProjectionJobHonorsDisabledSchedule(t *testing.T) {
	f := storetest.New(t)
	sched := scheduler.New(nil)
	activityConfig := config.NewDefaultConfig().Activity
	activityConfig.Schedule = ""

	require.NoError(t, registerActivityProjectionJob(
		sched, f.Store, activityConfig, slog.Default()))
	assert.False(t, sched.IsJobScheduled(activityProjectionJob))
	require.NoError(t, sched.TriggerJob(activityProjectionJob))
}

const scheduledProjectionTestMaxBatches = 2

func TestScheduledProjectionYieldsToSyncBetweenPasses(t *testing.T) {
	f := newScheduledProjectionFixture(t)
	synctest.Test(t, func(t *testing.T) {
		_, waitIdle := startScheduledProjectionWithQueuedSync(t, f, nil)
		waitIdle()
		var count int
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM activity_events`).Scan(&count))
		assert.Equal(t, 2*scheduledProjectionTestMaxBatches+3, count, "follow-up passes finish without another cron tick")
	})
}

// Create the store outside synctest: the process-wide PostgreSQL pool must
// outlive the bubble in which the scheduler runs.
func newScheduledProjectionFixture(t *testing.T) *storetest.Fixture {
	t.Helper()
	f := storetest.New(t)
	for i := range 2*scheduledProjectionTestMaxBatches + 3 {
		f.NewMessage().WithSourceMessageID(fmt.Sprintf("scheduled-projection-%d", i)).
			WithSentAt(time.Date(2026, 10, 1, 12, i, 0, 0, time.UTC)).Create(t, f.Store)
	}
	return f
}

func startScheduledProjectionWithQueuedSync(
	t *testing.T, f *storetest.Fixture, syncWork func(context.Context) error,
) (*scheduler.Scheduler, func()) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)
	gate := &projectionAdmissionTracker{SerialOperationGate: api.NewSerialOperationGate(), acquired: make(chan struct{}), release: make(chan struct{})}
	type syncResult struct {
		count int
		err   error
	}
	syncObserved := make(chan syncResult, 1)
	sched := scheduler.New(func(ctx context.Context, _ string) error {
		var result syncResult
		result.err = f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM activity_events`).Scan(&result.count)
		if result.err == nil && syncWork != nil {
			result.err = syncWork(ctx)
		}
		syncObserved <- result
		return result.err
	}).WithWorkTracker(gate).WithLogger(testDiscardLogger())
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	t.Cleanup(func() { release(); <-sched.Stop().Done() })
	require.NoError(sched.AddAccount("short@example.com", "0 0 1 1 *"))
	require.NoError(registerActivityProjectionJobWithLimit(sched, f.Store, config.ActivityConfig{
		Timezone: "UTC", BatchSize: 1, MaxDirectCounterparts: 25, Schedule: "0 0 1 1 *",
	}, testDiscardLogger(), scheduledProjectionTestMaxBatches))
	_, startErr := sched.StartJob(activityProjectionJob, false)
	require.NoError(startErr)
	select {
	case <-gate.acquired:
	case <-time.After(10 * time.Second):
		require.FailNow("projection did not acquire the gate")
	}
	require.NoError(sched.TriggerSync("short@example.com", false))
	// Queued is set before the sync goroutine reaches the gate.
	synctest.Wait()
	require.True(sched.Status()[0].Queued)
	release()
	select {
	case result := <-syncObserved:
		require.NoError(result.err)
		assert.Equal(scheduledProjectionTestMaxBatches, result.count, "sync runs before the next projection pass")
	case <-time.After(10 * time.Second):
		require.FailNow("sync was starved behind projection")
	}
	return sched, func() {
		require.Eventually(func() bool {
			status := sched.JobStatus()[0]
			return !status.Running && !status.Queued && !status.Pending && !status.LastRun.IsZero()
		}, 10*time.Second, 10*time.Millisecond)
		assert.Empty(sched.JobStatus()[0].LastError)
	}
}

type projectionAdmissionTracker struct {
	*api.SerialOperationGate

	acquired chan struct{}
	release  chan struct{}
	first    sync.Once
}

func (g *projectionAdmissionTracker) BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool) {
	done, ok := g.SerialOperationGate.BeginLabeledWorkContext(ctx, label)
	if ok && label == activityProjectionJob {
		g.first.Do(func() { close(g.acquired); <-g.release })
	}
	return done, ok
}

func TestImportQueuesActivityProjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := storetest.New(t)
		sched := scheduler.New(nil)
		t.Cleanup(func() { <-sched.Stop().Done() })
		require.NoError(t, registerActivityProjectionJob(sched, f.Store, config.ActivityConfig{
			Timezone: "UTC", MaxDirectCounterparts: 25, BatchSize: 10, Schedule: "17 * * * *",
		}, slog.New(slog.DiscardHandler)))
		adapter := &storeAPIAdapter{store: f.Store, embeddingsScheduler: sched}
		var messageID int64
		err := adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{Args: []string{importMboxCommand, "mail.mbox"}}, nil,
			func(context.Context, []string, map[string]string, string, func(string, string) error) error {
				messageID = f.NewMessage().WithSourceMessageID("imported").WithSentAt(time.Now()).Create(t, f.Store)
				return nil
			})
		require.NoError(t, err)
		synctest.Wait()
		var count int
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`), messageID).Scan(&count))
		assert.Equal(t, 1, count)
	})
}

func TestScheduledSourceQueuesActivityAfterPartialFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := storetest.New(t)
		sched := scheduler.New(nil)
		t.Cleanup(func() { <-sched.Stop().Done() })
		require.NoError(t, registerActivityProjectionJob(sched, f.Store, config.ActivityConfig{
			Timezone: "UTC", MaxDirectCounterparts: 25, BatchSize: 10,
		}, testDiscardLogger()))
		failure := errors.New("partial sync")
		var id int64
		run := projectionAfterScheduledSource(sched, func(context.Context) error {
			id = f.NewMessage().WithSourceMessageID("scheduled-partial").WithSentAt(time.Now()).Create(t, f.Store)
			return failure
		})
		require.ErrorIs(t, run(t.Context()), failure)
		synctest.Wait()
		var count int
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`), id).Scan(&count))
		assert.Equal(t, 1, count)
	})
}

func TestCLICommandQueuesProjectionOnlyAfterWrites(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    int
	}{{"logs", 0}, {"list-folders", 0}, {importMboxCommand, 1}, {"import-ics", 1}} {
		t.Run(tc.command, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sched := scheduler.New(nil)
				t.Cleanup(func() { <-sched.Stop().Done() })
				runs := 0
				require.NoError(t, sched.AddJob(scheduler.Job{Name: activityProjectionJob, Run: func(context.Context) error {
					runs++
					return nil
				}}))
				adapter := &storeAPIAdapter{embeddingsScheduler: sched}
				require.NoError(t, adapter.runCLICommandWithRunner(t.Context(), api.CLIRunRequest{Args: []string{tc.command}}, nil,
					func(context.Context, []string, map[string]string, string, func(string, string) error) error {
						return nil
					}))
				synctest.Wait()
				assert.Equal(t, tc.want, runs)
			})
		})
	}
}
