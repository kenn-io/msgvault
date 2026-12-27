package gvoice

import (
	"bytes"
	"database/sql"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
			// The caller keeps the first name, so match the old body text.
			oldBody := &search.Query{TextTerms: []string{"Received call from " + strings.Repeat("padding ", 20) + token}}
			ids, _, err = st.SearchMessageIDsQueryContext(t.Context(), oldBody, 10)
			require.NoError(err)
			require.Equal([]int64{id}, ids)
			// Use a fresh parser cache.
			require.NoError(os.WriteFile(htmlPath, []byte(strings.ReplaceAll(content, token, "replacementmarker")), 0o600))
			importVoice(t, st, voice, t.TempDir())
			ids, _, err = st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"replacementmarker"}}, 10)
			require.NoError(err)
			assert.Equal([]int64{id}, ids)
			ids, _, err = st.SearchMessageIDsQueryContext(t.Context(), oldBody, 10)
			require.NoError(err)
			assert.Empty(ids)
		})
	}
}

func TestImportKeepsSimultaneousTexts(t *testing.T) {
	const timestamp = "2024-01-02T03:04:05.678Z"
	prefix := strings.Repeat("shared opening ", 4)
	first, second := prefix+"first ending", prefix+"second ending"

	writeTexts := func(t *testing.T, bodies ...string) string {
		t.Helper()
		require := require.New(t)
		voice := writeVoice(t)
		require.NoError(os.WriteFile(
			filepath.Join(voice, "Calls", "Synthetic Peer - Text - 2024-01-02T03_04_05Z.html"),
			[]byte(textHTML(timestamp, bodies...)), 0o600,
		))
		return voice
	}
	// stored returns every message row's body, empty when it has none.
	stored := func(t *testing.T, st *store.Store) map[int64]string {
		t.Helper()
		require := require.New(t)
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT m.id, COALESCE(b.body_text, '') FROM messages m
			LEFT JOIN message_bodies b ON b.message_id = m.id`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		result := map[int64]string{}
		for rows.Next() {
			var id int64
			var body string
			require.NoError(rows.Scan(&id, &body))
			result[id] = body
		}
		require.NoError(rows.Err())
		return result
	}
	bodiesOf := func(rows map[int64]string) []string { return slices.Collect(maps.Values(rows)) }

	t.Run("fresh archive", func(t *testing.T) {
		assert := assert.New(t)
		voice := writeTexts(t, first, second)
		st := testutil.NewTestStore(t)

		importVoice(t, st, voice, "")
		imported := stored(t, st)
		assert.ElementsMatch([]string{first, second}, bodiesOf(imported))

		importVoice(t, st, voice, "")
		assert.Equal(imported, stored(t, st))
	})

	t.Run("a longer thread preserves the first text original", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		importVoice(t, st, writeTexts(t, first), "")
		id := slices.Collect(maps.Keys(stored(t, st)))[0]
		importVoice(t, st, writeTexts(t, first, second), "")
		raw, err := st.GetMessageRawContext(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, textHTML(timestamp, first), string(raw))
		msg, err := st.GetMessageContext(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, msg.RawVersions)
	})

	// seedEarlier archives body as an earlier version did, under an ID hashing 50 body bytes.
	seedEarlier := func(t *testing.T, st *store.Store, body string) int64 {
		t.Helper()
		require := require.New(t)
		importVoice(t, st, writeTexts(t, body), "")
		sentAt, err := time.Parse(time.RFC3339, timestamp)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = ?`),
			computeMessageID(textHTMLPhone, sentAt.Format(time.RFC3339Nano), body[:50]))
		require.NoError(err)
		var id int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
		return id
	}

	t.Run("earlier import stopped before the body", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		earlier := seedEarlier(t, st, first)
		_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
		require.NoError(err)

		importVoice(t, st, writeTexts(t, first), "")
		assert.Equal(map[int64]string{earlier: first}, stored(t, st))
	})

	// The row left without a body must not be taken by a different simultaneous text.
	long := strings.Repeat(prefix, 3)
	for name, pair := range map[string][2]string{
		"same size":    {first, prefix + "other ending"},
		"same snippet": {long + "end", long + "ending"},
	} {
		t.Run("stopped before the body, then another text with the "+name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			earlier := seedEarlier(t, st, pair[0])
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
			require.NoError(err)

			importVoice(t, st, writeTexts(t, pair[1]), "")
			imported := stored(t, st)
			assert.ElementsMatch([]string{"", pair[1]}, bodiesOf(imported))
			assert.Empty(imported[earlier])
		})
	}

	// A text of exactly 50 bytes must not take the ID of the longer text it begins.
	exact := first[:50]
	t.Run("exact prefix after longer text", func(t *testing.T) {
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		earlier := seedEarlier(t, st, first)

		voice := writeTexts(t, exact)
		importVoice(t, st, voice, "")
		imported := stored(t, st)
		assert.ElementsMatch([]string{first, exact}, bodiesOf(imported))
		assert.Equal(first, imported[earlier])

		importVoice(t, st, voice, "")
		assert.Equal(imported, stored(t, st))
	})

	t.Run("closing break trims displayed spaces", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		display := strings.Repeat("x", 40)
		body := display + strings.Repeat(" ", 15)
		earlier := seedEarlier(t, st, body)
		importVoice(t, st, writeTexts(t, body+"<br>"), "")
		assert.Equal(t, map[int64]string{earlier: display}, stored(t, st))
	})

	// Earlier releases dropped a line break inside formatted text.
	formatted := "<span>" + prefix + "Gate 1<br>2</span>"
	joined, split := prefix+"Gate 12", prefix+"Gate 1\n2"
	for name, tc := range map[string]struct {
		initial string
		texts   []string
		want    []string
	}{
		"archive kept second": {second, []string{first, second}, []string{first, second}},
		"archive kept joined": {joined, []string{joined, formatted}, []string{joined, split}},
		"archive kept split":  {split, []string{joined, formatted}, []string{joined, split}},
		"plain after split":   {split, []string{joined}, []string{joined, split}},
	} {
		t.Run(name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			earlier := seedEarlier(t, st, tc.initial)
			voice := writeTexts(t, tc.texts...)
			importVoice(t, st, voice, "")
			imported := stored(t, st)
			assert.ElementsMatch(t, tc.want, bodiesOf(imported))
			assert.Equal(t, tc.initial, imported[earlier])
			importVoice(t, st, voice, "")
			assert.Equal(t, imported, stored(t, st))
		})
	}

	for name, stopped := range map[string]bool{"with": false, "without": true} {
		t.Run("earlier joined lines, stored "+name+" a body", func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			earlier := seedEarlier(t, st, joined)
			if stopped {
				_, err := st.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
				require.NoError(err)
			}

			voice := writeTexts(t, formatted)
			importVoice(t, st, voice, "")
			assert.Equal(map[int64]string{earlier: split}, stored(t, st))

			importVoice(t, st, voice, "")
			assert.Equal(map[int64]string{earlier: split}, stored(t, st))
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

func TestImportCorrectsJoinedLinesInPlace(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	voice := writeVoice(t)
	page := `<div class="message"><abbr class="dt" title="2020-02-05T11:16:14Z"></abbr>` +
		`<a class="tel" href="tel:+12025550101"></a><q><span>Gate 1<br>2 tickets</span></q></div>`
	require.NoError(os.WriteFile(filepath.Join(voice, "Calls", "Synthetic Peer - Text - 2020-02-05T11_16_14Z.html"), []byte(page), 0o600))
	st := testutil.NewTestStore(t)
	importVoice(t, st, voice, t.TempDir())

	// Earlier releases stored the joined text and hashed it into the message ID.
	var id int64
	var sourceID string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, source_message_id FROM messages`).Scan(&id, &sourceID))
	assert.Equal(computeMessageID("+12025550101", "2020-02-05T11:16:14Z", "Gate 12 tickets"), sourceID)
	require.NoError(st.UpsertMessageBodyContext(t.Context(), id,
		sql.NullString{String: "Gate 12 tickets", Valid: true}, sql.NullString{}))

	importVoice(t, st, voice, t.TempDir())
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(1, count)
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Gate 1\n2 tickets", body)
}

func TestImportShortCodeSenders(t *testing.T) {
	ctx := t.Context()
	voice := writeVoice(t)
	texts := map[string]string{"72975": "Bank code 1111", "022000": strings.Repeat("Delivery update ", 4)}
	write := func(withSenders bool) {
		t.Helper()
		for code, body := range texts {
			sender := ""
			if withSenders {
				sender = code
			}
			page := strings.ReplaceAll(textHTML("2026-01-02T15:00:00Z", body), textHTMLPhone, sender)
			path := filepath.Join(voice, "Calls", code+" - Text - 2026-01-02T15_00_00Z.html")
			require.NoError(t, os.WriteFile(path, []byte(page), 0o600))
		}
	}
	for _, replay := range []bool{false, true} {
		st := testutil.NewTestStore(t)
		if replay {
			// Earlier imports hashed an empty sender and shared one conversation.
			write(false)
			importVoice(t, st, voice, "")
			// The old parser dropped the sender, but the archived HTML kept it.
			for code, body := range texts {
				var id int64
				require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT id FROM messages WHERE snippet = ?"), snippet(body)).Scan(&id))
				page := strings.ReplaceAll(textHTML("2026-01-02T15:00:00Z", body), textHTMLPhone, code)
				require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, id, []byte(page), "gvoice_html"))
			}
		}
		write(true)
		importVoice(t, st, voice, "")
		importVoice(t, st, voice, "")
		var count int
		require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&count))
		assert.Equal(t, len(texts), count)
		for code, body := range texts {
			var sender, thread string
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
				SELECT p.identifier_value, c.source_conversation_id FROM messages m
				JOIN participant_identifiers p ON p.participant_id = m.sender_id
				JOIN conversations c ON c.id = m.conversation_id
				WHERE p.identifier_type = 'google_voice' AND m.snippet = ?`), snippet(body)).Scan(&sender, &thread))
			assert.Equal(t, code, sender)
			assert.Equal(t, code, thread)
		}
	}
}

