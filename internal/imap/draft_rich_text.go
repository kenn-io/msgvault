// Adapted from unstaticlabs/msgvault (Elio, commit 60e8b26ac7c862e178311a33f5c0c59e989d727f).

package imap

import (
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/aymanbagabas/go-udiff"
	msgmime "go.kenn.io/msgvault/internal/mime"
	xhtml "golang.org/x/net/html"
)

type draftTextSpan struct {
	start, end         int // byte offsets in the plain-text alternative
	htmlStart, htmlEnd int // byte offsets in the original HTML
	value              string
	block              string
	layout             bool
	inList             bool
	inLink             bool
	linkAddress        bool
	boldStart, boldEnd int // outermost tags of a bold word; boldEnd 0 means none
	nonBreakingSpaces  []int
	positions          []int
	edits              []udiff.Edit
}

// paragraphBreak locates the exact layout markup represented by a plain-text
// newline. Adjacent matching paragraphs can be joined without moving inline
// markup or changing the style of the following text.
func paragraphBreak(gap, leftBlock, rightBlock string) bool {
	tokens := xhtml.NewTokenizer(strings.NewReader(gap))
	type tagToken struct {
		kind      xhtml.TokenType
		name, raw string
	}
	var tags []tagToken
	for {
		kind := tokens.Next()
		if kind == xhtml.ErrorToken {
			if !errors.Is(tokens.Err(), io.EOF) {
				return false
			}
			break
		}
		if kind == xhtml.TextToken && strings.TrimSpace(string(tokens.Text())) == "" {
			continue
		}
		if kind != xhtml.StartTagToken && kind != xhtml.SelfClosingTagToken && kind != xhtml.EndTagToken {
			return false
		}
		raw := string(tokens.Raw())
		name, _ := tokens.TagName()
		tags = append(tags, tagToken{kind, string(name), raw})
	}
	if len(tags) == 0 {
		return false
	}
	// Remove only a complete boundary. In particular, never discard ancestor
	// wrappers or leave a paragraph boundary behind when removing a <br>.
	if len(tags) == 2 && tags[0].kind == xhtml.EndTagToken &&
		(tags[0].name == "p" || tags[0].name == "div") &&
		tags[1].kind == xhtml.StartTagToken && tags[1].name == tags[0].name &&
		leftBlock == rightBlock && tags[1].raw == rightBlock {
		return true
	}
	for _, tag := range tags {
		if tag.name != "br" || tag.kind == xhtml.EndTagToken {
			return false
		}
	}
	return true
}

var (
	draftLeadingInlineEnds     = regexp.MustCompile(`(?i)^(?:\s*</(?:b|strong|i|em|u|s|span|font|a)\s*>)*`)
	draftTrailingInlineStarts  = regexp.MustCompile(`(?i)(?:<(?:b|strong|i|em|u|s|span|font|a)(?:\s[^<>]*)?>\s*)*$`)
	draftLeadingLinkDecoration = regexp.MustCompile(`^[ \t]*\*?[ \t]*<https?://[^>\s]+>`)
)

// appendDraftBreak adds a layout span for the newlines between the last text
// span and the text at the end of plain, where before is the HTML preceding that
// text. Bold markers and link URL decorations in plain, and inline tags in the
// HTML, stay outside the span.
func appendDraftBreak(spans []draftTextSpan, before, plain string, from int, block string) []draftTextSpan {
	gap := strings.TrimLeft(plain[from:], "*")
	if loc := draftLeadingLinkDecoration.FindStringIndex(gap); loc != nil {
		gap = gap[loc[1]:]
	}
	from = len(plain) - len(gap)
	gap = strings.TrimRight(gap, "*")
	if len(spans) == 0 || !strings.Contains(gap, "\n") || strings.TrimSpace(gap) != "" {
		return spans
	}
	prev := spans[len(spans)-1]
	markup := before[prev.htmlEnd:]
	start := len(draftLeadingInlineEnds.FindString(markup))
	end := draftTrailingInlineStarts.FindStringIndex(markup)[0]
	if !paragraphBreak(markup[start:end], prev.block, block) {
		return spans
	}
	return append(spans, draftTextSpan{start: from, end: from + len(gap), htmlStart: prev.htmlEnd + start, htmlEnd: prev.htmlEnd + end, value: gap, layout: true})
}

// draftDeletesBlankAfter reports whether the deletion covering the text that
// ends at offset at also removes a blank line after it.
func draftDeletesBlankAfter(plain string, at int, edits []udiff.Edit) bool {
	return slices.ContainsFunc(edits, func(e udiff.Edit) bool {
		return e.Start < at && at <= e.End && strings.Contains(plain[at:e.End], "\n\n")
	})
}

// terminalDraftBreak finds a single trailing break without removing its wrappers.
func terminalDraftBreak(suffix string) (int, int, bool) {
	tok := xhtml.NewTokenizer(strings.NewReader(suffix))
	at, start, end := 0, -1, -1
	for {
		kind := tok.Next()
		if kind == xhtml.ErrorToken {
			return start, end, errors.Is(tok.Err(), io.EOF) && start >= 0
		}
		begin := at
		at += len(tok.Raw())
		switch kind {
		case xhtml.TextToken:
			if strings.TrimSpace(string(tok.Text())) != "" {
				return 0, 0, false
			}
		case xhtml.EndTagToken:
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, _ := tok.TagName()
			if string(name) != "br" {
				return 0, 0, false
			}
			if start >= 0 {
				return -2, 0, false // Multiple terminal breaks are ambiguous.
			}
			start, end = begin, at
		default:
			return 0, 0, false
		}
	}
}

