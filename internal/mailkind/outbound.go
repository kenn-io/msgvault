package mailkind

import (
	"mime"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/verification"
	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"
)

// BuildPacket runs these stages, in order, on every string the provider
// request carries, after HTML layout and quote and signature trimming:
//
//  1. outboundNormalize, once and first.
//  2. hasSecretCue and verification.Is on the normalized text; a hit makes
//     the message ineligible. Every evidence field is also checked for cues.
//  3. maskOutbound, then whitespace joined.
//  4. Truncation.
//  5. outboundClean, an invariant on the final packet that does not rely on
//     the masks; a miss makes the message ineligible.

// outboundNormalize decodes leftover HTML entities, makes the text valid
// UTF-8, applies NFKC, drops invisible characters, maps every decimal digit to
// ASCII, and collapses whitespace. Line breaks are kept, one per run, so the
// masks can recognize a link wrapped onto the next line.
func outboundNormalize(value string) string {
	value = strings.ToValidUTF8(value, "")
	// Double-escaped entities decode in later rounds; the bound stops a loop.
	for range 4 {
		decoded := html.UnescapeString(value)
		if decoded == value {
			break
		}
		value = decoded
	}
	value = norm.NFKC.String(strings.ToValidUTF8(value, ""))
	var b strings.Builder
	for _, r := range value {
		switch {
		case r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029:
			b.WriteByte('\n')
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case unicode.Is(unicode.Pd, r):
			b.WriteByte('-')
		case invisible(r):
		case unicode.IsDigit(r):
			b.WriteRune('0' + digitValue(r))
		default:
			b.WriteRune(r)
		}
	}
	var lines []string
	for line := range strings.SplitSeq(b.String(), "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// invisible reports characters that render as nothing or only decorate
// another: controls, format characters (zero-width, bidi, soft hyphen, tags),
// enclosing marks such as the keycap, variation selectors, the combining
// grapheme joiner, Mongolian free variation selectors, and blank fillers.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Me) || r == 0x034F || r >= 0x180B && r <= 0x180F ||
		r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0000 && r <= 0xE007F || r >= 0xE0100 && r <= 0xE01EF ||
		r == 0x115F || r == 0x1160 || r == 0x3164 || r == 0xFFA0 || r == 0x2800
}

// digitValue returns a decimal digit's value. Unicode encodes every decimal
// digit set as runs of ten starting at zero.
func digitValue(r rune) rune {
	start := r
	for start > 0 && unicode.IsDigit(start-1) {
		start--
	}
	return (r - start) % 10
}

// cueGap allows any punctuation, symbols or spaces between the words of a cue.
const cueGap = `[\s\p{P}\p{S}]*`

// secretCue matches words that announce a secret. Transactional
// classification does not need messages that carry one.
var secretCue = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:` +
	`(?:verification|verify|security|confirmation|confirm|login|log` + cueGap + `in|sign` + cueGap + `in|one` + cueGap + `time|` +
	`backup|recovery|access|auth|authentication|2fa|mfa|otp)` + cueGap + `(?:codes?|pins?|passcodes?|passwords?|keys?|tokens?)|` +
	`passcodes?|passwords?|passphrases?|passwd|pwd|pins?|cvvs?|cvc|2fa|mfa|otps?|` +
	`api` + cueGap + `(?:keys?|tokens?)|(?:access|auth|bearer|refresh|session)` + cueGap + `tokens?|` +
	`client` + cueGap + `secrets?|secret` + cueGap + `keys?|(?:recovery|seed)` + cueGap + `phrases?|` +
	`kennw[oö]rt(?:er)?|passw[oö]rt(?:er)?|contrase[nñ]as?|mots?` + cueGap + `de` + cueGap + `passe|senhas?|wachtwoord(?:en)?|` +
	`c[oó]digos?` + cueGap + `de` + cueGap + `(?:verificaci[oó]n|seguridad|acceso|confirmaci[oó]n|verifica[cç][aã]o|seguran[cç]a)|` +
	`codes?` + cueGap + `de` + cueGap + `(?:v[eé]rification|s[eé]curit[eé]|confirmation|connexion)|` +
	`codice` + cueGap + `di` + cueGap + `(?:verifica|sicurezza|accesso)|` +
	`(?:best[aä]tigungs|sicherheits|verifizierungs|einmal|anmelde)codes?)(?:$|[^\pL\pN])`)

// bareCode finds "code" or "codes" as a word, with the word before it when
// that word makes it an ordinary code: a promo, discount, coupon, zip,
// postal, dress, source, QR or bar code.
var bareCode = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:(promo|discount|coupon|zip|postal|dress|source|qr|bar)` + cueGap + `)?codes?`)

