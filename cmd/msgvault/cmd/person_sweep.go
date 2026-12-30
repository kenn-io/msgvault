package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/profilecmd"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const maxPersonSweepHistoryLimit = 200

// Run refusals that happen before any sweep work. MCP maps their diagnostics to
// definite refusal codes, so their wording lives here once.
var (
	errPersonSweepDisabled        = errors.New("people sweep is disabled")
	errPersonSweepProviderChanged = errors.New("people sweep provider fingerprint changed")
)

const (
	personSweepLimitDiagnostic     = "--limit must be between 1 and "
	personSweepUntrackedDiagnostic = "person %d is not tracked"
)

type personSweepRunner interface {
	Run(ctx context.Context, request peoplesweep.RunRequest) (peoplesweep.RunResult, error)
}

type personSweepCommandStore interface {
	GetPersonTrackingContext(ctx context.Context, personID int64) (*store.PersonTracking, error)
	ListPersonSweepRuns(ctx context.Context, filter peoplesweep.RunFilter) ([]peoplesweep.RunSummary, error)
	ListPersonSweepAttempts(ctx context.Context, filter peoplesweep.AttemptFilter) ([]peoplesweep.AttemptSummary, error)
	GetPersonSweepAttemptChangesContext(ctx context.Context, attemptID string) (*peoplesweep.AttemptChanges, error)
	PersonSweepOperationalStatus(ctx context.Context) (peoplesweep.OperationalStatus, error)
	BuildPersonFactCatalogContext(ctx context.Context, includeSensitive bool) (personfacts.Catalog, error)
}

type personSweepCommandDeps struct {
	bind               func(context.Context) personSweepCommandDeps
	config             func() peoplesweep.Config
	openStore          func() (personSweepCommandStore, func(), error)
	newRunner          func(peoplesweep.Config, personSweepCommandStore) (personSweepRunner, error)
	isDaemonSubprocess func() bool
	lookupEnv          peoplesweep.CredentialLookup
	proxy              func(*cobra.Command, []string, map[string]string) error
}

type personSweepRunOutput = mcpserver.SweepRun
type personSweepUsageOutput = mcpserver.SweepUsage
type personSweepStatusOutput = mcpserver.SweepStatus
type personSweepHistoryRunOutput = mcpserver.SweepHistoryRun
type personSweepHistoryAttemptOutput = mcpserver.SweepHistoryAttempt
type personSweepHistoryOutput = mcpserver.SweepHistory

func defaultPersonSweepCommandDeps() personSweepCommandDeps {
	return personSweepCommandDeps{
		bind: func(ctx context.Context) personSweepCommandDeps {
			deps := defaultPersonSweepCommandDeps()
			state := invocationFromContext(ctx)
			var currentCfg *config.Config
			if state != nil && state.cfg != nil {
				currentCfg = state.cfg
			}
			deps.config = func() peoplesweep.Config {
				if currentCfg == nil {
					return peoplesweep.Config{}
				}
				return currentCfg.People.Sweep
			}
			deps.newRunner = func(sweepConfig peoplesweep.Config, commandStore personSweepCommandStore) (personSweepRunner, error) {
				if currentCfg == nil {
					return nil, errors.New("configuration is unavailable")
				}
				st, ok := commandStore.(*store.Store)
				if !ok {
					return nil, errors.New("people sweep production store is unavailable")
				}
				productionConfig := *currentCfg
				productionConfig.People.Sweep = sweepConfig
				return newProductionPersonSweepWorker(&productionConfig, st)
			}
			deps.openStore = func() (personSweepCommandStore, func(), error) {
				return openWritableStoreAndInitForInvocation(ctx, state)
			}
			return deps
		},
		config: func() peoplesweep.Config { return peoplesweep.Config{} },
		openStore: func() (personSweepCommandStore, func(), error) {
			return nil, nil, errors.New("configuration is unavailable")
		},
		newRunner: func(config peoplesweep.Config, commandStore personSweepCommandStore) (personSweepRunner, error) {
			if _, ok := commandStore.(*store.Store); !ok {
				return nil, errors.New("people sweep production store is unavailable")
			}
			return nil, errors.New("configuration is unavailable")
		},
		isDaemonSubprocess: isDaemonCLISubprocess,
		lookupEnv:          os.LookupEnv,
		proxy: func(command *cobra.Command, args []string, env map[string]string) error {
			if len(env) == 0 {
				return runDaemonCLICommandHTTPFromCobra(command, args)
			}
			return runDaemonCLICommandHTTPFromCobraWithEnv(command, args, env)
		},
	}
}

