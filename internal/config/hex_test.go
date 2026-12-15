package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadHexSourceDefaultsAndPaths(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)

	path := writeMeetingConfig(t, `[[hex]]
account_email = " You@Example.com "
meetings_dir = "fixtures/meetings"
schedule = "*/30 * * * *"
enabled = true
`)
	cfg, err := Load(path, "")
	must.NoError(err)
	must.Len(cfg.Hex, 1)
	source := cfg.Hex[0]
	check.Equal("default", source.Identifier)
	check.Equal("you@example.com", source.AccountEmail)
	check.Equal(filepath.Join(filepath.Dir(path), "fixtures", "meetings"), source.EffectiveMeetingsDir())
	check.Nil(source.Recordings)
	check.Equal(int64(4)<<30, source.EffectiveRecordingMaxBytes())
	check.Len(cfg.ScheduledHexSources(), 1)
	must.NotNil(cfg.GetHexSource("DEFAULT"))
	check.Nil(cfg.GetHexSource("absent"))
	support := t.TempDir()
	t.Setenv("HEX_APPLICATION_SUPPORT_DIR", support)
	check.Equal(filepath.Join(support, "meetings"), HexSource{}.EffectiveMeetingsDir())
}

func TestHexKeepAudio(t *testing.T) {
	support := t.TempDir()
	t.Setenv("HEX_APPLICATION_SUPPORT_DIR", support)
	require.NoError(t, os.Mkdir(filepath.Join(support, "meetings"), 0700))
	path := filepath.Join(support, "settings.json")
	source := HexSource{}
	assert.False(t, source.RecordingsEnabled())
	const migrated = `{"migrations":["other","meeting-labs-settings"],"meetings":`
	for _, tc := range []struct {
		name, settings string
		want           bool
	}{
		{"day", migrated + `{"audio_retention":"day"}}`, true},
		{"week", migrated + `{"audio_retention":"week"}}`, true},
		{"month", migrated + `{"audio_retention":"month"}}`, true},
		{"forever", migrated + `{"audio_retention":"forever"}}`, true},
		{"follows meetings", migrated + `{"retention":"forever"}}`, false},
		{"null", migrated + `{"audio_retention":null}}`, false},
		{"unknown", migrated + `{"audio_retention":"Week"}}`, false},
		{"wrong type", migrated + `{"audio_retention":true}}`, false},
		{"duplicate", migrated + `{"audio_retention":null,"audio_retention":"day"}}`, false},
		{"trailing data", migrated + `{"audio_retention":"day"}}{}`, false},
		{"legacy enabled", `{"labs":{"expire_meeting_audio":true},"meetings":{"audio_retention":"day"}}`, true},
		{"legacy disabled", `{"labs":{"expire_meeting_audio":false},"meetings":{"audio_retention":"day"}}`, false},
		{"legacy unset", `{"meetings":{"audio_retention":"day"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, []byte(tc.settings), 0600))
			assert.Equal(t, tc.want, source.RecordingsEnabled())
		})
	}
}

func TestLoadHexRecordingsPerSource(t *testing.T) {
	support := t.TempDir()
	t.Setenv("HEX_APPLICATION_SUPPORT_DIR", support)
	cfg, err := Load(writeMeetingConfig(t, `
[[hex]]
identifier = "follow"
account_email = "you@example.com"
enabled = true
schedule = "*/30 * * * *"
[[hex]]
identifier = "off"
account_email = "you@example.com"
recordings = false
[[hex]]
identifier = "on"
account_email = "you@example.com"
recordings = true
[[hex]]
identifier = "copy"
account_email = "you@example.com"
meetings_dir = "copy/meetings"
`), "")
	require.NoError(t, err)
	scheduled := cfg.ScheduledHexSources()
	require.Len(t, scheduled, 1)
	for _, root := range []string{support, filepath.Join(cfg.HomeDir, "copy")} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "meetings"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(root, "settings.json"),
			[]byte(`{"migrations":["meeting-labs-settings"],"meetings":{"audio_retention":"day"}}`), 0600))
	}
	assert.True(t, scheduled[0].RecordingsEnabled())
	assert.True(t, HexSource{MeetingsDir: DefaultHexMeetingsDir()}.RecordingsEnabled())
	assert.False(t, cfg.GetHexSource("off").RecordingsEnabled())
	assert.False(t, cfg.GetHexSource("copy").RecordingsEnabled())
	t.Run("working directory", func(t *testing.T) {
		t.Chdir(support)
		t.Setenv("HEX_APPLICATION_SUPPORT_DIR", ".")
		assert.False(t, scheduled[0].RecordingsEnabled())
	})
	require.NoError(t, os.Remove(filepath.Join(support, "settings.json")))
	assert.False(t, scheduled[0].RecordingsEnabled())
	assert.True(t, cfg.GetHexSource("on").RecordingsEnabled())
}

func TestHexKeepAudioRejectsSymlinks(t *testing.T) {
	for _, link := range []string{"support", "support/meetings", "support/settings.json"} {
		t.Run(link, func(t *testing.T) {
			root := t.TempDir()
			support := filepath.Join(root, "support")
			t.Setenv("HEX_APPLICATION_SUPPORT_DIR", support)
			require.NoError(t, os.MkdirAll(filepath.Join(support, "meetings"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(support, "settings.json"),
				[]byte(`{"migrations":["meeting-labs-settings"],"meetings":{"audio_retention":"week"}}`), 0600))
			linked := filepath.Join(root, link)
			target := filepath.Join(root, "target")
			require.NoError(t, os.Rename(linked, target))
			if err := os.Symlink(target, linked); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			assert.False(t, HexSource{}.RecordingsEnabled())
		})
	}
}

func TestLoadHexRejectsInvalidEntries(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"missing account", `[[hex]]`, `[[hex]] identifier "default" requires account_email`},
		{"invalid account", "[[hex]]\naccount_email=\"invalid\"", `[[hex]] identifier "default" has invalid account_email`},
		{"duplicate identifier", "[[hex]]\nidentifier=\"one\"\naccount_email=\"you@example.com\"\n[[hex]]\nidentifier=\"ONE\"\naccount_email=\"you@example.com\"", `[[hex]]: duplicate identifier "ONE"`},
		{"recorder cap", "[[hex]]\naccount_email=\"you@example.com\"\nrecording_max_bytes=-1", "hex recording_max_bytes must be nonnegative and below MaxInt64"},
		{"server cap", "[server]\nhex_recording_max_bytes=-1\n[[hex]]\naccount_email=\"you@example.com\"", "server.hex_recording_max_bytes must be nonnegative and below MaxInt64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeMeetingConfig(t, tc.body), "")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestWindowsHexDataDirectoryFallback(t *testing.T) {
	home := t.TempDir()
	assert.Equal(t, filepath.Join(home, "AppData", "Roaming", "hex", "meetings"), windowsHexMeetingsDir(home, ""))
	appData := t.TempDir()
	assert.Equal(t, filepath.Join(appData, "hex", "meetings"), windowsHexMeetingsDir(home, appData))
}
