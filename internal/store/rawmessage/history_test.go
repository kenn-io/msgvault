package rawmessage_test

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestStore_GetMessageRaw_NotFound(t *testing.T) {
	f := storetest.New(t)

	// Try to get raw for non-existent message
	_, err := f.Store.GetMessageRaw(99999)
	assert.Error(t, err, "GetMessageRaw() should error for non-existent message")
}

func TestStore_UpsertMessageRaw_Update(t *testing.T) {
	f := storetest.New(t)
	id := f.CreateMessage("msg-raw-update")
	ctx := t.Context()
	var want [][]byte
	for _, step := range []struct {
		raw      string
		versions int
	}{
		{"A", 0}, {"A", 0}, {"B", 1}, {"B", 1},
		{"A", 2}, {"B", 3}, {"A", 4}, {"B", 5},
	} {
		if step.versions > len(want) {
			var encoded []byte
			require.NoError(t, f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
				"SELECT raw_data FROM message_raw WHERE message_id = ?"), id).Scan(&encoded))
			want = append(want, encoded)
		}
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte(step.raw)))
		current, err := f.Store.GetMessageRawContext(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, step.raw, string(current))
		detail, err := f.Store.GetMessageContext(ctx, id)
		require.NoError(t, err)
		assert.Len(t, detail.RawVersions, step.versions)
	}

	rows, err := f.Store.DB().QueryContext(ctx, f.Store.Rebind(`
		SELECT raw_data, compression, raw_format, replaced_at FROM message_raw_history
		WHERE message_id = ? ORDER BY id`), id)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got [][]byte
	for rows.Next() {
		var data []byte
		var compression, format string
		var replaced time.Time
		require.NoError(t, rows.Scan(&data, &compression, &format, &replaced))
		assert.Equal(t, "mime", format)
		assert.Equal(t, "zlib", compression)
		assert.False(t, replaced.IsZero())
		got = append(got, data)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)

	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind("DELETE FROM messages WHERE id = ?"), id)
	require.NoError(t, err)
	var count int
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM message_raw_history").Scan(&count))
	assert.Zero(t, count)
}

func TestStore_UpsertMessageRaw_Representations(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	id := f.CreateMessage("legacy")
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`
		INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		VALUES (?, ?, 'legacy', NULL)`), id, []byte("same"))
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("same")))
	require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, id, []byte("same"), "chat_json"))
	require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, id, []byte("new"), "other_json"))
	detail, err := f.Store.GetMessageContext(ctx, id)
	require.NoError(t, err)
	require.Len(t, detail.RawVersions, 1)
	assert.Equal(t, "chat_json", detail.RawVersions[0].RawFormat)

	empty := f.CreateMessage("empty")
	storetest.SetRaw(t, f, empty, []byte{}, "")
	require.NoError(t, f.Store.UpsertMessageRaw(empty, []byte{}))
	detail, err = f.Store.GetMessageContext(ctx, empty)
	require.NoError(t, err)
	assert.Empty(t, detail.RawVersions)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"corrupt", []byte("broken zlib")},
		{"longer", storetest.ZlibBytes(t, bytes.Repeat([]byte("prefix"), 1<<15))},
	} {
		id := f.CreateMessage(tc.name)
		storetest.SetRaw(t, f, id, tc.data, "zlib")
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("prefix")))
		var data []byte
		var compression string
		require.NoError(t, f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`
			SELECT raw_data, compression FROM message_raw_history WHERE message_id = ?`), id).Scan(&data, &compression))
		assert.Equal(t, tc.data, data, tc.name)
		assert.Equal(t, "zlib", compression)
	}
}

