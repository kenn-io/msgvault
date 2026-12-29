package meetingcmd

import (
	"bytes"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/meetingcontent"
)

func TestMeetingDateFlagsOnADayWithNoMidnight(t *testing.T) {
	// Sao Paulo skipped from 00:00 to 01:00 on this day.
	saoPaulo, err := time.LoadLocation("America/Sao_Paulo")
	require.NoError(t, err)
	got, err := parseMeetingCLIDate("2018-11-04", saoPaulo)
	require.NoError(t, err)
	assert.Equal(t, "2018-11-04 01:00", got.In(saoPaulo).Format("2006-01-02 15:04"))
}

func TestMeetingActionsKeepEachActionOnOneRow(t *testing.T) {
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	require.NoError(t, writeMeetingActions(command, &meetingcontent.ActionsPage{
		Rows: []meetingcontent.ActionRow{
			{
				Meeting: meetingcontent.MeetingRef{Title: "Plan\nreview"},
				Action:  meetingcontent.Action{Title: "Send\tthe\ndraft", AssigneeName: "Alice\nExample"},
			},
			{Meeting: meetingcontent.MeetingRef{Title: "Status"}, Action: meetingcontent.Action{Title: "Publish"}},
		},
	}, time.UTC))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Regexp(t, `^Plan review\s+-\s+Alice Example\s+Send the draft$`, strings.TrimSpace(lines[1]))
	assert.Regexp(t, `^Status\s+-\s+-\s+Publish$`, strings.TrimSpace(lines[2]))
}
