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
//     the message ineligible.
//  3. maskOutbound.
//  4. Truncation.
//  5. outboundClean, an invariant on the final packet that does not rely on
//     the masks; a miss makes the message ineligible.

// outboundNormalize decodes leftover HTML entities, makes the text valid
// UTF-8, applies NFKC, drops invisible characters, maps every decimal digit to
// ASCII, and collapses whitespace.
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
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case invisible(r):
		case unicode.IsDigit(r):
			b.WriteRune('0' + digitValue(r))
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// invisible reports characters that render as nothing: controls, format
// characters (zero-width, bidi, soft hyphen, tags), variation selectors, the
// combining grapheme joiner, Mongolian free variation selectors, and blank
// fillers.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf) || r == 0x034F || r >= 0x180B && r <= 0x180F ||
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
	`passcodes?|passwords?|passphrases?|pins?|cvvs?|cvc|2fa|mfa|otps?|api` + cueGap + `keys?|` +
	`(?:access|auth|bearer|refresh|session)` + cueGap + `tokens?)(?:$|[^\pL\pN])`)

func hasSecretCue(value string) bool {
	return secretCue.MatchString(value)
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
	label     = `[\pL\pN](?:[\pL\pN\pM-]*[\pL\pN\pM])?`
	localPart = `(?:"(?:[^"\\]|\\.)+"|[^\s@<>()\[\]"\\,;:]+)`
	dotWord   = `(?:\.|\s*\[\s*dot\s*\]\s*|\s*\(\s*dot\s*\)\s*|\s*\{\s*dot\s*\}\s*|\s+dot\s+)`
)

var (
	urlInText = regexp.MustCompile(`(?i)(?:(?:[a-z][a-z0-9+.-]*://|//|mailto:|www\.)[^\s<>"]+|(?:` + label + `\.)+` + label + `(?::[0-9]+)?[/?#][^\s<>"]*)`)
	// emailInText allows spaces around "@".
	emailInText = regexp.MustCompile(`(?i)` + localPart + `\s*@\s*((?:\[[^\]\s]+\])|(?:[\pL\pN](?:[\pL\pN\pM.-]*[\pL\pN\pM])?))`)
	// obfuscatedEmail matches "name [at] host [dot] tld" and its variants.
	obfuscatedEmail = regexp.MustCompile(`(?i)[^\s@<>()\[\]"\\,;:]+(?:\s*\[\s*at\s*\]\s*|\s*\(\s*at\s*\)\s*|\s*\{\s*at\s*\}\s*|\s+at\s+)` + label + `(?:` + dotWord + label + `)+`)
	linkToken       = regexp.MustCompile(`\S{16,}`)
	urlContinuation = regexp.MustCompile(`\[url\] (\S+)`)
	ipv4            = regexp.MustCompile(`(?:^|[^0-9.])((?:[0-9]{1,3}\.){3}[0-9]{1,3})(?:$|[^0-9.])`)
	wordToken       = regexp.MustCompile(`[\pL\pN\pM_]+`)
	digitSpan       = regexp.MustCompile(`[0-9](?:[\s.\-/·()\pM]*[0-9])*`)
)

// maskOutbound masks normalized text. URLs, email addresses and link-like
// tokens go first so their parts are not masked piecemeal; then IPv4
// addresses, letter-digit tokens and digit spans.
func maskOutbound(value string) string {
	value = urlInText.ReplaceAllString(value, "[url]")
	value = emailInText.ReplaceAllStringFunc(value, func(match string) string {
		domain := emailInText.FindStringSubmatch(match)[1]
		if strings.HasPrefix(domain, "[") {
			return "[local]@[address]"
		}
		return "[local]@" + domain
	})
	value = obfuscatedEmail.ReplaceAllString(value, "[email]")
	value = linkToken.ReplaceAllStringFunc(value, func(token string) string {
		if strings.ContainsAny(token, "/?=&%#") {
			return "[url]"
		}
		return token
	})
	// A URL wrapped onto the next line leaves its tail as the next token.
	value = urlContinuation.ReplaceAllStringFunc(value, func(match string) string {
		tail := urlContinuation.FindStringSubmatch(match)[1]
		if strings.ContainsAny(tail, "0123456789/?=&%#_~") {
			return "[url]"
		}
		return match
	})
	value = ipv4.ReplaceAllStringFunc(value, func(match string) string {
		address := ipv4.FindStringSubmatch(match)[1]
		return strings.Replace(match, address, "[ip]", 1)
	})
	value = wordToken.ReplaceAllStringFunc(value, func(token string) string {
		if letterDigitToken(token) {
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

// boundedMasked masks normalized text, then shortens it to limit runes.
func boundedMasked(value string, limit int) string {
	value = maskOutbound(value)
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit])
	}
	return value
}

func letterDigitToken(token string) bool {
	return utf8.RuneCountInString(token) >= 4 && strings.ContainsFunc(token, unicode.IsLetter) && strings.ContainsFunc(token, unicode.IsDigit)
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
// on the masks: the subject and excerpt carry no "@" outside "[local]@", no
// "://" or "www.", no four digits across separators, and no letter-digit token
// of four or more characters. The sender domain is a bare lowercase host, and
// every MIME type is on the allowlist.
func outboundClean(packet Packet) bool {
	for _, value := range []string{packet.Subject, packet.Excerpt} {
		lower := strings.ToLower(value)
		if strings.Contains(strings.ReplaceAll(value, "[local]@", ""), "@") || strings.Contains(lower, "://") || strings.Contains(lower, "www.") {
			return false
		}
		for _, span := range digitSpan.FindAllString(value, -1) {
			if digitCount(span) >= 4 {
				return false
			}
		}
		if slices.ContainsFunc(wordToken.FindAllString(value, -1), letterDigitToken) {
			return false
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

// registrableDomain reduces a lowercase ASCII host to its registrable domain,
// such as "shop.example" for "mail.shop.example". A host that is itself a
// public suffix has none.
func registrableDomain(host string) string {
	if host == "" {
		return ""
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return domain
}
