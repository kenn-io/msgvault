package slack

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMapMessageSizeEstimate(t *testing.T) {
	t.Parallel()
	lookup := func(string) string { return "" }
	tests := []struct {
		name string
		msg  Message
		add  int64
	}{
		{"text uses body bytes", Message{TS: "1.000001", Text: "deploy is green"}, 0},
		{"files add positive sizes", Message{TS: "1.000002", Text: "logs attached", Files: []File{{Name: "a.log", Size: 2048}, {Name: "b.log", Size: 0}, {Name: "c.log", Size: -1}}}, 2048},
		{"overflowing size ignored", Message{TS: "1.000003", Text: "see logs", Files: []File{{Name: "huge.log", Size: math.MaxInt64}, {Name: "small.log", Size: 15}}}, 15},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, body := mapMessage(&tt.msg, "C1", 1, 1, false, lookup)
			require.NotEmpty(t, body)
			assert.Equal(t, int64(len(body))+tt.add, msg.SizeEstimate)
		})
	}
}

func TestRenderText(t *testing.T) {
	t.Parallel()
	names := map[string]string{"@UALICE": "Alice"}
	lookup := func(id string) string { return names[id] }
	tests := []struct {
		name, in, want string
	}{
		{"plain", "hello world", "hello world"},
		{"mention known", "hi <@UALICE>", "hi @Alice"},
		{"mention unknown", "hi <@UGONE>", "hi @UGONE"},
		{"mention labeled", "hi <@UGONE|ghost>", "hi @ghost"},
		{"channel", "see <#C042|general>", "see #general"},
		{"special", "<!here> heads up", "@here heads up"},
		{"link labeled", "read <https://example.com|the docs>", "read the docs (https://example.com)"},
		{"link bare", "read <https://example.com>", "read https://example.com"},
		{"entities", "a &lt;b&gt; &amp; c", "a <b> & c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, renderText(tt.in, lookup))
		})
	}
}

func TestMentionedUserIDs(t *testing.T) {
	t.Parallel()
	section := func(text string) []Block {
		return []Block{{Type: "section", Text: &BlockText{Type: "mrkdwn", Text: text}}}
	}
	decode := func(blob string) Message {
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		return m
	}
	tests := []struct {
		name string
		msg  Message
		want []string
	}{
		{
			name: "top-level text",
			msg:  Message{Text: "<@UALICE> meet <@WBOB|bob>, again <@UALICE>; not <#C1|chan> or <!here>"},
			want: []string{"UALICE", "WBOB"},
		},
		{
			name: "section block with empty text",
			msg:  Message{BotID: "B1", Blocks: section("Review <@U123>")},
			want: []string{"U123"},
		},
		{
			name: "section mention repeated in fallback text",
			msg:  Message{BotID: "B1", Text: "Review <@U123>", Blocks: section("Review <@U123>")},
			want: []string{"U123"},
		},
		{
			name: "attachment field values mention only when mrkdwn_in lists fields",
			msg: decode(`{"bot_id":"B1","attachments":[
				{"fallback":"Outage reported","mrkdwn_in":["fields"],"fields":[{"title":"Owner","value":"<@U123>"}]},
				{"fallback":"Outage reported","fields":[{"title":"Owner","value":"<@U998>"}]},
				{"fallback":"Outage reported","mrkdwn_in":["text"],"fields":[{"title":"Owner","value":"<@U999>"}]}]}`),
			want: []string{"U123"},
		},
		{
			name: "attachment fallbacks and field titles mention no one",
			msg: decode(`{"bot_id":"B1","attachments":[
				{"fallback":"Ask <@U998>","mrkdwn_in":["fields"],"fields":[{"title":"<@U999>","value":"<@U123>"}]}]}`),
			want: []string{"U123"},
		},
		{
			name: "attachment field whose text the fallback already shows",
			msg: decode(`{"bot_id":"B1","attachments":[
				{"fallback":"Owner: @Bob","mrkdwn_in":["fields"],"fields":[{"title":"Owner","value":"<@U123>"}]}]}`),
			want: []string{"U123"},
		},
		{
			name: "user message with text ignores unrendered blocks",
			msg:  Message{User: "U1", Text: "hi <@UALICE>", Blocks: section("<@WBOB>")},
			want: []string{"UALICE"},
		},
		{
			name: "plain_text block text mentions no one",
			msg: Message{BotID: "B1", Blocks: []Block{
				{Type: "header", Text: &BlockText{Type: "plain_text", Text: "<@U999>"}},
				{Type: "section", Text: &BlockText{Type: "plain_text", Text: "<@U998>"},
					Fields: []BlockText{{Type: "plain_text", Text: "<@U997>"}, {Type: "mrkdwn", Text: "<@U124>"}}},
				{Type: "section", Text: &BlockText{Type: "mrkdwn", Text: "Review <@U123>"}},
				{Type: "context", Elements: []BlockElement{{Type: "plain_text", Text: "<@U996>"}, {Type: "mrkdwn", Text: "<@U125>"}}},
			}},
			want: []string{"U124", "U123", "U125"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.msg.MentionedUserIDs())
		})
	}
}

