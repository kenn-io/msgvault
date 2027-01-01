package duckdbutil

import (
	"fmt"
	"os"
	"path/filepath"
)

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
