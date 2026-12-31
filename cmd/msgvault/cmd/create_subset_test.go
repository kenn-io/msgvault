package cmd

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vcard"
)

func TestWriteAttachmentOmissionSummary(t *testing.T) {
	var stdout, stderr bytes.Buffer

	writeAttachmentOmissionSummary(&stdout, &stderr, 3)
	assert.Equal(t, "Attachment files omitted: 3\n", stdout.String())
	assert.Contains(t, stderr.String(), "WARNING: 3 attachment file(s), including thumbnails")
	assert.Contains(t, stderr.String(), "`msgvault export attachments` may fail for missing files")

	stdout.Reset()
	stderr.Reset()
	writeAttachmentOmissionSummary(&stdout, &stderr, 0)
	assert.Empty(t, stdout.String())
	assert.Empty(t, stderr.String())
}

// TestCreateSubsetVCardResourcesRequireFlag runs the command against a real
// archive holding a native vCard body that names a person outside the subset,
// so the flag is proven where it matters: on what lands in the shared file.
func TestCreateSubsetVCardResourcesRequireFlag(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()

	dataDir := t.TempDir()
	testCfg := sourceTestConfig(t)
	testCfg.Data.DataDir = dataDir
	testCtx := withStoreResolverConfig(t, testCfg)
	_ = testCtx

	st := testutil.NewSQLiteTestStoreAt(t, testCfg.DatabaseDSN())
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	senderID, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(
		src.ID, "thread-1", "email_thread", "Thread 1")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "msg-1",
		MessageType:     "email",
		SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
		SentAt: sql.NullTime{
			Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true,
		},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(
		messageID, "from", []int64{senderID}, []string{"Bob"}))
	content := []byte("file")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	attachmentDir := filepath.Join(dataDir, "attachments", hash[:2])
	require.NoError(os.MkdirAll(attachmentDir, 0o700))
	require.NoError(os.WriteFile(filepath.Join(attachmentDir, hash), content, 0o600))
	require.NoError(st.UpsertAttachment(ctx, messageID, "file.txt", "text/plain",
		hash[:2]+"/"+hash, hash, len(content)))
	person, _, err := st.CreatePersonFromParticipant(senderID)
	require.NoError(err)
	raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Bob Example\r\n" +
		"RELATED;TYPE=colleague:urn:uuid:outsider\r\nEND:VCARD\r\n")
	envelope, err := vcard.ParseResourceEnvelope(raw)
	require.NoError(err)
	envelope.SourceRef = "address-book"
	envelope.SourceResourceUID = "source-bob"
	envelope.CanonicalPersonUID = person.VCardUID
	_, err = st.PutVCardResourceEnvelopeContext(ctx, store.VCardResourceEnvelopeInput{
		PersonID: person.ID, Envelope: envelope,
	})
	require.NoError(err)
	testutil.InsertPersonUIDAlias(t, st, "retired-bob", &person.ID, "merge")
	a := &storeAPIAdapter{store: st, config: testCfg}
	var subsetOutput string
	run := func(flags ...string) (string, error) {
		_, stderr, err := runDaemonSource(testCtx, t, a, append([]string{"create-subset", "--rows=1", "--output", subsetOutput}, flags...)...)
		return stderr, err
	}
	openSubset := func(dir string) *store.Store {
		subset, err := store.Open(filepath.Join(dir, "msgvault.db"))
		require.NoError(err, "open subset archive")
		t.Cleanup(func() { _ = subset.Close() })
		return subset
	}

	flag := newCreateSubsetCmd().Flags().Lookup("include-vcard-resources")
	require.NotNil(flag, "the opt-in must be reachable from the CLI")
	assert.Equal("false", flag.DefValue, "native vCard resources stay private by default")

	subsetOutput = filepath.Join(t.TempDir(), "profiles")
	profilesStderr, err := run("--include-profiles")
	require.NoError(err, profilesStderr)
	assert.NotContains(profilesStderr, "--include-vcard-resources",
		"an unset opt-in must not warn about vCard bodies")
	assert.Contains(profilesStderr, "WARNING: 1 attachment file(s), including thumbnails",
		"the command must report the omitted attachment count")
	profiles := openSubset(subsetOutput)
	_, err = profiles.GetVCardResourceEnvelopeContext(ctx, "address-book", "source-bob")
	require.ErrorIs(err, store.ErrVCardResourceNotFound,
		"--include-profiles alone must not copy opaque vCard bodies")
	assert.False(testutil.PersonUIDAliasExists(t, profiles, "retired-bob"))

	// The bodies cannot be copied without the profiles they project into,
	// and the command must say so up front rather than warn about copying
	// them and then copy nothing.
	subsetOutput = filepath.Join(t.TempDir(), "orphan-resources")
	orphanStderr, err := run("--include-vcard-resources")
	require.Error(err)
	assert.Contains(orphanStderr, "--include-vcard-resources requires --include-profiles")
	assert.NotContains(orphanStderr, "WARNING: --include-vcard-resources",
		"a refused run must not announce a copy it will not make")
	_, err = os.Stat(filepath.Join(subsetOutput, "msgvault.db"))
	require.ErrorIs(err, os.ErrNotExist, "a refused run must create no archive")

	subsetOutput = filepath.Join(t.TempDir(), "resources")
	resourcesStderr, err := run("--include-profiles", "--include-vcard-resources")
	require.NoError(err, resourcesStderr)
	assert.Contains(resourcesStderr, "WARNING: --include-vcard-resources",
		"the opt-in must state what it exposes before copying it")
	assert.Contains(resourcesStderr,
		"Merge packets require --include-attributes and will be reported as omitted.")
	resources := openSubset(subsetOutput)
	copied, err := resources.GetVCardResourceEnvelopeContext(
		ctx, "address-book", "source-bob")
	require.NoError(err)
	assert.Equal(raw, copied.OriginalRawBytes)
	alias, err := resources.GetPersonByUIDContext(ctx, "retired-bob")
	require.NoError(err)
	assert.Equal(person.ID, alias.ID)
}

func TestDaemonSubsetRetryAfterPanic(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "one", "Example", "body")
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st, config: cfg}
	dst := t.TempDir()
	marker := filepath.Join(dst, "keep")
	require.NoError(t, os.WriteFile(marker, nil, 0600))
	args := []string{"create-subset", "--rows=1", "--output", dst}
	started := false
	err = a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: append(args, "--log-sql")}, func(e api.CLIRunEvent) error {
		if !started && strings.Contains(e.Data, "CREATE TABLE IF NOT EXISTS archive_metadata") {
			started = true
			panic("output interrupted during subset schema creation")
		}
		return nil
	})
	require.True(t, started)
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.FileExists(t, marker)
	require.NoFileExists(t, filepath.Join(dst, "msgvault.db"))
	out, stderr, err := runDaemonSource(t.Context(), t, a, args...)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "Messages:      1")
}
