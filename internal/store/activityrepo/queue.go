package activityrepo

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

type ProjectionQueueItem struct {
	MessageID int64
	Revision  int64
}

func (r *Repository) ListActivityProjectionQueueContext(
	ctx context.Context, limit int,
) ([]ProjectionQueueItem, error) {
	if limit <= 0 {
		return []ProjectionQueueItem{}, nil
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT message_id, revision
		FROM activity_projection_queue
		WHERE revision > processed_revision
		ORDER BY message_id
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("list activity projection queue: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]ProjectionQueueItem, 0, limit)
	for rows.Next() {
		var item ProjectionQueueItem
		if err := rows.Scan(&item.MessageID, &item.Revision); err != nil {
			return nil, fmt.Errorf("scan activity projection queue: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate activity projection queue: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close activity projection queue: %w", err)
	}
	return items, nil
}

func (r *Repository) ActivityWatermarkContext(ctx context.Context) (int64, error) {
	return activityrecord.Watermark(ctx, r.db)
}

func (r *Repository) SetActivityWatermarkContext(ctx context.Context, messageID int64) error {
	if messageID < 0 {
		return fmt.Errorf("%w: watermark must be non-negative", activityrecord.ErrInvalid)
	}
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		var value string
		err := tx.QueryRowContext(ctx,
			`SELECT value FROM archive_metadata WHERE key = ?`,
			activityrecord.WatermarkKey).Scan(&value)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("read archive metadata %q: %w",
				activityrecord.WatermarkKey, err)
		default:
			current, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr == nil && current >= messageID {
				return nil
			}
		}
		return dbcore.SetMetadataValue(ctx, tx,
			activityrecord.WatermarkKey, strconv.FormatInt(messageID, 10))
	})
}

// ActivityProjectionCursorContext reads a resumable pass's last committed
// message. An empty token reads the saved position regardless of its token.
// A nonempty token must match, so changed configuration starts a new pass.
func (r *Repository) ActivityProjectionCursorContext(ctx context.Context, pass, token string) (int64, error) {
	var value string
	err := r.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, "activity_spine_cursor_"+pass).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read activity %s cursor: %w", pass, err)
	}
	var progress projectionProgress
	if err := json.Unmarshal([]byte(value), &progress); err != nil {
		return 0, fmt.Errorf("decode activity %s cursor: %w", pass, err)
	}
	if progress.AfterID < 0 {
		return 0, fmt.Errorf("%w: negative activity %s cursor", activityrecord.ErrInvalid, pass)
	}
	if token != "" && progress.Token != token {
		return 0, nil
	}
	return progress.AfterID, nil
}

type projectionProgress struct {
	Token   string `json:"token"`
	AfterID int64  `json:"after_id"`
}

// SetActivityProjectionCursorContext persists progress after a batch commits.
// A crash before this write only replays that batch; projection is idempotent.
func (r *Repository) SetActivityProjectionCursorContext(ctx context.Context, pass, token string, afterID int64) error {
	if afterID < 0 {
		return fmt.Errorf("%w: negative projection cursor", activityrecord.ErrInvalid)
	}
	value, err := json.Marshal(projectionProgress{Token: token, AfterID: afterID})
	if err != nil {
		return fmt.Errorf("encode activity cursor: %w", err)
	}
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		return dbcore.SetMetadataValue(ctx, tx, "activity_spine_cursor_"+pass, string(value))
	})
}

const conversationExpandMessages = 1000

// ExpandActivityConversationQueueContext expands one bounded chunk of a dirty
// conversation. Identity coordination precedes marker and message queue locks
// so expansion serializes with source removal before either touches the queues.
// The return value reports whether a marker was claimed.
func (r *Repository) ExpandActivityConversationQueueContext(ctx context.Context, checkpoint func() error) (bool, error) {
	var pending bool
	if err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM activity_projection_conversation_queue)`).Scan(&pending); err != nil {
		return false, fmt.Errorf("check activity conversation queue: %w", err)
	}
	if !pending {
		return false, nil
	}
	if err := checkpoint(); err != nil {
		return false, err
	}
	claimed := false
	err := r.db.RetryBusy(ctx, "expand activity conversation queue", func() error {
		claimed = false
		return r.owner.WriteWithSharedIdentity(ctx, func(tx dbcore.BoundTx) error {
			skipLocked := ""
			if r.db.IsPostgreSQL() {
				skipLocked = " FOR UPDATE SKIP LOCKED"
			}
			var conversationID, afterID int64
			err := tx.QueryRowContext(ctx, (`
				SELECT conversation_id, after_message_id FROM activity_projection_conversation_queue
				ORDER BY conversation_id LIMIT ?`+skipLocked), 1).Scan(&conversationID, &afterID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("claim activity conversation: %w", err)
			}
			claimed = true
			rows, err := tx.QueryContext(ctx, (activityrecord.RequeueSQL(`
				SELECT id, 1, CURRENT_TIMESTAMP FROM messages
				WHERE conversation_id = ? AND id > ? ORDER BY id LIMIT ?
			`) + ` RETURNING message_id`), conversationID, afterID, conversationExpandMessages)
			if err != nil {
				return fmt.Errorf("expand activity conversation: %w", err)
			}
			count := 0
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan expanded activity message: %w", err)
				}
				afterID = max(afterID, id)
				count++
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("close expanded activity messages: %w", err)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("read expanded activity messages: %w", err)
			}
			if count < conversationExpandMessages {
				_, err = tx.ExecContext(ctx, `DELETE FROM activity_projection_conversation_queue WHERE conversation_id = ?`, conversationID)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE activity_projection_conversation_queue SET after_message_id = ? WHERE conversation_id = ?`, afterID, conversationID)
			}
			if err != nil {
				return fmt.Errorf("checkpoint activity conversation: %w", err)
			}
			return nil
		})
	})
	return claimed, err
}
