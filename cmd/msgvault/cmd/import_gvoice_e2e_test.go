package cmd

import (
	"database/sql"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gvoice"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportGvoiceStoresVoicemailAudioEndToEnd(t *testing.T) {
	testutil.SkipIfPostgres(t, "reads the analytics cache of a SQLite archive")
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	f.runCacheChildren(t)
	st := f.store
	voice := writeGvoiceCLIExport(t)
	stdout, stderr, err := f.run(t.Context(), "import-gvoice", "--no-default-identity", voice)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Google Voice import complete!")
	assert.Zero(f.count(t, "account_identities"))

	var stored, failed int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments
		WHERE source_part_key = ? AND attachment_state = ?
	`), "gvoice:voicemail:audio", "stored").Scan(&stored))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments
		WHERE source_part_key = ? AND attachment_state = ?
	`), "gvoice:voicemail:audio", "failed").Scan(&failed))
	assert.Equal(1, stored)
	assert.Equal(1, failed)

	var storagePath, contentHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT storage_path, content_hash FROM attachments
		WHERE source_part_key = ? AND attachment_state = ?
	`), "gvoice:voicemail:audio", "stored").Scan(&storagePath, &contentHash))
	got, err := os.ReadFile(filepath.Join(f.cfg.AttachmentsDir(), filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal([]byte("cli voicemail bytes"), got)
	assert.Equal(path.Join(contentHash[:2], contentHash), storagePath)

	var filename, mimeType, skipReason sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT filename, mime_type, attachment_skip_reason FROM attachments
		WHERE source_part_key = ? AND attachment_state = ?
	`), "gvoice:voicemail:audio", "failed").Scan(&filename, &mimeType, &skipReason))
	assert.Empty(filename.String)
	assert.Empty(mimeType.String)
	assert.Equal("fetch_failure", skipReason.String)

	updated := []byte("updated cli voicemail bytes")
	require.NoError(os.WriteFile(
		filepath.Join(voice, "Calls", "Test User - Voicemail - 2024-01-02T03_04_05Z.mp3"),
		updated,
		0o600,
	))
	// An interrupted import can commit before its analytics refresh.
	// Retrying identical input must still refresh the published attachment data.
	client, err := gvoice.NewClient(voice, gvoice.WithAttachmentsDir(f.cfg.AttachmentsDir()))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	source, err := st.GetOrCreateSource("google_voice", client.Identifier())
	require.NoError(err)
	_, err = client.Import(t.Context(), st, source.ID)
	require.NoError(err)
	_, stderr, err = f.run(t.Context(), "import-gvoice", "--no-default-identity", voice)
	require.NoError(err, stderr)

	engine, err := analytics.Open(t.Context(), f.cfg.AnalyticsDir(), "", nil)
	require.NoError(err)
	result, queryErr := engine.QuerySQL(t.Context(), `
		SELECT size FROM attachments
		WHERE filename = 'Test User - Voicemail - 2024-01-02T03_04_05Z.mp3'
	`)
	closeErr := engine.Close()
	require.NoError(queryErr)
	require.NoError(closeErr)
	require.Len(result.Rows, 1)
	assert.EqualValues(len(updated), result.Rows[0][0])

	var revisionBefore, revisionAfter int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = 'derived_data_revision'), 0)`,
	).Scan(&revisionBefore))
	_, stderr, err = f.run(t.Context(), "import-gvoice", "--no-default-identity", voice)
	require.NoError(err, stderr)
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = 'derived_data_revision'), 0)`,
	).Scan(&revisionAfter))
	assert.Equal(revisionBefore, revisionAfter)
}

func writeGvoiceCLIExportBase(t *testing.T) string {
	t.Helper()
	require := require.New(t)
	fixtureDir, err := filepath.Abs("../../../internal/gvoice/testdata/voicemail")
	require.NoError(err)
	voice := t.TempDir()
	calls := filepath.Join(voice, "Calls")
	require.NoError(os.MkdirAll(calls, 0o700))
	phones, err := os.ReadFile(filepath.Join(fixtureDir, "phones.vcf"))
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(voice, "Phones.vcf"), phones, 0o600))

	return voice
}

func writeGvoiceCLIExport(t *testing.T) string {
	t.Helper()
	require := require.New(t)
	voice := writeGvoiceCLIExportBase(t)
	calls := filepath.Join(voice, "Calls")
	fixtureDir := "../../../internal/gvoice/testdata/voicemail"

	withAudio, err := os.ReadFile(filepath.Join(fixtureDir, "with-audio.html"))
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(calls, "Test User - Voicemail - 2024-01-02T03_04_05Z.html"), withAudio, 0o600))
	require.NoError(os.WriteFile(filepath.Join(calls, "Test User - Voicemail - 2024-01-02T03_04_05Z.mp3"), []byte("cli voicemail bytes"), 0o600))

	noAudio, err := os.ReadFile(filepath.Join(fixtureDir, "no-audio.html"))
	require.NoError(err)
	require.NoError(os.WriteFile(filepath.Join(calls, "Test User - Voicemail - 2024-01-04T03_04_05Z.html"), noAudio, 0o600))
	return voice
}
