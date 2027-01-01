package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

// maxBodyLinesBeforeTimestamp limits the look-ahead window when scanning
// for a timestamp line after a sender name in flat HTML message blocks.
const maxBodyLinesBeforeTimestamp = 64

// htmlTimeLayouts are the candidate layouts the HTML parser tries when
// interpreting a timestamp string. All parsed times are treated as UTC;
// Facebook HTML exports do not expose a timezone (plan D6).
var htmlTimeLayouts = []string{
	"Jan 2, 2006, 3:04 PM",
	"Jan 2, 2006 at 3:04 PM",
	"2 Jan 2006, 15:04",
	"Jan 2, 2006, 3:04:05 PM",
	"Jan 2, 2006 3:04:05 PM",
	"Jan 2, 2006 3:04:05 pm",
	"Jan 2, 2006 3:04:05PM",
	"Jan 2, 2006 3:04:05pm",
	"Jan 2, 2006 3:04 PM",
	"Jan 2, 2006 3:04 pm",
	"Jan 2, 2006 3:04PM",
	"Jan 2, 2006 3:04pm",
	"Jan 2, 2006, 3:04:05 pm",
	"Jan 2, 2006, 3:04:05PM",
	"Jan 2, 2006, 3:04:05pm",
	"Jan 2, 2006, 3:04 pm",
	"Jan 2, 2006, 3:04PM",
	"Jan 2, 2006, 3:04pm",
}

// parseHTMLTimestamp parses a stamp string with any of the known layouts,
// returning the time in UTC. Returns the zero value and false on failure.
func parseHTMLTimestamp(s string) (time.Time, bool) {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\u202f", " "), "\u00a0", " "))
	for _, layout := range htmlTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ParseHTMLThread parses a DYI HTML thread directory and returns a Thread.
func ParseHTMLThread(rootDir, threadDir string) (*Thread, error) {
	entries, err := os.ReadDir(threadDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: read html thread dir: %w", err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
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

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("fbmessenger: abs root: %w", err)
	}

	var thread Thread
	thread.Format = "html"
	thread.DirName = filepath.Base(threadDir)

	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(threadDir, name))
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
		absThreadDir, _ := filepath.Abs(threadDir)
		participants, msgs := parseHTMLDocument(doc, absRoot, absThreadDir, &thread)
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

func htmlHasClass(n *html.Node, className string) bool {
	for cls := range strings.FieldsSeq(htmlAttr(n, "class")) {
		if cls == className {
			return true
		}
	}
	return false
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

func findHTMLBody(doc *html.Node) *html.Node {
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
		return doc
	}
	return body
}

func directElementChildren(n *html.Node) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == html.ElementNode {
			out = append(out, c)
		}
	}
	return out
}

func looksLikeUnreadDate(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && len([]rune(s)) <= 64 && htmlDateLine.MatchString(s)
}

func singleLeafText(n *html.Node) (string, bool) {
	lines, _ := collectHTMLLines(n)
	if len(lines) != 1 {
		return "", false
	}
	return lines[0], true
}

// isHTMLMessageContainer reports whether n is a per-message wrapper element
// whose first child holds the sender header and whose last child holds a
// parsed timestamp or unread date line, without wrapping nested message blocks.
func isHTMLMessageContainer(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.Data {
	case "div", "section", "article":
	default:
		return false
	}
	children := directElementChildren(n)
	if len(children) < 2 {
		return false
	}
	firstText, ok := singleLeafText(children[0])
	if !ok || firstText == "" || strings.HasPrefix(firstText, "Participants:") {
		return false
	}
	if _, isTS := parseHTMLTimestamp(firstText); isTS {
		return false
	}
	lastText, ok := singleLeafText(children[len(children)-1])
	if !ok || lastText == "" {
		return false
	}
	_, parsedTS := parseHTMLTimestamp(lastText)
	if !parsedTS && !looksLikeUnreadDate(lastText) {
		return false
	}
	for _, child := range children {
		if containsMessageContainer(child) {
			return false
		}
	}
	return true
}

func containsMessageContainer(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if isHTMLMessageContainer(c) || containsMessageContainer(c) {
			return true
		}
	}
	return false
}

