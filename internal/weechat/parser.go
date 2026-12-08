// Package weechat imports IRC logs written by WeeChat's logger plugin.
package weechat

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // Message IDs need a stable digest, not a secure one.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

const (
	logPrefix = "irc."
	logSuffix = ".weechatlog"
	// timeLayout is the logger's default time_format, written in local time.
	timeLayout = "2006-01-02 15:04:05"
	// nickModes are the channel-status characters WeeChat puts before a nick.
	nickModes = "@+%~&!"
)

// eventPrefixes are WeeChat's default prefixes for lines that are not chat:
// joins, parts and quits, network notices such as modes, topics and nick
// changes, and errors.
var eventPrefixes = map[string]bool{"-->": true, "<--": true, "--": true, "=!=": true, "<-->": true}

// ParseLogName splits a logger file name, irc.<network>.<buffer>.weechatlog,
// into its network and buffer. Server buffers (irc.server.<network>) hold no
// conversation and are not logs to import.
func ParseLogName(name string) (network, buffer string, ok bool) {
	rest, found := strings.CutPrefix(name, logPrefix)
	if !found {
		return "", "", false
	}
	rest, found = strings.CutSuffix(rest, logSuffix)
	if !found {
		return "", "", false
	}
	network, buffer, found = strings.Cut(rest, ".")
	if !found || network == "" || buffer == "" || network == "server" {
		return "", "", false
	}
	return network, buffer, true
}

// IsChannel reports whether a buffer is a channel rather than a query.
func IsChannel(buffer string) bool {
	return buffer != "" && strings.ContainsRune("#&+!", rune(buffer[0]))
}

// Line is one chat message or /me action from a log.
type Line struct {
	// ID is stable across imports: network, buffer, logged time, a digest of
	// nick and text, and a counter for identical lines in the same second.
	ID     string
	SentAt time.Time
	Nick   string
	// Text is the message; an action reads "* nick does something".
	Text string
}

// Stats counts the log lines that did not become messages.
type Stats struct {
	// Events are joins, parts, quits, notices, errors and empty lines.
	Events int64
	// Malformed are lines without a timestamp before the first message, and
	// lines whose timestamp is not a real time.
	Malformed int64
}

// ReadLog calls yield for each chat line of one buffer's log, in file order.
// A line without a timestamp continues the message before it.
func ReadLog(ctx context.Context, r io.Reader, network, buffer string, loc *time.Location, yield func(Line) error) (Stats, error) {
	var stats Stats
	var stamp, prefix, text string
	open := false
	seen := map[string]int{}
	emit := func() error {
		if !open {
			return nil
		}
		open = false
		nick, body, ok := chatLine(prefix, text)
		if !ok {
			stats.Events++
			return nil
		}
		sent, err := localTime(stamp, loc)
		if err != nil {
			stats.Malformed++
			return nil //nolint:nilerr // Count the unreadable line and keep importing.
		}
		sum := sha1.Sum([]byte(nick + "\x00" + body)) //nolint:gosec // See the import.
		key := strings.Replace(stamp, " ", "T", 1) + "/" + hex.EncodeToString(sum[:])[:12]
		n := seen[key]
		seen[key] = n + 1
		return yield(Line{
			ID:     fmt.Sprintf("irc:%s/%s/%s/%d", network, buffer, key, n),
			SentAt: sent, Nick: nick, Text: body,
		})
	}
	reader := bufio.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		raw, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return stats, fmt.Errorf("read log: %w", readErr)
		}
		if raw != "" && !strings.HasSuffix(raw, "\n") {
			// WeeChat is still writing this line. A message it starts or
			// continues would change, and so would its ID: leave both for
			// a later run. Only a full timestamp shows the message before
			// it is complete.
			if hasTimestamp(raw) {
				return stats, emit()
			}
			return stats, nil
		}
		if raw != "" {
			line := strings.ToValidUTF8(strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"), "�")
			if hasTimestamp(line) {
				if err := emit(); err != nil {
					return stats, err
				}
				stamp = line[:len(timeLayout)]
				prefix, text, _ = strings.Cut(line[len(timeLayout)+1:], "\t")
				open = true
			} else if open {
				text += "\n" + line
			} else {
				stats.Malformed++
			}
		}
		if readErr != nil {
			return stats, emit()
		}
	}
}

// hasTimestamp reports whether a line starts "YYYY-MM-DD HH:MM:SS<tab>".
func hasTimestamp(line string) bool {
	if len(line) <= len(timeLayout) || line[len(timeLayout)] != '\t' {
		return false
	}
	for i := range len(timeLayout) {
		if digit := timeLayout[i] >= '0' && timeLayout[i] <= '9'; digit {
			if line[i] < '0' || line[i] > '9' {
				return false
			}
		} else if line[i] != timeLayout[i] {
			return false
		}
	}
	return true
}

// chatLine returns the nick and message of a chat or action line, and false
// for joins, parts, notices and lines with no text.
func chatLine(prefix, text string) (nick, body string, ok bool) {
	prefix = strings.TrimFunc(prefix, isBlank)
	if prefix == "" || eventPrefixes[prefix] || strings.TrimFunc(text, isBlank) == "" {
		return "", "", false
	}
	if prefix == "*" {
		// An action's text is "nick does something".
		nick, _, _ = strings.Cut(text, " ")
		body = "* " + text
	} else {
		nick, body = prefix, text
	}
	nick = strings.TrimLeft(nick, nickModes)
	return nick, body, nick != ""
}

// isBlank reports whether r shows nothing: white space, or one of the
// separators 0x1C to 0x1F that IRC uses as formatting codes.
func isBlank(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// localTime reads a logged wall-clock time in loc and returns it in UTC, the
// form the archive compares and sorts stored times in. A time repeated when
// clocks go back is taken as its first occurrence.
func localTime(stamp string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation(timeLayout, stamp, loc)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse log time %q: %w", stamp, err)
	}
	_, offset := t.Zone()
	_, before := t.Add(-24 * time.Hour).Zone()
	if earlier := t.Add(time.Duration(offset-before) * time.Second); earlier.Before(t) && earlier.Format(timeLayout) == stamp {
		return earlier.UTC(), nil
	}
	return t.UTC(), nil
}
