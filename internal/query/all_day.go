package query

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/query/parquetviews"
)

// WithAllDayIDs prepares the viewer's date filter for analytical queries.
func (e *DuckDBEngine) WithAllDayIDs(ctx context.Context, c Context, canonicalID int64) (Context, error) {
	var err error
	c.allDayIDs, err = e.allDayIDs(ctx, c, canonicalID)
	return c, err
}

// allDayIDs returns the all-day calendar events that After and Before could
// admit. They are stored at midnight UTC, up to a day from the viewer's midnight.
func (e *DuckDBEngine) allDayIDs(ctx context.Context, c Context, canonicalID int64) ([]int64, error) {
	if c.Timezone == "" || c.Timezone == "UTC" {
		return nil, nil
	}
	if e.policyStore == nil || (c.After == nil && c.Before == nil) {
		return nil, nil
	}
	source := "read_parquet('" + parquetviews.QuotePath(e.ParquetGlob()) + "', hive_partitioning=false, union_by_name=true)"
	var conditions []string
	var args []any
	if canonicalID != 0 {
		source = "(SELECT message_id AS id, occurred_at AS sent_at, message_type FROM relationship_activity_expanded WHERE canonical_id = ?)"
		args = append(args, canonicalID)
	}
	if c.After != nil {
		conditions = append(conditions, "sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args, DuckDBDateParam(c.After.Add(-24*time.Hour)))
	}
	if c.Before != nil {
		conditions = append(conditions, "sent_at < CAST(? AS TIMESTAMP)")
		args = append(args, DuckDBDateParam(c.Before.Add(24*time.Hour)))
	}
	rows, err := e.db.QueryContext(ctx, `SELECT id FROM `+source+`
		WHERE message_type = 'calendar_event' AND sent_at = date_trunc('day', sent_at)
		  AND `+strings.Join(conditions, " AND "), args...)
	if err != nil {
		return nil, fmt.Errorf("query midnight calendar events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var midnight []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan midnight calendar event: %w", err)
		}
		midnight = append(midnight, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate midnight calendar events: %w", err)
	}
	dates, err := e.policyStore.AllDayDates(ctx, midnight)
	if err != nil {
		return nil, fmt.Errorf("read all-day calendar dates: %w", err)
	}
	ids := make([]int64, 0, len(dates))
	for id := range dates {
		ids = append(ids, id)
	}
	return ids, nil
}

// ViewerTime renders column with all-day events moved to midnight in the
// viewer's timezone, still as naive UTC.
func (c Context) ViewerTime(id, column string) string {
	if len(c.allDayIDs) == 0 {
		return column
	}
	ids := make([]string, len(c.allDayIDs))
	for i, v := range c.allDayIDs {
		ids[i] = strconv.FormatInt(v, 10)
	}
	return "CASE WHEN " + id + " IN (" + strings.Join(ids, ",") + ") THEN timezone('UTC', timezone('" + strings.ReplaceAll(c.Timezone, "'", "''") + "', " + column + ")) ELSE " + column + " END"
}
