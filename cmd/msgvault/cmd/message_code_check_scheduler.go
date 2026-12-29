package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

const (
	messageCodeCheckJobName   = "message-code-check"
	messageCodeCheckBatchSize = 500
)

// registerMessageCodeCheckJob keeps the marks current that searches by agents
// without verification.read need. A message is missing from their searches until
// it was checked, so the job runs often. As a background job it can wait a long
// time for a turn, so it uses all of one while messages are left.
func registerMessageCodeCheckJob(sched *scheduler.Scheduler, st *store.Store) error {
	return sched.AddJob(scheduler.Job{
		Name:        messageCodeCheckJobName,
		Interval:    5 * time.Second,
		Background:  true,
		Preemptible: true,
		MaxRuntime:  30 * time.Second,
		Run: func(ctx context.Context) error {
			for {
				_, more, err := st.CheckMessageCodesContext(ctx, messageCodeCheckBatchSize)
				if err != nil {
					return err
				}
				if !more {
					return nil
				}
				jobctx.RecordProgress(ctx)
				if jobctx.StopRequested(ctx) {
					return scheduler.ErrReschedule
				}
			}
		},
	})
}
