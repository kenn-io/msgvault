package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
)

const chatwootConfigHint = `Add a [[chatwoot]] profile with identifier, url, account_id and api_key_env to config.toml.
Set the named token environment variable on the daemon host`

var rebuildChatwootCacheAfterScheduledSync = rebuildCacheAfterScheduledSync

func resolveChatwootProfiles(args []string, cfg *config.Config, inboxScoped bool) ([]config.ChatwootSource, error) {
	if len(cfg.Chatwoot) == 0 {
		return nil, errors.New("no [[chatwoot]] profiles configured\n\n" + chatwootConfigHint)
	}
	if len(args) > 0 {
		src := cfg.GetChatwootSource(args[0])
		if src == nil {
			return nil, fmt.Errorf("no [[chatwoot]] profile with identifier %q", args[0])
		}
		return []config.ChatwootSource{*src}, nil
	}
	if inboxScoped && len(cfg.Chatwoot) > 1 {
		return nil, errors.New("pass an identifier with --inbox when several Chatwoot profiles are configured")
	}
	return cfg.Chatwoot, nil
}

// newChatwootAPIClient is a variable so tests can skip the request pacing.
var newChatwootAPIClient = chatwoot.NewClient

func configuredChatwootClient(src config.ChatwootSource) (*chatwoot.Client, error) {
	token := os.Getenv(src.APIKeyEnv)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("chatwoot profile %q needs %s in the daemon environment", src.Identifier, src.APIKeyEnv)
	}
	return newChatwootAPIClient(src.URL, src.AccountID, token)
}

func printChatwootSummary(out io.Writer, identifier string, sum *chatwoot.ImportSummary) {
	_, _ = fmt.Fprintf(out, "Chatwoot %s: %d inbox(es), %d messages processed (%d added), %d meetings, %d media failures\n", identifier, sum.Sources, sum.MessagesProcessed, sum.MessagesAdded, sum.Meetings, sum.MediaFailures)
	if sum.Partial {
		_, _ = fmt.Fprintln(out, "Unfinished history or artifact work will resume on the next sync.")
	}
}

func runConfiguredChatwootSync(ctx context.Context, st *store.Store, src config.ChatwootSource) error {
	env, err := sourceEnv(ctx, st)
	if err != nil {
		return err
	}
	sum, err := env.Chatwoot(ctx, src, synccmd.ChatwootOptions{}, configuredChatwootClient)
	if sum == nil {
		return err
	}
	job, ok := api.ChatwootJobNameForAccount(src.URL, src.AccountID)
	if !ok {
		return errors.Join(err, errors.New("invalid Chatwoot scheduler identity"))
	}
	return errors.Join(err, rebuildChatwootCacheAfterScheduledSync(context.WithoutCancel(ctx), job))
}

func registerScheduledChatwootJob(sched *scheduler.Scheduler, src config.ChatwootSource, maintenance *attachmentjobs.Maintenance, run func(context.Context) error) error {
	job, ok := api.ChatwootJobNameForAccount(src.URL, src.AccountID)
	if !ok {
		return errors.New("invalid Chatwoot scheduler identity")
	}
	return sched.AddJob(scheduler.Job{Name: job, Schedule: src.Schedule, Run: func(ctx context.Context) error {
		return attachmentjobs.RunScheduledSource(ctx, maintenance, true, run)
	}})
}

func newAddChatwootCmd() *cobra.Command {
	return &cobra.Command{
		Use: "add-chatwoot [identifier]", Short: "Register Chatwoot inboxes",
		Long: "Register inboxes selected by configured [[chatwoot]] profiles. With no identifier, process all profiles. Tokens are read from the daemon environment.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := resolveChatwootProfiles(args, request.cfg, false)
			if err != nil {
				return err
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			var errs []error
			for _, src := range profiles {
				if cmd.Context().Err() != nil {
					errs = append(errs, cmd.Context().Err())
					break
				}
				sources, err := env.RegisterChatwoot(cmd.Context(), src, configuredChatwootClient)
				if err != nil {
					errs = append(errs, fmt.Errorf("chatwoot profile %s: %w", src.Identifier, err))
					continue
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Registered %d Chatwoot inbox(es) for %s\n", len(sources), src.Identifier)
			}
			if err := env.Migrate(cmd.Context()); err != nil {
				errs = append(errs, fmt.Errorf("post-source-create migrations: %w", err))
			}
			return errors.Join(errs...)
		}}
}

func parseChatwootInboxIDs(inboxes []string) ([]int64, error) {
	var ids []int64
	for _, text := range inboxes {
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil || id <= 0 {
			return nil, errors.New("--inbox IDs must be positive decimal integers")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func newSyncChatwootCmd() *cobra.Command {
	run := synccmd.ChatwootOptions{}
	var inboxes []string
	cmd := &cobra.Command{
		Use: "sync-chatwoot [identifier]", Short: "Sync Chatwoot inboxes",
		Long: "Sync selected registered inboxes, or all configured profiles with no identifier. With several profiles, --inbox requires an identifier. Discover new messages through activity scans, resume unfinished history, and recheck recent files and calls for seven days. Daily reconciliation recovers messages committed out of order. --limit bounds history; artifact refreshes run additionally.",
		Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if run.Limit < 0 {
				return usageErr(cmd, errors.New("--limit must be nonnegative"))
			}
			var err error
			if cmd.Flags().Changed("inbox") && len(inboxes) == 0 {
				return usageErr(cmd, errors.New("--inbox IDs must be positive decimal integers"))
			}
			run.Inboxes, err = parseChatwootInboxIDs(inboxes)
			if err != nil {
				return usageErr(cmd, err)
			}
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			profiles, err := resolveChatwootProfiles(args, request.cfg, len(run.Inboxes) > 0)
			if err != nil {
				return err
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer request.noteInterrupt(cmd, "\nInterrupted. Saving Chatwoot checkpoints...")()
			ctx := cmd.Context()
			var errs []error
			for _, src := range profiles {
				if err := ctx.Err(); err != nil {
					errs = append(errs, err)
					break
				}
				sum, err := env.Chatwoot(ctx, src, run, configuredChatwootClient)
				if sum != nil {
					printChatwootSummary(cmd.OutOrStdout(), src.Identifier, sum)
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("chatwoot profile %s: %w", src.Identifier, err))
				}
			}
			return errors.Join(errs...)
		}}
	cmd.Flags().StringSliceVar(&inboxes, "inbox", nil, "inbox ID to sync (repeatable; requires identifier with several profiles; default: included registered inboxes)")
	cmd.Flags().IntVar(&run.Limit, "limit", 0, "max history messages per conversation this run; artifact refreshes are additional (0 = no limit)")
	cmd.Flags().BoolVar(&run.Full, "full", false, "reread all history and update existing rows in place")
	cmd.Flags().BoolVar(&run.NoMedia, "no-media", false, "defer attachment downloads this run; recent files retry on later syncs")
	return addManualSyncCacheFlags(cmd)
}

func init() {
	rootCmd.AddCommand(newAddChatwootCmd(), newSyncChatwootCmd())
}
