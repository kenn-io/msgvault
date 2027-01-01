package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/logging"
)

// runCLIEmbeddingsOptimize keeps orchestration in the daemon so preparation
// can yield the gate without a subprocess ownership protocol. Native training
// still runs in its disposable worker process.
func (a *storeAPIAdapter) runCLIEmbeddingsOptimize(ctx context.Context, req api.CLIRunRequest, emit func(stream, data string) error) error {
	if len(req.Env) > 0 {
		return errors.New("embeddings optimize does not accept environment overrides")
	}
	err := runManagedCLI(ctx, req.Args, &commandOutput{emit: emit}, func(root *cobra.Command) {
		group := &cobra.Command{Use: "embeddings"}
		command := &cobra.Command{
			Use: "optimize [generation-id]", Args: cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				closeLogs, err := setupManagedEmbeddingsLogging(cmd)
				if err != nil {
					return err
				}
				defer closeLogs()
				// Acquire this before the gate: another optimize must never wait
				// for the first while holding the lease the first needs to resume.
				if !a.embeddingsOptimizeMu.TryLock() {
					return errors.New("embeddings optimize is already running")
				}
				defer a.embeddingsOptimizeMu.Unlock()
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Waiting for archive operation gate..."); err != nil {
					return fmt.Errorf("report operation gate wait: %w", err)
				}
				lease, err := acquireOptimizeGate(cmd.Context(), a.operationGate)
				if err != nil {
					return err
				}
				defer lease.close()
				return runEmbeddingsOptimizeManaged(cmd, args, lease.yield)
			},
		}
		command.Flags().Bool("drop", false, "Remove the accelerator while keeping exact vectors")
		group.AddCommand(command)
		root.AddCommand(group)
	})
	return errors.Join(err, ctx.Err())
}

func setupManagedEmbeddingsLogging(cmd *cobra.Command) (func(), error) {
	state := prepareInvocation(cmd)
	if state.options.logSQL || state.options.logSQLSlow > 0 {
		return nil, errors.New("configure daemon SQL logging with [log] sql_trace or sql_slow_ms instead of CLI flags")
	}
	level := state.options.logLevel
	if level == "" && state.cfg != nil {
		level = state.cfg.Log.Level
	}
	if err := logging.ValidateLevel(level); err != nil {
		return nil, err
	}
	var override *slog.Level
	if state.options.verbose {
		debug := slog.LevelDebug
		override = &debug
	}
	logs, err := logging.BuildHandler(logging.Options{
		FileDisabled: true, LevelString: level, LevelOverride: override,
		Stderr: cmd.ErrOrStderr(), HumanConsole: true,
	})
	if err != nil {
		return nil, err
	}
	state.logger = slog.New(logs.Handler)
	return logs.Close, nil
}

type optimizeGateLease struct {
	ctx     context.Context
	gate    api.OperationGate
	release func()
	label   string
}

func acquireOptimizeGate(ctx context.Context, gate api.OperationGate) (*optimizeGateLease, error) {
	return acquireLabeledEmbeddingsGate(ctx, gate, "msgvault embeddings optimize")
}

func acquireLabeledEmbeddingsGate(ctx context.Context, gate api.OperationGate, label string) (*optimizeGateLease, error) {
	lease := &optimizeGateLease{ctx: ctx, gate: gate, label: label}
	if err := lease.acquireRequest(); err != nil {
		return nil, err
	}
	return lease, nil
}

func (l *optimizeGateLease) acquire() error {
	return l.acquireWork(false)
}

func (l *optimizeGateLease) acquireRequest() error {
	return l.acquireWork(true)
}

func (l *optimizeGateLease) acquireWork(request bool) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	if l.gate == nil {
		return nil
	}
	var ok bool
	if labeled, labeledOK := l.gate.(api.LabeledOperationGate); labeledOK {
		if request {
			l.release, ok = labeled.BeginRequestWorkContext(l.ctx, l.label)
		} else {
			l.release, ok = labeled.BeginLabeledWorkContext(l.ctx, l.label)
		}
	} else {
		l.release, ok = l.gate.BeginWorkContext(l.ctx)
	}
	if ok {
		return nil
	}
	if err := l.ctx.Err(); err != nil {
		return err
	}
	return errors.New("archive is shutting down")
}

func (l *optimizeGateLease) close() {
	if l.release != nil {
		l.release()
		l.release = nil
	}
}

func (l *optimizeGateLease) yield() error {
	l.close()
	// Background admission preserves queued request priority while allowing
	// scheduled archive work to enter at a committed batch boundary too.
	return l.acquire()
}
