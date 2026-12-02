package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/msmail"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/teams"
)

func TestProviderSyncSummariesReportPolicySkips(t *testing.T) {
	tests := []struct {
		name  string
		print func(*cobra.Command)
		empty func(*cobra.Command)
		want  string
	}{
		{
			name: "beeper",
			print: func(cmd *cobra.Command) {
				printBeeperSummary(cmd.OutOrStdout(), "account", &beeper.ImportSummary{AttachmentsSkipped: 2})
			},
		},
		{
			name: "slack",
			print: func(cmd *cobra.Command) {
				printSlackSummary(cmd, "workspace", &slack.ImportSummary{
					AttachmentsSkipped: 2, Errors: 2, FirstMediaError: "F123: \x1b[31mslack file GET: status 503\x1b[0m\n",
				})
			},
			empty: func(cmd *cobra.Command) {
				printSlackSummary(cmd, "workspace", &slack.ImportSummary{})
			},
			want: ", 2 errors, first media error: F123: slack file GET: status 503 \n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			var output bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&output)
			tt.print(cmd)
			assert.Contains(output.String(), "2 media skipped by policy")
			if tt.empty != nil {
				assert.Contains(output.String(), tt.want)
				output.Reset()
				tt.empty(cmd)
				assert.NotContains(output.String(), "errors")
				assert.NotContains(output.String(), "first media error")
			}
		})
	}
}

func TestBeeperSummariesReportUnavailableMedia(t *testing.T) {
	sum := &beeper.ImportSummary{AttachmentsUnavailable: 3}
	var syncOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&syncOut)
	printBeeperSummary(cmd.OutOrStdout(), "account", sum)
	assert.Contains(t, syncOut.String(), ", 3 media no longer available at source")

	var backfillOut bytes.Buffer
	writeBeeperMediaBackfillSummary(&backfillOut, "account", sum)
	assert.Contains(t, backfillOut.String(), ", 3 media no longer available at source")
}

func TestRemainingProviderSummariesReportPolicySkips(t *testing.T) {
	tests := []struct {
		name  string
		print func(*bytes.Buffer)
		empty func(*bytes.Buffer)
		want  string
	}{
		{
			name: "discord sync",
			print: func(out *bytes.Buffer) {
				writeDiscordSyncSummary(out, "guild", &discord.ImportSummary{MediaSkipped: 2})
			},
		},
		{
			name: "teams sync",
			print: func(out *bytes.Buffer) {
				writeTeamsSyncSummary(out, &teams.ImportSummary{InlineImagesSkipped: 2})
			},
		},
		{
			name: "beeper backfill",
			print: func(out *bytes.Buffer) {
				writeBeeperMediaBackfillSummary(out, "account", &beeper.ImportSummary{AttachmentsSkipped: 2})
			},
		},
		{
			name: "slack backfill",
			print: func(out *bytes.Buffer) {
				writeSlackMediaBackfillSummary(out, "workspace", &slack.ImportSummary{
					AttachmentsSkipped: 2, Errors: 2, FirstMediaError: "F123: \x1b[31mslack file GET: status 503\x1b[0m\n",
				})
			},
			empty: func(out *bytes.Buffer) {
				writeSlackMediaBackfillSummary(out, "workspace", &slack.ImportSummary{})
			},
			want: ", 2 errors, first media error: F123: slack file GET: status 503 \n",
		},
		{
			name: "teams backfill",
			print: func(out *bytes.Buffer) {
				writeTeamsMediaBackfillSummary(out, &teams.ImportSummary{InlineImagesSkipped: 2})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			var output bytes.Buffer
			tt.print(&output)
			assert.Contains(output.String(), "2")
			assert.Contains(strings.ToLower(output.String()), "skipped by policy")
			if tt.empty != nil {
				assert.Contains(output.String(), tt.want)
				output.Reset()
				tt.empty(&output)
				assert.NotContains(output.String(), "errors")
				assert.NotContains(output.String(), "first media error")
			}
		})
	}
}

func TestDiscordSyncSummaryReportsAutomaticMetadataRepair(t *testing.T) {
	assert := assert.New(t)
	var output bytes.Buffer
	writeDiscordSyncSummary(&output, "guild", &discord.ImportSummary{
		RepairRan:               true,
		MessageMetadataRepaired: 2,
		AttachmentsRetagged:     3,
		RepairUndecodable:       1,
		RepairErrors:            4,
	})
	assert.Contains(output.String(), "Message metadata repaired: 2")
	assert.Contains(output.String(), "Attachments retagged from archive: 3")
	assert.Contains(output.String(), "Archived payloads not decoded: 1")
	assert.Contains(output.String(), "Derived metadata repair errors: 4")

	output.Reset()
	writeDiscordSyncSummary(&output, "guild", &discord.ImportSummary{})
	assert.NotContains(output.String(), "Message metadata repaired:")
	assert.NotContains(output.String(), "Attachments retagged from archive:")
	assert.NotContains(output.String(), "Archived payloads not decoded:")
	assert.NotContains(output.String(), "Derived metadata repair errors:")
}

func TestDiscordSyncRequestsCacheRefreshAfterPreSyncRepair(t *testing.T) {
	assert := assert.New(t)
	assert.True(discordSummaryNeedsCacheRefresh(&discord.ImportSummary{RepairRan: true}))
	assert.True(discordSummaryNeedsCacheRefresh(&discord.ImportSummary{SyncRunID: 1}))
	assert.False(discordSummaryNeedsCacheRefresh(&discord.ImportSummary{}))
	assert.False(discordSummaryNeedsCacheRefresh(nil))
}

func TestBeeperSummariesReportOverCapBytesSeparately(t *testing.T) {
	tests := []struct {
		name  string
		sum   beeper.ImportSummary
		print func(*bytes.Buffer, *beeper.ImportSummary)
		want  string
	}{
		{
			name: "sync exact size",
			sum: beeper.ImportSummary{
				AttachmentsSkipped:      3,
				AttachmentsOverCap:      2,
				AttachmentsOverCapBytes: 15 << 20,
			},
			print: func(out *bytes.Buffer, sum *beeper.ImportSummary) {
				cmd := &cobra.Command{}
				cmd.SetOut(out)
				printBeeperSummary(cmd.OutOrStdout(), "account", sum)
			},
			want: "2 media over size cap (15.0M total), 1 media skipped by policy",
		},
		{
			name: "backfill lower bound",
			sum: beeper.ImportSummary{
				AttachmentsSkipped:            1,
				AttachmentsOverCap:            1,
				AttachmentsOverCapBytes:       (5 << 20) + 1,
				AttachmentsOverCapUnknownSize: 1,
			},
			print: func(out *bytes.Buffer, sum *beeper.ImportSummary) {
				writeBeeperMediaBackfillSummary(out, "account", sum)
			},
			want: "1 media over size cap (at least 5.0M total)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			tt.print(&output, &tt.sum)
			assert.Contains(t, output.String(), tt.want)
		})
	}
}

func TestMSMailSyncSummarySetAside(t *testing.T) {
	var out bytes.Buffer
	writeMSMailSyncSummary(&out, "me@example.com", &msmail.Summary{SetAside: []msmail.SetAside{{ID: "bad", Received: time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC), Reason: "Graph 400 ErrorInvalidMessage: Cannot download message"}}})
	assert.Contains(t, out.String(), "Set aside:       1")
	assert.Contains(t, out.String(), "bad (received 2024-01-01T10:00:00Z): Graph 400 ErrorInvalidMessage: Cannot download message")
}
