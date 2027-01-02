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

// CASPathHash extracts the SHA-256 content hash from a trusted local
// content-addressed storage path in the <hash[:2]>/<hash> layout. Any other
// layout — URLs, provider sentinels, uppercase or malformed hex, prefix
// mismatches — returns false.
func CASPathHash(storagePath string) (string, bool) {
	if len(storagePath) != 67 || storagePath[2] != '/' {
		return "", false
	}
	contentHash := storagePath[3:]
	if contentHash != strings.ToLower(contentHash) || storagePath[:2] != contentHash[:2] {
		return "", false
	}
	if _, err := hex.DecodeString(contentHash); err != nil {
		return "", false
	}
	return contentHash, true
}
