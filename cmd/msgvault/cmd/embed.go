package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var (
	embedFullRebuild bool
	embedYes         bool
	embedBackstop    bool
	embedAccounts    []string
	embedCollections []string
)

type managedEmbedOptions struct {
	fullRebuild, yes, backstop, setupIfNeeded bool
	accounts, collections                     []string
	lookupEnv                                 func(string) (string, bool)
	passContext                               func(context.Context) (context.Context, func())
	yield                                     func() error
}

const (
	embeddingsCommandName        = "embeddings"
	embeddingsOptimizeWorkerName = "__optimize-worker"
)

var embeddingsCmd = newEmbeddingsManagementCmd()

var embeddingsBuildCmd = newEmbeddingsBuildCmd("build")
var embeddingsResumeCmd = &cobra.Command{
	Use:   cmdUseResume,
	Short: "Resume or top up the current vector embedding generation",
	Long: `Resume or top up the current vector embedding generation.
If a matching generation is building, this embeds any messages still
needing embedding for it and activates it when complete. Otherwise it
embeds any messages still needing embedding for the active generation.
Pass --backstop for a full-scan pass that ignores the per-generation
watermark, catching any straggler messages the incremental scan skipped.
Scheduled syncs can run during indexing.
Configure daemon-wide SQL logging with [log] sql_trace or sql_slow_ms.`,
	RunE: runEmbeddingsResume,
}

func newEmbeddingsManagementCmd() *cobra.Command {
	group := &cobra.Command{Use: embeddingsCommandName, Short: "Manage message vector embeddings"}
	group.AddCommand(newEmbeddingsStatusCmd(), newEmbeddingsListCmd())
	group.AddCommand(newEmbeddingsRetireCmd())
	group.AddCommand(newEmbeddingsActivateCmd())
	group.AddCommand(newEmbeddingsPruneCmd())
	return group
}
func newEmbeddingsListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   cmdUseList,
		Short: "List vector embedding generations",
		Args:  cobra.NoArgs,
		RunE:  runEmbeddingsListCommand,
	}
	return cmd
}
func newEmbeddingsRetireCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retire <generation-id>",
		Short: "Retire a vector embedding generation",
		Args:  cobra.ExactArgs(1),
		RunE:  runEmbeddingsRetireCommand,
	}
	cmd.Flags().Bool("yes", false, "Skip confirmation prompt")
	cmd.Flags().Bool("force-active", false, "Allow retiring the active generation")
	return cmd
}
func newEmbeddingsActivateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "activate <generation-id>",
		Short: "Activate a completed vector embedding generation",
		Args:  cobra.ExactArgs(1),
		RunE:  runEmbeddingsActivateCommand,
	}
	cmd.Flags().Bool("yes", false, "Skip confirmation prompt")
	cmd.Flags().Bool("force", false, "Allow activation despite incomplete message or person coverage, or a fingerprint mismatch")
	return cmd
}
func newEmbeddingsPruneCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Remove embeddings for hard-deleted messages",
		Args:  cobra.NoArgs,
		RunE:  runEmbeddingsPruneCommand,
	}
	return cmd
}

var embedCmd = newEmbeddingsBuildCmd("build-embeddings")

func newEmbeddingsBuildCmd(use string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: "Build or update the message vector index",
		Long: `Build or update the vector embedding index for hybrid search.
Writes vectors to the co-located vectors.db. In the default incremental
mode, the command embeds any messages still needing embedding for the
active generation. With --full-rebuild, it creates a new building
generation, embeds the entire corpus, and (on a clean completion)
atomically activates it.

Requires [vector] to be enabled and [vector.embeddings] to configure an
OpenAI-compatible endpoint or local_only = true for the shared local server.
Scheduled syncs can run during indexing.
Configure daemon-wide SQL logging with [log] sql_trace or sql_slow_ms.`,
		RunE: runEmbeddingsBuild,
	}
	registerEmbeddingBuildFlags(cmd, &embedFullRebuild, &embedYes, &embedBackstop, &embedAccounts, &embedCollections)
	return cmd
}