func newPersonSweepCommand(deps personSweepCommandDeps) *cobra.Command {
	command := &cobra.Command{Use: "sweep", Short: "Run and inspect incremental person maintenance"}
	command.AddCommand(newPersonSweepRunCommand(deps), newPersonSweepStatusCommand(deps),
		newPersonSweepHistoryCommand(deps), newPersonSweepShowCommand(deps))
	return command
}

func personSweepDepsForContext(ctx context.Context, deps personSweepCommandDeps) personSweepCommandDeps {
	if invocationFromContext(ctx) == nil || deps.bind == nil {
		return deps
	}
	return deps.bind(ctx)
}

// forwardPersonSweep sends a command to the daemon unless this process is
// already the daemon's.
func forwardPersonSweep(deps personSweepCommandDeps) func(*cobra.Command, []string) (bool, error) {
	return func(command *cobra.Command, args []string) (bool, error) {
		deps := personSweepDepsForContext(command.Context(), deps)
		if deps.isDaemonSubprocess() {
			return false, nil
		}
		return true, deps.proxy(command, args, nil)
	}
}

func newPersonSweepRunCommand(deps personSweepCommandDeps) *cobra.Command {
	var personID int64
	var backstop bool
	var limit int
	var ifFingerprint string
	command := &cobra.Command{
		Use: "run", Short: "Run bounded person maintenance", Args: cobra.NoArgs,
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (personSweepRunOutput, error) {
		deps := personSweepDepsForContext(command.Context(), deps)
		config := deps.config()
		personSet := command.Flags().Changed("person")
		if !config.Enabled {
			return personSweepRunOutput{}, errPersonSweepDisabled
		}
		if command.Flags().Changed(personProviderIfFingerprintFlag) {
			profile, err := config.Profile()
			if err != nil {
				return personSweepRunOutput{}, err
			}
			if profile.Fingerprint != ifFingerprint {
				return personSweepRunOutput{}, errPersonSweepProviderChanged
			}
		}
		resolvedLimit := limit
		if !command.Flags().Changed("limit") && resolvedLimit > config.WorkBatchSize {
			resolvedLimit = config.WorkBatchSize
		}
		if resolvedLimit < 1 || resolvedLimit > config.WorkBatchSize {
			return personSweepRunOutput{}, fmt.Errorf("%s%d", personSweepLimitDiagnostic, config.WorkBatchSize)
		}
		commandStore, cleanup, err := deps.openStore()
		if err != nil {
			return personSweepRunOutput{}, err
		}
		defer cleanup()
		if personSet {
			tracking, trackingErr := commandStore.GetPersonTrackingContext(command.Context(), personID)
			if trackingErr != nil {
				return personSweepRunOutput{}, trackingErr
			}
			if !tracking.Tracked {
				return personSweepRunOutput{}, fmt.Errorf(personSweepUntrackedDiagnostic, personID)
			}
		}
		runner, err := deps.newRunner(config, commandStore)
		if err != nil {
			return personSweepRunOutput{}, err
		}
		mode := peoplesweep.RunIncremental
		if backstop {
			mode = peoplesweep.RunBackstop
		}
		result, err := runner.Run(command.Context(), peoplesweep.RunRequest{
			Kind: peoplesweep.RunManual, Mode: mode, PersonID: personID, Limit: resolvedLimit,
		})
		if err != nil {
			return personSweepRunOutput{}, err
		}
		return personSweepRunOutput{
			RunID: result.RunID, PeopleAttempted: result.PeopleAttempted,
			PeopleSucceeded: result.PeopleSucceeded, ProjectedWrites: result.ProjectedWrites,
			Usage: personSweepUsage(result.Usage),
		}, nil
	}, clioutput.WriteCompactJSON, writePersonSweepRun)
	command.Flags().Lookup(flagJSON).Usage = structuredJSONUsage
	clioutput.RunFirst(command, func(command *cobra.Command, args []string) (bool, error) {
		deps := personSweepDepsForContext(command.Context(), deps)
		if command.Flags().Changed("person") && personID <= 0 {
			return false, usageErr(command, errors.New("person ID must be a positive integer"))
		}
		if deps.isDaemonSubprocess() {
			return false, nil
		}
		return true, deps.proxy(command, args, personSweepForwardEnv(deps.config(), deps.lookupEnv))
	})
	command.Flags().Int64Var(&personID, "person", 0, "Run only the tracked durable person ID")
	command.Flags().BoolVar(&backstop, "backstop", false, "Force the bounded backstop path")
	command.Flags().IntVar(&limit, "limit", 25, "Maximum people to process")
	command.Flags().StringVar(&ifFingerprint, personProviderIfFingerprintFlag, "",
		"Refuse to run unless the configured provider has this fingerprint (from sweep status)")
	return command
}

