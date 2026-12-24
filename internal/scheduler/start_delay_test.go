package scheduler

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netresearch/go-cron"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cronexpr"
)

// go-cron runs an overdue entry when its timer finally fires, however late.
// Its clock stands still here while time passes, as on a sleeping computer,
// then catches up in one step.
func TestSchedulerJobMaxStartDelay(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name     string
		limit    time.Duration
		delay    time.Duration
		wantRuns int
	}{
		{name: "on time", limit: time.Hour, delay: 0, wantRuns: 1},
		{name: "at the limit", limit: time.Hour, delay: time.Hour, wantRuns: 1},
		{name: "past the limit", limit: time.Hour, delay: time.Hour + time.Nanosecond, wantRuns: 0},
		{name: "no limit", limit: 0, delay: 8 * time.Hour, wantRuns: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)

				clock := cron.NewFakeClock(time.Now())
				s := New(nil)
				s.cron = cron.New(cron.WithParser(cronexpr.Parser), cron.WithLocation(time.UTC), cron.WithClock(clock))
				runs := 0
				require.NoError(s.AddJob(Job{
					Name: "daily", Schedule: "15 2 * * *", MaxStartDelay: tc.limit,
					Run: func(context.Context) error { runs++; return nil },
				}))
				s.Start()
				t.Cleanup(func() { <-s.Stop().Done() })
				synctest.Wait()
				slot := s.JobStatus()[0].NextRun
				wakeAt := func(at time.Time) {
					time.Sleep(time.Until(at))
					clock.Set(at)
					synctest.Wait()
				}

				wakeAt(slot.Add(tc.delay))
				assert.Equal(tc.wantRuns, runs, "delayed slot")

				_, err := s.StartJob("daily", true)
				require.NoError(err)
				synctest.Wait()
				assert.Equal(tc.wantRuns+1, runs, "manual run after the slot")

				assert.Equal(slot.Add(day), s.JobStatus()[0].NextRun)
				wakeAt(slot.Add(day))
				assert.Equal(tc.wantRuns+2, runs, "next slot")
			})
		})
	}
}

func TestSchedulerRejectsNegativeMaxStartDelay(t *testing.T) {
	s := New(nil)
	require.Error(t, s.AddJob(Job{
		Name: "daily", Schedule: "15 2 * * *", MaxStartDelay: -time.Second,
		Run: func(context.Context) error { return nil },
	}))
	assert.False(t, s.IsJobScheduled("daily"))
}
