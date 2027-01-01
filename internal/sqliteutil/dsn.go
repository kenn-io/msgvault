package sqliteutil

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// QueryOnlyDSN resolves dsn like ResolveDSN and blocks SQL writes on a
// connection to msgvault's own writable archive. Use OpenReadOnlyDatabase
// to open another application's database in read-only mode.
func QueryOnlyDSN(dsn string) (queryDSN, filesystemPath string, err error) {
	normalized, path, err := ResolveDSN(dsn)
	if err != nil {
		return "", "", err
	}
	base, rawQuery, _ := strings.Cut(normalized, "?")
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", fmt.Errorf("parse SQLite options in %q: %w", dsn, err)
	}
	params.Set("_query_only", "true")
	if !params.Has("_busy_timeout") {
		params.Set("_busy_timeout", "5000")
	}
	return base + "?" + params.Encode(), path, nil
}

// FileURI converts a plain filesystem path into a canonical SQLite file: URI
// with special URI characters (such as ?, #, and %) percent-encoded so SQLite
// does not split the path on '?' or '#' in directory or file names.
func FileURI(path string) string {
	slash := filepath.ToSlash(path)
	if len(slash) >= 2 && slash[1] == ':' && ((slash[0] >= 'a' && slash[0] <= 'z') || (slash[0] >= 'A' && slash[0] <= 'Z')) {
		slash = "/" + slash
	}
	if strings.HasPrefix(slash, "/") {
		return (&url.URL{Scheme: "file", Path: slash}).String()
	}
	u := &url.URL{Scheme: "file", Path: "/" + slash}
	return "file:" + strings.TrimPrefix(u.EscapedPath(), "/")
}