func registerEmbeddingBuildFlags(cmd *cobra.Command, fullRebuild, yes, backstop *bool, accounts, collections *[]string) {
	if fullRebuild != nil {
		cmd.Flags().BoolVar(fullRebuild, "full-rebuild", false, "Create a new generation and rebuild from scratch")
		cmd.Flags().BoolVar(yes, "yes", false, "Skip confirmation prompts")
	}
	cmd.Flags().BoolVar(backstop, "backstop", false,
		"Full-scan pass that ignores the per-generation watermark, catching any straggler messages the incremental scan skipped (idempotent)")
	cmd.Flags().StringArrayVar(accounts, "account", nil,
		"Limit embedding to this account (repeatable); overrides [vector.embed.scope] accounts for this run")
	cmd.Flags().StringArrayVar(collections, "collection", nil,
		"Limit embedding to this collection's accounts (repeatable); overrides [vector.embed.scope] accounts for this run")
}

func validateEmbeddingBuildConfig(state *invocation) error {
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if !cfg.Vector.Enabled {
		return errors.New("vector search not enabled; add [vector] enabled=true to config.toml first")
	}
	if (!cfg.Vector.Embeddings.LocalOnly && cfg.Vector.Embeddings.Endpoint == "") || cfg.Vector.Embeddings.Model == "" {
		return errors.New("[vector.embeddings] endpoint and model are required")
	}
	return nil
}

func runEmbeddingsBuild(cmd *cobra.Command, args []string) error {
	if embedFullRebuild && !embedYes {
		if !confirmEmbed(cmd, "Start a full rebuild? This builds a new generation and atomically swaps it in when complete. Any unfinished index built with different settings will be discarded. ") {
			return errors.New("aborted")
		}
		if err := cmd.Flags().Set("yes", "true"); err != nil {
			return fmt.Errorf("set --yes after confirmation: %w", err)
		}
	}
	return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, embeddingsForwardEnv(invocationFromCommand(cmd)))
}

// embeddingsForwardEnv carries the caller's embedding API key into the
// daemon's request-local credential lookup, which falls back to the daemon's
// environment when the caller did not export the key.

func embeddingsForwardEnv(state *invocation) map[string]string {
	state = invocationState(context.Background(), state)
	if state == nil || state.cfg == nil {
		return nil
	}
	cfg := state.cfg
	name := cfg.Vector.Embeddings.APIKeyEnv
	if cfg.Vector.Embeddings.LocalOnly || name == "" {
		return nil
	}
	value := os.Getenv(name)
	if value == "" {
		return nil
	}
	return map[string]string{name: value}
}

func runEmbeddingsResume(cmd *cobra.Command, args []string) error {
	oldFullRebuild := embedFullRebuild
	oldYes := embedYes
	embedFullRebuild = false
	embedYes = false
	defer func() {
		embedFullRebuild = oldFullRebuild
		embedYes = oldYes
	}()
	return runEmbeddingsBuild(cmd, args)
}

func runEmbeddingsListCommand(cmd *cobra.Command, args []string) error {
	if !inDaemon(cmd.Context()) {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	return runEmbeddingsList(cmd, args)
}

func init() {
	embedCmd.Deprecated = "use 'msgvault embeddings build' instead"
	registerEmbeddingBuildFlags(embeddingsResumeCmd, nil, nil, &embedBackstop, &embedAccounts, &embedCollections)
	embeddingsCmd.AddCommand(embeddingsBuildCmd)
	embeddingsCmd.AddCommand(embeddingsResumeCmd)
	embeddingsOptimizeCmd.Flags().Bool("drop", false, "Remove the accelerator while keeping exact vectors")
	embeddingsCmd.AddCommand(embeddingsOptimizeCmd)
	embeddingsCmd.AddCommand(embeddingsOptimizeWorkerCmd)
	rootCmd.AddCommand(embeddingsCmd)
	rootCmd.AddCommand(embedCmd)
}
