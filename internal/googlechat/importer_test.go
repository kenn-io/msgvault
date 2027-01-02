package googlechat

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil"
)

func write(t *testing.T, root, name, content string) {
	t.Helper()
	testutil.WriteFile(t, root, name, []byte(content))
}

func fixtureMessages(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/takeout/Takeout/Google Chat/Groups/DM synthetic-dm/messages.json")
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

func TestImportGoogleChatCounts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: " OWNER@example.com ", Roots: []string{"testdata/takeout"}, AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(4, summary.MessagesAdded)
	assert.Equal(2, summary.Conversations)
	assert.Equal(1, summary.MembershipWithoutMessages)
	assert.Equal(1, summary.DatesUnparsed)
	assert.Equal(1, summary.Unsupported)
	assert.Equal(1, summary.UnknownSenders)
	assert.Equal(1, summary.AttachmentsStored)
	assert.Equal(1, summary.AttachmentsMissing)
	var senders, conversations int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type='from'`).Scan(&senders))
	assert.Equal(3, senders)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM conversations WHERE message_count>0`).Scan(&conversations))
	assert.Equal(2, conversations)
	var fromMe bool
	var sent sql.NullTime
	var metadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me, sent_at, metadata FROM messages WHERE source_message_id = 'group/topic/message'`).Scan(&fromMe, &sent, &metadata))
	assert.True(fromMe)
	require.True(sent.Valid)
	assert.True(time.Date(2021, 1, 18, 13, 27, 33, 0, time.UTC).Equal(sent.Time))
	var meta map[string]any
	require.NoError(json.Unmarshal([]byte(metadata), &meta))
	assert.Equal("topic-a", meta["topic_id"])
	assert.Equal("DM synthetic-dm", meta["group_id"])
	assert.NotContains(metadata, "peer@example.net", "message metadata must not copy the roster")
}
func TestImportGoogleChatReplayKeepsSnapshot(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{"testdata/takeout"}, AttachmentsDir: t.TempDir()}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id='group/topic/message'`).Scan(&id))
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	// A partial later export retains the original raw message.
	root := t.TempDir()
	write(t, root, "Groups/DM synthetic-dm/messages.json", strings.Replace(fixtureMessages(t), "Bodyneedle synthetic", "replacement", 1))
	opts.Roots = []string{root}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.MessagesAdded)
	assert.Equal(1, summary.Duplicates)
	assert.Zero(summary.AttachmentsMissing)
	rawAfter, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	assert.Equal(string(raw), string(rawAfter))
}
func TestImportGoogleChatAccountScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{"testdata/takeout"}, AttachmentsDir: t.TempDir()}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	opts.Roots = []string{"testdata/takeout/Takeout/Google Chat/Groups"}
	opts.Me = "other@example.com"
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(4, summary.MessagesAdded)
	var sources int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sources WHERE source_type='google_chat'`).Scan(&sources))
	assert.Equal(2, sources)
}

func TestImportGoogleChatMultipartRepairAndOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "reverse"}[reverse], func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			a, b := t.TempDir(), t.TempDir()
			write(t, a, "Google Chat/Groups/DM test/messages.json", fixtureMessages(t))
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{a}, AttachmentsDir: t.TempDir()}
			summary, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(1, summary.AttachmentsMissing)
			replay, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(1, replay.AttachmentsMissing)
			write(t, b, "Groups/DM test/File-example.txt", "")
			opts.Roots = []string{a, b}
			if reverse {
				opts.Roots = []string{b, a}
			}
			summary, err = Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(1, summary.Duplicates)
			assert.Equal(1, summary.AttachmentsStored)
			var path, hash string
			var size int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path,content_hash,size FROM attachments`).Scan(&path, &hash, &size))
			assert.Equal("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", hash)
			assert.Zero(size)
			data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
			require.NoError(err)
			assert.Empty(data)
		})
	}
}

func TestImportGoogleChatValidation(t *testing.T) {
	for _, tc := range []struct{ name, me, data, want string }{
		{"display address", "Example <owner@example.com>", fixtureMessages(t), "--me"},
		{"trailing", "owner@example.com", fixtureMessages(t) + ` {}`, "JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "Groups/DM a/messages.json", tc.data)
			summary, err := Import(t.Context(), testutil.NewTestStore(t), ImportOptions{Me: tc.me, Roots: []string{root}})
			require.ErrorContains(t, err, tc.want)
			assert.Zero(t, summary.MessagesAdded)
		})
	}
}

func TestImportGoogleChatMediaSafety(t *testing.T) {
	for _, tc := range []struct{ name, ref string }{{"traversal", "../secret"}, {"escaped symlink", "escape.txt"}, {"oversized", "large.txt"}, {"nonregular", "directory"}} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			a, b := t.TempDir(), t.TempDir()
			require.NoError(os.MkdirAll(filepath.Join(b, "Groups"), 0700))
			encodedRef, err := json.Marshal(tc.ref)
			require.NoError(err)
			write(t, a, "Groups/DM a/messages.json", strings.ReplaceAll(fixtureMessages(t), `"File-example.txt"`, string(encodedRef)))
			dir := filepath.Join(a, "Groups/DM a")
			switch tc.name {
			case "traversal":
				write(t, a, "Groups/secret", "outside the conversation")
			case "nonregular":
				require.NoError(os.Mkdir(filepath.Join(dir, tc.ref), 0700))
			case "escaped symlink":
				write(t, b, "secret", "secret")
				require.NoError(os.Symlink(filepath.Join(b, "secret"), filepath.Join(dir, tc.ref)))
			case "oversized":
				f, err := os.Create(filepath.Join(dir, tc.ref))
				require.NoError(err)
				require.NoError(f.Truncate(251 << 20)) //nolint:kennlint // benchtest: sparse file above the size limit
				require.NoError(f.Close())
			}
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{a, b}, AttachmentsDir: t.TempDir()}
			summary, err := Import(t.Context(), st, opts)
			require.NoError(err)
			replay, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(summary.AttachmentsMissing, replay.AttachmentsMissing)
			assert.Equal(summary.AttachmentsUnsupported, replay.AttachmentsUnsupported)
			assert.Equal(summary.AttachmentsOversized, replay.AttachmentsOversized)
			assert.Equal(1, summary.AttachmentsMissing)
			assert.Zero(summary.AttachmentsStored)
			if tc.name == "nonregular" || tc.name == "traversal" {
				assert.Equal(1, summary.AttachmentsUnsupported)
			}
			if tc.name == "oversized" {
				assert.Equal(1, summary.AttachmentsOversized)
				var reason, state string
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason,attachment_state FROM attachments`).Scan(&reason, &state))
				assert.Equal("size_cap", reason)
				assert.Equal("skipped", state)
			}
		})
	}
}

func TestImportGoogleChatMembershipIsAdditiveOnDuplicateReplay(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/Space a/messages.json", fixtureMessages(t))
	write(t, root, "Groups/Space a/group_info.json", `{"members":[{"email":"peer@example.net","name":"Example Peer"}]}`)
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	write(t, root, "Groups/Space a/group_info.json", `{"members":[{"email":"later@example.org","name":"Example Later"}]}`)
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.Duplicates)
	var n int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM conversation_participants`).Scan(&n))
	assert.Equal(3, n, "original member, original sender and later member remain")
}

func TestImportGoogleChatConflictingDuplicateRecord(t *testing.T) {
	for _, mode := range []string{"same conversation", "cross conversation"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			first := strings.TrimSuffix(strings.TrimPrefix(fixtureMessages(t), `{"messages":[`), `]}`)
			later := strings.ReplaceAll(first, "group/topic/message", "group/topic/later")
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
			if mode == "same conversation" {
				write(t, root, "Groups/DM a/messages.json", `{"messages":[`+first+`,`+strings.Replace(first, "Bodyneedle", "changed", 1)+`,`+later+`]}`)
			} else {
				write(t, root, "Groups/DM a/messages.json", fixtureMessages(t))
				_, err := Import(t.Context(), st, opts)
				require.NoError(err)
				write(t, root, "Groups/DM a/messages.json", strings.ReplaceAll(fixtureMessages(t), "group/topic/message", "group/topic/new"))
				write(t, root, "Groups/Space b/messages.json", fixtureMessages(t))
				write(t, root, "Groups/Space c/messages.json", `{"messages":[`+later+`]}`)
			}
			for _, replay := range []bool{false, true} {
				summary, err := Import(t.Context(), st, opts)
				require.NoError(err)
				assert.Equal(1, summary.Unsupported)
				if replay {
					assert.Zero(summary.MessagesAdded)
					assert.Equal(2, summary.Duplicates)
				} else {
					assert.EqualValues(2, summary.MessagesAdded)
				}
			}
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id='group/topic/message'`).Scan(&id))
			raw, err := st.GetMessageRawContext(t.Context(), id)
			require.NoError(err)
			assert.Equal(first, string(raw))
		})
	}
}

func TestImportGoogleChatReplayKeepsOriginalMediaSlots(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	original := strings.Replace(fixtureMessages(t), `"export_name":"File-example.txt"`, `"export_name":"File-example.txt"},{"original_name":"second.txt","export_name":"File-second.txt"`, 1)
	write(t, root, "Groups/DM a/messages.json", original)
	write(t, root, "Groups/DM a/File-example.txt", "first bytes")
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
	assert.Equal(1, summary.AttachmentsMissing)
	// A changed export moves a different attachment into the missing array slot.
	// Repair must use the archived provider reference, never the new slot order.
	write(t, root, "Groups/DM a/messages.json", strings.ReplaceAll(original, "File-second.txt", "File-other.txt"))
	write(t, root, "Groups/DM a/File-other.txt", "wrong bytes")
	write(t, root, "Groups/DM a/File-second.txt", "second bytes")
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
	var path string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments WHERE source_part_key = 'file:1'`).Scan(&path))
	content, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, path))
	require.NoError(err)
	assert.Equal("second bytes", string(content))
}