func TestTsTimeAndOrdering(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	tm := tsTime("1734567890.123456")
	assert.Equal(time.Date(2024, 12, 19, 0, 24, 50, 123456000, time.UTC), tm)
	assert.True(tsTime("").IsZero())
	assert.True(tsTime("garbage").IsZero())

	// Numeric, not lexical: a 9-digit second count sorts before a 10-digit one.
	assert.True(tsLess("999999999.000001", "1734567890.000001"))
	assert.False(tsLess("1734567890.000002", "1734567890.000001"))
}

func TestMessageRawCapturedOnDecode(t *testing.T) {
	t.Parallel()
	blob := `{"type":"message","ts":"1.000001","text":"hi","unmodeled_field":{"kept":true}}`
	var m Message
	require.NoError(t, json.Unmarshal([]byte(blob), &m))
	assert.JSONEq(t, blob, string(m.Raw), "raw archive must preserve fields the struct does not model")
}

func TestThreadPredicates(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	root := Message{TS: "5.0", ThreadTS: "5.0", ReplyCount: 2}
	reply := Message{TS: "6.0", ThreadTS: "5.0"}
	plain := Message{TS: "7.0"}
	assert.True(root.IsThreadRoot())
	assert.False(root.IsThreadReply())
	assert.True(reply.IsThreadReply())
	assert.False(reply.IsThreadRoot())
	assert.False(plain.IsThreadRoot())
	assert.False(plain.IsThreadReply())
}

