// Package attachmentjobs coordinates attachment writes and scheduled pack maintenance.
package attachmentjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
)

const (
	automaticAttachmentBytes = int64(256 << 20)
	// Kit's Pack and Repack cannot stop at a checkpoint on request, so the
	// scheduled jobs are not preemptible. This limit alone returns the gate.
	automaticAttachmentMaxRuntime = time.Minute
	attachmentMaintenanceJob      = "attachment-maintenance"
	attachmentMaintenanceCron     = "17 3 * * *"
	// attachmentPackJob packs blobs that scheduled syncs left loose. A pass
	// re-reads the whole pack catalog, so it runs a few times a day rather
	// than after every sync. Bounded follow-ups drain any remaining backlog.
	attachmentPackJob  = "attachment-pack"
	attachmentPackCron = "41 */6 * * *"
)

// Maintenance coordinates daemon-owned attachment maintenance. Its
// callers already hold the daemon operation gate; these methods must not try
// to acquire it again.
type Maintenance struct {
	catalog             *packcatalog.Catalog
	maintainer          *packstore.Maintainer
	Coordinator         *packstore.Coordinator
	Blob                *attachmentstore.Store
	logger              *slog.Logger
	packCreationEnabled bool
	automaticPackBytes  int64
	verificationEntries int
	AttachmentsDir      string
	// packPending requests a loose-blob scan after ingestion, an unfinished or
	// failed pack pass, or startup.
	packPending atomic.Bool
	// verifyPending records that the indexed-blob verification window has
	// more slices to walk. It is deliberately separate from packPending: a
	// verification follow-up needs no loose-candidate scan, and conflating
	// the two made every follow-up re-enumerate every attachment row.
	verifyPending atomic.Bool
}

func New(
	s *store.Store,
	attachmentsDir string,
	logger *slog.Logger,
	packCreationEnabled bool,
) (*Maintenance, error) {
	layout, err := packstore.NewLayout(attachmentsDir, packstore.LayoutOptions{
		Staging: packstore.StagingSameDirectory,
	})
	if err != nil {
		return nil, fmt.Errorf("create attachment maintenance layout: %w", err)
	}
	coordinator := packstore.NewCoordinator()
	catalog := packcatalog.NewMaintenance(s, layout.Root())
	maintainer, err := packstore.NewMaintainer(catalog, layout, packstore.MaintainerOptions{
		Coordinator: coordinator,
	})
	if err != nil {
		return nil, fmt.Errorf("create attachment maintainer: %w", err)
	}
	return &Maintenance{
		catalog:             catalog,
		maintainer:          maintainer,
		Coordinator:         coordinator,
		Blob:                attachmentstore.Wrap(maintainer.Store()),
		logger:              logger,
		packCreationEnabled: packCreationEnabled,
		automaticPackBytes:  automaticAttachmentBytes,
		verificationEntries: 128,
		AttachmentsDir:      attachmentsDir,
	}, nil
}

func (m *Maintenance) Close() error {
	if m == nil || m.maintainer == nil {
		return nil
	}
	if err := m.maintainer.Close(); err != nil {
		return fmt.Errorf("close attachment maintainer: %w", err)
	}
	return nil
}

// Pack performs one packer pass with the requested soft raw-byte budget.
func (m *Maintenance) Pack(ctx context.Context, maxBytes int64) (packstore.PackStats, error) {
	if !m.packCreationEnabled {
		return packstore.PackStats{}, errors.New(
			"attachment pack creation is disabled by [data].loose_attachments",
		)
	}
	stats, err := m.maintainer.Pack(ctx, packstore.PackOptions{MaxBytes: maxBytes})
	if err != nil {
		return stats, fmt.Errorf("pack attachments: %w", err)
	}
	return stats, nil
}

// DeadPackSummary summarizes recorded packs that still retain dead entries
// after a repack pass.
type DeadPackSummary struct {
	EmptyPacks              int
	EmptyDeadEntries        int64
	EmptyDeadBytes          int64
	SparsePacks             int
	SparseDeadEntries       int64
	SparseDeadBytes         int64
	MajorityLivePacks       int
	MajorityLiveDeadEntries int64
	MajorityLiveDeadBytes   int64
}

// HasDeadData reports whether any recorded pack still holds dead entries or bytes.
func (s DeadPackSummary) HasDeadData() bool {
	return s.EmptyPacks > 0 || s.SparsePacks > 0 || s.MajorityLivePacks > 0
}

// immediateRepackSelection disables kit's default 24h age and 8 MiB dead-byte
// floors so explicit and post-removal repacks reclaim sparse packs immediately.
func immediateRepackSelection() packstore.RepackSelection {
	return packstore.RepackSelection{
		MinAge:        time.Nanosecond,
		MinDeadStored: 1,
	}
}

