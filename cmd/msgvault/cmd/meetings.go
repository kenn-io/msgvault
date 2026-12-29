package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/meetingcmd"
)

// dayLocation returns the time zone for displayed and meeting dates.
func dayLocation(state *invocation) *time.Location {
	if state == nil || state.cfg == nil {
		return time.Local
	}
	return state.cfg.DayLocation()
}

func meetingRuntime() meetingcmd.Runtime {
	return meetingcmd.Runtime{
		Open: func(ctx context.Context) (mcp.MeetingBackend, func(), error) {
			client, _, err := OpenHTTPStore(ctx)
			if err != nil {
				return nil, func() {}, fmt.Errorf("open daemon: %w", err)
			}
			return client, func() { _ = client.Close() }, nil
		},
		DayLocation: func(cmd *cobra.Command) *time.Location { return dayLocation(invocationFromCommand(cmd)) },
		UsageError:  usageErr,
	}
}

func init() {
	rootCmd.AddCommand(meetingcmd.New(meetingRuntime()))
}
