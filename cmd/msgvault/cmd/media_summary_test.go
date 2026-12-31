package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beepercmd"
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
