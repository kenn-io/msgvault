package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beepercmd"
	"go.kenn.io/msgvault/internal/discord"
)

func TestProviderSyncSummariesReportPolicySkips(t *testing.T) {
	tests := []struct {
		name  string
		print func(*cobra.Command)
	}{
		{
			name: "beeper",
			print: func(cmd *cobra.Command) {
				beepercmd.WriteSummary(cmd.OutOrStdout(), "account", &beeper.ImportSummary{AttachmentsSkipped: 2})
			},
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
		})
	}
}

func TestRemainingProviderSummariesReportPolicySkips(t *testing.T) {
	tests := []struct {
		name  string
		print func(*bytes.Buffer)
	}{
		{
			name: "discord sync",
			print: func(out *bytes.Buffer) {
				writeDiscordSyncSummary(out, "guild", &discord.ImportSummary{MediaSkipped: 2})
			},
		},
		{
			name: "beeper backfill",
			print: func(out *bytes.Buffer) {
				beepercmd.WriteBackfillSummary(out, "account", &beeper.ImportSummary{AttachmentsSkipped: 2})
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
