package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// maxBodyLinesBeforeTimestamp limits the look-ahead window when scanning
// for a timestamp line after a sender name in HTML message blocks.
const maxBodyLinesBeforeTimestamp = 64

// htmlTimeLayouts are the candidate layouts the HTML parser tries when
// interpreting a timestamp string. All parsed times are treated as UTC;
// Facebook HTML exports do not expose a timezone (plan D6).
var htmlTimeLayouts = []string{
	"Jan 2, 2006, 3:04 PM",
	"Jan 2, 2006 at 3:04 PM",
	"2 Jan 2006, 15:04",
	"Jan 2, 2006, 3:04:05 PM",
}

// parseHTMLTimestamp parses a stamp string with any of the known layouts,
// returning the time in UTC. Returns the zero value and false on failure.
func parseHTMLTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range htmlTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ParseHTMLThread parses a DYI HTML thread directory and returns a Thread.
func ParseHTMLThread(rootDir, threadDir string) (*Thread, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: abs root: %w", err)
	}
	absThreadDir, err := filepath.Abs(threadDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: abs thread dir: %w", err)
	}
	exportRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: open root: %w", err)
	}
	defer func() { _ = exportRoot.Close() }()

	entries, err := readExportDir(exportRoot, absRoot, absThreadDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: read html thread dir: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "message_") && strings.HasSuffix(name, ".html") {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("fbmessenger: no message_*.html files in %s", threadDir)
	}
	sort.Strings(files)

	var thread Thread
	thread.Format = "html"
	thread.DirName = filepath.Base(threadDir)

	for _, name := range files {
		data, err := readExportRegularFile(exportRoot, absRoot, filepath.Join(absThreadDir, name))
		if err != nil {
			return nil, fmt.Errorf("fbmessenger: read %s: %w", name, err)
		}
		thread.RawBytes = append(thread.RawBytes, data...)
		doc, err := html.Parse(strings.NewReader(string(data)))
		if err != nil {
			return nil, fmt.Errorf("fbmessenger: parse %s: %w", name, err)
		}
		if title := extractHTMLTitle(doc); title != "" && thread.Title == "" {
			thread.Title = title
		}
		lines, media := collectHTMLLines(doc)
		participants, msgs := parseHTMLLines(lines, media, absRoot, absThreadDir, &thread)
		if len(thread.Participants) == 0 {
			thread.Participants = participants
		}
		base := len(thread.Messages)
		for i := range msgs {
			msgs[i].Index = base + i
		}
		thread.Messages = append(thread.Messages, msgs...)
	}

	if len(thread.Participants) <= 2 {
		thread.ConvType = "direct_chat"
	} else {
		thread.ConvType = "group_chat"
	}

	sort.SliceStable(thread.Messages, func(i, j int) bool {
		if thread.Messages[i].SentAt.IsZero() || thread.Messages[j].SentAt.IsZero() {
			return thread.Messages[i].Index < thread.Messages[j].Index
		}
		return thread.Messages[i].SentAt.Before(thread.Messages[j].SentAt)
	})
	// Re-number indices after sort so Index remains monotonic.
	for i := range thread.Messages {
		thread.Messages[i].Index = i
	}
	return &thread, nil
}

// extractHTMLTitle finds the document <title> text.
func extractHTMLTitle(n *html.Node) string {
	if n.Type == html.ElementNode && n.Data == "title" && n.FirstChild != nil {
		return strings.TrimSpace(n.FirstChild.Data)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if t := extractHTMLTitle(c); t != "" {
			return t
		}
	}
	return ""
}

// htmlMediaRef records a file an element points at and the index in the lines
// array where it appears, so parseHTMLLines can associate it with the correct
// message block.
type htmlMediaRef struct {
	Tag     string // "img", "video", "audio", or "a"
	Src     string
	LineIdx int // index into the lines slice at point of encounter
}

// htmlAttr returns the value of n's attribute key, or "".
func htmlAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// htmlMediaSrc returns the file n shows, plays, or links to, or "".
func htmlMediaSrc(n *html.Node) string {
	switch n.Data {
	case "img":
		return htmlAttr(n, "src")
	case "video", "audio":
		src := htmlAttr(n, "src")
		for c := n.FirstChild; c != nil && src == ""; c = c.NextSibling {
			if c.Type == html.ElementNode && c.Data == "source" {
				src = htmlAttr(c, "src")
			}
		}
		if isRelativePath(src) {
			return src
		}
	case "a":
		// Exports keep media in subfolders; a link without one is a page
		// anchor or something the sender typed.
		if href := htmlAttr(n, "href"); isRelativePath(href) && strings.Contains(href, "/") {
			return href
		}
	}
	return ""
}

