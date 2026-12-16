package gvoice

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportIndexesMessageBodies(t *testing.T) {
	for _, kind := range []string{"Text", "Received"} {
		t.Run(kind, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			voice := t.TempDir()
			require.NoError(os.Mkdir(filepath.Join(voice, "Calls"), 0o700))
			require.NoError(os.WriteFile(filepath.Join(voice, "Phones.vcf"), []byte("BEGIN:VCARD\nVERSION:3.0\nitem1.TEL:+12025550100\nitem1.X-ABLabel:Google Voice\nEND:VCARD\n"), 0o600))
			content, token, imported := sampleTextHTML, "Awesome", 2
			if kind == "Received" {
				data, err := os.ReadFile(filepath.Join("testdata", "voicemail", "received-with-audio.html"))
				require.NoError(err)
				content, token, imported = string(data), "callmarker", 1
			}
			content = strings.ReplaceAll(content, "Test User", "callmarker")
			content = strings.ReplaceAll(content, token, strings.Repeat("padding ", 20)+token)
			filename := "Synthetic Peer - " + kind + " - 2024-01-02T03_04_05Z.html"
			htmlPath := filepath.Join(voice, "Calls", filename)
			require.NoError(os.WriteFile(htmlPath, []byte(content), 0o600))
			st := testutil.NewTestStore(t)
			if !st.FTS5Available() {
				t.Skip("FTS5 not available")
			}
			summary := importVoice(t, st, voice, t.TempDir())
			assert.Equal(imported, summary.MessagesImported)
			assert.Zero(summary.Skipped)
			ids, total, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{token}}, 10)
			require.NoError(err)
			assert.Equal(int64(1), total)
			require.Len(ids, 1)
			id := ids[0]

			// Keep the text identity's first 50 body bytes fixed and use a fresh parser cache.
			require.NoError(os.WriteFile(htmlPath, []byte(strings.ReplaceAll(content, token, "replacementmarker")), 0o600))
			importVoice(t, st, voice, t.TempDir())
			ids, _, err = st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"replacementmarker"}}, 10)
			require.NoError(err)
			assert.Equal([]int64{id}, ids)
			ids, _, err = st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{token}}, 10)
			require.NoError(err)
			assert.Empty(ids)
		})
	}
}

func TestImportRawHistoryFailure(t *testing.T) {
	t.Parallel()
	voice := writeVoice(t)
	files := map[string]string{
		"Peer - Text - 2024-01-02T03_04_05Z.html":     sampleTextHTML,
		"Peer - Received - 2024-01-10T08_04_05Z.html": callHTML("Received call from Peer", "+12025550123", "2024-01-10T03:04:05.000-05:00", "PT45S"),
	}
	write := func(suffix string) {
		t.Helper()
		for name, html := range files {
			require.NoError(t, os.WriteFile(filepath.Join(voice, "Calls", name), []byte(html+suffix), 0o600))
		}
	}
	st := testutil.NewTestStore(t)
	write("")
	require.Equal(t, 3, importVoice(t, st, voice, "").MessagesImported)
	ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{}, 3)
	require.NoError(t, err)
	before, err := st.GetMessageRawsContext(t.Context(), ids)
	require.NoError(t, err)
	require.Len(t, before, 3)

	// Change the raw HTML without changing the identities of the two texts or call.
	write("<!-- edited -->")
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE message_raw_history`)
	require.NoError(t, err)
	var logs bytes.Buffer
	client := newVoiceClient(t, voice, "", WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	summary, err := clientImport(t, client, st)
	require.NoError(t, err)
	assert.Zero(t, summary.MessagesImported)
	assert.Equal(t, 3, summary.Skipped)
	assert.Contains(t, logs.String(), "archive previous raw payload")
	after, err := st.GetMessageRawsContext(t.Context(), ids)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestImportFTSFailureContinues(t *testing.T) {
	testutil.SkipIfPostgres(t, "drops the SQLite FTS5 table")
	assert, require := assert.New(t), require.New(t)
	voice := writeVoice(t, voicemailFixture{fixture: "with-audio.html", html: withAudioHTML})
	st := testutil.NewTestStore(t)
	if !st.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	_, err := st.DB().ExecContext(t.Context(), `DROP TABLE messages_fts`)
	require.NoError(err)
	var logs bytes.Buffer
	client := newVoiceClient(t, voice, t.TempDir(), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	summary, err := clientImport(t, client, st)
	require.NoError(err)
	assert.Equal(1, summary.MessagesImported)
	assert.Zero(summary.Skipped)
	assert.Contains(logs.String(), "failed to index message for search")
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.NotEmpty(body)
	raw, err := st.GetMessageRaw(id)
	require.NoError(err)
	assert.NotEmpty(raw)
}
