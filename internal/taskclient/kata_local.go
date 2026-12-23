package taskclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/daemon"
)

const NoLocalKataMessage = "msgvault couldn't find Kata on this computer. Start Kata and leave the address blank, or enter its address. An HTTP address also needs an API key."

const KataKeyRequiredMessage = "An HTTP address needs an API key. For Kata on this computer, leave the address blank instead."
const TaskServiceKeyRequiredMessage = "An HTTP address needs an API key. For Kata on this computer, turn off Link messages to tasks, turn on Kata tasks and agendas, and leave its address blank."

// DiscoverLocalKata finds the Kata for the configured local SQLite database.
func DiscoverLocalKata(ctx context.Context) (string, error) {
	home := os.Getenv("KATA_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", ErrUnreachable
		}
		home = filepath.Join(userHome, ".kata")
	}
	db := strings.TrimSpace(os.Getenv("KATA_DSN"))
	if db == "" {
		db = strings.TrimSpace(os.Getenv("KATA_DB"))
	}
	if db == "" {
		var config struct {
			Storage struct {
				DSN string `toml:"dsn"`
			} `toml:"storage"`
		}
		_, err := toml.DecodeFile(filepath.Join(home, "config.toml"), &config)
		if err != nil && !os.IsNotExist(err) {
			return "", ErrUnreachable
		}
		db = strings.TrimSpace(config.Storage.DSN)
	}
	if db == "" {
		db = filepath.Join(home, "kata.db")
	}
	if strings.Contains(db, "://") && !strings.HasPrefix(db, "sqlite://") {
		return "", ErrUnreachable
	}
	db = strings.TrimPrefix(db, "sqlite://")
	abs, err := filepath.Abs(db)
	if err != nil {
		return "", ErrUnreachable
	}
	hash := sha256.Sum256([]byte(abs))
	dir := filepath.Join(home, "runtime", hex.EncodeToString(hash[:6]))
	if _, err := os.Stat(dir); err != nil { // #nosec G703 -- KATA_HOME intentionally selects the local runtime directory.
		return "", ErrUnreachable
	}
	record, _, found, err := daemon.Discover(ctx, daemon.RuntimeStore{Dir: dir}, daemon.DiscoverOptions{
		RequirePIDAlive: true,
		Probe:           daemon.ProbeOptions{Path: "/api/v1/ping", ExpectedService: "kata"},
	})
	if err != nil || !found {
		return "", ErrUnreachable
	}
	endpoint := record.Endpoint()
	if endpoint.IsUnix() {
		return endpoint.ConfigAddress(), nil
	}
	return endpoint.BaseURL(), nil
}
