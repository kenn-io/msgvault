package cmd

import (
	"context"
	"errors"
	"log/slog"

	"go.kenn.io/msgvault/internal/store"
)

func updateSourceDisplayNameForRegistration(ctx context.Context,
	st *store.Store,
	sourceID int64,
	displayName string,
	logger *slog.Logger,
) error {
	return sourceDisplayNameResult(st.UpdateSourceDisplayNameContext(ctx, sourceID, displayName), sourceID, logger)
}

func sourceDisplayNameResult(err error, sourceID int64, logger *slog.Logger) error {
	if !errors.Is(err, store.ErrSourceSettingsInvalid) {
		return err
	}
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("source display name conflicts with another source selector; keeping current name",
		"source_id", sourceID,
	)
	return nil
}