// draftTextMatcher collapses plain text once while retaining byte offsets.
type draftTextMatcher struct {
	plain, collapsed string
	offsets          []int
}

func draftTextSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

func collapseDraftText(s string, offsets *[]int) string {
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if offsets != nil {
			*offsets = append(*offsets, i)
		}
		if draftTextSpace(s[i]) {
			out.WriteByte(' ')
			for i < len(s) && draftTextSpace(s[i]) {
				i++
			}
		} else {
			out.WriteByte(s[i])
			i++
		}
	}
	return out.String()
}

func newDraftTextMatcher(plain string) draftTextMatcher {
	m := draftTextMatcher{plain: plain}
	m.collapsed = collapseDraftText(plain, &m.offsets)
	return m
}

// match maps plain offsets to HTML token offsets, allowing client
// wrapping and differing runs of HTML whitespace. Interior offsets of unequal
// runs are deliberately unmappable so edits there fail closed.
func (m *draftTextMatcher) match(from int, value string) (int, []int) {
	plain := m.plain[from:]
	isSpace := draftTextSpace
	if len(plain) == 0 {
		return -1, nil
	}
	start := -1
	if value == "" {
		start = 0
	} else if !strings.ContainsAny(value, " \t\r\n") {
		start = strings.Index(plain, value)
	} else if strings.Trim(value, " \t\r\n") == "" {
		start = strings.IndexAny(plain, " \t\r\n")
	} else {
		// from may fall inside a whitespace run; it is then the start of that
		// run in the remaining plain text.
		first := sort.SearchInts(m.offsets, from)
		if first > 0 && (first == len(m.offsets) || m.offsets[first] != from) {
			first--
		}
		at := strings.Index(m.collapsed[first:], collapseDraftText(value, nil))
		if at >= 0 {
			start = max(m.offsets[first+at], from) - from
		}
	}

	if start < 0 {
		return -1, nil
	}
	i, j := start, 0
	positions := []int{0}
	for j < len(value) {
		if isSpace(plain[i]) && isSpace(value[j]) {
			pi, pj := i, j
			for i < len(plain) && isSpace(plain[i]) {
				i++
			}
			for j < len(value) && isSpace(value[j]) {
				j++
			}
			ambiguousEdge := (pj == 0 || j == len(value)) && strings.ContainsAny(plain[pi:i], "\r\n")
			if ambiguousEdge && pj == 0 {
				positions[len(positions)-1] = -1
			}
			for k := 1; k <= i-pi; k++ {
				pos := -1
				// A newline at an edge may represent markup outside this token.
				if !ambiguousEdge || (j != len(value) && k == i-pi) {
					if i-pi == j-pj {
						pos = pj + k
					} else if k == i-pi {
						pos = j
					}
				}
				positions = append(positions, pos)
			}
		} else {
			i++
			j++
			positions = append(positions, j)
		}
	}
	return start, positions
}

// matchItem matches value like match, but starts a new list item's search past
// its marker, so that text such as "1" isn't found in the marker itself.
func (m *draftTextMatcher) matchItem(from int, value string, bold, item, inList bool, after string) (int, []int) {
	skip := 0
	if item && strings.TrimSpace(value) != "" {
		rest := "\n" + m.plain[from:]
		if loc := draftListMarkers.FindStringIndex(rest); loc != nil && draftDecorationOnly(rest[:loc[0]], bold, false) {
			skip = loc[1] - 2 // Drop the added newline and keep the marker's space.
		}
	}
	offset, positions := m.match(from+skip, value)
	if skip > 0 && inList && (offset < 0 || !draftDecorationOnly(m.plain[from:from+skip+offset], bold, true)) {
		line, _, _ := strings.Cut(msgmime.StripHTML(collapseDraftText(draftListTag.Split(after, 2)[0], nil)), "\n") // a list tag also ends the line
		if len(strings.Fields(line)) > 1 {
			return m.match(from, value)
		}
	}
	if offset < 0 {
		return -1, nil
	}
	return skip + offset, positions
}

// Preserve significant inserted spaces in HTML, including at text-node edges.
func draftHTMLText(value string, before, after byte) string {
	var out strings.Builder
	for i, r := range value {
		switch r {
		case ' ':
			if (i == 0 && (before == 0 || before == ' ')) || (i > 0 && value[i-1] == ' ') || (i+1 < len(value) && value[i+1] == ' ') || (i+1 == len(value) && (after == 0 || after == ' ')) {
				out.WriteString("&#160;")
			} else {
				out.WriteByte(' ')
			}
		case '\n':
			out.WriteString("<br>")
		default:
			out.WriteString(html.EscapeString(string(r)))
		}
	}
	return out.String()
}

// Inline tags that enclose nothing, so never nest text.
var draftVoidTags = []string{"area", "base", "col", "embed", "img", "input", "link", "meta", "param", "source", "track", "wbr"}

