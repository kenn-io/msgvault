package weechat

import (
	"context"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLogName(t *testing.T) {
	networks := []string{"example", "irc.example.org", "irc", "server.example", "server"}
	for _, tc := range []struct {
		name, network, buffer string
		ok                    bool
	}{
		{"irc.example.#chat.weechatlog", "example", "#chat", true},
		{"irc.irc.example.org.#chat.weechatlog", "irc.example.org", "#chat", true},
		{"irc.irc.example.org.alex.weechatlog", "irc.example.org", "alex", true},
		{"irc.net.example.com.#chat.dev.weechatlog", "net.example.com", "#chat.dev", true},
		{"irc.unknown.alex.weechatlog", "unknown", "alex", true},
		{"irc.example.#chat.dev.weechatlog", "example", "#chat.dev", true},
		{"irc.example.alex.weechatlog", "example", "alex", true},
		{"irc.server.example.#chat.weechatlog", "server.example", "#chat", true},
		{"irc.server.example.alex.weechatlog", "server.example", "alex", true},
		{"irc.server.server.example.weechatlog", "", "", false},
		{"irc.server.#chat.weechatlog", "server", "#chat", true},
		{"irc.server.alex.weechatlog", "server", "alex", true},
		{"irc.server.server.weechatlog", "", "", false},
		{"irc.server.example.weechatlog", "", "", false},
		{"irc.example.weechatlog", "", "", false},
		{"python.slack.example.#chat.weechatlog", "", "", false},
		{"core.weechat.weechatlog", "", "", false},
		{"irc.example.#chat.weechatlog.1.gz", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			network, buffer, ok := ParseLogName(tc.name, networks)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.network, network)
			assert.Equal(t, tc.buffer, buffer)
		})
	}
}

func TestDiscoverNetworks(t *testing.T) {
	names := []string{
		"irc.server.server.example.weechatlog",
		"irc.server.example.#chat.weechatlog",
		"irc.server.example.alex.weechatlog",
		"irc.server.server.weechatlog",
		"irc.server.#ops.weechatlog",
		"irc.server.casey.weechatlog",
		"irc.server.libera.weechatlog",
		"irc.libera.#go.weechatlog",
	}
	assert.ElementsMatch(t, []string{"server.example", "server", "libera"}, DiscoverNetworks(names))
}

func TestIsChannel(t *testing.T) {
	for _, channel := range []string{"#chat", "&local", "+modeless", "!safe"} {
		assert.True(t, IsChannel(channel), channel)
	}
	assert.False(t, IsChannel("alex"))
}

func readAll(t *testing.T, log, zone string) ([]Line, Stats) {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	var lines []Line
	stats, err := ReadLog(t.Context(), strings.NewReader(log), "example", "#chat", loc, false, func(line Line) error {
		lines = append(lines, line)
		return nil
	})
	require.NoError(t, err)
	return lines, stats
}

func TestReadLogCountsLocalAndUTCTimestampsSeparately(t *testing.T) {
	const local = "2025-12-06 10:00:01\talex\thi\n"
	const utc = "2025-12-06 10:00:01.000000Z\talex\thi\n"
	mixed, _ := readAll(t, local+utc, "UTC")
	alone, _ := readAll(t, utc, "UTC")
	require.Len(t, mixed, 2)
	require.Len(t, alone, 1)
	assert.Equal(t, alone[0].ID, mixed[1].ID)
}

func TestReadLogMixedTimestamps(t *testing.T) {
	log := "2025-12-06 05:00:00\talex\thello\n" +
		"2025-12-06 10:00:01.123456Z\tblake\thi\n" +
		"2025-12-06 10:00:01.654321Z\tblake\thi\n"
	lines, stats := readAll(t, log, "America/New_York")
	require.Len(t, lines, 3)
	assert.Equal(t, Stats{}, stats)
	assert.Equal(t, "hello", lines[0].Text)
	assert.Equal(t, time.Date(2025, 12, 6, 10, 0, 0, 0, time.UTC), lines[0].SentAt)
	assert.Equal(t, "blake", lines[1].Nick)
	assert.Equal(t, time.Date(2025, 12, 6, 10, 0, 1, 123456000, time.UTC), lines[1].SentAt)
	onlyUTC, _ := readAll(t, "2025-12-06 10:00:01.654321Z\tblake\thi\n", "UTC")
	require.Len(t, onlyUTC, 1)
	assert.Equal(t, onlyUTC[0].ID, lines[2].ID)
}

