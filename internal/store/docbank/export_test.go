package docbank

import (
	"go.kenn.io/msgvault/internal/personscope"
)

// SetDocbankAttachmentPageSizeForTest overrides the page size for
// SendingDocbankAttachments in tests.
func (s *Store) SetDocbankAttachmentPageSizeForTest(size int) {
	s.docbankAttachmentPageSizeOverride = size
}

func (s *Store) DocumentSearchVersionsQueryForTest(destination string, scope *personscope.Scope) (string, []any) {
	return s.documentSearchVersionsQuery(destination, scope)
}