// A later export can hand an archived filename to another message. Repair must
// follow the archived message's own reference in that export, or stay missing.
func TestImportGoogleChatRepairIgnoresReassignedExportName(t *testing.T) {
	const (
		draft  = `{"message_id":"draft","attached_files":[%s]}`
		final  = `{"message_id":"final","attached_files":[{"original_name":"budget.txt","export_name":"File-budget.txt"}]}`
		first  = `{"original_name":"budget.txt","export_name":"File-budget.txt"}`
		second = `{"original_name":"budget.txt","export_name":"File-budget(1).txt"}`
		third  = `{"original_name":"budget.txt","export_name":"File-budget(2).txt"}`
		// Neither message can be imported, but both still name their files.
		badText = `{"message_id":"final","text":5,"attached_files":[{"original_name":"budget.txt","export_name":"File-budget.txt"}]}`
		badFile = `{"message_id":"final","attached_files":[5,{"original_name":5,"export_name":"File-budget.txt"}]}`
	)
	export := func(draftFiles string, others ...string) string {
		return `{"messages":[` + strings.Join(append(others, strings.Replace(draft, "%s", draftFiles, 1)), ",") + `]}`
	}
	for _, tc := range []struct {
		name, archived, later string
		want                  map[string]string
		missing               int
	}{
		{
			name:     "renamed attachment",
			archived: export(first),
			later:    export(second, final),
			want:     map[string]string{"draft/file:0": "Draft 500", "final/file:0": "Approved 800"},
		},
		{
			name:     "renamed attachment among distinct names",
			archived: export(first + `,{"original_name":"notes.txt","export_name":"File-notes.txt"}`),
			later:    export(`{"original_name":"notes.txt","export_name":"File-notes.txt"},`+second, final),
			want:     map[string]string{"draft/file:0": "Draft 500", "draft/file:1": "Draft notes", "final/file:0": "Approved 800"},
		},
		{
			name:     "two repeated names renamed",
			archived: export(first + "," + second),
			later:    export(second+","+third, final),
			want:     map[string]string{"draft/file:0": "", "draft/file:1": "", "final/file:0": "Approved 800"},
			missing:  2,
		},
		{
			name:     "one of two repeated names removed",
			archived: export(first + "," + second),
			later:    export(second, final),
			want:     map[string]string{"draft/file:0": "", "draft/file:1": "", "final/file:0": "Approved 800"},
			missing:  2,
		},
		{
			name:     "repeated name added",
			archived: export(first),
			later:    export(second+","+third, final),
			want:     map[string]string{"draft/file:0": "", "final/file:0": "Approved 800"},
			missing:  1,
		},
		{
			name:     "attachment gone from the later export",
			archived: export(first),
			later:    export("", final),
			want:     map[string]string{"draft/file:0": "", "final/file:0": "Approved 800"},
			missing:  1,
		},
		{
			name:     "name claimed by a record without an ID",
			archived: export(first),
			later:    export("", strings.Replace(final, `"message_id":"final",`, "", 1)),
			want:     map[string]string{"draft/file:0": ""},
			missing:  1,
		},
		{
			name:     "name claimed by a record with an unreadable field",
			archived: export(first),
			later:    export(second, badText),
			want:     map[string]string{"draft/file:0": "Draft 500"},
		},
		{
			name:     "name claimed by an unreadable attachment reference",
			archived: export(first),
			later:    export(second, badFile),
			want:     map[string]string{"draft/file:0": "Draft 500"},
		},
		{
			name:     "different attachment without an original name",
			archived: export(`{"export_name":"File-budget.txt"}`),
			later:    export(`{"export_name":"File-budget(2).txt"}`, final),
			want:     map[string]string{"draft/file:0": "", "final/file:0": "Approved 800"},
			missing:  1,
		},
		{
			name:     "unchanged attachment without an original name",
			archived: export(`{"export_name":"File-budget.txt"}`),
			later:    export(`{"export_name":"File-budget.txt"}`),
			want:     map[string]string{"draft/file:0": "Approved 800"},
		},
		{
			name:     "unchanged repeated names",
			archived: export(first + "," + second),
			later:    export(first + "," + second),
			want:     map[string]string{"draft/file:0": "Approved 800", "draft/file:1": "Draft 500"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			before, after := t.TempDir(), t.TempDir()
			write(t, before, "Groups/DM a/messages.json", tc.archived)
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{before}, AttachmentsDir: t.TempDir()}
			_, err := Import(t.Context(), st, opts)
			require.NoError(err)

			write(t, after, "Groups/DM a/messages.json", tc.later)
			write(t, after, "Groups/DM a/File-budget.txt", "Approved 800")
			write(t, after, "Groups/DM a/File-budget(1).txt", "Draft 500")
			write(t, after, "Groups/DM a/File-budget(2).txt", "Draft 650")
			write(t, after, "Groups/DM a/File-notes.txt", "Draft notes")
			opts.Roots = []string{after}
			summary, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(tc.missing, summary.AttachmentsMissing)
			assert.Equal(tc.want, storedMedia(t, st, opts.AttachmentsDir))
		})
	}
}

// storedMedia maps "message/slot" to its archived bytes, empty when missing.
func storedMedia(t *testing.T, st *store.Store, dir string) map[string]string {
	t.Helper()
	require := require.New(t)
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.source_message_id, a.source_part_key, a.storage_path
		FROM attachments a JOIN messages m ON m.id = a.message_id`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	media := map[string]string{}
	for rows.Next() {
		var message, slot, path string
		require.NoError(rows.Scan(&message, &slot, &path))
		media[message+"/"+slot] = ""
		if path != "" {
			content, err := os.ReadFile(filepath.Join(dir, path))
			require.NoError(err)
			media[message+"/"+slot] = string(content)
		}
	}
	require.NoError(rows.Err())
	return media
}

// Public export derivatives retain provider structure, with wholly replaced
// identities/content/media and documented publisher irregularities. See testdata.
func TestImportGoogleChatRedactedPublicExports(t *testing.T) {
	for _, tc := range []struct {
		name            string
		messages        int64
		stored, missing int
	}{
		{"civic", 10, 5, 1},
		{"niimpy", 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			opts := ImportOptions{Me: "person1@example.com", Roots: []string{filepath.Join("testdata", "redacted-public", tc.name)}, AttachmentsDir: t.TempDir()}
			summary, err := Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Equal(tc.messages, summary.MessagesAdded)
			assert.Equal(tc.stored, summary.AttachmentsStored)
			assert.Equal(tc.missing, summary.AttachmentsMissing)
			assert.Zero(summary.DatesUnparsed)
			assert.Zero(summary.UnknownSenders)
			assert.Zero(summary.Unsupported)
			var count int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM messages WHERE sent_at IS NOT NULL`).Scan(&count))
			assert.Equal(tc.messages, count)
			files, err := filepath.Glob(filepath.Join(opts.Roots[0], "Groups", "*", "messages.json"))
			require.NoError(err)
			require.Len(files, 1)
			input, err := os.ReadFile(files[0])
			require.NoError(err)
			var envelope struct {
				Messages []jsontext.Value `json:"messages"`
			}
			require.NoError(json.Unmarshal(input, &envelope))
			for _, record := range envelope.Messages {
				var provider message
				require.NoError(json.Unmarshal(record, &provider))
				var id int64
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), provider.ID).Scan(&id))
				emoji := map[string]string{
					"QKEMddQcZK8/UM1YyBweHch/UM1YyBweHch": "👍",
					"QKEMddQcZK8/u2CEwnopcPU/u2CEwnopcPU": "😋",
				}[provider.ID]
				if emoji != "" {
					pid, err := st.EmailParticipantContext(t.Context(), opts.Me)
					require.NoError(err)
					got, err := st.MessageReactionsBatchContext(t.Context(), []int64{id})
					require.NoError(err)
					assert.Equal([]store.ReactionRef{{ParticipantID: pid, Type: "emoji", Value: emoji}}, got[id])
				}
				raw, err := st.GetMessageRawContext(t.Context(), id)
				require.NoError(err)
				assert.Equal(string(record), string(raw), "all optional metadata and absent text remain intact")
			}
			summary, err = Import(t.Context(), st, opts)
			require.NoError(err)
			assert.Zero(summary.MessagesAdded)
			assert.EqualValues(tc.messages, summary.Duplicates)
			assert.Zero(summary.AttachmentsStored)
			assert.Equal(tc.missing, summary.AttachmentsMissing)
		})
	}
}

func TestImportGoogleChatConversationKindRequiresRosterEvidence(t *testing.T) {
	for _, tc := range []struct{ name, group, roster, want string }{
		{"missing roster", "DM test", "", "chat"},
		{"empty roster", "DM test", `{"members":[]}`, "chat"},
		{"partial roster", "DM test", `{"members":[{"email":"owner@example.com"}]}`, "chat"},
		{"two person DM", "DM test", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"}]}`, "direct_chat"},
		{"duplicate owner", "DM test", `{"members":[{"email":"owner@example.com"},{"email":"owner@example.com"}]}`, "chat"},
		{"unknown peer", "DM test", `{"members":[{"email":"owner@example.com"},{}]}`, "chat"},
		{"group DM", "DM test", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"},{"email":"third@example.com"}]}`, "group_chat"},
		{"space", "Space test", "", "group_chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			root := t.TempDir()
			write(t, root, "Groups/"+tc.group+"/messages.json", fixtureMessages(t))
			if tc.roster != "" {
				write(t, root, "Groups/"+tc.group+"/group_info.json", tc.roster)
			}
			st := testutil.NewTestStore(t)
			_, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
			require.NoError(err)
			var kind string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
			assert.Equal(tc.want, kind)
		})
	}
}

func TestGoogleChatDirectUpgrade(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM verified/group_info.json", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"}]}`)
	incoming := strings.ReplaceAll(fixtureMessages(t), "owner@example.com", "peer@example.com")
	write(t, root, "Groups/DM verified/messages.json", incoming)
	write(t, root, "Groups/DM outgoing/group_info.json", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"}]}`)
	write(t, root, "Groups/DM outgoing/messages.json", strings.ReplaceAll(fixtureMessages(t), "group/topic/message", "outgoing"))
	write(t, root, "Groups/DM sparse/messages.json", strings.ReplaceAll(incoming, "group/topic/message", "other"))
	write(t, root, "Groups/DM unverified/messages.json", `{"messages":[
		{"message_id":"unverified/in","creator":{"email":"peer@example.com"},"text":"hello"},
		{"message_id":"unverified/out","creator":{"email":"owner@example.com"},"text":"hi"}
	]}`)
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
	_, err := Import(ctx, st, opts)
	require.NoError(t, err)

	var ownerID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM participants WHERE email_address = 'owner@example.com'`).Scan(&ownerID))
	primaryID, err := st.EnsureParticipantContext(ctx, "primary@example.org", "Owner Primary", "example.org")
	require.NoError(t, err)
	require.NoError(t, st.MergeParticipantsContext(ctx, ownerID, primaryID))

	// Restore the state left by the previous importer.
	for _, stmt := range []string{
		`UPDATE conversations SET conversation_type = 'chat'`,
		`DELETE FROM applied_migrations WHERE name = 'google_chat_direct_v1'`,
		`UPDATE archive_metadata SET value = '73' WHERE key = 'schema_version'`,
	} {
		_, err = st.DB().ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	require.NoError(t, st.InitSchemaContext(ctx))
	check := func() {
		t.Helper()
		for group, want := range map[string]string{
			"DM verified":   "direct_chat",
			"DM outgoing":   "direct_chat",
			"DM sparse":     "chat",
			"DM unverified": "chat",
		} {
			var kind string
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT conversation_type FROM conversations WHERE source_conversation_id = ?`), group).Scan(&kind))
			assert.Equal(t, want, kind, group)
		}
	}
	check()
	replay := t.TempDir()
	write(t, replay, "Groups/DM verified/messages.json", incoming)
	opts.Roots = []string{replay}
	_, err = Import(ctx, st, opts)
	require.NoError(t, err)
	check()
}

