package attachmentjobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

func readBlob(t *testing.T, f *packfixture.Fixture[*Maintenance], hash string) []byte {
	t.Helper()
	r, _, err := f.Maintenance.Blob.Open(t.Context(), hash)
	require.NoError(t, err, "open blob %s", hash)
	defer func() { require.NoError(t, r.Close(), "close blob reader") }()
	data, err := io.ReadAll(r)
	require.NoError(t, err, "read blob %s", hash)
	return data
}

func TestAutomaticAttachmentMaintenancePacksBoundedAndLogsCompleteStats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const wantAutomaticAttachmentBytes int64 = 256 << 20
	f := packfixture.New(t, New, true)
	content := []byte("automatic attachment maintenance payload")
	hash := f.AddLoose(content)
	err := f.Maintenance.runAutomaticPack(t.Context())

	require.NoError(err, "runAutomaticPack")
	assert.Equal(wantAutomaticAttachmentBytes, f.Maintenance.automaticPackBytes)
	assert.Equal(128, f.Maintenance.verificationEntries)
	assert.Equal("attachment-maintenance", attachmentMaintenanceJob)
	assert.Equal("17 3 * * *", attachmentMaintenanceCron)
	require.NotNil(f.PackedEntry(hash), "loose attachment must be packed")
	assert.Equal(content, readBlob(t, f, hash), "packed attachment stays readable")

	logOutput := f.Logs.String()
	assert.Contains(logOutput, "level=INFO msg=\"automatic attachment maintenance complete\"")
	assert.Equal(1, strings.Count(logOutput, "automatic attachment maintenance complete"),
		"one trigger makes exactly one maintenance attempt")
	for _, field := range []string{
		"max_bytes=268435456",
		"packs_sealed=1",
		"blobs_packed=1",
		"bytes_packed=40",
		"packs_adopted=0",
		"packs_removed=0",
		"packs_quarantined=0",
		"packs_unreadable=0",
		"blobs_deferred_oversized=0",
		"packs_deferred_oversized=0",
		"records_dropped=0",
		"mappings_pruned=0",
		"blobs_missing=0",
		"blobs_corrupt=0",
		"loose_swept=0",
		"loose_orphans_removed=0",
		"budget_exhausted=false",
	} {
		assert.Contains(logOutput, field, "complete stats field %q", field)
	}
}

func TestLooseAttachmentModeSkipsAutomaticPackingAndRejectsPackCreation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, false)
	hash := f.AddLoose([]byte("remain loose when attachment packing is disabled"))

	err := f.Maintenance.runAutomaticPack(t.Context())
	require.NoError(err)
	assert.Nil(f.PackedEntry(hash))
	assert.Contains(f.Logs.String(), "automatic attachment packing disabled")

	_, err = f.Maintenance.Pack(t.Context(), 0)
	require.Error(err)
	assert.Contains(err.Error(), "[data].loose_attachments")

	_, err = f.Maintenance.Repack(t.Context(), 0)
	require.Error(err)
	assert.Contains(err.Error(), "[data].loose_attachments")
}

func TestAutomaticAttachmentMaintenanceCancellationIsInformational(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := f.Maintenance.runAutomaticPack(ctx)

	require.ErrorIs(err, context.Canceled)
	assert.Contains(f.Logs.String(), "level=INFO msg=\"automatic attachment maintenance canceled\"")
	assert.NotContains(f.Logs.String(), "level=WARN")
}

func TestAutomaticAttachmentMaintenanceFailureLogsPartialStatsAndRetry(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	maintenance, logs, _ := packfixture.Failing(t, New)

	require.Error(maintenance.runAutomaticPack(t.Context()))

	logOutput := logs.String()
	progressAt := strings.Index(logOutput, "level=INFO msg=\"automatic attachment maintenance progress\"")
	warnAt := strings.Index(logOutput, "level=WARN msg=\"automatic attachment maintenance failed\"")
	assert.GreaterOrEqual(progressAt, 0, "partial stats are logged on error")
	assert.Greater(warnAt, progressAt, "progress must be observable before the warning")
	assert.NotContains(logOutput, "automatic attachment maintenance complete")
	assert.Contains(logOutput, "blobs_deferred_oversized=0")
	assert.Contains(logOutput, "packs_deferred_oversized=0")
	assert.Contains(logOutput, "pack-attachments", "log names the explicit retry command")
}