func TestStore_UpsertMessageRaw_RefreshedMediaSignatures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format string
		raw    string
	}{
		{"Inline CLI", "inline_cli_json", `{"media":{"media":{"Document":{"document":{"cdn_url":"https://cdn.example.com/report?signature=old"}}}}}`},
		{"Inline MCP", "inline_mcp_json", `{"media":{"url":"https://cdn.example.com/report?signature=old"}}`},
		{"Chatwoot attachment", "chatwoot_json", `{"attachments":[{"data_url":"https://cdn.example.com/audio.ogg?signature=old"}]}`},
		{"Chatwoot recording", "chatwoot_json", `{"content_attributes":{"data":{"recording_url":"https://cdn.example.com/call.ogg?signature=old"}}}`},
		{"Circleback recording", "circleback_json", `{"meeting":{"recordingUrl":"https://cdn.example.com/meeting.mp4?signature=old"}}`},
		{"Chatwoot call", "meeting_json", `{"chatwoot":{"call":{"recording_url":"https://cdn.example.com/call.ogg?signature=old"}}}`},
		{"S3", "chatwoot_json", `{"attachments":[{"data_url":"https://cdn.example.com/a.ogg?versionId=1&X-Amz-Date=old&X-Amz-Expires=300&X-Amz-Signature=old"}]}`},
		{"Google Cloud Storage", "chatwoot_json", `{"attachments":[{"data_url":"https://cdn.example.com/a.ogg?X-Goog-Date=old&X-Goog-Signature=old"}]}`},
		{"Expires", "chatwoot_json", `{"attachments":[{"data_url":"https://cdn.example.com/a.ogg?Expires=old&Signature=old"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			id := f.CreateMessage("single")
			next := strings.ReplaceAll(tc.raw, "=old", "=new")
			require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, id, []byte(tc.raw), tc.format))
			require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, id, []byte(next), tc.format))
			current, err := f.Store.GetMessageRawContext(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, next, string(current))
			detail, err := f.Store.GetMessageContext(ctx, id)
			require.NoError(t, err)
			assert.Empty(t, detail.RawVersions)

			moved := strings.Replace(next, "cdn.example.com", "files.example.com", 1)
			require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, id, []byte(moved), tc.format))
			detail, err = f.Store.GetMessageContext(ctx, id)
			require.NoError(t, err)
			assert.Len(t, detail.RawVersions, 1)
		})
	}
}

func TestStore_UpsertMessageRaw_DiscordSignedLinks(t *testing.T) {
	// Discord signs attachment links wherever they appear in a message.
	payload := func(content, file, signature string) []byte {
		link := "https://cdn.discordapp.com/attachments/300/401/" + file + signature
		proxy := "https://media.discordapp.net/attachments/300/401/" + file + signature
		return fmt.Appendf(nil, `{"id":"500","content":%q,"attachments":[{"id":"401","url":%q,"proxy_url":%q}],`+
			`"embeds":[{"url":"https://example.com/page?id=1","image":{"url":%q,"proxy_url":%q},"footer":{"icon_url":%q,"proxy_icon_url":%q}}],`+
			`"message_snapshots":[{"message":{"attachments":[{"url":%q}]}}]}`,
			content, link, proxy, link, proxy, link, proxy, link)
	}
	const oldSignature = "?ex=66000000&is=65ffffff&hm=aaaa&"
	original := payload("hello", "a.png", oldSignature)
	escaped := payload("hello", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&")
	escaped = bytes.ReplaceAll(escaped, []byte("&"), []byte("\\u0026"))
	escaped = bytes.ReplaceAll(escaped, []byte("/"), []byte("\\/"))
	withWidth := payload("hello", "a.png", "?width=400&ex=66000000&is=65ffffff&hm=aaaa&")

	for _, tc := range []struct {
		name     string
		first    []byte
		next     []byte
		format   string
		versions int
	}{
		{"signed again", original, payload("hello", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&"), "discord_json", 0},
		{"shorter without signature", payload("hello", "a.png", "?hm="+strings.Repeat("a", 256)), payload("hello", "a.png", ""), "discord_json", 0},
		{"signed again with JSON escapes", original, escaped, "discord_json", 0},
		{"signed again with preserved width", withWidth, payload("hello", "a.png", "?width=400&ex=67000000&is=66ffffff&hm=bbbb&"), "discord_json", 0},
		{"non-signature query param edited", withWidth, payload("hello", "a.png", "?width=800&ex=67000000&is=66ffffff&hm=bbbb&"), "discord_json", 1},
		{"non-signature query param added", original, payload("hello", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&width=400"), "discord_json", 1},
		{"fragment added", original, payload("hello", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&#section"), "discord_json", 1},
		{"content edit", original, payload("hello again", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&"), "discord_json", 1},
		{"attachment replaced", original, payload("hello", "b.png", oldSignature), "discord_json", 1},
		{"link in content", payload("https://cdn.discordapp.com/attachments/1/2/c.png?ex=2", "a.png", oldSignature), payload("https://cdn.discordapp.com/attachments/1/2/c.png?ex=1", "a.png", oldSignature), "discord_json", 1},
		{"other site query", original, bytes.Replace(original, []byte("page?id=1"), []byte("page?id=2"), 1), "discord_json", 1},
		{"other format", original, payload("hello", "a.png", "?ex=67000000&is=66ffffff&hm=bbbb&"), "chat_json", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			check := func(id int64) {
				t.Helper()
				current, err := f.Store.GetMessageRawContext(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, string(tc.next), string(current))
				detail, err := f.Store.GetMessageContext(ctx, id)
				require.NoError(t, err)
				assert.Len(t, detail.RawVersions, tc.versions)
			}

			single := f.CreateMessage("single")
			require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, single, tc.first, tc.format))
			require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(ctx, single, tc.next, tc.format))
			check(single)

			// PostgreSQL compares batches through a separate query.
			batch := func(raw []byte) []*store.MessagePersistData {
				var messages []*store.MessagePersistData
				for _, sourceID := range []string{"batch-1", "batch-2"} {
					messages = append(messages, &store.MessagePersistData{
						Message: &store.Message{
							SourceID: f.Source.ID, ConversationID: f.ConvID,
							SourceMessageID: sourceID, MessageType: "discord",
						},
						RawMIME: raw, RawFormat: tc.format, PreserveLabels: true,
					})
				}
				return messages
			}
			_, err := f.Store.PersistMessagesContext(ctx, batch(tc.first))
			require.NoError(t, err)
			if f.Store.IsPostgreSQL() {
				require.True(t, f.Store.CanBatchPersistMessages(batch(tc.next)))
			}
			ids, err := f.Store.PersistMessagesContext(ctx, batch(tc.next))
			require.NoError(t, err)
			for _, id := range ids {
				check(id)
			}
		})
	}
}
