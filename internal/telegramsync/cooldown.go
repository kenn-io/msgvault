package telegramsync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const maxCooldown = 24 * time.Hour

func cooldownPath(tokensDir string, userID int64) string {
	return filepath.Join(tokensDir, ".telegram_"+accountKey(userID)+".cooldown")
}

func withCooldown(tokensDir string, userID int64, now func() time.Time, fn func() error) error {
	path := cooldownPath(tokensDir, userID)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read Telegram cooldown: %w", err)
	}
	if until, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data))); err == nil && parseErr == nil {
		if wait := until.Sub(now()); wait > 0 {
			return &FloodWaitError{Wait: wait}
		}
	}
	err = fn()
	if flood, ok := errors.AsType[*FloodWaitError](err); ok {
		until := now().Add(min(flood.Wait, maxCooldown)).UTC()
		if saveErr := os.WriteFile(path, []byte(until.Format(time.RFC3339Nano)), 0o600); saveErr != nil {
			err = errors.Join(err, &cooldownSaveError{err: storageError(saveErr)})
		}
	}
	return err
}

type cooldownSaveError struct{ err error }

func (e *cooldownSaveError) Error() string { return "save Telegram cooldown: " + e.err.Error() }

func (e *cooldownSaveError) Unwrap() error { return e.err }