func findHTMLParticipantsHeader(body *html.Node) string {
	var found string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if found != "" {
			return
		}
		if n.Type == html.ElementNode && isLeafBlock(n) {
			text := collapseWhitespace(textContent(n))
			if after, ok := strings.CutPrefix(text, "Participants:"); ok {
				found = strings.TrimSpace(after)
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	return found
}

// parseHTMLParticipants splits a "Participants: ..." list on commas and also
// handles English "and" before the last participant (for example
// "Ann Lee and Mira Example", "A, B and C", or "A, B, and C"). Observed
// candidateSenders keep names containing "and" intact when they match a sender.
func parseHTMLParticipants(rest string, candidateSenders map[string]bool) ([]Participant, map[string]bool) {
	var rawParts []string
	for part := range strings.SplitSeq(rest, ",") {
		name := strings.TrimSpace(part)
		if name != "" {
			rawParts = append(rawParts, name)
		}
	}
	var names []string
	for i, part := range rawParts {
		if i < len(rawParts)-1 {
			names = append(names, part)
			continue
		}
		// Oxford comma: "A, B, and C" -> part is "and C".
		if after, ok := strings.CutPrefix(part, "and "); ok && len(rawParts) > 1 {
			if trimmed := strings.TrimSpace(after); trimmed != "" && !candidateSenders[part] {
				names = append(names, trimmed)
				continue
			}
		}
		// Two-person or non-Oxford list: "Ann Lee and Mira Example" or "A, B and C".
		if strings.Contains(part, " and ") && !candidateSenders[part] {
			left, right, ok := splitParticipantAnd(part, candidateSenders)
			if ok {
				names = append(names, left, right)
				continue
			}
		}
		names = append(names, part)
	}
	participants := make([]Participant, 0, len(names))
	participantNames := make(map[string]bool, len(names))
	for _, name := range names {
		if !participantNames[name] {
			participantNames[name] = true
			participants = append(participants, Participant{Name: name})
		}
	}
	return participants, participantNames
}

func splitParticipantAnd(part string, candidateSenders map[string]bool) (string, string, bool) {
	const sep = " and "
	var positions []int
	search := 0
	for {
		idx := strings.Index(part[search:], sep)
		if idx < 0 {
			break
		}
		positions = append(positions, search+idx)
		search += idx + len(sep)
	}
	if len(positions) == 0 {
		return "", "", false
	}
	// Prefer a split where either side matches an observed sender on the page,
	// scanning from the last " and " backward.
	bestLeft, bestRight := "", ""
	bestScore := -1
	for i := len(positions) - 1; i >= 0; i-- {
		pos := positions[i]
		left := strings.TrimSpace(part[:pos])
		right := strings.TrimSpace(part[pos+len(sep):])
		if left == "" || right == "" {
			continue
		}
		score := 0
		if candidateSenders[left] {
			score++
		}
		if candidateSenders[right] {
			score++
		}
		if score > bestScore {
			bestScore = score
			bestLeft, bestRight = left, right
		}
	}
	if bestLeft == "" || bestRight == "" {
		return "", "", false
	}
	return bestLeft, bestRight, true
}

func parseHTMLDocument(doc *html.Node, absRoot, htmlDir string, thread *Thread) ([]Participant, []Message) {
	body := findHTMLBody(doc)

	// Tier 1: detect structured per-message DOM containers.
	var blocks []*html.Node
	var walkBlocks func(n *html.Node)
	walkBlocks = func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		if isHTMLMessageContainer(n) {
			blocks = append(blocks, n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkBlocks(c)
		}
	}
	walkBlocks(body)

	if len(blocks) > 0 {
		candidateSenders := make(map[string]bool, len(blocks))
		for _, blk := range blocks {
			children := directElementChildren(blk)
			if sender, ok := singleLeafText(children[0]); ok && sender != "" {
				candidateSenders[sender] = true
			}
		}
		participants, participantNames := parseHTMLParticipants(findHTMLParticipantsHeader(body), candidateSenders)
		msgs := parseHTMLMessageBlocks(blocks, participantNames, absRoot, htmlDir, thread)
		return participants, msgs
	}

	// Tier 2: fall back to flat line scanning for ungrouped HTML fixtures.
	lines, media := collectHTMLLines(doc)
	return parseHTMLLines(lines, media, absRoot, htmlDir, thread)
}

func parseHTMLMessageBlocks(blocks []*html.Node, participantNames map[string]bool, absRoot, htmlDir string, thread *Thread) []Message {
	var messages []Message
	for _, blk := range blocks {
		children := directElementChildren(blk)
		sender, _ := singleLeafText(children[0])
		tsText, _ := singleLeafText(children[len(children)-1])
		ts, ok := parseHTMLTimestamp(tsText)
		if !ok {
			if len(participantNames) == 0 || participantNames[sender] {
				if thread.UnreadDates == 0 {
					thread.UnreadDateExample = tsText
				}
				thread.UnreadDates++
			}
			continue
		}
		if len(participantNames) > 0 && !participantNames[sender] {
			thread.UnknownSenderMessages++
			continue
		}
		var bodyLines []string
		var rawReactionLines []string
		var reactions []Reaction
		var blockMedia []htmlMediaRef
		for _, mid := range children[1 : len(children)-1] {
			collectBlockBody(mid, participantNames, &bodyLines, &rawReactionLines, &reactions, &blockMedia)
		}
		body := strings.Join(bodyLines, "\n")
		msg := Message{
			SenderName: sender,
			SentAt:     ts,
			Body:       body,
			Reactions:  reactions,
		}
		attachHTMLBlockMedia(&msg, blockMedia, absRoot, htmlDir)
		msg.IdentityBody = msg.Body
		if len(rawReactionLines) > 0 {
			legacyLines := append(append([]string(nil), bodyLines...), rawReactionLines...)
			legacyBody := strings.Join(legacyLines, "\n")
			if legacyBody != msg.IdentityBody {
				msg.LegacyIdentityBodies = append(msg.LegacyIdentityBodies, legacyBody)
			}
		}
		if msg.Body == "" && len(msg.Attachments) > 0 {
			msg.Body = "[" + msg.Attachments[0].Kind + "]"
		}
		messages = append(messages, msg)
	}
	return messages
}

func isReactionListNode(n *html.Node, participantNames map[string]bool) bool {
	if n.Type != html.ElementNode || n.Data != "ul" {
		return false
	}
	if htmlHasClass(n, "_a6-q") {
		return true
	}
	// Structural fallback when CSS classes are obfuscated/changed: every <li>
	// child must parse as an emoji+actor reaction.
	items := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if c.Data != "li" {
			return false
		}
		text := collapseWhitespace(textContent(c))
		if text == "" {
			continue
		}
		if _, ok := parseHTMLReactionItem(text, participantNames); !ok {
			return false
		}
		items++
	}
	return items > 0
}

func parseHTMLReactionItem(text string, participantNames map[string]bool) (Reaction, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Reaction{}, false
	}
	// Prefer exact match against a known participant name at the end of the item.
	bestActor := ""
	for name := range participantNames {
		if len(name) > len(bestActor) && strings.HasSuffix(text, name) {
			prefix := strings.TrimSpace(strings.TrimSuffix(text, name))
			if prefix != "" && isReactionPrefix(prefix) {
				bestActor = name
			}
		}
	}
	if bestActor != "" {
		emoji := strings.TrimSpace(strings.TrimSuffix(text, bestActor))
		return Reaction{Actor: bestActor, Reaction: emoji}, true
	}
	// Fallback for reactors not listed in Participants: leading non-letter/digit
	// emoji cluster followed by the actor's display name.
	splitAt := 0
	for idx, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			splitAt = idx
			break
		}
	}
	if splitAt <= 0 {
		return Reaction{}, false
	}
	emoji := strings.TrimSpace(text[:splitAt])
	actor := strings.TrimSpace(text[splitAt:])
	if emoji == "" || actor == "" || !isReactionPrefix(emoji) {
		return Reaction{}, false
	}
	return Reaction{Actor: actor, Reaction: emoji}, true
}

