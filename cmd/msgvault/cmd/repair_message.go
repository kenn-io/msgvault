package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type repairMessageCommandDeps struct {
	openHTTPStore     func(context.Context) (*daemonclient.Client, HTTPStoreInfo, error)
	preflightReauth   func(context.Context, *daemonclient.Client, HTTPStoreInfo, int64) error
	openReadOnlyStore func(context.Context) (*store.Store, func(), error)
}

func defaultRepairMessageCommandDeps() repairMessageCommandDeps {
	return repairMessageCommandDeps{
		openHTTPStore: OpenHTTPStore,
		preflightReauth: func(ctx context.Context, client *daemonclient.Client, info HTTPStoreInfo, sourceID int64) error {
			return preflightReauth(ctx, buildSyncPreflight(client, info, invocationFromContext(ctx)), "", sourceID)
		},
		openReadOnlyStore: func(ctx context.Context) (*store.Store, func(), error) {
			state := invocationFromContext(ctx)
			if state == nil || state.cfg == nil {
				return nil, nil, errors.New("configuration is unavailable")
			}
			st, err := store.OpenReadOnlyContext(ctx, state.cfg.DatabaseDSN())
			if err != nil {
				return nil, nil, fmt.Errorf("open database read-only: %w", err)
			}
			return st, func() { _ = st.Close() }, nil
		},
	}
}

func init() {
	rootCmd.AddCommand(newRepairMessageCmd(defaultRepairMessageCommandDeps()))
}

func newRepairMessageCmd(deps repairMessageCommandDeps) *cobra.Command {
	var (
		audit    bool
		jsonOut  bool
		sourceID int64
	)
	command := &cobra.Command{
		Use:   "repair-message <internal-id-or-gmail-id>",
		Short: "Repair one Gmail message snapshot or audit stored Gmail MIME",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if audit {
				if len(args) != 0 {
					return usageErr(cmd, errors.New("--audit does not accept a message reference"))
				}
			} else if len(args) != 1 {
				return usageErr(cmd, errors.New("repair-message requires exactly one message reference unless --audit is set"))
			}
			if cmd.Flags().Changed("source-id") && sourceID <= 0 {
				return usageErr(cmd, errors.New("--source-id must be a positive integer"))
			}
			if jsonOut && !audit {
				return usageErr(cmd, errors.New("--json requires --audit"))
			}
			return runRepairMessageHTTP(cmd, deps, args, sourceID, audit, jsonOut)
		},
	}
	command.Flags().BoolVar(&audit, "audit", false, "audit stored Gmail MIME without changing the archive")
	command.Flags().Int64Var(&sourceID, "source-id", 0, "scope the operation to one positive source ID")
	command.Flags().BoolVar(&jsonOut, "json", false, "emit newline-delimited JSON audit results")
	return command
}

func runRepairMessageHTTP(
	cmd *cobra.Command,
	deps repairMessageCommandDeps,
	args []string,
	sourceID int64,
	audit bool,
	jsonOut bool,
) error {
	if deps.openHTTPStore == nil {
		return errors.New("repair message HTTP store is unavailable")
	}
	client, info, err := deps.openHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	req := generated.CLIRepairMessageRequest{}
	if audit {
		req.Audit = new(true)
	} else {
		reference := args[0]
		req.Reference = &reference
	}
	if sourceID > 0 {
		req.SourceID = &sourceID
	}
	if jsonOut {
		req.JSON = new(true)
	}

	var preflight func(context.Context) error
	if !audit && info.Kind == HTTPStoreLocalDaemon {
		resolvedSourceID := sourceID
		if resolvedSourceID == 0 {
			if deps.openReadOnlyStore == nil {
				return errors.New("repair message read-only store is unavailable")
			}
			st, cleanup, err := deps.openReadOnlyStore(cmd.Context())
			if err != nil {
				return err
			}
			target, resolveErr := syncer.ResolveRepairTarget(cmd.Context(), st, syncer.RepairRequest{Reference: args[0]})
			cleanup()
			if resolveErr != nil {
				return resolveErr
			}
			resolvedSourceID = target.SourceID
			req.SourceID = &resolvedSourceID
		}
		if deps.preflightReauth != nil {
			preflight = func(ctx context.Context) error {
				return deps.preflightReauth(ctx, client, info, resolvedSourceID)
			}
		}
	}

	var childExitCode int
	stderr := &childStderr{w: cmd.ErrOrStderr()}
	output := func(stream, data string) error {
		switch stream {
		case "exit_code":
			if parsed := parseStreamExitCode(data); parsed > 0 {
				childExitCode = parsed
			}
		case cliStreamStdout:
			if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
				return fmt.Errorf("write repair-message stdout: %w", err)
			}
		case cliStreamStderr:
			if _, err := fmt.Fprint(stderr, data); err != nil {
				return fmt.Errorf("write repair-message stderr: %w", err)
			}
		}
		return nil
	}
	if preflight != nil {
		err = client.RunCLIRepairMessageWithPreflight(cmd.Context(), req, preflight, output)
	} else {
		err = client.RunCLIRepairMessage(cmd.Context(), req, output)
	}
	return daemonCLIResultWithExit(cmd, stderr, err, childExitCode)
}
