package dbcore

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

func ValidLowerSHA256(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