var draftListTag = regexp.MustCompile(`(?i)</?(?:li|ul|ol)\b`)
var draftListMarkers = regexp.MustCompile(`\n[ \t]*(?:-|[0-9]+\.) `)
var draftPlainDecorations = regexp.MustCompile(`(?m)<https?://[^>\s]+>|\[image: [^\]\r\n]*\]|^\s*>+ ?|^-- ?$`)

func draftDecorationOnly(gap string, bold, list bool) bool {
	if bold {
		gap = strings.ReplaceAll(gap, "*", "")
	}
	if list {
		gap = draftListMarkers.ReplaceAllString("\n"+gap, "\n")
	}
	return strings.TrimSpace(draftPlainDecorations.ReplaceAllString(gap, "")) == ""
}

func isDocumentShellTag(tag string) bool {
	switch tag {
	case "!doctype", "html", "head", "body":
		return true
	default:
		return false
	}
}

func isBlockOrStructuralTag(tag string) bool {
	if isDocumentShellTag(tag) {
		return true
	}
	switch tag {
	case "p", "div", "blockquote", "pre", "hr", "br",
		"ul", "ol", "li", "dl", "dt", "dd",
		"table", "thead", "tbody", "tfoot", "tr", "td", "th", "caption",
		"h1", "h2", "h3", "h4", "h5", "h6",
		"section", "article", "header", "footer", "nav", "main", "aside", "figure", "figcaption":
		return true
	default:
		return false
	}
}

func nextTagName(s string) string {
	tok := xhtml.NewTokenizer(strings.NewReader(s))
	for {
		switch tok.Next() {
		case xhtml.ErrorToken:
			return ""
		case xhtml.CommentToken:
			continue
		case xhtml.DoctypeToken:
			return "!doctype"
		case xhtml.TextToken:
			if strings.TrimSpace(string(tok.Text())) == "" {
				continue
			}
			return ""
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken, xhtml.EndTagToken:
			name, _ := tok.TagName()
			return string(name)
		}
	}
}

func isDisplayedLinkAddress(href, text string) bool {
	href = strings.TrimSpace(href)
	text = strings.TrimSpace(text)
	if href == "" || text == "" {
		return false
	}
	if strings.EqualFold(text, href) {
		return true
	}
	if len(href) > len("mailto:") && strings.EqualFold(href[:len("mailto:")], "mailto:") && strings.EqualFold(text, href[len("mailto:"):]) {
		return true
	}
	trimmedHref := strings.TrimSuffix(href, "/")
	trimmedText := strings.TrimSuffix(text, "/")
	if strings.EqualFold(trimmedText, trimmedHref) {
		return true
	}
	for _, prefix := range []string{"https://", "http://"} {
		if len(trimmedHref) > len(prefix) && strings.EqualFold(trimmedHref[:len(prefix)], prefix) && strings.EqualFold(trimmedText, trimmedHref[len(prefix):]) {
			return true
		}
	}
	return false
}

