package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFacebookCommentsSchedulerAndCLIBoundaries(t *testing.T) {
	assert := assert.New(t)
	name, ok := SchedulerJobNameForSource("facebook_comments", "app:9:page:100")
	assert.True(ok)
	assert.Equal("facebook_comments:app:9:page:100", name)
	classification := classifySourceScheduling("facebook_comments", "app:9:page:100")
	assert.Equal(sourceScheduleGeneric, classification.kind)
	for _, command := range []string{"add", "sync"} {
		assert.True(cliRunCommandAllowed([]string{"source", "facebook-comments", command, "example-page"}))
	}
	_, ok = SchedulerJobNameForSource("facebook_comments", "example-page")
	assert.False(ok, "unscoped display labels cannot select a Page scheduler job")
}
