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
		if _, after, hasQuery := strings.Cut(dsn, "?"); hasQuery {
			if strings.ContainsAny(after, "/\\") {
				return FileURI(dsn), dsn, nil
			}
			return dsn, strings.SplitN(dsn, "?", 2)[0], nil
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