// Repack performs one physical-GC pass through the daemon's shared blob-store
// cache with the requested soft live-raw-byte budget. Explicit runs (maxBytes
// == 0) bypass the default 24-hour age and 8 MiB dead-byte thresholds so
// sparse packs are reclaimed immediately.
func (m *Maintenance) Repack(ctx context.Context, maxBytes int64) (packstore.RepackStats, error) {
	var selection packstore.RepackSelection
	if maxBytes == 0 {
		selection = immediateRepackSelection()
	}
	return m.repackWithSelection(ctx, maxBytes, selection)
}

func (m *Maintenance) repackWithSelection(
	ctx context.Context,
	maxBytes int64,
	selection packstore.RepackSelection,
) (packstore.RepackStats, error) {
	if !m.packCreationEnabled {
		return packstore.RepackStats{}, errors.New(
			"attachment pack creation is disabled by [data].loose_attachments",
		)
	}
	stats, err := m.maintainer.Repack(ctx, packstore.RepackOptions{
		MaxBytes:  maxBytes,
		Selection: selection,
	})
	if err != nil {
		return stats, fmt.Errorf("repack attachments: %w", err)
	}
	return stats, nil
}

// RemainingDeadPacks inspects the pack catalog and summarizes packs that still
// hold dead entries or dead stored bytes.
func (m *Maintenance) RemainingDeadPacks(ctx context.Context) (DeadPackSummary, error) {
	usage, err := m.catalog.ListPackUsage(ctx)
	if err != nil {
		return DeadPackSummary{}, fmt.Errorf("list remaining dead packs: %w", err)
	}
	var summary DeadPackSummary
	for _, u := range usage {
		deadEntries := u.EntryCount - u.LiveEntries
		deadBytes := u.StoredBytes - u.LiveStoredBytes
		if deadEntries <= 0 && deadBytes <= 0 {
			continue
		}
		switch {
		case u.LiveEntries == 0:
			summary.EmptyPacks++
			summary.EmptyDeadEntries += deadEntries
			summary.EmptyDeadBytes += deadBytes
		case u.EntryCount > 0 && u.LiveEntries > (u.EntryCount-1)/2:
			summary.MajorityLivePacks++
			summary.MajorityLiveDeadEntries += deadEntries
			summary.MajorityLiveDeadBytes += deadBytes
		default:
			summary.SparsePacks++
			summary.SparseDeadEntries += deadEntries
			summary.SparseDeadBytes += deadBytes
		}
	}
	return summary, nil
}

func (m *Maintenance) Unpack(ctx context.Context) (packstore.UnpackStats, error) {
	stats, err := m.maintainer.Unpack(ctx)
	if err != nil {
		return stats, fmt.Errorf("unpack attachments: %w", err)
	}
	return stats, nil
}

// runAutomaticPack performs one bounded maintenance pass and reports errors to the scheduler.
func (m *Maintenance) runAutomaticPack(ctx context.Context) error {
	if !m.packCreationEnabled {
		m.log().Debug("automatic attachment packing disabled")
		return nil
	}
	start := time.Now()
	stats, err := m.Pack(ctx, m.automaticPackBytes)
	// Each counter is a committed change a later pass need not repeat.
	// PacksQuarantined is not: a damaged pack stays in place and is counted
	// again on every pass.
	if stats.BlobsPacked > 0 || stats.PacksAdopted > 0 || stats.PacksRemoved > 0 ||
		stats.MappingsPruned > 0 || stats.RecordsDropped > 0 || stats.LooseSwept > 0 ||
		stats.LooseOrphansRemoved > 0 {
		jobctx.RecordProgress(ctx)
	}
	duration := time.Since(start)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.log().Info("automatic attachment maintenance canceled")
			return err
		}

		m.logAutomaticPackSummary("automatic attachment maintenance progress", stats, duration)
		const retry = "run `msgvault pack-attachments` to retry"
		m.log().Warn("automatic attachment maintenance failed",
			"error", err,
			"retry", retry)
		return err
	}

	m.logAutomaticPackSummary("automatic attachment maintenance complete", stats, duration)
	// Pruning a mapping whose pack is missing leaves its loose copy unpacked,
	// and a verification-only pass skipped loose enumeration. Kit counts
	// unreferenced pruning in the same field, so a deletion can also queue one
	// extra enumerating pass.
	if stats.BudgetExhausted || (packcatalog.PackVerificationSkipsLooseEnumeration(ctx) &&
		(stats.MappingsPruned > 0 || stats.RecordsDropped > 0)) {
		m.markPackPending()
	}
	return nil
}

