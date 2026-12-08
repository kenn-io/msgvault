package cmd

import (
	"context"
	"net"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
)

// loopAgendaMaxRuntime bounds one hourly filing pass, so it never holds the
// scheduler's work gate for long; the next pass picks up where it stopped.
const loopAgendaMaxRuntime = 5 * time.Minute

func registerLoopAgendaJob(sched *scheduler.Scheduler, cfg config.TaskIntegrationConfig, agenda *api.LoopAgenda, origin string) error {
	if !cfg.Enabled || !cfg.AutoAgenda || origin == "" {
		return nil
	}
	return sched.AddJob(scheduler.Job{
		Name:     "loops-agenda",
		Schedule: "0 * * * *",
		// Each filing is checked and keyed again on the next pass, so a pass
		// may yield to queued syncs and stop at its time limit.
		Background:            true,
		Preemptible:           true,
		CooperativePreemption: true,
		MaxRuntime:            loopAgendaMaxRuntime,
		Run: func(ctx context.Context) error {
			more, err := agenda.Run(ctx, time.Now())
			switch {
			case more && err != nil:
				return &scheduler.RescheduleError{Err: err}
			case more:
				return scheduler.ErrReschedule
			}
			return err
		},
	})
}

// loopAgendaOrigin is the address issues filed without a browser request link
// to: the configured public URL, else the listener's own address. The
// listener address is only stable when [server] api_port is fixed, since port 0
// picks a new port each start and would break links in issues already filed.
// A server listening on every interface has no address of its own a browser is
// known to reach. In either case automatic filing is disabled.
func loopAgendaOrigin(publicURL string, apiPort int, listener net.Addr) string {
	if publicURL != "" {
		return strings.TrimRight(publicURL, "/")
	}
	addr, ok := listener.(*net.TCPAddr)
	if apiPort == 0 || !ok || addr.IP.IsUnspecified() {
		return ""
	}
	return "http://" + addr.String()
}