// Change only text tokens covered by an edit. Unchanged tags, attributes,
// quotations and entities remain byte-identical in the decoded HTML.
func editDraftHTML(original, plain, edited string) (string, error) {
	plain, saved := strings.ReplaceAll(plain, "\r\n", "\n"), edited
	edited = strings.ReplaceAll(edited, "\r\n", "\n")
	var spans []draftTextSpan
	tok := xhtml.NewTokenizer(strings.NewReader(original))
	plainAt, htmlAt := 0, 0
	matcher := newDraftTextMatcher(plain)
	hidden := ""
	listDepth := 0
	var boldGap, listGap bool
	emptyAt, firstList := len(original), -1 // firstList: the outermost list opened before any text
	run, runDepth, runStart := "", 0, 0     // the open inline tags; # in run marks text
	prevTag := ""
	afterBodyClose := false
	type blockFrame struct {
		name, raw string
	}
	var blockStack []blockFrame
	currentBlock := func() string {
		if len(blockStack) == 0 {
			return ""
		}
		return blockStack[len(blockStack)-1].raw
	}
	var link *struct {
		href  string
		first int
		text  strings.Builder
	}
	for {
		kind := tok.Next()
		if kind == xhtml.ErrorToken {
			if !errors.Is(tok.Err(), io.EOF) {
				return "", tok.Err()
			}
			break
		}
		start := htmlAt
		htmlAt += len(tok.Raw())
		switch kind {
		case xhtml.ErrorToken, xhtml.CommentToken:
			continue
		case xhtml.DoctypeToken:
			prevTag = "!doctype"
			continue
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := tok.TagName()
			tag := string(name)
			prevTag = tag
			if hidden == "" && (tag == "b" || tag == "strong") {
				boldGap = true
			}
			listGap = listGap || (hidden == "" && tag == "li" && kind == xhtml.StartTagToken)
			if hidden == "" && (tag == "ul" || tag == "ol") && kind == xhtml.StartTagToken {
				if listDepth == 0 && len(spans) == 0 {
					firstList = start
				}
				listDepth++
			}
			if tag == "body" {
				afterBodyClose = false
			}
			if hidden == "" && tag == "a" && kind == xhtml.StartTagToken {
				if link != nil {
					return "", errors.New("nested draft links are ambiguous")
				}
				link = &struct {
					href  string
					first int
					text  strings.Builder
				}{first: len(spans)}
				for hasAttr {
					key, value, more := tok.TagAttr()
					if string(key) == "href" {
						link.href = string(value)
					}
					hasAttr = more
				}
			}
			if hidden == "" && kind == xhtml.StartTagToken && (tag == "p" || tag == "div") {
				blockStack = append(blockStack, blockFrame{name: tag, raw: original[start:htmlAt]})
			}
			if hidden == "" && emptyAt == len(original) && tag == "br" {
				emptyAt = start
			}
			if hidden == "" && (tag == "head" || tag == "script" || tag == "style") {
				hidden = tag
			}
			if hidden == "" && !isBlockOrStructuralTag(tag) && !slices.Contains(draftVoidTags, tag) {
				if runDepth == 0 {
					runStart, run = start, ""
				}
				runDepth++
			}
			if runDepth > 0 && len(run) <= len("strong a # ") { // longer can't match
				run += tag + " "
			}
		case xhtml.EndTagToken:
			name, _ := tok.TagName()
			tag := string(name)
			prevTag = tag
			if hidden == "" && (tag == "b" || tag == "strong") {
				boldGap = true
			}
			if hidden == "" && (tag == "ul" || tag == "ol") && listDepth > 0 {
				listDepth--
			}
			if tag == "body" {
				afterBodyClose = true
			}
			if hidden == "" && emptyAt == len(original) {
				switch tag {
				case "span", "b", "strong", "i", "em", "div", "p", "body":
					emptyAt = start
				}
			}
			if hidden == "" && (tag == "p" || tag == "div") {
				if len(blockStack) > 0 && blockStack[len(blockStack)-1].name == tag {
					blockStack = blockStack[:len(blockStack)-1]
				} else {
					blockStack = nil
				}
			}
			if tag == "a" && link != nil {
				if isDisplayedLinkAddress(link.href, link.text.String()) {
					for i := link.first; i < len(spans); i++ {
						spans[i].linkAddress = true
					}
				}
				link = nil
			}
			if hidden == "" && runDepth > 0 && !isBlockOrStructuralTag(tag) && !slices.Contains(draftVoidTags, tag) {
				runDepth--
				if n := len(spans); runDepth == 0 && n > 0 && spans[n-1].htmlStart >= runStart && strings.HasPrefix(run, tag+" ") && slices.Contains([]string{"b # ", "strong # ", "a b # ", "b a # ", "a strong # ", "strong a # "}, run) { // bold alone, or with its own link
					spans[n-1].boldStart, spans[n-1].boldEnd = runStart, htmlAt
				}
			}
			if tag == hidden {
				hidden = ""
			}
		case xhtml.TextToken:
			if hidden != "" {
				continue
			}
			if runDepth > 0 && len(run) <= len("strong a # ") { // longer can't match
				run += "# "
			}
			decoded := string(tok.Text())
			if link != nil {
				link.text.WriteString(decoded)
			}
			value := strings.ReplaceAll(decoded, "\u00a0", " ")
			if value == "" {
				continue
			}
			// Document-shell and block-boundary indentation is HTML layout, not
			// a visible space between inline elements.
			if strings.TrimSpace(value) == "" {
				nextTag := nextTagName(original[htmlAt:])
				if afterBodyClose || (isDocumentShellTag(prevTag) && isDocumentShellTag(nextTag)) {
					continue
				}
				if strings.ContainsAny(value, "\r\n") && (prevTag == "" || isBlockOrStructuralTag(prevTag) || isBlockOrStructuralTag(nextTag)) {
					continue
				}
			}
			offset, positions := matcher.matchItem(plainAt, value, boldGap, listGap, listDepth > 0, original[start:])
			if offset < 0 {
				if strings.TrimSpace(value) != "" {
					return "", errors.New("draft text and HTML alternatives differ")
				}
				continue
			}
			at := plainAt + offset
			if !draftDecorationOnly(plain[plainAt:at], boldGap, listGap) {
				return "", errors.New("draft text and HTML alternatives differ")
			}
			boldGap, listGap = false, false
			block := currentBlock()
			spans = appendDraftBreak(spans, original[:start], plain[:at], plainAt, block)
			span := draftTextSpan{start: at, end: at + len(positions) - 1, positions: positions, htmlStart: start, htmlEnd: htmlAt, value: decoded, block: block, inList: listDepth > 0, inLink: link != nil}
			if decoded != value {
				for offset, r := range decoded {
					if r == '\u00a0' {
						span.nonBreakingSpaces = append(span.nonBreakingSpaces, offset-len(span.nonBreakingSpaces))
					}
				}
			}
			spans = append(spans, span)
			plainAt = at + len(positions) - 1
		}
	}
	if link != nil {
		return "", errors.New("unclosed draft link")
	}
	// A final explicit <br> represents a real newline; otherwise a terminal
	// newline may be the MIME serializer's CRLF and has no HTML counterpart.
	if strings.HasSuffix(plain, "\n") {
		if len(spans) > 0 && plain[plainAt:] == "\n" {
			base := spans[len(spans)-1].htmlEnd
			start, end, ok := terminalDraftBreak(original[base:])
			if start == -2 {
				return "", errors.New("ambiguous terminal HTML breaks")
			}
			if ok {
				spans = append(spans, draftTextSpan{start: plainAt, end: len(plain), htmlStart: base + start, htmlEnd: base + end, value: "\n", layout: true})
				plainAt = len(plain)
			}
		}
		if plainAt < len(plain) {
			plain = strings.TrimSuffix(plain, "\n")
			edited = strings.TrimSuffix(edited, "\n")
		}
	} else if len(edited) < len(plain) {
		edited = strings.TrimSuffix(edited, "\n")
	}
	edits, deletingLines := draftEdits(plain, edited)
	if !draftDecorationOnly(plain[plainAt:], boldGap, listGap) {
		return "", errors.New("draft text and HTML alternatives differ")
	}
	if len(edits) == 0 {
		return original, nil
	}
	if plain == "" && strings.TrimSpace(msgmime.StripHTML(original)) == "" {
		return original[:emptyAt] + draftHTMLText(edited, 0, 0) + original[emptyAt:], nil
	}
	formatting := errors.New("this edit touches formatting; make it in your mail client")
	delta := 0
	for _, edit := range edits {
		i := sort.Search(len(spans), func(i int) bool { return spans[i].end > edit.Start })
		if deletingLines {
			if strings.Contains(plain[edit.Start:edit.End], "[image: ") {
				return "", formatting
			}
			// Line deletions can span unmapped separators and formatting markers.
			removed := false
			for ; i < len(spans) && spans[i].start < edit.End; i++ {
				span := &spans[i]
				if span.layout && !strings.HasPrefix(strings.ToLower(original[span.htmlStart:span.htmlEnd]), "<br") {
					continue
				}
				start, end := max(edit.Start, span.start), min(edit.End, span.end)
				if span.linkAddress && (start != span.start || end != span.end) {
					return "", errors.New("edit changes a link address")
				}
				span.edits = append(span.edits, udiff.Edit{Start: start - span.start, End: end - span.start})
				removed = removed || !span.layout
			}
			if !removed {
				return "", formatting
			}
			continue
		}
		// An insertion at the beginning of a displayed address may extend it,
		// even when the preceding span is outside the link.
		if edit.Start == edit.End && i < len(spans) && spans[i].start == edit.Start && spans[i].linkAddress {
			return "", errors.New("edit changes a link address")
		}
		// A deletion or replacement that leaves non-whitespace directly attached
		// to a displayed address changes the visible URL or email without
		// updating its href.
		if edit.Start < edit.End {
			newStart := edit.Start + delta
			newEnd := newStart + len(edit.New)
			if i > 0 && spans[i-1].end == edit.Start && spans[i-1].linkAddress && newStart < len(edited) && !draftTextSpace(edited[newStart]) {
				return "", errors.New("edit changes a link address")
			}
			after := sort.Search(len(spans), func(k int) bool { return spans[k].start >= edit.End })
			if after < len(spans) && spans[after].start == edit.End && spans[after].linkAddress && newEnd > 0 && !draftTextSpace(edited[newEnd-1]) {
				return "", errors.New("edit changes a link address")
			}
		}
		delta += len(edit.New) - (edit.End - edit.Start)
		// Words beside a bold word, and lines above an opening list, go outside their tags.
		if edit.Start == edit.End {
			// A diff may put " new" ahead of " *" after a list marker; read it as "new " at the marker.
			if i < len(spans) && spans[i].start == edit.Start+2 && plain[edit.Start:spans[i].start] == " *" && strings.HasPrefix(edit.New, " ") {
				edit = udiff.Edit{Start: edit.Start + 1, End: edit.Start + 1, New: edit.New[1:] + " "}
			}
			at, inList := -1, false
			if !strings.Contains(edit.New, "*") {
				if i > 0 && spans[i-1].boldEnd > 0 && !spans[i-1].linkAddress && (i == len(spans) || spans[i].start >= edit.Start) {
					word := spans[i-1]
					since := plain[word.end:edit.Start]
					if strings.Trim(draftPlainDecorations.ReplaceAllString(since, ""), " ") == "*" && !strings.Contains(since, "[image: ") && !strings.HasSuffix(plain[:edit.Start], " ") && !strings.HasPrefix(strings.TrimLeft(plain[edit.Start:], " "), "<http") {
						at, inList = word.boldEnd, word.inList
					}
				}
				if at < 0 && i < len(spans) && spans[i].boldEnd > 0 && !spans[i].linkAddress && plain[edit.Start] == '*' && spans[i].start == edit.Start+1 && (i == 0 || spans[i-1].layout || spans[i-1].end != edit.Start) {
					at, inList = spans[i].boldStart, spans[i].inList
				}
			}
			if edit.Start == 0 && firstList >= 0 && len(spans) > 0 && spans[0].inList && strings.HasSuffix(edit.New, "\n") && strings.TrimSpace(draftListMarkers.ReplaceAllString("\n"+strings.ReplaceAll(plain[:spans[0].start], "*", ""), "")) == "" {
				at, inList = firstList, false
			}
			if at >= 0 && (!inList || !strings.Contains(edit.New, "\n")) && strings.Trim(edit.New, " ") != "" && (!strings.HasSuffix(edit.New, " ") || !strings.HasPrefix(plain[edit.Start:], " ")) && (!strings.HasPrefix(edit.New, " ") || !strings.HasSuffix(plain[:edit.Start], " ")) {
				spans = slices.Insert(spans, i, draftTextSpan{start: edit.Start, end: edit.Start, htmlStart: at, htmlEnd: at, layout: true, edits: []udiff.Edit{{New: edit.New}}})
				continue
			}
		}
		// An insertion at a boundary inherits the preceding text's style.
		if edit.Start == edit.End && i > 0 && spans[i-1].end == edit.Start {
			// A layout span belongs to the boundary, not the following text.
			if !spans[i-1].layout || i == len(spans) || spans[i].start != edit.Start {
				i--
			}
		}
		pos := edit.Start
		for {
			if i == len(spans) || spans[i].start > pos || (edit.Start == edit.End && spans[i].layout && spans[i].start == pos) {
				return "", formatting
			}
			span := &spans[i]
			if span.linkAddress {
				return "", errors.New("edit changes a link address")
			}
			end := min(edit.End, span.end)
			newText := ""
			if pos == edit.Start {
				newText = edit.New
				if span.inList && strings.Contains(newText, "\n") {
					return "", errors.New("adding lines in or after a list item in a formatted draft is not supported; add it in your mail client")
				}
			}
			span.edits = append(span.edits, udiff.Edit{Start: pos - span.start, End: end - span.start, New: newText})
			if end == edit.End {
				break
			}
			pos = end
			i++
		}
	}
	var result strings.Builder
	marks := make(map[int]bool)
	last := 0
	for _, span := range spans {
		if len(span.edits) == 0 {
			continue
		}
		result.WriteString(original[last:span.htmlStart])
		if span.layout {
			value, err := udiff.Apply(span.value, span.edits)
			if err != nil {
				return "", fmt.Errorf("edit rich draft paragraph: %w", err)
			}
			result.WriteString(draftHTMLText(value, 'x', 'x'))
			last = span.htmlEnd
			continue
		}
		markAt := result.Len()
		var spanOut, decodedOut strings.Builder
		pos := 0
		for _, e := range span.edits {
			// Translate offsets through wrapping and decoded nonbreaking spaces.
			start, end := span.positions[e.Start], span.positions[e.End]
			if start < 0 || end < 0 {
				return "", errors.New("edit intersects ambiguous whitespace")
			}
			start += sort.SearchInts(span.nonBreakingSpaces, start)
			end += sort.SearchInts(span.nonBreakingSpaces, end)
			spanOut.WriteString(html.EscapeString(span.value[pos:start]))
			decodedOut.WriteString(span.value[pos:start])
			var before, after byte
			if start > 0 {
				before = span.value[start-1]
			}
			if end < len(span.value) {
				after = span.value[end]
			}
			spanOut.WriteString(draftHTMLText(e.New, before, after))
			decodedOut.WriteString(e.New)
			pos = end
		}
		spanOut.WriteString(html.EscapeString(span.value[pos:]))
		decodedOut.WriteString(span.value[pos:])
		written := spanOut.String()
		if (deletingLines || span.inLink) && strings.TrimSpace(span.value) != "" && strings.TrimSpace(decodedOut.String()) == "" {
			marks[markAt] = deletingLines && draftDeletesBlankAfter(plain, span.end, edits)
		}
		result.WriteString(written)
		last = span.htmlEnd
	}
	result.WriteString(original[last:])
	cleaned := result.String()
	if len(marks) > 0 {
		var err error
		cleaned, err = cleanDeletedBlocks(cleaned, marks, deletingLines)
		if err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(cleaned) == "" {
		return "<div></div>", nil
	}
	return editDraftHTML(cleaned, saved, saved)
}

// Match complete lines before a character diff can borrow the next line's prefix.
func draftEdits(plain, edited string) ([]udiff.Edit, bool) {
	if len(edited) < len(plain) {
		lines := udiff.Lines(plain+"\n", edited+"\n")
		for i := range lines {
			e := &lines[i]
			past := max(e.End-len(plain), 0) // A deleted last line takes the break before it.
			e.Start, e.End = max(e.Start-past, 0), e.End-past
			if e.New != "" || e.Start >= e.End || strings.TrimSpace(plain[e.Start:e.End]) == "" {
				return udiff.Strings(plain, edited), false
			}
			// Keep the preceding blank line when the following one is identical.
			for e.End < len(plain) && plain[e.Start] == '\n' && plain[e.End] == '\n' {
				e.Start, e.End = e.Start+1, e.End+1
			}
		}
		return lines, true
	}
	return udiff.Strings(plain, edited), false
}

// draftBlock is a block or link element that cleanDeletedBlocks has not closed yet.
type draftBlock struct {
	tag                                       string
	output, inner                             int
	marked, blank, content, br, afterDeletion bool
	lostText, skipped                         bool // skipped: an item was removed before the next one
	inline, split                             bool // split: a block was removed after inline content
	unsafe                                    bool // misnested or unsupported markup inside an <a>
	innerTags                                 []string
	whitespace                                string
	step, next                                int // an ordered list's direction and next item number
	sublists                                  []byte
}

type draftBlocks struct {
	stack        []draftBlock
	out          []byte
	removeBlocks bool
	err          error
}

// open starts a block, where rest is the HTML after its start tag. An ordered
// list item that follows a removed one keeps its number, so the HTML still
// matches the plain text.
func (s *draftBlocks) open(tok *xhtml.Tokenizer, tag, raw, rest string) {
	attrs := draftAttrs(tok)
	if list := &s.stack[len(s.stack)-1]; tag == "li" && list.step != 0 {
		n, err := strconv.Atoi(attrs["value"])
		if err != nil {
			n = list.next
			if list.skipped {
				raw = raw[:len("<li")] + fmt.Sprintf(` value="%d"`, n) + raw[len("<li"):]
			}
		}
		list.next, list.skipped = n+list.step, false
	}
	block := draftBlock{tag: tag, output: len(s.out)}
	if tag == "ol" {
		raw, block.step, block.next = draftListStart(attrs, raw, rest)
	}
	s.out = append(s.out, raw...)
	block.inner = len(s.out)
	s.stack = append(s.stack, block)
}

func draftAttrs(tok *xhtml.Tokenizer) map[string]string {
	attrs := map[string]string{}
	for more := true; more; {
		var key, value []byte
		key, value, more = tok.TagAttr()
		attrs[string(key)] = string(value)
	}
	return attrs
}

// draftListStart returns an ordered list's start tag, direction, and first
// number. A reversed list's default start counts its items, so it is written out
// to keep it when an item is removed.
func draftListStart(attrs map[string]string, raw, rest string) (string, int, int) {
	step, first := 1, 1
	if _, reversed := attrs["reversed"]; reversed {
		step, first = -1, countDraftItems(rest)
		if _, ok := attrs["start"]; !ok {
			raw = strings.TrimSuffix(raw, ">") + fmt.Sprintf(` start="%d">`, first)
		}
	}
	if n, err := strconv.Atoi(attrs["start"]); err == nil {
		first = n
	}
	return raw, step, first
}

// countDraftItems counts the items of the list whose content starts rest.
func countDraftItems(rest string) int {
	tok := xhtml.NewTokenizer(strings.NewReader(rest))
	items, depth := 0, 0
	for depth >= 0 {
		kind := tok.Next()
		if kind == xhtml.ErrorToken {
			break
		}
		if kind != xhtml.StartTagToken && kind != xhtml.EndTagToken {
			continue
		}
		switch name, _ := tok.TagName(); string(name) {
		case "ol", "ul":
			if kind == xhtml.StartTagToken {
				depth++
			} else {
				depth--
			}
		case "li":
			if kind == xhtml.StartTagToken && depth == 0 {
				items++
			}
		}
	}
	return items
}

// close ends the innermost block or link, removing it if the deletion emptied it.
// A list item that lost its text but holds a sub-list leaves only the sub-list,
// so no empty bullet remains. An emptied <a> whose inner markup cannot be
// removed cleanly refuses the edit instead of leaving a hidden href behind.
func (s *draftBlocks) close(endTag, rest string) {
	child := s.stack[len(s.stack)-1]
	s.stack = s.stack[:len(s.stack)-1]
	parent := &s.stack[len(s.stack)-1]
	parent.marked, parent.blank = parent.marked || child.marked, parent.blank || child.blank
	if child.tag == "a" {
		parent.lostText = parent.lostText || child.lostText
		if child.marked && !child.content && child.sublists == nil {
			if child.unsafe || len(child.innerTags) > 0 {
				if s.err == nil {
					s.err = errors.New("this edit touches formatting; make it in your mail client")
				}
				s.out = append(s.out, endTag...)
				return
			}
			s.out = s.out[:child.output]
			if !s.removeBlocks && child.whitespace != "" {
				var before, after byte
				if child.output > 0 && s.out[child.output-1] != '>' {
					before = s.out[child.output-1]
				}
				if len(rest) > 0 && rest[0] != '<' {
					after = rest[0]
				}
				ws := strings.ReplaceAll(child.whitespace, "\u00a0", " ")
				s.out = append(s.out, draftHTMLText(ws, before, after)...)
			}
			return
		}
		// Keep pre-existing empty links as well as links that still hold content,
		// and prevent an enclosing block deletion from swallowing them. Only
		// links with visible content participate in inline line-separation tracking.
		if child.content {
			if parent.split {
				s.out = slices.Insert(s.out, child.output, '<', 'b', 'r', '>')
			}
			parent.content, parent.inline, parent.split, parent.afterDeletion = true, true, false, false
		} else {
			parent.content = true
		}
		s.out = append(s.out, endTag...)
		return
	}
	subList := parent.tag == "li" && (child.tag == "ul" || child.tag == "ol")
	if !subList {
		parent.content = parent.content || child.content || child.sublists != nil
		parent.lostText = parent.lostText || child.lostText
	}
	drop := s.removeBlocks && !child.content && child.sublists == nil && (child.marked || parent.afterDeletion && child.br)
	parent.afterDeletion = drop && child.blank
	parent.inline = parent.inline && drop
	parent.split = parent.inline
	switch {
	case drop:
		s.out = s.out[:child.output]
	case s.removeBlocks && child.tag == "li" && child.lostText && !child.content && child.sublists != nil:
		s.out = append(s.out[:child.output], child.sublists...)
	default:
		s.out = append(s.out, endTag...)
		if subList {
			from, to := child.output, len(s.out)
			// Bullets move up a level; other lists stay whole to keep their numbers.
			if child.tag == "ul" && s.stack[len(s.stack)-2].tag == "ul" {
				from, to = child.inner, len(s.out)-len(endTag)
			}
			parent.sublists = append(parent.sublists, s.out[from:to]...)
		}
		return
	}
	parent.skipped = parent.skipped || child.tag == "li"
}

// content records visible inline content, first breaking the line if a removed
// block was all that separated it from earlier content.
func (s *draftBlocks) content() {
	top := &s.stack[len(s.stack)-1]
	if top.split {
		s.out = append(s.out, "<br>"...)
	}
	top.content, top.inline, top.split, top.afterDeletion = true, true, false, false
}

func (s *draftBlocks) openLinkFrame() *draftBlock {
	for i := len(s.stack) - 1; i >= 0; i-- {
		if s.stack[i].tag == "a" {
			return &s.stack[i]
		}
	}
	return nil
}

// tag handles one tag and reports whether it wrote the tag to the output.
func (s *draftBlocks) tag(tok *xhtml.Tokenizer, kind xhtml.TokenType, raw, rest string) bool {
	name, _ := tok.TagName()
	tag := string(name)
	// A list item without an end tag ends at the next item or the list's end.
	nextItem := kind == xhtml.StartTagToken && tag == "li"
	listEnd := kind == xhtml.EndTagToken && (tag == "ul" || tag == "ol")
	if s.stack[len(s.stack)-1].tag == "li" && (nextItem || listEnd) {
		s.close("", rest)
	}
	top := &s.stack[len(s.stack)-1]
	if tag == "a" {
		if kind == xhtml.StartTagToken {
			if existing := s.openLinkFrame(); existing != nil {
				existing.unsafe = true
				return false
			}
			s.open(tok, "a", raw, rest)
			return true
		}
		if kind == xhtml.EndTagToken {
			if top.tag == "a" {
				s.close(raw, rest)
				return true
			}
			if existing := s.openLinkFrame(); existing != nil {
				existing.unsafe = true
			}
		}
		return false
	}
	switch tag {
	case "p", "div", "li", "ul", "ol", "blockquote", "pre", "h1", "h2", "h3", "h4", "h5", "h6":
		if kind == xhtml.StartTagToken {
			s.open(tok, tag, raw, rest)
			return true
		}
		if kind == xhtml.EndTagToken && top.tag == tag {
			s.close(raw, rest)
			return true
		}
		if kind == xhtml.EndTagToken && top.tag == "a" {
			top.unsafe = true
		}
		return false
	case "img":
		s.content()
		return false
	case "table", "hr":
		if top.tag == "a" {
			top.unsafe = true
		} else {
			top.content, top.afterDeletion = true, false
		}
	case "br":
		top.br = true
	default:
		if top.tag == "a" {
			switch kind {
			case xhtml.StartTagToken:
				if tag == "wbr" {
					break
				}
				if slices.Contains(draftVoidTags, tag) || tag == "style" || tag == "script" || tag == "svg" || tag == "iframe" || tag == "object" || tag == "video" || tag == "audio" {
					top.unsafe = true
				} else {
					top.innerTags = append(top.innerTags, tag)
				}
			case xhtml.SelfClosingTagToken:
				if tag != "wbr" {
					top.unsafe = true
				}
			case xhtml.EndTagToken:
				if n := len(top.innerTags); n > 0 && top.innerTags[n-1] == tag {
					top.innerTags = top.innerTags[:n-1]
				} else {
					top.unsafe = true
				}
			case xhtml.ErrorToken, xhtml.TextToken, xhtml.CommentToken, xhtml.DoctypeToken:
			}
		}
	}
	if top.tag != "a" && (isBlockOrStructuralTag(tag) || tag == "style") {
		top.inline, top.split = false, false
	}
	return false
}

// Marks are byte offsets where a complete text token disappeared, true when a
// following blank line was deleted with it. Keep the
// original bytes of every surviving block, including whitespace and attributes.
func cleanDeletedBlocks(raw string, marks map[int]bool, removeBlocks bool) (string, error) {
	s := draftBlocks{stack: []draftBlock{{}}, removeBlocks: removeBlocks}
	tok := xhtml.NewTokenizer(strings.NewReader(raw))
	for at := 0; at < len(raw); {
		if blank, ok := marks[at]; ok {
			parent := &s.stack[len(s.stack)-1]
			parent.marked, parent.lostText, parent.blank, parent.afterDeletion = true, true, blank, blank
		}
		kind := tok.Next()
		if kind == xhtml.ErrorToken {
			if s.err != nil {
				return "", s.err
			}
			return raw, nil
		}
		start := at
		at += len(tok.Raw())
		switch kind {
		case xhtml.TextToken:
			text := string(tok.Text())
			if strings.TrimSpace(text) != "" {
				s.content()
			} else if top := &s.stack[len(s.stack)-1]; top.tag == "a" && text != "" {
				top.whitespace += text
			}
		case xhtml.StartTagToken, xhtml.EndTagToken, xhtml.SelfClosingTagToken:
			if s.tag(tok, kind, raw[start:at], raw[at:]) {
				continue
			}
		case xhtml.ErrorToken, xhtml.CommentToken, xhtml.DoctypeToken:
		}
		s.out = append(s.out, raw[start:at]...)
	}
	if s.err != nil {
		return "", s.err
	}
	for _, frame := range s.stack {
		if frame.tag == "a" && frame.marked && !frame.content && frame.sublists == nil {
			return "", errors.New("this edit touches formatting; make it in your mail client")
		}
	}
	return string(s.out), nil
}
