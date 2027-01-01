package fbmessenger

import (
	"crypto/sha1" //nolint:gosec // used as a non-crypto fingerprint, not for authentication
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/mime"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Domain is the synthetic domain used for all Facebook Messenger participants.
const Domain = "facebook.messenger"

// Slug normalizes a Facebook display name into a deterministic ASCII slug
// usable as the local-part of a synthetic email address. Diacritics are
// stripped via NFKD + combining-mark removal; runs of non-alphanumerics
// collapse to a single dot; leading and trailing dots are trimmed.
// Returns an empty string when no ASCII-foldable letters or digits remain.
func Slug(name string) string {
	slug, _ := slugAndDropped(name)
	return slug
}

func slugAndDropped(name string) (string, bool) {
	t := transform.Chain(norm.NFKD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	folded, _, err := transform.String(t, name)
	if err != nil {
		folded = name
	}
	var b strings.Builder
	prevDot := true
	droppedNonASCII := false
	for _, r := range folded {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + 32)
			prevDot = false
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDot = false
		default:
			if r > 0x7F && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
				droppedNonASCII = true
			}
			if !prevDot {
				b.WriteByte('.')
				prevDot = true
			}
		}
	}
	return strings.Trim(b.String(), "."), droppedNonASCII
}

// Address returns a deterministic synthetic mime.Address for the given
// Facebook display name. The name is preserved verbatim; the email
// local-part is Slug(name), appending a short deterministic hash when
// non-ASCII letters or digits were discarded by ASCII folding, or falling
// back to "user.<8-hex-sha1>" when the slug is empty.
func Address(name string) mime.Address {
	local, droppedNonASCII := slugAndDropped(name)
	switch {
	case local == "":
		sum := sha1.Sum([]byte(name)) //nolint:gosec // deterministic synthetic suffix, not authentication
		local = "user." + hex.EncodeToString(sum[:4])
	case droppedNonASCII:
		normalized := strings.TrimSpace(norm.NFC.String(name))
		sum := sha1.Sum([]byte(normalized)) //nolint:gosec // deterministic synthetic suffix, not authentication
		local = local + "." + hex.EncodeToString(sum[:4])
	}
	return mime.Address{
		Name:   name,
		Email:  local + "@" + Domain,
		Domain: Domain,
	}
}

// legacyAddress returns the pre-hash synthetic address for mixed-script names
// (where non-ASCII letters/digits were dropped by ASCII folding without a hash
// suffix). For names without dropped non-ASCII characters it equals Address.
func legacyAddress(name string) mime.Address {
	local, droppedNonASCII := slugAndDropped(name)
	if local == "" || !droppedNonASCII {
		return Address(name)
	}
	return mime.Address{
		Name:   name,
		Email:  local + "@" + Domain,
		Domain: Domain,
	}
}

// legacyMixedScriptEmail returns the unhashed "<base>@facebook.messenger"
// email if email has the form "<base>.<8-hex>@facebook.messenger" with a
// non-empty base other than "user".
func legacyMixedScriptEmail(email string) (string, bool) {
	local, ok := strings.CutSuffix(strings.ToLower(email), "@"+Domain)
	if !ok {
		return "", false
	}
	dot := strings.LastIndexByte(local, '.')
	if dot <= 0 {
		return "", false
	}
	base, suffix := local[:dot], local[dot+1:]
	if base == "user" || len(suffix) != 8 {
		return "", false
	}
	for i := range len(suffix) {
		c := suffix[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return base + "@" + Domain, true
}

func isRequestSection(section string) bool {
	return section == "message_requests" || section == "filtered_threads"
}

// threadAddress returns the address of name in a thread. Anybody can write a
// message request under any name, so the senders of requests and filtered
// messages get an address of their own thread. Elsewhere the name is all that
// the export has to tell that two threads are with the same person.
func threadAddress(td ThreadDir, name, meLocal string) mime.Address {
	address := Address(name)
	if StripDomain(address.Email) == meLocal || !isRequestSection(td.Section) {
		return address
	}
	address.Email = requestEmail(td, address.Email)
	return address
}

func legacyThreadAddress(td ThreadDir, name string) mime.Address {
	address := legacyAddress(name)
	if !isRequestSection(td.Section) {
		return address
	}
	address.Email = requestEmail(td, address.Email)
	return address
}

// requestMark separates the name from the thread. A slug never contains a dash.
const requestMark = ".request-"

func requestEmail(td ThreadDir, email string) string {
	sum := sha256.Sum256([]byte(td.Section + "/" + td.Name))
	return StripDomain(email) + requestMark + hex.EncodeToString(sum[:4]) + "@" + Domain
}

// DecodeMojibake reverses Facebook DYI JSON's well-known Latin-1-over-UTF-8
// encoding. Facebook's JSON exporter writes UTF-8 bytes as if they were
// Latin-1 code points, so "café" (UTF-8: 0x63 0x61 0x66 0xC3 0xA9) becomes
// the JSON string "caf\u00c3\u00a9". This function re-interprets those
// Latin-1 code points as raw bytes and checks whether the result is valid
// UTF-8. If not (or if the input contains runes above U+00FF), the original
// string is returned unchanged.
func DecodeMojibake(s string) string {
	buf := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF {
			return s
		}
		buf = append(buf, byte(r)) //nolint:gosec // bounded above by r <= 0xFF
	}
	decoded := string(buf)
	if !utf8.ValidString(decoded) {
		return s
	}
	return decoded
}

// StripDomain returns the local part of a synthetic "<slug>@facebook.messenger"
// email. If the input lacks the expected domain suffix, it is returned as-is.
func StripDomain(email string) string {
	suffix := "@" + Domain
	if before, ok := strings.CutSuffix(email, suffix); ok {
		return before
	}
	return email
}
