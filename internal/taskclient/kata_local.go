package taskclient

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/daemon"
)

const NoLocalKataMessage = "No Kata is running on this computer. Start Kata, or enter its address."
const WindowsLocalKataMessage = "msgvault doesn't look for Kata on Windows yet. To connect, enter Kata's address and API key."

// DiscoverLocalKata finds the Kata for the default database or KATA_DB.
func DiscoverLocalKata(ctx context.Context) (string, error) {
	if runtime.GOOS == "windows" {
		return "", fmt.Errorf("%w: %s", ErrUnreachable, WindowsLocalKataMessage)
	}
	home := os.Getenv("KATA_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("%w: %s", ErrUnreachable, NoLocalKataMessage)
		}
		home = filepath.Join(userHome, ".kata")
	}
	db := strings.TrimPrefix(os.Getenv("KATA_DB"), "sqlite://")
	if db == "" {
		db = filepath.Join(home, "kata.db")
	}
	abs, err := filepath.Abs(db)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrUnreachable, NoLocalKataMessage)
	}
	hash := sha256.Sum256([]byte(abs))
	dir := filepath.Join(home, "runtime", fmt.Sprintf("%x", hash[:6]))
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("%w: %s", ErrUnreachable, NoLocalKataMessage)
	}
	record, _, found, err := daemon.Discover(ctx, daemon.RuntimeStore{Dir: dir}, daemon.DiscoverOptions{
		RequirePIDAlive: true,
		Probe:           daemon.ProbeOptions{Path: "/api/v1/ping", ExpectedService: "kata"},
	})
	if err != nil || !found {
		return "", fmt.Errorf("%w: %s", ErrUnreachable, NoLocalKataMessage)
	}
	endpoint := record.Endpoint()
	if endpoint.IsUnix() {
		return endpoint.ConfigAddress(), nil
	}
	return endpoint.BaseURL(), nil
}

func LocalKataMessage() string {
	if runtime.GOOS == "windows" {
		return WindowsLocalKataMessage
	}
	return NoLocalKataMessage
}