func TestPendingPackFailureReachesSchedulerAndStaysPending(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	maintenance, _, _ := packfixture.Failing(t, New)
	maintenance.markPackPending()

	err := maintenance.RunPendingPack(t.Context())

	require.Error(err, "the scheduler records the failure in job status")
	require.NotErrorIs(err, scheduler.ErrReschedule)
	assert.True(maintenance.packPending.Load(), "a failed pass keeps loose blobs queued for the next tick")
}

func TestAttachmentIngestDefersPackingAndPreservesResult(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%v", partial), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := packfixture.New(t, New, true)
			failure := errors.New("partial import")
			var hash string
			err := Ingest(t.Context(), f.Maintenance, func(ctx context.Context) error {
				hash = f.IngestLoose(ctx, []byte("imported attachment"))
				if partial {
					return failure
				}
				return nil
			})
			if partial {
				require.ErrorIs(err, failure)
			} else {
				require.NoError(err)
			}
			assert.Nil(f.PackedEntry(hash))
			assert.Equal([]byte("imported attachment"), readBlob(t, f, hash))
			require.NoError(f.Maintenance.RunPendingPack(t.Context()))
			assert.NotNil(f.PackedEntry(hash))
			assert.Equal([]byte("imported attachment"), readBlob(t, f, hash))
		})
	}
}

func TestRunScheduledSourceSkipsPackWithoutNewBlobs(t *testing.T) {
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	hash := f.AddLoose([]byte("already loose before the sync"))

	require.NoError(t, RunScheduledSource(t.Context(), f.Maintenance, true,
		func(context.Context) error { return nil }))

	assert.Nil(f.PackedEntry(hash), "a run that wrote no blobs must not pack")
	assert.NotContains(f.Logs.String(), "automatic attachment maintenance")
	require.NoError(t, f.Maintenance.RunPendingPack(t.Context()))
	assert.Nil(f.PackedEntry(hash), "nothing was pending")
}

func TestRunScheduledSourcePreservesBareDeferralAndReleasesLease(t *testing.T) {
	assert := assert.New(t)
	f := packfixture.New(t, New, true)

	err := RunScheduledSource(t.Context(), f.Maintenance, true, func(context.Context) error {
		return scheduler.ErrDeferUntilNextTrigger
	})
	assert.Same(scheduler.ErrDeferUntilNextTrigger, err, "a clean lease release preserves the bare deferral")
	lease, err := f.Maintenance.Coordinator.AcquireMaintenance(t.Context())
	require.NoError(t, err, "the deferred run released its mutation lease")
	require.NoError(t, lease.Release())
}

func TestRunScheduledSourceDefersPackAfterNewBlobs(t *testing.T) {
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	var hash string

	require.NoError(t, RunScheduledSource(t.Context(), f.Maintenance, true,
		func(context.Context) error {
			hash = f.IngestLoose(t.Context(), []byte("new scheduled blob"))
			return nil
		}))
	assert.Nil(f.PackedEntry(hash), "scheduled sync must not pack inline")
	assert.NotContains(f.Logs.String(), "automatic attachment maintenance complete")

	require.NoError(t, f.Maintenance.RunPendingPack(t.Context()))
	assert.NotNil(f.PackedEntry(hash), "pending pack packs the new blob")
	assert.Equal(1, strings.Count(f.Logs.String(), "automatic attachment maintenance complete"))
	assert.Contains(f.Logs.String(), "duration=")

	require.NoError(t, f.Maintenance.RunPendingPack(t.Context()))
	assert.Equal(1, strings.Count(f.Logs.String(), "automatic attachment maintenance complete"),
		"a second pending pass is a no-op")
}

