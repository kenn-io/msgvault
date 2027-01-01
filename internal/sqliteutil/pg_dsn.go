package sqliteutil

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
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
	return isPostgresKeywordDSN(dsn)
}

// NormalizePostgresDSN trims surrounding whitespace and lowercases a
// postgres:// or postgresql:// URL scheme so pgx accepts uppercase schemes.
// Keyword/value connection strings are returned unchanged so escaped trailing
// spaces remain intact.
func NormalizePostgresDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "postgresql://"):
		return "postgresql://" + trimmed[len("postgresql://"):]
	case strings.HasPrefix(lower, "postgres://"):
		return "postgres://" + trimmed[len("postgres://"):]
	default:
		return dsn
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
	if scheme, ok := HasURLScheme(trimmed); ok && !strings.HasPrefix(lower, "file:") {
		return fmt.Errorf("unsupported database URL scheme %q (expected postgres://, postgresql://, file:, or a SQLite file path)", scheme)
	}
	if hasStandalonePasswordParam(dsn) {
		return errors.New("invalid database_url: contains password= parameter but is not a valid PostgreSQL connection string")
	}
	return nil
}

// RedactDatabaseDSN removes credentials from server URLs and libpq keyword
// connection strings before writing them to logs or CLI output.
func RedactDatabaseDSN(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	lower := strings.ToLower(trimmed)
	if scheme, ok := HasURLScheme(trimmed); ok && !strings.HasPrefix(lower, "file:") {
		server, err := url.Parse(trimmed)
		if err != nil {
			return strings.ToLower(scheme) + "://<redacted>"
		}
		return (&url.URL{Scheme: strings.ToLower(server.Scheme), Host: server.Host, Path: server.Path}).String()
	}
	if isPostgresKeywordDSN(dsn) || hasStandalonePasswordParam(dsn) {
		return redactKeywordDSN(dsn)
	}
	return dsn
}

// HasURLScheme reports whether s starts with an RFC 3986 URL scheme followed by "://".
func HasURLScheme(s string) (string, bool) {
	scheme, _, ok := strings.Cut(s, "://")
	if !ok || scheme == "" {
		return "", false
	}
	for i := range len(scheme) {
		ch := scheme[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		isDigit := ch >= '0' && ch <= '9'
		if i == 0 {
			if !isLetter {
				return "", false
			}
			continue
		}
		if !isLetter && !isDigit && ch != '+' && ch != '-' && ch != '.' {
			return "", false
		}
	}
	return scheme, true
}

func isPostgresKeywordDSN(s string) bool {
	if s == "" || strings.HasPrefix(s, "file:") {
		return false
	}
	pairs, ok := parseKeywordPairs(s)
	if !ok || len(pairs) == 0 {
		return false
	}
	// A single key=path/to/file token (such as "user=alice/archive.db" or
	// Windows "user=alice\archive.db") is a relative filesystem path unless
	// the keyword legitimately takes a path. Preserve libpq backslash escapes
	// such as "dbname=team\ mail", "\'", and "\\".
	if len(pairs) == 1 && hasUnescapedPathSeparator(pairs[0].value) {
		switch strings.ToLower(pairs[0].key) {
		case "host", "passfile", "sslcert", "sslkey", "sslrootcert":
		default:
			return false
		}
	}
	recognized := false
	for _, p := range pairs {
		if libpqKeywords[strings.ToLower(p.key)] {
			recognized = true
		}
	}
	return recognized
}

func hasUnescapedPathSeparator(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] == '/' {
			return true
		}
		if v[i] == '\\' {
			if i+1 < len(v) && (isASCIISpace(v[i+1]) || v[i+1] == '\'' || v[i+1] == '\\') {
				i++
				continue
			}
			return true
		}
	}
	return false
}

type keywordPair struct {
	key   string
	value string
}

// isASCIISpace matches PostgreSQL libpq / pgx conninfo whitespace delimiters.
// Non-ASCII whitespace such as U+00A0 is valid inside unquoted values.
func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

func skipSpace(s string, i int) int {
	for i < len(s) && isASCIISpace(s[i]) {
		i++
	}
	return i
}

func parseKeywordPairs(s string) ([]keywordPair, bool) {
	var pairs []keywordPair
	i := 0
	n := len(s)
	for i < n {
		i = skipSpace(s, i)
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && !isASCIISpace(s[i]) {
			ch := s[i]
			if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '_' && ch != '.' {
				return nil, false
			}
			i++
		}
		if i == keyStart {
			return nil, false
		}
		key := s[keyStart:i]
		i = skipSpace(s, i)
		if i >= n || s[i] != '=' {
			return nil, false
		}
		i++ // skip '='
		i = skipSpace(s, i)
		valStart := i
		if i < n && s[i] == '\'' {
			i++
			closed := false
			for i < n {
				if s[i] == '\\' && i+1 < n {
					_, escSize := utf8.DecodeRuneInString(s[i+1:])
					i += 1 + escSize
					continue
				}
				if s[i] == '\'' {
					i++
					closed = true
					break
				}
				_, size := utf8.DecodeRuneInString(s[i:])
				i += size
			}
			if !closed {
				return nil, false
			}
		} else {
			for i < n && !isASCIISpace(s[i]) {
				if s[i] == '\\' && i+1 < n {
					_, escSize := utf8.DecodeRuneInString(s[i+1:])
					i += 1 + escSize
					continue
				}
				_, size := utf8.DecodeRuneInString(s[i:])
				i += size
			}
		}
		pairs = append(pairs, keywordPair{key: key, value: s[valStart:i]})
	}
	return pairs, len(pairs) > 0
}

func hasStandalonePasswordParam(s string) bool {
	lower := strings.ToLower(s)
	for _, kw := range []string{"password", "sslpassword"} {
		idx := 0
		for {
			pos := strings.Index(lower[idx:], kw)
			if pos < 0 {
				break
			}
			abs := idx + pos
			if abs == 0 || isASCIISpace(lower[abs-1]) {
				j := skipSpace(lower, abs+len(kw))
				if j < len(lower) && lower[j] == '=' {
					return true
				}
			}
			idx = abs + len(kw)
		}
	}
	return false
}

func redactKeywordDSN(s string) string {
	pairs, ok := parseKeywordPairs(s)
	if !ok {
		return "postgresql://<redacted>"
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		lk := strings.ToLower(p.key)
		if lk == "password" || lk == "sslpassword" || lk == "passfile" || hasStandalonePasswordParam(p.value) {
			parts = append(parts, p.key+"=<redacted>")
		} else {
			parts = append(parts, p.key+"="+p.value)
		}
	}
	return strings.Join(parts, " ")
}
