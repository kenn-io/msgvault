package telegramsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gofrs/flock"
	"github.com/gotd/td/session"
	"go.kenn.io/msgvault/internal/fileutil"
)

const SourceType = "telegram_sync"

const credentialsVersion = 1

type Credentials struct {
	Version int    `json:"version"`
	UserID  int64  `json:"user_id"`
	APIID   int    `json:"api_id"`
	APIHash string `json:"api_hash"`
	Session []byte `json:"session"`
}

func Identifier(userID int64) string {
	return "user" + strconv.FormatInt(userID, 10)
}

func ParseIdentifier(identifier string) (int64, error) {
	if len(identifier) <= len("user") || identifier[:len("user")] != "user" {
		return 0, fmt.Errorf("telegram account %q is not of the form user<id>", identifier)
	}
	id, err := strconv.ParseInt(identifier[len("user"):], 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("telegram account %q is not of the form user<id>", identifier)
	}
	return id, nil
}

var secureReplaceCredentials = fileutil.SecureReplaceFile

func accountKey(userID int64) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(userID, 10)))
	return hex.EncodeToString(sum[:12])
}

func tokenPath(tokensDir string, userID int64) string {
	return filepath.Join(tokensDir, "telegram_"+accountKey(userID)+".json")
}

func pendingTokenPath(tokensDir string, userID int64) string {
	return filepath.Join(tokensDir, "pending_telegram_"+accountKey(userID)+".json")
}

func lockPath(tokensDir string, userID int64) string {
	return filepath.Join(tokensDir, ".telegram_"+accountKey(userID)+".lock")
}

func WithSessionLock(ctx context.Context, tokensDir string, userID int64, fn func() error) (retErr error) {
	if userID <= 0 {
		return errors.New("telegram user ID must be positive")
	}
	if err := fileutil.SecureMkdirAll(tokensDir, 0o700); err != nil {
		return fmt.Errorf("create tokens dir: %w", err)
	}
	lock := flock.New(lockPath(tokensDir, userID), flock.SetPermissions(0o600))
	locked, err := lock.TryLockContext(ctx, 50*time.Millisecond)
	if err != nil {
		return fmt.Errorf("lock Telegram session: %w", err)
	}
	if !locked {
		return fmt.Errorf("lock Telegram session: %w", ctx.Err())
	}
	defer func() {
		if err := lock.Unlock(); err != nil && retErr == nil {
			retErr = fmt.Errorf("unlock Telegram session: %w", err)
		}
	}()
	return fn()
}

func SaveCredentials(tokensDir string, creds Credentials) error {
	return writeCredentials(tokensDir, tokenPath(tokensDir, creds.UserID), creds)
}

func SavePendingCredentials(tokensDir string, creds Credentials) error {
	return writeCredentials(tokensDir, pendingTokenPath(tokensDir, creds.UserID), creds)
}

func writeCredentials(tokensDir, path string, creds Credentials) error {
	creds.Version = credentialsVersion
	if creds.UserID <= 0 || creds.APIID <= 0 || creds.APIHash == "" || len(creds.Session) == 0 {
		return errors.New("telegram credentials are incomplete")
	}
	if err := fileutil.SecureMkdirAll(tokensDir, 0o700); err != nil {
		return fmt.Errorf("create tokens dir: %w", err)
	}
	data, err := json.Marshal(creds, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode Telegram credentials: %w", err)
	}
	if err := secureReplaceCredentials(path, data, 0o600); err != nil {
		return fmt.Errorf("write Telegram credentials: %w", err)
	}
	return nil
}

var ErrNoCredentials = errors.New("no Telegram login (run 'add-telegram' first)")

func LoadCredentials(tokensDir string, userID int64) (Credentials, error) {
	return readCredentials(tokenPath(tokensDir, userID), userID)
}

func LoadPendingCredentials(tokensDir string, userID int64) (Credentials, bool, error) {
	creds, err := readCredentials(pendingTokenPath(tokensDir, userID), userID)
	if errors.Is(err, ErrNoCredentials) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, fmt.Errorf("pending Telegram login: %w", err)
	}
	return creds, true, nil
}

func readCredentials(path string, userID int64) (Credentials, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Credentials{}, ErrNoCredentials
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("read Telegram credentials: %w", err)
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return Credentials{}, fmt.Errorf("parse Telegram credentials: %w", err)
	}
	if creds.Version != credentialsVersion {
		return Credentials{}, fmt.Errorf("telegram credential file version %d is not supported", creds.Version)
	}
	if creds.UserID != userID || creds.APIID <= 0 || creds.APIHash == "" || len(creds.Session) == 0 {
		return Credentials{}, fmt.Errorf("telegram credential file for %s is incomplete", Identifier(userID))
	}
	return creds, nil
}

func DeleteCredentials(tokensDir string, userID int64) error {
	err := os.Remove(tokenPath(tokensDir, userID))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func DeletePendingCredentials(tokensDir string, userID int64) error {
	err := os.Remove(pendingTokenPath(tokensDir, userID))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

type credentialStorage struct {
	tokensDir string
	creds     Credentials
}

var _ session.Storage = (*credentialStorage)(nil)

func (s *credentialStorage) LoadSession(context.Context) ([]byte, error) {
	if len(s.creds.Session) == 0 {
		return nil, session.ErrNotFound
	}
	return append([]byte(nil), s.creds.Session...), nil
}

func (s *credentialStorage) StoreSession(_ context.Context, data []byte) error {
	s.creds.Session = append([]byte(nil), data...)
	return SaveCredentials(s.tokensDir, s.creds)
}