func TestPendingPackContinuesAfterByteBudget(t *testing.T) {
	for _, daily := range []bool{false, true} {
		t.Run(fmt.Sprintf("daily=%v", daily), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := packfixture.New(t, New, true)
			f.Maintenance.automaticPackBytes = 4
			var hashes []string
			for i := range 5 {
				hashes = append(hashes, f.AddLoose([]byte{byte(i), 0}))
			}
			f.Maintenance.markPackPending()
			run := f.Maintenance.RunPendingPack
			if daily {
				run = f.Maintenance.daily
			}
			require.ErrorIs(run(t.Context()), scheduler.ErrReschedule)
			require.True(f.Maintenance.PackPending())
			packed := 0
			for _, hash := range hashes {
				if f.PackedEntry(hash) != nil {
					packed++
				}
			}
			assert.Equal(2, packed, "the first pass packs four bytes")
			assert.NotContains(f.Logs.String(), "automatic attachment repack complete")
			sched := scheduler.New(nil).WithLogger(f.Logger)
			t.Cleanup(func() { <-sched.Stop().Done() })
			jobName := attachmentPackJob
			if daily {
				jobName = attachmentMaintenanceJob
				require.NoError(RegisterDaily(sched, f.Maintenance))
			} else {
				require.NoError(RegisterPack(sched, f.Maintenance))
			}
			require.NoError(sched.TriggerJob(jobName))
			require.Eventually(func() bool {
				statuses := sched.JobStatus()
				return len(statuses) == 1 && !statuses[0].Running && !statuses[0].Queued && !statuses[0].Pending && !statuses[0].LastRun.IsZero()
			}, time.Minute, 100*time.Millisecond, "bounded follow-ups drain packing and verification")
			assert.Empty(sched.JobStatus()[0].LastError)
			if daily {
				assert.Contains(f.Logs.String(), "automatic attachment repack complete", "the final daily follow-up must repack")
			}

			for _, hash := range hashes {
				assert.NotNil(f.PackedEntry(hash), "the next pass must pack the remaining blobs")
			}
		})
	}
}

func TestRegisterAttachmentPackJobFindsBacklogAfterRestart(t *testing.T) {
	f := packfixture.New(t, New, true)
	hash := f.AddLoose([]byte("blob left by the previous daemon"))
	sched := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(f.Logger)
	t.Cleanup(func() { <-sched.Stop().Done() })
	require.NoError(t, RegisterPack(sched, f.Maintenance))
	require.NoError(t, sched.TriggerJob(attachmentPackJob))
	assert.NotNil(t, f.PackedEntry(hash), "startup must rediscover loose blobs without a new sync")
}

func TestRunScheduledSourceMarksPendingOnFailedIngestWithBlobs(t *testing.T) {
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	ingestErr := errors.New("scheduled ingest failed")
	var hash string

	err := RunScheduledSource(t.Context(), f.Maintenance, true,
		func(context.Context) error {
			hash = f.IngestLoose(t.Context(), []byte("blob written before failure"))
			return ingestErr
		})
	require.ErrorIs(t, err, ingestErr)
	require.NoError(t, f.Maintenance.RunPendingPack(t.Context()))
	assert.NotNil(f.PackedEntry(hash), "blobs from a failed run are still packed later")
}

func TestRunScheduledSourceCalendarNeverPacks(t *testing.T) {
	f := packfixture.New(t, New, true)
	var hash string
	require.NoError(t, RunScheduledSource(t.Context(), f.Maintenance, false,
		func(context.Context) error {
			hash = f.IngestLoose(t.Context(), []byte("calendar-side blob"))
			return nil
		}))
	require.NoError(t, f.Maintenance.RunPendingPack(t.Context()))
	assert.Nil(t, f.PackedEntry(hash), "non-attachment sources do not request packing")
}

func TestDailyMaintenanceClearsPendingPack(t *testing.T) {
	require := require.New(t)
	f := packfixture.New(t, New, true)
	require.NoError(RunScheduledSource(t.Context(), f.Maintenance, true,
		func(context.Context) error {
			f.IngestLoose(t.Context(), []byte("blob packed by the daily job"))
			return nil
		}))
	require.NoError(f.Maintenance.daily(t.Context()))
	before := strings.Count(f.Logs.String(), "automatic attachment maintenance complete")
	require.NoError(f.Maintenance.RunPendingPack(t.Context()))
	assert.Equal(t, before, strings.Count(f.Logs.String(), "automatic attachment maintenance complete"),
		"daily pack satisfied the pending request")
}

func TestRegisterAttachmentMaintenanceJobAndTrigger(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	hash := f.AddLoose([]byte("daily maintenance payload"))
	sched := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(f.Logger)
	t.Cleanup(func() {
		ctx := sched.Stop()
		<-ctx.Done()
	})

	require.NoError(RegisterDaily(sched, f.Maintenance), "register maintenance job")
	require.True(sched.IsJobScheduled(attachmentMaintenanceJob), "maintenance job must be registered")
	status := sched.JobStatus()
	require.Len(status, 1)
	assert.Equal(attachmentMaintenanceJob, status[0].Name)
	assert.Equal(attachmentMaintenanceCron, status[0].Schedule)

	require.NoError(sched.TriggerJob(attachmentMaintenanceJob), "TriggerJob")
	require.NotNil(f.PackedEntry(hash), "triggered daily job must perform real packing")
	assert.Equal(1, strings.Count(f.Logs.String(), "automatic attachment maintenance complete"),
		"daily trigger makes exactly one bounded attempt")
	assert.Contains(f.Logs.String(), "max_bytes=268435456")
}

