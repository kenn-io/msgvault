package apiimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

var ErrUnavailable = errors.New("importer is unavailable")

type Status string

const (
	StatusCreated Status = "created"
	StatusUpdated Status = "updated"
)

type Result struct {
	Status          Status
	SourceID        int64
	MessageID       int64
	SourceMessageID string
}

type Hooks struct {
	AfterSourceSetup func() error
	RefreshCache     func(context.Context, string) error
}

// Source is the import source an item is archived under.
type Source struct {
	Type         string
	Identifier   string
	DisplayName  string
	AccountEmail string
}

// Write reports what persisting one item did. Changed means the archive
// write committed, even when a later step returned an error.
type Write struct {
	MessageID int64
	Created   bool
	Changed   bool
	// Counts replaces the one-item sync-run counts when a write archived
	// several messages.
	Counts *store.Checkpoint
}

// Item is one validated item and the function that archives it.
type Item struct {
	Source          Source
	SourceMessageID string
	// ExcludeFromReattribution keeps this item's stored message out of the
	// re-attribution that a newly confirmed account address runs, for a
	// writer that derives its attribution itself.
	ExcludeFromReattribution bool
	// Unchanged checks for a stored item before starting a sync run.
	Unchanged func(ctx context.Context, st *store.Store, sourceID int64) (messageID int64, ok bool, err error)
	// Write persists the item through st, which is scoped to the import's
	// sync run.
	Write func(ctx context.Context, st *store.Store, sourceID int64) (Write, error)
}

// Importer runs one item through source setup, a sync run, the item's write
// and the analytics cache refresh.
type Importer struct {
	store  *store.Store
	kind   string
	hooks  Hooks
	logger *slog.Logger

	beforeCheckpoint func()
	releaseSource    func(*store.SyncExecution) error
}

// NewImporter returns an importer whose errors and logs name kind, such as
// "meeting import".
func NewImporter(s *store.Store, kind string, hooks Hooks) *Importer {
	return &Importer{
		store: s, kind: kind, hooks: hooks, logger: slog.Default(),
		releaseSource: (*store.SyncExecution).Release,
	}
}

// WithLogger sets the logger used for best-effort post-import work.
func (i *Importer) WithLogger(logger *slog.Logger) *Importer {
	if logger != nil {
		i.logger = logger
	}
	return i
}

func (i *Importer) Available() bool {
	return i != nil && i.store != nil
}

