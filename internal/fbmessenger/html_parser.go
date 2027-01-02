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
	thread.Format = formatHTML
	thread.DirName = filepath.Base(threadDir)
	absThreadDir, _ := filepath.Abs(threadDir)

	type parsedPage struct {
		structured bool
		doc        *html.Node
		body       *html.Node
		blocks     []*html.Node
		lines      []string
		media      []htmlMediaRef
	}
	pages := make([]parsedPage, 0, len(files))
	var participantsHeaders []string
	candidateSenders := make(map[string]bool)

	// Pass 1: parse all pages and collect sender evidence across the whole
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
		if h := findHTMLParticipantsHeader(body); h != "" {
			participantsHeaders = append(participantsHeaders, h)
		}
		if blocks, ok := extractStructuredPageBlocks(body); ok {
			for _, blk := range blocks {
				children := directElementChildren(blk)
				if sender, ok := singleLeafText(children[0]); ok && sender != "" {
					candidateSenders[sender] = true
				}
			}
			pages = append(pages, parsedPage{structured: true, doc: doc, body: body, blocks: blocks})
		} else {
			lines, media := collectHTMLLines(doc)
			collectFlatCandidateSenders(lines, candidateSenders)
			pages = append(pages, parsedPage{lines: lines, media: media})
		}
	}

	participantNames := make(map[string]bool)
	var participants []Participant
	for _, h := range participantsHeaders {
		ps, _ := parseHTMLParticipants(h, candidateSenders)
		for _, p := range ps {
			if !participantNames[p.Name] {
				participantNames[p.Name] = true
				participants = append(participants, p)
			}
		}
	}
	thread.Participants = participants

	// Pass 2: parse messages from each page using thread-wide participants.
	for _, pg := range pages {
		var msgs []Message
		if pg.structured && !shouldFallbackUnclassedPage(pg.body, pg.blocks, participantNames) {
			msgs = parseHTMLMessageBlocks(pg.blocks, participantNames, absRoot, absThreadDir, &thread)
		} else {
			lines, media := pg.lines, pg.media
			if pg.structured {
				lines, media = collectHTMLLines(pg.doc)
			}
			msgs = parseHTMLLinesWithParticipants(lines, media, participantNames, absRoot, absThreadDir, &thread)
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
	explicitFooter := last.Data == "footer" || htmlHasClass(last, "_2lem") || htmlHasClass(last, "_a6-o") || htmlHasClass(last, "_a72d")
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

func containsNonReactionTimestamp(n *html.Node) bool {
	if n.Type != html.ElementNode || isReactionElement(n) {
		return false
	}
	if isLeafBlock(n) {
		text := collapseWhitespace(textContent(n))
		return isTimestampLeafText(text)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if containsNonReactionTimestamp(c) {
			return true
		}
	}
	return false
}

func containsNestedMessageContainer(n *html.Node) bool {
	if n.Type != html.ElementNode || isReactionElement(n) {
		return false
	}
	if isHTMLMessageContainer(n) {
		return true
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if containsNestedMessageContainer(c) {
			return true
		}
	}
	return false
}

func countNestedMessageContainers(n *html.Node) (total int, explicit bool) {
	if n.Type != html.ElementNode || isReactionElement(n) {
		return 0, false
	}
	if isHTMLMessageContainer(n) {
		children := directElementChildren(n)
		return 1, hasExplicitMessageBoundary(n, children)
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		subTotal, subExplicit := countNestedMessageContainers(c)
		total += subTotal
		explicit = explicit || subExplicit
	}
	return total, explicit
}

// isHTMLMessageContainer reports whether n is a per-message wrapper element
// whose first child holds the sender header and whose last child holds a
// timestamp footer.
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
	first := children[0]
	last := children[len(children)-1]
	if containsReactionOrMedia(first) || containsReactionOrMedia(last) {
		return false
	}
	sender, ok := singleLeafText(first)
	if !ok || sender == "" || strings.HasPrefix(sender, "Participants:") || isTimestampLeafText(sender) {
		return false
	}
	tsText, ok := singleLeafText(last)
	if !ok || !isTimestampLeafText(tsText) {
		return false
	}
	// Explicit Meta message wrappers and header/footer boundaries are trusted
	// directly so emoji-only senders, date-only bodies, and body paragraphs
	// resembling "<name>\n<date>" are never dropped, while still rejecting
	// wrappers that contain explicit or multiple nested messages.
	if hasExplicitMessageBoundary(n, children) {
		if len(children) > 3 {
			for _, mid := range children[1 : len(children)-1] {
				if isStandaloneTimestampNode(mid) || containsNonReactionTimestamp(mid) {
					return false
				}
			}
		}
		nested := 0
		for _, child := range children {
			subTotal, subExplicit := countNestedMessageContainers(child)
			if subExplicit {
				return false
			}
			nested += subTotal
			if nested > 1 {
				return false
			}
		}
		return true
	}
	if slices.ContainsFunc(children, containsNestedMessageContainer) {
		return false
	}
	// For unclassed wrapper divs, avoid misreading a symbol-only reaction row
	// or a wrapper containing multiple timestamped messages as one message.
	if isSymbolOnly(sender) {
		return false
	}
	for _, mid := range children[1 : len(children)-1] {
		if isStandaloneTimestampNode(mid) || containsNonReactionTimestamp(mid) {
			return false
		}
	}
	return true
}

// shouldFallbackUnclassedPage reports whether an unclassed structured match
// stranded a known participant outside the matched blocks (for example when
// body text and its timestamp were nested together beneath a separate sender
// element), in which case flat line scanning recovers the original layout.
func shouldFallbackUnclassedPage(body *html.Node, blocks []*html.Node, participantNames map[string]bool) bool {
	if len(participantNames) == 0 || len(blocks) == 0 {
		return false
	}
	matched := make(map[*html.Node]bool, len(blocks))
	hasUnclassed := false
	hasUnknownUnclassed := false
	for _, blk := range blocks {
		matched[blk] = true
		children := directElementChildren(blk)
		if hasExplicitMessageBoundary(blk, children) {
			continue
		}
		hasUnclassed = true
		if sender, ok := singleLeafText(children[0]); ok && !participantNames[sender] {
			hasUnknownUnclassed = true
		}
		for sib := blk.PrevSibling; sib != nil; sib = sib.PrevSibling {
			if sib.Type != html.ElementNode || matched[sib] {
				continue
			}
			if text, ok := singleLeafText(sib); ok && participantNames[text] {
				return true
			}
		}
	}
	if !hasUnclassed || !hasUnknownUnclassed {
		return false
	}
	found := false
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if found || n.Type != html.ElementNode || matched[n] {
			return
		}
		switch n.Data {
		case "title", "script", "style", "h1":
			return
		}
		if isLeafBlock(n) {
			text := collapseWhitespace(textContent(n))
			if participantNames[text] {
				found = true
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(body)
	return found
}

// extractStructuredPageBlocks finds structured per-message blocks on a page
// and verifies that no unrecognized timestamped message sits outside them.
// Whenever a page is not fully recognized, it returns (nil, false) so the
// caller falls back to the flat line scanner without dropping messages.
func extractStructuredPageBlocks(body *html.Node) ([]*html.Node, bool) {
	var blocks []*html.Node
	matched := make(map[*html.Node]bool)
	var collect func(n *html.Node)
	collect = func(n *html.Node) {
		if n.Type != html.ElementNode || isReactionElement(n) {
			return
		}
		if isHTMLMessageContainer(n) {
			blocks = append(blocks, n)
			matched[n] = true
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			collect(c)
		}
	}
	collect(body)
	if len(blocks) == 0 {
		return nil, false
	}

	unmatchedTimestamp := false
	var checkUnmatched func(n *html.Node)
	checkUnmatched = func(n *html.Node) {
		if unmatchedTimestamp || n.Type != html.ElementNode || matched[n] {
			return
		}
		switch n.Data {
		case "title", "script", "style", "h1":
			return
		}
		if isLeafBlock(n) {
			text := collapseWhitespace(textContent(n))
			if text == "" || strings.HasPrefix(text, "Participants:") || strings.HasPrefix(strings.ToLower(text), "generated by ") {
				return
			}
			if isTimestampLeafText(text) {
				unmatchedTimestamp = true
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			checkUnmatched(c)
		}
	}
	checkUnmatched(body)
	if unmatchedTimestamp {
		return nil, false
	}
	return blocks, true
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
		// Inside a comma-separated list ("Alice, Ben and Jerry"), split on " and "
		// only when observed sender evidence matches at least one half so a single
		// contact whose display name contains " and " stays intact.
		if strings.Contains(part, " and ") && !candidateSenders[part] {
			left, right, ok := splitParticipantAnd(part, candidateSenders, len(rawParts) > 1)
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

func splitParticipantAnd(part string, candidateSenders map[string]bool, requireEvidence bool) (string, string, bool) {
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
	if requireEvidence && bestScore == 0 {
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
			if len(participantNames) > 0 && !participantNames[sender] {
				thread.UnknownSenderMessages++
				continue
			}
			if thread.UnreadDates == 0 {
				thread.UnreadDateExample = tsText
			}
			thread.UnreadDates++
			continue
		}
		if len(participantNames) > 0 && !participantNames[sender] {
			thread.UnknownSenderMessages++
			continue
		}
		var bodyLines []string
		var legacyBodyLines []string
		var reactions []Reaction
		var blockMedia []htmlMediaRef
		for _, mid := range children[1 : len(children)-1] {
			collectBlockBody(mid, participantNames, &bodyLines, &legacyBodyLines, &reactions, &blockMedia)
		}
		body := strings.Join(bodyLines, "\n")
		legacyBody := strings.Join(legacyBodyLines, "\n")
		msg := Message{
			SenderName: sender,
			SentAt:     ts,
			Body:       body,
			Reactions:  reactions,
		}
		attachHTMLBlockMedia(&msg, blockMedia, absRoot, htmlDir)
		msg.IdentityBody = msg.Body
		if legacyBody != body {
			msg.LegacyIdentityBody = legacyBody
		}
		if msg.Body == "" && len(msg.Attachments) > 0 {
			msg.Body = "[" + msg.Attachments[0].Kind + "]"
		}
		messages = append(messages, msg)
	}
	return messages
}

// collectReactionItem returns the emoji + actor text of a reaction <li> along
// with any parsed timestamp found in nested elements or trailing text.
func collectReactionItem(li *html.Node) (string, time.Time) {
	var parts []string
	var createdAt time.Time
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		switch n.Type {
		case html.TextNode:
			if t := collapseWhitespace(n.Data); t != "" {
				parts = append(parts, t)
			}
		case html.ElementNode:
			if leaf, ok := singleLeafText(n); ok {
				if ts, isTS := parseHTMLTimestamp(leaf); isTS {
					if createdAt.IsZero() {
						createdAt = ts
					}
					return
				}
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
	cleaned, ts := extractReactionTimestamp(strings.TrimSpace(strings.Join(parts, " ")))
	if createdAt.IsZero() && !ts.IsZero() {
		createdAt = ts
	}
	return cleaned, createdAt
}

func extractReactionTimestamp(s string) (string, time.Time) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", time.Time{}
	}
	var createdAt time.Time
	// Strip trailing parenthesized timestamp, e.g. "❤Mira Example (Jun 10, 2025, 1:05 PM)".
	if strings.HasSuffix(s, ")") {
		if open := strings.LastIndexByte(s, '('); open > 0 {
			inner := strings.TrimSpace(s[open+1 : len(s)-1])
			if ts, ok := parseHTMLTimestamp(inner); ok {
				createdAt = ts
				s = strings.TrimSpace(s[:open])
			} else if isTimestampLeafText(inner) {
				s = strings.TrimSpace(s[:open])
			}
		}
	}
	// Strip newline-separated timestamp lines.
	if strings.Contains(s, "\n") {
		var kept []string
		for line := range strings.SplitSeq(s, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if ts, ok := parseHTMLTimestamp(line); ok {
				if createdAt.IsZero() {
					createdAt = ts
				}
				continue
			}
			if isTimestampLeafText(line) {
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
			if ts, ok := parseHTMLTimestamp(suffix); ok {
				if createdAt.IsZero() {
					createdAt = ts
				}
				return strings.TrimSpace(s[:i]), createdAt
			}
		}
	}
	return s, createdAt
}

func isReactionListNode(n *html.Node, participantNames map[string]bool) bool {
	if n.Type != html.ElementNode || n.Data != "ul" {
		return false
	}
	if htmlHasClass(n, "_a6-q") {
		return true
	}
	// Structural fallback when CSS classes change: every <li> child must parse
	// as an emoji+known-participant reaction so ordinary symbol checklists
	// (such as "✅ Buy milk") stay body text.
	items := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode {
			continue
		}
		if c.Data != "li" {
			return false
		}
		text, _ := collectReactionItem(c)
		if text == "" {
			continue
		}
		if _, ok := parseHTMLKnownParticipantReaction(text, participantNames); !ok {
			return false
		}
		items++
	}
	return items > 0
}

func parseHTMLKnownParticipantReaction(text string, participantNames map[string]bool) (Reaction, bool) {
	text, createdAt := extractReactionTimestamp(text)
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
	return Reaction{Actor: bestActor, Reaction: emoji, CreatedAt: createdAt}, true
}

func parseHTMLReactionItem(text string, participantNames map[string]bool) (Reaction, bool) {
	if r, ok := parseHTMLKnownParticipantReaction(text, participantNames); ok {
		return r, true
	}
	text, createdAt := extractReactionTimestamp(text)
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
	return Reaction{Actor: actor, Reaction: emoji, CreatedAt: createdAt}, true
}

func isReactionPrefix(s string) bool {
	hasNonASCIISymbol := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
		if r > 0x7F && unicode.IsSymbol(r) {
			hasNonASCIISymbol = true
		}
	}
	return hasNonASCIISymbol
}

func appendLeafTexts(n *html.Node, dst *[]string) {
	if n.Type != html.ElementNode {
		return
	}
	if isLeafBlock(n) {
		if text := collapseWhitespace(textContent(n)); text != "" {
			*dst = append(*dst, text)
		}
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		appendLeafTexts(c, dst)
	}
}

func collectBlockBody(
	n *html.Node,
	participantNames map[string]bool,
	bodyLines *[]string,
	legacyBodyLines *[]string,
	reactions *[]Reaction,
	media *[]htmlMediaRef,
) {
	if n.Type != html.ElementNode {
		return
	}
	if isReactionListNode(n, participantNames) {
		explicit := htmlHasClass(n, "_a6-q")
		appendLeafTexts(n, legacyBodyLines)
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode || c.Data != "li" {
				continue
			}
			text, createdAt := collectReactionItem(c)
			if text != "" {
				var (
					r  Reaction
					ok bool
				)
				if explicit {
					r, ok = parseHTMLReactionItem(text, participantNames)
				} else {
					r, ok = parseHTMLKnownParticipantReaction(text, participantNames)
				}
				if ok {
					if r.CreatedAt.IsZero() && !createdAt.IsZero() {
						r.CreatedAt = createdAt
					}
					*reactions = append(*reactions, r)
					continue
				}
			}
			appendLeafTexts(c, bodyLines)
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
			*legacyBodyLines = append(*legacyBodyLines, text)
		}
		return
	}
	record(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		collectBlockBody(c, participantNames, bodyLines, legacyBodyLines, reactions, media)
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

// parseHTMLLines is a convenience wrapper for flat line scanning that extracts
// the Participants header and candidate senders from lines.
func parseHTMLLines(lines []string, media []htmlMediaRef, absRoot, htmlDir string, thread *Thread) []Message {
	header := ""
	for _, ln := range lines {
		if after, ok := strings.CutPrefix(ln, "Participants:"); ok {
			header = strings.TrimSpace(after)
			break
		}
	}
	candidateSenders := make(map[string]bool)
	collectFlatCandidateSenders(lines, candidateSenders)
	_, participantNames := parseHTMLParticipants(header, candidateSenders)
	return parseHTMLLinesWithParticipants(lines, media, participantNames, absRoot, htmlDir, thread)
}

// parseHTMLLinesWithParticipants scans the flat text-line output of
// collectHTMLLines using pre-resolved thread participants, walking the
// remaining lines collecting (sender, body, timestamp) triples. Files are
// assigned to the message block whose line range contains their DOM position.
func parseHTMLLinesWithParticipants(lines []string, media []htmlMediaRef, participantNames map[string]bool, absRoot, htmlDir string, thread *Thread) []Message {
	remainingStart := 0
	remaining := lines
	for i, ln := range lines {
		if strings.HasPrefix(ln, "Participants:") {
			remaining = lines[i+1:]
			remainingStart = i + 1
			break
		}
	}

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
	i := 0
	for i < len(remaining) {
		sender := remaining[i]
		if !participantNames[sender] {
			if _, isTS := parseHTMLTimestamp(sender); isTS && i > 0 {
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
			if stop > i+1 && stop <= i+1+maxBodyLinesBeforeTimestamp && looksLikeUnreadDate(remaining[stop-1]) {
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
