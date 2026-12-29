package packdb

import (
	"encoding/hex"
	"fmt"
	"strings"
)

// NormalizeBlobHash validates a SHA-256 digest and returns its lowercase form.
func NormalizeBlobHash(blobHash string) (string, error) {
	normalized := strings.ToLower(blobHash)
	if len(normalized) != 64 {
		return "", fmt.Errorf("malformed blob hash %q: must be exactly 64 hex characters", blobHash)
	}
	if _, err := hex.DecodeString(normalized); err != nil {
		return "", fmt.Errorf("malformed blob hash %q: contains non-hexadecimal characters", blobHash)
	}
	return normalized, nil
}