// hasSecretCue reports a word that announces a secret, anywhere in value:
// one of secretCue's, or a bare "code" or "codes" that is not an ordinary
// code. What follows the cue does not matter.
func hasSecretCue(value string) bool {
	if secretCue.MatchString(value) {
		return true
	}
	for _, m := range bareCode.FindAllStringSubmatchIndex(value, -1) {
		next, _ := utf8.DecodeRuneInString(value[m[1]:])
		if m[2] < 0 && (m[1] == len(value) || !unicode.In(next, unicode.L, unicode.N)) {
			return true
		}
	}
	return false
}

// evidenceHasCue checks every evidence field for a secret cue, including the
// fields the packet never carries: a cue anywhere makes the message ineligible.
func evidenceHasCue(content verification.Content) bool {
	fields := append([]string{content.Subject, content.Snippet, content.Text, content.Title, htmlAllText(content.HTML)}, content.Filenames...)
	return slices.ContainsFunc(fields, func(field string) bool { return hasSecretCue(outboundNormalize(field)) })
}

// htmlAllText is every text node of an HTML body, including the title and
// quoted history, but not scripts or styles.
func htmlAllText(body string) string {
	if body == "" {
		return ""
	}
	root, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return body
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style") {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			b.WriteByte('\n')
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return b.String()
}

// outboundHasCredential runs the credential checks on what the request
// carries: secret cues and verification.Is on the normalized subject and
// excerpt, before masking and shortening, and verification.Is on the final
// packet strings.
func outboundHasCredential(packet Packet, subject, excerpt string) bool {
	if hasSecretCue(subject) || hasSecretCue(excerpt) {
		return true
	}
	values := []string{packet.SenderDomain, packet.Subject, packet.Excerpt}
	for mediaType := range packet.Attachments {
		values = append(values, mediaType)
	}
	return verification.Is(verification.Content{Subject: subject, Text: excerpt, Filenames: values})
}

const (
	label      = `[\pL\pN](?:[\pL\pN\pM-]*[\pL\pN\pM])?`
	dottedHost = label + `(?:\.` + label + `)+`
	localPart  = `(?:"(?:[^"\\]|\\.)+"|[^\s@<>()\[\]"\\,;:]+)`
	dotWord    = `(?:\.|\s*\[\s*dot\s*\]\s*|\s*\(\s*dot\s*\)\s*|\s*\{\s*dot\s*\}\s*)`
)

var (
	// URLs run to the next space, quotes included.
	urlInText   = regexp.MustCompile(`(?i)(?:(?:[a-z][a-z0-9+.-]*://|//|mailto:|www\.)[^\s<>]+|` + dottedHost + `(?::[0-9]+)?[/?#][^\s<>]*)`)
	emailInText = regexp.MustCompile(`(?i)` + localPart + `@((?:\[[^\]\s]+\])|(?:[\pL\pN](?:[\pL\pN\pM.-]*[\pL\pN\pM])?))`)
	// spacedEmail has spaces around "@" and a dotted host.
	spacedEmail = regexp.MustCompile(`(?i)` + localPart + `(?:\s+@\s*|\s*@\s+)(` + dottedHost + `)`)
	// obfuscatedEmail matches "name [at] host [dot] tld" and "name at host dot tld".
	obfuscatedEmail = regexp.MustCompile(`(?i)[^\s@<>()\[\]"\\,;:]+(?:(?:\s*\[\s*at\s*\]\s*|\s*\(\s*at\s*\)\s*|\s*\{\s*at\s*\}\s*)` + label + `(?:` + dotWord + label + `)+|\s+at\s+` + label + `(?:\s+dot\s+` + label + `)*\s+dot\s+\pL+)`)
	linkToken       = regexp.MustCompile(`\S{16,}`)
	// relativeLink is a path or query without a host: "/a/b", "/r?t=x",
	// "?t=x", or "/" and six or more characters, after anything but a letter
	// or digit.
	// queryToken is any token carrying a query parameter: "r?t=x", "a&b=c".
	queryToken   = regexp.MustCompile(`\S*[?&][^\s=?&]+=\S*`)
	relativeLink = regexp.MustCompile(`(?:^|[^\pL\pN\pM_])(/\S*[/?#=&%]\S*|/\S{6,}|\?\S*=\S*)`)
	// linkChars mark a token as part of a link.
	linkChars  = "/?=&%#_~"
	handle     = regexp.MustCompile(`(^|\s)@[\pL\pN_]+`)
	loneAt     = regexp.MustCompile(`(^|\s)@(\s|$)`)
	ipv4       = regexp.MustCompile(`(?:^|[^0-9.])((?:[0-9]{1,3}\.){3}[0-9]{1,3})(?:$|[^0-9.])`)
	spaceToken = regexp.MustCompile(`\S+`)
	digitSpan  = regexp.MustCompile(`[0-9](?:[\s.\-/·()\pM:|_,]*[0-9])*`)
)

