package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCalDAVCalendarsShareTheirAccountJob(t *testing.T) {
	assert := assert.New(t)
	for _, identifier := range []string{"work/https://caldav.example.com:443/home/cal/", "work/https://caldav.example.com:443/home/other/"} {
		name, ok := SchedulerJobNameForSource("caldav", identifier)
		assert.True(ok)
		assert.Equal(CalDAVJobName("work"), name)
		assert.Equal(sourceScheduleGeneric, classifySourceScheduling("caldav", identifier).kind)
	}
	assert.True(isSourceSyncJobName(CalDAVJobName("work")))
	_, ok := SchedulerJobNameForSource("caldav", "/https://caldav.example.com:443/home/cal/")
	assert.False(ok, "a calendar without an account name has no job")
}
