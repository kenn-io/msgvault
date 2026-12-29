package cmd

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/caldav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestCalDAVAccountFailureCountsAgainstEachCalendar(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	work := []string{"work/https://caldav.example.com:443/home/a/", "work/https://caldav.example.com:443/home/b/"}
	for _, identifier := range append(work, "home/https://caldav.example.org:443/cal/") {
		_, err := st.GetOrCreateSourceContext(ctx, caldav.SourceType, identifier)
		require.NoError(t, err)
	}
	attempts := syncattempt.New(ctx, st, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, attempts.Monitor.Refresh(ctx))
	ctx = withInvocation(ctx, &invocation{syncAttempts: attempts})
	src := config.CalDAVSource{Name: "work", URL: "https://caldav.example.com/", Username: "me@example.com", PasswordFile: filepath.Join(t.TempDir(), "missing.password")}

	for range 2 {
		err := attempts.Wrap(func(ctx context.Context) error {
			return syncCalDAVAccount(ctx, io.Discard, st, src)
		})(ctx)
		require.ErrorContains(t, err, "password")
	}
	runs, err := syncattempt.ListSourceFailureRuns(ctx, st.LoggedReader(), 1)
	require.NoError(t, err)
	failing := map[string]int{}
	for _, run := range runs {
		failing[run.Identifier] = run.ConsecutiveFailures
	}
	assert.Equal(t, map[string]int{work[0]: 2, work[1]: 2}, failing, "each attempt counts once against each calendar of the account, and only that account")
}