// maskOutbound masks normalized text. URLs, email addresses and link-like
// tokens go first so their parts are not masked piecemeal; then handles,
// IPv4 addresses, code-like tokens and digit spans.
func maskOutbound(value string) string {
	value = urlInText.ReplaceAllString(value, "[url]")
	value = emailInText.ReplaceAllStringFunc(value, func(match string) string {
		domain := emailInText.FindStringSubmatch(match)[1]
		if strings.HasPrefix(domain, "[") {
			return "[local]@[address]"
		}
		return "[local]@" + domain
	})
	value = spacedEmail.ReplaceAllStringFunc(value, func(match string) string {
		return "[local]@" + spacedEmail.FindStringSubmatch(match)[1]
	})
	value = obfuscatedEmail.ReplaceAllString(value, "[email]")
	value = linkToken.ReplaceAllStringFunc(value, func(token string) string {
		if strings.ContainsAny(token, "/?=&%#") {
			return "[url]"
		}
		return token
	})
	value = relativeLink.ReplaceAllStringFunc(value, func(match string) string {
		return strings.Replace(match, relativeLink.FindStringSubmatch(match)[1], "[url]", 1)
	})
	value = queryToken.ReplaceAllString(value, "[url]")
	value = maskLinkTails(value)
	value = handle.ReplaceAllString(value, "$1@[handle]")
	value = loneAt.ReplaceAllString(value, "${1}at$2")
	value = ipv4.ReplaceAllStringFunc(value, func(match string) string {
		return strings.Replace(match, ipv4.FindStringSubmatch(match)[1], "[ip]", 1)
	})
	value = spaceToken.ReplaceAllStringFunc(value, func(token string) string {
		if codeLike(token) {
			return "[code]"
		}
		return token
	})
	return digitSpan.ReplaceAllStringFunc(value, func(span string) string {
		if digitCount(span) >= 4 {
			return "[digits]"
		}
		return span
	})
}

// maskLinkTails folds a link's tails into its "[url]" in one forward pass: a
// token after "[url]" with link characters or digits, or the first token of
// the next line after a "[url]" that ends a line, as when a link wraps over
// several lines.
// Adjacent placeholders merge, so a tail is checked after the last of them.
func maskLinkTails(value string) string {
	var b strings.Builder
	afterURL, last := false, 0
	for _, bounds := range spaceToken.FindAllStringIndex(value, -1) {
		sep, token := value[last:bounds[0]], value[bounds[0]:bounds[1]]
		last = bounds[1]
		tail := token == "[url]" || strings.ContainsAny(token, "0123456789"+linkChars) || strings.Contains(sep, "\n")
		if afterURL && tail {
			continue
		}
		b.WriteString(sep)
		b.WriteString(token)
		afterURL = strings.HasSuffix(token, "[url]")
	}
	b.WriteString(value[last:])
	return b.String()
}

// boundedMasked masks normalized text, joins its lines and spaces, then
// shortens it to limit runes. It reports false when a link tail is left on
// the line after a "[url]". Joining only merges whitespace; outboundClean
// checks the result.
func boundedMasked(value string, limit int) (string, bool) {
	value = maskOutbound(value)
	// Lines are joined below, so a link tail left on the next line is
	// caught here: a mask miss makes the message ineligible.
	if lineTail.MatchString(value) {
		return "", false
	}
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit])
	}
	return value, true
}

