package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/netguard"
)

var calDAVNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// CalDAVSource is one CalDAV account, a top-level [[caldav]] table. The
// password stays in its own file on the daemon host.
type CalDAVSource struct {
	Name         string `toml:"name"`
	URL          string `toml:"url"`
	Username     string `toml:"username"`
	PasswordFile string `toml:"password_file"`
	// TimeZone reads floating event times; empty uses the calendar's
	// X-WR-TIMEZONE, then UTC.
	TimeZone string `toml:"time_zone,omitempty"`
	// Calendars limits the sync to these collection URLs; empty syncs every
	// calendar that discovery finds.
	Calendars        []string `toml:"calendars,omitempty"`
	Schedule         string   `toml:"schedule"`
	Enabled          bool     `toml:"enabled"`
	TrustedOrigin    string   `toml:"trusted_origin,omitempty"`
	TrustedAddresses []string `toml:"trusted_addresses,omitempty"`
}

// TrustedDestination parses the private-destination policy, as for CardDAV.
func (s CalDAVSource) TrustedDestination() (*url.URL, []netip.Addr, error) {
	return CardDAVConfig{TrustedOrigin: s.TrustedOrigin, TrustedAddresses: s.TrustedAddresses}.TrustedDestination()
}

// GetCalDAVSource returns a copy of the named entry with its password path
// resolved against the config directory, or nil.
func (c *Config) GetCalDAVSource(name string) *CalDAVSource {
	for _, src := range c.CalDAV {
		if src.Name == name {
			src.PasswordFile = c.credentialPath(src.PasswordFile)
			return &src
		}
	}
	return nil
}

// ScheduledCalDAVSources returns the enabled entries with a schedule.
func (c *Config) ScheduledCalDAVSources() []CalDAVSource {
	var out []CalDAVSource
	for _, src := range c.CalDAV {
		if src.Enabled && src.Schedule != "" {
			out = append(out, *c.GetCalDAVSource(src.Name))
		}
	}
	return out
}

func (c *Config) validateCalDAV() error {
	names := map[string]bool{}
	for _, s := range c.CalDAV {
		if !calDAVNamePattern.MatchString(s.Name) {
			return fmt.Errorf("[[caldav]] name %q must start with a lowercase letter and contain at most 64 lowercase letters, digits, underscores or hyphens", s.Name)
		}
		if names[s.Name] {
			return fmt.Errorf("[[caldav]] name %q is used twice", s.Name)
		}
		names[s.Name] = true
		base, err := url.Parse(s.URL)
		if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
			return fmt.Errorf("[[caldav]] %s: url must be an HTTPS URL without credentials, query or fragment", s.Name)
		}
		if s.Username == "" || s.PasswordFile == "" {
			return fmt.Errorf("[[caldav]] %s: username and password_file are required", s.Name)
		}
		if s.TimeZone != "" {
			if s.TimeZone == "Local" {
				return fmt.Errorf("[[caldav]] %s: time_zone cannot be Local", s.Name)
			}
			if _, err := time.LoadLocation(s.TimeZone); err != nil {
				return fmt.Errorf("[[caldav]] %s: time_zone: %w", s.Name, err)
			}
		}
		if _, _, err := s.TrustedDestination(); err != nil {
			return fmt.Errorf("[[caldav]] %s: %w", s.Name, err)
		}
		for _, raw := range s.Calendars {
			collection, err := url.Parse(raw)
			if err != nil || !netguard.SameOrigin(collection, base) || collection.User != nil || collection.RawQuery != "" || collection.Fragment != "" || !strings.HasSuffix(collection.Path, "/") {
				return fmt.Errorf("[[caldav]] %s: calendars must be absolute collection URLs on the url's server, ending with a slash", s.Name)
			}
		}
	}
	return nil
}
