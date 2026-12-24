package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

const (
	messageCodeCheckJobName   = "message-code-check"
	messageCodeCheckBatchSize = 500
)

// registerMessageCodeCheckJob keeps the marks current that searches by agents
// without verification.read need. A message is missing from their searches until
// it was checked, so the job runs often.
func registerMessageCodeCheckJob(sched *scheduler.Scheduler, st *store.Store) error {
	return sched.AddJob(scheduler.Job{
		Name:        messageCodeCheckJobName,
		Interval:    5 * time.Second,
		Background:  true,
		Preemptible: true,
		MaxRuntime:  30 * time.Second,
		Run: func(ctx context.Context) error {
			_, more, err := st.CheckMessageCodesContext(ctx, messageCodeCheckBatchSize)
			if err != nil {
				return err
			}
			if more {
				return scheduler.ErrReschedule
			}
			return nil
		},
	})
}
