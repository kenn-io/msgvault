package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const webhookStatePrefix = "webhook:v1:"

type WebhookState struct {
	At            time.Time `json:"at"`
	AfterID       int64     `json:"after_id"`
	AfterRow      bool      `json:"after_row"`
	Failures      int       `json:"failures"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
}

func (s *Store) LoadWebhookState(ctx context.Context, name string) (WebhookState, []byte, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, webhookStatePrefix+name).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return WebhookState{}, nil, nil
	}
	if err != nil {
		return WebhookState{}, nil, fmt.Errorf("load webhook state: %w", err)
	}
	var state WebhookState
	if err = json.Unmarshal([]byte(raw), &state); err != nil {
		return WebhookState{}, nil, fmt.Errorf("decode webhook state: %w", err)
	}
	return state, []byte(raw), nil
}

// EncodeWebhookState returns the exact bytes used by the state CAS.
func EncodeWebhookState(state WebhookState) ([]byte, error) { return json.Marshal(state) }

func (s *Store) AdvanceWebhookState(ctx context.Context, name string, before []byte, after WebhookState) (bool, error) {
	value, err := EncodeWebhookState(after)
	if err != nil {
		return false, err
	}
	var swapped bool
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		var result sql.Result
		var err error
		if before == nil {
			result, err = q.Exec(`INSERT INTO archive_metadata (key,value) VALUES (?,?) ON CONFLICT (key) DO NOTHING`, webhookStatePrefix+name, string(value))
		} else {
			result, err = q.Exec(`UPDATE archive_metadata SET value=? WHERE key=? AND value=?`, string(value), webhookStatePrefix+name, string(before))
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		swapped = n == 1
		return err
	})
	if err != nil {
		return false, fmt.Errorf("advance webhook state: %w", err)
	}
	return swapped, nil
}

func (s *Store) PruneWebhookStates(ctx context.Context, keep []string) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key FROM archive_metadata WHERE key LIKE ?`, webhookStatePrefix+"%")
	if err != nil {
		return 0, fmt.Errorf("list webhook states: %w", err)
	}
	var remove []string
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			break
		}
		if !slices.Contains(keep, strings.TrimPrefix(key, webhookStatePrefix)) {
			remove = append(remove, key)
		}
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, key := range remove {
		result, err := s.db.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key=?`, key)
		if err != nil {
			return count, fmt.Errorf("prune webhook state: %w", err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return count, err
		}
		count += int(n)
	}
	return count, nil
}
