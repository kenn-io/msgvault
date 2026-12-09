package daemonclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/store"
)

func TestSenderCeilingFromGeneratedFailsClosed(t *testing.T) {
	text := func(s string) *string { return &s }
	for _, tc := range []struct {
		ceiling, basis *string
		want           store.SenderCeilingReadout
	}{
		{text("contact"), text("curated_person"), store.SenderCeilingReadout{SenderClassCeiling: "contact", SenderClassCeilingBasis: "curated_person"}},
		{text("known"), text("owner_sent_to"), store.SenderCeilingReadout{SenderClassCeiling: "known", SenderClassCeilingBasis: "owner_sent_to"}},
		{text("none"), text("no_relationship"), store.SenderCeilingReadout{SenderClassCeiling: "none", SenderClassCeilingBasis: "no_relationship"}},
		{text("contact"), text("owner_sent_to"), store.SenderCeilingReadout{}},
		{text("verified"), text("dmarc_pass"), store.SenderCeilingReadout{}},
		{nil, text("curated_person"), store.SenderCeilingReadout{}},
		{text("known"), nil, store.SenderCeilingReadout{}},
	} {
		assert.Equal(t, tc.want, senderCeilingFromGenerated(tc.ceiling, tc.basis))
	}
}
