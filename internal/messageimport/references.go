package messageimport

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/store"
)

// MessageReference names a mail message or another on-demand import. A
// reference can arrive before its target or match several archived copies.
type MessageReference = store.MessageImportReference

func normalizeReferences(refs []MessageReference) ([]MessageReference, error) {
	if len(refs) > 64 {
		return nil, apiimport.ValidationError("message.related must contain at most 64 references")
	}
	out := slices.Clone(refs)
	for i, ref := range out {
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
			id := ref.RFCMessageID
			if strings.HasPrefix(id, "<") && strings.HasSuffix(id, ">") {
				id = id[1 : len(id)-1]
			}
			if ref.ExternalID != "" || ref.SourceIdentifier != "" || strings.ContainsAny(id, "<>") ||
				strings.IndexFunc(id, unicode.IsSpace) >= 0 || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				return nil, apiimport.ValidationError("message.related[%d] requires a single Message-ID or a source and external ID", i)
			}
			if err := apiimport.ValidateBoundedRequired("message.related.rfc822_message_id", id, 512); err != nil {
				return nil, err
			}
			ref.RFCMessageID = id
		}
		out[i] = ref
	}
	// Input order and repeated references do not change the evidence.
	slices.SortFunc(out, func(a, b MessageReference) int {
		return cmp.Or(cmp.Compare(a.RFCMessageID, b.RFCMessageID), cmp.Compare(a.SourceIdentifier, b.SourceIdentifier), cmp.Compare(a.ExternalID, b.ExternalID))
	})
	return slices.Compact(out), nil
}