// ResolveDSN returns the SQLite DSN to open and its backing filesystem path.
// It accepts plain paths, canonical file: URIs, and the file://C:%5C... form
// produced when net/url renders a raw Windows path as URL.Path.
func ResolveDSN(dsn string) (normalizedDSN, filesystemPath string, err error) {
	if !strings.HasPrefix(dsn, "file:") {
		if pathPart, queryPart, hasQuery := splitSQLitePathAndQuery(dsn); hasQuery {
			if strings.ContainsAny(pathPart, "?#") {
				return FileURI(pathPart) + "?" + queryPart, pathPart, nil
			}
			return dsn, pathPart, nil
		}
		if strings.Contains(dsn, "?") {
			return FileURI(dsn), dsn, nil
		}
		return dsn, dsn, nil
	}

	if encodedPath, rawQuery, ok := windowsDriveFileURI(dsn); ok {
		path, decodeErr := url.PathUnescape(encodedPath)
		if decodeErr != nil {
			return "", "", fmt.Errorf("decode Windows file URI %q: %w", dsn, decodeErr)
		}
		uriPath := strings.ReplaceAll(path, `\`, "/")
		if !strings.HasPrefix(uriPath, "/") {
			uriPath = "/" + uriPath
		}
		normalized := (&url.URL{
			Scheme:   "file",
			Path:     uriPath,
			RawQuery: rawQuery,
		}).String()
		return normalized, path, nil
	}

	u, parseErr := url.Parse(dsn)
	if parseErr != nil {
		return "", "", fmt.Errorf("parse file URI %q: %w", dsn, parseErr)
	}
	path := u.Path
	if path == "" {
		path, parseErr = url.PathUnescape(u.Opaque)
		if parseErr != nil {
			return "", "", fmt.Errorf("decode file URI %q: %w", dsn, parseErr)
		}
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		path = "//" + u.Host + path
	}
	if path == "" {
		return "", "", fmt.Errorf("empty file URI %q", dsn)
	}

	path = filepath.FromSlash(path)
	if runtime.GOOS == "windows" && len(path) >= 3 && os.IsPathSeparator(path[0]) && path[2] == ':' {
		path = path[1:]
	}
	return dsn, path, nil
}

func windowsDriveFileURI(dsn string) (encodedPath, rawQuery string, ok bool) {
	if !strings.HasPrefix(dsn, "file://") {
		return "", "", false
	}
	rest := strings.TrimPrefix(dsn, "file://")
	encodedPath, rawQuery, _ = strings.Cut(rest, "?")
	if len(encodedPath) < 2 || encodedPath[1] != ':' {
		return "", "", false
	}
	drive := encodedPath[0]
	if (drive < 'a' || drive > 'z') && (drive < 'A' || drive > 'Z') {
		return "", "", false
	}
	return encodedPath, rawQuery, true
}

// ExistingReadWriteDSN returns a mode=rw DSN for opening an existing database
// without creating a missing file. Other caller options survive.
func ExistingReadWriteDSN(dsn string) (existingDSN, filesystemPath string, err error) {
	normalized, path, err := ResolveDSN(dsn)
	if err != nil {
		return "", "", err
	}
	base, rawQuery, _ := strings.Cut(normalized, "?")
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", fmt.Errorf("parse SQLite options: %w", err)
	}
	if !strings.HasPrefix(base, "file:") {
		path, err = filepath.Abs(path)
		if err != nil {
			return "", "", err
		}
		uriPath := filepath.ToSlash(path)
		// URL.Path needs the slash before a Windows drive; otherwise net/url
		// renders the drive as an authority and SQLite opens a different path.
		if volume := filepath.VolumeName(path); len(volume) == 2 && volume[1] == ':' {
			uriPath = "/" + uriPath
		}
		base = (&url.URL{Scheme: "file", Path: uriPath}).String()
	}
	params.Set("mode", "rw")
	return base + "?" + params.Encode(), path, nil
}

// knownSQLiteQueryParams lists SQLite URI and go-sqlite3 DSN parameters so
// ResolveDSN can distinguish a trailing option query string (including values
// with slashes such as _loc=Europe/Paris) from a literal '?' in a folder or
// file name.
var knownSQLiteQueryParams = map[string]bool{
	"vfs":                       true,
	"mode":                      true,
	"cache":                     true,
	"psow":                      true,
	"nolock":                    true,
	"immutable":                 true,
	"modeof":                    true,
	"_auth":                     true,
	"_auth_user":                true,
	"_auth_pass":                true,
	"_auth_crypt":               true,
	"_auth_salt":                true,
	"_auto_vacuum":              true,
	"_vacuum":                   true,
	"_busy_timeout":             true,
	"_timeout":                  true,
	"_case_sensitive_like":      true,
	"_cslike":                   true,
	"_defer_foreign_keys":       true,
	"_defer_fk":                 true,
	"_foreign_keys":             true,
	"_fk":                       true,
	"_ignore_check_constraints": true,
	"_journal_mode":             true,
	"_journal":                  true,
	"_loc":                      true,
	"_locking_mode":             true,
	"_locking":                  true,
	"_mutex":                    true,
	"_query_only":               true,
	"_recursive_triggers":       true,
	"_rt":                       true,
	"_secure_delete":            true,
	"_synchronous":              true,
	"_sync":                     true,
	"_txlock":                   true,
	"_writable_schema":          true,
	"_cache_size":               true,
	"_stmt_cache_size":          true,
}

func isDriverUnderscoreParam(key string) bool {
	if len(key) < 2 || key[0] != '_' {
		return false
	}
	for i := 1; i < len(key); i++ {
		ch := key[i]
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '_' {
			return false
		}
	}
	return true
}

func splitSQLitePathAndQuery(dsn string) (pathPart, queryPart string, hasQuery bool) {
	for i := len(dsn) - 1; i >= 0; i-- {
		if dsn[i] != '?' {
			continue
		}
		candidatePath := dsn[:i]
		candidateQuery := dsn[i+1:]
		if candidatePath != "" && isSQLiteQueryString(candidateQuery) {
			return candidatePath, candidateQuery, true
		}
	}
	return dsn, "", false
}

func isSQLiteQueryString(q string) bool {
	if q == "" || strings.ContainsAny(q, "?\r\n") {
		return false
	}
	parts := strings.Split(q, "&")
	seenKnown := false
	for _, part := range parts {
		if part == "" {
			continue
		}
		rawKey, val, hasEq := strings.Cut(part, "=")
		key, err := url.QueryUnescape(rawKey)
		if err != nil || key == "" || strings.ContainsAny(key, "/\\") {
			return false
		}
		lowerKey := strings.ToLower(key)
		isKnown := knownSQLiteQueryParams[lowerKey] || isDriverUnderscoreParam(lowerKey)
		if !hasEq && isKnown && lowerKey != "_auth" {
			return false
		}
		if strings.Contains(val, "\\") {
			return false
		}
		if strings.Contains(val, "/") && lowerKey != "_loc" {
			return false
		}
		if isKnown {
			seenKnown = true
		}
	}
	return seenKnown
}
