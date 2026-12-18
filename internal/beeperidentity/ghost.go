package beeperidentity

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

// decodeParts consumes the entire canonical byte-length encoding. In
// particular, an opaque native ID may itself contain a length-prefixed suffix.
func decodeParts(value string, parts ...*string) bool {
	for i, part := range parts {
		size, rest, ok := strings.Cut(value, ":")
		n, err := strconv.Atoi(size)
		if !ok || err != nil || n < 0 || n > len(rest) || strconv.Itoa(n) != size {
			return false
		}
		*part, value = rest[:n], rest[n:]
		if i+1 < len(parts) {
			value, ok = strings.CutPrefix(value, ":")
			if !ok {
				return false
			}
		}
	}
	return value == ""
}

// Decode accepts only account-qualified Fallback anchors.
func Decode(value string) (account, userID string, ok bool) {
	body, found := strings.CutPrefix(value, Prefix+":")
	if !found || !decodeParts(body, &account, &userID) || account == "" || Fallback(account, userID) != value {
		return "", "", false
	}
	return account, userID, true
}

// DecodeProvider decodes the four fields written by store.ProviderIdentityKey.
func DecodeProvider(value string) (service, kind, scope, native string, ok bool) {
	body, found := strings.CutPrefix(value, "provider:")
	if !found || !decodeParts(body, &service, &kind, &scope, &native) || service == "" || kind == "" || native == "" {
		return "", "", "", "", false
	}
	return service, kind, scope, native, true
}

// GhostNetwork maps both generations of importer bridge slugs to a network.
// Opaque accounts can register the exact prefix as the service slug.
func GhostNetwork(token string) string {
	switch token {
	case "twitter", "sh-twitter":
		return "x"
	case "telegram", "sh-telegram":
		return "telegram"
	case "discordgo", "sh-discord":
		return "discord"
	case "facebookgo", "sh-meta":
		return "messenger"
	case "signal", "sh-signal":
		return "signal"
	}
	return ""
}

// ParseGhost returns a known network with an empty ID for a malformed ID on
// that network. No phone-based bridge contributes an identity.
func ParseGhost(userID string) (network, id string, ok bool) {
	local, _, found := SplitMatrixUserID(userID)
	if !found || strings.Contains(userID[1:], "@") ||
		strings.IndexFunc(userID, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", "", false
	}
	end := strings.LastIndexByte(local, '_')
	if end <= 0 {
		return "", "", false
	}
	token, id := local[:end], local[end+1:]
	if strings.HasPrefix(token, "_") {
		i := strings.LastIndexByte(token, '_')
		if i <= 1 || token[i+1:] != "signal" {
			return "", "", false
		}
		token = "signal"
	}
	network = GhostNetwork(token)
	switch network {
	case "":
		return "", "", false
	case "signal":
		if len(id) != 36 || uuid.Validate(id) != nil || id == uuid.Nil.String() {
			return "signal", "", false
		}
		return "signal", strings.ToLower(id), true
	}
	if strings.TrimLeft(id, "0") == "" || strings.Trim(id, "0123456789") != "" {
		return network, "", false
	}
	return network, id, true
}

// IsPhoneGhost is only for skip counts. Never turn a phone-shaped suffix
// into an identity or use it as evidence for a CardDAV binding.
func IsPhoneGhost(userID string) bool {
	local, _, ok := SplitMatrixUserID(userID)
	i := strings.LastIndexByte(local, '_')
	if !ok || i <= 0 {
		return false
	}
	token := local[:i]
	legacy := strings.HasPrefix(token, "_") && (strings.HasSuffix(token, "_imessagecloud") || strings.HasSuffix(token, "_signal"))
	if token != "imessagecloud" && token != "signal" && token != "sh-signal" && !legacy {
		return false
	}
	digits := strings.TrimPrefix(local[i+1:], "+")
	return digits != "" && strings.Trim(digits, "0123456789") == ""
}