func (m *Maintenance) logAutomaticPackSummary(message string, stats packstore.PackStats, duration time.Duration) {
	m.log().Info(message,
		"duration", duration.Round(time.Millisecond),
		"max_bytes", m.automaticPackBytes,
		"packs_sealed", stats.PacksSealed,
		"blobs_packed", stats.BlobsPacked,
		"bytes_packed", stats.BytesPacked,
		"packs_adopted", stats.PacksAdopted,
		"packs_removed", stats.PacksRemoved,
		"packs_quarantined", stats.PacksQuarantined,
		"packs_unreadable", stats.PacksUnreadable,
		"blobs_deferred_oversized", stats.BlobsDeferredOversized,
		"packs_deferred_oversized", stats.PacksDeferredOversized,
		"records_dropped", stats.RecordsDropped,
		"mappings_pruned", stats.MappingsPruned,
		"blobs_missing", stats.BlobsMissing,
		"blobs_corrupt", stats.BlobsCorrupt,
		"loose_swept", stats.LooseSwept,
		"loose_orphans_removed", stats.LooseOrphansRemoved,
		"budget_exhausted", stats.BudgetExhausted)
}

func (m *Maintenance) runAutomaticRepack(ctx context.Context, emitWarning func(string) error) error {
	_, err := m.runAutomaticRepackWithSelection(ctx, packstore.RepackSelection{}, emitWarning)
	return err
}

func (m *Maintenance) runPostRemovalRepack(ctx context.Context, emitWarning func(string) error) error {
	if !m.packCreationEnabled {
		m.log().Debug("automatic attachment repacking disabled")
		if emitWarning == nil {
			return nil
		}
		remaining, remErr := m.RemainingDeadPacks(ctx)
		if remErr != nil {
			m.log().Warn("failed to inspect remaining dead packs after removal", "error", remErr)
			return nil
		}
		if !remaining.HasDeadData() {
			return nil
		}
		packs := remaining.EmptyPacks + remaining.SparsePacks + remaining.MajorityLivePacks
		entries := remaining.EmptyDeadEntries + remaining.SparseDeadEntries + remaining.MajorityLiveDeadEntries
		bytes := remaining.EmptyDeadBytes + remaining.SparseDeadBytes + remaining.MajorityLiveDeadBytes
		notice := fmt.Sprintf(
			"Left %d pack(s) with %d dead blob(s) (%s) because [data].loose_attachments disables pack maintenance; stop the daemon and run `msgvault unpack-attachments` on the archive host to remove dead bytes from existing packs.\n",
			packs, entries, clioutput.FormatSize(bytes),
		)
		if emitErr := emitWarning(notice); emitErr != nil {
			m.log().Warn("failed to emit loose-attachments dead pack notice", "error", emitErr)
		}
		return nil
	}
	stats, err := m.runAutomaticRepackWithSelection(ctx, immediateRepackSelection(), emitWarning)
	if err != nil || emitWarning == nil {
		return err
	}
	remaining, remErr := m.RemainingDeadPacks(ctx)
	if remErr != nil {
		m.log().Warn("failed to inspect remaining dead packs after removal", "error", remErr)
		return nil
	}
	if !remaining.HasDeadData() {
		return nil
	}
	if remaining.EmptyPacks+remaining.SparsePacks > 0 {
		packs := remaining.EmptyPacks + remaining.SparsePacks
		entries := remaining.EmptyDeadEntries + remaining.SparseDeadEntries
		bytes := remaining.EmptyDeadBytes + remaining.SparseDeadBytes
		reason := "awaiting another repack pass"
		switch {
		case stats.BudgetExhausted:
			reason = "the automatic repack byte budget was reached"
		case stats.PacksDeferredOversized > 0:
			reason = "one or more packs contain an oversized blob"
		}
		notice := fmt.Sprintf(
			"Post-removal repack left %d sparse pack(s) with %d dead blob(s) (%s) because %s; run `msgvault repack-attachments` to continue reclaiming them.\n",
			packs, entries, clioutput.FormatSize(bytes), reason,
		)
		if emitErr := emitWarning(notice); emitErr != nil {
			m.log().Warn("failed to emit remaining sparse pack notice", "error", emitErr)
		}
	}
	if remaining.MajorityLivePacks > 0 {
		notice := fmt.Sprintf(
			"Left %d shared pack(s) with %d dead blob(s) (%s) because at least half of their entries are still live; stop the daemon and run `msgvault unpack-attachments` followed by `msgvault pack-attachments` to purge dead bytes from shared packs.\n",
			remaining.MajorityLivePacks, remaining.MajorityLiveDeadEntries, clioutput.FormatSize(remaining.MajorityLiveDeadBytes),
		)
		if emitErr := emitWarning(notice); emitErr != nil {
			m.log().Warn("failed to emit remaining shared pack notice", "error", emitErr)
		}
	}
	return nil
}