// isRelativePath reports whether s is a path inside the export rather than a
// web address.
func isRelativePath(s string) bool {
	return !strings.Contains(s, ":") && !strings.HasPrefix(s, "/")
}

// collectHTMLLines walks the body of the document and returns a flat list
// of logical text lines plus positioned media references.
//
// A "line" is the concatenated text content of a leaf block-level element
// (div/p/span when it contains no block-level descendants). Whitespace
// runs inside a line are collapsed.
//
// Media are recorded with the line index at the time they are encountered
// in document order, so callers can associate each file with the message
// block whose line range contains it.
func collectHTMLLines(doc *html.Node) ([]string, []htmlMediaRef) {
	var body *html.Node
	var find func(n *html.Node)
	find = func(n *html.Node) {
		if body != nil {
			return
		}
		if n.Type == html.ElementNode && n.Data == "body" {
			body = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	if body == nil {
		body = doc
	}

	var lines []string
	var media []htmlMediaRef

	// record notes the file n points at, if any, at the current line index.
	record := func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if src := htmlMediaSrc(n); src != "" {
			media = append(media, htmlMediaRef{Tag: n.Data, Src: src, LineIdx: len(lines)})
		}
	}
	// collectMedia records every file under n.
	var collectMedia func(n *html.Node)
	collectMedia = func(n *html.Node) {
		record(n)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collectMedia(c)
		}
	}

	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && isLeafBlock(n) {
			// Collect files inside the leaf block at the current line position.
			collectMedia(n)
			text := collapseWhitespace(textContent(n))
			if text != "" {
				lines = append(lines, text)
			}
			return
		}
		// Pick up files that live outside leaf blocks (e.g. between divs).
		record(n)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	return lines, media
}

// isLeafBlock returns true for block-level elements that contain no
// block-level descendants. The DOM walker treats such elements as the
// boundary of one logical text line.
func isLeafBlock(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.Data {
	case "div", "p", "li", "td", "h1", "h2", "h3", "h4":
		// fall through
	default:
		return false
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			switch c.Data {
			case "div", "p", "li", "td", "h1", "h2", "h3", "h4":
				return false
			}
			if hasBlockDescendant(c) {
				return false
			}
		}
	}
	return true
}

func hasBlockDescendant(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			switch c.Data {
			case "div", "p", "li", "td", "h1", "h2", "h3", "h4":
				return true
			}
			if hasBlockDescendant(c) {
				return true
			}
		}
	}
	return false
}

// textContent returns the concatenation of text nodes under n.
func textContent(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(textContent(c))
	}
	return b.String()
}

var wsRun = regexp.MustCompile(`[ \t\f\v]+`)

// Short lines with a year and time may be unread dates or message text.
const htmlYear = `(?:^|\P{Nd})\p{Nd}{4}(?:\P{Nd}|$)`
const htmlTime = `\p{Nd}{1,2}:\p{Nd}{2}`

var htmlDateLine = regexp.MustCompile(htmlYear + ".*" + htmlTime + "|" + htmlTime + ".*" + htmlYear)

func collapseWhitespace(s string) string {
	s = html.UnescapeString(s)
	// Collapse horizontal whitespace runs but preserve newlines so body
	// text keeps paragraph breaks.
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(wsRun.ReplaceAllString(line, " "))
	}
	// Rejoin and trim leading/trailing blank lines.
	joined := strings.Join(lines, "\n")
	joined = strings.Trim(joined, "\n")
	return joined
}