func TestImportGoogleChatGroupDMTypeSurvivesPartialReplay(t *testing.T) {
	t.Run("missing or sparse roster replay retains group_chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		first := t.TempDir()
		write(t, first, "Groups/DM circle/messages.json", fixtureMessages(t))
		write(t, first, "Groups/DM circle/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"},{"email":"third@example.com","name":"Third"}]}`)
		opts.Roots = []string{first}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		// Replay without group_info.json keeps group_chat.
		withoutRoster := t.TempDir()
		write(t, withoutRoster, "Groups/DM circle/messages.json", fixtureMessages(t))
		opts.Roots = []string{withoutRoster}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		var kind string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)

		// Replay with a sparse 2-member roster and a new incoming message keeps group_chat
		// and does not synthesize a 1:1 DM to-recipient.
		sparse := t.TempDir()
		write(t, sparse, "Groups/DM circle/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, sparse, "Groups/DM circle/messages.json", `{"messages":[{"creator":{"name":"Peer","email":"peer@example.com"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"group update","message_id":"group/topic/incoming"}]}`)
		opts.Roots = []string{sparse}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)
		var toCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&toCount))
		assert.Zero(toCount)
	})

	t.Run("later roster promotes chat to group_chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		first := t.TempDir()
		write(t, first, "Groups/DM growing/messages.json", fixtureMessages(t))
		write(t, first, "Groups/DM growing/group_info.json", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"}]}`)
		opts.Roots = []string{first}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		var kind string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("direct_chat", kind)

		// Additive membership reaching 3 unique participants promotes to group_chat.
		second := t.TempDir()
		write(t, second, "Groups/DM growing/group_info.json", `{"members":[{"email":"owner@example.com"},{"email":"third@example.com"}]}`)
		opts.Roots = []string{second}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)
	})

	t.Run("third sender in messages classifies two-member DM as group_chat on first import", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM trio/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, root, "Groups/DM trio/messages.json", `{"messages":[`+
			`{"creator":{"name":"Peer","email":"peer@example.com"},"created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC","text":"from peer","message_id":"group/topic/m1"},`+
			`{"creator":{"name":"Third","email":"third@example.com"},"created_date":"Monday, January 18, 2021 at 1:28:33 PM UTC","text":"from third","message_id":"group/topic/m2"}`+
			`]}`)
		_, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
		require.NoError(err)

		var kind string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)
		var toCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&toCount))
		assert.Zero(toCount)
	})

	t.Run("third sender arriving in replay promotes two-person DM to group_chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		first := t.TempDir()
		write(t, first, "Groups/DM expanding/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, first, "Groups/DM expanding/messages.json", fixtureMessages(t))
		opts.Roots = []string{first}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		second := t.TempDir()
		write(t, second, "Groups/DM expanding/messages.json", `{"messages":[{"creator":{"name":"Third","email":"third@example.com"},"created_date":"Monday, January 18, 2021 at 1:29:33 PM UTC","text":"joining late","message_id":"group/topic/late"}]}`)
		opts.Roots = []string{second}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		var kind string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)
	})

	t.Run("merged peer alias does not promote two-person DM to group_chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		first := t.TempDir()
		write(t, first, "Groups/DM merged/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, first, "Groups/DM merged/messages.json", fixtureMessages(t))
		opts.Roots = []string{first}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		// Merge peer@example.com into another participant with a different primary email.
		var peerID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE email_address = ?`), "peer@example.com").Scan(&peerID))
		primaryID, err := st.EnsureParticipantContext(t.Context(), "primary@example.org", "Peer Primary", "example.org")
		require.NoError(err)
		require.NoError(st.MergeParticipantsContext(t.Context(), peerID, primaryID))

		// Reimporting with the original roster and new messages from the merged primary address
		// and the original peer address must remain a 1:1 DM and attribute both to owner.
		second := t.TempDir()
		write(t, second, "Groups/DM merged/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, second, "Groups/DM merged/messages.json", `{"messages":[`+
			`{"creator":{"name":"Peer Primary","email":"primary@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"from merged primary","message_id":"group/topic/after-merge-primary"},`+
			`{"creator":{"name":"Peer","email":"peer@example.com"},"created_date":"Monday, January 18, 2021 at 1:30:30 PM UTC","text":"from original alias","message_id":"group/topic/after-merge-alias"}`+
			`]}`)
		opts.Roots = []string{second}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		var kind string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("direct_chat", kind)
		var toCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&toCount))
		assert.Equal(2, toCount)
		_, toMatches, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{ToAddrs: []string{"owner@example.com"}}, 0, 10)
		require.NoError(err)
		assert.Equal(int64(2), toMatches)

		// Both new messages must resolve to the surviving merged participant without
		// creating a duplicate participant row, while keeping the exported alias email
		// in message_recipients and search, and appearing in sender-filtered person results.
		var aliasRowCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT count(*) FROM participants WHERE LOWER(email_address) = ?`), "peer@example.com").Scan(&aliasRowCount))
		assert.Zero(aliasRowCount)

		var primaryMsgID, aliasMsgID, primarySenderID, aliasSenderID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id, sender_id FROM messages WHERE source_message_id = ?`), "group/topic/after-merge-primary").Scan(&primaryMsgID, &primarySenderID))
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id, sender_id FROM messages WHERE source_message_id = ?`), "group/topic/after-merge-alias").Scan(&aliasMsgID, &aliasSenderID))
		assert.Equal(primaryID, primarySenderID)
		assert.Equal(primaryID, aliasSenderID)

		var aliasRecipPID int64
		var aliasRecipEmail string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT participant_id, email_address FROM message_recipients WHERE message_id = ? AND recipient_type = 'from'`), aliasMsgID).Scan(&aliasRecipPID, &aliasRecipEmail))
		assert.Equal(primaryID, aliasRecipPID)
		assert.Equal("peer@example.com", aliasRecipEmail)

		_, fromPrimary, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{FromAddrs: []string{"primary@example.org"}}, 0, 10)
		require.NoError(err)
		assert.Equal(int64(2), fromPrimary)
		_, ftsAlias, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"peer@example.com"}}, 0, 10)
		require.NoError(err)
		assert.Equal(int64(1), ftsAlias)

		fromScope := personscope.Scope{ParticipantIDs: []int64{primaryID}, Directions: []personscope.Direction{personscope.FromPerson}}
		provenance, err := st.PersonProvenanceForMessages(t.Context(), []int64{primaryMsgID, aliasMsgID}, fromScope)
		require.NoError(err)
		require.NotNil(provenance[primaryMsgID])
		require.NotNil(provenance[aliasMsgID])
		assert.Equal([]personscope.Role{personscope.RoleFrom}, provenance[primaryMsgID].Roles)
		assert.Equal([]personscope.Role{personscope.RoleFrom}, provenance[aliasMsgID].Roles)

		// A replay with only the merged primary address in messages also keeps direct_chat and to: owner.
		primaryOnly := t.TempDir()
		write(t, primaryOnly, "Groups/DM merged/group_info.json", `{"members":[{"email":"owner@example.com","name":"Owner"},{"email":"peer@example.com","name":"Peer"}]}`)
		write(t, primaryOnly, "Groups/DM merged/messages.json", `{"messages":[{"creator":{"name":"Peer Primary","email":"primary@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:45 PM UTC","text":"primary only replay","message_id":"group/topic/primary-only"}]}`)
		opts.Roots = []string{primaryOnly}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("direct_chat", kind)
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&toCount))
		assert.Equal(3, toCount)

		// A genuine third member still promotes the conversation to group_chat.
		third := t.TempDir()
		write(t, third, "Groups/DM merged/messages.json", `{"messages":[{"creator":{"name":"Third","email":"third@example.com"},"created_date":"Monday, January 18, 2021 at 1:31:00 PM UTC","text":"third joins","message_id":"group/topic/third"}]}`)
		opts.Roots = []string{third}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
		assert.Equal("group_chat", kind)
	})
}

func TestImportGoogleChatRunAccounting(t *testing.T) {
	for _, mode := range []string{"completed", "failed", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			root := t.TempDir()
			write(t, root, "Groups/DM a/messages.json", fixtureMessages(t))
			if mode == "failed" {
				write(t, root, "Groups/Space b/messages.json", `{"messages":[`)
			}
			if mode == "cancelled" {
				write(t, root, "Groups/Space b/messages.json", strings.ReplaceAll(fixtureMessages(t), "group/topic/message", "group/topic/second"))
			}
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
			var summary *ImportSummary
			var err error
			if mode == "cancelled" {
				summary, err = cancelAfterCommittedMessage(t, st, opts)
			} else {
				summary, err = Import(t.Context(), st, opts)
			}
			statusWant := "failed"
			if mode == "completed" {
				require.NoError(err)
				statusWant = "completed"
			} else {
				require.Error(err)
			}
			require.EqualValues(1, summary.MessagesAdded)
			var status string
			var processed, added int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status,messages_processed,messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &processed, &added))
			assert.Equal(statusWant, status)
			assert.EqualValues(1, processed)
			assert.Equal(summary.MessagesAdded, added)
			if mode == "cancelled" {
				require.ErrorIs(err, context.Canceled)
				replay, replayErr := Import(t.Context(), st, opts)
				require.NoError(replayErr)
				assert.EqualValues(2, replay.MessagesAdded+int64(replay.Duplicates))
				assert.Positive(replay.Duplicates)
			}
			if mode == "completed" {
				_, err = Import(t.Context(), st, opts)
				require.NoError(err)
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT messages_processed,messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&processed, &added))
				assert.EqualValues(1, processed)
				assert.Zero(added)
			}
		})
	}
}