func isReactionPrefix(s string) bool {
	hasSymbol := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
		if !unicode.IsSpace(r) {
			hasSymbol = true
		}
	}
	return hasSymbol
}

func collectBlockBody(
	n *html.Node,
	participantNames map[string]bool,
	bodyLines *[]string,
	rawReactionLines *[]string,
	reactions *[]Reaction,
	media *[]htmlMediaRef,
) {
	if n.Type != html.ElementNode {
		return
	}
	if isReactionListNode(n, participantNames) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || c.Data != "li" {
				continue
			}
			text := collapseWhitespace(textContent(c))
			if text == "" {
				continue
			}
			if r, ok := parseHTMLReactionItem(text, participantNames); ok {
				*rawReactionLines = append(*rawReactionLines, text)
				*reactions = append(*reactions, r)
			}
		}
		return
	}
	record := func(el *html.Node) {
		if el.Type != html.ElementNode {
			return
		}
		if src := htmlMediaSrc(el); src != "" {
			*media = append(*media, htmlMediaRef{Tag: el.Data, Src: src})
		}
	}
	var collectMedia func(el *html.Node)
	collectMedia = func(el *html.Node) {
		record(el)
		for c := el.FirstChild; c != nil; c = c.NextSibling {
			collectMedia(c)
		}
	}
	if isLeafBlock(n) {
		collectMedia(n)
		if text := collapseWhitespace(textContent(n)); text != "" {
			*bodyLines = append(*bodyLines, text)
		}
		return
	}
	record(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		collectBlockBody(c, participantNames, bodyLines, rawReactionLines, reactions, media)
	}
}

func attachHTMLBlockMedia(msg *Message, blockMedia []htmlMediaRef, absRoot, htmlDir string) {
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
	if hasImage && msg.Body == "" {
		msg.Body = "[photo]"
	}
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
	body := findHTMLBody(doc)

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
			remaining = lines[i+1:]
			remainingStart = i + 1
			candidateSenders := map[string]bool{}
			for j, line := range remaining {
				if _, isTS := parseHTMLTimestamp(line); isTS && j > 0 {
					// Record lines immediately starting each timestamped window
					// so participant names containing "and" can be recognized.
					candidateSenders[remaining[0]] = true
					if j+1 < len(remaining) {
						candidateSenders[remaining[j+1]] = true
					}
				}
			}
			participants, participantNames = parseHTMLParticipants(strings.TrimSpace(after), candidateSenders)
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
			if _, isTS := parseHTMLTimestamp(sender); isTS {
				thread.UnknownSenderMessages++
			}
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
		attachHTMLBlockMedia(&msg, blockMedia, absRoot, htmlDir)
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