// parseHTMLLines scans the flat text-line output of collectHTMLLines,
// extracts the participants header, and walks the remaining lines
// collecting (sender, body, timestamp) triples. Files are assigned to
// the message block whose line range contains their DOM position.
func parseHTMLLines(lines []string, media []htmlMediaRef, absRoot, htmlDir string, thread *Thread) ([]Participant, []Message) {
	var participants []Participant
	participantNames := make(map[string]bool)
	// remainingStart is the offset into lines where message blocks begin
	// (after the Participants: header). Media LineIdx values are relative
	// to the original lines slice, so we track this offset.
	remainingStart := 0
	remaining := lines
	for i, ln := range lines {
		if after, ok := strings.CutPrefix(ln, "Participants:"); ok {
			rest := strings.TrimSpace(after)
			for part := range strings.SplitSeq(rest, ",") {
				name := strings.TrimSpace(part)
				if name == "" {
					continue
				}
				if !participantNames[name] {
					participantNames[name] = true
					participants = append(participants, Participant{Name: name})
				}
			}
			remaining = lines[i+1:]
			remainingStart = i + 1
			break
		}
	}

	// mediaInRange returns files whose LineIdx falls in [loLine, hiLine).
	// LineIdx values are in the original lines coordinate space.
	mediaInRange := func(loLine, hiLine int) []htmlMediaRef {
		var out []htmlMediaRef
		for _, ref := range media {
			if ref.LineIdx >= loLine && ref.LineIdx < hiLine {
				out = append(out, ref)
			}
		}
		return out
	}

	var messages []Message
	// Scan for message blocks. A message is a window that starts with a
	// participant name line, ends with a timestamp line, and has zero or
	// more body lines in between.
	i := 0
	for i < len(remaining) {
		sender := remaining[i]
		if !participantNames[sender] {
			i++
			continue
		}
		// Find the next timestamp line.
		end := -1
		nextSender := -1
		for j := i + 1; j < len(remaining) && j < i+1+maxBodyLinesBeforeTimestamp; j++ {
			if _, ok := parseHTMLTimestamp(remaining[j]); ok {
				end = j
				break
			}
			// If we hit another sender name before a timestamp, this
			// block lacks a timestamp; bail out gracefully and resume
			// scanning at that candidate rather than advancing one line
			// at a time through the failed window.
			if participantNames[remaining[j]] {
				nextSender = j
				break
			}
		}
		if end == -1 {
			stop := len(remaining)
			if nextSender != -1 {
				stop = nextSender
			}
			if stop > i+1 && stop <= i+1+maxBodyLinesBeforeTimestamp && len([]rune(remaining[stop-1])) <= 64 && htmlDateLine.MatchString(remaining[stop-1]) {
				if thread.UnreadDates == 0 {
					thread.UnreadDateExample = remaining[stop-1]
				}
				thread.UnreadDates++
			}
			if nextSender > i {
				i = nextSender
			} else {
				i++
			}
			continue
		}
		bodyLines := remaining[i+1 : end]
		body := strings.Join(bodyLines, "\n")
		ts, _ := parseHTMLTimestamp(remaining[end])

		msg := Message{
			SenderName: sender,
			SentAt:     ts,
			Body:       body,
		}

		// Attach files whose DOM position falls within this message
		// block's line range [sender line .. timestamp line].
		blockMedia := mediaInRange(remainingStart+i, remainingStart+end+1)
		shown := make(map[string]bool, len(blockMedia))
		for _, ref := range blockMedia {
			shown[ref.Src] = shown[ref.Src] || ref.Tag != "a"
		}
		hasImage := false
		for _, ref := range blockMedia {
			// A link beside the media it points at adds nothing.
			if ref.Tag == "a" && shown[ref.Src] {
				continue
			}
			hasImage = hasImage || ref.Tag == "img"
			msg.Attachments = append(msg.Attachments, makeHTMLAttachment(absRoot, htmlDir, ref))
		}
		if hasImage && body == "" {
			msg.Body = "[photo]"
		}
		msg.IdentityBody = msg.Body
		// Named after IdentityBody is set, so messages archived before these
		// files were read update in place.
		if msg.Body == "" && len(msg.Attachments) > 0 {
			msg.Body = "[" + msg.Attachments[0].Kind + "]"
		}

		messages = append(messages, msg)
		i = end + 1
	}
	return participants, messages
}

// makeHTMLAttachment resolves ref against the chat folder, where the HTML file
// lives, or against the export root.
func makeHTMLAttachment(absRoot, htmlDir string, ref htmlMediaRef) Attachment {
	var kind string
	switch ref.Tag {
	case "img":
		kind = "photo"
	case "video", "audio":
		kind = ref.Tag
	default:
		kind = guessE2EEKind(ref.Src)
	}
	mimeType := guessMime(ref.Src)
	// Voice clips are MP4 files with no picture.
	if ref.Tag == "audio" && mimeType == "video/mp4" {
		mimeType = "audio/mp4"
	}
	return Attachment{
		URI:      ref.Src,
		AbsPath:  resolveAttachmentURI(absRoot, ref.Src, htmlDir),
		Kind:     kind,
		Filename: filepath.Base(ref.Src),
		MimeType: mimeType,
		// Only images were read at first.
		Unkeyed: ref.Tag != "img",
	}
}
