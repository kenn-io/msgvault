package store

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/msgvault/internal/filenamediscovery"
)

// Stored folded text is only as current as TextFoldVersion.
func TestTextFoldResultsMatchStoredVersion(t *testing.T) {
	hash := sha256.New()
	for r := range rune(0x10000) {
		hash.Write([]byte(textmatch.Fold(string(r))))
		hash.Write([]byte{0})
	}
	assert.Equal(t, "8169b9d106af92dc4ea35189a813a28d861e1e59e38f05551398fdac1131b1c7", hex.EncodeToString(hash.Sum(nil)),
		"textmatch.Fold changed its results: raise TextFoldVersion and SchemaVersion, then update this hash")
}

// An archive written under the previous folding kept ё in both stored copies.
func TestTextFoldUpgradeRebuildsStoredNames(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	st, err := OpenForTest(ctx, t.TempDir()+"/archive.db")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())

	participantID, err := st.EnsureParticipantByIdentifier("email", "person@example.test", "ОТЧЁТ")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "archive@example.test")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(ctx, source.ID, "thread", "Thread")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&Message{ConversationID: conversationID, SourceID: source.ID, SourceMessageID: "one", MessageType: "email"})
	require.NoError(err)
	require.NoError(st.UpsertAttachment(ctx, messageID, "ОТЧЁТ.pdf", "application/pdf", "ab/file", "ab", 1))
	drain := func() {
		for range 20 {
			batch, err := st.FilenameDiscoveryBatchContext(ctx)
			require.NoError(err)
			if batch.Status.Phase == "ready" {
				return
			}
		}
		require.FailNow("filename suggestions never became ready")
	}
	drain()
	query, err := filenamediscovery.ParseQuery("отчет")
	require.NoError(err)

	for _, statement := range []string{
		`UPDATE directory_person_tokens SET token_key = '` + directoryKey("отчёт") + `' WHERE token_key = '` + directoryKey("отчет") + `'`,
		`UPDATE filename_discovery_tokens SET token_key = 'отчёт' WHERE token_key = 'отчет'`,
		`UPDATE filename_discovery_entries SET normalized_name = 'отчёт.pdf'`,
		`UPDATE applied_migrations SET version = 2 WHERE name = '` + migrationDirectoryProjectionV1 + `'`,
		`DELETE FROM applied_migrations WHERE name = '` + migrationFilenameDiscoveryTextFold + `'`,
	} {
		_, err := st.DB().ExecContext(ctx, statement)
		require.NoError(err, statement)
	}
	require.NoError(st.InitSchema())

	page, err := st.DirectoryPeoplePageContext(ctx, DirectoryPeopleQuery{Query: "отчет"})
	require.NoError(err)
	require.Len(page.People, 1)
	assert.Equal(t, person.ID, page.People[0].ID)
	status, err := st.FilenameDiscoveryStatusContext(ctx)
	require.NoError(err)
	assert.Equal(t, "bootstrap", status.Phase)
	drain()
	candidates, err := st.FilenameCandidatesContext(ctx, query, FilenameSuggestionScope{})
	require.NoError(err)
	assert.Len(t, candidates.IDs, 1)
}
