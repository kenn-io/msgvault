package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMboxCmd_GoogleGroupsTakeout(t *testing.T) {
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	zipPath := filepath.Join(t.TempDir(), "takeout.zip")
	raw := `From synthetic@example.invalid Mon Jan 1 12:00:00 +0000 2024
From: Test Group <test-group@googlegroups.com>
To: alice@example.com
Message-ID: <one@example.com>
X-Google-Groups: test-group
X-GM-THRID: 123
X-Gmail-Labels: Starred, Starred
Subject: Group announcement
Content-Type: multipart/mixed; boundary=parts

--parts
Content-Type: text/plain

Synthetic announcement.
--parts
Content-Type: text/plain
Content-Disposition: attachment; filename=test.txt

Synthetic attachment.
--parts--
`
	email.WriteZip(t, zipPath, map[string]string{
		"Takeout/Groups/googlegroups.com/test-group@googlegroups.com/topics.mbox":  raw,
		"Takeout/Groups/googlegroups.com/other-group@googlegroups.com/topics.mbox": strings.ReplaceAll(strings.ReplaceAll(raw, "test-group", "other-group"), "one@example.com", "two@example.com"),
		"Takeout/Groups/googlegroups.com/test-group@googlegroups.com/members.csv":  "Email\nalice@example.com\n",
	})
	_, stderr, err := f.run(t.Context(), "import-mbox", "--source-type=google-groups", "--label=test-group", "--no-resume", "test-group@googlegroups.com", zipPath)
	require.NoError(t, err, stderr)
	assert.Equal(2, f.count(t, "messages"))
	assert.Zero(f.count(t, "account_identities"), "the group address must not become the user's identity")
	assert.Zero(f.count(t, "messages WHERE is_from_me"))
	assert.Equal(2, f.count(t, "attachments"))
	assert.Equal(5, f.count(t, "message_labels"), "repeated header and explicit labels must not duplicate links")
}
