package messageimport

import (
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/mime"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/store"
)

// MessageReference names a mail message or a source message. A
// reference can arrive before its target or match several archived copies.
type MessageReference = store.MessageImportReference

const maxRFCMessageIDChars = 512

// ValidRFCMessageID reports whether a normalized Message-ID is accepted as a
// reference.
func ValidRFCMessageID(id string) bool {
	return strings.IndexFunc(id, unicode.IsControl) < 0 &&
		apiimport.ValidateBoundedRequired("rfc822_message_id", id, maxRFCMessageIDChars) == nil
}

func normalizeReferences(refs []MessageReference) ([]MessageReference, error) {
	out := slices.Clone(refs)
	for i, ref := range out {
		if strings.IndexFunc(ref.RFCMessageID, unicode.IsControl) >= 0 {
			return nil, apiimport.ValidationError("message.related[%d].rfc822_message_id is invalid", i)
		}
		ref.SourceIdentifier = strings.TrimSpace(ref.SourceIdentifier)
		ref.ExternalID = strings.TrimSpace(ref.ExternalID)
		ref.RFCMessageID = strings.TrimSpace(ref.RFCMessageID)
		if ref.RFCMessageID == "" {
			if err := apiimport.ValidateBoundedRequired("message.related.source_identifier", ref.SourceIdentifier, maxSourceIdentifierChars); err != nil {
				return nil, err
			}
			if err := apiimport.ValidateBoundedRequired("message.related.external_id", ref.ExternalID, maxExternalIDChars); err != nil {
				return nil, err
			}
		} else {
			id := mime.NormalizeMessageID(ref.RFCMessageID)
			if ref.ExternalID != "" || ref.SourceIdentifier != "" || id == "" || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				return nil, apiimport.ValidationError("message.related[%d] requires a single Message-ID or a source and external ID", i)
			}
			if err := apiimport.ValidateBoundedRequired("message.related.rfc822_message_id", id, maxRFCMessageIDChars); err != nil {
				return nil, err
			}
			ref.RFCMessageID = id
		}
		out[i] = ref
	}
	return out, nil
}
