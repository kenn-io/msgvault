package taskbackend

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/tasklinks"
)

func TestTaskLookupDisclosesExactSanitizedOutboundMetadata(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	identity := tasklinks.MessageIdentity{
		ArchiveUID: "  archive\x00-" + strings.Repeat("a", tasklinks.MaxSnapshotFieldBytes),
		MessageID:  42, ConversationID: 7,
		Subject:          "  subject\x00-" + strings.Repeat("s", tasklinks.MaxSnapshotFieldBytes),
		From:             "  sender\x00-" + strings.Repeat("f", tasklinks.MaxSnapshotFieldBytes),
		SentAt:           time.Date(2026, 7, 19, 1, 2, 3, 0, time.FixedZone("offset", -5*60*60)),
		SourceType:       "  gmail\x00-" + strings.Repeat("t", tasklinks.MaxSnapshotFieldBytes),
		SourceIdentifier: "  archive@example.com\x00-" + strings.Repeat("i", tasklinks.MaxSnapshotFieldBytes),
		SourceMessageID:  "  source-42\x00-" + strings.Repeat("m", tasklinks.MaxSnapshotFieldBytes),
	}
	want := tasklinks.NewMailLink(identity, time.Time{})

	got := taskLinkLookupResponse(identity, tasklinks.LookupResult{}).OutboundMetadata

	assert.Equal(want.ArchiveUID, got.ArchiveUID)
	assert.Equal(want.MessageID, got.MessageID)
	assert.Equal(want.ConversationID, got.ConversationID)
	assert.Equal(want.Subject, got.Subject)
	assert.Equal(want.From, got.From)
	assert.Equal(want.SentAt, got.SentAt)
	assert.Equal(want.SourceType, got.SourceType)
	assert.Equal(want.SourceIdentifier, got.SourceIdentifier)
	assert.Equal(want.SourceMessageID, got.SourceMessageID)
	assert.NotContains(got.Subject, "\x00")
	assert.LessOrEqual(len(got.Subject), tasklinks.MaxSnapshotFieldBytes)
}
