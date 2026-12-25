package cmd

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

const dateRepairSampleLimit = 10

var repairDatesApply bool

var repairDatesCmd = &cobra.Command{
	Use:   "repair-dates",
	Short: "Repair missing or implausible email sent dates",
	Long: `Scan email messages whose stored sent_at is missing, before 1990, or
more than 30 days in the future. For each candidate, resolve a canonical sent
time from the Date header, the oldest plausible Received timestamp, or stored
source metadata. Outlook PST messages imported by v0.28.0 or earlier have an
internal_date thousands of years in the future. They get their real date back,
even when their sent_at is right. The archived raw message does not change,
so its Date header can still show the wrong year.

The default is a read-only report. Pass --apply to update the archive, write an
audit ledger under the data directory, and rebuild the analytics cache for
SQLite archives. Original source files and remote servers are never modified.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runRepairDatesLocal(cmd, repairDatesApply, time.Now().UTC())
	},
}

type plannedDateRepair struct {
	store.MessageDateRepair

	source          mime.DateSource
	oldSentAt       sql.NullTime
	oldInternalDate sql.NullTime
}

// dateSourceUnchanged marks a message whose sent_at was already right.
const dateSourceUnchanged mime.DateSource = "unchanged"

// unresolvedDateReason categorizes why a candidate could not be resolved to
// a plausible sent time, so operators can see what signal is missing instead
// of just a bare count.
type unresolvedDateReason string

const (
	unresolvedDateHeaderUnusable unresolvedDateReason = "date-header-unusable"
	unresolvedReceivedUnusable   unresolvedDateReason = "received-headers-unusable"
	unresolvedNoDateSignal       unresolvedDateReason = "no-date-signal"
)

type unresolvedDateCandidate struct {
	id     int64
	reason unresolvedDateReason
}

type dateRepairPlan struct {
	candidateCount  int
	repairs         []plannedDateRepair
	rawMIMEFailures int
	unresolved      []unresolvedDateCandidate
}

func runRepairDatesLocal(
	cmd *cobra.Command,
	apply bool,
	now time.Time,
) (runErr error) {
	ctx := cmd.Context()
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	st, cleanup, err := openWritableStoreAndInitForInvocation(ctx, state)
	if err != nil {
		return err
	}
	defer cleanup()

	plan, err := scanAndPlanDateRepairs(ctx, st, now)
	if err != nil {
		return err
	}
	printDateRepairPlan(cmd, plan)

	if !apply {
		if _, err := fmt.Fprintln(
			cmd.OutOrStdout(),
			"\nDry run: no rows were modified. Re-run with --apply to write repairs.",
		); err != nil {
			return fmt.Errorf("write date repair dry-run summary: %w", err)
		}
		return nil
	}
	if len(plan.repairs) == 0 {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Nothing to repair."); err != nil {
			return fmt.Errorf("write empty date repair summary: %w", err)
		}
		return nil
	}

	lowerBound, upperBound := mime.PlausibleDateBounds(now)
	ledgerPath, err := availableDateRepairLedgerPath(cfg.Data.DataDir, now)
	if err != nil {
		return err
	}
	ledger := newDateRepairLedger(plan, now)
	if err := writeDateRepairLedger(ledgerPath, ledger); err != nil {
		return fmt.Errorf("write date repair ledger: %w", err)
	}

	usesAnalyticsCache := dateRepairUsesAnalyticsCache(cfg.DatabaseDSN())
	unlockCache := func() error { return nil }
	if usesAnalyticsCache {
		releaseCacheLocks, err := cachebuild.LockCacheAndInvalidateSyncState(st, cfg.AnalyticsDir())
		if err != nil {
			return fmt.Errorf("protect analytics cache for date repair: %w", err)
		}
		released := false
		unlockCache = func() error {
			if released {
				return nil
			}
			released = true
			return cachebuild.WrapError(releaseCacheLocks(), "release analytics cache lock")
		}
		defer func() {
			runErr = errors.Join(runErr, unlockCache())
		}()
	}

	if err := applyPlannedDateRepairs(
		ctx,
		st,
		plan,
		lowerBound,
		upperBound,
		ledgerPath,
		ledger,
	); err != nil {
		return err
	}

	appliedAt := time.Now().UTC()
	ledger.AppliedAt = &appliedAt
	if err := st.MarkAllContactStateDirtyContext(ctx); err != nil {
		ledger.Status = "applied-invalidation-failed"
		ledger.Error = err.Error()
		if ledgerErr := writeDateRepairLedger(ledgerPath, ledger); ledgerErr != nil {
			err = errors.Join(
				err,
				fmt.Errorf("record contact-state invalidation failure in audit ledger: %w",
					ledgerErr),
			)
		}
		return dateRepairContactInvalidationError(err)
	}

	ledger.Status = "applied"
	if err := writeDateRepairLedger(ledgerPath, ledger); err != nil {
		return dateRepairPostApplyRecoveryError(
			"audit ledger finalization failed",
			err,
		)
	}

	cacheRebuilt := false
	if usesAnalyticsCache {
		if _, err := cachebuild.BuildLocked(
			ctx,
			cfg.DatabaseDSN(),
			cfg.AnalyticsDir(),
			true,
			false,
			cachebuild.AnalyticsBuilderOverrides(cfg.Analytics),
		); err != nil {
			ledger.Status = "applied-cache-failed"
			ledger.Error = err.Error()
			_ = writeDateRepairLedger(ledgerPath, ledger)
			return dateRepairCacheRefreshError(err)
		}
		cacheRebuilt = true
	}

	ledger.Status = "complete"
	ledger.CacheRebuilt = cacheRebuilt
	completedAt := time.Now().UTC()
	ledger.CompletedAt = &completedAt
	if err := writeDateRepairLedger(ledgerPath, ledger); err != nil {
		return fmt.Errorf(
			"date repairs and cache refresh completed, but audit ledger finalization failed: %w",
			err,
		)
	}

	cacheSummary := "Analytics cache not used for PostgreSQL."
	if cacheRebuilt {
		cacheSummary = "Analytics cache rebuilt."
	}
	if _, err = fmt.Fprintf(
		cmd.OutOrStdout(),
		"Repaired %d message(s).\nRepair ledger: %s\n%s\n",
		len(plan.repairs),
		ledgerPath,
		cacheSummary,
	); err != nil {
		return fmt.Errorf("write completed date repair summary: %w", err)
	}
	return nil
}

func dateRepairUsesAnalyticsCache(dsn string) bool {
	return !store.IsPostgresURL(dsn)
}

func applyPlannedDateRepairs(
	ctx context.Context,
	st *store.Store,
	plan *dateRepairPlan,
	lowerBound, upperBound time.Time,
	ledgerPath string,
	ledger *dateRepairLedger,
) error {
	updates := make([]store.MessageDateRepair, len(plan.repairs))
	for i := range plan.repairs {
		updates[i] = plan.repairs[i].MessageDateRepair
	}
	if err := st.ApplyMessageDateRepairs(
		ctx,
		updates,
		lowerBound,
		upperBound,
	); err != nil {
		ledger.Status = "failed"
		ledger.Error = err.Error()
		if ledgerErr := writeDateRepairLedger(ledgerPath, ledger); ledgerErr != nil {
			return errors.Join(
				err,
				fmt.Errorf("record failed date repair in audit ledger: %w", ledgerErr),
			)
		}
		return err
	}
	return nil
}

func dateRepairCacheRefreshError(err error) error {
	return dateRepairPostApplyRecoveryError("analytics cache refresh failed", err)
}

func dateRepairContactInvalidationError(err error) error {
	return fmt.Errorf(
		"date repairs applied, but contact state invalidation failed; "+
			"keep the repair ledger and run a full activity/contact-state rebuild "+
			"before relying on contact dates: %w",
		err,
	)
}

func dateRepairPostApplyRecoveryError(problem string, err error) error {
	return fmt.Errorf(
		"date repairs applied, but %s; "+
			"run `msgvault build-cache --full-rebuild` to retry: %w",
		problem,
		err,
	)
}

func scanAndPlanDateRepairs(
	ctx context.Context,
	st *store.Store,
	now time.Time,
) (*dateRepairPlan, error) {
	lowerBound, upperBound := mime.PlausibleDateBounds(now)
	candidates, err := st.ListMessageDateRepairCandidates(
		ctx,
		lowerBound,
		upperBound,
	)
	if err != nil {
		return nil, err
	}

	plan := &dateRepairPlan{candidateCount: len(candidates)}
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var fallback time.Time
		var newInternalDate sql.NullTime
		if candidate.InternalDate.Valid {
			fallback = candidate.InternalDate.Time
			if strings.HasPrefix(candidate.SourceMessageID, "pst-") && !mime.IsPlausibleDate(fallback, now) {
				if recovered := undoPstDateConversion(fallback); mime.IsPlausibleDate(recovered, now) {
					fallback = recovered
					newInternalDate = sql.NullTime{Time: recovered, Valid: true}
				}
			}
		}
		if candidate.SentAt.Valid && mime.IsPlausibleDate(candidate.SentAt.Time, now) {
			if !newInternalDate.Valid {
				plan.candidateCount--
				continue
			}
			plan.repairs = append(plan.repairs, plannedDateRepair{
				ID:                     candidate.ID,
				SentAt:                 candidate.SentAt.Time,
				InternalDate:           newInternalDate,
				ExpectedLastModifiedAt: candidate.LastModifiedAt,
				source:                 dateSourceUnchanged,
				oldSentAt:              candidate.SentAt,
				oldInternalDate:        candidate.InternalDate,
			})
			continue
		}
		parsed := &mime.Message{}
		raw, rawErr := st.GetMessageRawContext(ctx, candidate.ID)
		if rawErr != nil {
			plan.rawMIMEFailures++
		} else {
			var parseErr error
			parsed, parseErr = mime.Parse(raw)
			if parseErr != nil {
				plan.rawMIMEFailures++
				parsed = &mime.Message{}
			}
		}

		resolved, source := mime.ResolveMessageDate(
			parsed.Date,
			parsed.ReceivedDates,
			fallback,
			now,
		)
		if resolved.IsZero() {
			plan.unresolved = append(plan.unresolved, unresolvedDateCandidate{
				id:     candidate.ID,
				reason: classifyUnresolvedDate(parsed),
			})
			continue
		}
		plan.repairs = append(plan.repairs, plannedDateRepair{
			ID:                     candidate.ID,
			SentAt:                 resolved,
			InternalDate:           newInternalDate,
			ExpectedLastModifiedAt: candidate.LastModifiedAt,
			source:                 source,
			oldSentAt:              candidate.SentAt,
			oldInternalDate:        candidate.InternalDate,
		})
	}
	return plan, nil
}

// undoPstDateConversion recovers the real time from a date stored by a PST
// import in v0.28.0 or earlier, which read Unix nanoseconds as a Windows
// FILETIME: 100-nanosecond ticks since 1601-01-01 UTC. That made every real
// second since 1970 count as 100 seconds since 1601.
func undoPstDateConversion(stored time.Time) time.Time {
	const epochDiff int64 = 11644473600 // seconds from 1601-01-01 to 1970-01-01
	return time.Unix(0, (stored.Unix()+epochDiff)*10_000_000+int64(stored.Nanosecond())/100).UTC()
}

// unresolvedDateReasonOrder fixes the print order to match the precedence
// ResolveMessageDate checks signals in: header, then received, then neither.
var unresolvedDateReasonOrder = []unresolvedDateReason{
	unresolvedDateHeaderUnusable,
	unresolvedReceivedUnusable,
	unresolvedNoDateSignal,
}

var unresolvedDateReasonLabel = map[unresolvedDateReason]string{
	unresolvedDateHeaderUnusable: "Date header present but not a plausible date",
	unresolvedReceivedUnusable:   "Received headers present but none plausible",
	unresolvedNoDateSignal:       "no Date header, no Received headers",
}

// printUnresolvedDateSamples groups unresolved candidates by reason and
// prints a capped sample of message IDs per group, so operators can look up
// exactly which messages are still corrupt instead of only a bare count.
func printUnresolvedDateSamples(out io.Writer, unresolved []unresolvedDateCandidate) {
	byReason := make(map[unresolvedDateReason][]int64, len(unresolvedDateReasonOrder))
	for _, u := range unresolved {
		byReason[u.reason] = append(byReason[u.reason], u.id)
	}
	for _, reason := range unresolvedDateReasonOrder {
		ids := byReason[reason]
		if len(ids) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(out, "  %s: %d (%s)\n", reason, len(ids), unresolvedDateReasonLabel[reason])
		for i, id := range ids {
			if i >= dateRepairSampleLimit {
				_, _ = fmt.Fprintf(out, "    ... and %d more\n", len(ids)-dateRepairSampleLimit)
				break
			}
			_, _ = fmt.Fprintf(out, "    message %d\n", id)
		}
	}
}

// classifyUnresolvedDate explains why ResolveMessageDate produced no
// plausible time, in the same header/received/fallback order it checks.
func classifyUnresolvedDate(parsed *mime.Message) unresolvedDateReason {
	if parsed.RawDateHeader != "" {
		return unresolvedDateHeaderUnusable
	}
	if len(parsed.ReceivedDates) > 0 {
		return unresolvedReceivedUnusable
	}
	return unresolvedNoDateSignal
}

func printDateRepairPlan(cmd *cobra.Command, plan *dateRepairPlan) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(
		out,
		"Found %d message(s) with missing or implausible dates.\n",
		plan.candidateCount,
	)
	_, _ = fmt.Fprintf(out, "Repairable: %d\n", len(plan.repairs))
	if plan.rawMIMEFailures > 0 {
		_, _ = fmt.Fprintf(
			out,
			"Candidates lacking usable raw MIME: %d "+
				"(source metadata may still resolve them)\n",
			plan.rawMIMEFailures,
		)
	}
	if len(plan.unresolved) > 0 {
		_, _ = fmt.Fprintf(out, "No plausible replacement: %d\n", len(plan.unresolved))
		printUnresolvedDateSamples(out, plan.unresolved)
	}
	for i, repair := range plan.repairs {
		if i >= dateRepairSampleLimit {
			_, _ = fmt.Fprintf(
				out,
				"... and %d more\n",
				len(plan.repairs)-dateRepairSampleLimit,
			)
			break
		}
		old := "missing"
		if repair.oldSentAt.Valid {
			old = repair.oldSentAt.Time.UTC().Format(time.RFC3339)
		}
		if repair.source == dateSourceUnchanged {
			_, _ = fmt.Fprintf(out, "  message %d: sent_at unchanged\n", repair.ID)
		} else {
			_, _ = fmt.Fprintf(
				out,
				"  message %d: %s -> %s (%s)\n",
				repair.ID,
				old,
				repair.SentAt.UTC().Format(time.RFC3339),
				repair.source,
			)
		}
		if repair.InternalDate.Valid {
			_, _ = fmt.Fprintf(
				out,
				"    internal_date: %s -> %s\n",
				repair.oldInternalDate.Time.UTC().Format(time.RFC3339),
				repair.InternalDate.Time.Format(time.RFC3339),
			)
		}
	}
}

type dateRepairLedger struct {
	Version      int                     `json:"version"`
	Kind         string                  `json:"kind"`
	Status       string                  `json:"status"`
	StartedAt    time.Time               `json:"started_at"`
	AppliedAt    *time.Time              `json:"applied_at,omitempty"`
	CompletedAt  *time.Time              `json:"completed_at,omitempty"`
	CacheRebuilt bool                    `json:"cache_rebuilt"`
	Error        string                  `json:"error,omitempty"`
	Repairs      []dateRepairLedgerEntry `json:"repairs"`
}

type dateRepairLedgerEntry struct {
	MessageID       int64           `json:"message_id"`
	OldSentAt       *time.Time      `json:"old_sent_at"`
	NewSentAt       time.Time       `json:"new_sent_at"`
	Source          mime.DateSource `json:"source"`
	OldInternalDate *time.Time      `json:"old_internal_date,omitempty"`
	NewInternalDate *time.Time      `json:"new_internal_date,omitempty"`
}

func newDateRepairLedger(
	plan *dateRepairPlan,
	now time.Time,
) *dateRepairLedger {
	entries := make([]dateRepairLedgerEntry, len(plan.repairs))
	for i, repair := range plan.repairs {
		var oldSentAt *time.Time
		if repair.oldSentAt.Valid {
			old := repair.oldSentAt.Time.UTC()
			oldSentAt = &old
		}
		entries[i] = dateRepairLedgerEntry{
			MessageID: repair.ID,
			OldSentAt: oldSentAt,
			NewSentAt: repair.SentAt.UTC(),
			Source:    repair.source,
		}
		if repair.InternalDate.Valid {
			old := repair.oldInternalDate.Time.UTC()
			entries[i].OldInternalDate = &old
			entries[i].NewInternalDate = &repair.InternalDate.Time
		}
	}
	return &dateRepairLedger{
		Version:   1,
		Kind:      "message-date-repair",
		Status:    "applying",
		StartedAt: now.UTC(),
		Repairs:   entries,
	}
}

func availableDateRepairLedgerPath(dataDir string, now time.Time) (string, error) {
	dir := filepath.Join(dataDir, "repairs")
	stem := "dates-" + now.UTC().Format("20060102T150405.000000000Z")
	for suffix := 0; ; suffix++ {
		filename := stem + ".json"
		if suffix > 0 {
			filename = fmt.Sprintf("%s-%d.json", stem, suffix)
		}
		path := filepath.Join(dir, filename)
		_, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return path, nil
		case err != nil:
			return "", fmt.Errorf("check date repair ledger path: %w", err)
		}
	}
}

func writeDateRepairLedger(path string, ledger *dateRepairLedger) error {
	if ledger == nil {
		return errors.New("nil date repair ledger")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create repairs directory: %w", err)
	}
	file, err := atomicfile.Create(path)
	if err != nil {
		return fmt.Errorf("create temporary ledger: %w", err)
	}
	defer func() { _ = file.Abort() }()
	encoder := jsontext.NewEncoder(file, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))

	if err := json.MarshalEncode(encoder, ledger, json.Deterministic(true)); err != nil {
		return fmt.Errorf("encode ledger: %w", err)
	}
	if err := file.Commit(); err != nil {
		return fmt.Errorf("publish ledger: %w", err)
	}
	return nil
}

func init() {
	repairDatesCmd.Flags().BoolVar(
		&repairDatesApply,
		"apply",
		false,
		"write repaired dates to the archive",
	)
	rootCmd.AddCommand(repairDatesCmd)
}
