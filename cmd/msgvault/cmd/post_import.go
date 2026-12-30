package cmd

import (
	"context"
	"errors"
	"io"

	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/store"
)

func runExportPostImportMigrations(ctx context.Context, out io.Writer, st *store.Store, sourceID int64, noDefaultIdentity bool, state *invocation) error {
	if state == nil || state.logger == nil {
		return errors.New("invocation state is required")
	}
	return importcmd.FinishSource(ctx, out, st, sourceID, noDefaultIdentity, state.logger, func(ctx context.Context) error {
		return runPostSourceCreateMigrationsForInvocation(ctx, st, state)
	})
}
