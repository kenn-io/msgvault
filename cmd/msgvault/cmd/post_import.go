package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
)

func runExportPostImportMigrations(ctx context.Context, out io.Writer, st *store.Store, sourceID int64, noDefaultIdentity bool, state *invocation) error {
	if sourceID == 0 {
		return nil
	}
	if state == nil || state.logger == nil {
		return errors.New("invocation state is required")
	}
	// An interrupted import has already created the source and committed
	// messages, so the identity and migration steps run on an uncancelled
	// context.
	ctx = context.WithoutCancel(ctx)
	var identityErr error
	if !noDefaultIdentity {
		source, err := st.GetSourceByIDContext(ctx, sourceID)
		if err != nil {
			identityErr = fmt.Errorf("read import source: %w", err)
		} else {
			identityops.ConfirmDefaultIdentity(
				ctx,
				out, st, source.ID,
				source.Identifier, source.Identifier, "account-identifier",
				state.logger,
			)
		}
	}
	migrationErr := runPostSourceCreateMigrationsForInvocation(ctx, st, state)
	if migrationErr != nil {
		migrationErr = fmt.Errorf("post-source-create migrations: %w", migrationErr)
	}
	return errors.Join(identityErr, migrationErr)
}
