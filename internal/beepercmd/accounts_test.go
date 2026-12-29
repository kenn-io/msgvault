package beepercmd

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func TestResolveBeeperSyncAccountsValidatesAndDeduplicatesExplicitIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	_, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "telegram")
	require.NoError(err)

	accounts, err := ResolveAccounts(t.Context(), st, []string{"signal", "signal", "telegram"}, config.NewDefaultConfig(), false)
	require.NoError(err)
	assert.Equal([]string{"signal", "telegram"}, accounts)

	_, err = ResolveAccounts(t.Context(), st, []string{"signal", "typo"}, config.NewDefaultConfig(), false)
	require.ErrorContains(err, `beeper account "typo" is not registered`)
}

func TestResolveBeeperSyncAccountsMatchesAliasCaseInsensitively(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	alias := "Work Chat"
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)

	accounts, err := ResolveAccounts(t.Context(), st, []string{"work chat"}, config.NewDefaultConfig(), false)
	require.NoError(err)
	assert.Equal([]string{"signal"}, accounts)
}

func TestFilterBeeperReanchorMarkedAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	blocked, err := st.GetOrCreateSource(sourceTypeBeeper, "blocked")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "ready")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(blocked.ID),
		"manual verification required"))

	previousLogger := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	eligible, err := FilterScheduledAccounts(t.Context(), st, []string{"blocked", "ready"})
	require.NoError(err)
	assert.Equal([]string{"ready"}, eligible)
	assert.Contains(logs.String(), "skipping scheduled Beeper sync until manual anchor verification")
	assert.Contains(logs.String(), "account=blocked")
	assert.Contains(logs.String(), fmt.Sprintf("source_id=%d", blocked.ID))
	assert.Contains(logs.String(), "msgvault sync-beeper reanchor --account blocked")
	assert.Contains(logs.String(), fmt.Sprintf("msgvault update-account --source-id %d --history-only", blocked.ID))
}

func TestScheduledBeeperHistoryOnlyDoesNotWarnOrClearMarker(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	history, err := st.GetOrCreateSource(sourceTypeBeeper, "historical-example")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "live-example")
	require.NoError(err)
	value := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), history.ID, store.SourceSettingsUpdate{HistoryOnly: &value})
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(history.ID), "synthetic verification required"))
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	eligible, err := FilterScheduledAccounts(t.Context(), st, []string{history.Identifier, "live-example"})
	require.NoError(err)
	assert.Equal([]string{"live-example"}, eligible)
	assert.NotContains(logs.String(), "skipping scheduled Beeper sync")
	_, marked, err := st.GetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(history.ID))
	require.NoError(err)
	assert.True(marked)
	_, err = ResolveAccounts(t.Context(), st, []string{history.Identifier}, config.NewDefaultConfig(), false)
	require.Error(err, "manual sync requires clearing history-only first")
}

func TestBeeperBackfillIncludesHistoryOnlyAccounts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "signal-history")
	require.NoError(err)
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(err)
	for _, selection := range [][]string{nil, {source.Identifier}} {
		accounts, err := ResolveAccounts(t.Context(), st, selection, config.NewDefaultConfig(), true)
		require.NoError(err)
		assert.Equal([]string{source.Identifier}, accounts)
	}
}
