package mcp

// DocumentMirrorStatus omits operator paths, diagnostics, and unbounded labels.
type DocumentMirrorStatus struct {
	State         string                    `json:"state"`
	UploadConsent bool                      `json:"upload_consent"`
	Counts        *DocumentMirrorCounts     `json:"counts,omitempty"`
	Processing    *DocumentProcessingCounts `json:"processing,omitempty"`
}

type DocumentMirrorCounts struct {
	Sending   int64 `json:"sending"`
	Delivered int64 `json:"delivered"`
	Remaining int64 `json:"remaining"`
	Failed    int64 `json:"failed"`
}

type DocumentProcessingCounts struct {
	Waiting   int64 `json:"waiting"`
	Requested int64 `json:"requested"`
	Extracted int64 `json:"extracted"`
	Other     int64 `json:"other"`
}

func documentOperationalDefinitions() []operationalDefinition {
	return []operationalDefinition{
		newOperationalDefinition("get_docbank_attachment_status", "Read the configured Docbank attachment mirror sync state and aggregate counts.", OperationFamilySources, closedObject(nil), outputSchemaFor[DocumentMirrorStatus](), false),
	}
}
