package gvoice

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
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

			// A text's body is part of its identity, so only a call record is rewritten in place.
			if kind == "Text" {
				return
			}
			// Use a fresh parser cache.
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

func TestImportKeepsSimultaneousTexts(t *testing.T) {
	const timestamp = "2024-01-02T03:04:05.678Z"
	const phone = "+12025550101"
	prefix := strings.Repeat("shared opening ", 4)
	first, second := prefix+"first ending", prefix+"second ending"

	writeTexts := func(t *testing.T, bodies ...string) string {
		t.Helper()
		require := require.New(t)
		voice := writeVoice(t)
		var page strings.Builder
		page.WriteString(`<html><body><div class="hChatLog hfeed">`)
		for _, body := range bodies {
			page.WriteString(`<div class="message"><abbr class="dt" title="` + timestamp + `">x</abbr>:` +
				`<cite class="sender vcard"><a class="tel" href="tel:` + phone + `"><span class="fn">Synthetic Peer</span></a></cite>:` +
				`<q>` + body + `</q></div>`)
		}
		page.WriteString(`</div></body></html>`)
		require.NoError(os.WriteFile(
			filepath.Join(voice, "Calls", "Synthetic Peer - Text - 2024-01-02T03_04_05Z.html"),
			[]byte(page.String()), 0o600,
		))
		return voice
	}
	stored := func(t *testing.T, st *store.Store) map[string]int64 {
		t.Helper()
		require := require.New(t)
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT m.id, b.body_text FROM messages m
			JOIN message_bodies b ON b.message_id = m.id`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		result := map[string]int64{}
		for rows.Next() {
			var id int64
			var body string
			require.NoError(rows.Scan(&id, &body))
			result[body] = id
		}
		require.NoError(rows.Err())
		return result
	}

	t.Run("fresh archive", func(t *testing.T) {
		assert := assert.New(t)
		voice := writeTexts(t, first, second)
		st := testutil.NewTestStore(t)

		importVoice(t, st, voice, "")
		imported := stored(t, st)
		assert.Len(imported, 2)
		assert.Contains(imported, first)
		assert.Contains(imported, second)

		importVoice(t, st, voice, "")
		assert.Equal(imported, stored(t, st))
	})

	// seedEarlier archives body as an earlier version did, under an ID hashing 50 body bytes.
	seedEarlier := func(t *testing.T, st *store.Store, body string) int64 {
		t.Helper()
		require := require.New(t)
		importVoice(t, st, writeTexts(t, body), "")
		sentAt, err := time.Parse(time.RFC3339, timestamp)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = ?`),
			computeMessageID(phone, sentAt.Format(time.RFC3339Nano), body[:50]))
		require.NoError(err)
		return stored(t, st)[body]
	}

	t.Run("earlier import stopped before the body", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		earlier := seedEarlier(t, st, first)
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
		require.NoError(err)

		importVoice(t, st, writeTexts(t, first), "")
		assert.Equal(map[string]int64{first: earlier}, stored(t, st))
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
		assert.Equal(1, count)
	})

	// A text of exactly 50 bytes must not take the ID of the longer text it begins.
	exact := first[:50]
	for name, bodies := range map[string][]string{
		"exact prefix after longer text":  {first, exact},
		"exact prefix before longer text": {exact, first},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			earlier := seedEarlier(t, st, first)

			voice := writeTexts(t, bodies...)
			importVoice(t, st, voice, "")
			imported := stored(t, st)
			assert.Len(imported, 2)
			assert.Equal(earlier, imported[first])
			assert.Contains(imported, exact)

			importVoice(t, st, voice, "")
			assert.Equal(imported, stored(t, st))
		})
	}

	// An earlier version stored only one of the pair.
	for name, kept := range map[string]string{"archive kept first": first, "archive kept second": second} {
		t.Run(name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			earlier := seedEarlier(t, st, kept)

			voice := writeTexts(t, first, second)
			importVoice(t, st, voice, "")
			imported := stored(t, st)
			assert.Len(imported, 2)
			assert.Equal(earlier, imported[kept])

			importVoice(t, st, voice, "")
			assert.Equal(imported, stored(t, st))
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assert.Equal(2, count)
		})
	}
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
