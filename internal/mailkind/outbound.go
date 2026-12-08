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

// outboundNormalize prepares evidence for the local cue check.
func outboundNormalize(value string) string {
	value = norm.NFKC.String(strings.ToValidUTF8(value, ""))
	var b strings.Builder
	for _, r := range value {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		case invisible(r):
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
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
		block := n.Type == html.ElementNode && (slices.Contains(htmlBlocks, n.Data) || n.Data == "br")
		if block {
			b.WriteByte('\n')
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
		if block {
			b.WriteByte('\n')
		}
	}
	walk(root)
	return b.String()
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