func (m *Maintenance) runAutomaticRepackWithSelection(
	ctx context.Context,
	selection packstore.RepackSelection,
	emitWarning func(string) error,
) (packstore.RepackStats, error) {
	if !m.packCreationEnabled {
		m.log().Debug("automatic attachment repacking disabled")
		return packstore.RepackStats{}, nil
	}
	start := time.Now()
	stats, err := m.repackWithSelection(ctx, automaticAttachmentBytes, selection)
	if stats.PacksRewritten > 0 || stats.PacksRemoved > 0 || stats.MappingsPruned > 0 {
		jobctx.RecordProgress(ctx)
	}
	duration := time.Since(start)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			m.log().Info("automatic attachment repack canceled")
			return stats, err
		}
		m.logAutomaticRepackSummary("automatic attachment repack progress", stats, duration)
		const retry = "run `msgvault repack-attachments` to retry"
		m.log().Warn("automatic attachment repack failed", "error", err, "retry", retry)
		if emitWarning != nil {
			warning := fmt.Sprintf("Automatic attachment repack failed: %v; %s.\n", err, retry)
			if emitErr := emitWarning(warning); emitErr != nil {
				m.log().Warn("failed to emit automatic attachment repack warning", "error", emitErr)
			}
		}
		return stats, err
	}
	m.logAutomaticRepackSummary("automatic attachment repack complete", stats, duration)
	return stats, nil
}

func (m *Maintenance) logAutomaticRepackSummary(message string, stats packstore.RepackStats, duration time.Duration) {
	m.log().Info(message,
		"duration", duration.Round(time.Millisecond),
		"max_bytes", automaticAttachmentBytes,
		"mappings_pruned", stats.MappingsPruned,
		"packs_selected", stats.PacksSelected,
		"packs_rewritten", stats.PacksRewritten,
		"packs_sealed", stats.PacksSealed,
		"packs_removed", stats.PacksRemoved,
		"packs_deferred_oversized", stats.PacksDeferredOversized,
		"blobs_repacked", stats.BlobsRepacked,
		"bytes_repacked", stats.BytesRepacked,
		"budget_exhausted", stats.BudgetExhausted)
}

// runScheduledPack bounds existing-blob verification as well as new pack bytes.
// enumerateLoose reports whether this pass should look for loose blobs to
// pack. A pass that only advances the verification window passes false, which
// skips a scan of every attachment row for candidates it cannot find.
func (m *Maintenance) runScheduledPack(ctx context.Context, enumerateLoose bool) error {
	if !m.packCreationEnabled {
		return nil
	}
	packCtx, pass, err := m.catalog.BeginPackVerification(ctx, m.verificationEntries, 32<<20)
	if err != nil {
		return err
	}
	if !enumerateLoose {
		pass.SkipLooseEnumeration()
	}
	if err := m.runAutomaticPack(packCtx); err != nil {
		return err
	}
	more, err := m.catalog.FinishPackVerification(ctx, pass)
	if err != nil {
		return err
	}
	if more {
		// A completed verification cycle restarts on the next request. Only an
		// unfinished window provides a resume point for a budgeted follow-up.
		jobctx.RecordProgress(ctx)
		m.verifyPending.Store(true)
	}
	return nil
}

// daily runs the two bounded phases in order. A failed pack phase stops the
// job so the scheduler records the failure instead of obscuring it with a
// second maintenance result.
func (m *Maintenance) daily(ctx context.Context) error {
	// Look for loose blobs when a sync queued a pass or nothing is queued.
	// A pass queued only to continue verification skips loose enumeration.
	loose := m.packPending.Swap(false)
	verify := m.verifyPending.Swap(false)
	enumerateLoose := loose || !verify
	if err := m.runScheduledPack(ctx, enumerateLoose); err != nil {
		m.markPackPending()
		return err
	}
	if m.packPending.Load() || m.verifyPending.Load() {
		return scheduler.ErrReschedule
	}
	return m.runAutomaticRepack(ctx, nil)
}

// PackPending reports whether a loose-blob scan is queued.
func (m *Maintenance) PackPending() bool { return m.packPending.Load() }

// VerificationPending reports whether a verification window has more slices.
func (m *Maintenance) VerificationPending() bool { return m.verifyPending.Load() }

