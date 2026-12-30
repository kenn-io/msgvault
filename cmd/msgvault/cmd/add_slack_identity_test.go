package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Owner detection compares identifiers verbatim, so the confirmed identity must
// be the workspace-qualified ID that the Slack importer gives participants.
func TestDefaultSlackIdentityMatchesOwnerParticipant(t *testing.T) {
	st := lendTestArchive(t)
	src, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	confirmDefaultSlackIdentity(t.Context(), io.Discard, st, src.ID, "T01", "UME", testDiscardLogger())
	identities, err := st.ListAccountIdentities(src.ID)
	require.NoError(t, err)
	require.Len(t, identities, 1)
	assert.Equal(t, "T01:UME", identities[0].Address)
}