func TestAttachmentMaintenanceDailyPacksThenRepacks(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	deadPackID := f.MakeZeroLivePack([]byte("daily repack old dead bytes"))
	live := []byte("daily packing new loose bytes")
	liveHash := f.AddLoose(live)

	require.NoError(f.Maintenance.daily(t.Context()))
	require.NotNil(f.PackedEntry(liveHash))
	assert.Equal(live, readBlob(t, f, liveHash))
	has, err := packcatalog.New(f.Store).HasPackRecord(t.Context(), deadPackID)
	require.NoError(err)
	assert.False(has)
	logs := f.Logs.String()
	packAt := strings.Index(logs, "automatic attachment maintenance complete")
	repackAt := strings.Index(logs, "automatic attachment repack complete")
	assert.GreaterOrEqual(packAt, 0)
	assert.Greater(repackAt, packAt, "daily maintenance packs before repacking")
}

func TestPostRemovalRepackFailureWarnsWithoutReplacingSuccess(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	maintenance, logs, _ := packfixture.Failing(t, New)
	var warning string

	err := Remove(
		t.Context(), maintenance,
		func(context.Context) error { return nil },
		func(message string) error {
			warning = message
			return nil
		},
	)

	require.NoError(err)
	assert.Contains(warning, "repack-attachments")
	assert.Contains(warning, "retry")
	logOutput := logs.String()
	progressAt := strings.Index(logOutput, "level=INFO msg=\"automatic attachment repack progress\"")
	warnAt := strings.Index(logOutput, "level=WARN msg=\"automatic attachment repack failed\"")
	assert.GreaterOrEqual(progressAt, 0, "partial stats are logged on error")
	assert.Greater(warnAt, progressAt, "progress must be observable before the warning")
	assert.NotContains(logOutput, "automatic attachment repack complete")
	for _, field := range []string{
		"max_bytes=268435456",
		"mappings_pruned=0",
		"packs_selected=0",
		"packs_rewritten=0",
		"packs_sealed=0",
		"packs_removed=0",
		"packs_deferred_oversized=0",
		"blobs_repacked=0",
		"bytes_repacked=0",
		"budget_exhausted=false",
	} {
		assert.Contains(logOutput, field, "progress stats field %q", field)
	}
}

func TestAutomaticRepackLogsCommittedSiblingProgressBeforeAggregateWarning(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	now := time.Now().UTC()
	_, corruptPackID := f.MakeSparsePack([]byte("live blob in corrupt oldest source"), now.Add(-72*time.Hour))
	healthyLive := []byte("healthy sibling remains eligible after the corrupt source")
	healthyHash, healthyPackID := f.MakeSparsePack(healthyLive, now.Add(-48*time.Hour))
	corruptPath := filepath.Join(f.Dir, "packs", corruptPackID[:2], corruptPackID+packstore.PackExt)
	require.NoError(os.WriteFile(corruptPath, []byte("truncated corrupt pack"), 0o600), "corrupt oldest source")
	var warning string

	err := f.Maintenance.runAutomaticRepack(t.Context(), func(message string) error {
		warning = message
		return nil
	})

	require.Error(err, "corrupt source remains an aggregate maintenance error")
	assert.Contains(err.Error(), corruptPackID)
	assert.Contains(warning, "repack-attachments")
	newEntry := f.PackedEntry(healthyHash)
	require.NotNil(newEntry)
	assert.NotEqual(healthyPackID, newEntry.PackID, "healthy sibling mapping commits")
	assert.Equal(healthyLive, readBlob(t, f, healthyHash))
	logs := f.Logs.String()
	progressAt := strings.Index(logs, "level=INFO msg=\"automatic attachment repack progress\"")
	warnAt := strings.Index(logs, "level=WARN msg=\"automatic attachment repack failed\"")
	assert.GreaterOrEqual(progressAt, 0)
	assert.Greater(warnAt, progressAt, "committed progress is logged before the aggregate warning")
	assert.NotContains(logs, "automatic attachment repack complete")
	for _, field := range []string{
		"max_bytes=268435456",
		"mappings_pruned=2",
		"packs_selected=2",
		"packs_rewritten=1",
		"packs_sealed=1",
		"packs_removed=1",
		"packs_deferred_oversized=0",
		"blobs_repacked=1",
		fmt.Sprintf("bytes_repacked=%d", len(healthyLive)),
		"budget_exhausted=false",
	} {
		assert.Contains(logs, field, "progress stats field %q", field)
	}
}

