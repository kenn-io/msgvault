package ledger

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPersonSweepApplyLockPlanOrdersDailyUsageBeforeWork(t *testing.T) {
	assert.Equal(t, []lockCoordinate{
		{kind: lockDailyUsage, value: "2026-08-22"},
		{kind: lockDailyUsage, value: "2026-08-23"},
		{kind: lockBatch, value: "2026-08-23", ordinal: 1},
		{kind: lockBatch, value: "2026-08-22", ordinal: 2},
		{kind: lockBatch, value: "2026-08-23", ordinal: 3},
		{kind: lockWork, personID: 7},
	}, usageWorkLockPlan([]Coordinate{
		{Ordinal: 3, Day: "2026-08-23"}, {Ordinal: 2, Day: "2026-08-22"},
		{Ordinal: 1, Day: "2026-08-23"},
	}, 7))
}
