package cmd

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
)

// syncAttempt runs one mail sync. An interrupted full sync reports that outcome,
// so that the caller can pause and resume it.
func (a *storeAPIAdapter) syncAttempt(ctx context.Context, req api.CLISyncRequest, emit func(api.CLISyncEvent) error) error {
	command := &cobra.Command{Use: "sync", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return a.syncMail(cmd, req) }}
	request := commandRequest{emit: func(stream, data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLISyncEvent{Type: stream, Data: data})
	}}
	if req.Full {
		command.Use = "sync-full"
		request.interrupted = func(out *commandOutput, _ error) error {
			return cmp.Or(out.write("outcome", "interrupted"), errCLIInterrupted)
		}
	}
	request.Args = []string{command.Use}
	return attachmentjobs.Ingest(ctx, a.attachmentMaintenance, func(ctx context.Context) error {
		return a.runRequest(ctx, request, command)
	})
}

func (a *storeAPIAdapter) syncMail(cmd *cobra.Command, req api.CLISyncRequest) error {
	if !req.Full {
		// The incremental route accepts only history recovery and folder filters.
		req.Query, req.After, req.Before, req.Limit, req.NoResume = "", "", "", 0, false
	}
	if err := validateMailRequest(req); err != nil {
		return withHint(err, commandHelpHint(cmd))
	}
	ctx := cmd.Context()
	// Registration may have stopped after saving the first source. Retry
	// deferred migrations with the daemon logger before opening the stream.
	daemonState := *invocationFromContext(ctx)
	daemonState.logger = repairLogger(a.logger)
	daemonCtx := withInvocation(ctx, &daemonState)
	migrate := func() error { return runServeMigrations(daemonCtx, a.store, &daemonState) }
	if err := migrate(); err != nil {
		return err
	}
	finish, err := preparePolicyWrite(ctx, a.store)
	if err != nil {
		return err
	}
	defer finish()
	return runManualSync(ctx, a.store, req, cmd.OutOrStdout(), migrate)
}

// Direct HTTP callers bypass the CLI's flag checks. Never let a blank
// selector or filter silently widen a sync.
func validateMailRequest(req api.CLISyncRequest) error {
	if req.Email != "" && strings.TrimSpace(req.Email) == "" {
		return errors.New("invalid account: blank value")
	}
	if req.RecoverExpiredHistory && req.Email == "" && !req.SourceIDSet {
		return errors.New("--recover-expired-history requires one explicit Gmail account or --source-id")
	}
	if req.Query != "" && strings.TrimSpace(req.Query) == "" {
		return errors.New("invalid --query: blank value")
	}
	for _, v := range req.Folders {
		if strings.TrimSpace(v) == "" {
			return errors.New("--folder cannot be blank")
		}
	}
	for _, v := range req.SkipFolders {
		if strings.TrimSpace(v) == "" {
			return errors.New("invalid --skip-folder: blank value")
		}
	}
	return validateSyncDates(req.After, req.Before)
}