func newPersonSweepStatusCommand(deps personSweepCommandDeps) *cobra.Command {
	command := &cobra.Command{
		Use: statusValue, Short: "Show redacted person maintenance state", Args: cobra.NoArgs,
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (personSweepStatusOutput, error) {
		deps := personSweepDepsForContext(command.Context(), deps)
		config := deps.config()
		commandStore, cleanup, err := deps.openStore()
		if err != nil {
			return personSweepStatusOutput{}, err
		}
		defer cleanup()
		state, err := commandStore.PersonSweepOperationalStatus(command.Context())
		if err != nil {
			return personSweepStatusOutput{}, err
		}
		output := personSweepStatusOutput{
			Enabled: config.Enabled, Schedule: config.Schedule, DirtyCount: state.DirtyCount,
			LeasedCount: state.LeasedCount, RetryCount: state.RetryCount,
			OldestDirtyAt: state.OldestDirtyAt, JournalHighWater: state.JournalHighWater,
			CursorHighWater: state.CursorHighWater, LastFailure: string(state.LastFailure),
		}
		if config.Enabled {
			profile, profileErr := config.Profile()
			if profileErr != nil {
				return personSweepStatusOutput{}, profileErr
			}
			catalog, catalogErr := commandStore.BuildPersonFactCatalogContext(command.Context(), profile.AllowSensitive)
			if catalogErr != nil {
				return personSweepStatusOutput{}, catalogErr
			}
			output.ProgramFingerprint = peoplesweep.ProgramFingerprint()
			output.CatalogFingerprint = catalog.Fingerprint
			output.ProviderFingerprint = profile.Fingerprint
			output.Provider, _, _ = config.ActiveProviderConfig()
			output.WorkBatchSize = config.WorkBatchSize
		}
		return output, nil
	}, clioutput.WriteCompactJSON, writePersonSweepStatus)
	command.Flags().Lookup(flagJSON).Usage = structuredJSONUsage
	clioutput.RunFirst(command, forwardPersonSweep(deps))
	return command
}

func newPersonSweepHistoryCommand(deps personSweepCommandDeps) *cobra.Command {
	var personID int64
	var limit int
	command := &cobra.Command{
		Use: "history", Short: "Show redacted person maintenance history", Args: cobra.NoArgs,
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (personSweepTimeline, error) {
		deps := personSweepDepsForContext(command.Context(), deps)
		if limit < 1 || limit > maxPersonSweepHistoryLimit {
			return personSweepTimeline{}, fmt.Errorf("--limit must be between 1 and %d", maxPersonSweepHistoryLimit)
		}
		commandStore, cleanup, err := deps.openStore()
		if err != nil {
			return personSweepTimeline{}, err
		}
		defer cleanup()
		runs, err := commandStore.ListPersonSweepRuns(command.Context(), peoplesweep.RunFilter{PersonID: personID, Limit: limit})
		if err != nil {
			return personSweepTimeline{}, err
		}
		attempts, err := commandStore.ListPersonSweepAttempts(command.Context(), peoplesweep.AttemptFilter{PersonID: personID, Limit: limit})
		if err != nil {
			return personSweepTimeline{}, err
		}
		return personSweepTimeline{runs: runs, attempts: attempts}, nil
	}, writePersonSweepTimelineJSON, writePersonSweepTimeline)
	command.Flags().Lookup(flagJSON).Usage = structuredJSONUsage
	clioutput.RunFirst(command, forwardPersonSweep(deps))
	command.Flags().Int64Var(&personID, "person", 0, "Filter by durable person ID")
	command.Flags().IntVar(&limit, "limit", 20, "Maximum runs and attempts")
	return command
}

func personSweepForwardEnv(
	config peoplesweep.Config, lookup peoplesweep.CredentialLookup,
) map[string]string {
	_, provider, err := config.ActiveProviderConfig()
	if err != nil || provider.Credential != peoplesweep.CredentialEnv || lookup == nil {
		return nil
	}
	value, ok := lookup(provider.CredentialEnv)
	if !ok || value == "" {
		return nil
	}
	return map[string]string{provider.CredentialEnv: value}
}