func TestReadLogKeepsChatAndActions(t *testing.T) {
	assert := assert.New(t)
	log := strings.Join([]string{
		"2024-01-02 03:04:05\t-->\talex (alex@host.example) has joined #chat",
		"2024-01-02 03:04:06\t@alex\thello\tthere",
		"2024-01-02 03:04:07\t+blake\thi",
		"2024-01-02 03:04:08\t *\t@casey waves at alex",
		"2024-01-02 03:04:09\t--\tMode #chat [+o blake] by alex",
		"2024-01-02 03:04:10\t--\talex is now known as alex_",
		"2024-01-02 03:04:11\t=!=\tirc: cannot send",
		"2024-01-02 03:04:12\t<--\tblake (blake@host.example) has quit (Quit: bye)",
		"2024-01-02 03:04:13\talex\t  \x1e ",
		"2024-01-02 03:04:14\t\tno prefix",
		"2024-01-02 03:04:15\t@%+~&!dana\tall modes",
		"",
	}, "\n")
	lines, stats := readAll(t, log, "UTC")
	require.Len(t, lines, 4)
	assert.Equal("alex", lines[0].Nick)
	assert.Equal("hello\tthere", lines[0].Text)
	assert.Equal(time.Date(2024, 1, 2, 3, 4, 6, 0, time.UTC), lines[0].SentAt.UTC())
	assert.Equal("irc:example/#chat/2024-01-02T03:04:06/4115694528ff/0", lines[0].ID)
	assert.Equal("blake", lines[1].Nick)
	assert.Equal("casey", lines[2].Nick)
	assert.Equal("* @casey waves at alex", lines[2].Text)
	assert.Equal("dana", lines[3].Nick)
	assert.Equal(Stats{Events: 7}, stats)
}

func TestReadLogNumbersIdenticalLinesInOneSecond(t *testing.T) {
	assert := assert.New(t)
	log := "2024-01-02 03:04:05\talex\tyes\n" +
		"2024-01-02 03:04:05\tblake\tyes\n" +
		"2024-01-02 03:04:05\talex\tyes\n" +
		"2024-01-02 03:04:06\talex\tyes\n"
	lines, _ := readAll(t, log, "UTC")
	require.Len(t, lines, 4)
	assert.True(strings.HasSuffix(lines[0].ID, "/0"))
	assert.True(strings.HasSuffix(lines[1].ID, "/0"))
	assert.Equal(strings.TrimSuffix(lines[0].ID, "0")+"1", lines[2].ID)
	assert.True(strings.HasSuffix(lines[3].ID, "/0"))
	ids := map[string]bool{}
	for _, line := range lines {
		ids[line.ID] = true
	}
	assert.Len(ids, 4)
}

func TestReadLogJoinsContinuationLines(t *testing.T) {
	assert := assert.New(t)
	log := "stray line before any message\n" +
		"2024-01-02 03:04:05\talex\tfirst\r\n" +
		"second\n" +
		"\n" +
		"2024-01-02 03:04:06\t-->\tblake has joined\n" +
		"still the join\n" +
		"2024-02-30 03:04:07\talex\tno such day\n" +
		"2024-01-02 03:04:08\tblake\tbad \xff byte\n"
	lines, stats := readAll(t, log, "UTC")
	require.Len(t, lines, 2)
	assert.Equal("first\nsecond\n", lines[0].Text)
	assert.Equal("bad � byte", lines[1].Text)
	assert.Equal(Stats{Events: 1, Malformed: 2}, stats)
}