// A known email can exist without a name before Takeout supplies that name.
// Use public Store setup and the real importer; no provider/user data is read.
func TestImportGoogleChatFillsMissingParticipantName(t *testing.T) {
	for _, tc := range []struct{ name, existing, want string }{
		{"nameless", "", "Synthetic Sender"},
		{"curated", "Kept Name", "Kept Name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewTestStore(t)
			pid, err := st.EnsureParticipantContext(t.Context(), "sender@example.com", tc.existing, "example.com")
			require.NoError(err)
			root := t.TempDir()
			write(t, root, "Groups/DM synthetic/group_info.json", `{"members":[{"email":"sender@example.com"}]}`)
			testutil.WriteFile(t, root, "Groups/DM synthetic/messages.json", []byte(`{"messages":[{"message_id":"synthetic/topic/message","creator":{"email":"sender@example.com","name":"Synthetic Sender","user_type":"Human"},"text":"synthetic body","created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"}]}`))
			summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
			require.NoError(err)
			require.EqualValues(1, summary.MessagesAdded)
			var name string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(display_name,'') FROM participants WHERE id = ?`), pid).Scan(&name))
			assert.Equal(t, tc.want, name, "Takeout should fill a missing name and preserve an existing one")
		})
	}
	t.Run("source removal drops name support on cold chat participant", func(t *testing.T) {
		require := require.New(t)
		st := testutil.NewTestStore(t)
		slackSource, err := st.GetOrCreateSourceContext(t.Context(), "slack", "workspace-cold")
		require.NoError(err)
		coldConvID, err := st.EnsureConversationWithTypeContext(t.Context(), slackSource.ID, "C-cold", "channel", "Cold Room")
		require.NoError(err)
		require.NoError(st.SetConversationPolicyOverride(t.Context(), slackSource.ID, "C-cold", conversationpolicy.Cold))
		pid, err := st.EnsureParticipantContext(t.Context(), "shared@example.com", "", "example.com")
		require.NoError(err)
		_, err = st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID:        slackSource.ID,
			ConversationID:  coldConvID,
			SourceMessageID: "slack-cold-1",
			MessageType:     "slack",
			SenderID:        sql.NullInt64{Int64: pid, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.EnsureConversationParticipantContext(t.Context(), coldConvID, pid, "member"))

		root := t.TempDir()
		write(t, root, "Groups/DM synthetic/group_info.json", `{"members":[{"email":"shared@example.com","name":"Chat Imported Name"}]}`)
		write(t, root, "Groups/DM synthetic/messages.json", `{"messages":[{"message_id":"synthetic/topic/shared","creator":{"email":"shared@example.com","name":"Chat Imported Name","user_type":"Human"},"text":"synthetic body","created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"}]}`)
		summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
		require.NoError(err)
		require.EqualValues(1, summary.MessagesAdded)

		eligibleNameCount := func(value string) int {
			var count int
			err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM participants p WHERE p.id = ? AND `+
				store.FullParticipantNameWhere("p.id", "?")), pid, value, value).Scan(&count)
			require.NoError(err)
			return count
		}
		assert.Equal(t, 1, eligibleNameCount("Chat Imported Name"))
		require.NoError(testutil.RemoveSource(st, summary.SourceID))
		assert.Zero(t, eligibleNameCount("Chat Imported Name"))
	})
}

func TestImportGoogleChatReplayIdentityFence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM a/messages.json", fixtureMessages(t))
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	before, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_raw SET raw_format='future_google_chat'`)
	require.NoError(err)
	summary, err := Import(t.Context(), st, opts)
	assert.Zero(summary.MessagesAdded)
	require.ErrorContains(err, "stored raw format")
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	assert.Equal(before, raw)
}

func TestImportGoogleChatRootAliasesKeepMedia(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Takeout/Google Chat/Groups/DM a/messages.json", fixtureMessages(t))
	write(t, root, "Takeout/Google Chat/Groups/DM a/File-example.txt", "synthetic")
	summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{filepath.Join(root, "Takeout/Google Chat/Groups"), root, filepath.Join(root, "Takeout/Google Chat")}, AttachmentsDir: t.TempDir()})
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
}

func TestImportGoogleChatReportsUnknownRosterMembers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM a/messages.json", fixtureMessages(t))
	write(t, root, "Groups/DM a/group_info.json", `{"members":[{"name":"Synthetic bot","user_type":"Bot"}]}`)
	summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
	require.NoError(err)
	assert.Equal(1, summary.UnknownMembers)
	assert.Zero(summary.UnknownSenders)
	assert.Zero(summary.Unsupported)
}

func TestImportGoogleChatDoesNotInferRecipientsFromRoster(t *testing.T) {
	for _, tc := range []struct {
		name, creatorEmail string
		fromCount          int
		creatorInRoster    bool
	}{
		{"missing creator email", "", 0, false},
		{"creator outside roster", "senderneedle@example.com", 1, false},
		{"creator in roster", "senderneedle@example.com", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			require.True(st.FTS5Available(), "regression requires real FTS")
			root := t.TempDir()
			data := strings.Replace(fixtureMessages(t), `"email":"owner@example.com",`, "", 1)
			if tc.creatorEmail != "" {
				data = strings.Replace(fixtureMessages(t), "owner@example.com", tc.creatorEmail, 1)
			}
			write(t, root, "Groups/DM synthetic/messages.json", data)
			roster := `{"members":[{"email":"recipientneedle1@example.com"},{"email":"recipientneedle2@example.com"}]}`
			if tc.creatorInRoster {
				roster = strings.Replace(roster, "recipientneedle1@example.com", tc.creatorEmail, 1)
			}
			write(t, root, "Groups/DM synthetic/group_info.json", roster)
			summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()})
			require.NoError(err)
			require.EqualValues(1, summary.MessagesAdded)
			var toCount, fromCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type='to'`).Scan(&toCount))
			assert.Zero(toCount, "membership alone cannot establish delivery recipients")
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type='from'`).Scan(&fromCount))
			assert.Equal(tc.fromCount, fromCount)
			rows, err := st.DB().QueryContext(t.Context(), `SELECT p.email_address FROM conversation_participants cp JOIN participants p ON p.id=cp.participant_id`)
			require.NoError(err)
			defer func() { _ = rows.Close() }()
			var members []string
			for rows.Next() {
				var email string
				require.NoError(rows.Scan(&email))
				members = append(members, email)
			}
			require.NoError(rows.Err())
			require.NoError(rows.Close())
			wantMembers := []string{"recipientneedle1@example.com", "recipientneedle2@example.com"}
			if tc.creatorInRoster {
				wantMembers[0] = tc.creatorEmail
			} else if tc.creatorEmail != "" {
				wantMembers = append(wantMembers, tc.creatorEmail)
			}
			assert.ElementsMatch(wantMembers, members, "observed roster and sender membership remain")
			for _, rebuilt := range []bool{false, true} {
				if rebuilt {
					n, err := st.RebuildFTSContext(t.Context(), nil)
					require.NoError(err)
					require.EqualValues(1, n)
				}
				for _, search := range []struct {
					term string
					want int
				}{{"recipientneedle1", 0}, {"recipientneedle2", 0}, {"Bodyneedle", 1}, {"senderneedle", tc.fromCount}, {"Example Owner", tc.fromCount}} {
					_, count, err := st.SearchMessagesContext(t.Context(), search.term, 0, 10)
					require.NoError(err)
					assert.EqualValues(search.want, count, "term=%s rebuilt=%t", search.term, rebuilt)
				}
			}
		})
	}
}

type cancelOnCommittedMessage struct {
	slog.Handler

	cancel   context.CancelFunc
	st       *store.Store
	ctx      context.Context
	canceled bool
}

func (*cancelOnCommittedMessage) Enabled(context.Context, slog.Level) bool { return true }
func (h *cancelOnCommittedMessage) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "sql tx commit" || h.canceled {
		return nil
	}
	var n int
	if err := h.st.DB().QueryRowContext(h.ctx, `SELECT count(*) FROM messages`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		h.canceled = true
		h.cancel()
	}
	return nil
}

// Observe the existing synchronous post-commit log, then verify durable rows.
// This needs no production hook, polling or timing threshold. Slow logging stays
// disabled so it cannot replace the commit event on a loaded runner.
func cancelAfterCommittedMessage(t *testing.T, st *store.Store, opts ImportOptions) (*ImportSummary, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := &cancelOnCommittedMessage{Handler: slog.DiscardHandler, cancel: cancel, st: st, ctx: t.Context()}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	defer slog.SetDefault(previous)
	sqltrace.Configure(sqltrace.Options{SlowMs: -1})
	defer sqltrace.Configure(sqltrace.Options{})
	return Import(ctx, st, opts)
}

func TestImportGoogleChatDirectRecipientSurvivesReplayWithoutRoster(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM a/messages.json", fixtureMessages(t))
	write(t, root, "Groups/DM a/group_info.json", `{"members":[{"email":"owner@example.com"},{"email":"peer@example.com"}]}`)
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.NoError(os.Remove(filepath.Join(root, "Groups", "DM a", "group_info.json")))
	write(t, root, "Groups/DM a/File-example.txt", "synthetic")
	_, err = Import(t.Context(), st, opts)
	require.NoError(err)

	var messageID, participantID, attachmentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&messageID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE email_address='peer@example.com'`).Scan(&participantID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM attachments`).Scan(&attachmentID))
	scope := personscope.Scope{ParticipantIDs: []int64{participantID}, Directions: []personscope.Direction{personscope.ToPerson}, IncludeUnclassifiedRosterRows: true}
	provenance, err := st.PersonProvenanceForMessages(t.Context(), []int64{messageID}, scope)
	require.NoError(err)
	require.NotNil(provenance[messageID])
	assert.Equal([]personscope.Role{personscope.RoleTo}, provenance[messageID].Roles)
	rows, err := st.FilenameSuggestionRowsContext(t.Context(), []int64{attachmentID}, store.FilenameSuggestionScope{Person: &scope})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(attachmentID, rows[0].File.ID)
}

func TestImportGoogleChatTwoPersonReceivedDMPopulatesOwnerRecipient(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM pair/group_info.json", `{"members":[{"name":"Owner Example","email":"owner@example.com"},{"name":"Peer Example","email":"peer@example.com"}]}`)
	write(t, root, "Groups/DM pair/messages.json", `{"messages":[
		{"message_id":"pair/topic/in","creator":{"name":"Peer Example","email":"peer@example.com","user_type":"Human"},"text":"received direct message","created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"},
		{"message_id":"pair/topic/out","creator":{"name":"Owner Example","email":"owner@example.com","user_type":"Human"},"text":"sent direct message","created_date":"Monday, January 18, 2021 at 1:28:33 PM UTC"}
	]}`)
	summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
	require.NoError(err)
	require.EqualValues(2, summary.MessagesAdded)

	results, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:owner@example.com"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(results, 1)
	assert.Equal("pair/topic/in", results[0].SourceMessageID)
}

func TestImportGoogleChatFailedMessageDoesNotCountMedia(t *testing.T) {
	for _, tc := range []struct{ name, first, errorText string }{
		{"missing", "missing.txt", "ambiguous"},
		{"unsupported", "../outside.txt", "ambiguous"},
		{"oversized", "large.txt", "ambiguous"},
		{"stored", "first.txt", "ambiguous"},
		{"storage failure", "", "store media"},
		{"save failure", "", "synthetic save failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var st *store.Store
			if tc.name == "save failure" {
				st = testutil.NewSQLiteTestStore(t)
			} else {
				st = testutil.NewTestStore(t)
			}
			a := t.TempDir()
			opts := ImportOptions{Me: "owner@example.com", Roots: []string{a}, AttachmentsDir: t.TempDir()}
			message := fixtureMessages(t)
			if tc.first != "" {
				b := t.TempDir()
				opts.Roots = append(opts.Roots, b)
				message = strings.Replace(message, `"export_name":"File-example.txt"`, `"export_name":"`+tc.first+`"},{"original_name":"second.txt","export_name":"second.txt"`, 1)
				write(t, a, "Groups/DM a/second.txt", "first")
				write(t, b, "Groups/DM a/second.txt", "second")
			}
			write(t, a, "Groups/DM a/messages.json", message)
			if tc.name == "oversized" {
				f, err := os.Create(filepath.Join(a, "Groups/DM a/large.txt"))
				require.NoError(err)
				require.NoError(f.Truncate(251 << 20)) //nolint:kennlint // benchtest: sparse file above the size limit
				require.NoError(f.Close())
			}
			if tc.name == "stored" {
				write(t, a, "Groups/DM a/first.txt", "first")
			}
			if tc.name == "storage failure" {
				write(t, a, "Groups/DM a/File-example.txt", "bytes")
				opts.AttachmentsDir = filepath.Join(t.TempDir(), "file")
				require.NoError(os.WriteFile(opts.AttachmentsDir, []byte("blocked"), 0600))
			}
			if tc.name == "save failure" {
				_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'synthetic save failure'); END`)
				require.NoError(err)
			}
			summary, err := Import(t.Context(), st, opts)
			require.ErrorContains(err, tc.errorText)
			assert.Zero(summary.MessagesAdded)
			assert.Zero(summary.AttachmentsMissing)
			assert.Zero(summary.AttachmentsUnsupported)
			assert.Zero(summary.AttachmentsOversized)
			assert.Zero(summary.AttachmentsStored)
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM messages`).Scan(&count))
			assert.Zero(count)
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM attachments`).Scan(&count))
			assert.Zero(count)
		})
	}
}