func writePersonSweepRun(w io.Writer, output personSweepRunOutput) error {
	_, err := fmt.Fprintf(w, "Run %s: attempted=%d succeeded=%d projected_writes=%d\n",
		output.RunID, output.PeopleAttempted, output.PeopleSucceeded, output.ProjectedWrites)
	if err != nil {
		return fmt.Errorf("write person sweep run: %w", err)
	}
	return nil
}

func writePersonSweepStatus(w io.Writer, output personSweepStatusOutput) error {
	oldestDirty := "-"
	if output.OldestDirtyAt != nil {
		oldestDirty = output.OldestDirtyAt.UTC().Format(time.RFC3339)
	}
	_, err := fmt.Fprintf(w,
		"Enabled: %t\nSchedule: %s\nDirty: %d\nLeased: %d\nRetry: %d\nOldest dirty: %s\nJournal high water: %d\nCursor high water: %d\nProgram: %s\nCatalog: %s\nProvider: %s\nProvider name: %s\nWork batch size: %d\nLast failure: %s\n",
		output.Enabled, output.Schedule, output.DirtyCount, output.LeasedCount,
		output.RetryCount, oldestDirty, output.JournalHighWater, output.CursorHighWater,
		output.ProgramFingerprint, output.CatalogFingerprint, output.ProviderFingerprint,
		output.Provider, output.WorkBatchSize, output.LastFailure)
	if err != nil {
		return fmt.Errorf("write person sweep status: %w", err)
	}
	return nil
}

func safePersonSweepHistory(
	runs []peoplesweep.RunSummary, attempts []peoplesweep.AttemptSummary,
) personSweepHistoryOutput {
	output := personSweepHistoryOutput{
		Runs:     make([]personSweepHistoryRunOutput, 0, len(runs)),
		Attempts: make([]personSweepHistoryAttemptOutput, 0, len(attempts)),
	}
	for _, run := range runs {
		output.Runs = append(output.Runs, personSweepHistoryRunOutput{
			Kind: string(run.Kind), Mode: string(run.Mode), Status: string(run.Status), Attempts: run.Attempts,
			Successes: run.Successes, Failures: run.Failures, ProjectedWrites: run.ProjectedWrites,
			Usage: personSweepUsage(run.Usage),
		})
	}
	for _, attempt := range attempts {
		output.Attempts = append(output.Attempts, personSweepHistoryAttemptOutput{
			PersonID: attempt.PersonID, Status: string(attempt.Status),
			FailureClass: string(attempt.FailureClass), SeedCount: attempt.SeedCount,
			ContextCount: attempt.ContextCount, ClaimCount: attempt.ClaimCount,
			DecisionCount: attempt.DecisionCount, ProjectedWrites: attempt.ProjectedWrites,
			Usage: personSweepUsage(attempt.Usage), LatencyMS: attempt.Latency.Milliseconds(),
		})
	}
	return output
}

func personSweepUsage(usage peoplesweep.Usage) personSweepUsageOutput {
	return personSweepUsageOutput{
		Requests: usage.Requests, InputTokens: usage.InputTokens,
		OutputTokens:          usage.OutputTokens,
		EstimatedCostMicroUSD: usage.EstimatedCostMicroUSD,
	}
}

func writePersonSweepHistory(w io.Writer, output personSweepHistoryOutput) error {
	table := newTableWriter(w)
	_, _ = fmt.Fprintln(table, "TYPE\tSTATUS\tMODE\tPERSON\tFAILURE\tATTEMPTS\tWRITES")
	for _, run := range output.Runs {
		_, _ = fmt.Fprintf(table, "run\t%s\t%s\t-\t-\t%d\t%d\n",
			run.Status, run.Mode, run.Attempts, run.ProjectedWrites)
	}
	for _, attempt := range output.Attempts {
		_, _ = fmt.Fprintf(table, "attempt\t%s\t-\t%d\t%s\t-\t%d\n",
			attempt.Status, attempt.PersonID, attempt.FailureClass, attempt.ProjectedWrites)
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write person sweep history: %w", err)
	}
	return nil
}

