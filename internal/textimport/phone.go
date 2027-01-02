package textimport

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

var e164 = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// ErrMissingCountryCode indicates a national phone number starting with '0'
// could not be resolved to E.164 without a valid country calling code.
var ErrMissingCountryCode = errors.New("phone number starts with 0 and needs a country code")

// IsE164 reports whether phone is already written in E.164 format.
func IsE164(phone string) bool {
	return e164.MatchString(phone)
}

// NormalizePhone normalizes a phone number to E.164 format.
// Returns an error for inputs that are not phone numbers (emails,
// short codes, system identifiers) or national numbers with a leading
// zero that lack a country code.
func NormalizePhone(raw string) (string, error) {
	return normalizePhone(raw, "", false)
}

// NormalizePhoneWithCallingCode normalizes a phone number to E.164 format,
// using callingCode (for example "44") to expand national numbers that start
// with a single leading 0 (for example "07700900123" -> "+447700900123").
// Explicit "+" and "00" international numbers keep their own country code.
func NormalizePhoneWithCallingCode(raw, callingCode string) (string, error) {
	return normalizePhone(raw, callingCode, false)
}

// NormalizePhoneForCountry normalizes a phone number using a per-number ISO
// 3166-1 alpha-2 country code (for example "gb" -> "+44"). When the country is
// known, numbers without an explicit "+" or "00" prefix are resolved within
// that country.
func NormalizePhoneForCountry(raw, isoCountry string) (string, error) {
	callingCode := CallingCodeForCountry(isoCountry)
	if callingCode == "" {
		return NormalizePhone(raw)
	}
	return normalizePhone(raw, callingCode, true)
}

func normalizePhone(raw, callingCode string, applyCountryToBare bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty input")
	}
	// Reject email addresses
	if strings.Contains(raw, "@") {
		return "", fmt.Errorf("not a phone number: %q", raw)
	}

	// Strip trunk prefix (0) after a country code, e.g. "+44 (0)7700" → "+44 7700".
	// Keep a leading "(0)" (e.g. "(0)20 7946 0958") so it is recognized as a
	// national number starting with 0 rather than a 10-digit US number.
	cleaned := raw
	if strings.Index(raw, "(0)") > 0 {
		cleaned = strings.ReplaceAll(raw, "(0)", "")
	}

	// Collect digits and any leading '+'; reject embedded '+' (e.g. "1+555...")
	var b strings.Builder
	leadingPlus := false
	for i, r := range cleaned {
		switch {
		case r == '+' && i == 0:
			leadingPlus = true
		case r == '+':
			return "", fmt.Errorf("embedded '+' in phone number: %q", raw)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case unicode.IsDigit(r) || unicode.IsLetter(r):
			// A sender can choose a name such as "X5551234567". Without the
			// letter it would be somebody's number.
			return "", fmt.Errorf("not a phone number: %q", raw)
		}
	}
	justDigits := b.String()

	if justDigits == "" {
		return "", fmt.Errorf("no digits in input: %q", raw)
	}

	var digits string
	switch {
	case leadingPlus:
		digits = "+" + justDigits
	case strings.HasPrefix(justDigits, "00"):
		// International 00-prefix → replace with +
		digits = "+" + justDigits[2:]
	case strings.HasPrefix(justDigits, "0"):
		// Leading single 0 is a national trunk prefix (e.g. UK 020..., DE 030...,
		// AU 04..., HU 06...), never a valid E.164 country code.
		if callingCode == "" {
			return "", fmt.Errorf("%w: %q (for example +44...)", ErrMissingCountryCode, raw)
		}
		subscriber, ok := resolveNationalLeadingZero(callingCode, justDigits)
		if !ok {
			if len(justDigits) < 7 {
				return "", fmt.Errorf("too short for phone number: %q", raw)
			}
			return "", fmt.Errorf("%w for calling code +%s: %q", ErrMissingCountryCode, callingCode, raw)
		}
		digits = "+" + callingCode + subscriber
	case applyCountryToBare && callingCode != "":
		if len(justDigits) < 7 {
			return "", fmt.Errorf("too short for phone number: %q", raw)
		}
		switch {
		case callingCode == "1" && len(justDigits) == 10:
			digits = "+1" + justDigits
		case bareHasCallingCode(callingCode, justDigits):
			digits = "+" + justDigits
		case len(justDigits)+len(callingCode) <= 15:
			digits = "+" + callingCode + justDigits
		default:
			digits = "+" + justDigits
		}
	case len(justDigits) == 10:
		// Assume US country code
		digits = "+1" + justDigits
	default:
		// Everything else (incl. 11-digit US "1NNN..." and fully-qualified
		// international without "+") is treated as already country-coded.
		digits = "+" + justDigits
	}

	// Validate length and leading digit against ITU-T E.164.
	finalDigits := digits[1:] // strip leading '+'
	if len(finalDigits) < 7 {
		return "", fmt.Errorf("too short for phone number: %q", raw)
	}
	// E.164 max is 15 digits (country code + subscriber)
	if len(finalDigits) > 15 {
		return "", fmt.Errorf("too long for E.164 (max 15 digits): %q", raw)
	}
	if strings.HasPrefix(finalDigits, "0") {
		return "", fmt.Errorf("invalid E.164 country code (cannot start with 0): %q", raw)
	}

	return digits, nil
}

type AddressKind string

const (
	AddressPhone AddressKind = "phone"
	AddressRaw   AddressKind = "raw"
)

type AddressNormalization struct {
	Kind  AddressKind
	Value string
}

func NormalizeAddress(raw string) AddressNormalization {
	return NormalizeAddressWithCallingCode(raw, "")
}

func NormalizeAddressWithCallingCode(raw, callingCode string) AddressNormalization {
	phone, err := NormalizePhoneWithCallingCode(raw, callingCode)
	if err == nil && phone != "" {
		return AddressNormalization{Kind: AddressPhone, Value: phone}
	}
	return AddressNormalization{Kind: AddressRaw, Value: strings.TrimSpace(raw)}
}