func TestImportGoogleChatPreservesOriginalSenderEmailAcrossMergeAndFTSRebuild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM a/messages.json", `{"messages":[{"message_id":"a/topic/merged","creator":{"name":"Synthetic Peer","email":"Original-Sender@Example.com","user_type":"Human"},"text":"hello from original address","created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"}]}`)
	summary, err := Import(t.Context(), st, ImportOptions{Me: "owner@example.com", Roots: []string{root}})
	require.NoError(err)
	require.EqualValues(1, summary.MessagesAdded)

	var originalID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM participants WHERE LOWER(email_address) = ?`), "original-sender@example.com").Scan(&originalID))
	survivorID, err := st.EnsureParticipantContext(t.Context(), "primary-after-merge@example.com", "Synthetic Peer", "example.com")
	require.NoError(err)
	require.NoError(st.MergeParticipantsContext(t.Context(), originalID, survivorID))

	_, err = st.RebuildFTSContext(t.Context(), nil)
	require.NoError(err)

	results, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("original-sender@example.com"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(results, 1)
	assert.Equal("a/topic/merged", results[0].SourceMessageID)

	_, mergedTotal, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("primary-after-merge@example.com"), 0, 10)
	require.NoError(err)
	assert.Zero(mergedTotal)
}

func TestImportGoogleChatReactions(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
	var id int64
	const path = "Groups/Space synthetic/messages.json"
	importReactions := func(reactions string, supplied int) []store.ReactionRef {
		t.Helper()
		write(t, root, path, `{"messages":[{"message_id":"space/topic/reply","creator":{"email":"sender@example.com"},"reactions":`+reactions+`}]}`)
		summary, err := Import(ctx, st, opts)
		require.NoError(t, err)
		assert.Equal(t, supplied, summary.ReactionsSupplied)
		require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT id FROM messages WHERE source_message_id='space/topic/reply'").Scan(&id))
		got, err := st.MessageReactionsBatchContext(ctx, []int64{id})
		require.NoError(t, err)
		return got[id]
	}
	assert.Empty(t, importReactions(`{}`, 0))
	const both = `[{"emoji":{"unicode":"👍"},"reactor_emails":["owner@example.com","peer@example.net",""]},{"emoji":{"custom_emoji":{}},"reactor_emails":["owner@example.com"]}]`
	got := importReactions(both, 2)
	var want []store.ReactionRef
	for _, email := range []string{"owner@example.com", "peer@example.net"} {
		pid, err := st.EmailParticipantContext(ctx, email)
		require.NoError(t, err)
		want = append(want, store.ReactionRef{ParticipantID: pid, Type: "emoji", Value: "👍"})
	}
	assert.ElementsMatch(t, want, got)
	assert.ElementsMatch(t, want, importReactions(`[{"emoji":{"unicode":"👍"},"reactor_emails":["owner@example.com"]}]`, 1))
	// Simulate an archive imported before reactions were supported.
	require.NoError(t, st.ReplaceReactionsContext(ctx, id, nil))
	assert.ElementsMatch(t, want, importReactions(both, 2))
	var timed int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT COUNT(created_at) FROM reactions WHERE message_id = ?"), id).Scan(&timed))
	assert.Zero(t, timed)
}

func TestImportGoogleChatDuplicateExportNames(t *testing.T) {
	t.Run("matches numbered files in message order when count matches", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM photos/messages.json", `{"messages":[
			{"message_id":"photos/t/1","creator":{"email":"owner@example.com"},"created_date":"Monday, April 18, 2016 at 1:00:00 PM UTC","attached_files":[{"original_name":"2016-04-18.jpg","export_name":"File-2016-04-18.jpg"}]},
			{"message_id":"photos/t/2","creator":{"email":"owner@example.com"},"created_date":"Monday, April 18, 2016 at 1:05:00 PM UTC","attached_files":[{"original_name":"2016-04-18.jpg","export_name":"File-2016-04-18.jpg"}]}
		]}`)
		write(t, root, "Groups/DM photos/File-2016-04-18.jpg", "first photo bytes")
		write(t, root, "Groups/DM photos/File-2016-04-18(1).jpg", "second photo bytes")

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(2, summary.AttachmentsStored)
		assert.Zero(summary.AttachmentsMissing)
		assert.Zero(summary.AttachmentsAmbiguous)
		assert.Equal(map[string]string{
			"photos/t/1/file:0": "first photo bytes",
			"photos/t/2/file:0": "second photo bytes",
		}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("reports ambiguity on file count mismatch and repairs when numbered file arrives", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM photos/messages.json", `{"messages":[
			{"message_id":"photos/t/1","creator":{"email":"owner@example.com"},"created_date":"Monday, April 18, 2016 at 1:00:00 PM UTC","attached_files":[{"original_name":"2016-04-18.jpg","export_name":"File-2016-04-18.jpg"}]},
			{"message_id":"photos/t/2","creator":{"email":"owner@example.com"},"created_date":"Monday, April 18, 2016 at 1:05:00 PM UTC","attached_files":[{"original_name":"2016-04-18.jpg","export_name":"File-2016-04-18.jpg"}]}
		]}`)
		write(t, root, "Groups/DM photos/File-2016-04-18.jpg", "first photo bytes")

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(summary.AttachmentsStored)
		assert.Equal(2, summary.AttachmentsMissing)
		assert.Equal(2, summary.AttachmentsAmbiguous)
		assert.Equal(map[string]string{
			"photos/t/1/file:0": "",
			"photos/t/2/file:0": "",
		}, storedMedia(t, st, opts.AttachmentsDir))

		var metaJSON string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT CAST(attachment_metadata AS TEXT) FROM attachments LIMIT 1`).Scan(&metaJSON))
		var meta attachmentMetadata
		require.NoError(json.Unmarshal([]byte(metaJSON), &meta))
		assert.True(meta.Ambiguous)

		// Adding a non-contiguous third file (3) keeps it ambiguous (3 files for 2 messages).
		write(t, root, "Groups/DM photos/File-2016-04-18(1).jpg", "second photo bytes")
		write(t, root, "Groups/DM photos/File-2016-04-18(3).jpg", "extra photo bytes")
		summary, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(summary.AttachmentsStored)
		assert.Equal(2, summary.AttachmentsAmbiguous)

		// Removing the extra file restores a 1-to-1 match and repairs both slots.
		require.NoError(os.Remove(filepath.Join(root, "Groups/DM photos/File-2016-04-18(3).jpg")))
		summary, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(2, summary.AttachmentsStored)
		assert.Zero(summary.AttachmentsAmbiguous)
		assert.Equal(map[string]string{
			"photos/t/1/file:0": "first photo bytes",
			"photos/t/2/file:0": "second photo bytes",
		}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("does not steal explicitly claimed numbered file", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM photos/messages.json", `{"messages":[
			{"message_id":"photos/t/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img.jpg","export_name":"File-img.jpg"}]},
			{"message_id":"photos/t/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img.jpg","export_name":"File-img.jpg"}]},
			{"message_id":"photos/t/3","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img.jpg","export_name":"File-img(1).jpg"}]}
		]}`)
		write(t, root, "Groups/DM photos/File-img.jpg", "first")
		write(t, root, "Groups/DM photos/File-img(1).jpg", "explicit third")

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(1, summary.AttachmentsStored)
		assert.Equal(2, summary.AttachmentsAmbiguous)
		assert.Equal(map[string]string{
			"photos/t/1/file:0": "",
			"photos/t/2/file:0": "",
			"photos/t/3/file:0": "explicit third",
		}, storedMedia(t, st, opts.AttachmentsDir))
	})
}

func TestImportGoogleChatSanitizedAttachmentNames(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM sanitized/messages.json", `{"messages":[
		{"message_id":"s/t/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"4709807525838059701?account_id=1.jpg","export_name":"File-4709807525838059701?account_id=1.jpg"}]},
		{"message_id":"s/t/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"Ann's plan.pdf","export_name":"File-Ann's plan.pdf"}]},
		{"message_id":"s/t/3","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a?b.txt","export_name":"File-a?b.txt"}]},
		{"message_id":"s/t/4","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a_b.txt","export_name":"File-a_b.txt"}]}
	]}`)
	write(t, root, "Groups/DM sanitized/File-4709807525838059701_account_id=1.jpg", "hangouts photo")
	write(t, root, "Groups/DM sanitized/File-a_b.txt", "explicit underscore file")

	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.AttachmentsStored)
	assert.Equal(3, summary.AttachmentsMissing)
	assert.Equal(1, summary.AttachmentsAmbiguous)
	assert.Equal(map[string]string{
		"s/t/1/file:0": "",
		"s/t/2/file:0": "",
		"s/t/3/file:0": "",
		"s/t/4/file:0": "explicit underscore file",
	}, storedMedia(t, st, opts.AttachmentsDir))

	// A sanitized-only file on disk for Ann's plan is also treated as ambiguous
	// and reported as missing instead of guessing.
	write(t, root, "Groups/DM sanitized/File-Ann_s plan.pdf", "ann plan pdf")
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(summary.AttachmentsStored)
	assert.Equal(3, summary.AttachmentsMissing)
	assert.Equal(2, summary.AttachmentsAmbiguous)
	assert.Empty(storedMedia(t, st, opts.AttachmentsDir)["s/t/2/file:0"])
}

func TestImportGoogleChatEditedMessageDatesAndRepair(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/DM edits/messages.json", `{"messages":[
		{
			"message_id": "edits/t/with-history",
			"creator": {"name": "Owner", "email": "owner@example.com"},
			"updated_date": "Tuesday, January 19, 2021 at 10:00:00 AM UTC",
			"text": "final edited body",
			"previous_message_versions": [
				{"text": "second draft", "updated_date": "Monday, January 18, 2021 at 4:00:00 PM UTC"},
				{"text": "first draft", "created_date": "Monday, January 18, 2021 at 1:27:33 PM UTC"}
			]
		},
		{
			"message_id": "edits/t/updated-only",
			"creator": {"name": "Owner", "email": "owner@example.com"},
			"updated_date": "Wednesday, January 20, 2021 at 9:15:00 AM UTC",
			"text": "updated without previous versions"
		}
	]}`)

	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, summary.MessagesAdded)
	assert.Zero(summary.DatesUnparsed)

	var sentHistory, sentUpdated sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sent_at FROM messages WHERE source_message_id = 'edits/t/with-history'`).Scan(&sentHistory))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sent_at FROM messages WHERE source_message_id = 'edits/t/updated-only'`).Scan(&sentUpdated))
	require.True(sentHistory.Valid)
	require.True(sentUpdated.Valid)
	assert.True(time.Date(2021, 1, 18, 13, 27, 33, 0, time.UTC).Equal(sentHistory.Time))
	assert.True(time.Date(2021, 1, 20, 9, 15, 0, 0, time.UTC).Equal(sentUpdated.Time))

	// Simulate an archive imported before this fix where edited messages had NULL sent_at.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = NULL WHERE source_message_id = 'edits/t/with-history'`)
	require.NoError(err)
	replay, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(2, replay.Duplicates)

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sent_at FROM messages WHERE source_message_id = 'edits/t/with-history'`).Scan(&sentHistory))
	require.True(sentHistory.Valid)
	assert.True(time.Date(2021, 1, 18, 13, 27, 33, 0, time.UTC).Equal(sentHistory.Time))

	results, total, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("after:2021-01-18"), 0, 10)
	require.NoError(err)
	assert.Equal(int64(2), total)
	assert.Len(results, 2)
}

func TestImportGoogleChatQuotedMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	write(t, root, "Groups/Space quotes/messages.json", `{"messages":[
		{"message_id":"q/t/unique-parent","creator":{"name":"Ann Lee","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Bring the keys"},
		{"message_id":"q/t/reply-unique","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:01:00 PM UTC","text":"On my way","quoted_message_metadata":{"creator":{"name":"Ann Lee","email":"ann@example.com"},"text":"Bring the keys"}},
		{"message_id":"q/t/dup-1","creator":{"name":"Ann Lee","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:02:00 PM UTC","text":"Sounds good"},
		{"message_id":"q/t/dup-2","creator":{"name":"Ann Lee","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:03:00 PM UTC","text":"Sounds good"},
		{"message_id":"q/t/reply-ambiguous","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:04:00 PM UTC","text":"Great","quoted_message_metadata":{"creator":{"name":"Ann Lee","email":"ann@example.com"},"text":"Sounds good"}},
		{"message_id":"q/t/reply-missing","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:05:00 PM UTC","text":"Confirmed","quoted_message_metadata":{"creator":{"name":"Ann Lee","email":"ann@example.com"},"text":"Earlier unarchived note"}}
	]}`)

	opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(6, summary.MessagesAdded)

	var parentID, replyUniqueID int64
	var replyUniqueParent sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'q/t/unique-parent'`).Scan(&parentID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, reply_to_message_id FROM messages WHERE source_message_id = 'q/t/reply-unique'`).Scan(&replyUniqueID, &replyUniqueParent))
	require.True(replyUniqueParent.Valid)
	assert.Equal(parentID, replyUniqueParent.Int64)
	bodyUnique, err := st.GetMessageBodyText(t.Context(), replyUniqueID)
	require.NoError(err)
	assert.Equal("On my way", bodyUnique)

	// Ambiguous and missing quotes do not link and include the quoted text above the reply.
	for _, tc := range []struct {
		id, wantQuote, wantAnswer string
	}{
		{"q/t/reply-ambiguous", "> Ann Lee: Sounds good", "Great"},
		{"q/t/reply-missing", "> Ann Lee: Earlier unarchived note", "Confirmed"},
	} {
		var msgID int64
		var replyTo sql.NullInt64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id, reply_to_message_id FROM messages WHERE source_message_id = ?`), tc.id).Scan(&msgID, &replyTo))
		assert.False(replyTo.Valid, tc.id)
		body, err := st.GetMessageBodyText(t.Context(), msgID)
		require.NoError(err)
		assert.Equal(tc.wantQuote+"\n\n"+tc.wantAnswer, body, tc.id)
	}

	// Quoted text in unlinked replies is searchable via FTS.
	hits, total, err := st.SearchMessagesContext(t.Context(), "unarchived", 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(hits, 1)
	assert.Equal("q/t/reply-missing", hits[0].SourceMessageID)

	// Backfill: when the missing quoted parent arrives later, replay links it and cleans the body.
	backfill := t.TempDir()
	write(t, backfill, "Groups/Space quotes/messages.json", `{"messages":[
		{"message_id":"q/t/missing-parent","creator":{"name":"Ann Lee","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:04:30 PM UTC","text":"Earlier unarchived note"},
		{"message_id":"q/t/reply-missing","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:05:00 PM UTC","text":"Confirmed","quoted_message_metadata":{"creator":{"name":"Ann Lee","email":"ann@example.com"},"text":"Earlier unarchived note"}}
	]}`)
	opts.Roots = []string{backfill}
	_, err = Import(t.Context(), st, opts)
	require.NoError(err)

	var missingParentID, replyMissingID int64
	var replyMissingParent sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'q/t/missing-parent'`).Scan(&missingParentID))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, reply_to_message_id FROM messages WHERE source_message_id = 'q/t/reply-missing'`).Scan(&replyMissingID, &replyMissingParent))
	require.True(replyMissingParent.Valid)
	assert.Equal(missingParentID, replyMissingParent.Int64)
	bodyMissingAfter, err := st.GetMessageBodyText(t.Context(), replyMissingID)
	require.NoError(err)
	assert.Equal("Confirmed", bodyMissingAfter)
}