// Only the sweep CLI adds lookup IDs and times. Provider history is also the
// closed MCP history contract and continues to use safePersonSweepHistory.
type personSweepTimelineRun struct {
	mcpserver.SweepHistoryRun `json:",inline"`

	ID          string     `json:"id"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

type personSweepTimelineAttempt struct {
	mcpserver.SweepHistoryAttempt `json:",inline"`

	ID          string     `json:"id"`
	RunID       string     `json:"run_id"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// personSweepTimeline is the run and attempt history that sweep history prints.
type personSweepTimeline struct {
	runs     []peoplesweep.RunSummary
	attempts []peoplesweep.AttemptSummary
}

func writePersonSweepTimelineJSON(w io.Writer, timeline personSweepTimeline) error {
	safe := safePersonSweepHistory(timeline.runs, timeline.attempts)
	var output struct {
		Runs     []personSweepTimelineRun     `json:"runs"`
		Attempts []personSweepTimelineAttempt `json:"attempts"`
	}
	for i, run := range timeline.runs {
		output.Runs = append(output.Runs, personSweepTimelineRun{
			SweepHistoryRun: safe.Runs[i], ID: run.ID, StartedAt: run.StartedAt, CompletedAt: run.CompletedAt,
		})
	}
	for i, a := range timeline.attempts {
		output.Attempts = append(output.Attempts, personSweepTimelineAttempt{
			SweepHistoryAttempt: safe.Attempts[i], ID: a.ID, RunID: a.RunID, StartedAt: a.StartedAt, CompletedAt: a.CompletedAt,
		})
	}
	return clioutput.WriteCompactJSON(w, output)
}

func writePersonSweepTimeline(w io.Writer, timeline personSweepTimeline) error {
	table := newTableWriter(w)
	_, _ = fmt.Fprintln(table, "TYPE\tID\tRUN\tSTARTED\tCOMPLETED\tSTATUS\tMODE\tPERSON\tFAILURE\tATTEMPTS\tWRITES")
	for _, run := range timeline.runs {
		_, _ = fmt.Fprintf(table, "run\t%s\t-\t%s\t%s\t%s\t%s\t-\t-\t%d\t%d\n",
			textutil.SanitizeTerminal(run.ID), run.StartedAt.Format(time.RFC3339), profilecmd.FormatOptionalTime(run.CompletedAt),
			run.Status, run.Mode, run.Attempts, run.ProjectedWrites)
	}
	for _, a := range timeline.attempts {
		_, _ = fmt.Fprintf(table, "attempt\t%s\t%s\t%s\t%s\t%s\t-\t%d\t%s\t-\t%d\n",
			textutil.SanitizeTerminal(a.ID), textutil.SanitizeTerminal(a.RunID), a.StartedAt.Format(time.RFC3339),
			profilecmd.FormatOptionalTime(a.CompletedAt), a.Status, a.PersonID, a.FailureClass, a.ProjectedWrites)
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write person sweep history: %w", err)
	}
	return nil
}

func newPersonSweepShowCommand(deps personSweepCommandDeps) *cobra.Command {
	command := &cobra.Command{
		Use: "show <attempt-id>", Short: "Show what a sweep attempt decided and why (owner only)",
		Long: "Show the decisions, supporting evidence, evidence support changes, and brief versions linked to one sweep attempt. " +
			"Get attempt IDs from person sweep history. The output includes profile values and message excerpts, so only the archive owner can run this command. " +
			"person sweep history leaves them out.",
		Args: cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(command *cobra.Command, args []string) (*peoplesweep.AttemptChanges, error) {
		st, cleanup, err := personSweepDepsForContext(command.Context(), deps).openStore()
		if err != nil {
			return nil, err
		}
		defer cleanup()
		return st.GetPersonSweepAttemptChangesContext(command.Context(), strings.TrimSpace(args[0]))
	}, clioutput.WriteCompactJSON, writePersonSweepChanges)
	command.Flags().Lookup(flagJSON).Usage = structuredJSONUsage
	clioutput.RunFirst(command, func(command *cobra.Command, args []string) (bool, error) {
		if strings.TrimSpace(args[0]) == "" {
			return false, usageErr(command, errors.New("attempt ID is required; run person sweep history to find one"))
		}
		// Trimming before the daemon parses args could turn an ID into a flag.
		return forwardPersonSweep(deps)(command, args)
	})
	return command
}

func writePersonSweepChanges(w io.Writer, a *peoplesweep.AttemptChanges) error {
	clean := textutil.SanitizeTerminal
	var b strings.Builder
	fmt.Fprintf(&b, "Attempt %s  Run %s  Person %d\nStatus: %s  Started: %s  Completed: %s\n",
		clean(a.ID), clean(a.RunID), a.PersonID, a.Status, a.StartedAt.Format(time.RFC3339), profilecmd.FormatOptionalTime(a.CompletedAt))
	if a.FailureClass != "" {
		fmt.Fprintf(&b, "Failure: %s\n", a.FailureClass)
	}
	if a.BriefFailureClass != "" {
		fmt.Fprintf(&b, "Brief failure: %s\n", a.BriefFailureClass)
	}
	fmt.Fprintf(&b, "Profile writes: %d\n", a.ProjectedWriteCount)
	attribution := func(ids []string) string {
		if len(ids) == 0 {
			return ""
		}
		return " (recorded by this attempt or " + clean(strings.Join(ids, " or ")) + ")"
	}
	if a.Generation.ID == nil {
		fmt.Fprintf(&b, "Generation: none (%s)\n", strings.ReplaceAll(a.Generation.Reason, "_", " "))
	} else {
		fmt.Fprintf(&b, "Generation: %d\nBriefs linked to this generation:", *a.Generation.ID)
		if len(a.Briefs) == 0 {
			b.WriteString(" none")
		}
		for _, brief := range a.Briefs {
			fmt.Fprintf(&b, " version %d (%s, %s)", brief.Version, brief.Status, brief.GeneratedAt.Format(time.RFC3339))
		}
		b.WriteByte('\n')
	}
	for _, target := range a.Targets {
		fmt.Fprintf(&b, "\n%s%s\n", clean(target.Name), attribution(target.OtherAttemptIDs))
		for _, d := range target.Decisions {
			outcome := "not recorded"
			if d.Outcome != nil {
				outcome = string(*d.Outcome)
			}
			fmt.Fprintf(&b, "  decision: %s", d.Action)
			if d.NormalizedValue != "" {
				fmt.Fprintf(&b, " %s", clean(d.NormalizedValue))
			}
			if d.Value != d.NormalizedValue {
				fmt.Fprintf(&b, "  submitted: %s", clean(d.Value))
			}
			fmt.Fprintf(&b, "  reason: %s  outcome: %s\n    claim: %s  competing claim: %s\n",
				d.Reason, outcome, clean(d.ClaimKey), cmp.Or(clean(d.CompetingClaimKey), "-"))
			if p := d.Projection; p != nil {
				state := p.State
				if d.Outcome != nil && *d.Outcome == personfacts.OutcomeValueRetired {
					done := "ended or removed this job"
					if p.Kind != "employment" {
						done = "removed this value"
					}
					fmt.Fprintf(&b, "    this decision %s\n", done)
					if state == "current" {
						state = "unchanged"
					}
				}
				fmt.Fprintf(&b, "    %s row %d: %s", clean(p.Kind), p.RowID, state)
				if p.State == "superseded" {
					if p.SuccessorValue != "" {
						fmt.Fprintf(&b, "  replaced with: %s", clean(p.SuccessorValue))
					}
					if p.SupersededByAttemptID != "" {
						fmt.Fprintf(&b, "  superseded by: attempt %s", clean(p.SupersededByAttemptID))
					}
				}
				b.WriteByte('\n')
			}
			switch {
			case d.ReplacedReason != "":
				b.WriteString("    replaced: unknown (the earlier value can't be traced)\n")
			case d.Replaced != "" && d.Replaced != d.NormalizedValue:
				fmt.Fprintf(&b, "    replaced: %s\n", clean(d.Replaced))
			}
			for _, e := range d.Evidence {
				excerpt := strconv.Quote(clean(e.Excerpt))
				if e.ExcerptRemoved {
					excerpt = "(excerpt unavailable)"
				}
				fmt.Fprintf(&b, "    evidence %s %s", clean(e.Key), e.EventTime.Format(time.RFC3339))
				fmt.Fprintf(&b, "  supported now: %t  %s\n", e.Supported, excerpt)
			}
		}
	}
	if len(a.EvidenceStatusEvents) > 0 {
		b.WriteString("\nEvidence support changes\n")
		for _, e := range a.EvidenceStatusEvents {
			fmt.Fprintf(&b, "  %s  %s  supported: %t  reason: %s%s\n", clean(e.EvidenceKey), clean(e.SourceVersion), e.Supported, e.Reason, attribution(e.OtherAttemptIDs))
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write person sweep attempt: %w", err)
	}
	return nil
}
