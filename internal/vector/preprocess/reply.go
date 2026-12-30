package preprocess

import "regexp"

// LoopEvidenceTextVersion changes when StripReplyQuotes or Preprocess output
// used by loop detection changes for the same body and configuration.
const LoopEvidenceTextVersion = 3

// notReplyStart begins a line that is not itself an "On ..." attribution, so an
// authored "On Monday..." line cannot absorb the next reply header.
const notReplyStart = `(?:[^o \t\r\n]|o[^n\r\n]|on[^ \t\r\n])[^\n]*`

// replyAttribution wraps onto at most two more non-blank lines, so a blank
// line ends an authored "On ..." paragraph before a separate attribution.
const replyAttribution = `(?:on [^\n]*\bwrote:|on [^\n]*\r?\n(?:[ \t]*` + notReplyStart + `\r?\n){0,2}?[ \t]*(?:` + notReplyStart + `)?\bwrote:)`

// nameAttribution is a line holding only an author, as in "Alex wrote:" or
// "Alex Smith <alex@example.org> wrote:". Requiring one to four capitalized
// name words keeps prose such as "Note that Alex wrote:" authored.
const nameWord = `(?-i:\p{Lu}[\p{L}.'-]*)`
const nameAttribution = nameWord + `(?: ` + nameWord + `){0,3}(?: <[^<>\s@]+@[^<>\s]+>)? wrote:`
const attribution = `(?:` + replyAttribution + `|` + nameAttribution + `)`

// HTML-to-text conversion wraps bold Outlook labels in asterisks.
const outlookHeader = `(?:from:|\*from:\*)[ \t][^\n]*\n[ \t]*(?:sent:|\*sent:\*)[ \t]`
const quotedHeader = `(?:-{2,}\s*(?:original message|forwarded message)\b|begin forwarded message:\s*$|` + outlookHeader + `)`

var (
	// quotedReply drops a wrapped attribution and its quoted lines, keeping
	// any authored reply above or below them.
	quotedReply = regexp.MustCompile(`(?im)^[ \t]*` + attribution + `[ \t]*\r?\n(?:[ \t]*\r?\n)*(?:[ \t]*>+[ \t]?.*(?:\r?\n|$))+`)
	// quotedStart is where the quoted part begins: a reply attribution that
	// may wrap onto a second line, a name-only attribution line, an
	// "Original Message" or "Forwarded message" separator, or Outlook's
	// From:/Sent: header pair.
	quotedStart       = regexp.MustCompile(`(?im)^[ \t]*(?:` + attribution + `[ \t\r]*$|` + quotedHeader + `)`)
	quotedHeaderStart = regexp.MustCompile(`(?im)^[ \t]*` + quotedHeader)

	quotedLine = regexp.MustCompile(`(?m)^[ \t]*>+[ \t]?.*\n?`)
)

// StripReplyQuotes removes quoted history for open-loop detection.
// It keeps authored text above and below marked quotations.
func StripReplyQuotes(body string) string {
	return dropReplyQuotes(body, quotedStart, func(string) string { return "" })
}

// MaskReplyQuotes blanks quoted history while preserving byte offsets and line endings.
func MaskReplyQuotes(body string) string {
	return maskReplyQuotes(body, quotedStart)
}

// MaskDraftReplyQuotes keeps text after a bare attribution visible for linting.
func MaskDraftReplyQuotes(body string) string {
	return maskReplyQuotes(body, quotedHeaderStart)
}

func maskReplyQuotes(body string, start *regexp.Regexp) string {
	return dropReplyQuotes(body, start, func(quote string) string {
		masked := []byte(quote)
		for i, b := range masked {
			if b != '\r' && b != '\n' {
				masked[i] = ' '
			}
		}
		return string(masked)
	})
}

func dropReplyQuotes(body string, start *regexp.Regexp, drop func(string) string) string {
	body = quotedReply.ReplaceAllStringFunc(body, drop)
	if loc := start.FindStringIndex(body); loc != nil {
		body = body[:loc[0]] + drop(body[loc[0]:])
	}
	return quotedLine.ReplaceAllStringFunc(body, drop)
}
