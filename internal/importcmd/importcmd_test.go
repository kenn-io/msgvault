package importcmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
)

func TestResolveSignalInput(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "database.sqlite")
	require.NoError(os.WriteFile(dbPath, []byte("db"), 0o600))
	otherFiles := t.TempDir()

	gotDB, gotFiles, err := resolveSignalInput(dir, "")
	require.NoError(err)
	assert.Equal(dbPath, gotDB)
	assert.Equal(dir, gotFiles)

	gotDB, gotFiles, err = resolveSignalInput(dbPath, otherFiles)
	require.NoError(err)
	assert.Equal(dbPath, gotDB)
	assert.Equal(otherFiles, gotFiles)

	_, _, err = resolveSignalInput(t.TempDir(), "")
	require.ErrorContains(err, "no database.sqlite")
	_, _, err = resolveSignalInput(dbPath, filepath.Join(dir, "missing"))
	require.ErrorContains(err, "attachments directory not found")
}

func TestSlackdumpMediaPolicyPreservesWorkspaceRulesAndOverridesOnlySize(t *testing.T) {
	cfg := config.NewDefaultConfig()
	disabled := false
	cfg.Slack = config.SlackConfig{
		Media:                &disabled,
		MediaScope:           "direct",
		MediaMaxParticipants: 4,
		MaxMediaMB:           11,
		AccountsConfig:       map[string]config.MediaAccountConfig{"T001": {MaxMediaMB: 7}},
	}
	want := attachmentpolicy.Policy{
		Scope:           attachmentpolicy.ScopeDirect,
		MaxParticipants: 4,
		MaxBytes:        7 << 20,
		DisabledReason:  attachmentpolicy.SkipPolicyScope,
	}
	assert.Equal(t, want, slackdumpMediaPolicy("T001", 0, cfg))
	want.MaxBytes = 3 << 20
	assert.Equal(t, want, slackdumpMediaPolicy("T001", 3, cfg))
}

func iMessageSummary(summary imessage.ImportSummary, opts IMessageOptions) string {
	var out bytes.Buffer
	Archive{Out: &out}.printIMessageSummary(&summary, time.Now(), opts)
	return out.String()
}

func TestIMessageSummaryReportsCountersAndClearedDates(t *testing.T) {
	assert := assert.New(t)
	output := iMessageSummary(imessage.ImportSummary{BodiesUndecoded: 2, DatesCleared: 2, MessagesImported: 3, MessagesAdded: 1, MessagesUpdated: 2}, IMessageOptions{})
	assert.Contains(output, "  Unreadable text:  2 errors\n")
	assert.Contains(output, "  Dates cleared:    2\n")
	assert.Contains(output, "3 imported, 1 added, 2 updated")
	assert.NotContains(iMessageSummary(imessage.ImportSummary{}, IMessageOptions{}), "Dates cleared")
	assert.Contains(iMessageSummary(imessage.ImportSummary{BodiesUndecoded: 1}, IMessageOptions{}), "  Unreadable text:  1 error\n")
}

func TestIMessageSummaryPointsAtMessagesRootForCustomDatabase(t *testing.T) {
	assert := assert.New(t)
	unavailable := imessage.ImportSummary{AttachmentsUnavailable: 1}
	skipped := imessage.ImportSummary{AttachmentsSkipped: 1}
	custom := IMessageOptions{DBPath: "/copy/chat.db"}
	withRoot := IMessageOptions{DBPath: "/copy/chat.db", MessagesRoot: "/copy"}

	output := iMessageSummary(unavailable, custom)
	assert.Contains(output, "--messages-root")
	assert.Contains(output, "msgvault daemon restart")
	assert.NotContains(iMessageSummary(unavailable, IMessageOptions{}), "--messages-root")
	assert.Contains(iMessageSummary(skipped, custom), "--messages-root")
	assert.NotContains(iMessageSummary(skipped, withRoot), "--messages-root")
}
