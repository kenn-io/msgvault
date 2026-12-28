package carddav

import (
	"fmt"

	"go.kenn.io/msgvault/internal/vcard"
)

// SemanticHash hashes the parsed vCard rather than its wire formatting. The
// five properties CardDAV servers conventionally own are deliberately absent,
// so their churn cannot masquerade as a user edit.
func SemanticHash(body []byte) (string, error) {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return "", fmt.Errorf("parse vCard for semantic hash: %w", err)
	}
	return envelope.CardDAVSemanticHash()
}
