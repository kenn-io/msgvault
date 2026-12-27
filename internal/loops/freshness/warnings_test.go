package freshness_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestWriteWarningsBehindSources(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	old := now.Add(-72 * time.Hour)
	work, team, wide := "\x1b[31mWork\x1b[0m", "team@example.com", "佐々木花子"
	result := generated.LoopListResponse{BehindSources: []generated.LoopBehindSource{
		{Identifier: "me@example.com", DisplayName: &wide, SourceType: "gmail", LastSyncedAt: &old, Hint: "Run 'msgvault sync --source-id 4'."},
		{Identifier: "T0123", DisplayName: &work, SourceType: "slack", Hint: "Check msgvault's Sources page."},
		{Identifier: "imaps://team%40example.com@imap.example.com:993", DisplayName: &team, SourceType: "imap", Hint: "Run 'msgvault sync-full --source-id 6'."},
	}}
	var out strings.Builder
	freshness.WriteWarnings(&out, result, now, func(d time.Duration) string {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	})
	assert.NotContains(t, out.String(), "\x1b", "account names must not reach the terminal raw")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 4, "a heading and one line per account")
	for i, want := range [][]string{
		{wide, "gmail", "me@example.com", "3d", "msgvault sync --source-id 4"},
		{"Work", "slack", "T0123", "never", "Sources page"},
		{team, "imap", "never", "msgvault sync-full --source-id 6"},
	} {
		for _, part := range want {
			assert.Contains(t, lines[i+1], part)
		}
	}
	assert.NotContains(t, lines[3], "imaps://", "an IMAP account shows its mailbox")

	out.Reset()
	freshness.WriteWarnings(&out, generated.LoopListResponse{}, now, nil)
	assert.Empty(t, out.String())
	freshness.WriteWarnings(&out, generated.LoopListResponse{BehindSourcesUnknown: true}, now, nil)
	assert.NotEmpty(t, out.String(), "a failed check must not look like every account is current")
}