// Import sets up the item's source, archives the item, and then refreshes the
// analytics cache. An error does not mean nothing was archived: the write can
// commit before a later step fails.
func (i *Importer) Import(ctx context.Context, item Item) (Result, error) {
	var result Result
	if !i.Available() {
		return Result{}, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	src := item.Source

	source, err := i.store.GetOrCreateSourceContext(ctx, src.Type, src.Identifier)
	if err != nil {
		return Result{}, fmt.Errorf("resolve %s source: %w", i.kind, err)
	}
	result.SourceID = source.ID
	result.SourceMessageID = item.SourceMessageID

	displayName := src.DisplayName
	if displayName == "" && (!source.DisplayName.Valid || strings.TrimSpace(source.DisplayName.String) == "") {
		displayName = src.Identifier
	}
	if displayName != "" && (!source.DisplayName.Valid || source.DisplayName.String != displayName) {
		if err := i.store.UpdateSourceDisplayNameContext(ctx, source.ID, displayName); err != nil {
			if !errors.Is(err, store.ErrSourceSettingsInvalid) {
				return result, fmt.Errorf("update %s source display name: %w", i.kind, err)
			}
			i.logger.WarnContext(ctx,
				i.kind+" source display name conflicts with another source selector; keeping current name",
				"source_id", source.ID,
			)
		}
	}
	excluded := ""
	if item.ExcludeFromReattribution {
		excluded = item.SourceMessageID
	}
	if err := i.store.AddAccountIdentityAndRefreshMessageAttributionContext(
		ctx, source.ID, src.AccountEmail, "account-email", excluded,
	); err != nil {
		return result, fmt.Errorf("confirm %s source identity: %w", i.kind, err)
	}
	if i.hooks.AfterSourceSetup != nil {
		if err := i.hooks.AfterSourceSetup(); err != nil {
			return result, fmt.Errorf("run post-source setup: %w", err)
		}
	}
	refresh, err := i.archive(ctx, source.ID, item, &result)
	if refresh {
		// Archived changes need a refresh even when the request was canceled.
		i.refreshCache(context.WithoutCancel(ctx), src.Type+":"+src.Identifier, source.ID, item.SourceMessageID)
	}
	return result, err
}

// archive writes the item while it owns the source. When it returns, the sync
// run is final and the source has been released. refresh reports whether the
// analytics cache may be behind the archive, which a failed import can also
// cause.
func (i *Importer) archive(
	ctx context.Context, sourceID int64, item Item, result *Result,
) (refresh bool, retErr error) {
	execution, err := i.store.AcquireSyncExecutionContext(ctx, sourceID)
	if err != nil {
		return false, fmt.Errorf("acquire %s source: %w", i.kind, err)
	}
	// Deferred so that a panicking writer cannot keep the source.
	defer func() {
		err := i.releaseSource(execution)
		if err == nil {
			return
		}
		// The source can still be owned, which would block every later
		// import. Release does nothing if ownership has already ended.
		err = errors.Join(err, i.releaseSource(execution))
		retErr = errors.Join(retErr, fmt.Errorf("release %s source: %w", i.kind, err))
	}()

	repairStats := false
	if item.Unchanged != nil {
		latest, err := i.store.GetLatestSyncContext(ctx, sourceID, 0)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return false, fmt.Errorf("lookup latest %s sync: %w", i.kind, err)
		}
		repairStats = err == nil && latest.Status != store.SyncStatusCompleted
		if !repairStats {
			messageID, ok, err := item.Unchanged(ctx, i.store, sourceID)
			if err != nil {
				return false, err
			}
			if ok {
				result.MessageID = messageID
				result.Status = StatusUpdated
				i.store.AttachSavedContacts(ctx)
				// The account identity can have re-attributed earlier
				// messages; the refresh's own staleness check decides
				// whether a build is due.
				return true, nil
			}
		}
	}

	syncID, err := execution.StartSyncContext(ctx, item.Source.Type, "")
	if err != nil {
		return false, fmt.Errorf("start %s sync: %w", i.kind, err)
	}
	st := i.store.ScopedToSync(sourceID, syncID)
	checkpoint := &store.Checkpoint{}
	changed, err := i.runSync(ctx, st, sourceID, syncID, item, repairStats, checkpoint, result)
	if err == nil {
		return true, nil
	}
	// The failed run must be recorded even when the request was canceled.
	if failErr := st.FailSyncWithCheckpointContext(
		context.WithoutCancel(ctx), syncID, err.Error(), checkpoint,
	); failErr != nil {
		err = errors.Join(err, fmt.Errorf("record failed %s sync: %w", i.kind, failErr))
	}
	return changed, err
}

// runSync writes the item and completes its sync run. Completion is the last
// step, so an error always means the run still has to be recorded as failed.
// changed and checkpoint report what the write committed, also on an error.
func (i *Importer) runSync(
	ctx context.Context, st *store.Store, sourceID, syncID int64, item Item,
	repairStats bool, checkpoint *store.Checkpoint, result *Result,
) (changed bool, err error) {
	write, err := item.Write(ctx, st, sourceID)
	if write.MessageID != 0 {
		result.MessageID = write.MessageID
		result.Status = StatusUpdated
		checkpoint.MessagesProcessed = 1
		if write.Created {
			result.Status = StatusCreated
			checkpoint.MessagesAdded = 1
		} else if write.Changed {
			checkpoint.MessagesUpdated = 1
		}
	}
	if write.Counts != nil {
		*checkpoint = *write.Counts
	}
	if err != nil {
		return write.Changed, err
	}
	if repairStats {
		if err := st.RecomputeConversationStatsContext(ctx, sourceID); err != nil {
			return write.Changed, fmt.Errorf("repair %s conversation stats: %w", i.kind, err)
		}
	}
	if i.beforeCheckpoint != nil {
		i.beforeCheckpoint()
	}
	if err := st.UpdateSyncCheckpointContext(ctx, syncID, checkpoint); err != nil {
		return write.Changed, fmt.Errorf("checkpoint %s sync: %w", i.kind, err)
	}
	if err := st.CompleteSyncContext(ctx, syncID, ""); err != nil {
		return write.Changed, fmt.Errorf("complete %s sync: %w", i.kind, err)
	}
	return write.Changed, nil
}

func (i *Importer) refreshCache(ctx context.Context, label string, sourceID int64, sourceMessageID string) {
	if i.hooks.RefreshCache == nil {
		return
	}
	// Best effort: the import's result is already decided.
	if err := i.hooks.RefreshCache(ctx, label); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		i.logger.Error(i.kind+" analytics cache refresh failed",
			"source", label,
			"source_id", sourceID,
			"source_message_id", sourceMessageID,
			"error", err,
		)
	}
}
