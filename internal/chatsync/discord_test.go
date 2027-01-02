package chatsync

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/discord"
)

func TestDiscordSyncSummaryReportsAutomaticMetadataRepair(t *testing.T) {
	assert := assert.New(t)
	var output bytes.Buffer
	writeDiscordSyncSummary(&output, "guild", &discord.ImportSummary{
		MediaSkipped:            2,
		RepairRan:               true,
		MessageMetadataRepaired: 2,
		AttachmentsRetagged:     3,
		RepairUndecodable:       1,
		RepairErrors:            4,
	})
	assert.Contains(output.String(), "Media skipped by policy: 2")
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
