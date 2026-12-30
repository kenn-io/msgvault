package activityrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const (
	projectionMaxAttempts = 5
)

// ErrProjectionStale means a candidate's exact mutable-input
// observation no longer matches the archive. Callers must reload and
// reclassify it; retrying the unchanged projection cannot be correct.
type ErrProjectionStale struct { //nolint:errname // Err prefix preserves errors.As call-site clarity.
	MessageID int64
	Reason    string
}

func (err *ErrProjectionStale) Error() string {
	if err.MessageID == 0 {
		return "activity projection is stale: " + err.Reason
	}
	return fmt.Sprintf("activity projection for message %d is stale: %s",
		err.MessageID, err.Reason)
}

// ProjectionToken is the exact Task 3 observation validated again in
// the authoritative write transaction.
type ProjectionToken struct {
	MessageID               int64
	Unsent                  bool
	SourceID                int64
	LastModified            time.Time
	Queue                   activityrecord.QueueObservation
	TimezoneTransition      activityrecord.TimezoneTransition
	DirectLimitTransition   activityrecord.DirectLimitTransition
	IdentityRevision        int64
	AccountIdentityRevision int64
	ConversationID          *int64
	ConversationType        string
	MessageType             string
}

// Projection replaces one native event. A nil Event is an
// authoritative retraction.
type Projection struct {
	Token ProjectionToken
	Event *activityrecord.Event
}

// ProjectionResult summarizes committed work. Counts are zero when an
// exact replay only drains a queue generation.
type ProjectionResult struct {
	Processed       int
	EventsWritten   int
	EventsRetracted int
	ContactPersons  int
}

// ProjectActivityBatchContext atomically validates exact candidate tokens,
// replaces/retracts the spine, repairs contact state, and acknowledges the
// observed queue generations.
func (r *Repository) ProjectActivityBatchContext(
	ctx context.Context,
	items []Projection,
) (ProjectionResult, error) {
	sorted, revisions, err := validateProjectionBatch(items)
	if err != nil {
		return ProjectionResult{}, err
	}
	if len(sorted) == 0 {
		return ProjectionResult{}, nil
	}

	var lastErr error
	for range projectionMaxAttempts {
		if err := ctx.Err(); err != nil {
			return ProjectionResult{}, err
		}
		result, err := r.projectBatchOnce(ctx, sorted, revisions)
		if err == nil {
			return result, nil
		}
		var stale *ErrProjectionStale
		if errors.As(err, &stale) || !r.projectionRetryable(err) {
			return ProjectionResult{}, err
		}
		lastErr = err
	}
	return ProjectionResult{}, fmt.Errorf(
		"project activity batch: gave up after %d attempts: %w",
		projectionMaxAttempts, lastErr)
}

func validateProjectionBatch(
	items []Projection,
) ([]Projection, activityrecord.Revisions, error) {
	if len(items) == 0 {
		return nil, activityrecord.Revisions{}, nil
	}
	sorted := append([]Projection(nil), items...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Token.MessageID < sorted[j].Token.MessageID
	})
	revisions := activityrecord.Revisions{
		IdentityRevision:        sorted[0].Token.IdentityRevision,
		AccountIdentityRevision: sorted[0].Token.AccountIdentityRevision,
	}
	timezoneTransition := sorted[0].Token.TimezoneTransition
	directLimitTransition := sorted[0].Token.DirectLimitTransition
	for index := range sorted {
		item := &sorted[index]
		token := item.Token
		switch {
		case token.MessageID <= 0:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: projection message id must be positive", activityrecord.ErrInvalid)
		case token.SourceID <= 0:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: projection source id must be positive", activityrecord.ErrInvalid)
		case token.LastModified.IsZero():
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: projection last modified is required for message %d",
				activityrecord.ErrInvalid, token.MessageID)
		case token.IdentityRevision < 0 || token.AccountIdentityRevision < 0:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: projection revisions must be non-negative", activityrecord.ErrInvalid)
		case index > 0 && token.MessageID == sorted[index-1].Token.MessageID:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: duplicate projection message id %d",
				activityrecord.ErrInvalid, token.MessageID)
		case token.IdentityRevision != revisions.IdentityRevision ||
			token.AccountIdentityRevision != revisions.AccountIdentityRevision:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: one batch must share one identity epoch", activityrecord.ErrInvalid)
		case token.TimezoneTransition != timezoneTransition:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: one batch must share one timezone transition",
				activityrecord.ErrInvalid)
		case token.DirectLimitTransition != directLimitTransition:
			return nil, activityrecord.Revisions{}, fmt.Errorf(
				"%w: one batch must share one direct-counterpart transition",
				activityrecord.ErrInvalid)
		}
		if err := validateQueueObservation(token.Queue); err != nil {
			return nil, activityrecord.Revisions{}, err
		}
		if item.Event == nil {
			continue
		}
		if err := item.Event.Validate(); err != nil {
			return nil, activityrecord.Revisions{}, err
		}
		if err := validateEventToken(*item.Event, token); err != nil {
			return nil, activityrecord.Revisions{}, err
		}
		event := *item.Event
		event.Persons = activityrecord.SortedPersons(event.Persons)
		item.Event = &event
	}
	return sorted, revisions, nil
}

