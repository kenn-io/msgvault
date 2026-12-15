package config

import (
	"encoding/json/v2"
	"io"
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
	configured := strings.TrimSuffix(filepath.FromSlash(s.MeetingsDir), string(filepath.Separator))
	if !filepath.IsAbs(meetings) || (s.MeetingsDir != "" && configured != meetings) {
		return false
	}
	support := filepath.Dir(meetings)
	for _, dir := range []string{support, meetings} {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return false
		}
	}
	return hexKeepsAudio(filepath.Join(support, "settings.json"))
}

func hexKeepsAudio(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := openConfigNoFollow(path)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return false
	}
	var settings struct {
		Migrations []string `json:"migrations"`
		Labs       struct {
			ExpireMeetingAudio bool `json:"expire_meeting_audio"`
		} `json:"labs"`
		Meetings struct {
			AudioRetention string `json:"audio_retention"`
		} `json:"meetings"`
	}
	const maxSettingsBytes = 16 << 20
	reader := &io.LimitedReader{R: file, N: maxSettingsBytes + 1}
	if json.UnmarshalRead(reader, &settings) != nil || reader.N == 0 {
		return false
	}
	// Hex's audio_retention_in ignores a pre-migration period unless
	// the user also enabled the old Labs switch.
	switch settings.Meetings.AudioRetention {
	case "day", "week", "month", "forever":
		return slices.Contains(settings.Migrations, "meeting-labs-settings") || settings.Labs.ExpireMeetingAudio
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