func TestAttachmentIngestMutationLeaseWaitsForMaintenance(t *testing.T) {
	require := require.New(t)
	f := packfixture.New(t, New, true)
	maintenanceLease, err := f.Maintenance.Coordinator.AcquireMaintenance(t.Context())
	require.NoError(err)
	ingestStarted := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Ingest(
			t.Context(), f.Maintenance,
			func(context.Context) error {
				close(ingestStarted)
				return nil
			},
		)
	}()

	select {
	case <-ingestStarted:
		assert.Fail(t, "ingest started while maintenance held the exclusive lease")
	case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the held maintenance lease keeps ingest from starting
	}
	require.NoError(maintenanceLease.Release())
	select {
	case <-ingestStarted:
	case <-time.After(time.Second):
		require.Fail("ingest did not start after maintenance released its lease")
	}
	require.NoError(<-done)
}

const verificationFixtureBlobs = 3

// restoreLooseCopies recreates canonical loose copies of packed fixtures.
func restoreLooseCopies(t *testing.T, f *packfixture.Fixture[*Maintenance], format string) {
	t.Helper()
	for i := range verificationFixtureBlobs {
		f.WriteLoose(fmt.Appendf(nil, format, i))
	}
}

func TestPendingPackCheckpointsVerificationAndStillPacksNewBlobs(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := packfixture.New(t, New, true)
	f.Maintenance.verificationEntries = 2
	const existing = verificationFixtureBlobs
	for i := range existing {
		f.AddLoose([]byte(fmt.Sprintf("existing packed content %d", i)))
	}
	_, err := f.Maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	f.Maintenance.markPackPending()
	require.NoError(f.Maintenance.RunPendingPack(t.Context()), "healthy packed blobs queue no follow-up")
	restoreLooseCopies(t, f, "existing packed content %d")
	fresh := f.AddLoose([]byte("new attachment while verification is pending"))
	f.Maintenance.markPackPending()
	require.ErrorIs(f.Maintenance.RunPendingPack(t.Context()), scheduler.ErrReschedule)
	assert.Contains(f.Logs.String(), "loose_swept=2")
	require.NotNil(f.PackedEntry(fresh), "new blobs must not wait for the whole verification cycle")
	// Recreate swept copies so forgetting the cursor would require another window.
	restoreLooseCopies(t, f, "existing packed content %d")
	// A reconstructed daemon resumes the durable verification cursor.
	resumed, err := New(f.Store, f.Dir, f.Logger, true)
	require.NoError(err)
	defer func() { require.NoError(resumed.Close()) }()
	resumed.verificationEntries = f.Maintenance.verificationEntries
	resumed.markPackPending()
	require.NoError(resumed.RunPendingPack(t.Context()), "only the tail after the saved cursor remains")
	assert.Contains(f.Logs.String(), "loose_swept=1")
	stats, err := resumed.Unpack(t.Context())
	require.NoError(err)
	assert.Equal(existing+1, stats.BlobsRestored, "manual unpack must see the full catalog")
}

func TestCompletedPackVerificationRecordsNoProgress(t *testing.T) {
	f := packfixture.New(t, New, true)
	ctx := jobctx.WithProgress(t.Context())
	require.NoError(t, f.Maintenance.runScheduledPack(ctx, true))
	assert.False(t, jobctx.HasProgress(ctx), "an empty completed scan provides no resume point for a cancelled repack")
}

