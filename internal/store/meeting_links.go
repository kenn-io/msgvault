package store

import (
	"context"
	"database/sql"

	"go.kenn.io/msgvault/internal/calendarwindow"
)

func (s *Store) meetingEventRows(ctx context.Context, predicate string, args []any, budget *int) ([]calendarwindow.Row, error) {
	rows, err := queryCalendarEventRowsWithinBudget(ctx, s.meetingSQLReader(ctx), predicate, args, *budget)
	if err != nil {
		return nil, err
	}
	*budget -= len(rows)
	owners := make(map[int64]string)
	for i := range rows {
		owner, ok := owners[rows[i].SourceID]
		if !ok {
			var config sql.NullString
			err = s.meetingSQLReader(ctx).QueryRowContext(ctx, `SELECT sync_config FROM sources WHERE id=?`, rows[i].SourceID).Scan(&config)
			if err != nil {
				return nil, err
			}
			owner = calendarMailbox(config)
			owners[rows[i].SourceID] = owner
		}
		rows[i].CalendarID = owner
	}
	return rows, nil
}
