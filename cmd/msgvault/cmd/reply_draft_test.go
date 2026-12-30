package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestAuthorizeIMAPDraftUsesExactSource(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	policy := []config.IMAPDraftSource{{SourceID: 42, Enabled: true, Mailbox: "Drafts*2026"}}
	mailbox, err := authorizeIMAPDraft(policy, 42, "imap")
	requirements.NoError(err)
	assertions.Equal("Drafts*2026", mailbox)
	_, err = authorizeIMAPDraft(policy, 41, "imap")
	requirements.ErrorContains(err, "draft_disabled")
	_, err = authorizeIMAPDraft(policy, 42, "gmail")
	requirements.ErrorContains(err, "draft_disabled")
}