func TestDailyMaintenanceVerificationFollowupsReclaimDeadPacks(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := packfixture.New(t, New, true)
	f.Maintenance.verificationEntries = 2
	deadPackID := f.MakeZeroLivePack([]byte("dead pack awaiting daily collection"))
	for i := range verificationFixtureBlobs {
		f.AddLoose([]byte(fmt.Sprintf("live packed content %d", i)))
	}
	_, err := f.Maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	restoreLooseCopies(t, f, "live packed content %d")
	sched := scheduler.New(nil).WithLogger(f.Logger)
	t.Cleanup(func() { <-sched.Stop().Done() })
	require.NoError(RegisterDaily(sched, f.Maintenance))
	require.NoError(sched.TriggerJob(attachmentMaintenanceJob))
	require.Eventually(func() bool {
		status := sched.JobStatus()[0]
		return !status.Running && !status.Queued && !status.Pending && !status.LastRun.IsZero()
	}, 10*time.Second, 10*time.Millisecond, "daily follow-ups must finish verification and repacking")
	assert.Empty(sched.JobStatus()[0].LastError)
	recorded, err := packcatalog.New(f.Store).HasPackRecord(t.Context(), deadPackID)
	require.NoError(err)
	assert.Contains(f.Logs.String(), "loose_swept=2")
	assert.Contains(f.Logs.String(), "loose_swept=1")
	assert.False(recorded, "the final verification window must reach physical GC")
	assert.Contains(f.Logs.String(), "automatic attachment repack complete")
}

func TestRemovingRedundantOrphanPackCountsAsProgress(t *testing.T) {
	require := require.New(t)
	f := packfixture.New(t, New, true)
	hash := f.AddLoose([]byte("blob already served by a recorded pack"))
	_, err := f.Maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	entry := f.PackedEntry(hash)
	require.NotNil(entry)
	recorded := filepath.Join(f.Dir, "packs", entry.PackID[:2], entry.PackID+packstore.PackExt)
	data, err := os.ReadFile(recorded)
	require.NoError(err)
	// An unrecorded copy, as left by a crash after a repack published its
	// replacement: every live entry already resolves elsewhere, so Pack deletes it.
	orphanID := pack.NewPackID()
	orphan := filepath.Join(f.Dir, "packs", orphanID[:2], orphanID+packstore.PackExt)
	require.NoError(os.MkdirAll(filepath.Dir(orphan), 0o700))
	require.NoError(os.WriteFile(orphan, data, 0o600))
	ctx := jobctx.WithProgress(t.Context())
	require.NoError(f.Maintenance.runAutomaticPack(ctx))
	assert.NoFileExists(t, orphan)
	assert.True(t, jobctx.HasProgress(ctx), "a removed pack is committed progress a timed-out pass can resume after")
}

// TestVerificationFollowupSkipsLooseEnumeration pins the behaviour that makes
// the follow-up loop affordable: a pass queued only to walk the next
// verification slice must not re-enumerate loose candidates, while the next
// pass that a sync requests still packs them.
func TestVerificationFollowupSkipsLooseEnumeration(t *testing.T) {
	for _, daily := range []bool{false, true} {
		t.Run(fmt.Sprintf("daily=%v", daily), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := packfixture.New(t, New, true)
			f.Maintenance.verificationEntries = 2
			for i := range verificationFixtureBlobs {
				f.AddLoose([]byte(fmt.Sprintf("existing packed content %d", i)))
			}
			_, err := f.Maintenance.Pack(t.Context(), 0)
			require.NoError(err)
			restoreLooseCopies(t, f, "existing packed content %d")
			hash := f.AddLoose([]byte("loose blob must wait for an enumerating pass"))
			require.NoError(f.Maintenance.runScheduledPack(t.Context(), false))
			require.True(f.Maintenance.VerificationPending())
			assert.Contains(f.Logs.String(), "loose_swept=2")

			if daily {
				err = f.Maintenance.daily(t.Context())
			} else {
				err = f.Maintenance.RunPendingPack(t.Context())
			}
			require.NoError(err)
			assert.Contains(f.Logs.String(), "loose_swept=1")
			assert.Nil(f.PackedEntry(hash), "a verification follow-up packs no loose blob")

			// A sync that wrote loose blobs requests a full pass, which packs it.
			f.Maintenance.markPackPending()
			require.NoError(f.Maintenance.RunPendingPack(t.Context()))
			assert.NotNil(f.PackedEntry(hash), "the next requested pass packs the deferred blob")
		})
	}
}

