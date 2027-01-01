package duckdbutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// EscapeGlobPrefix escapes glob metacharacters in a literal directory prefix
// so DuckDB's read_parquet treats characters like [, *, and ? in folder names
// as literals instead of glob patterns.
func EscapeGlobPrefix(dir string) string {
	slash := filepath.ToSlash(dir)
	var b strings.Builder
	b.Grow(len(slash))
	for i := 0; i < len(slash); i++ {
		switch slash[i] {
		case '[', '*', '?':
			b.WriteByte('[')
			b.WriteByte(slash[i])
			b.WriteByte(']')
		default:
			b.WriteByte(slash[i])
		}
	}
	return b.String()
}

// ParquetGlob joins an escaped literal root directory with glob path segments
// (such as "messages", "**", "*.parquet") for DuckDB read_parquet patterns.
func ParquetGlob(root string, elems ...string) string {
	prefix := strings.TrimRight(EscapeGlobPrefix(root), "/")
	if len(elems) == 0 {
		return prefix
	}
	parts := make([]string, 0, 1+len(elems))
	if prefix != "" {
		parts = append(parts, prefix)
	}
	for _, elem := range elems {
		parts = append(parts, filepath.ToSlash(elem))
	}
	return strings.Join(parts, "/")
}

// ListParquetFiles returns sorted .parquet files directly inside dir (or one
// subdirectory deeper when nested is true) using os.ReadDir instead of
// filepath.Glob so literal [, *, and ? characters in dir names work on all OSes.
func ListParquetFiles(dir string, nested bool) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if !nested {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".parquet" {
				files = append(files, filepath.Join(dir, entry.Name()))
			}
			continue
		}
		if !entry.IsDir() {
			continue
		}
		subDir := filepath.Join(dir, entry.Name())
		subEntries, subErr := os.ReadDir(subDir)
		if subErr != nil {
			if errors.Is(subErr, os.ErrNotExist) {
				continue
			}
			return nil, subErr
		}
		for _, sub := range subEntries {
			if !sub.IsDir() && filepath.Ext(sub.Name()) == ".parquet" {
				files = append(files, filepath.Join(subDir, sub.Name()))
			}
		}
	}
	sort.Strings(files)
	return files, nil
}

// ParquetDifferenceSQL returns each row whose multiplicity differs between
// two projections with the same columns, including rows with NULL fields.
// A signed count compares both directions in one pass over each input.
func ParquetDifferenceSQL(current, committed string) string {
	return `SELECT * EXCLUDE (__delta)
 FROM (
   SELECT *, 1 AS __delta FROM (` + current + `)
   UNION ALL
   SELECT *, -1 AS __delta FROM (` + committed + `)
 )
 GROUP BY ALL HAVING sum(__delta) <> 0`
}

// LinkParquetFiles stages one immutable dataset or year, including every
// previous append. Callers must never COPY into the linked files. A failure
// discards the staging tree and retries without reusing the publication.
func LinkParquetFiles(fromDir, toDir string) error {
	files, err := os.ReadDir(fromDir)
	if err != nil {
		return fmt.Errorf("list committed parquet: %w", err)
	}
	if err := os.MkdirAll(toDir, 0755); err != nil {
		return fmt.Errorf("create staged parquet directory: %w", err)
	}
	linked := false
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".parquet" {
			continue
		}
		if !f.Type().IsRegular() {
			return fmt.Errorf("unexpected parquet entry %s", f.Name())
		}
		if err := os.Link(filepath.Join(fromDir, f.Name()), filepath.Join(toDir, f.Name())); err != nil {
			return fmt.Errorf("stage committed parquet: %w", err)
		}
		linked = true
	}
	if !linked {
		return fmt.Errorf("no parquet shards in %s", fromDir)
	}
	return nil
}
