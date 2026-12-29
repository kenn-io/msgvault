package sqliteplanner

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/logtest"
)

func TestPlannerMaintenanceLogLevel(t *testing.T) {
	contextDeadlineText := errors.New("context deadline exceeded")
	cases := []struct {
		name      string
		err       error
		wantCount int
		wantLevel string
		wantMsg   string
	}{
		{name: "nil", wantCount: 0},
		{
			name:      "canceled",
			err:       context.Canceled,
			wantCount: 1,
			wantLevel: "DEBUG",
			wantMsg:   "SQLite planner statistics maintenance interrupted",
		},
		{
			name:      "deadline exceeded",
			err:       context.DeadlineExceeded,
			wantCount: 1,
			wantLevel: "DEBUG",
			wantMsg:   "SQLite planner statistics maintenance interrupted",
		},
		{
			name:      "wrapped canceled",
			err:       fmt.Errorf("reserve connection: %w", context.Canceled),
			wantCount: 1,
			wantLevel: "DEBUG",
			wantMsg:   "SQLite planner statistics maintenance interrupted",
		},
		{
			name:      "wrapped deadline exceeded",
			err:       fmt.Errorf("reserve connection: %w", context.DeadlineExceeded),
			wantCount: 1,
			wantLevel: "DEBUG",
			wantMsg:   "SQLite planner statistics maintenance interrupted",
		},
		{
			name:      "same text unrelated error",
			err:       contextDeadlineText,
			wantCount: 1,
			wantLevel: "WARN",
			wantMsg:   "SQLite planner statistics maintenance failed",
		},
		{
			name:      "wrapped unrelated error",
			err:       fmt.Errorf("database failure: %w", errors.New("database is closed")),
			wantCount: 1,
			wantLevel: "WARN",
			wantMsg:   "SQLite planner statistics maintenance failed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := logtest.Capture(t)
			LogError("classifier", tc.err)

			records := logtest.PlannerRecords(t, buf)
			require := require.New(t)
			assert := assert.New(t)
			require.Len(records, tc.wantCount)
			for _, record := range records {
				assert.Equal(tc.wantLevel, record["level"])
				assert.Equal(tc.wantMsg, record["msg"])
				assert.Equal("classifier", record["trigger"])
				if tc.err != nil {
					assert.Equal(tc.err.Error(), record["error"])
				}
			}
		})
	}
}

func TestSQLiteContentionErrorsLogAtDebug(t *testing.T) {
	for _, err := range []error{
		sqlite3.Error{Code: sqlite3.ErrBusy},
		fmt.Errorf("optimize: %w", sqlite3.Error{Code: sqlite3.ErrInterrupt}),
		sqlite3.Error{Code: sqlite3.ErrLocked},
	} {
		buf := logtest.Capture(t)
		LogError("contention", err)
		records := logtest.PlannerRecords(t, buf)
		require.Len(t, records, 1)
		assert.Equal(t, "DEBUG", records[0]["level"], "%v is expected contention", err)
	}
}
