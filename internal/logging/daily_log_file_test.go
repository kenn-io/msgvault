package logging

import (
	"fmt"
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
	file := &dailyLogFile{dir: dir, now: time.Now, maxBytes: 1000}
	require.NoError(file.Close())
	_, err = file.Write([]byte("late"))
	require.ErrorIs(err, os.ErrClosed)
}

func TestDailyLogFilesSharedByTwoWritersKeepEveryRecord(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	open := func() *dailyLogFile {
		file := &dailyLogFile{dir: dir, now: func() time.Time { return time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC) }, maxBytes: 20, keepRotated: 10}
		require.NoError(file.open())
		t.Cleanup(func() { _ = file.Close() })
		return file
	}
	first, second := open(), open()
	var want []string
	for i := range 20 {
		writer := first
		// The second writer is idle while the first one rotates several times.
		if i%7 == 6 {
			writer = second
		}
		record := fmt.Sprintf("record %02d", i)
		_, err := writer.Write([]byte(record + "\n"))
		require.NoError(err)
		want = append(want, record)
	}
	var got []string
	entries, err := os.ReadDir(dir)
	require.NoError(err)
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(err)
		assert.LessOrEqual(t, len(content), 30, entry.Name())
		got = append(got, strings.Fields(strings.ReplaceAll(string(content), "record ", "record_"))...)
	}
	for i := range want {
		want[i] = strings.ReplaceAll(want[i], " ", "_")
	}
	assert.ElementsMatch(t, want, got)
}

func TestRotateKeepsCopiesWhenTheLogCannotBeMoved(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "msgvault.log")
	for i, content := range []string{"newest", "middle", "oldest"} {
		require.NoError(os.WriteFile(fmt.Sprintf("%s.%d", path, i+1), []byte(content), 0o600))
	}
	// The log itself is missing, so every attempt fails at the same step as on
	// Windows, where another process can hold it open.
	for range 5 {
		require.Error(rotate(path, 3))
	}
	for i, want := range map[int]string{2: "newest", 3: "middle"} {
		content, err := os.ReadFile(fmt.Sprintf("%s.%d", path, i))
		require.NoError(err)
		assert.Equal(t, want, string(content))
	}
}

func TestDailyLogFileResumesAfterItCouldNotBeOpened(t *testing.T) {
	require := require.New(t)
	dir := filepath.Join(t.TempDir(), "logs")
	file := &dailyLogFile{dir: dir, now: time.Now, maxBytes: 1000, keepRotated: 1}
	require.NoError(file.open())
	t.Cleanup(func() { _ = file.Close() })

	// A plain file where the folder was makes every open fail.
	require.NoError(file.file.Close())
	require.NoError(os.RemoveAll(dir))
	require.NoError(os.WriteFile(dir, nil, 0o600))
	file.path = "" // the day changed
	for range 2 {
		_, err := file.Write([]byte("lost\n"))
		require.Error(err)
	}

	require.NoError(os.Remove(dir))
	_, err := file.Write([]byte("resumed\n"))
	require.NoError(err)
	content, err := os.ReadFile(file.path)
	require.NoError(err)
	assert.Equal(t, "resumed\n", string(content))
}