func TestImportGoogleChatGroupPromotionClearsInferredDirectRecipient(t *testing.T) {
	for _, tc := range []struct {
		name         string
		backfillMsgs bool
	}{
		{"full backfill with third message", true},
		{"roster-only backfill", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			first := t.TempDir()
			write(t, first, "Groups/DM keys/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"}]}`)
			write(t, first, "Groups/DM keys/messages.json", `{"messages":[
				{"message_id":"keys/t/2","creator":{"name":"Alex","email":"alex@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"Robin, collect the keys."}
			]}`)

			opts := ImportOptions{Me: "owner@example.org", Roots: []string{first}}
			_, err := Import(t.Context(), st, opts)
			require.NoError(err)

			// Initially inferred as direct_chat with to:owner@example.org.
			_, toBefore, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:owner@example.org"), 0, 10)
			require.NoError(err)
			assert.Equal(int64(1), toBefore)

			// Backfill reveals a third member (Robin), promoting the chat to group_chat.
			second := t.TempDir()
			write(t, second, "Groups/DM keys/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"},{"name":"Robin","email":"robin@example.org"}]}`)
			if tc.backfillMsgs {
				write(t, second, "Groups/DM keys/messages.json", `{"messages":[
					{"message_id":"keys/t/1","creator":{"name":"Robin","email":"robin@example.org"},"created_date":"Monday, January 18, 2021 at 1:25:00 PM UTC","text":"Who has the keys?"},
					{"message_id":"keys/t/2","creator":{"name":"Alex","email":"alex@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"Robin, collect the keys."}
				]}`)
			}
			opts.Roots = []string{second}
			_, err = Import(t.Context(), st, opts)
			require.NoError(err)

			var kind string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&kind))
			assert.Equal("group_chat", kind)

			var toCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&toCount))
			assert.Zero(toCount)

			_, toAfter, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:owner@example.org"), 0, 10)
			require.NoError(err)
			assert.Zero(toAfter)

			// Full-text search for owner@example.org also returns 0 hits, matching a fresh group import.
			_, ftsOwner, err := st.SearchMessagesContext(t.Context(), "owner@example.org", 0, 10)
			require.NoError(err)
			assert.Zero(ftsOwner)

			// Sender attribution remains intact.
			_, fromAlex, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("from:alex@example.org"), 0, 10)
			require.NoError(err)
			assert.Equal(int64(1), fromAlex)
		})
	}
}

