// Package pushsync reconciles IMAP and Gmail notifications with scheduled account syncs.
package pushsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/syncerr"
)

const (
	sourceTypeIMAP  = "imap"
	sourceTypeGmail = "gmail"
)

var (
	ErrBinding    = errors.New("enable a schedule using the active source's exact account identifier")
	ErrIncomplete = errors.New("email push sync incomplete")
	// Preserve network classification without retaining provider text or addresses.
	errEmailPushTransient = &net.OpError{Op: "email push reconciliation", Err: ErrIncomplete}
)

// ProviderFailure redacts provider errors before recording source health or sync status.
func ProviderFailure(sourceID int64, cause error) error {
	return emailPushFailure(sourceID, "provider synchronization failed", cause)
}

// Retain only fixed stage labels and allowlisted remediation. A provider cause
// may contain credential or URL data and must not enter status or sync errors.
type emailPushReconciliationError struct {
	sourceID  int64
	reason    string
	transient bool
}

func (e *emailPushReconciliationError) Error() string {
	return fmt.Sprintf("%s: source %d: %s", ErrIncomplete, e.sourceID, e.reason)
}

func (e *emailPushReconciliationError) Unwrap() error {
	if e.transient {
		return errEmailPushTransient
	}
	return ErrIncomplete
}

func emailPushFailure(sourceID int64, reason string, cause error) error {
	if cause != nil {
		if previous, ok := errors.AsType[*emailPushReconciliationError](cause); ok {
			if previous != nil {
				reason = previous.reason
			}
		} else if credential, ok := errors.AsType[*provideridentity.GmailCredentialError](cause); ok {
			if credential != nil && credential.Remediation() != "" {
				reason += ": " + credential.Remediation()
			}
		} else if stopped, ok := errors.AsType[*syncer.HistoryRecoveryStoppedError](cause); ok && stopped != nil {
			reason += ": " + stopped.Remediation()
		} else if errors.Is(cause, context.Canceled) {
			reason += ": canceled"
		} else if errors.Is(cause, context.DeadlineExceeded) {
			reason += ": deadline exceeded"
		} else if _, ok := errors.AsType[net.Error](cause); ok {
			reason += ": transient network failure"
		}
	}
	return &emailPushReconciliationError{sourceID: sourceID, reason: reason, transient: syncerr.IsTransientNetwork(cause)}
}

// A binding is a startup snapshot of identity, never an alias/display selector.
// Re-read it at admission, inside the gate, and after reconciliation so a
// replacement row cannot inherit pending hints.
type emailPushBinding struct {
	sourceID   int64
	sourceType string
	identifier string
	token      string
}

func (b emailPushBinding) current(ctx context.Context, st *store.Store) (*store.Source, error) {
	src, err := st.EmailPushBoundSource(ctx, b.sourceID, b.token)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrSourceNotFound) || errors.Is(err, store.ErrSourceRetired) {
			return nil, ErrBinding
		}
		return nil, err
	}
	if src.SourceType != b.sourceType || src.Identifier != b.identifier || src.HistoryOnly || src.MergedIntoSourceID != 0 {
		return nil, ErrBinding
	}
	return src, nil
}

// Bindings maps exact account identifiers to the source identities seen at startup.
type Bindings map[string]emailPushBinding

// Bind selects scheduled accounts that can accept provider notifications.
func Bind(ctx context.Context, cfg *config.Config, st *store.Store, sched *scheduler.Scheduler, logger *slog.Logger) (Bindings, error) {
	if err := cfg.EmailPush.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	type selection struct {
		id         int64
		sourceType string
		label      string
	}
	selected := make([]selection, 0, len(cfg.EmailPush.IMAPSourceIDs)+len(cfg.EmailPush.Gmail))
	for _, id := range cfg.EmailPush.IMAPSourceIDs {
		selected = append(selected, selection{id: id, sourceType: sourceTypeIMAP, label: "IMAP"})
	}
	for _, entry := range cfg.EmailPush.Gmail {
		selected = append(selected, selection{id: entry.SourceID, sourceType: sourceTypeGmail, label: "Gmail"})
	}
	bindings := make(Bindings, len(selected))
	for _, item := range selected {
		id := item.id
		skipMsg := "email push " + item.label + " source skipped; polling fallback retained"
		src, token, err := st.BindEmailPushSource(ctx, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrSourceNotFound) {
				logger.Warn(skipMsg, "source_id", id, "reason", "source not found")
				continue
			}
			if errors.Is(err, store.ErrSourceRetired) {
				logger.Warn(skipMsg, "source_id", id, "reason", "source is retired")
				continue
			}
			if errors.Is(err, store.ErrSourceSettingsInvalid) {
				logger.Warn(skipMsg, "source_id", id, "reason", "source is not "+item.label)
				continue
			}
			return nil, fmt.Errorf("email push source %d: %w", id, err)
		}
		if src.SourceType != item.sourceType {
			logger.Warn(skipMsg, "source_id", id, "reason", "source is not "+item.label)
			continue
		}
		if src.HistoryOnly || src.MergedIntoSourceID != 0 {
			logger.Warn(skipMsg, "source_id", id, "reason", "source is retired")
			continue
		}
		matching := 0
		disabledOrUnscheduled := false
		for _, account := range cfg.Accounts {
			if account.Email == src.Identifier {
				if !account.Enabled || account.Schedule == "" {
					disabledOrUnscheduled = true
					break
				}
				matching++
			}
		}
		if disabledOrUnscheduled {
			logger.Warn(skipMsg, "source_id", id, "reason", "source needs an enabled account schedule")
			continue
		}
		if matching != 1 || !sched.IsScheduled(src.Identifier) {
			logger.Warn(skipMsg, "source_id", id, "reason", "source needs exactly one enabled schedule using its account identifier")
			continue
		}
		if _, duplicate := bindings[src.Identifier]; duplicate {
			logger.Warn(skipMsg, "source_id", id, "reason", "source shares a canonical account key")
			continue
		}
		bindings[src.Identifier] = emailPushBinding{sourceID: id, sourceType: src.SourceType, identifier: src.Identifier, token: token}
	}
	return bindings, nil
}

type SourceRun func(context.Context, *store.Source) (*gmail.SyncSummary, error)

// WakeSync is installed only for provider wake passes. Ordinary
// cron/manual selectors and their status/error conventions remain unchanged.
func (bindings Bindings) WakeSync(st *store.Store, run SourceRun) scheduler.SyncFunc {
	return func(ctx context.Context, identifier string) error {
		binding, ok := bindings[identifier]
		if !ok {
			return ErrBinding
		}
		src, err := binding.current(ctx, st)
		if err != nil {
			return err
		}
		summary, err := run(ctx, src)
		if err != nil {
			return ProviderFailure(binding.sourceID, err)
		}
		if jobctx.StopRequested(ctx) {
			return emailPushFailure(binding.sourceID, "provider synchronization stopped", nil)
		}
		if summary == nil {
			return emailPushFailure(binding.sourceID, "Sync completion unknown", nil)
		}
		if summary.Errors != 0 {
			return emailPushFailure(binding.sourceID, "Some mail could not be archived", nil)
		}
		if _, err := binding.current(ctx, st); err != nil {
			return err
		}
		checkpoint, err := st.GetLatestCheckpointedSyncContext(ctx, binding.sourceID)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return emailPushFailure(binding.sourceID, "Could not check sync recovery", err)
		}
		if checkpoint != nil {
			return emailPushFailure(binding.sourceID, "Sync recovery incomplete", nil)
		}
		return nil
	}
}
