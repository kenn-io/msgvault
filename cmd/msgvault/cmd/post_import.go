package cmd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
)

func runExportPostImportMigrations(ctx context.Context, st *store.Store, sourceID int64, state *invocation) error {
	if sourceID == 0 {
		return nil
	}
	if state == nil || state.logger == nil {
		return errors.New("invocation state is required")
	}
	// An interrupted import has already created the source and committed
	// messages, so the migration runs on an uncancelled context.
	if err := runPostSourceCreateMigrationsForInvocation(context.WithoutCancel(ctx), st, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}
