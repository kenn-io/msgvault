package cachebuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/msgvault/internal/duckdbutil"
)

var errCacheReuse = errors.New("committed analytics files could not be reused")

// cacheExport always writes to a fresh staging tree. A nonempty committed
// root permits sharing immutable files only after comparing the complete
// projection from the pinned source snapshot. The child journal alone does
// not cover all exported message fields (for example, subject and sent_at).
type cacheExport struct {
	root      string
	committed string
}

func (e cacheExport) retryWithoutReuse(ctx context.Context, err error) error {
	if e.committed == "" || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", errCacheReuse, err)
}

// dataset exports a single, non-partitioned projection, which may replace
// several old shards. Materializing it once avoids a second source scan and
// double-counting any text repairs when the contents differ.
func (e cacheExport) dataset(ctx context.Context, db sqlRunner, dataset, file, projection string) error {
	dest := filepath.Join(e.root, dataset)
	if e.committed == "" {
		return copyParquet(ctx, db, dest, file, projection)
	}
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE cache_projected AS "+projection); err != nil {
		return e.retryWithoutReuse(ctx, fmt.Errorf("project %s: %w", dataset, err))
	}
	err := e.compareAndStage(ctx, db, dataset, file, "SELECT * FROM cache_projected")
	if err != nil {
		return e.retryWithoutReuse(ctx, err)
	}
	_, err = db.ExecContext(ctx, "DROP TABLE cache_projected")
	return err
}

func (e cacheExport) compareAndStage(ctx context.Context, db sqlRunner, dataset, file, projected string) error {
	prior := filepath.Join(e.committed, dataset)
	dest := filepath.Join(e.root, dataset)
	if _, err := os.Stat(prior); err == nil {
		previous := "SELECT * FROM read_parquet(?, hive_partitioning=false, union_by_name=true)"
		diff := duckdbutil.ParquetDifferenceSQL(projected, previous)
		var equal bool
		if err := db.QueryRowContext(ctx, "SELECT NOT EXISTS ("+diff+")", duckdbutil.ParquetGlob(prior, "*.parquet")).Scan(&equal); err != nil {
			return fmt.Errorf("compare %s with committed cache: %w", dataset, err)
		}
		if equal {
			return duckdbutil.LinkParquetFiles(prior, dest)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect committed %s: %w", dataset, err)
	}
	return copyParquet(ctx, db, dest, file, projected)
}

func (e cacheExport) messages(ctx context.Context, db sqlRunner, projection string) error {
	if e.committed == "" {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`COPY (%s) TO '%s' (
  FORMAT PARQUET, PARTITION_BY (year), OVERWRITE_OR_IGNORE, COMPRESSION 'zstd'
 )`, projection, quoteCacheSQL(filepath.Join(e.root, TableMessages))))
		return err
	}
	// Only snapshot years enter staging. The replacement therefore also
	// removes emptied years and the old side of cross-year moves.
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE cache_projected_messages AS "+projection); err != nil {
		return e.retryWithoutReuse(ctx, fmt.Errorf("project messages: %w", err))
	}
	years, err := projectedMessageYears(ctx, db)
	if err != nil {
		return e.retryWithoutReuse(ctx, err)
	}
	for _, year := range years {
		dir := filepath.Join(TableMessages, fmt.Sprintf("year=%d", year))
		projected := fmt.Sprintf("SELECT * EXCLUDE (year) FROM cache_projected_messages WHERE year = %d", year)
		if err := e.compareAndStage(ctx, db, dir, "data_0.parquet", projected); err != nil {
			return e.retryWithoutReuse(ctx, err)
		}
	}
	_, err = db.ExecContext(ctx, "DROP TABLE cache_projected_messages")
	return err
}

func projectedMessageYears(ctx context.Context, db sqlRunner) ([]int64, error) {
	rows, err := db.QueryContext(ctx, "SELECT DISTINCT year FROM cache_projected_messages ORDER BY year")
	if err != nil {
		return nil, fmt.Errorf("list projected message years: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var years []int64
	for rows.Next() {
		var year int64
		if err := rows.Scan(&year); err != nil {
			return nil, fmt.Errorf("scan projected message year: %w", err)
		}
		years = append(years, year)
	}
	return years, rows.Err()
}
