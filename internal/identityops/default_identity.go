package identityops

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// ConfirmDefaultIdentity confirms the default unless the source opted out or already has an identity.
func ConfirmDefaultIdentity(ctx context.Context, out io.Writer, s *store.Store, sourceID int64, account, identifier, signal string, logger *slog.Logger) {
	id := strings.TrimSpace(identifier)
	if id == "" {
		return
	}
	src, err := s.GetSourceByIDContext(ctx, sourceID)
	var cfg struct {
		NoDefaultIdentity bool `json:"no_default_identity"`
	}
	if err == nil && src.SyncConfig.Valid {
		err = json.Unmarshal([]byte(src.SyncConfig.String), &cfg)
	}
	if err != nil {
		logger.Warn("auto-default-identity preference check failed",
			"source_id", sourceID, "account", account, "error", err.Error())
		return
	}
	if cfg.NoDefaultIdentity {
		return
	}
	existing, err := s.ListAccountIdentitiesContext(ctx, sourceID)
	if err != nil {
		logger.Warn("auto-default-identity precheck failed",
			"source_id", sourceID,
			"account", account,
			"error", err.Error())
		return
	}
	if len(existing) > 0 {
		return
	}
	if err := s.AddAccountIdentityContext(ctx, sourceID, id, signal); err != nil {
		logger.Warn("auto-default-identity write failed",
			"source_id", sourceID,
			"account", account,
			"identifier", id,
			"signal", signal,
			"error", err.Error())
		return
	}
	_, _ = fmt.Fprintf(out, "Confirmed identity %s on %s (signal: %s).\n", id, account, signal)
}