func validateQueueObservation(observation activityrecord.QueueObservation) error {
	if !observation.Exists {
		if observation.Revision != 0 || observation.ProcessedRevision != 0 {
			return fmt.Errorf(
				"%w: absent queue observation must have zero revisions",
				activityrecord.ErrInvalid)
		}
		return nil
	}
	if observation.Revision < 1 ||
		observation.ProcessedRevision < 0 ||
		observation.ProcessedRevision > observation.Revision {
		return fmt.Errorf("%w: invalid queue observation", activityrecord.ErrInvalid)
	}
	return nil
}

func validateEventToken(event activityrecord.Event, token ProjectionToken) error {
	switch {
	case event.MessageID != token.MessageID:
		return fmt.Errorf("%w: event message id does not match token", activityrecord.ErrInvalid)
	case event.SourceID != token.SourceID:
		return fmt.Errorf("%w: event source id does not match token", activityrecord.ErrInvalid)
	case !dbcore.EqualOptionalInt64(event.ConversationID, token.ConversationID):
		return fmt.Errorf("%w: event conversation id does not match token", activityrecord.ErrInvalid)
	case !event.ProjectedLastModified.Equal(token.LastModified):
		return fmt.Errorf("%w: event last modified does not match token", activityrecord.ErrInvalid)
	case event.ProjectedIdentityRevision != token.IdentityRevision ||
		event.ProjectedAccountIdentityRevision != token.AccountIdentityRevision:
		return fmt.Errorf("%w: event identity epoch does not match token", activityrecord.ErrInvalid)
	}
	if token.TimezoneTransition.Target != "" {
		switch event.DatePrecision {
		case "timestamp":
			if event.Timezone != token.TimezoneTransition.Target {
				return fmt.Errorf(
					"%w: timestamp event timezone does not match transition target",
					activityrecord.ErrInvalid)
			}
			location, err := time.LoadLocation(token.TimezoneTransition.Target)
			if err != nil {
				return fmt.Errorf(
					"%w: transition target timezone is invalid",
					activityrecord.ErrInvalid)
			}
			local := event.OccurredAt.UTC().In(location)
			_, offsetSeconds := local.Zone()
			if event.UTCOffsetMinutes != offsetSeconds/60 ||
				event.LocalDate != local.Format(time.DateOnly) {
				return fmt.Errorf(
					"%w: timestamp event date does not match transition target",
					activityrecord.ErrInvalid)
			}
		case "day":
			if event.Timezone != "UTC" || event.UTCOffsetMinutes != 0 ||
				event.LocalDate != event.OccurredAt.UTC().Format(time.DateOnly) {
				return fmt.Errorf(
					"%w: day event must remain UTC and calendar-stable",
					activityrecord.ErrInvalid)
			}
		}
	}
	expectedRef := activityrecord.RefKindMessage
	expectedChannel := activityrecord.ChannelOther
	if activityrecord.IsMeetingMessageType(token.MessageType) {
		expectedRef = activityrecord.RefKindMeeting
		expectedChannel = activityrecord.ChannelMeeting
	} else {
		switch token.ConversationType {
		case "email_thread":
			expectedChannel = activityrecord.ChannelEmail
		case "chat", "group_chat", "direct_chat", "channel":
			expectedChannel = activityrecord.ChannelChat
		}
	}
	if event.RefKind != expectedRef || event.Channel != expectedChannel {
		return fmt.Errorf(
			"%w: event classification does not match message inputs",
			activityrecord.ErrInvalid)
	}
	switch {
	case event.Direction == activityrecord.DirectionObserved &&
		(event.OwnerSourceID != nil || event.OwnerAddress != ""):
		return fmt.Errorf(
			"%w: observed event cannot carry an owner", activityrecord.ErrInvalid)
	case event.Direction != activityrecord.DirectionObserved &&
		(event.OwnerSourceID == nil || *event.OwnerSourceID != token.SourceID):
		return fmt.Errorf(
			"%w: contact event owner source does not match message source",
			activityrecord.ErrInvalid)
	}
	return nil
}

