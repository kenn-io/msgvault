package preprocess

// IMPORTANT: any change in this file that would shift Preprocess()'s
// output for an unchanged Config (new regex, modified
// existing regex, new entry in trackingParams, new default-on
// transform) MUST be paired with a bump of preprocessVersion in
// internal/vector/config.go. That constant feeds the generation
// fingerprint so flipping it forces operators to --full-rebuild rather
// than silently embedding new messages under a different policy from
// the already-active vectors.

import (
	"html"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Config controls pre-embedding transformations.
//
// MaxBodyRunes, when > 0, applies a rune-count cap on the body
// *between* the cheap pollution-removal pass (CRLF normalize +
// StripBase64) and the heavier regex transforms (StripHTML,
// StripURLTracking, quote/signature, whitespace collapse). The
// ordering matters: a body whose first megabyte is an inline base64
// PNG would be capped to "just the base64" if the cap fired on raw
// input, losing every meaningful word that follows the blob. Doing
// the cheap strip first reclaims that space for the prose tail
// before the cap looks at the result.
type Config struct {
	StripQuotes        bool
	StripSignatures    bool
	StripHTML          bool
	StripBase64        bool
	StripURLTracking   bool
	CollapseWhitespace bool
	MaxBodyRunes       int
}

const (
	// maxSignatureLines and maxSignatureRunes bound how much text following
	// a "--" delimiter is treated as a signature rather than message content
	// (such as a plain-text digest section or an unrecognized forwarded block).
	maxSignatureLines = 12
	maxSignatureRunes = 600
)

var (
	// reReplyPreamble matches "On <date>, <name> wrote:" followed by quoted lines.
	reReplyPreamble = regexp.MustCompile(`(?m)^On [^\n]+wrote:\s*\n(?:>+[ \t]?.*\n?)+`)
	// reQuoteLine matches standalone quoted lines.
	reQuoteLine = regexp.MustCompile(`(?m)^>+[ \t]?.*\n?`)

	// reSigDelimLine matches a standalone signature delimiter line "\n-- \n"
	// (or "\n--\n") with optional horizontal whitespace after "--".
	reSigDelimLine = regexp.MustCompile(`\n--[ \t]*\n`)

	// reForwardedHeader matches the start of a forwarded or quoted-original
	// message that may appear below a sender's signature (Thunderbird, Gmail,
	// Apple Mail, Outlook, and header-block forwards).
	reForwardedHeader = regexp.MustCompile(`(?im)^[ \t]*(?:` +
		`-{2,}[ \t]*(?:forwarded message|original message|begin forwarded message)\b[^\n]*` +
		`|begin forwarded message:[ \t]*$` +
		`|(?:\*from:\*|from:)[ \t]+\S[^\n]*\n[ \t]*(?:\*(?:sent|date|subject|to):\*|(?:sent|date|subject|to):)[ \t]+\S` +
		`|(?:\*subject:\*|subject:)[ \t]+\S[^\n]*\n[ \t]*(?:\*(?:date|from|to):\*|(?:date|from|to):)[ \t]+\S` +
		`)`)

	// reStyleBlock and reScriptBlock match <style>...</style> and
	// <script>...</script> including their CSS/JS contents. Applied
	// before the generic HTML-tag stripper so the wrapped contents do
	// not survive to be embedded as gibberish. (?is) = case-insensitive
	// + dotall so the body can span newlines.
	reStyleBlock  = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reScriptBlock = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	// reDataURI matches data:...;base64,XXXX blobs (typically inline
	// images that leaked into body_text). These can be tens of KB each
	// and contribute zero semantic value to an email's vector. The
	// {0,128} content-type cap is defensive; the base64 trailing chunk
	// is greedy to remove the whole payload. (?i) for the case-insensitive
	// `data:` / `base64` tokens per RFC 2397.
	reDataURI = regexp.MustCompile(`(?i)data:[a-zA-Z0-9./+\-]{0,128};base64,[A-Za-z0-9+/]+={0,2}`)

	// reURL matches an http(s) URL up to the next whitespace, quote, or
	// angle bracket. Used as the seed for tracking-param stripping; the
	// real parsing happens via net/url.
	reURL = regexp.MustCompile(`https?://[^\s"'<>)]+`)

	// trackingParams is the set of query-string keys that exist purely
	// for analytics/attribution and carry no semantic content for a
	// search corpus. Stripping them collapses 30 visually-distinct copies
	// of the same campaign URL into one canonical URL.
	trackingParams = map[string]bool{
		"utm_source": true, "utm_medium": true, "utm_campaign": true,
		"utm_term": true, "utm_content": true, "utm_id": true,
		"utm_name": true, "utm_brand": true, "utm_social": true,
		"fbclid": true, "gclid": true, "dclid": true, "gbraid": true,
		"wbraid": true, "msclkid": true, "yclid": true, "twclid": true,
		"mc_cid": true, "mc_eid": true, "ml_subscriber": true,
		// Keys are stored lowercase because the lookup at the call site
		// normalises the query-param name to lowercase first (so
		// "?HsCtaTracking=" matches the same key as "?hsctatracking=").
		"_hsenc": true, "_hsmi": true, "hsctatracking": true,
		"vero_conv": true, "vero_id": true, "ck_subscriber_id": true,
		"_branch_match_id": true, "ref": true, "ref_src": true,
		"s_cid": true, "icid": true, "spm": true,
	}

	// reTrailingHWS strips trailing horizontal whitespace at end of
	// each line. Run before reMultiNewline so a "\n  \n" sequence (a
	// blank line that happens to contain spaces) collapses with its
	// neighbours.
	reTrailingHWS = regexp.MustCompile(`(?m)[ \t]+$`)
	// reMultiNewline collapses 3+ consecutive newlines to two. Two
	// preserves paragraph breaks; more is purely whitespace bloat from
	// HTML→text conversion.
	reMultiNewline = regexp.MustCompile(`\n{3,}`)
	// reHorizontalRun collapses runs of spaces/tabs to a single space.
	// Stops at newlines so indentation across lines is unaffected.
	reHorizontalRun = regexp.MustCompile(`[ \t]{2,}`)
)

// Preprocess produces the string fed to the embedder. It optionally strips
// reply quotes and signature blocks, trims whitespace, prepends a
// "Subject: <subject>\n\n" prefix when subject is non-empty, and truncates
// the result to maxChars runes (not bytes — embedders count characters, and
// a byte-based cap would shortchange multi-byte scripts like CJK). Returns
// the preprocessed string and a boolean indicating whether truncation
// occurred. A maxChars value <= 0 disables truncation.
func Preprocess(subject, body string, maxChars int, cfg Config) (string, bool) {
	// Normalize CRLF → LF up front so the line-oriented regexes below
	// (reTrailingHWS, reMultiNewline) and the [ \t] horizontal-whitespace
	// matchers behave the same regardless of mail-client line endings.
	s := strings.ReplaceAll(body, "\r\n", "\n")
	// Strip base64 / data: URIs before HTML so an oversized
	// `<img src="data:image/...;base64,...">` (which can exceed
	// stripHTMLTags' attribute value bound and slip past it) loses its
	// payload first, leaving a small enough tag for stripHTMLTags to
	// then sweep up. This pass is also "cheap pollution removal"
	// relative to MaxBodyRunes — by running it before the cap, a
	// body whose noise dominates the first megabyte gets its prose
	// tail preserved instead of chopped off with the blob.
	if cfg.StripBase64 {
		// Avoid the regex scan and its output copies on ordinary text.
		// Keep the full matcher for candidates: its case folding includes
		// non-ASCII MIME/payload characters such as Kelvin sign and long s.
		if containsDataScheme(s) {
			s = reDataURI.ReplaceAllString(s, " ")
		}
		s = stripBase64Runs(s, minBase64Run, false)
		s = stripBase64Runs(s, minBase64RunWithSlash, true)
	}
	bodyTruncated := false
	if cfg.MaxBodyRunes > 0 {
		walked := 0
		for i := range s {
			if walked >= cfg.MaxBodyRunes {
				s = s[:i]
				bodyTruncated = true
				break
			}
			walked++
		}
	}
	if cfg.StripHTML {
		s = reStyleBlock.ReplaceAllString(s, " ")
		s = reScriptBlock.ReplaceAllString(s, " ")
		s = stripHTMLTags(s)
		s = html.UnescapeString(s)
	}
	if cfg.StripURLTracking {
		s = stripTrackingParams(s)
	}
	if cfg.StripQuotes {
		s = reReplyPreamble.ReplaceAllString(s, "")
		s = reQuoteLine.ReplaceAllString(s, "")
	}
	if cfg.StripSignatures {
		s = stripSignatures(s)
	}
	if cfg.CollapseWhitespace {
		s = reTrailingHWS.ReplaceAllString(s, "")
		s = reHorizontalRun.ReplaceAllString(s, " ")
		s = reMultiNewline.ReplaceAllString(s, "\n\n")
	}
	s = strings.TrimSpace(s)

	var prefix string
	if subject != "" {
		prefix = "Subject: " + subject + "\n\n"
	}
	combined := prefix + s

	if maxChars <= 0 {
		return combined, bodyTruncated
	}
	// Fast path: if every byte is ASCII, len == rune count and we
	// can skip the scan. Otherwise walk runes forward to find the
	// cut point at rune boundary maxChars.
	if len(combined) <= maxChars {
		return combined, bodyTruncated
	}
	byteOffset, runes := 0, 0
	for byteOffset < len(combined) && runes < maxChars {
		_, size := utf8.DecodeRuneInString(combined[byteOffset:])
		byteOffset += size
		runes++
	}
	if runes < maxChars {
		// Fewer runes than the cap — nothing to truncate.
		return combined, bodyTruncated
	}
	if byteOffset == len(combined) {
		// Exactly maxChars runes and no more — no truncation.
		return combined, bodyTruncated
	}
	return combined[:byteOffset], true
}

// stripSignatures removes email signature blocks introduced by a standalone
// "--" line while keeping forwarded messages below a signature and plain-text
// digests that use "--" between sections.
func stripSignatures(s string) string {
	if !strings.Contains(s, "\n--") {
		return s
	}
	delims := reSigDelimLine.FindAllStringIndex(s, -1)
	if len(delims) == 0 {
		return s
	}

	var out strings.Builder
	pos := 0
	stripped := false
	sawBareSectionDivider := false

	for i := range delims {
		dStart, dEnd := delims[i][0], delims[i][1]
		if dStart < pos {
			continue
		}
		isBare := strings.Trim(s[dStart:dEnd], "\n") == "--"

		fwdLoc := reForwardedHeader.FindStringIndex(s[dEnd:])
		if fwdLoc != nil {
			fwdAbs := dEnd + fwdLoc[0]
			if i+1 < len(delims) && delims[i+1][0] < fwdAbs {
				if isBare {
					sawBareSectionDivider = true
				}
				continue
			}
			if !isSignatureBlock(s[dEnd:fwdAbs]) {
				if isBare {
					sawBareSectionDivider = true
				}
				continue
			}
			out.WriteString(s[pos:dStart])
			if out.Len() > 0 {
				if strings.HasSuffix(s[pos:dStart], "\n") {
					out.WriteByte('\n')
				} else {
					out.WriteString("\n\n")
				}
			}
			pos = fwdAbs
			stripped = true
			continue
		}

		// Another delimiter follows with no forwarded header between them, so
		// this delimiter separates sections rather than starting a trailing signature.
		if i+1 < len(delims) {
			if isBare {
				sawBareSectionDivider = true
			}
			continue
		}
		if isBare && sawBareSectionDivider {
			continue
		}
		if !isSignatureBlock(s[dEnd:]) {
			continue
		}
		out.WriteString(s[pos:dStart])
		pos = len(s)
		stripped = true
		break
	}

	if !stripped {
		return s
	}
	out.WriteString(s[pos:])
	return out.String()
}

func isSignatureBlock(block string) bool {
	trimmed := strings.TrimSpace(block)
	if utf8.RuneCountInString(trimmed) > maxSignatureRunes {
		return false
	}
	nonEmpty := 0
	for line := range strings.SplitSeq(trimmed, "\n") {
		if strings.TrimSpace(line) != "" {
			nonEmpty++
			if nonEmpty > maxSignatureLines {
				return false
			}
		}
	}
	return true
}

// stripTrackingParams rewrites every http(s) URL in s, removing any query
// parameter whose key is in trackingParams. Non-URL text is untouched.
// Malformed URLs are returned as-is so we never lose user content to a
// parse failure.
func stripTrackingParams(s string) string {
	return reURL.ReplaceAllStringFunc(s, func(raw string) string {
		// Trailing punctuation ("...visit https://x.com/path.") is
		// common in prose. Peel it off so net/url doesn't reject the
		// URL, then re-attach. We only peel chars that are never
		// valid as the final character of a URL.
		full := raw
		raw = strings.TrimRight(raw, ".,;:!?)]")
		trailing := full[len(raw):]
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return raw + trailing
		}
		q := u.Query()
		dropped := false
		for k := range q {
			if trackingParams[strings.ToLower(k)] {
				q.Del(k)
				dropped = true
			}
		}
		if !dropped {
			return raw + trailing
		}
		u.RawQuery = q.Encode()
		return u.String() + trailing
	})
}
