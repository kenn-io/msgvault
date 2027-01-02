package cmd

import (
	"context"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
)

const importMboxCommand = "import-mbox"

func registerScheduledBeeperJob(
	sched *scheduler.Scheduler,
	schedule string,
	maintenance *attachmentjobs.Maintenance,
	run func(context.Context) error,
) error {
	// Every beeper store source (one per beeper AccountID) maps to this
	// singleton job name via api.SchedulerJobNameForSource. A yield request
	// stops imports at their next chat or page boundary (ShouldStop) instead
	// of cancelling them mid-account, so a large account keeps its progress.
	return sched.AddJob(scheduler.Job{
		Name:                  api.BeeperJobName,
		Schedule:              schedule,
		Preemptible:           true,
		CooperativePreemption: true,
		Run: func(ctx context.Context) error {
			return attachmentjobs.RunScheduledSource(ctx, maintenance, true, run)
		},
	})
}

// attachmentProducingCommand reports whether the first command word names a
// generic daemon CLI operation that can create loose attachments.
func attachmentProducingCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "archive-remote-images",
		"backfill-beeper-media",
		"backfill-discord-media",
		"backfill-inline-media",
		"backfill-slack-media",
		"backfill-teams-media",
		"import",
		"import-maildir",
		"import-eml",
		"import-emlx",
		"import-gvoice",
		"import-imazing-csv",
		"import-imessage",
		importMboxCommand,
		"import-messages",
		"import-messenger",
		"import-pst",
		"import-signal",
		"import-slackdump",
		"import-telegram",
		"import-x",
		"import-synctech-sms",
		"import-whatsapp":
		return true
	case syncBeeperCommandName:
		return len(args) < 2 || (args[1] != "reanchor" && args[1] != "repair-merged")
	case "sync-chatwoot",
		"sync-discord",
		"sync-inline",
		"sync-matrix",
		"sync-slack",
		"sync-synctech-sms",
		"sync-teams",
		"sync-telegram",
		"sync-twilio",
		"sync-bland":
		return true
	default:
		return false
	}
}
