package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
)

// setupRetryConfigKey keeps setup retries on the published recipe while normal builds use saved settings.
type setupRetryConfigKey struct{}

// EmbeddingsBuildRunning includes time waiting for the archive gate between batches.
func (a *storeAPIAdapter) EmbeddingsBuildRunning() bool {
	return a.embeddingsBuildRunning.Load()
}

func (a *storeAPIAdapter) runCLIEmbeddingsBuild(ctx context.Context, req api.CLIRunRequest, emit func(stream, data string) error) error {
	// HTTP starts before the first policy pass. Persisted tiers can still
	// admit text excluded by the current configuration until it succeeds.
	if a.policyReady != nil {
		select {
		case <-a.policyReady:
		default:
			return errors.New("conversation policy is still initializing, retry the embedding build when ready")
		}
	}
	if !a.embeddingsBuildRunning.CompareAndSwap(false, true) {
		return errors.New("embeddings build is already running")
	}
	defer a.embeddingsBuildRunning.Store(false)
	if a.embeddingsScheduler != nil {
		var finish func()
		ctx, finish = a.embeddingsScheduler.EmbeddingContext(ctx)
		defer finish()
	}
	err := runManagedCLI(ctx, req.Args, &commandOutput{emit: emit}, func(root *cobra.Command) {
		newCommand := func(use string, rebuild bool) *cobra.Command {
			var opts managedEmbedOptions
			cmd := &cobra.Command{Use: use, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
				closeLogs, err := setupManagedEmbeddingsLogging(cmd)
				if err != nil {
					return err
				}
				defer closeLogs()
				state := invocationFromCommand(cmd)
				if state != nil && state.cfg != nil && cmd.Context().Value(setupRetryConfigKey{}) != true {
					snapshot, err := config.ReadConfigFile(state.cfg.ConfigFilePath())
					if err != nil {
						return fmt.Errorf("read embedding configuration: %w", err)
					}
					if snapshot.Exists {
						saved, err := state.cfg.ReloadConfigFile(snapshot)
						if err != nil {
							return fmt.Errorf("load embedding configuration: %w", err)
						}
						running := *state.cfg
						saved.Vector.DBPath = running.Vector.DBPath
						saved.Vector.Backend = running.Vector.Backend
						saved.Vector.SkipExtensionCreate = running.Vector.SkipExtensionCreate
						published, ok := api.PublishedVectorConfig(cmd.Context())
						// Adopt a migration candidate or settings applied from the shared choice.
						if ok && api.ExplicitVectorConfig(cmd.Context()) {
							saved.Vector = published
						} else if ok && published.Enabled && !saved.Vector.TextProviderConfigured() && !saved.Vector.ExplicitlyDisabled() {
							saved.Vector.Enabled = published.Enabled
							saved.Vector.Embeddings = published.Embeddings
						}
						running.Vector = saved.Vector
						state.cfg = &running
					}
				}
				if err := validateEmbeddingBuildConfig(invocationFromCommand(cmd)); err != nil {
					return err
				}
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Waiting for archive operation gate..."); err != nil {
					return fmt.Errorf("report operation gate wait: %w", err)
				}
				lease, err := acquireLabeledEmbeddingsGate(cmd.Context(), a.operationGate, "msgvault embeddings build")
				if err != nil {
					return err
				}
				defer lease.close()
				opts.yield = lease.yield
				opts.lookupEnv = func(name string) (string, bool) {
					if value, ok := req.Env[name]; ok {
						return value, true
					}
					return os.LookupEnv(name)
				}
				if a.embeddingsScheduler != nil {
					opts.passContext = func(ctx context.Context) (context.Context, func()) {
						return a.embeddingsScheduler.CooperativeJobContext(ctx, "embeddings build")
					}
				}
				return runEmbedWithOptions(cmd, opts)
			}}
			if rebuild {
				registerEmbeddingBuildFlags(cmd, &opts.fullRebuild, &opts.yes, &opts.backstop, &opts.accounts, &opts.collections)
				cmd.Flags().BoolVar(&opts.setupIfNeeded, "setup-if-needed", false, "")
				_ = cmd.Flags().MarkHidden("setup-if-needed")
			} else {
				registerEmbeddingBuildFlags(cmd, nil, nil, &opts.backstop, &opts.accounts, &opts.collections)
			}
			return cmd
		}
		group := &cobra.Command{Use: "embeddings"}
		group.AddCommand(newCommand("build", true), newCommand("resume", false))
		root.AddCommand(group, newCommand("build-embeddings", true))
	})
	return canceledCause(ctx, errors.Join(err, ctx.Err()))
}

// canceledCause says why a canceled run failed, such as search being turned off.
func canceledCause(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("embeddings build stopped: %w", context.Cause(ctx))
	}
	return err
}
