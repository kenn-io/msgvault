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

// ConfirmDefaultIdentity writes one confirmed identifier to a source that has
// no saved opt-out or existing confirmed identity. Best-effort: any error is
// logged and swallowed so a partially failed identity write never breaks
// ingest. Empty identifiers are a silent no-op.
//
// Skips the write when the source opted out or already has an identity row.
// Removing a source's last confirmed identity saves the default-identity
// opt-out, so scheduled sync and later add-command reruns cannot restore the
// removed identifier. A source can explicitly clear that choice with
// --no-default-identity=false.
//
// **Ordering note:** ingest commands MUST call ConfirmDefaultIdentity
// BEFORE runPostSourceCreateMigrations on the same invocation. The
// legacy [identity] migration uses set-semantics merge, so calling the
// default-identity write first and the migration second produces the
// correct merged state. Calling them in the other order populates
// account_identities with the legacy addresses first, then the
// `len(existing) > 0` guard suppresses the source's own account
// identifier entirely (regression caught in iter15). See the per-ingest
// command order in addaccount.go etc.
//
// account is the user-facing account name shown in the confirmation message.
// Callers should gate this behind the per-command --no-default-identity flag.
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
