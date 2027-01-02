package cmd

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
)

const peopleSweepJobName = "people-sweep"

// peopleSweepMaxStartDelay keeps an overnight sweep that was missed while the
// computer slept from starting local-model work during the day.
const peopleSweepMaxStartDelay = time.Hour

// peopleSweepGateWait and personBriefGateWait bound how long local store writes
// wait for the daemon operation gate. Variables only so tests can shorten them.
var (
	peopleSweepGateWait = 30 * time.Second
	personBriefGateWait = 10 * time.Second
)

func peopleSweepScheduledGate(gate api.LabeledOperationGate) func(context.Context) (func(), bool) {
	if gate == nil {
		return nil
	}
	return func(ctx context.Context) (func(), bool) {
		waitCtx, cancel := context.WithTimeout(ctx, peopleSweepGateWait)
		defer cancel()
		return gate.BeginLabeledWorkContext(waitCtx, "People sweep")
	}
}

func personBriefManualGate(gate api.LabeledOperationGate) func(context.Context) (func(), bool) {
	if gate == nil {
		return nil
	}
	return func(ctx context.Context) (func(), bool) {
		waitCtx, cancel := context.WithTimeout(ctx, personBriefGateWait)
		defer cancel()
		return gate.BeginRequestWorkContext(waitCtx, "Person brief generation")
	}
}

func addPeopleSweepJob(
	s *scheduler.Scheduler,
	cfg peoplesweep.Config,
	run func(context.Context) error,
) error {
	if !cfg.Enabled {
		return nil
	}
	return s.AddJob(scheduler.Job{
		Name: peopleSweepJobName, Schedule: cfg.Schedule, Run: run,
		MaxStartDelay: peopleSweepMaxStartDelay,
	})
}

func newPeopleSweepScheduledRun(
	cfg *config.Config, st *store.Store, gate api.LabeledOperationGate,
) func(context.Context) error {
	return func(ctx context.Context) error {
		worker, err := newProductionPersonSweepWorker(cfg, st, os.LookupEnv)
		if err != nil {
			return err
		}
		worker.OperationGate = peopleSweepScheduledGate(gate)
		_, err = worker.Run(ctx, peoplesweep.RunRequest{
			Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental,
			Limit: cfg.People.Sweep.WorkBatchSize,
		})
		return err
	}
}

// newPersonBriefManualRun is the daemon's manual brief runner: one forced,
// single-person sweep attempt through the same production worker the schedule
// uses. It still requires enrollment, consent, and budget; it bypasses only the
// minimum interval and the new-activity check.
func newPersonBriefManualRun(
	cfg *config.Config, st *store.Store, gate api.LabeledOperationGate,
) func(context.Context, int64) (directory.PersonBriefRun, error) {
	return func(ctx context.Context, personID int64) (directory.PersonBriefRun, error) {
		worker, err := newProductionPersonSweepWorker(cfg, st, os.LookupEnv)
		if err != nil {
			return directory.PersonBriefRun{}, err
		}
		worker.OperationGate = personBriefManualGate(gate)
		result, err := worker.Run(ctx, peoplesweep.RunRequest{
			Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
			PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
		})
		if err != nil {
			return directory.PersonBriefRun{}, err
		}
		return personBriefRunResult(personID, result), nil
	}
}

// personBriefRunResult projects the run onto the one person the route asked
// about. A run that claimed no attempt for that person reports the run ID only.
func personBriefRunResult(
	personID int64, result peoplesweep.RunResult,
) directory.PersonBriefRun {
	run := directory.PersonBriefRun{RunID: result.RunID}
	for _, person := range result.People {
		if person.PersonID != personID {
			continue
		}
		run.AttemptID = person.AttemptID
		run.BriefVersion = person.BriefVersion
		run.BriefFailureClass = string(person.BriefFailureClass)
		break
	}
	return run
}

func newProductionPersonSweepWorker(
	cfg *config.Config, st *store.Store, lookup peoplesweep.CredentialLookup,
) (*peoplesweep.Worker, error) {
	if cfg == nil {
		return nil, errors.New("people sweep production config is unavailable")
	}
	if err := cfg.People.Sweep.Validate(); err != nil {
		return nil, err
	}
	runner, err := newProductionStructuredRunner(cfg, st, lookup)
	if err != nil {
		return nil, err
	}
	sweepConfig, tiers := cfg.People.Sweep, cfg.People.Tiers
	return &peoplesweep.Worker{
		Tiers: &tiers, Config: sweepConfig, Store: sweep.New(st), Source: st,
		Context: peoplesweep.NewContextRetriever(st), Sink: st,
		Runner: runner, Catalog: st, Brief: st, Archive: st,
		Commitments:    loops.CommitmentReader{Store: st},
		SenderAuthPins: cfg.SenderAuth.Pins(),
		Clock:          time.Now, NewID: uuid.NewString,
		WorkerID: peopleSweepJobName + "-" + uuid.NewString(),
	}, nil
}

func newProductionStructuredRunner(
	cfg *config.Config, st *store.Store, lookup peoplesweep.CredentialLookup,
) (*peoplesweep.Runner, error) {
	registry, err := peoplesweep.NewDriverRegistryWithCodexAuthHome(
		http.DefaultClient,
		peoplesweep.NewCodexCommandStarter(), peoplesweep.NewReleasedCodexIsolationGate(),
		filepath.Join(cfg.TokensDir(), "people-codex"),
	)
	if err != nil {
		return nil, err
	}
	credentials := peoplesweep.NewCredentialResolver(
		peoplesweep.NewStoredCredentials(cfg.TokensDir()), lookup,
	)
	return peoplesweep.NewRunner(cfg.People.Sweep, st, registry, credentials, peoplesweep.WithSharedOffer(config.SharedOfferReader(cfg.ConfigFilePath())))
}
