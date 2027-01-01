package fbmessenger

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	absThreadDir, _ := filepath.Abs(threadDir)

	type parsedPage struct {
		body  *html.Node
		lines []string
		media []htmlMediaRef
	}
	pages := make([]parsedPage, 0, len(files))
	participantsHeader := ""
	candidateSenders := make(map[string]bool)

	// Pass 1: parse all pages and collect sender evidence across the entire
	// thread before splitting "Participants: ..." on "and" so page order never
	// splits a participant name containing "and".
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
		body := findHTMLBody(doc)
		if participantsHeader == "" {
			participantsHeader = findHTMLParticipantsHeader(body)
		}
		blocks := findHTMLMessageBlocks(body)
		if len(blocks) > 0 {
			for _, blk := range blocks {
				children := directElementChildren(blk)
				if sender, ok := singleLeafText(children[0]); ok && sender != "" {
					candidateSenders[sender] = true
				}
			}
			pages = append(pages, parsedPage{body: body})
		} else {
			lines, media := collectHTMLLines(doc)
			collectFlatCandidateSenders(lines, candidateSenders)
			pages = append(pages, parsedPage{body: body, lines: lines, media: media})
		}
	}

	participants, participantNames := parseHTMLParticipants(participantsHeader, candidateSenders)
	thread.Participants = participants

	// Pass 2: parse messages from every page using the thread-wide participants.
	for _, pg := range pages {
		var msgs []Message
		if blocks := findHTMLMessageBlocks(pg.body); len(blocks) > 0 {
			msgs = parseHTMLMessageBlocks(blocks, participantNames, absRoot, absThreadDir, &thread)
		} else {
			msgs = parseHTMLLinesWithParticipants(pg.lines, pg.media, participantNames, absRoot, absThreadDir, &thread)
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

func isTimestampLeafText(s string) bool {
	if s == "" {
		return false
	}
	if _, ok := parseHTMLTimestamp(s); ok {
		return true
	}
	return looksLikeUnreadDate(s)
}

func isReactionElement(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	return n.Data == "ul" || n.Data == "ol" || htmlHasClass(n, "_a6-q")
}

func hasExplicitMessageBoundary(n *html.Node, children []*html.Node) bool {
	if htmlHasClass(n, "pam") || htmlHasClass(n, "_a6-g") || htmlHasClass(n, "_2lej") {
		return true
	}
	first := children[0]
	last := children[len(children)-1]
	explicitHeader := first.Data == "h2" || first.Data == "h3" || first.Data == "header" ||
		htmlHasClass(first, "_2pio") || htmlHasClass(first, "_a6-h")
	explicitFooter := last.Data == "footer" || htmlHasClass(last, "_2lem") || htmlHasClass(last, "_a6-o")
	return explicitHeader && explicitFooter
}

func containsReactionOrMedia(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	if isReactionElement(n) || htmlMediaSrc(n) != "" {
		return true
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if containsReactionOrMedia(c) {
			return true
		}
	}
	return false
}

func isStandaloneTimestampNode(n *html.Node) bool {
	if containsReactionOrMedia(n) {
		return false
	}
	text, ok := singleLeafText(n)
	return ok && isTimestampLeafText(text)
}

func isSymbolOnly(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// isHTMLMessageContainer reports whether n is a per-message wrapper element
// whose first child holds the sender header and whose last child holds a
// parsed timestamp or unread date line, without wrapping multiple messages
// or nested message blocks.
func isHTMLMessageContainer(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	switch n.Data {
	case "div", "section", "article":
	default:
		return false
	}
	if htmlHasClass(n, "_2let") || htmlHasClass(n, "_a6-q") {
		return false
	}
	children := directElementChildren(n)
	if len(children) < 2 {
		return false
	}
	firstText, ok := singleLeafText(children[0])
	if !ok || firstText == "" || strings.HasPrefix(firstText, "Participants:") || isSymbolOnly(firstText) {
		return false
	}
	if isTimestampLeafText(firstText) {
		return false
	}
	lastText, ok := singleLeafText(children[len(children)-1])
	if !ok || !isTimestampLeafText(lastText) {
		return false
	}
	// Reject flat wrappers that place multiple ungrouped messages (each ending
	// in its own standalone timestamp leaf) inside one parent element.
	for _, mid := range children[1 : len(children)-1] {
		if isStandaloneTimestampNode(mid) {
			return false
		}
	}
	if hasExplicitMessageBoundary(n, children) {
		return true
	}
	for _, child := range children {
		if isReactionElement(child) {
			continue
		}
		if containsMessageContainer(child) {
			return false
		}
	}
	return true
}

func containsMessageContainer(n *html.Node) bool {
	if n.Type != html.ElementNode || isReactionElement(n) {
		return false
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || isReactionElement(c) {
			continue
		}
		if isHTMLMessageContainer(c) || containsMessageContainer(c) {
			return true
		}
	}
	return false
}

func findHTMLMessageBlocks(body *html.Node) []*html.Node {
	var blocks []*html.Node
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if n.Type != html.ElementNode || isReactionElement(n) {
			return
		}
		if isHTMLMessageContainer(n) {
			blocks = append(blocks, n)
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	return blocks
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
	for _, pos := range slices.Backward(positions) {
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

func collectFlatCandidateSenders(lines []string, candidateSenders map[string]bool) {
	remaining := lines
	for i, ln := range lines {
		if strings.HasPrefix(ln, "Participants:") {
			remaining = lines[i+1:]
			break
		}
	}
	for j, line := range remaining {
		if _, isTS := parseHTMLTimestamp(line); isTS && j > 0 {
			candidateSenders[remaining[0]] = true
			if j+1 < len(remaining) {
				candidateSenders[remaining[j+1]] = true
			}
		}
	}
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
		addLegacy := func(cand LegacyIdentity) {
			if cand.Body == msg.IdentityBody && !cand.RequireSender {
				return
			}
			if slices.Contains(msg.LegacyIdentities, cand) {
				return
			}
			msg.LegacyIdentities = append(msg.LegacyIdentities, cand)
		}
		if len(rawReactionLines) > 0 {
			legacyLines := append(append([]string(nil), bodyLines...), rawReactionLines...)
			addLegacy(LegacyIdentity{
				Body:       strings.Join(legacyLines, "\n"),
				SenderName: sender,
			})
			// Pre-fix flat scanning stopped at the first nested timestamp inside
			// a reaction list and used that reaction timestamp as sent_at.
			for idx, rline := range rawReactionLines {
				if rts, ok := parseHTMLTimestamp(rline); ok {
					prefixLines := append(append([]string(nil), bodyLines...), rawReactionLines[:idx]...)
					legacyBody := strings.Join(prefixLines, "\n")
					if legacyBody == "" && len(msg.Attachments) > 0 && msg.Attachments[0].Kind == "photo" {
						legacyBody = "[photo]"
					}
					addLegacy(LegacyIdentity{
						Body:         legacyBody,
						SenderName:   sender,
						LegacySentAt: rts,
					})
					break
				}
			}
		}
		// Recognize messages that pre-fix flat line scanning mis-split on a
		// body line matching a participant name (for example a greeting line
		// "Alex" followed by "I approve the order" in a message from Robin).
		lastParticipantLine := -1
		for idx, ln := range bodyLines {
			if participantNames[ln] {
				lastParticipantLine = idx
			}
		}
		if lastParticipantLine >= 0 {
			truncSender := bodyLines[lastParticipantLine]
			truncLines := bodyLines[lastParticipantLine+1:]
			addLegacy(LegacyIdentity{
				Body:          strings.Join(truncLines, "\n"),
				SenderName:    truncSender,
				RequireSender: true,
			})
			if len(rawReactionLines) > 0 {
				truncWithReactions := append(append([]string(nil), truncLines...), rawReactionLines...)
				addLegacy(LegacyIdentity{
					Body:          strings.Join(truncWithReactions, "\n"),
					SenderName:    truncSender,
					RequireSender: true,
				})
			}
		}
		if msg.Body == "" && len(msg.Attachments) > 0 {
			msg.Body = "[" + msg.Attachments[0].Kind + "]"
		}
		messages = append(messages, msg)
	}
	return messages
}

// collectReactionItemText returns the emoji + actor text of a reaction <li>,
// omitting nested timestamp elements and trailing reaction timestamps.
func collectReactionItemText(li *html.Node) string {
	var parts []string
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			if t := collapseWhitespace(n.Data); t != "" {
				parts = append(parts, t)
			}
		case html.ElementNode:
			if leaf, ok := singleLeafText(n); ok && isTimestampLeafText(leaf) {
				return
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		case html.ErrorNode, html.DocumentNode, html.CommentNode, html.DoctypeNode, html.RawNode:
		}
	}
	for c := li.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
	return stripReactionTimestamp(strings.TrimSpace(strings.Join(parts, " ")))
}

func stripReactionTimestamp(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Strip trailing parenthesized timestamp, e.g. "❤Mira Example (Jun 10, 2025, 1:05 PM)".
	if strings.HasSuffix(s, ")") {
		if open := strings.LastIndexByte(s, '('); open > 0 {
			inner := strings.TrimSpace(s[open+1 : len(s)-1])
			if isTimestampLeafText(inner) {
				s = strings.TrimSpace(s[:open])
			}
		}
	}
	// Strip newline-separated timestamp lines.
	if strings.Contains(s, "\n") {
		var kept []string
		for line := range strings.SplitSeq(s, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || isTimestampLeafText(line) {
				continue
			}
			kept = append(kept, line)
		}
		s = strings.TrimSpace(strings.Join(kept, " "))
	}
	// Strip trailing space-separated timestamp suffix, e.g. "❤Mira Example Jun 10, 2025 10:15:03 pm".
	for i := range len(s) {
		if s[i] == ' ' {
			suffix := strings.TrimSpace(s[i+1:])
			if _, ok := parseHTMLTimestamp(suffix); ok {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return s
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
		text := collectReactionItemText(c)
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

func parseHTMLKnownParticipantReaction(text string, participantNames map[string]bool) (Reaction, bool) {
	text = stripReactionTimestamp(text)
	if text == "" || len(participantNames) == 0 {
		return Reaction{}, false
	}
	bestActor := ""
	for name := range participantNames {
		if len(name) > len(bestActor) && strings.HasSuffix(text, name) {
			prefix := strings.TrimSpace(strings.TrimSuffix(text, name))
			if prefix != "" && isReactionPrefix(prefix) {
				bestActor = name
			}
		}
	}
	if bestActor == "" {
		return Reaction{}, false
	}
	emoji := strings.TrimSpace(strings.TrimSuffix(text, bestActor))
	return Reaction{Actor: bestActor, Reaction: emoji}, true
}

func parseHTMLReactionItem(text string, participantNames map[string]bool) (Reaction, bool) {
	if r, ok := parseHTMLKnownParticipantReaction(text, participantNames); ok {
		return r, true
	}
	text = stripReactionTimestamp(text)
	if text == "" {
		return Reaction{}, false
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
		rawLines, _ := collectHTMLLines(n)
		*rawReactionLines = append(*rawReactionLines, rawLines...)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || c.Data != "li" {
				continue
			}
			text := collectReactionItemText(c)
			if text == "" {
				continue
			}
			if r, ok := parseHTMLReactionItem(text, participantNames); ok {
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
func parseHTMLLines(lines []string, media []htmlMediaRef, absRoot, htmlDir string, thread *Thread) []Message {
	participantNames := make(map[string]bool)
	for _, ln := range lines {
		if after, ok := strings.CutPrefix(ln, "Participants:"); ok {
			candidateSenders := map[string]bool{}
			collectFlatCandidateSenders(lines, candidateSenders)
			_, participantNames = parseHTMLParticipants(strings.TrimSpace(after), candidateSenders)
			break
		}
	}
	return parseHTMLLinesWithParticipants(lines, media, participantNames, absRoot, htmlDir, thread)
}

func parseHTMLLinesWithParticipants(lines []string, media []htmlMediaRef, participantNames map[string]bool, absRoot, htmlDir string, thread *Thread) []Message {
	// remainingStart is the offset into lines where message blocks begin
	// (after the Participants: header). Media LineIdx values are relative
	// to the original lines slice, so we track this offset.
	remainingStart := 0
	remaining := lines
	for i, ln := range lines {
		if strings.HasPrefix(ln, "Participants:") {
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
		rawBodyLines := remaining[i+1 : end]
		bodyEnd := len(rawBodyLines)
		var flatReactions []Reaction
		for bodyEnd > 0 {
			if r, ok := parseHTMLKnownParticipantReaction(rawBodyLines[bodyEnd-1], participantNames); ok {
				flatReactions = append(flatReactions, r)
				bodyEnd--
				continue
			}
			break
		}
		slices.Reverse(flatReactions)
		bodyLines := rawBodyLines[:bodyEnd]
		body := strings.Join(bodyLines, "\n")
		ts, _ := parseHTMLTimestamp(remaining[end])

		msg := Message{
			SenderName: sender,
			SentAt:     ts,
			Body:       body,
			Reactions:  flatReactions,
		}

		// Attach files whose DOM position falls within this message
		// block's line range [sender line .. timestamp line].
		blockMedia := mediaInRange(remainingStart+i, remainingStart+end+1)
		attachHTMLBlockMedia(&msg, blockMedia, absRoot, htmlDir)
		msg.IdentityBody = msg.Body
		if len(flatReactions) > 0 {
			legacyBody := strings.Join(rawBodyLines, "\n")
			if legacyBody != msg.IdentityBody {
				msg.LegacyIdentities = append(msg.LegacyIdentities, LegacyIdentity{
					Body:       legacyBody,
					SenderName: sender,
				})
			}
		}
		// Named after IdentityBody is set, so messages archived before these
		// files were read update in place.
		if msg.Body == "" && len(msg.Attachments) > 0 {
			msg.Body = "[" + msg.Attachments[0].Kind + "]"
		}

		messages = append(messages, msg)
		i = end + 1
	}
	return messages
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
