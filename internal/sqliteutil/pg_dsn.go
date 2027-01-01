package sqliteutil

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

var libpqKeywords = map[string]bool{
	"host":                 true,
	"hostaddr":             true,
	"port":                 true,
	"dbname":               true,
	"user":                 true,
	"password":             true,
	"passfile":             true,
	"service":              true,
	"sslmode":              true,
	"sslcert":              true,
	"sslkey":               true,
	"sslpassword":          true,
	"sslrootcert":          true,
	"connect_timeout":      true,
	"application_name":     true,
	"target_session_attrs": true,
	"options":              true,
	"channel_binding":      true,
	"client_encoding":      true,
}

// IsPostgresDSN reports whether dsn is a PostgreSQL connection URL
// (postgres:// or postgresql://, case-insensitively) or a libpq keyword/value
// connection string (e.g. "host=127.0.0.1 port=5432 dbname=mail").
func IsPostgresDSN(dsn string) bool {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "postgresql://") || strings.HasPrefix(lower, "postgres://") {
		return true
	}
	return isPostgresKeywordDSN(trimmed)
}

// NormalizePostgresDSN trims surrounding whitespace and lowercases a
// postgres:// or postgresql:// URL scheme so pgx accepts uppercase schemes.
func NormalizePostgresDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "postgresql://"):
		return "postgresql://" + trimmed[len("postgresql://"):]
	case strings.HasPrefix(lower, "postgres://"):
		return "postgres://" + trimmed[len("postgres://"):]
	default:
		return trimmed
	}
}

// ValidateSQLiteDSN rejects unsupported URL schemes (such as mysql://) and
// malformed keyword connection strings containing password= so they cannot
// silently create a local SQLite file named after the connection string.
func ValidateSQLiteDSN(dsn string) error {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil
	}
	lower := strings.ToLower(trimmed)
	if scheme, _, hasScheme := strings.Cut(trimmed, "://"); hasScheme && !strings.HasPrefix(lower, "file:") {
		return fmt.Errorf("unsupported database URL scheme %q (expected postgres://, postgresql://, file:, or a SQLite file path)", scheme)
	}
	if hasStandalonePasswordParam(trimmed) {
		return errors.New("invalid database_url: contains password= parameter but is not a valid PostgreSQL connection string")
	}
	return nil
}

// RedactDatabaseDSN removes credentials from server URLs and libpq keyword
// connection strings before writing them to logs or CLI output.
func RedactDatabaseDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	if scheme, _, ok := strings.Cut(trimmed, "://"); ok && !strings.HasPrefix(lower, "file:") {
		server, err := url.Parse(trimmed)
		if err != nil {
			return strings.ToLower(scheme) + "://<redacted>"
		}
		return (&url.URL{Scheme: strings.ToLower(server.Scheme), Host: server.Host, Path: server.Path}).String()
	}
	if isPostgresKeywordDSN(trimmed) || hasStandalonePasswordParam(trimmed) {
		return redactKeywordDSN(trimmed)
	}
	return dsn
}

func isPostgresKeywordDSN(s string) bool {
	if s == "" || strings.HasPrefix(s, "file:") {
		return false
	}
	pairs, ok := parseKeywordPairs(s)
	if !ok || len(pairs) == 0 {
		return false
	}
	recognized := false
	for _, p := range pairs {
		if libpqKeywords[strings.ToLower(p.key)] {
			recognized = true
		}
	}
	return recognized
}

type keywordPair struct {
	key   string
	value string
}

func parseKeywordPairs(s string) ([]keywordPair, bool) {
	var pairs []keywordPair
	i := 0
	n := len(s)
	for i < n {
		for i < n && unicode.IsSpace(rune(s[i])) {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && !unicode.IsSpace(rune(s[i])) {
			ch := s[i]
			if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '_' {
				return nil, false
			}
			i++
		}
		if i == keyStart || i >= n || s[i] != '=' {
			return nil, false
		}
		key := s[keyStart:i]
		i++ // skip '='
		valStart := i
		if i < n && s[i] == '\'' {
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '\'' {
					i++
					break
				}
				i++
			}
		} else {
			for i < n && !unicode.IsSpace(rune(s[i])) {
				i++
			}
		}
		pairs = append(pairs, keywordPair{key: key, value: s[valStart:i]})
	}
	return pairs, len(pairs) > 0
}

func hasStandalonePasswordParam(s string) bool {
	lower := strings.ToLower(s)
	idx := 0
	for {
		pos := strings.Index(lower[idx:], "password=")
		if pos < 0 {
			return false
		}
		abs := idx + pos
		if abs == 0 || unicode.IsSpace(rune(lower[abs-1])) {
			return true
		}
		idx = abs + len("password=")
	}
}

func redactKeywordDSN(s string) string {
	pairs, ok := parseKeywordPairs(s)
	if !ok {
		return "postgresql://<redacted>"
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		lk := strings.ToLower(p.key)
		if lk == "password" || lk == "sslpassword" || lk == "passfile" {
			parts = append(parts, p.key+"=<redacted>")
		} else {
			parts = append(parts, p.key+"="+p.value)
		}
	}
	return strings.Join(parts, " ")
}