func TestImportShortCodeKeepsOtherSendersText(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	voice := writeVoice(t)
	const timestamp = "2026-01-02T15:00:00Z"
	path := filepath.Join(voice, "Calls", "Alert - Text - 2026-01-02T15_00_00Z.html")
	write := func(code string) {
		t.Helper()
		page := strings.ReplaceAll(textHTML(timestamp, "Alert"), textHTMLPhone, code)
		require.NoError(t, os.WriteFile(path, []byte(page), 0o600))
		importVoice(t, st, voice, "")
	}
	write("72975")
	legacyID := computeMessageID("", timestamp, "Alert")
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET sender_id = NULL, source_message_id = ?"), legacyID)
	require.NoError(t, err)
	write("022000")
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT COUNT(*) FROM messages WHERE source_message_id = ?"), legacyID).Scan(&count))
	assert.Equal(t, 1, count)
	write("72975")
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(t, 2, count)
}

func TestImportShortCodeLegacyPrefix(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	voice := writeVoice(t)
	const timestamp = "2026-01-02T15:00:00Z"
	path := filepath.Join(voice, "Calls", "Alert - Text - 2026-01-02T15_00_00Z.html")
	prefix := strings.Repeat("a", 50)
	write := func(suffix string) {
		t.Helper()
		page := strings.NewReplacer(textHTMLPhone, "72975", "Synthetic Peer", "").Replace(textHTML(timestamp, prefix+suffix))
		require.NoError(t, os.WriteFile(path, []byte(page), 0o600))
		importVoice(t, st, voice, "")
	}
	write("<span>Gate<br>12</span>")
	var id int64
	require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT id FROM messages").Scan(&id))
	msg, err := st.GetMessageContext(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "72975", msg.From)

	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET sender_id = NULL, source_message_id = ?"), computeMessageID("", timestamp, prefix))
	require.NoError(t, err)
	// Moving the break outside the span changes the ID input but not the stored text.
	write("Gate<br>12")
	var actual int64
	want := computeMessageID("72975", timestamp, prefix+"Gate\n12", "full-body")
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT id FROM messages WHERE source_message_id = ?"), want).Scan(&actual))
	assert.Equal(t, id, actual)
}

func TestArchivedPageParsedOnce(t *testing.T) {
	const timestamp = "2026-01-02T15:00:00Z"
	raw := []byte(strings.ReplaceAll(textHTML(timestamp, "One", "Two"), textHTMLPhone, "72975"))
	pages := archivedPages{}
	first, err := pages.senders(raw)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	clear(first)
	second, err := pages.senders(bytes.Clone(raw))
	require.NoError(t, err)
	assert.Empty(t, second, "a second parse would repopulate the sender index")
}
