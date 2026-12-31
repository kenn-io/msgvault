package operationlog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

type OperationTokenKeyState string

const (
	OperationTokenKeyActive      OperationTokenKeyState = "active"
	OperationTokenKeyDecryptOnly OperationTokenKeyState = "decrypt_only"
)

var (
	ErrOperationTokenKeyNotFound = errors.New("operation token key not found")
	operationTokenKeyIDPattern   = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

type OperationTokenKey struct {
	KeyID     string
	KeyBytes  []byte
	State     OperationTokenKeyState
	CreatedAt time.Time
	RetiredAt *time.Time
}

func (l *Log) ActiveOperationTokenKey(ctx context.Context) (OperationTokenKey, error) {
	key, err := readActiveOperationTokenKey(ctx, l.db)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return OperationTokenKey{}, fmt.Errorf("read active operation token key: %w", err)
	}
	candidate, err := newOperationTokenKey(time.Now().UTC())
	if err != nil {
		return OperationTokenKey{}, err
	}
	var active OperationTokenKey
	err = l.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		_, insertErr := tx.ExecContext(ctx, `INSERT INTO operation_token_keys
			(key_id, key_bytes, state, created_at) VALUES (?, ?, 'active', ?)
			ON CONFLICT DO NOTHING`, candidate.KeyID, candidate.KeyBytes,
			l.owner.TimestampParam(candidate.CreatedAt))
		if insertErr != nil {
			return fmt.Errorf("create active operation token key: %w", insertErr)
		}
		var readErr error
		active, readErr = readActiveOperationTokenKey(ctx, tx)
		return readErr
	})
	return cloneOperationTokenKey(active), err
}

func (l *Log) OperationTokenKey(ctx context.Context, keyID string) (OperationTokenKey, error) {
	if !operationTokenKeyIDPattern.MatchString(keyID) {
		return OperationTokenKey{}, ErrOperationTokenKeyNotFound
	}
	key, err := scanOperationTokenKey(l.db.QueryRowContext(ctx, `
		SELECT key_id, key_bytes, state, created_at, retired_at
		FROM operation_token_keys WHERE key_id = ?`, keyID))
	if errors.Is(err, sql.ErrNoRows) {
		return OperationTokenKey{}, ErrOperationTokenKeyNotFound
	}
	if err != nil {
		return OperationTokenKey{}, fmt.Errorf("read operation token key: %w", err)
	}
	return cloneOperationTokenKey(key), nil
}

func (l *Log) RotateOperationTokenKey(ctx context.Context, rotatedAt time.Time) (OperationTokenKey, error) {
	if rotatedAt.IsZero() {
		return OperationTokenKey{}, errors.New("operation token key rotation time is required")
	}
	rotatedAt = rotatedAt.UTC()
	candidate, err := newOperationTokenKey(rotatedAt)
	if err != nil {
		return OperationTokenKey{}, err
	}
	var active OperationTokenKey
	err = l.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE operation_token_keys
			SET state = 'decrypt_only', retired_at = ? WHERE state = 'active'`,
			l.owner.TimestampParam(rotatedAt)); err != nil {
			return fmt.Errorf("retire active operation token key: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO operation_token_keys
			(key_id, key_bytes, state, created_at) VALUES (?, ?, 'active', ?)`,
			candidate.KeyID, candidate.KeyBytes, l.owner.TimestampParam(candidate.CreatedAt)); err != nil {
			return fmt.Errorf("create rotated operation token key: %w", err)
		}
		var readErr error
		active, readErr = readActiveOperationTokenKey(ctx, tx)
		return readErr
	})
	return cloneOperationTokenKey(active), err
}

func (l *Log) DeleteOperationTokenKey(ctx context.Context, keyID string) error {
	if !operationTokenKeyIDPattern.MatchString(keyID) {
		return ErrOperationTokenKeyNotFound
	}
	return l.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		result, err := tx.ExecContext(ctx,
			`DELETE FROM operation_token_keys WHERE key_id = ? AND state = 'decrypt_only'`, keyID)
		if err != nil {
			return fmt.Errorf("delete retired operation token key: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rows == 1 {
			return nil
		}
		var state OperationTokenKeyState
		err = tx.QueryRowContext(ctx, `SELECT state FROM operation_token_keys WHERE key_id = ?`, keyID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrOperationTokenKeyNotFound
		}
		if err != nil {
			return err
		}
		return errors.New("active operation token key cannot be deleted")
	})
}

func readActiveOperationTokenKey(ctx context.Context, queryer dbcore.Querier) (OperationTokenKey, error) {
	return scanOperationTokenKey(queryer.QueryRowContext(ctx, `SELECT key_id, key_bytes, state, created_at, retired_at
		FROM operation_token_keys WHERE state = 'active'`))
}

func scanOperationTokenKey(sc dbcore.Scanner) (OperationTokenKey, error) {
	var key OperationTokenKey
	var created sqliteutil.RequiredTimestamp
	var retired strictOperationNullableTimestamp
	if err := sc.Scan(&key.KeyID, &key.KeyBytes, &key.State, &created, &retired); err != nil {
		return OperationTokenKey{}, err
	}
	if !operationTokenKeyIDPattern.MatchString(key.KeyID) || len(key.KeyBytes) != 32 {
		return OperationTokenKey{}, errors.New("operation token key row is invalid")
	}
	key.CreatedAt = created.Time.UTC()
	if retired.Valid {
		value := retired.Time.UTC()
		key.RetiredAt = &value
	}
	if (key.State == OperationTokenKeyActive && key.RetiredAt != nil) ||
		(key.State == OperationTokenKeyDecryptOnly && key.RetiredAt == nil) {
		return OperationTokenKey{}, errors.New("operation token key lifecycle is invalid")
	}
	return cloneOperationTokenKey(key), nil
}

func newOperationTokenKey(createdAt time.Time) (OperationTokenKey, error) {
	keyIDBytes := make([]byte, 16)
	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyIDBytes); err != nil {
		return OperationTokenKey{}, fmt.Errorf("generate operation token key ID: %w", err)
	}
	if _, err := rand.Read(keyBytes); err != nil {
		return OperationTokenKey{}, fmt.Errorf("generate operation token key: %w", err)
	}
	return OperationTokenKey{
		KeyID: hex.EncodeToString(keyIDBytes), KeyBytes: keyBytes,
		State: OperationTokenKeyActive, CreatedAt: createdAt.UTC(),
	}, nil
}

func cloneOperationTokenKey(key OperationTokenKey) OperationTokenKey {
	key.KeyBytes = append([]byte(nil), key.KeyBytes...)
	if key.RetiredAt != nil {
		value := *key.RetiredAt
		key.RetiredAt = &value
	}
	return key
}