func TestReadLogLeavesAnUnfinishedLastLine(t *testing.T) {
	assert := assert.New(t)
	done := "2024-01-02 03:04:05\talex\tfirst\n"
	lines, stats := readAll(t, done+"2024-01-02 03:04:06\tblake\thel", "UTC")
	require.Len(t, lines, 1)
	assert.Equal("first", lines[0].Text)
	assert.EqualValues(1, stats.Deferred)
	// A message whose continuation line is still being written waits too,
	// and a cut-off timestamp could be one.
	lines, stats = readAll(t, done+"2024-01-02 03:04:06\tblake\tone\ntw", "UTC")
	require.Len(t, lines, 1)
	assert.EqualValues(1, stats.Deferred)
	lines, stats = readAll(t, done+"2024-01-02 03:0", "UTC")
	assert.Empty(lines)
	assert.EqualValues(1, stats.Deferred)
	lines, stats = readAll(t, done+"2024-01-02 03:04:06\tblake\thello\n", "UTC")
	require.Len(t, lines, 2)
	assert.Equal("hello", lines[1].Text)
	assert.Zero(stats.Deferred)
}

func TestReadLogKeepsBackTheLastMessageOfAGrowingLog(t *testing.T) {
	var texts []string
	stats, err := ReadLog(t.Context(), strings.NewReader("2024-01-02 03:04:05\talex\tfirst\n2024-01-02 03:04:06\tblake\tone\n"),
		"example", "#chat", time.UTC, true, func(line Line) error {
			texts = append(texts, line.Text)
			return nil
		})
	require.NoError(t, err)
	assert.Equal(t, []string{"first"}, texts)
	assert.EqualValues(t, 1, stats.Deferred)
}

func TestReadLogCountsIdenticalLinesAcrossARepeatedHour(t *testing.T) {
	// Clocks go back: 01:30 is logged twice, an hour apart.
	log := "2024-11-03 01:30:00\talex\tsame\n" +
		"2024-11-03 01:59:59\tblake\tlater\n" +
		"2024-11-03 01:30:00\talex\tsame\n" +
		"2024-11-03 05:00:00\tblake\tmuch later\n"
	lines, _ := readAll(t, log, "America/New_York")
	require.Len(t, lines, 4)
	assert.NotEqual(t, lines[0].ID, lines[2].ID)
}

func TestReadLogCountsIdenticalLinesAcrossAClockSetBack(t *testing.T) {
	log := "2024-01-02 00:00:00\talex\tsame\n" +
		"2024-01-02 03:01:00\tblake\tlater\n" +
		"2024-01-02 00:00:00\talex\tsame\n"
	lines, _ := readAll(t, log, "UTC")
	require.Len(t, lines, 3)
	assert.NotEqual(t, lines[0].ID, lines[2].ID)
}

func TestReadLogReplacesNULBytes(t *testing.T) {
	lines, _ := readAll(t, "2024-01-02 03:04:05\talex\ta\x00b\n", "UTC")
	require.Len(t, lines, 1)
	assert.Equal(t, "a\ufffdb", lines[0].Text)
}

func TestReadLogReadsWallClockInZone(t *testing.T) {
	assert := assert.New(t)
	log := "2024-01-15 12:00:00\talex\twinter\n" +
		"2024-07-15 12:00:00\talex\tsummer\n" +
		// Clocks go back at 02:00 PDT on 2024-11-03: 01:30 happens twice.
		"2024-11-03 01:30:00\talex\trepeated hour\n"
	lines, _ := readAll(t, log, "America/Los_Angeles")
	require.Len(t, lines, 3)
	assert.Equal(time.Date(2024, 1, 15, 20, 0, 0, 0, time.UTC), lines[0].SentAt.UTC())
	assert.Equal(time.Date(2024, 7, 15, 19, 0, 0, 0, time.UTC), lines[1].SentAt.UTC())
	assert.Equal(time.Date(2024, 11, 3, 8, 30, 0, 0, time.UTC), lines[2].SentAt.UTC())
	assert.Equal("irc:example/#chat/2024-11-03T01:30:00/"+strings.Split(lines[2].ID, "/")[3]+"/0", lines[2].ID)

	// East of UTC the same rule holds: 02:30 on 2024-10-27 is first CEST.
	lines, _ = readAll(t, "2024-10-27 02:30:00\talex\trepeated hour\n", "Europe/Berlin")
	require.Len(t, lines, 1)
	assert.Equal(time.Date(2024, 10, 27, 0, 30, 0, 0, time.UTC), lines[0].SentAt.UTC())
}

func TestReadLogStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ReadLog(ctx, strings.NewReader("2024-01-02 03:04:05\talex\thi\n"), "example", "#chat", time.UTC, false, func(Line) error { return nil })
	require.ErrorIs(t, err, context.Canceled)
}