func TestPayloadTextExtraction(t *testing.T) {
	t.Parallel()
	lookup := func(string) string { return "" }
	bob := func(id string) string { return map[string]string{"@U123": "Bob"}[id] }

	t.Run("attachment blocks replace the preview fallback", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"[no preview available]","blocks":[
			{"type":"header","text":{"type":"plain_text","text":"Deploy failed"}},
			{"type":"section","text":{"type":"mrkdwn","text":"Rollback started by <@U123>"}}
		]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "Deploy failed\nRollback started by @U123", payloadText(&m, lookup))
	})

	t.Run("card summary supplements markdown and covers repeated fields", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"Service: payments","fields":[{"title":"Service","value":"payments"}],
			"blocks":[{"type":"markdown","text":"**Alert**"}]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "**Alert**\nService: payments", payloadText(&m, lookup))
	})

	t.Run("only attachment rich text contributes literal lines", func(t *testing.T) {
		const blob = `{"blocks":[{"type":"rich_text","elements":[{"type":"text","text":"duplicate"}]}],
			"attachments":[{"blocks":[{"type":"rich_text","elements":[
				{"type":"rich_text_section","elements":[{"type":"text","text":"See <@U123> "},{"type":"link","text":"report","url":"https://example.org"}]},
				{"type":"rich_text_list","elements":[
					{"type":"rich_text_section","elements":[{"type":"text","text":"Rollback"}]},
					{"type":"rich_text_section","elements":[{"type":"link","url":"https://example.org/status"}]}
				]}
			]}]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "See <@U123> report (https://example.org)\nRollback\nhttps://example.org/status", payloadText(&m, lookup))
	})

	t.Run("attachment rich text keeps mentions, emoji, and dates", func(t *testing.T) {
		const blob = `{"bot_id":"B1","attachments":[{"blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
			{"type":"user","user_id":"U123"},{"type":"text","text":" in "},{"type":"channel","channel_id":"C1"},
			{"type":"text","text":" "},{"type":"broadcast","range":"here"},
			{"type":"text","text":" "},{"type":"usergroup","usergroup_id":"S1"},
			{"type":"text","text":" "},{"type":"emoji","name":"fire"},
			{"type":"text","text":" "},{"type":"date","timestamp":1720710212,"format":"{date}","fallback":"July 11 <UTC>"},
			{"type":"text","text":" <@U999> &amp; "},{"type":"link","text":"<@U998>","url":"https://example.org/?a=1&b=2"}
		]}]}]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "@Bob in #C1 @here @subteam^S1 :fire: July 11 <UTC> <@U999> &amp; <@U998> (https://example.org/?a=1&b=2)",
			payloadText(&m, bob))
		assert.Equal(t, []string{"U123"}, m.MentionedUserIDs())
	})

	t.Run("date without fallback keeps its timestamp", func(t *testing.T) {
		const blob = `{"attachments":[{"blocks":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[
			{"type":"text","text":"Rollback scheduled for "},{"type":"date","timestamp":1720710212,"format":"{date_long}"}
		]}]}]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "Rollback scheduled for 2024-07-11 15:03 UTC", payloadText(&m, lookup))
	})

	t.Run("card image title replaces the placeholder fallback", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"[no preview available]","blocks":[
			{"type":"image","image_url":"https://example.org/graph.png","alt_text":"graph",
				"title":{"type":"plain_text","text":"Error rate for payments"}}
		]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "Error rate for payments", payloadText(&m, lookup))
	})

	t.Run("card table keeps its cells by row", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"[no preview available]","blocks":[
			{"type":"header","text":{"type":"plain_text","text":"Failed checks"}},
			{"type":"table","rows":[
				[{"type":"raw_text","text":"Check"},{"type":"raw_text","text":"Owner"}],
				[{"type":"raw_text","text":"<@U999> latency"},
					{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"user","user_id":"U123"}]}]}],
				[{"type":"raw_text","text":""},{"type":"raw_text","text":"payments"}],
				[{"type":"raw_text","text":""},{"type":"raw_text","text":""}]
			]}
		]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "Failed checks\nCheck | Owner\n<@U999> latency | @U123\n| payments", payloadText(&m, lookup))
	})

	t.Run("fallback covers the block text it states", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"Deploy failed. Migration timed out","blocks":[
			{"type":"header","text":{"type":"plain_text","text":"Deploy failed"}},
			{"type":"section","text":{"type":"mrkdwn","text":"Migration timed out"}},
			{"type":"context","elements":[{"type":"mrkdwn","text":"Rollback started"}]}
		]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "Rollback started\nDeploy failed. Migration timed out", payloadText(&m, lookup))
	})

	t.Run("empty fields leave the placeholder", func(t *testing.T) {
		const blob = `{"attachments":[{"fallback":"[no preview available]","fields":[{"title":"","value":""}]}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "[no preview available]", payloadText(&m, lookup))
	})

	t.Run("fallback keeps distinct title and text per attachment", func(t *testing.T) {
		m := Message{Attachments: []LegacyAttachment{
			{Fallback: "Deploy failed", Title: "Deploy to payments", Text: "Migration 0042 timed out"},
			{Fallback: "Build failed. tests timed out", Title: "Build failed", Text: "tests timed out"},
		}}
		assert.Equal(t, "Deploy failed\nDeploy to payments\nMigration 0042 timed out\nBuild failed. tests timed out", payloadText(&m, lookup))
	})

	t.Run("fallback card formats only opted-in text", func(t *testing.T) {
		bob := func(string) string { return "Bob" }
		m := Message{Attachments: []LegacyAttachment{{
			Fallback: "Alert", Title: "Limits < 16 C or > 26 C", Text: "Ask <@U123>",
		}}}
		assert.Equal(t, "Alert\nLimits < 16 C or > 26 C\nAsk <@U123>", payloadText(&m, bob))
		assert.Empty(t, m.MentionedUserIDs())

		m.Attachments[0].MrkdwnIn = []string{"text"}
		assert.Equal(t, "Alert\nLimits < 16 C or > 26 C\nAsk @Bob", payloadText(&m, bob))
		assert.Equal(t, []string{"U123"}, m.MentionedUserIDs())
	})

	t.Run("composed parts when no fallback", func(t *testing.T) {
		m := Message{Attachments: []LegacyAttachment{{
			Pretext: "Deploy finished",
			Title:   "api-server v1.2.3",
			Text:    "all checks green",
			Fields: []struct {
				Title string `json:"title"`
				Value string `json:"value"`
			}{{Title: "Env", Value: "prod"}},
			Footer: "deploybot",
		}}}
		assert.Equal(t, "Deploy finished\napi-server v1.2.3\nall checks green\nEnv: prod\ndeploybot",
			payloadText(&m, lookup))
	})

	t.Run("fields the fallback does not state are kept", func(t *testing.T) {
		tests := []struct {
			name, attachment, want string
		}{
			{"distinct field", `{"fallback":"Outage reported","fields":[{"title":"Service","value":"Oakbridge"}]}`,
				"Outage reported\nService: Oakbridge"},
			{"field already in fallback",
				`{"fallback":"Outage reported (Service: Oakbridge)","fields":[{"title":"Service","value":"Oakbridge"},{"title":"Region","value":"west"}]}`,
				"Outage reported (Service: Oakbridge)\nRegion: west"},
			{"value that only starts a longer one", `{"fallback":"Severity: 10","fields":[{"title":"Severity","value":"1"}]}`,
				"Severity: 10\nSeverity: 1"},
			{"untitled and empty fields", `{"fallback":"Outage reported","fields":[{"value":"Oakbridge"},{}]}`,
				"Outage reported\nOakbridge"},
			{"value differing only in punctuation", `{"fallback":"Range: [1, 5)","fields":[{"title":"Range","value":"[1, 5]"}]}`,
				"Range: [1, 5)\nRange: [1, 5]"},
			{"punctuated value inside a sentence", `{"fallback":"Outage (Range: [1, 5)).","fields":[{"title":"Range","value":"[1, 5)"}]}`,
				"Outage (Range: [1, 5))."},
			{"value stated after a longer one", `{"fallback":"Severity: 10, Severity: 1","fields":[{"title":"Severity","value":"1"}]}`,
				"Severity: 10, Severity: 1"},
			{"mention the fallback shows by name",
				`{"fallback":"Owner: @Bob","mrkdwn_in":["fields"],"fields":[{"title":"Owner","value":"<@U123>"}]}`,
				"Owner: @Bob"},
			{"values are literal without mrkdwn_in",
				`{"fallback":"Alert","fields":[{"title":"Limits","value":"< 16 C or > 26 C"},{"title":"Owner","value":"<@U123> &amp; co"}]}`,
				"Alert\nLimits: < 16 C or > 26 C\nOwner: <@U123> & co"},
			{"values are rendered with mrkdwn_in",
				`{"fallback":"Alert","mrkdwn_in":["fields"],"fields":[{"title":"Limits","value":"&lt; 16 C or &gt; 26 C"},{"title":"Owner","value":"<@U123>"}]}`,
				"Alert\nLimits: < 16 C or > 26 C\nOwner: @Bob"},
			{"titles and fallback are always literal",
				`{"fallback":"Notify if < 16 C or > 26 C","mrkdwn_in":["fields"],"fields":[{"title":"If < 16 C or > 26 C","value":"ask <@U123>"}]}`,
				"Notify if < 16 C or > 26 C\nIf < 16 C or > 26 C: ask @Bob"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				var m Message
				require.NoError(t, json.Unmarshal([]byte(`{"bot_id":"B1","attachments":[`+tt.attachment+`]}`), &m))
				assert.Equal(t, tt.want, payloadText(&m, bob))
			})
		}
	})

	t.Run("plain_text is literal and mrkdwn is rendered", func(t *testing.T) {
		const limits = "Notify if temperature < 16 C or > 26 C"
		m := Message{Blocks: []Block{
			{Type: "header", Text: &BlockText{Type: "plain_text", Text: limits}},
			{Type: "section", Text: &BlockText{Type: "plain_text", Text: "Ask <@U123> &amp; wait"},
				Fields: []BlockText{{Type: "plain_text", Text: limits}, {Type: "mrkdwn", Text: "Ask <@U123>"}}},
			{Type: "section", Text: &BlockText{Type: "mrkdwn", Text: "Notify if temperature &lt; 16 C or &gt; 26 C"}},
			{Type: "context", Elements: []BlockElement{{Type: "plain_text", Text: limits}}},
		}}
		assert.Equal(t, limits+"\nAsk <@U123> & wait\n"+limits+"\nAsk @U123\n"+limits+"\n"+limits,
			payloadText(&m, lookup))
	})

	t.Run("shape-shifting block elements decode (live regression)", func(t *testing.T) {
		// Observed live: actions-block buttons carry text as an OBJECT while
		// context elements carry it as a string; both must decode, and image
		// elements (no text) must not error.
		blob := `{"type":"message","ts":"1.000001","bot_id":"B1","blocks":[
			{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Approve"}}]},
			{"type":"context","elements":[{"type":"mrkdwn","text":"requested by alice"},{"type":"image","image_url":"https://x.example/i.png","alt_text":"pic"}]}
		]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		assert.Equal(t, "requested by alice", payloadText(&m, lookup),
			"context text extracted; button labels and images are not content")
	})

	t.Run("block kit section header context", func(t *testing.T) {
		m := Message{Blocks: []Block{
			{Type: "header", Text: &BlockText{Type: "plain_text", Text: "Alert!"}},
			{Type: "section", Text: &BlockText{Type: "mrkdwn", Text: "disk *full* on <https://host.example|host>"},
				Fields: []BlockText{{Type: "mrkdwn", Text: "Sev: 1"}}},
			{Type: "context", Elements: []BlockElement{{Type: "mrkdwn", Text: "triggered 5m ago"}}},
			{Type: "rich_text"}, // duplicates message text: never extracted
			{Type: "divider"},
		}}
		assert.Equal(t, "Alert!\ndisk *full* on host (https://host.example)\nSev: 1\ntriggered 5m ago",
			payloadText(&m, lookup))
	})
}

func TestMapMessagePayloadRules(t *testing.T) {
	t.Parallel()
	lookup := func(string) string { return "" }
	unfurl := []LegacyAttachment{{Fallback: "Some Page Title — example.com"}}

	t.Run("bot message with empty text gets payload body", func(t *testing.T) {
		m := Message{TS: "1.000001", BotID: "B1", Attachments: unfurl}
		_, text := mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "Some Page Title — example.com", text)
	})

	t.Run("bot message with text appends payload", func(t *testing.T) {
		m := Message{TS: "1.000001", BotID: "B1", Text: "heads up", Attachments: unfurl}
		_, text := mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "heads up\nSome Page Title — example.com", text)
	})

	t.Run("user message with text ignores unfurl attachments", func(t *testing.T) {
		m := Message{TS: "1.000001", User: "U1", Text: "check https://example.com", Attachments: unfurl}
		_, text := mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "check https://example.com", text)
	})

	t.Run("user comment keeps forwarded messages but skips previews and top-level blocks", func(t *testing.T) {
		const blob = `{"ts":"1.000001","user":"U1","text":"please look <@U123>","attachments":[
			{"is_share":true,"fallback":"Review request","text":"ask <@U456>","mrkdwn_in":["text"]},
			{"text":"preview <@U789>"},
			{"is_share":true,"fallback":"bob: deploy tomorrow","text":"deploy tomorrow"}
		],"blocks":[{"type":"section","text":{"type":"mrkdwn","text":"extra <@U999>"}}]}`
		var m Message
		require.NoError(t, json.Unmarshal([]byte(blob), &m))
		_, text := mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "please look @U123\n---------- Forwarded message ----------\nReview request\nask @U456\n---------- Forwarded message ----------\nbob: deploy tomorrow", text)
		assert.Equal(t, []string{"U123"}, m.MentionedUserIDs())

		m.Text = "done"
		m.Attachments = m.Attachments[:1]
		m.Attachments[0].Text = "migration steps\ndone\nrollback pending"
		_, text = mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "done\n---------- Forwarded message ----------\nReview request\nmigration steps\ndone\nrollback pending", text)

		m.Text = ""
		m.Blocks = nil
		_, text = mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "Review request\nmigration steps\ndone\nrollback pending", text)

		const botBlob = `{"ts":"1.000001","bot_id":"B1","text":"Can you confirm?",
			"attachments":[{"is_share":true,"fallback":"bob: deploy tomorrow","text":"deploy tomorrow"}],
			"blocks":[{"type":"section","text":{"type":"mrkdwn","text":"Can you confirm?"}}]}`
		var bot Message
		require.NoError(t, json.Unmarshal([]byte(botBlob), &bot))
		_, text = mapMessage(&bot, "C1", 1, 1, false, lookup)
		assert.Equal(t, "bob: deploy tomorrow\nCan you confirm?", text)
	})

	t.Run("notification text appears once when blocks repeat it", func(t *testing.T) {
		section := func(textType, text string) Block {
			return Block{Type: "section", Text: &BlockText{Type: textType, Text: text}}
		}
		tests := []struct {
			name   string
			text   string
			blocks []Block
			want   string
		}{
			{"only section", "Build approved", []Block{section("mrkdwn", "Build approved")}, "Build approved"},
			{"one of several sections", "Build approved",
				[]Block{section("mrkdwn", "Build approved"), section("mrkdwn", "Ready to ship")},
				"Build approved\nReady to ship"},
			{"escaped text matches literal section", "Load &gt; 90%",
				[]Block{section("plain_text", "Load > 90%")}, "Load > 90%"},
			{"distinct introduction", "Deployment", []Block{section("mrkdwn", "Build approved")}, "Deployment\nBuild approved"},
			{"introduction starting the section line", "Build", []Block{section("mrkdwn", "Build approved")}, "Build\nBuild approved"},
			{"repetition within a section", "Retrying", []Block{section("mrkdwn", "Retrying\nRetrying")}, "Retrying\nRetrying"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				m := Message{TS: "1.000001", BotID: "B1", Text: tt.text, Blocks: tt.blocks}
				msg, text := mapMessage(&m, "C1", 1, 1, false, lookup)
				assert.Equal(t, tt.want, text)
				assert.Equal(t, tt.want, msg.Snippet.String)
			})
		}
	})

	t.Run("files placeholder still applies when no payload", func(t *testing.T) {
		m := Message{TS: "1.000001", User: "U1", Files: []File{{Name: "a.png"}}}
		_, text := mapMessage(&m, "C1", 1, 1, false, lookup)
		assert.Equal(t, "[file: a.png]", text)
	})
}

func TestConversationTypeAndTitle(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	lookup := func(id string) string {
		if id == "UALICE" {
			return "Alice"
		}
		return ""
	}
	channel := &Conversation{IsChannel: true, Name: "general"}
	assert.Equal("channel", conversationType(channel))
	assert.Equal("#general", conversationTitle(channel, lookup))

	im := &Conversation{IsIM: true, User: "UALICE"}
	assert.Equal("direct_chat", conversationType(im))
	assert.Equal("Alice", conversationTitle(im, lookup))

	mpim := &Conversation{IsMpim: true, Name: "mpdm-a--b-1"}
	assert.Equal("group_chat", conversationType(mpim))
	assert.Equal("mpdm-a--b-1", conversationTitle(mpim, lookup))
}
