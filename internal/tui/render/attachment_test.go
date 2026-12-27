package render

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/query"
)

func TestAttachmentLabel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		names []string
		count int
		want  string
	}{
		{name: "count unknown", want: "📎 attachment"},
		{name: "one without a name", count: 1, want: "📎 attachment"},
		{name: "several without names", count: 3, want: "📎 3 attachments"},
		{name: "names", names: []string{"garden.jpg", "voice\u202e.amr"}, count: 2, want: "📎 garden.jpg, voice.amr"},
		{name: "some without names", names: []string{"garden.jpg"}, count: 3, want: "📎 garden.jpg, 2 more"},
		{name: "unterminated escape", names: []string{"a\x1b]0;b.jpg", "voice.amr"}, count: 2, want: "📎 a, voice.amr"},
		{name: "name that is all escape", names: []string{"\x1b]0;b.jpg", "voice.amr"}, count: 2, want: "📎 voice.amr, 1 more"},
		{name: "line break in name", names: []string{"a\nb.jpg"}, count: 1, want: "📎 a b.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := query.MessageSummary{AttachmentNames: tc.names, AttachmentCount: tc.count}
			assert.Equal(t, tc.want, AttachmentLabel(msg))
		})
	}
}