type projectionAttempt struct {
	item       Projection
	old        *activityrecord.Event
	exact      bool
	reserved   bool
	directOld  []int64
	directNext []int64
}

func (r *Repository) projectBatchOnce(
	ctx context.Context,
	items []Projection,
	revisions activityrecord.Revisions,
) (ProjectionResult, error) {
	result := ProjectionResult{Processed: len(items)}
	err := r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		currentIdentity, err := dbcore.IdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		currentAccount, err := dbcore.AccountIdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		if currentIdentity != revisions.IdentityRevision ||
			currentAccount != revisions.AccountIdentityRevision {
			return &ErrProjectionStale{Reason: "identity epoch changed"}
		}
		if err := r.validateTimezoneTransition(
			ctx, tx, items[0].Token.TimezoneTransition); err != nil {
			return err
		}
		if err := r.validateDirectLimitTransition(
			ctx, tx, items[0].Token.DirectLimitTransition); err != nil {
			return err
		}

		attempts := make([]projectionAttempt, len(items))
		for index, item := range items {
			if err := r.validateMessage(ctx, tx, item.Token); err != nil {
				return err
			}
			attempts[index].item = item
		}
		for index := range attempts {
			reserved, err := r.validateQueue(
				ctx, tx, attempts[index].item.Token)
			if err != nil {
				return err
			}
			attempts[index].reserved = reserved
		}

		recompute := make(map[int64]struct{})
		contactUpdated := make(map[int64]struct{})
		var additions []activityrecord.Event
		for index := range attempts {
			attempt := &attempts[index]
			old, err := activityrecord.LoadEvent(
				ctx, tx, attempt.item.Token.MessageID)
			if err != nil {
				return err
			}
			attempt.old = old
			attempt.exact = activityrecord.EventsEqual(old, attempt.item.Event)
			attempt.directOld = activityrecord.DirectPersons(old)
			attempt.directNext = activityrecord.DirectPersons(attempt.item.Event)
			if attempt.exact {
				continue
			}
			if old == nil && attempt.item.Event != nil {
				additions = append(additions, *attempt.item.Event)
				for _, personID := range attempt.directNext {
					contactUpdated[personID] = struct{}{}
				}
				continue
			}
			for _, personID := range attempt.directOld {
				recompute[personID] = struct{}{}
				contactUpdated[personID] = struct{}{}
			}
			for _, personID := range attempt.directNext {
				recompute[personID] = struct{}{}
				contactUpdated[personID] = struct{}{}
			}
		}
		recomputeIDs := slices.Sorted(maps.Keys(recompute))
		if err := activityrecord.LockContactPersons(ctx, tx, r.contactLockChunk, recomputeIDs); err != nil {
			return err
		}
		preexistingDirty, err := r.contactDirtyState(ctx, tx, recompute)
		if err != nil {
			return err
		}
		reconciled := false
		if len(contactUpdated) > 0 {
			reconciled, err = activityrecord.EpochReconciled(ctx, tx, revisions)
			if err != nil {
				return err
			}
		}

		for index := range attempts {
			attempt := &attempts[index]
			if attempt.exact {
				continue
			}
			if attempt.item.Event == nil {
				if attempt.old != nil {
					if _, err := tx.ExecContext(ctx,
						`DELETE FROM activity_events WHERE message_id = ?`,
						attempt.item.Token.MessageID); err != nil {
						return fmt.Errorf("retract activity event %d: %w",
							attempt.item.Token.MessageID, err)
					}
					result.EventsRetracted++
				}
				continue
			}
			if err := activityrecord.ReplaceEvent(ctx, tx, *attempt.item.Event); err != nil {
				return err
			}
			result.EventsWritten++
		}

		for _, event := range additions {
			for _, link := range event.Persons {
				if link.Evidence != activityrecord.EvidenceDirect {
					continue
				}
				if err := activityrecord.ApplyContactAddition(
					ctx, tx, link.PersonID, event, revisions, reconciled); err != nil {
					return err
				}
			}
		}

		for _, personID := range recomputeIDs {
			clearDirty := reconciled && !preexistingDirty[personID]
			if err := activityrecord.RecomputeContact(
				ctx, tx, r.rules, personID, revisions, clearDirty); err != nil {
				return err
			}
		}
		result.ContactPersons = len(contactUpdated)

		for index := range attempts {
			if err := r.acknowledgeQueue(
				ctx, tx, attempts[index].item.Token, attempts[index].reserved); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

func (r *Repository) validateTimezoneTransition(
	ctx context.Context,
	tx dbcore.BoundTx,
	observed activityrecord.TimezoneTransition,
) error {
	current, err := activityrecord.ReadTimezoneTransition(ctx, tx)
	if err != nil {
		return err
	}
	if current != observed {
		return &ErrProjectionStale{Reason: "timezone transition changed"}
	}
	return nil
}

func (r *Repository) validateDirectLimitTransition(
	ctx context.Context,
	tx dbcore.BoundTx,
	observed activityrecord.DirectLimitTransition,
) error {
	current, err := activityrecord.ReadDirectLimitTransition(ctx, tx)
	if err != nil {
		return err
	}
	if current != observed {
		return &ErrProjectionStale{
			Reason: "direct-counterpart transition changed",
		}
	}
	return nil
}

func (r *Repository) validateMessage(
	ctx context.Context,
	tx dbcore.BoundTx,
	token ProjectionToken,
) error {
	var (
		sourceID       int64
		conversationID sql.NullInt64
		messageType    string
		lastModified   sql.NullTime
	)
	err := tx.QueryRowContext(ctx, `
		SELECT source_id, conversation_id, COALESCE(message_type, ''), last_modified
		FROM messages
		WHERE id = ?`+tx.SelectForUpdate(),
		token.MessageID,
	).Scan(&sourceID, &conversationID, &messageType, &lastModified)
	if errors.Is(err, sql.ErrNoRows) {
		return &ErrProjectionStale{
			MessageID: token.MessageID,
			Reason:    "message no longer exists",
		}
	}
	if err != nil {
		return fmt.Errorf("lock activity message %d: %w", token.MessageID, err)
	}
	var unsent bool
	if err := tx.QueryRowContext(ctx, `SELECT `+r.rules.Unsent+`
		FROM messages m LEFT JOIN sources src ON src.id = m.source_id
		WHERE m.id = ?`, token.MessageID).Scan(&unsent); err != nil {
		return fmt.Errorf("read activity unsent status for message %d: %w", token.MessageID, err)
	}
	if !lastModified.Valid ||
		unsent != token.Unsent ||
		sourceID != token.SourceID ||
		messageType != token.MessageType ||
		!lastModified.Time.Equal(token.LastModified) ||
		!dbcore.EqualOptionalInt64(dbcore.NullInt64(conversationID), token.ConversationID) {
		return &ErrProjectionStale{
			MessageID: token.MessageID,
			Reason:    "message inputs changed",
		}
	}
	conversationType := ""
	if conversationID.Valid {
		err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(conversation_type, '') FROM conversations WHERE id = ?`,
			conversationID.Int64).Scan(&conversationType)
		if errors.Is(err, sql.ErrNoRows) {
			return &ErrProjectionStale{
				MessageID: token.MessageID,
				Reason:    "conversation no longer exists",
			}
		}
		if err != nil {
			return fmt.Errorf("read activity conversation %d: %w",
				conversationID.Int64, err)
		}
	}
	if conversationType != token.ConversationType {
		return &ErrProjectionStale{
			MessageID: token.MessageID,
			Reason:    "conversation type changed",
		}
	}
	return nil
}

func (r *Repository) validateQueue(
	ctx context.Context,
	tx dbcore.BoundTx,
	token ProjectionToken,
) (bool, error) {
	var revision, processed int64
	err := tx.QueryRowContext(ctx, `
		SELECT revision, processed_revision
		FROM activity_projection_queue
		WHERE message_id = ?`+tx.SelectForUpdate(),
		token.MessageID,
	).Scan(&revision, &processed)
	if errors.Is(err, sql.ErrNoRows) {
		if token.Queue.Exists {
			return false, &ErrProjectionStale{
				MessageID: token.MessageID,
				Reason:    "queue observation disappeared",
			}
		}
		statement := tx.InsertOrIgnore(`
			INSERT OR IGNORE INTO activity_projection_queue
				(message_id, revision, processed_revision)
			VALUES (?, 1, 0)`)
		result, err := tx.ExecContext(ctx, statement, token.MessageID)
		if err != nil {
			return false, fmt.Errorf(
				"reserve activity queue for message %d: %w", token.MessageID, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("inspect activity queue reservation: %w", err)
		}
		if affected != 1 {
			return false, &ErrProjectionStale{
				MessageID: token.MessageID,
				Reason:    "legacy queue reservation lost a race",
			}
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock activity queue for message %d: %w",
			token.MessageID, err)
	}
	if !token.Queue.Exists ||
		revision != token.Queue.Revision ||
		processed != token.Queue.ProcessedRevision {
		return false, &ErrProjectionStale{
			MessageID: token.MessageID,
			Reason:    "queue generation changed",
		}
	}
	return false, nil
}

func (r *Repository) acknowledgeQueue(
	ctx context.Context,
	tx dbcore.BoundTx,
	token ProjectionToken,
	reserved bool,
) error {
	revision := token.Queue.Revision
	processed := token.Queue.ProcessedRevision
	if reserved {
		revision = 1
		processed = 0
	}
	if revision == processed {
		return nil
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE activity_projection_queue
		SET processed_revision = ?
		WHERE message_id = ?
		  AND revision = ?
		  AND processed_revision = ?
	`, revision, token.MessageID, revision, processed)
	if err != nil {
		return fmt.Errorf("acknowledge activity queue for message %d: %w",
			token.MessageID, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect activity queue acknowledgement: %w", err)
	}
	if affected != 1 {
		return &ErrProjectionStale{
			MessageID: token.MessageID,
			Reason:    "queue acknowledgement lost compare-and-swap",
		}
	}
	return nil
}

func (r *Repository) contactDirtyState(
	ctx context.Context,
	tx dbcore.BoundTx,
	personIDs map[int64]struct{},
) (map[int64]bool, error) {
	result := make(map[int64]bool, len(personIDs))
	for _, personID := range slices.Sorted(maps.Keys(personIDs)) {
		var dirty sql.NullTime
		err := tx.QueryRowContext(ctx,
			`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`,
			personID).Scan(&dirty)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read contact dirtiness for person %d: %w",
				personID, err)
		}
		result[personID] = dirty.Valid
	}
	return result, nil
}

func (r *Repository) projectionRetryable(err error) bool {
	if r.db.IsBusyError(err) {
		return true
	}
	var sqlState interface {
		error
		SQLState() string
	}
	return errors.As(err, &sqlState) && sqlState.SQLState() == "40001"
}
