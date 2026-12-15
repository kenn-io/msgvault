// Adapted from unstaticlabs/msgvault (Elio, commit 60e8b26ac7c862e178311a33f5c0c59e989d727f).
// Copyright (c) 2025-2026 Wes McKinney
// MIT License: see draft_rich_LICENSE for permission and warranty terms.

package imap

import (
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"sort"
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
	linkAddress        bool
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

var draftPlainDecorations = regexp.MustCompile(`(?m)<https?://[^>\s]+>|\[image: [^\]\r\n]*\]|^\s*>+ ?|^-- ?$`)

func draftDecorationOnly(gap string) bool {
	return strings.TrimSpace(draftPlainDecorations.ReplaceAllString(gap, "")) == ""
}

// Change only text tokens covered by an edit. Unchanged tags, attributes,
// quotations and entities remain byte-identical in the decoded HTML.
func editDraftHTML(original, plain, edited string) (string, error) {
	plain = strings.ReplaceAll(plain, "\r\n", "\n")
	edited = strings.ReplaceAll(edited, "\r\n", "\n")
	var spans []draftTextSpan
	tok := xhtml.NewTokenizer(strings.NewReader(original))
	plainAt, htmlAt := 0, 0
	matcher := newDraftTextMatcher(plain)
	hidden := ""
	emptyAt := -1
	block := ""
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
		case xhtml.ErrorToken, xhtml.CommentToken, xhtml.DoctypeToken:
			continue
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, hasAttr := tok.TagName()
			tag := string(name)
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
			if hidden == "" && (tag == "p" || tag == "div") {
				block = original[start:htmlAt]
			}
			if hidden == "" && emptyAt < 0 && tag == "br" {
				emptyAt = start
			}
			if hidden == "" && (tag == "head" || tag == "script" || tag == "style") {
				hidden = tag
			}
		case xhtml.EndTagToken:
			name, _ := tok.TagName()
			if hidden == "" && emptyAt < 0 {
				switch string(name) {
				case "span", "b", "strong", "i", "em", "div", "p", "body":
					emptyAt = start
				}
			}
			if string(name) == "a" && link != nil {
				if link.href != "" && strings.TrimSpace(link.text.String()) == link.href {
					for i := link.first; i < len(spans); i++ {
						spans[i].linkAddress = true
					}
				}
				link = nil
			}
			if string(name) == hidden {
				hidden = ""
			}
		case xhtml.TextToken:
			if hidden != "" {
				continue
			}
			decoded := string(tok.Text())
			if link != nil {
				link.text.WriteString(decoded)
			}
			value := strings.ReplaceAll(decoded, "\u00a0", " ")
			if value == "" {
				continue
			}
			// Newline indentation around block elements is layout, not a
			// visible space between inline elements.
			if strings.TrimSpace(value) == "" && strings.ContainsAny(value, "\r\n") {
				before := strings.TrimSpace(original[:start])
				after := strings.TrimSpace(original[htmlAt:])
				if strings.HasSuffix(before, "</p>") || strings.HasSuffix(before, "</div>") || strings.HasPrefix(after, "<p>") || strings.HasPrefix(after, "<p ") || strings.HasPrefix(after, "<div>") || strings.HasPrefix(after, "<div ") {
					continue
				}
			}
			offset, positions := matcher.match(plainAt, value)
			if offset < 0 {
				if strings.TrimSpace(value) != "" {
					return "", errors.New("draft text and HTML alternatives differ")
				}
				continue
			}
			at := plainAt + offset
			if !draftDecorationOnly(plain[plainAt:at]) {
				return "", errors.New("draft text and HTML alternatives differ")
			}
			if gap := plain[plainAt:at]; len(spans) > 0 && strings.Contains(gap, "\n") && strings.TrimSpace(gap) == "" {
				prev := spans[len(spans)-1]
				base := prev.htmlEnd
				if paragraphBreak(original[base:start], prev.block, block) {
					spans = append(spans, draftTextSpan{start: plainAt, end: at, htmlStart: base, htmlEnd: start, value: gap, layout: true})
				}
			}
			span := draftTextSpan{start: at, end: at + len(positions) - 1, positions: positions, htmlStart: start, htmlEnd: htmlAt, value: decoded, block: block}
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
		mapped := false
		if len(spans) > 0 && plain[plainAt:] == "\n" {
			base := spans[len(spans)-1].htmlEnd
			start, end, ok := terminalDraftBreak(original[base:])
			if start == -2 {
				return "", errors.New("ambiguous terminal HTML breaks")
			}
			if ok {
				spans = append(spans, draftTextSpan{start: plainAt, end: len(plain), htmlStart: base + start, htmlEnd: base + end, value: "\n", layout: true})
				plainAt = len(plain)
				mapped = true
			}
		}
		if !mapped && plainAt < len(plain) {
			plain = strings.TrimSuffix(plain, "\n")
			edited = strings.TrimSuffix(edited, "\n")
		}
	}
	edits := udiff.Strings(plain, edited)
	if !draftDecorationOnly(plain[plainAt:]) {
		return "", errors.New("draft text and HTML alternatives differ")
	}
	if len(edits) == 0 {
		return original, nil
	}
	if plain == "" && emptyAt >= 0 && strings.TrimSpace(msgmime.StripHTML(original)) == "" {
		return original[:emptyAt] + draftHTMLText(edited, 0, 0) + original[emptyAt:], nil
	}
	for _, edit := range edits {
		i := sort.Search(len(spans), func(i int) bool { return spans[i].end > edit.Start })
		// An insertion at the beginning of a displayed address may extend it,
		// even when the preceding span is outside the link.
		if edit.Start == edit.End && i < len(spans) && spans[i].start == edit.Start && spans[i].linkAddress {
			return "", errors.New("edit changes a link address")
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
			if i == len(spans) || spans[i].start > pos {
				return "", errors.New("the plain and formatted versions differ at this edit")
			}
			span := &spans[i]
			if span.linkAddress {
				return "", errors.New("edit changes a link address")
			}
			end := min(edit.End, span.end)
			newText := ""
			if pos == edit.Start {
				newText = edit.New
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
		pos := 0
		for _, e := range span.edits {
			// Translate offsets through wrapping and decoded nonbreaking spaces.
			start, end := span.positions[e.Start], span.positions[e.End]
			if start < 0 || end < 0 {
				return "", errors.New("edit intersects ambiguous whitespace")
			}
			start += sort.SearchInts(span.nonBreakingSpaces, start)
			end += sort.SearchInts(span.nonBreakingSpaces, end)
			result.WriteString(html.EscapeString(span.value[pos:start]))
			var before, after byte
			if start > 0 {
				before = span.value[start-1]
			}
			if end < len(span.value) {
				after = span.value[end]
			}
			result.WriteString(draftHTMLText(e.New, before, after))
			pos = end
		}
		result.WriteString(html.EscapeString(span.value[pos:]))
		last = span.htmlEnd
	}
	result.WriteString(original[last:])
	if result.Len() == 0 {
		return "<div></div>", nil
	}
	return result.String(), nil
}
