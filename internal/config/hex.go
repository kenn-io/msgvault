package config

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// HexSource describes a recorder-local schema-1 meeting folder.
type HexSource struct {
	Identifier        string `toml:"identifier"`
	AccountEmail      string `toml:"account_email"`
	MeetingsDir       string `toml:"meetings_dir"`
	Schedule          string `toml:"schedule"`
	Enabled           bool   `toml:"enabled"`
	Recordings        *bool  `toml:"recordings"`
	RecordingMaxBytes int64  `toml:"recording_max_bytes"`
}

func (s HexSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("hex", s.Identifier, s.AccountEmail)
}
func (s HexSource) EffectiveMeetingsDir() string {
	if s.MeetingsDir != "" {
		return s.MeetingsDir
	}
	return DefaultHexMeetingsDir()
}

// RecordingsEnabled checks Keep audio on each scan, including scheduled and
// watch scans. Only the active Hex store belongs to the local settings file.
func (s HexSource) RecordingsEnabled() bool {
	if s.Recordings != nil {
		return *s.Recordings
	}
	meetings := DefaultHexMeetingsDir()
	active, err := os.Stat(meetings)
	if err != nil || !active.IsDir() {
		return false
	}
	if s.MeetingsDir != "" {
		configured, err := os.Stat(s.MeetingsDir)
		if err != nil || !os.SameFile(active, configured) {
			return false
		}
	}
	return hexKeepsAudio(filepath.Join(filepath.Dir(meetings), "settings.json"))
}

func hexKeepsAudio(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return false
	}
	var settings map[string]any
	if json.UnmarshalRead(file, &settings) != nil {
		return false
	}
	// Hex's audio_retention_in checks the migration and retired Labs switch
	// independently. A malformed value in one doesn't invalidate the other.
	meetings, _ := settings["meetings"].(map[string]any)
	switch meetings["audio_retention"] {
	case "day", "week", "month", "forever":
		migrations, _ := settings["migrations"].([]any)
		labs, _ := settings["labs"].(map[string]any)
		return slices.Contains(migrations, "meeting-labs-settings") || labs["expire_meeting_audio"] == true
	}
	return false
}

func (s HexSource) EffectiveRecordingMaxBytes() int64 {
	if s.RecordingMaxBytes > 0 {
		return s.RecordingMaxBytes
	}
	return DefaultMeetingRecordingMaxBytes
}
func (c *Config) GetHexSource(identifier string) *HexSource {
	for _, src := range c.Hex {
		if strings.EqualFold(src.Identifier, identifier) {
			return &src
		}
	}
	return nil
}
func (c *Config) ScheduledHexSources() []HexSource {
	var out []HexSource
	for _, src := range c.Hex {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

func DefaultHexMeetingsDir() string {
	if root := os.Getenv("HEX_APPLICATION_SUPPORT_DIR"); root != "" {
		return filepath.Join(root, "meetings")
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "hex", "meetings")
	case "windows":
		return windowsHexMeetingsDir(home, os.Getenv("APPDATA"))
	default:
		root := os.Getenv("XDG_DATA_HOME")
		if root == "" {
			root = filepath.Join(home, ".local", "share")
		}
		return filepath.Join(root, "hex", "meetings")
	}
}

func windowsHexMeetingsDir(home, appData string) string {
	if appData == "" {
		appData = filepath.Join(home, "AppData", "Roaming")
	}
	return filepath.Join(appData, "hex", "meetings")
}