// lineTail is a token on the line after a "[url]" that ends a line.
var lineTail = regexp.MustCompile(`\[url\][ \t]*\n[ \t]*\S`)

// codeLike reports a token that may be a code: four or more letters and
// digits mixing both, or five or more whose letters are all uppercase.
func codeLike(token string) bool {
	letters, digits := 0, 0
	for _, r := range token {
		switch {
		case unicode.IsLetter(r):
			letters++
		case unicode.IsDigit(r):
			digits++
		}
	}
	return letters+digits >= 4 && letters > 0 && digits > 0 || letters+digits >= 5 && allUpper(token)
}

// allUpper reports whether token has letters and all of them are uppercase.
// Scripts without case, such as Han, never qualify.
func allUpper(token string) bool {
	return strings.ContainsFunc(token, unicode.IsLetter) && !strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsLetter(r) && !unicode.IsUpper(r)
	})
}

func digitCount(value string) int {
	count := 0
	for _, r := range value {
		if r >= '0' && r <= '9' {
			count++
		}
	}
	return count
}

// outboundClean is the final invariant on the built packet. It does not rely
// on the masks: the subject and excerpt carry no "@" outside "[local]@" and
// "@[handle]", no "://" or "www.", no four digits across separators, and no
// code-like token, no relative link, and no link tail after "[url]". The sender domain is a bare lowercase
// host, and every MIME type is on the allowlist.
func outboundClean(packet Packet) bool {
	for _, value := range []string{packet.Subject, packet.Excerpt} {
		lower := strings.ToLower(value)
		rest := strings.ReplaceAll(strings.ReplaceAll(value, "[local]@", ""), "@[handle]", "")
		if strings.Contains(rest, "@") || strings.Contains(lower, "://") || strings.Contains(lower, "www.") {
			return false
		}
		for _, span := range digitSpan.FindAllString(value, -1) {
			if digitCount(span) >= 4 {
				return false
			}
		}
		if slices.ContainsFunc(spaceToken.FindAllString(value, -1), codeLike) || relativeLink.MatchString(value) || queryToken.MatchString(value) {
			return false
		}
		tokens := strings.Fields(value)
		for i := 1; i < len(tokens); i++ {
			if strings.HasSuffix(tokens[i-1], "[url]") && strings.ContainsAny(tokens[i], linkChars) {
				return false
			}
		}
	}
	if strings.Trim(packet.SenderDomain, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" {
		return false
	}
	for mediaType := range packet.Attachments {
		if mediaType != otherMIMEType && !slices.Contains(allowedMIMETypes, mediaType) {
			return false
		}
	}
	return true
}

const otherMIMEType = "other"

// allowedMIMETypes are the attachment types the packet names; any other type
// is counted as "other".
var allowedMIMETypes = []string{
	"application/json", "application/msword", "application/octet-stream", "application/pdf",
	"application/pgp-signature", "application/pkcs7-signature", "application/vnd.ms-excel",
	"application/vnd.ms-powerpoint", "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document", "application/xml", "application/zip",
	"audio/mpeg", "image/gif", "image/heic", "image/jpeg", "image/png", "image/svg+xml", "image/webp",
	"message/rfc822", "text/calendar", "text/csv", "text/html", "text/plain", "video/mp4", "video/quicktime",
}

func packetMIMEType(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if mediaType = strings.ToLower(mediaType); err != nil || !slices.Contains(allowedMIMETypes, mediaType) {
		return otherMIMEType
	}
	return mediaType
}

// registrableDomain reduces a lowercase ASCII host to its registrable domain
// under the ICANN section of the public suffix list, such as "shop.example"
// for "mail.shop.example" and "github.io" for "alice.github.io": privately
// run suffixes would disclose a tenant name. A host that is itself a public
// suffix has none.
func registrableDomain(host string) string {
	labels := strings.Split(host, ".")
	if slices.Contains(labels, "") {
		return ""
	}
	suffix := 1 // an unlisted top-level domain is its own suffix
	for i := range labels {
		candidate := strings.Join(labels[i:], ".")
		if listed, icann := publicsuffix.PublicSuffix(candidate); icann && listed == candidate {
			suffix = len(labels) - i
			break
		}
	}
	if len(labels) <= suffix {
		return ""
	}
	return strings.Join(labels[len(labels)-suffix-1:], ".")
}
