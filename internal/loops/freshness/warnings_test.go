package freshness_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestWriteWarningsBehindSources(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-72 * time.Hour)
	work, team, wide := "\x1b[31mWork\x1b[0m", "team@example.com", "佐々木花子"
	result := generated.LoopListResponse{BehindSources: []generated.LoopBehindSource{
		{SourceID: 4, Identifier: "me@example.com", DisplayName: &wide, SourceType: "gmail", LastSyncedAt: &old, Hint: "Run 'msgvault sync --source-id 4'."},
		{SourceID: 5, Identifier: "T0123", DisplayName: &work, SourceType: "slack", Hint: "Check msgvault's Sources page."},
		{SourceID: 6, Identifier: "imaps://team%40example.com@imap.example.com:993", DisplayName: &team, SourceType: "imap", Hint: "Run 'msgvault sync-full --source-id 6'."},
	}}
	const warning = `Newer messages may be missing from 3 accounts:
  佐々木花子 (gmail, me@example.com)  last synced 3d ago  Run 'msgvault sync --source-id 4'.
  Work (slack, T0123)                 never synced        Check msgvault's Sources page.
  team@example.com (imap)             never synced        Run 'msgvault sync-full --source-id 6'.
`
	var out strings.Builder
	freshness.WriteWarnings(&out, result, now, func(d time.Duration) string {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	})
	assert.Equal(t, warning, out.String())

	out.Reset()
	freshness.WriteWarnings(&out, generated.LoopListResponse{BehindSourcesUnknown: true}, now, nil)
	assert.Equal(t, "Couldn't read when accounts last synced, so newer messages may be missing.\n", out.String())
}