// markPackPending records that loose blobs await the next pack pass.
func (m *Maintenance) markPackPending() {
	if m != nil {
		m.packPending.Store(true)
	}
}

// RunPendingPack runs one automatic pack pass when ingestion, startup, or an
// unfinished pack or verification pass queued it. A failed pass leaves the request pending;
// an exhausted byte budget queues another pass behind waiting work.
func (m *Maintenance) RunPendingPack(ctx context.Context) error {
	if m == nil {
		return nil
	}
	loose := m.packPending.Swap(false)
	verify := m.verifyPending.Swap(false)
	if !loose && !verify {
		return nil
	}
	if err := m.runScheduledPack(ctx, loose); err != nil {
		m.packPending.Store(true)
		return err
	}
	if m.packPending.Load() || m.verifyPending.Load() {
		return scheduler.ErrReschedule
	}
	return nil
}

// looseBlobWrites reports the in-process count of loose blobs created under
// this maintenance's attachments directory.
func (m *Maintenance) looseBlobWrites() int64 {
	if m == nil || m.AttachmentsDir == "" {
		return 0
	}
	return export.LooseBlobWrites(m.AttachmentsDir)
}

func (m *Maintenance) log() *slog.Logger {
	if m != nil && m.logger != nil {
		return m.logger
	}
	return slog.Default()
}

// Ingest defers packing even when an import partially fails.
func Ingest(
	ctx context.Context,
	maintenance *Maintenance,
	ingest func(context.Context) error,
) error {
	err := WithMutation(ctx, maintenance, ingest)
	maintenance.markPackPending()
	return err
}

// Remove runs bounded physical GC after a committed removal, including when
// post-commit follow-up work returns an error implementing RemovalCommitted.
// Repack and warning-stream failures never replace the committed removal result.
func Remove(
	ctx context.Context,
	maintenance *Maintenance,
	remove func(context.Context) error,
	emitWarning func(string) error,
) error {
	err := WithMutation(ctx, maintenance, remove)
	var postCommit interface{ RemovalCommitted() bool }
	if err != nil && (!errors.As(err, &postCommit) || !postCommit.RemovalCommitted()) {
		return err
	}
	if maintenance != nil {
		_ = maintenance.runPostRemovalRepack(ctx, emitWarning)
	}
	return err
}

// WithMutation runs an operation that writes attachments. The daemon recovers a
// panicking request and keeps running, so a panic must release the lease too.
func WithMutation(
	ctx context.Context,
	maintenance *Maintenance,
	run func(context.Context) error,
) (err error) {
	if maintenance == nil || maintenance.Coordinator == nil {
		return run(ctx)
	}
	lease, err := maintenance.Coordinator.AcquireMutation(ctx)
	if err != nil {
		return fmt.Errorf("acquire attachment mutation lease: %w", err)
	}
	defer func() {
		// Keep a bare deferral unchanged when release succeeds; the scheduler compares it directly.
		if releaseErr := lease.Release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	return run(ctx)
}

// RunScheduledSource distinguishes attachment-producing provider/SyncTech
// sources from calendar-only sources while preserving one shared wrapper.
// Packing never runs inline: a pack pass re-reads the whole pack catalog and
// excludes every ingest while it runs, so a scheduled sync only records that
// it wrote new loose blobs and the attachment-pack job packs them later.
func RunScheduledSource(
	ctx context.Context,
	maintenance *Maintenance,
	attachmentProducing bool,
	run func(context.Context) error,
) error {
	if !attachmentProducing {
		return run(ctx)
	}
	before := maintenance.looseBlobWrites()
	err := WithMutation(ctx, maintenance, run)
	if maintenance != nil && maintenance.looseBlobWrites() != before {
		maintenance.markPackPending()
	}
	return err
}

func RegisterDaily(sched *scheduler.Scheduler, maintenance *Maintenance) error {
	return sched.AddJob(scheduler.Job{
		Name:       attachmentMaintenanceJob,
		MaxRuntime: automaticAttachmentMaxRuntime,
		Schedule:   attachmentMaintenanceCron,
		Run: func(ctx context.Context) error {
			return maintenance.daily(ctx)
		},
	})
}

func RegisterPack(sched *scheduler.Scheduler, maintenance *Maintenance) error {
	// Recheck the catalog on the first tick after startup. In-memory write
	// counts cannot tell us what a previous daemon left loose.
	maintenance.markPackPending()
	return sched.AddJob(scheduler.Job{
		Name:       attachmentPackJob,
		MaxRuntime: automaticAttachmentMaxRuntime,
		Schedule:   attachmentPackCron,
		Run:        maintenance.RunPendingPack,
	})
}
