package textutil

import "regexp"

var e164Phone = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// IsE164Phone reports whether phone is already in international format.
func IsE164Phone(phone string) bool {
	return e164Phone.MatchString(phone)
}
