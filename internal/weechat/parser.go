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
	"slices"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/textutil"
)

const (
	logPrefix = "irc."
	logSuffix = ".weechatlog"
	// WeeChat 4.8 changed the default from local time to UTC with microseconds.
	timeLayout = "2006-01-02 15:04:05"
	utcLayout  = "2006-01-02T15:04:05.000000Z"
	// nickModes are the channel-status characters WeeChat puts before a nick.
	nickModes = "@+%~&!"
)

// eventPrefixes are WeeChat's default prefixes for lines that are not chat:
// joins, parts and quits, network notices such as modes, topics and nick
// changes, and errors.
var eventPrefixes = map[string]bool{"-->": true, "<--": true, "--": true, "=!=": true, "<-->": true}

// ServerLogName returns the network a server buffer's log,
// irc.server.<network>.weechatlog, belongs to. Server buffers hold no
// conversation and are not imported; they name the networks.
func ServerLogName(name string) (network string, ok bool) {
	rest, found := strings.CutPrefix(name, logPrefix+"server.")
	if !found {
		return "", false
	}
	network, found = strings.CutSuffix(rest, logSuffix)
	return network, found && network != "" && !IsChannel(network)
}

// DiscoverNetworks returns the network names identified by server buffer logs
// in names, ignoring channel and query logs of networks named "server" or
// starting with "server." whose filenames also begin with "irc.server.".
func DiscoverNetworks(names []string) []string {
	var raw []string
	for _, name := range names {
		if server, ok := ServerLogName(name); ok {
			raw = append(raw, server)
		}
	}
	hasBuffer := func(network string) bool {
		prefix := logPrefix + network + "."
		for _, name := range names {
			if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, logSuffix) {
				return true
			}
		}
		return false
	}
	var networks []string
	for _, candidate := range raw {
		shadowed := false
		rest := "server." + candidate
		for _, other := range raw {
			if other != candidate && strings.HasPrefix(rest, other+".") {
				shadowed = true
				break
			}
		}
		if !shadowed || hasBuffer(candidate) {
			networks = append(networks, candidate)
		}
	}
	return networks
}

// ParseLogName splits a logger file name, irc.<network>.<buffer>.weechatlog,
// into its network and buffer. A network name may hold dots or start with
// "server": it is the longest of networks that the name starts with (skipping
// any network's own irc.server.<network>.weechatlog server buffer), else what
// precedes the first channel name, else what precedes the first dot.
func ParseLogName(name string, networks []string) (network, buffer string, ok bool) {
	rest, found := strings.CutPrefix(name, logPrefix)
	if !found {
		return "", "", false
	}
	rest, found = strings.CutSuffix(rest, logSuffix)
	if !found {
		return "", "", false
	}
	if afterServer, isServer := strings.CutPrefix(rest, "server."); isServer {
		if slices.Contains(networks, afterServer) {
			return "", "", false
		}
	}
	for _, known := range networks {
		if len(known) > len(network) && strings.HasPrefix(rest, known+".") {
			network = known
		}
	}
	if network == "" {
		if strings.HasPrefix(rest, "server.") {
			return "", "", false
		}
		cut := strings.Index(rest, ".")
		for i := 0; i+1 < len(rest); i++ {
			if rest[i] == '.' && IsChannel(rest[i+1:]) {
				cut = i
				break
			}
		}
		if cut < 0 {
			return "", "", false
		}
		network = rest[:cut]
	}
	buffer = rest[len(network)+1:]
	if network == "" || buffer == "" {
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
	// Deferred are unfinished trailing lines or the last message of a log
	// that WeeChat may still be writing.
	Deferred int64
}

// lineKey is what makes two chat lines of a buffer the same: the logged
// timestamp and the first six bytes of the digest of nick and text, the part of
// the digest a message ID carries. It stands for that part of the ID in 16
// bytes, since ReadLog keeps one for every message of a log.
type lineKey struct {
	micros int64
	digest [6]byte
	utc    bool
}

// ReadLog calls yield for each chat line of one buffer's log, in file order.
// A line without a timestamp continues the message before it. growing says
// WeeChat may still be writing the log: its last message can gain lines, and
// with them another ID, so it is left for a later run.
func ReadLog(ctx context.Context, r io.Reader, network, buffer string, loc *time.Location, growing bool, yield func(Line) error) (Stats, error) {
	var stats Stats
	var stamp, prefix, text string
	open := false
	seen := map[lineKey]int32{}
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
		utc := len(stamp) == len(utcLayout)
		var sent, wall time.Time
		var err error
		if utc {
			sent, err = time.Parse(utcLayout, stamp)
			wall = sent
		} else {
			sent, err = localTime(stamp, loc)
			wall, _ = time.Parse(timeLayout, stamp)
		}
		if err != nil {
			stats.Malformed++
			return nil //nolint:nilerr // Count the unreadable line and keep importing.
		}
		sum := sha1.Sum([]byte(nick + "\x00" + body)) //nolint:gosec // See the import.
		key := strings.Replace(stamp, " ", "T", 1) + "/" + hex.EncodeToString(sum[:])[:12]
		counted := lineKey{micros: wall.UnixMicro(), utc: utc}
		copy(counted.digest[:], sum[:])
		n := seen[counted]
		seen[counted] = n + 1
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
			stats.Deferred++
			if timestamp(raw) != "" {
				return stats, emit()
			}
			return stats, nil
		}
		if raw != "" {
			line := textutil.ReplaceNUL(strings.ToValidUTF8(strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r"), "�"))
			if next := timestamp(line); next != "" {
				if err := emit(); err != nil {
					return stats, err
				}
				stamp = next
				prefix, text, _ = strings.Cut(line[len(stamp)+1:], "\t")
				open = true
			} else if open {
				text += "\n" + line
			} else {
				stats.Malformed++
			}
		}
		if readErr != nil {
			if growing {
				if open {
					if trimmed := strings.TrimFunc(prefix, isBlank); trimmed != "" && !eventPrefixes[trimmed] {
						stats.Deferred++
					}
				}
				return stats, nil
			}
			return stats, emit()
		}
	}
}

// timestamp recognizes the shape even for invalid dates so they count as
// malformed lines instead of continuing the previous message.
func timestamp(line string) string {
	stamp, _, ok := strings.Cut(line, "\t")
	if !ok {
		return ""
	}
	var layout string
	switch len(stamp) {
	case len(timeLayout):
		layout = timeLayout
	case len(utcLayout):
		layout = utcLayout
	default:
		return ""
	}
	for i := range len(layout) {
		if layout[i] >= '0' && layout[i] <= '9' {
			if stamp[i] < '0' || stamp[i] > '9' {
				return ""
			}
		} else if stamp[i] != layout[i] {
			return ""
		}
	}
	return stamp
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
