package logging

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDailyLogFileStartsNewFileWhileOpen(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	now := time.Date(2026, 5, 1, 23, 0, 0, 0, time.UTC)
	result, err := BuildHandler(Options{
		LogsDir: dir, MaxFileBytes: 1000, KeepRotated: 2, Stderr: &strings.Builder{},
		Now: func() time.Time { return now },
	})
	require.NoError(err)
	logger := slog.New(result.Handler)
	names := func() []string {
		entries, err := os.ReadDir(dir)
		require.NoError(err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}

	logger.Info("first")
	assert.Equal([]string{"msgvault-2026-05-01.log"}, names())

	logger.Info(strings.Repeat("x", 1000))
	logger.Info("after the limit")
	assert.Equal([]string{"msgvault-2026-05-01.log", "msgvault-2026-05-01.log.1"}, names())
	current, err := os.ReadFile(filepath.Join(dir, "msgvault-2026-05-01.log"))
	require.NoError(err)
	assert.Contains(string(current), "after the limit")
	assert.NotContains(string(current), "first")

	now = now.Add(2 * time.Hour)
	logger.Info("next day")
	assert.Equal([]string{"msgvault-2026-05-01.log", "msgvault-2026-05-01.log.1", "msgvault-2026-05-02.log"}, names())

	result.Close()
	file := &dailyLogFile{}
	_, err = file.Write([]byte("late"))
	require.ErrorIs(err, os.ErrClosed)
}
