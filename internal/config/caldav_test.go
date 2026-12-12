package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const calDAVEntry = `[[caldav]]
name = "work"
url = "https://caldav.example.com/dav/"
username = "me@example.com"
password_file = "caldav-work.password"
time_zone = "Europe/Berlin"
calendars = ["https://caldav.example.com/dav/home/cal/"]
schedule = "0 */6 * * *"
enabled = true
`

func TestCalDAVSourceLoadsWithPasswordBesideConfig(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	requirements.NoError(os.WriteFile(path, []byte(calDAVEntry+"\n[[caldav]]\nname = \"home\"\nurl = \"https://caldav.example.org/\"\nusername = \"me\"\npassword_file = \"/secrets/home\"\n"), 0o600))
	cfg, err := Load(path, "")
	requirements.NoError(err)
	src := cfg.GetCalDAVSource("work")
	requirements.NotNil(src)
	assertions.Equal(filepath.Join(dir, "caldav-work.password"), src.PasswordFile)
	assertions.Equal("caldav-work.password", cfg.CalDAV[0].PasswordFile, "the saved config keeps the relative path")
	scheduled := cfg.ScheduledCalDAVSources()
	requirements.Len(scheduled, 1, "an entry without a schedule is synced manually")
	assertions.Equal("work", scheduled[0].Name)
	assertions.Nil(cfg.GetCalDAVSource("missing"))
}

func TestCalDAVSourceRejectsInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"http", "[[caldav]]\nname = 'work'\nurl = 'http://caldav.example.com/'\nusername = 'me'\npassword_file = 'p'"},
		{"credentials in url", "[[caldav]]\nname = 'work'\nurl = 'https://me:secret@caldav.example.com/'\nusername = 'me'\npassword_file = 'p'"},
		{"no password file", "[[caldav]]\nname = 'work'\nurl = 'https://caldav.example.com/'\nusername = 'me'"},
		{"name", "[[caldav]]\nname = 'Work/1'\nurl = 'https://caldav.example.com/'\nusername = 'me'\npassword_file = 'p'"},
		{"duplicate", calDAVEntry + calDAVEntry},
		{"zone", "[[caldav]]\nname = 'work'\nurl = 'https://caldav.example.com/'\nusername = 'me'\npassword_file = 'p'\ntime_zone = 'Local'"},
		{"other server calendar", "[[caldav]]\nname = 'work'\nurl = 'https://caldav.example.com/'\nusername = 'me'\npassword_file = 'p'\ncalendars = ['https://other.example.com/cal/']"},
		{"trusted addresses without origin", "[[caldav]]\nname = 'work'\nurl = 'https://caldav.example.com/'\nusername = 'me'\npassword_file = 'p'\ntrusted_addresses = ['10.1.2.3']"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o600))
			_, err := Load(path, "")
			require.ErrorContains(t, err, "[[caldav]]")
		})
	}
}