func TestImportGoogleChatReviewRegressions(t *testing.T) {
	t.Run("sanitized collision between ? and apostrophe is marked ambiguous", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM collide/messages.json", `{"messages":[
			{"message_id":"c/t/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img?1.jpg","export_name":"File-img?1.jpg"}]},
			{"message_id":"c/t/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img'1.jpg","export_name":"File-img'1.jpg"}]}
		]}`)
		write(t, root, "Groups/DM collide/File-img_1.jpg", "single shared file")
		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(summary.AttachmentsStored)
		assert.Equal(2, summary.AttachmentsAmbiguous)
		assert.Equal(map[string]string{"c/t/1/file:0": "", "c/t/2/file:0": ""}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("group promotion preserves explicit non-owner to recipient", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		first := t.TempDir()
		write(t, first, "Groups/DM explicit/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"}]}`)
		write(t, first, "Groups/DM explicit/messages.json", `{"messages":[
			{"message_id":"exp/t/1","creator":{"name":"Alex","email":"alex@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"See attached"}
		]}`)
		opts := ImportOptions{Me: "owner@example.org", Roots: []string{first}}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		var msgID, ownerPID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&msgID))
		ownerPID, err = st.EmailParticipantContext(t.Context(), "owner@example.org")
		require.NoError(err)
		explicitPID, err := st.EnsureParticipantContext(t.Context(), "explicit@example.org", "Explicit", "example.org")
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipientSetContext(t.Context(), msgID, store.RecipientSet{
			Type:           "to",
			ParticipantIDs: []int64{ownerPID, explicitPID},
			DisplayNames:   []string{"Owner", "Explicit"},
			EmailAddresses: []string{"owner@example.org", "explicit@example.org"},
		}))

		second := t.TempDir()
		write(t, second, "Groups/DM explicit/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"},{"name":"Robin","email":"robin@example.org"}]}`)
		opts.Roots = []string{second}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		_, ownerHits, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:owner@example.org"), 0, 10)
		require.NoError(err)
		assert.Zero(ownerHits)
		_, explicitHits, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("to:explicit@example.org"), 0, 10)
		require.NoError(err)
		assert.Equal(int64(1), explicitHits)
	})

	t.Run("quote links reconcile on parent-only backfill and clear on newly ambiguous parent", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		// Import 1: reply arrives before its parent -> inline quote fallback.
		r1 := t.TempDir()
		write(t, r1, "Groups/Space order/messages.json", `{"messages":[
			{"message_id":"o/t/reply","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:05:00 PM UTC","text":"Done","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Please check"}}
		]}`)
		opts.Roots = []string{r1}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		var replyID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'o/t/reply'`).Scan(&replyID))
		body, err := st.GetMessageBodyText(t.Context(), replyID)
		require.NoError(err)
		assert.Equal("> Ann: Please check\n\nDone", body)

		// Import 2: parent-only backfill (without repeating reply) links reply and cleans body.
		r2 := t.TempDir()
		write(t, r2, "Groups/Space order/messages.json", `{"messages":[
			{"message_id":"o/t/p1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:02:00 PM UTC","text":"Please check"}
		]}`)
		opts.Roots = []string{r2}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		var p1ID int64
		var replyTo sql.NullInt64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'o/t/p1'`).Scan(&p1ID))
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), replyID).Scan(&replyTo))
		require.True(replyTo.Valid)
		assert.Equal(p1ID, replyTo.Int64)
		body, err = st.GetMessageBodyText(t.Context(), replyID)
		require.NoError(err)
		assert.Equal("Done", body)

		// Import 3: a second matching earlier parent arrives later -> link becomes
		// ambiguous, clears reply_to_message_id, and restores inline quote fallback.
		r3 := t.TempDir()
		write(t, r3, "Groups/Space order/messages.json", `{"messages":[
			{"message_id":"o/t/p0","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:01:00 PM UTC","text":"Please check"}
		]}`)
		opts.Roots = []string{r3}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), replyID).Scan(&replyTo))
		assert.False(replyTo.Valid)
		body, err = st.GetMessageBodyText(t.Context(), replyID)
		require.NoError(err)
		assert.Equal("> Ann: Please check\n\nDone", body)
	})

	t.Run("skipped cross-conversation parent preserves inline quote fallback", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		r1 := t.TempDir()
		write(t, r1, "Groups/Space other/messages.json", `{"messages":[
			{"message_id":"shared-id","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Other space"}
		]}`)
		opts.Roots = []string{r1}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		// Space target reuses shared-id (skipped as unsupported cross-conversation duplicate).
		r2 := t.TempDir()
		write(t, r2, "Groups/Space target/messages.json", `{"messages":[
			{"message_id":"shared-id","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Quoted text"},
			{"message_id":"target/reply","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:05:00 PM UTC","text":"My answer","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Quoted text"}}
		]}`)
		opts.Roots = []string{r2}
		summary, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(1, summary.Unsupported)

		var replyID int64
		var replyTo sql.NullInt64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, reply_to_message_id FROM messages WHERE source_message_id = 'target/reply'`).Scan(&replyID, &replyTo))
		assert.False(replyTo.Valid)
		body, err := st.GetMessageBodyText(t.Context(), replyID)
		require.NoError(err)
		assert.Equal("> Ann: Quoted text\n\nMy answer", body)
	})

	t.Run("missing archived slot cannot steal sanitized file from already-filled sibling", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com", AttachmentsDir: t.TempDir()}

		r1 := t.TempDir()
		write(t, r1, "Groups/DM passive/messages.json", `{"messages":[
			{"message_id":"p/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img?1.jpg","export_name":"File-img?1.jpg"}]},
			{"message_id":"p/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img'1.jpg","export_name":"File-img'1.jpg"}]}
		]}`)
		// Import 1: only p/2's exact file is stored; p/1 is missing.
		write(t, r1, "Groups/DM passive/File-img'1.jpg", "p2 bytes")
		opts.Roots = []string{r1}
		s1, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(1, s1.AttachmentsStored)
		assert.Equal(1, s1.AttachmentsMissing)

		// Import 2: p/1's reference disappears from current messages.json, p/2 is
		// already filled, and only sanitized File-img_1.jpg is on disk. p/1 must
		// not steal File-img_1.jpg.
		r2 := t.TempDir()
		write(t, r2, "Groups/DM passive/messages.json", `{"messages":[
			{"message_id":"p/1","creator":{"email":"owner@example.com"}},
			{"message_id":"p/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"img'1.jpg","export_name":"File-img'1.jpg"}]}
		]}`)
		write(t, r2, "Groups/DM passive/File-img_1.jpg", "ambiguous sanitized bytes")
		opts.Roots = []string{r2}
		s2, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s2.AttachmentsStored)
		assert.Equal(1, s2.AttachmentsAmbiguous)
		assert.Equal(map[string]string{"p/1/file:0": "", "p/2/file:0": "p2 bytes"}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("group promotion preserves phone-only explicit recipient", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		first := t.TempDir()
		write(t, first, "Groups/DM phone/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"}]}`)
		write(t, first, "Groups/DM phone/messages.json", `{"messages":[
			{"message_id":"ph/t/1","creator":{"name":"Alex","email":"alex@example.org"},"created_date":"Monday, January 18, 2021 at 1:30:00 PM UTC","text":"Call me"}
		]}`)
		opts := ImportOptions{Me: "owner@example.org", Roots: []string{first}}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		var msgID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&msgID))
		ownerPID, err := st.EmailParticipantContext(t.Context(), "owner@example.org")
		require.NoError(err)
		phonePID, err := st.EnsureParticipantByPhone(t.Context(), "+15555550123", "Phone Explicit", "sms")
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipientSetContext(t.Context(), msgID, store.RecipientSet{
			Type:           "to",
			ParticipantIDs: []int64{ownerPID, phonePID},
			DisplayNames:   []string{"Owner", "Phone Explicit"},
			EmailAddresses: []string{"owner@example.org", ""},
		}))

		second := t.TempDir()
		write(t, second, "Groups/DM phone/group_info.json", `{"members":[{"name":"Owner","email":"owner@example.org"},{"name":"Alex","email":"alex@example.org"},{"name":"Robin","email":"robin@example.org"}]}`)
		opts.Roots = []string{second}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		rows, err := st.ListMessageRecipientRowsContext(t.Context(), msgID, "to")
		require.NoError(err)
		require.Len(rows, 1)
		assert.Equal(phonePID, rows[0].ParticipantID)
	})

	t.Run("attachment folder links to its own directory", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "Groups/DM nested/messages.json", `{"messages":[
			{"message_id":"n/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"file","export_name":"a/b/file"}]}
		]}`)
		dir := filepath.Join(root, "Groups", "DM nested", "a")
		require.NoError(t, os.Mkdir(dir, 0700))
		if err := os.Symlink(".", filepath.Join(dir, "b")); err != nil {
			t.Skipf("symbolic links are not available: %v", err)
		}

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		s, err := Import(t.Context(), testutil.NewTestStore(t), opts)
		require.NoError(t, err)
		assert.Equal(t, 1, s.AttachmentsMissing)
	})

	t.Run("nested extra sibling is ambiguous", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM nested/messages.json", `{"messages":[
			{"message_id":"n/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"pic.jpg","export_name":"sub/File-pic.jpg"}]},
			{"message_id":"n/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"pic.jpg","export_name":"sub/File-pic.jpg"}]}
		]}`)
		write(t, root, "Groups/DM nested/sub/File-pic.jpg", "n1")
		write(t, root, "Groups/DM nested/sub/File-pic(1).jpg", "n2")
		write(t, root, "Groups/DM nested/sub/File-pic(3).jpg", "n3")

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.AttachmentsStored)
		assert.Equal(2, s.AttachmentsAmbiguous)
	})

	t.Run("exact plus sanitized sibling is ambiguous", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows filesystems cannot create filenames containing '?'")
		}
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		write(t, root, "Groups/DM exactsan/messages.json", `{"messages":[
			{"message_id":"q/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a?b.jpg","export_name":"File-a?b.jpg"}]},
			{"message_id":"q/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a?b.jpg","export_name":"File-a?b.jpg"}]}
		]}`)
		write(t, root, "Groups/DM exactsan/File-a?b.jpg", "q1")
		write(t, root, "Groups/DM exactsan/File-a_b.jpg", "q1-san")
		write(t, root, "Groups/DM exactsan/File-a?b(1).jpg", "q2")

		opts := ImportOptions{Me: "owner@example.com", Roots: []string{root}, AttachmentsDir: t.TempDir()}
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.AttachmentsStored)
		assert.Equal(2, s.AttachmentsAmbiguous)
	})

	t.Run("incomplete export with missing attachment reference or numbered sanitized duplicates does not steal another message's file", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com", AttachmentsDir: t.TempDir()}

		// Incomplete export: msg 2's attachment reference is missing, while its
		// underscore file sits on disk alongside msg 1's '?' reference; and msg 3
		// has numbered sanitized duplicate files on disk.
		partial := t.TempDir()
		write(t, partial, "Groups/DM partial/messages.json", `{"messages":[
			{"message_id":"inc/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a?b.txt","export_name":"File-a?b.txt"}]},
			{"message_id":"inc/2","creator":{"email":"owner@example.com"}},
			{"message_id":"inc/3","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"c'd.jpg","export_name":"File-c'd.jpg"}]}
		]}`)
		write(t, partial, "Groups/DM partial/File-a_b.txt", "belongs to inc/2")
		write(t, partial, "Groups/DM partial/File-c_d.jpg", "first dup")
		write(t, partial, "Groups/DM partial/File-c_d(1).jpg", "second dup")
		opts.Roots = []string{partial}

		s1, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s1.AttachmentsStored)
		assert.Equal(2, s1.AttachmentsMissing)
		assert.Equal(2, s1.AttachmentsAmbiguous)
		assert.Equal(map[string]string{"inc/1/file:0": "", "inc/3/file:0": ""}, storedMedia(t, st, opts.AttachmentsDir))

		// Complete export arrives later: inc/2's real reference claims File-a_b.txt cleanly.
		full := t.TempDir()
		write(t, full, "Groups/DM partial/messages.json", `{"messages":[
			{"message_id":"inc/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a?b.txt","export_name":"File-a?b.txt"}]},
			{"message_id":"inc/4","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"a_b.txt","export_name":"File-a_b.txt"}]}
		]}`)
		write(t, full, "Groups/DM partial/File-a_b.txt", "belongs to inc/4")
		opts.Roots = []string{full}

		s2, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(1, s2.AttachmentsStored)
		assert.Equal(1, s2.AttachmentsMissing)
		assert.Equal(map[string]string{
			"inc/1/file:0": "",
			"inc/3/file:0": "",
			"inc/4/file:0": "belongs to inc/4",
		}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("partial export never reuses filename already archived for another message", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com", AttachmentsDir: t.TempDir()}

		// Import 1 archives File-shared.jpg for msg/1.
		r1 := t.TempDir()
		write(t, r1, "Groups/DM archive/messages.json", `{"messages":[
			{"message_id":"arch/1","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"shared.jpg","export_name":"File-shared.jpg"}]}
		]}`)
		write(t, r1, "Groups/DM archive/File-shared.jpg", "msg 1 bytes")
		opts.Roots = []string{r1}
		s1, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Equal(1, s1.AttachmentsStored)

		// Import 2 is a partial export omitting msg/1 and listing msg/2 with
		// File-shared.jpg: msg/2 must NOT reuse msg/1's archived filename.
		r2 := t.TempDir()
		write(t, r2, "Groups/DM archive/messages.json", `{"messages":[
			{"message_id":"arch/2","creator":{"email":"owner@example.com"},"attached_files":[{"original_name":"shared.jpg","export_name":"File-shared.jpg"}]}
		]}`)
		write(t, r2, "Groups/DM archive/File-shared.jpg", "msg 1 bytes")
		opts.Roots = []string{r2}
		s2, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s2.AttachmentsStored)
		assert.Equal(1, s2.AttachmentsMissing)
		assert.Equal(1, s2.AttachmentsAmbiguous)
		assert.Equal(map[string]string{
			"arch/1/file:0": "msg 1 bytes",
			"arch/2/file:0": "",
		}, storedMedia(t, st, opts.AttachmentsDir))
	})

	t.Run("partial export keeps saved reply link between messages sent in the same second", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		opts := ImportOptions{Me: "owner@example.com"}

		// Import 1: parent and reply share the exact same second in one export -> linked.
		full := t.TempDir()
		write(t, full, "Groups/Space samesec/messages.json", `{"messages":[
			{"message_id":"ss/1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Quick question"},
			{"message_id":"ss/2","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Quick answer","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Quick question"}}
		]}`)
		opts.Roots = []string{full}
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		var parentID, replyID int64
		var replyTo sql.NullInt64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = 'ss/1'`).Scan(&parentID))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, reply_to_message_id FROM messages WHERE source_message_id = 'ss/2'`).Scan(&replyID, &replyTo))
		require.True(replyTo.Valid)
		assert.Equal(parentID, replyTo.Int64)

		// Import 2: partial export omits the same-second parent -> saved link must survive.
		partial := t.TempDir()
		write(t, partial, "Groups/Space samesec/messages.json", `{"messages":[
			{"message_id":"ss/2","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Quick answer","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Quick question"}}
		]}`)
		opts.Roots = []string{partial}
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), replyID).Scan(&replyTo))
		require.True(replyTo.Valid)
		assert.Equal(parentID, replyTo.Int64)
		body, err := st.GetMessageBodyText(t.Context(), replyID)
		require.NoError(err)
		assert.Equal("Quick answer", body)
	})

	t.Run("stored real disk name does not reserve underscore counterpart in either order", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			completeFirst bool
		}{
			{name: "partial then complete", completeFirst: false},
			{name: "complete then partial", completeFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				st := testutil.NewTestStore(t)
				opts := ImportOptions{Me: "owner@example.com", AttachmentsDir: t.TempDir()}

				partial := t.TempDir()
				write(t, partial, "Groups/Space apostrophe/messages.json", `{"messages":[
					{"message_id":"ap/1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","attached_files":[{"original_name":"Jo's.jpg","export_name":"Jo's.jpg"}]}
				]}`)
				write(t, partial, "Groups/Space apostrophe/Jo's.jpg", "real-apostrophe-bytes")

				complete := t.TempDir()
				write(t, complete, "Groups/Space apostrophe/messages.json", `{"messages":[
					{"message_id":"ap/1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","attached_files":[{"original_name":"Jo's.jpg","export_name":"Jo's.jpg"}]},
					{"message_id":"ap/2","creator":{"name":"Ben","email":"ben@example.com"},"created_date":"Monday, January 18, 2021 at 1:01:00 PM UTC","attached_files":[{"original_name":"Jo_s.jpg","export_name":"Jo_s.jpg"}]}
				]}`)
				write(t, complete, "Groups/Space apostrophe/Jo's.jpg", "real-apostrophe-bytes")
				write(t, complete, "Groups/Space apostrophe/Jo_s.jpg", "real-underscore-bytes")

				order := []string{partial, complete}
				if tc.completeFirst {
					order = []string{complete, partial}
				}
				for _, root := range order {
					opts.Roots = []string{root}
					_, err := Import(t.Context(), st, opts)
					require.NoError(err)
				}

				assert.Equal(map[string]string{
					"ap/1/file:0": "real-apostrophe-bytes",
					"ap/2/file:0": "real-underscore-bytes",
				}, storedMedia(t, st, opts.AttachmentsDir))
			})
		}
	})

	t.Run("complete export showing two earlier identical messages clears guessed reply link in either order", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			completeFirst bool
		}{
			{name: "partial then complete", completeFirst: false},
			{name: "complete then partial", completeFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				st := testutil.NewTestStore(t)
				opts := ImportOptions{Me: "owner@example.com"}

				partial := t.TempDir()
				write(t, partial, "Groups/Space ambigquote/messages.json", `{"messages":[
					{"message_id":"aq/1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Same note"},
					{"message_id":"aq/3","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:02:00 PM UTC","text":"Got it","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Same note"}}
				]}`)

				complete := t.TempDir()
				write(t, complete, "Groups/Space ambigquote/messages.json", `{"messages":[
					{"message_id":"aq/1","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:00:00 PM UTC","text":"Same note"},
					{"message_id":"aq/2","creator":{"name":"Ann","email":"ann@example.com"},"created_date":"Monday, January 18, 2021 at 1:01:00 PM UTC","text":"Same note"},
					{"message_id":"aq/3","creator":{"name":"Owner","email":"owner@example.com"},"created_date":"Monday, January 18, 2021 at 1:02:00 PM UTC","text":"Got it","quoted_message_metadata":{"creator":{"name":"Ann","email":"ann@example.com"},"text":"Same note"}}
				]}`)

				order := []string{partial, complete}
				if tc.completeFirst {
					order = []string{complete, partial}
				}
				for _, root := range order {
					opts.Roots = []string{root}
					_, err := Import(t.Context(), st, opts)
					require.NoError(err)
				}

				var replyID int64
				var replyTo sql.NullInt64
				require.NoError(st.DB().QueryRowContext(
					t.Context(),
					`SELECT id, reply_to_message_id FROM messages WHERE source_message_id = 'aq/3'`,
				).Scan(&replyID, &replyTo))
				assert.False(replyTo.Valid, "ambiguous reply link should be cleared")
				body, err := st.GetMessageBodyText(t.Context(), replyID)
				require.NoError(err)
				assert.Contains(body, "Same note")
				assert.Contains(body, "Got it")
			})
		}
	})
}