func TestVerificationPruningRequestsLoosePacking(t *testing.T) {
	for _, recorded := range []bool{false, true} {
		t.Run(fmt.Sprintf("recorded=%v", recorded), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := packfixture.New(t, New, true)
			f.Maintenance.verificationEntries = 2
			for i := range verificationFixtureBlobs {
				f.AddLoose([]byte(fmt.Sprintf("existing packed content %d", i)))
			}
			_, err := f.Maintenance.Pack(t.Context(), 0)
			require.NoError(err)

			// Put the mapping beyond the first verification window.
			var content []byte
			for i := 0; ; i++ {
				content = []byte(fmt.Sprintf("missing pack content %d", i))
				sum := sha256.Sum256(content)
				if sum[0] == 0xff {
					break
				}
			}
			hash := f.AddLoose(content)
			_, err = f.Maintenance.Pack(t.Context(), 0)
			require.NoError(err)
			restoreLooseCopies(t, f, "existing packed content %d")
			old := f.PackedEntry(hash)
			require.NotNil(old)
			f.WriteLoose(content)
			f.Maintenance.markPackPending()
			require.ErrorIs(f.Maintenance.RunPendingPack(t.Context()), scheduler.ErrReschedule)

			assert.Contains(f.Logs.String(), "loose_swept=2")
			// Damage the pack after the first pass so its cleanup runs during a
			// verification-only follow-up that skips loose enumeration.
			path := filepath.Join(f.Dir, "packs", old.PackID[:2], old.PackID+packstore.PackExt)
			require.NoError(os.Remove(path))
			if !recorded {
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM attachment_packs WHERE pack_id = ?`), old.PackID)
				require.NoError(err)
			}
			require.ErrorIs(f.Maintenance.RunPendingPack(t.Context()), scheduler.ErrReschedule)
			assert.Nil(f.PackedEntry(hash), "verification-only pass prunes the missing mapping")
			if recorded {
				assert.Contains(f.Logs.String(), "records_dropped=1")
			} else {
				assert.Contains(f.Logs.String(), "mappings_pruned=1")
			}
			require.NoError(f.Maintenance.RunPendingPack(t.Context()))
			replacement := f.PackedEntry(hash)
			require.NotNil(replacement)
			assert.FileExists(filepath.Join(f.Dir, "packs", replacement.PackID[:2], replacement.PackID+packstore.PackExt))
			assert.Equal(content, readBlob(t, f, hash))
		})
	}
}

func TestExplicitAndPostRemovalRepackReclaimYoungSmallSparsePack(t *testing.T) {
	for _, mode := range []string{"explicit", "post-removal"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := packfixture.New(t, New, true)
			live := []byte("kept attachment payload")
			deadA := []byte("removed-account-secret-alpha")
			deadB := []byte("removed-account-secret-beta")
			liveHash := f.AddLoose(live)
			deadAHash := f.AddLoose(deadA)
			deadBHash := f.AddLoose(deadB)

			_, err := f.Maintenance.Pack(t.Context(), 0)
			require.NoError(err)
			oldEntry := f.PackedEntry(liveHash)
			require.NotNil(oldEntry)
			oldPackPath := filepath.Join(f.Dir, "packs", oldEntry.PackID[:2], oldEntry.PackID+packstore.PackExt)
			require.FileExists(oldPackPath)

			deleteDead := func(ctx context.Context) error {
				_, execErr := f.Store.DB().ExecContext(ctx, f.Store.Rebind(
					`DELETE FROM attachments WHERE content_hash IN (?, ?)`), deadAHash, deadBHash)
				return execErr
			}

			var warnings []string
			if mode == "explicit" {
				require.NoError(deleteDead(t.Context()))
				stats, repackErr := f.Maintenance.Repack(t.Context(), 0)
				require.NoError(repackErr)
				assert.Equal(1, stats.PacksRewritten)
				assert.Equal(1, stats.PacksRemoved)
			} else {
				err = Remove(t.Context(), f.Maintenance, deleteDead, func(msg string) error {
					warnings = append(warnings, msg)
					return nil
				})
				require.NoError(err)
				assert.Empty(warnings, "no leftover warning when all dead bytes are reclaimed")
			}

			assert.NoFileExists(oldPackPath, "young small sparse pack must be removed immediately")
			newEntry := f.PackedEntry(liveHash)
			require.NotNil(newEntry)
			assert.NotEqual(oldEntry.PackID, newEntry.PackID)
			assert.Equal(live, readBlob(t, f, liveHash))

			remaining, err := f.Maintenance.RemainingDeadPacks(t.Context())
			require.NoError(err)
			assert.False(remaining.HasDeadData())

			newPackPath := filepath.Join(f.Dir, "packs", newEntry.PackID[:2], newEntry.PackID+packstore.PackExt)
			packBytes, err := os.ReadFile(newPackPath)
			require.NoError(err)
			assert.NotContains(string(packBytes), string(deadA))
			assert.NotContains(string(packBytes), string(deadB))
		})
	}
}

func TestPostRemovalRepackReportsSharedPackLeftBehind(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, New, true)
	live := []byte("shared pack live payload")
	dead := []byte("shared pack removed payload")
	liveHash := f.AddLoose(live)
	deadHash := f.AddLoose(dead)

	_, err := f.Maintenance.Pack(t.Context(), 0)
	require.NoError(err)
	oldEntry := f.PackedEntry(liveHash)
	require.NotNil(oldEntry)

	var warnings []string
	err = Remove(t.Context(), f.Maintenance, func(ctx context.Context) error {
		_, execErr := f.Store.DB().ExecContext(ctx, f.Store.Rebind(
			`DELETE FROM attachments WHERE content_hash = ?`), deadHash)
		return execErr
	}, func(msg string) error {
		warnings = append(warnings, msg)
		return nil
	})
	require.NoError(err)

	remaining, err := f.Maintenance.RemainingDeadPacks(t.Context())
	require.NoError(err)
	assert.Equal(1, remaining.MajorityLivePacks)
	assert.Equal(int64(1), remaining.MajorityLiveDeadEntries)
	assert.Positive(remaining.MajorityLiveDeadBytes)

	joined := strings.Join(warnings, "")
	assert.Contains(joined, "Left 1 shared pack(s) with 1 dead blob(s)")
	assert.Contains(joined, "at least half of their entries are still live")
	assert.Contains(joined, "unpack-attachments")
	assert.Contains(joined, "pack-attachments")
}

type committedPostError struct{ err error }

func (e committedPostError) Error() string          { return e.err.Error() }
func (e committedPostError) Unwrap() error          { return e.err }
func (e committedPostError) RemovalCommitted() bool { return true }

func TestPostRemovalRepackRunsAfterCommittedPostStepFailureAndLooseModeReportsDeadPacks(t *testing.T) {
	t.Run("reclaims sparse pack when post-commit step fails", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := packfixture.New(t, New, true)
		liveHash := f.AddLoose([]byte("live blob survives post-commit error"))
		deadAHash := f.AddLoose([]byte("dead blob alpha"))
		deadBHash := f.AddLoose([]byte("dead blob beta"))
		_, err := f.Maintenance.Pack(t.Context(), 0)
		require.NoError(err)
		oldEntry := f.PackedEntry(liveHash)
		require.NotNil(oldEntry)
		postErr := errors.New("cache refresh failed")

		err = Remove(t.Context(), f.Maintenance, func(ctx context.Context) error {
			_, execErr := f.Store.DB().ExecContext(ctx, f.Store.Rebind(
				`DELETE FROM attachments WHERE content_hash IN (?, ?)`), deadAHash, deadBHash)
			require.NoError(execErr)
			return committedPostError{err: postErr}
		}, nil)

		require.ErrorIs(err, postErr, "post-commit error is preserved")
		has, err := packcatalog.New(f.Store).HasPackRecord(t.Context(), oldEntry.PackID)
		require.NoError(err)
		assert.False(has, "sparse pack is reclaimed despite post-commit failure")
	})

	t.Run("loose_attachments mode reports retained dead packs", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := packfixture.New(t, New, true)
		deadHash := f.AddLoose([]byte("dead blob in existing pack"))
		_, err := f.Maintenance.Pack(t.Context(), 0)
		require.NoError(err)
		looseMaint, err := New(f.Store, f.Dir, f.Logger, false)
		require.NoError(err)
		t.Cleanup(func() { _ = looseMaint.Close() })

		var warnings []string
		err = Remove(t.Context(), looseMaint, func(ctx context.Context) error {
			_, execErr := f.Store.DB().ExecContext(ctx, f.Store.Rebind(
				`DELETE FROM attachments WHERE content_hash = ?`), deadHash)
			return execErr
		}, func(msg string) error {
			warnings = append(warnings, msg)
			return nil
		})
		require.NoError(err)
		joined := strings.Join(warnings, "")
		assert.Contains(joined, "Left 1 pack(s) with 1 dead blob(s)")
		assert.Contains(joined, "[data].loose_attachments")
		assert.Contains(joined, "msgvault unpack-attachments")
		assert.NotContains(joined, "msgvault pack-attachments")
	})
}
