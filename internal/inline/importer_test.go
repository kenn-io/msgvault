package inline

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type historyRequest struct{ ChatID, BeforeID int64 }
type fakeClient struct {
	account       Account
	chats         map[int64]Conversation
	messages      map[int64][]Message
	pageSize      int
	requests      []historyRequest
	filesCalls    int
	discoverCalls int
	discover      func(context.Context) ([]Conversation, error)
	beforePage    func(context.Context, int64, int64) error
	files         func(context.Context, int64, []int64) ([]Media, error)
}

func (c *fakeClient) Close() error                        { return nil }
func (c *fakeClient) Me(context.Context) (Account, error) { return c.account, nil }
func (c *fakeClient) Discover(ctx context.Context) ([]Conversation, error) {
	c.discoverCalls++
	if c.discover != nil {
		return c.discover(ctx)
	}
	var result []Conversation
	for _, chat := range c.chats {
		result = append(result, chat)
	}
	slices.SortFunc(result, func(a, b Conversation) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return result, nil
}
func (c *fakeClient) Conversation(_ context.Context, id int64) (Conversation, error) {
	chat, ok := c.chats[id]
	if !ok {
		return Conversation{}, errors.New("not selected")
	}
	return chat, nil
}
func (c *fakeClient) Messages(ctx context.Context, id, before int64) (Page, error) {
	c.requests = append(c.requests, historyRequest{id, before})
	if c.beforePage != nil {
		if err := c.beforePage(ctx, id, before); err != nil {
			return Page{}, err
		}
	}
	all := slices.Clone(c.messages[id])
	slices.SortFunc(all, func(a, b Message) int {
		if a.ID > b.ID {
			return -1
		}
		if a.ID < b.ID {
			return 1
		}
		return 0
	})
	eligible := []Message{}
	for _, message := range all {
		if before == 0 || message.ID < before {
			eligible = append(eligible, message)
		}
	}
	size := c.pageSize
	if size <= 0 {
		size = 2
	}
	page := Page{Messages: eligible}
	if len(eligible) > size {
		page.Messages = eligible[:size]
		page.HasMore = true
		page.NextBeforeID = page.Messages[len(page.Messages)-1].ID
	}
	return page, nil
}
func (c *fakeClient) Files(ctx context.Context, id int64, ids []int64) ([]Media, error) {
	c.filesCalls++
	if c.files != nil {
		return c.files(ctx, id, ids)
	}
	var result []Media
	for _, message := range c.messages[id] {
		if slices.Contains(ids, message.ID) {
			result = append(result, message.Media...)
		}
	}
	return result, nil
}

func syntheticMessage(chatID, id int64, text string) Message {
	return Message{ID: id, ChatID: chatID, SenderID: 101, Text: text, SentAt: time.Unix(1700000000+id, 0).UTC(), Raw: jsontext.Value(fmt.Sprintf(`{"id":%d,"chat_id":%d,"text":%q}`, id, chatID, text)), RawFormat: RawCLIFormat}
}

func importerFixture(t *testing.T) (*Importer, *fakeClient, ImportOptions) {
	t.Helper()
	client := &fakeClient{account: Account{UserID: 99, Origin: ProductionOrigin}, chats: map[int64]Conversation{1: {ID: 1, Type: "dm", Title: "Synthetic chat", MemberCount: 2, MemberCountKnown: true}}, messages: map[int64][]Message{}}
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(SourceType, client.account.Identifier())
	require.NoError(t, err)
	return NewImporter(st, client), client, ImportOptions{Account: client.account, ChatIDs: []int64{1}, AttachmentsDir: t.TempDir()}
}

func archivedMessage(t *testing.T, st *store.Store, sourceID, chatID, messageID int64) int64 {
	t.Helper()
	rows, err := st.MessageExistsBatch(sourceID, []string{messageKey(chatID, messageID)})
	require.NoError(t, err)
	id := rows[messageKey(chatID, messageID)]
	require.Positive(t, id)
	return id
}

func storedState(t *testing.T, imp *Importer, sourceID int64, account string) *SyncState {
	t.Helper()
	state, err := imp.loadState(t.Context(), sourceID, account)
	require.NoError(t, err)
	return state
}

func fiveMessages(text string) []Message {
	messages := make([]Message, 5)
	for i := range messages {
		messages[i] = syntheticMessage(1, int64(i+1), text)
	}
	return messages
}

func assertArchivedEdit(t *testing.T, st *store.Store, id int64, text string, edited bool) {
	t.Helper()
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, text, body)
	var marked bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_edited FROM messages WHERE id = ?`), id).Scan(&marked))
	assert.Equal(t, edited, marked)
}

func TestImportFindsMessageBySenderNameSavedEarlier(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	imp, client, opts := importerFixture(t)
	importMessage := func(id int64, senderName string) {
		message := syntheticMessage(1, id, "a question")
		message.SenderName = senderName
		client.messages[1] = append(client.messages[1], message)
		_, err := imp.Import(t.Context(), opts)
		require.NoError(err)
	}
	importMessage(1, "Bobbert")
	importMessage(2, "")
	importMessage(3, "Robbert")

	before, after := testutil.SearchAroundFTSRebuild(t, imp.store, "Bobbert", "Robbert")
	assert.Equal(map[string][]string{
		"Bobbert": {messageKey(1, 1), messageKey(1, 2)},
		"Robbert": {messageKey(1, 3)},
	}, before, "the name a message gives takes precedence over the saved one")
	assert.Equal(before, after)
}

func TestIncrementalCLIRevisionWithoutNewEditDate(t *testing.T) {
	for _, tc := range []struct {
		name, editDate string
		edited         bool
	}{
		{"bot", "null", false},
		{"same second", "1700000100", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp, client, opts := importerFixture(t)
			setRevision := func(rev int) {
				t.Helper()
				message, err := cliDecodeMessage(jsontext.Value(fmt.Sprintf(
					`{"id":1,"chat_id":1,"from_id":101,"date":1700000000,"message":"version %d","edit_date":%s,"rev":%d}`,
					rev, tc.editDate, rev)), 1)
				require.NoError(t, err)
				client.messages[1] = []Message{message}
			}
			setRevision(1)
			first, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			setRevision(2)
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, 1, sum.MessagesUpdated)
			id := archivedMessage(t, imp.store, first.SourceID, 1, 1)
			assertArchivedEdit(t, imp.store, id, "version 2", tc.edited)
			again, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, again.MessagesProcessed)
		})
	}
}

func TestIncrementalCLIRecordsMissingRevisionOnce(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 1, "older"), syntheticMessage(1, 2, "head")}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)

	// Recording previously unknown revisions spends the limit even when the text is unchanged.
	for i := range client.messages[1] {
		client.messages[1][i].Revision = 3
	}
	opts.Limit = 1
	for range 2 {
		upgrade, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Equal(t, 1, upgrade.MessagesUpdated)
		assert.Equal(t, 1, upgrade.MessagesProcessed)
	}
	opts.Limit = 0
	again, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, again.MessagesProcessed)
}

func TestLimitedCatalogCheckUsesHeadReadTime(t *testing.T) {
	for _, phase := range []string{"history", "scan", "repair"} {
		t.Run(phase, func(t *testing.T) {
			imp, client, opts := importerFixture(t)
			now := time.Unix(1700100000, 0).UTC()
			imp.now = func() time.Time { return now }
			client.messages[1] = []Message{syntheticMessage(1, 1, "older")}
			if phase == "scan" {
				_, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				// Leave an edit for the scan to resume after the arrival.
				client.messages[1][0].EditedAt = now
			}
			client.messages[1] = append(client.messages[1], syntheticMessage(1, 2, "head"))
			client.messages[2] = []Message{syntheticMessage(2, 1, "other chat")}
			client.chats[1] = Conversation{ID: 1, Title: "First", LastMessageKnown: true, LastMessageID: 2}
			client.chats[2] = Conversation{ID: 2, Title: "Second", LastMessageKnown: true, LastMessageID: 1}
			opts.ChatIDs, opts.Limit, opts.Full = nil, 1, phase == "repair"
			first, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.Equal(t, 1, first.MessagesAdded)
			opts.Full = false
			now = now.Add(48 * time.Hour)
			client.messages[1][1].EditedAt = now
			client.requests = nil
			for range 2 {
				sum, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				require.Equal(t, 1, sum.MessagesProcessed)
			}
			assert.Equal(t, []historyRequest{{2, 0}, {1, 2}}, client.requests)
			client.requests = nil
			due, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, 1, due.MessagesUpdated)
			assert.Equal(t, []historyRequest{{1, 0}}, client.requests)
		})
	}
}

func TestIncrementalSyncCapturesEditBelowHead(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.messages[1] = fiveMessages("original")
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	id := archivedMessage(t, imp.store, first.SourceID, 1, 3)
	message := &client.messages[1][2]
	for i, text := range []string{"edited", "edited again"} {
		message.Text = text
		message.EditedAt = message.SentAt.Add(time.Duration(i+1) * time.Second)
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Equal(t, 1, sum.MessagesUpdated)
		assert.Zero(t, sum.MessagesAdded)
		assertArchivedEdit(t, imp.store, id, text, true)

		unchanged, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, unchanged.MessagesProcessed)
	}
}

func TestIncrementalEditWindowIncludesFiftiethID(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.pageSize = 50
	for id := int64(70); id <= 120; id++ {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, id, "original"))
	}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	for i := range 2 {
		client.messages[1][i].Text = "edited"
		client.messages[1][i].EditedAt = time.Unix(1700001000, 0).UTC()
	}
	body := func(id int64) string {
		t.Helper()
		text, err := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, first.SourceID, 1, id))
		require.NoError(t, err)
		return text
	}
	client.requests = nil
	opts.Limit = 1
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.MessagesUpdated)
	assert.Equal(t, []historyRequest{{1, 0}}, client.requests)
	assert.Equal(t, "edited", body(71))
	assert.Equal(t, "original", body(70))
	chat := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	assert.False(t, chat.ScanActive, "the last ID in the window finished the limited scan")

	opts.Full, opts.Limit = true, 0
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, "edited", body(70))

	// An arrival pushes the oldest ID of the window onto a second page.
	opts.Full = false
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 121, "arrival"))
	client.messages[1][1].EditedAt = client.messages[1][1].EditedAt.Add(time.Second)
	client.requests = nil
	active, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, active.MessagesUpdated)
	assert.Equal(t, []historyRequest{{1, 0}, {1, 72}}, client.requests)
}

func TestIncrementalEditUsesArchivedHeadAcrossSparseHistory(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.pageSize = 1
	for _, id := range []int64{70, 71, 120} {
		message, err := cliDecodeMessage(jsontext.Value(fmt.Sprintf(
			`{"id":%d,"chat_id":1,"from_id":101,"date":1700000000,"message":"original","rev":1}`, id)), 1)
		require.NoError(t, err)
		client.messages[1] = append(client.messages[1], message)
	}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	id := archivedMessage(t, imp.store, first.SourceID, 1, 71)

	// The newest message disappeared. Its ID still anchors the window.
	client.messages[1] = nil
	for _, id := range []int64{70, 71} {
		message, err := decodeMCPMessage(jsontext.Value(fmt.Sprintf(
			`{"id":"%d","chatId":"1","fromId":"101","date":"1700000000","editDate":"1700000100","text":"revised","out":false}`, id)), 1)
		require.NoError(t, err)
		client.messages[1] = append(client.messages[1], message)
	}
	client.requests = nil
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.MessagesUpdated)
	assert.Equal(t, []historyRequest{{1, 0}}, client.requests)
	assert.Equal(t, int64(120), storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1).Head)
	metadata, err := imp.store.GetMessageMetadataContext(t.Context(), id)
	require.NoError(t, err)
	var snapshot messageMetadata
	require.NoError(t, json.Unmarshal([]byte(metadata.String), &snapshot))
	assert.Equal(t, int64(1), snapshot.Revision, "MCP must preserve the known CLI revision")
}

func TestLimitedScanResumesEditAfterArrival(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.pageSize = 6
	client.messages[1] = fiveMessages("original")
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 6, "arrival"))
	client.messages[1][2].EditedAt = time.Unix(1700001000, 0).UTC()
	opts.Limit = 1
	arrival, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, arrival.MessagesAdded)
	assert.Zero(t, arrival.MessagesUpdated)
	chat := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	require.True(t, chat.ScanActive)
	assert.Equal(t, int64(5), chat.Head)
	assert.Equal(t, int64(4), chat.ScanBefore)

	resumed, err := NewImporter(imp.store, client).Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, resumed.MessagesUpdated)
	assert.Zero(t, resumed.MessagesAdded)
	chat = storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	assert.False(t, chat.ScanActive)
	assert.Equal(t, int64(6), chat.Head)
}

func TestLegacyInlineScanWithArrivalsKeepsOldEditWindow(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 71, "original"), syntheticMessage(1, 120, "head")}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 121, "arrival"), syntheticMessage(1, 122, "new head"))
	opts.Limit = 1
	limited, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.Equal(t, 1, limited.MessagesAdded)
	// A downgraded importer still needs a bound on the interrupted scan.
	require.Equal(t, int64(70), storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1).ScanFloor)

	// The old importer stopped at 120. Once the head advances to 122,
	// message 71 will be outside the next scan's window.
	blob := fmt.Sprintf(`{"account":%q,"chats":{"chat:1":{"initialized":true,"head":120,"history_done":true,"scan_active":true,"scan_before":122,"scan_head":122,"scan_floor":120}}}`, opts.Account.Identifier())
	runID, err := imp.store.StartSyncContext(t.Context(), first.SourceID, SourceType)
	require.NoError(t, err)
	require.NoError(t, imp.store.CompleteSyncAndPreserveSourceCursorContext(t.Context(), runID, first.SourceID, blob))
	client.messages[1][0].Text = "edited"
	client.messages[1][0].EditedAt = time.Unix(1700001000, 0).UTC()
	opts.Limit = 0
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.MessagesAdded)
	assert.Equal(t, 1, sum.MessagesUpdated)
	assertArchivedEdit(t, imp.store, archivedMessage(t, imp.store, first.SourceID, 1, 71), "edited", true)
	chat := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	assert.False(t, chat.ScanActive)
	assert.Equal(t, int64(122), chat.Head)
}

func TestQuietCatalogChatEditRechecks(t *testing.T) {
	imp, client, opts := importerFixture(t)
	now := time.Unix(1700100000, 0).UTC()
	imp.now = func() time.Time { return now }
	opts.ChatIDs = nil
	chat := client.chats[1]
	chat.LastMessageKnown, chat.LastMessageID = true, 1
	client.chats[1] = chat
	client.messages[1] = []Message{syntheticMessage(1, 1, "original")}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)

	client.messages[1][0].EditedAt = now
	client.requests = nil
	now = now.Add(20*time.Hour - time.Second)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Empty(t, client.requests, "initial history counts as a check")

	now = now.Add(time.Second)
	due, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, due.MessagesUpdated)
	assert.Equal(t, []historyRequest{{1, 0}}, client.requests, "due at exactly 20 hours")

	client.requests = nil
	now = now.Add(-time.Hour)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, []historyRequest{{1, 0}}, client.requests, "a clock rollback must not defer the next check")

	// A legacy checkpoint has no check time. Read the chat once on upgrade.
	legacy := &ChatState{Initialized: true, Head: 1, HistoryDone: true}
	state := SyncState{Account: opts.Account.Identifier(), Chats: map[string]*ChatState{chatKey(1): legacy}}
	blob, err := state.Marshal()
	require.NoError(t, err)
	require.NotContains(t, blob, "edit_checked_at")
	runID, err := imp.store.StartSyncContext(t.Context(), first.SourceID, SourceType)
	require.NoError(t, err)
	require.NoError(t, imp.store.CompleteSyncAndPreserveSourceCursorContext(t.Context(), runID, first.SourceID, blob))
	client.messages[1][0].EditedAt = now
	client.requests = nil
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, sum.MessagesUpdated)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, []historyRequest{{1, 0}}, client.requests)
}

// CancelAfterCommit replaces the global SQL logger. Do not run in parallel.
func TestIncrementalEditCanceledAfterCommit(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 1, "original")}
	client.messages[1][0].Media = []Media{{ID: "document:1", ChatID: 1, MessageID: 1, Role: "document", Size: 40, URL: "https://api.inline.chat/file"}}
	const content = "downloaded"
	imp.mediaTransport = mediaRoundTripper(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(content)), Body: io.NopCloser(strings.NewReader(content)), Request: request}, nil
	})
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.Equal(t, 1, first.AttachmentsDownloaded)
	id := archivedMessage(t, imp.store, first.SourceID, 1, 1)
	message := &client.messages[1][0]
	message.Text = "edited"
	message.EditedAt = message.SentAt.Add(time.Hour)
	message.Reactions = []Reaction{{UserID: 101, Emoji: "👍"}}
	message.Media = append(message.Media, Media{ID: "document:2", ChatID: 1, MessageID: 1, Role: "document", Size: 40, URL: "https://api.inline.chat/file"})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		body, err := imp.store.GetMessageBodyText(t.Context(), id)
		require.NoError(t, err)
		return body == "edited"
	})
	_, err = imp.Import(ctx, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, canceled())
	assertArchivedEdit(t, imp.store, id, "edited", true)
	refs, err := imp.store.MessageInlineProviderAttachments(t.Context(), id)
	require.NoError(t, err)
	assert.NotEmpty(t, refs["inline:document:1"].ContentHash)
	assert.Equal(t, attachmentpolicy.StatePending, refs["inline:document:2"].State)
	reactions := readMCPReactionSnapshot(t, imp.store, id)
	require.Len(t, reactions, 1)
	assert.Equal(t, "👍", reactions[0].Emoji)
	retry, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, retry.MessagesProcessed)
	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 1, backfill.AttachmentsDownloaded)
	assertInlineMessageSize(t, imp, id, int64(len(message.Text)+2*len(content)))
}

func TestImportCapturesHistoryRepliesAndFullRepairWithoutDeletingArchive(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	for id := int64(1); id <= 5; id++ {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, id, fmt.Sprintf("message %d", id)))
	}
	client.messages[1][4].ReplyToMessageID = 1
	summary, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(5, summary.MessagesAdded)
	parent := archivedMessage(t, imp.store, summary.SourceID, 1, 1)
	child := archivedMessage(t, imp.store, summary.SourceID, 1, 5)
	var metadata string
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT metadata FROM messages WHERE id = ?`), child).Scan(&metadata))
	assertions.NotContains(metadata, `"edited_at"`, "messages with no source edit date must omit it from archived metadata")
	parentLink, err := imp.store.GetMessageReplyToMessageIDContext(t.Context(), child)
	requires.NoError(err)
	assertions.Equal(parent, parentLink.Int64)
	state := storedState(t, imp, summary.SourceID, opts.Account.Identifier())
	assertions.True(state.chat(1).HistoryDone)
	assertions.Equal(int64(5), state.chat(1).Head)
	second, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Zero(second.MessagesAdded)
	assertions.Zero(second.MessagesProcessed)
	// New replies to an old root are ordinary chat history, independent of the
	// root's timestamp. Capture the new ID and a recent edit together.
	newReply := syntheticMessage(1, 6, "late reply")
	newReply.ReplyToMessageID = 1
	client.messages[1] = append(client.messages[1], newReply)
	client.messages[1][2].Text = "edited surviving message"
	editedAt := time.Unix(1700001000, 0).UTC()
	client.messages[1][2].EditedAt = editedAt
	incremental, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(1, incremental.MessagesAdded)
	id3 := archivedMessage(t, imp.store, summary.SourceID, 1, 3)
	// Removed source messages remain present when a full repair updates all
	// surviving records. Archive-local labels must survive provider refresh.
	labelID, err := imp.store.EnsureLabel(t.Context(), summary.SourceID, "archive-tag", "archive tag", "user")
	requires.NoError(err)
	requires.NoError(imp.store.AddMessageLabels(t.Context(), id3, []int64{labelID}))
	client.messages[1] = client.messages[1][1:]
	opts.Full = true
	full, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(5, full.MessagesUpdated)
	assertions.Zero(full.MessagesAdded)
	body, err := imp.store.GetMessageBodyText(t.Context(), id3)
	requires.NoError(err)
	assertions.Equal("edited surviving message", body)
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT metadata FROM messages WHERE id = ?`), id3).Scan(&metadata))
	var archivedMetadata messageMetadata
	requires.NoError(json.Unmarshal([]byte(metadata), &archivedMetadata))
	assertions.WithinDuration(editedAt, archivedMetadata.EditedAt, 0, "full repair must retain the actual source edit date")
	archivedMessage(t, imp.store, summary.SourceID, 1, 1)
	var labels int
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM message_labels WHERE message_id = ? AND label_id = ?`), id3, labelID).Scan(&labels))
	assertions.Equal(1, labels)
}

func TestLimitedHistoryAndInterruptedFullRepairConvergeAcrossRuns(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	client.messages[1] = fiveMessages("original")
	opts.Limit = 1
	var sourceID int64
	for range 5 {
		summary, err := imp.Import(t.Context(), opts)
		requires.NoError(err)
		assertions.Equal(1, summary.MessagesProcessed)
		sourceID = summary.SourceID
	}
	// The final message can consume the budget just before a terminal empty
	// read; the next run certifies complete coverage without revisiting IDs.
	_, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.True(storedState(t, imp, sourceID, opts.Account.Identifier()).chat(1).HistoryDone)
	for index := range client.messages[1] {
		client.messages[1][index].Text = "repaired"
	}
	opts.Full = true
	for index := range 5 {
		summary, runErr := imp.Import(t.Context(), opts)
		requires.NoError(runErr)
		assertions.Equal(1, summary.MessagesUpdated)
		if index == 0 {
			client.messages[1] = append(client.messages[1], syntheticMessage(1, 6, "arrival during repair"))
		}
	}
	state := storedState(t, imp, sourceID, opts.Account.Identifier())
	assertions.False(state.chat(1).RepairActive)
	for id := int64(1); id <= 5; id++ {
		body, readErr := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, sourceID, 1, id))
		requires.NoError(readErr)
		assertions.Equal("repaired", body)
	}
	opts.Full = false
	summary, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(1, summary.MessagesAdded)
	archivedMessage(t, imp.store, sourceID, 1, 6)
}

func TestImportCancellationPersistsOnlyDurableCursor(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	sourceBefore, err := imp.store.GetSourceByTypeAndIdentifier(t.Context(), SourceType, opts.Account.Identifier())
	requires.NoError(err)
	client.messages[1] = fiveMessages("history")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.beforePage = func(_ context.Context, _ int64, before int64) error {
		if before == 4 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	summary, err := imp.Import(ctx, opts)
	requires.ErrorIs(err, context.Canceled)
	assertions.Equal(2, summary.MessagesAdded)
	state := storedState(t, imp, summary.SourceID, opts.Account.Identifier())
	assertions.Equal(int64(4), state.chat(1).HistoryBefore)
	sourceAfter, readErr := imp.store.GetSourceByID(summary.SourceID)
	requires.NoError(readErr)
	assertions.Equal(sourceBefore.LastSyncAt, sourceAfter.LastSyncAt, "interrupted import must not publish a successful source timestamp")
	client.beforePage = nil
	resumed, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(3, resumed.MessagesAdded)
	sourceAfter, readErr = imp.store.GetSourceByID(resumed.SourceID)
	requires.NoError(readErr)
	assertions.True(sourceAfter.LastSyncAt.Valid, "successful resume must publish source status")
	var count int
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='inline'`).Scan(&count))
	assertions.Equal(5, count)
}

func TestSQLiteBodyWriteFailureHoldsCursorAndRetriesSnapshot(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	imp.store = testutil.NewSQLiteTestStore(t)
	_, registerErr := imp.store.GetOrCreateSource(SourceType, client.account.Identifier())
	requires.NoError(registerErr)
	client.messages[1] = fiveMessages("history")
	_, err := imp.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_inline_body BEFORE INSERT ON message_bodies WHEN NEW.message_id IN (SELECT id FROM messages WHERE source_message_id='chat:1:message:3') BEGIN SELECT RAISE(ABORT,'synthetic body failure'); END`)
	requires.NoError(err)
	summary, err := imp.Import(t.Context(), opts)
	requires.Error(err)
	assertions.Equal(2, summary.MessagesAdded)
	failedRun, runErr := imp.store.GetLatestSync(summary.SourceID)
	requires.NoError(runErr)
	assertions.Equal(store.SyncStatusFailed, failedRun.Status)
	assertions.Contains(failedRun.ErrorMessage.String, "synthetic body failure")
	state := storedState(t, imp, summary.SourceID, opts.Account.Identifier())
	assertions.Equal(int64(4), state.chat(1).HistoryBefore)
	rows, err := imp.store.MessageExistsBatch(summary.SourceID, []string{messageKey(1, 3)})
	requires.NoError(err)
	assertions.Empty(rows, "failed body transaction must not leave a message-only snapshot")
	_, err = imp.store.DB().ExecContext(t.Context(), `DROP TRIGGER fail_inline_body`)
	requires.NoError(err)
	var databaseSequence int
	var databaseName, databasePath string
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), `PRAGMA database_list`).Scan(&databaseSequence, &databaseName, &databasePath))
	requires.NoError(imp.store.Close())
	reopened, err := store.OpenForTest(t.Context(), databasePath)
	requires.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	imp = NewImporter(reopened, client)
	resumed, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(3, resumed.MessagesAdded)
	id := archivedMessage(t, imp.store, summary.SourceID, 1, 3)
	raw, err := imp.store.GetMessageRaw(id)
	requires.NoError(err)
	assertions.NotEmpty(raw)
	var indexed int
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'history'`).Scan(&indexed))
	assertions.Equal(5, indexed)
}

func TestAccountMismatchRejectsBeforeMessageWrites(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 1, "selected history")}
	client.account.UserID = 100
	_, err := imp.Import(t.Context(), opts)
	requires.ErrorContains(err, "different account")
	var count int
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='inline'`).Scan(&count))
	assertions.Zero(count)

	client.account = opts.Account
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='inline'`).Scan(&count))
	assertions.Equal(1, count, "the same history must be archived once account verification succeeds")
}

func TestImportRequiresRegisteredSourceWithoutRecreatingAccount(t *testing.T) {
	imp, client, opts := importerFixture(t)
	imp.store = testutil.NewSQLiteTestStore(t)
	client.messages[1] = []Message{syntheticMessage(1, 1, "unregistered")}
	_, err := imp.Import(t.Context(), opts)
	require.Error(t, err)
	for _, table := range []string{"sources", "sync_runs", "conversations", "messages"} {
		var count int
		require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count))
		assert.Zero(t, count, table)
	}
}

func TestDefaultDiscoveryAddsNewChatsAndExplicitSelectionRestrictsScope(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	opts.ChatIDs = nil
	client.messages[1] = []Message{syntheticMessage(1, 1, "first chat")}
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(1, first.MessagesAdded)
	assertions.Equal(1, client.discoverCalls)
	client.chats[2] = Conversation{ID: 2, Type: "group", ParentChatID: 1, RootMessageID: 1}
	client.messages[2] = []Message{syntheticMessage(2, 1, "new child")}
	second, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(1, second.MessagesAdded)
	assertions.Equal(2, client.discoverCalls)
	archivedMessage(t, imp.store, first.SourceID, 2, 1)
	client.chats[3] = Conversation{ID: 3, Type: "dm"}
	client.messages[3] = []Message{syntheticMessage(3, 1, "outside explicit selection")}
	opts.ChatIDs = []int64{1}
	third, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Zero(third.MessagesAdded)
	assertions.Equal(2, client.discoverCalls, "explicit selection does not broaden discovery")
	rows, err := imp.store.MessageExistsBatch(first.SourceID, []string{messageKey(3, 1)})
	requires.NoError(err)
	assertions.Empty(rows)
}

func TestDefaultDiscoveryAcceptsAuthoritativeEmptyCLICatalog(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, _, opts := importerFixture(t)
	opts.ChatIDs = nil
	imp.client = NewCLIClient(cliProcessFixture(t, `case "$*" in
  "--version") printf '%s' 'inline 0.7.15' ;;
  "doctor --json --compact") printf '%s' '{"config":{"apiBaseUrl":"https://api.inline.chat/v1","realtimeUrl":"wss://api.inline.chat/realtime"}}' ;;
  "auth me --json --compact") printf '%s' '{"id":99}' ;;
  "chats list --include-subthreads --json --compact") printf '%s' '{"chats":[]}' ;;
  *) exit 9 ;;
esac
`))
	summary, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Zero(summary.MessagesProcessed)
	assertions.Zero(summary.ConversationsProcessed)
}

func TestInlineIDsScopeCollidingMessagesToSelectedChats(t *testing.T) {
	imp, client, opts := importerFixture(t)
	client.chats[2] = Conversation{ID: 2, Type: "group"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "first chat")}
	client.messages[2] = []Message{syntheticMessage(2, 1, "second chat")}
	opts.ChatIDs = []int64{1, 2}
	summary, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.MessagesAdded)
	assert.NotEqual(t, archivedMessage(t, imp.store, summary.SourceID, 1, 1), archivedMessage(t, imp.store, summary.SourceID, 2, 1))
}

func TestPausedRepairDoesNotBlockFullRepairOfNewSelection(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 2, "a2"), syntheticMessage(1, 1, "a1")}
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[2] = []Message{syntheticMessage(2, 2, "b2"), syntheticMessage(2, 1, "b1")}
	opts.ChatIDs = []int64{1, 2}
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	opts.ChatIDs = []int64{1}
	opts.Full = true
	opts.Limit = 1
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.True(storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1).RepairActive)
	client.messages[2][0].Text = "b2 repaired"
	opts.ChatIDs = []int64{2}
	opts.Limit = 0
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	body, err := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, first.SourceID, 2, 2))
	requires.NoError(err)
	assertions.Equal("b2 repaired", body)
	state := storedState(t, imp, first.SourceID, opts.Account.Identifier())
	assertions.False(state.RepairPending)
	assertions.True(state.chat(1).RepairActive, "paused chat debt retained")
}

func TestFullRepairIncludesAddedScopeWithoutRestartingActiveChat(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	client.messages[1] = []Message{syntheticMessage(1, 3, "a3"), syntheticMessage(1, 2, "a2"), syntheticMessage(1, 1, "a1")}
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[2] = []Message{syntheticMessage(2, 2, "b2"), syntheticMessage(2, 1, "b1")}
	opts.ChatIDs = []int64{1, 2}
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	opts.ChatIDs = []int64{1}
	opts.Full, opts.Limit = true, 1
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	client.messages[2][0].Text = "b2 repaired"
	opts.ChatIDs, opts.Limit = []int64{1, 2}, 0
	summary, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(4, summary.MessagesUpdated, "resume A after its durable cursor and refresh newly selected B")
	body, err := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, first.SourceID, 2, 2))
	requires.NoError(err)
	assertions.Equal("b2 repaired", body)
	state := storedState(t, imp, first.SourceID, opts.Account.Identifier())
	assertions.False(state.RepairPending)
	assertions.Empty(state.RepairScope)
}

func TestAlternateProjectionPreservesRawAndPendingMediaEvidence(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	message := syntheticMessage(1, 1, "original")
	message.Media = []Media{{ID: "photo:9", ChatID: 1, MessageID: 1, MIMEType: "image/jpeg", Role: "photo"}}
	client.messages[1] = []Message{message}
	opts.NoMedia = true
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	id := archivedMessage(t, imp.store, first.SourceID, 1, 1)
	originalRaw, err := imp.store.GetMessageRaw(id)
	requires.NoError(err)
	client.messages[1][0].Text = "new projection"
	client.messages[1][0].Raw = jsontext.Value(`{"id":"1","text":"new projection"}`)
	client.messages[1][0].RawFormat = RawMCPFormat
	client.messages[1][0].Media = nil
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	raw, err := imp.store.GetMessageRaw(id)
	requires.NoError(err)
	assertions.Equal(originalRaw, raw)
	value, err := imp.store.GetMessageMetadata(id)
	requires.NoError(err)
	var metadata messageMetadata
	requires.NoError(json.Unmarshal([]byte(value.String), &metadata))
	assertions.Equal(RawCLIFormat, metadata.RawFormat)
	assertions.Equal(RawMCPFormat, metadata.ProjectionFormat)
	requires.Len(metadata.Media, 1)
	assertions.Equal("photo:9", metadata.Media[0].ID)
	refs, err := imp.store.MessageInlineProviderAttachments(t.Context(), id)
	requires.NoError(err)
	assertions.Contains(refs, "inline:photo:9")
}

func TestFullReactionRemovalAndUnavailableProjectionPreservesSnapshot(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	message := syntheticMessage(1, 1, "reacted")
	message.Reactions = []Reaction{{UserID: 101, Emoji: "test"}}
	client.messages[1] = []Message{message}
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	id := archivedMessage(t, imp.store, first.SourceID, 1, 1)
	client.messages[1][0].RawFormat = RawMCPFormat
	client.messages[1][0].Reactions = nil
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	var count int
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), id).Scan(&count))
	assertions.Equal(1, count)
	client.messages[1][0].RawFormat = RawCLIFormat
	client.messages[1][0].Reactions = []Reaction{}
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), id).Scan(&count))
	assertions.Zero(count)
}

func TestImportUsesReactionTimestampAndKeepsMissingDateUnknown(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	message := syntheticMessage(1, 1, "reacted")
	date := message.SentAt.Add(time.Hour)
	message.Reactions = []Reaction{{UserID: 101, Emoji: "known", CreatedAt: date}, {UserID: 101, Emoji: "unknown"}}
	client.messages[1] = []Message{message}
	summary, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	id := archivedMessage(t, imp.store, summary.SourceID, 1, 1)
	var known, unknown sql.NullTime
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT created_at FROM reactions WHERE message_id = ? AND reaction_value = ?`), id, "known").Scan(&known))
	requires.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT created_at FROM reactions WHERE message_id = ? AND reaction_value = ?`), id, "unknown").Scan(&unknown))
	requires.True(known.Valid)
	assertions.WithinDuration(date, known.Time, 0)
	assertions.False(unknown.Valid)
}

func TestLoadSyncStateRejectsForeignAccountAndMalformedCursor(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	legacy, err := LoadSyncState(`{"account":"api.inline.chat:user:99","chats":{}}`, "api.inline.chat:user:99")
	requires.NoError(err)
	assertions.Zero(legacy.NextChatID)
	for _, id := range []int64{-1, MaxID + 1} {
		_, err = LoadSyncState(fmt.Sprintf(`{"account":"api.inline.chat:user:99","next_chat_id":%d,"chats":{}}`, id), "api.inline.chat:user:99")
		requires.Error(err)
	}

	_, err = LoadSyncState(`{"account":"api.inline.chat:user:100","chats":{}}`, "api.inline.chat:user:99")
	requires.Error(err)
	_, err = LoadSyncState(`{"account":"api.inline.chat:user:99","chats":{"chat:1":{"history_before":-1}}}`, "api.inline.chat:user:99")
	requires.Error(err)
	_, err = LoadSyncState(`{"account":"api.inline.chat:user:99","chats":{"chat:1":null}}`, "api.inline.chat:user:99")
	requires.Error(err)
	for _, passDone := range []string{"[0]", "[1,1]"} {
		_, err = LoadSyncState(`{"account":"api.inline.chat:user:99","pass_done":`+passDone+`,"chats":{}}`, "api.inline.chat:user:99")
		requires.Error(err)
	}
}

func TestLimitedImportsRotateChatsAcrossRestartsAndFullRepair(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs, opts.Limit = nil, 1
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "busy chat")}
	for id := int64(1); id <= 3; id++ {
		client.messages[2] = append(client.messages[2], syntheticMessage(2, id, "later chat"))
	}
	var sourceID int64
	for run := range int64(8) {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, run+2, "arrival"))
		// A new importer must use the stored cursor, not process-local state.
		imp = NewImporter(imp.store, client)
		sum, err := imp.Import(t.Context(), opts)
		requires.NoError(err)
		assertions.LessOrEqual(sum.MessagesProcessed, 1)
		sourceID = sum.SourceID
	}
	assertions.True(storedState(t, imp, sourceID, opts.Account.Identifier()).chat(2).HistoryDone)
	for id := int64(1); id <= 3; id++ {
		archivedMessage(t, imp.store, sourceID, 2, id)
		client.messages[2][id-1].Text = "refreshed"
	}
	opts.Full = true
	var previousRepairBefore int64
	for run := range int64(8) {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, run+10, "arrival during repair"))
		imp = NewImporter(imp.store, client)
		sum, err := imp.Import(t.Context(), opts)
		requires.NoError(err)
		assertions.LessOrEqual(sum.MessagesProcessed, 1)
		chat := storedState(t, imp, sourceID, opts.Account.Identifier()).chat(2)
		if chat.RepairBefore > 0 {
			if previousRepairBefore > 0 {
				assertions.LessOrEqual(chat.RepairBefore, previousRepairBefore, "active repair never restarts its cursor")
			}
			previousRepairBefore = chat.RepairBefore
		}
	}
	assertions.False(storedState(t, imp, sourceID, opts.Account.Identifier()).chat(2).RepairActive)
	for id := int64(1); id <= 3; id++ {
		body, err := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, sourceID, 2, id))
		requires.NoError(err)
		assertions.Equal("refreshed", body)
	}
}

func TestInterruptedImportPreservesRotationAndPausedSelection(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs = []int64{1, 2}
	client.pageSize = 1
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "older"), syntheticMessage(1, 2, "newer")}
	client.messages[2] = []Message{syntheticMessage(2, 1, "later chat")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.beforePage = func(_ context.Context, chatID, beforeID int64) error {
		if chatID == 1 && beforeID > 0 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	sum, err := imp.Import(ctx, opts)
	requires.ErrorIs(err, context.Canceled)
	assertions.Equal(1, sum.MessagesAdded)
	state := storedState(t, imp, sum.SourceID, opts.Account.Identifier())
	assertions.Equal(int64(2), state.NextChatID)
	assertions.Equal(int64(2), state.chat(1).HistoryBefore)
	client.beforePage, client.requests = nil, nil
	imp = NewImporter(imp.store, client)
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	requires.NotEmpty(client.requests)
	assertions.Equal(int64(2), client.requests[0].ChatID)
	archivedMessage(t, imp.store, sum.SourceID, 1, 1)
	archivedMessage(t, imp.store, sum.SourceID, 2, 1)
	_, err = imp.BackfillMedia(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(int64(2), storedState(t, imp, sum.SourceID, opts.Account.Identifier()).NextChatID, "backfill preserves sync rotation")
	empty := opts
	empty.ChatIDs = nil
	client.discover = func(context.Context) ([]Conversation, error) { return nil, nil }
	emptySum, err := imp.Import(t.Context(), empty)
	requires.NoError(err)
	assertions.Zero(emptySum.MessagesProcessed)
	client.discover = nil
	// A paused next-chat cursor never broadens the newly selected scope.
	opts.ChatIDs, opts.Limit = []int64{1}, 1
	client.requests = nil
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 3, "selected arrival"))
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	for _, request := range client.requests {
		assertions.Equal(int64(1), request.ChatID)
	}
}

func TestInterruptedPassesCompleteWhenEachRunFinishesOneChat(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs = []int64{1, 2, 3}
	for id := int64(1); id <= 3; id++ {
		client.chats[id] = Conversation{ID: id, Type: "dm"}
		client.messages[id] = []Message{syntheticMessage(id, 1, "only message")}
	}
	sourceID := int64(0)
	completed := false
	// Each run is cancelled as soon as it reaches a second chat, as a
	// scheduler yield would cut short a pass longer than its hold time.
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		visited := map[int64]bool{}
		client.beforePage = func(_ context.Context, chatID, _ int64) error {
			visited[chatID] = true
			if len(visited) > 1 {
				cancel()
				return ctx.Err()
			}
			return nil
		}
		imp = NewImporter(imp.store, client)
		sum, err := imp.Import(ctx, opts)
		cancel()
		sourceID = sum.SourceID
		if err == nil {
			completed = true
			break
		}
		requires.ErrorIs(err, context.Canceled)
	}
	requires.True(completed, "chats finished by interrupted runs count toward the pass")
	source, err := imp.store.GetSourceByID(sourceID)
	requires.NoError(err)
	assertions.True(source.LastSyncAt.Valid)
	assertions.Empty(storedState(t, imp, sourceID, opts.Account.Identifier()).PassDone)

	client.beforePage, client.requests = nil, nil
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	requested := map[int64]bool{}
	for _, request := range client.requests {
		requested[request.ChatID] = true
	}
	assertions.Equal(map[int64]bool{1: true, 2: true, 3: true}, requested, "a completed pass starts the next pass from every chat")
}

func TestFullRepairRevisitsChatsFinishedEarlierInThePass(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs = []int64{1, 2}
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "original")}
	client.messages[2] = []Message{syntheticMessage(2, 1, "original")}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.beforePage = func(_ context.Context, chatID, _ int64) error {
		if chatID == 2 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	sum, err := imp.Import(ctx, opts)
	requires.ErrorIs(err, context.Canceled)
	requires.Equal([]int64{1}, storedState(t, imp, sum.SourceID, opts.Account.Identifier()).PassDone)

	client.beforePage = nil
	client.messages[1][0].Text = "refreshed"
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	body, err := imp.store.GetMessageBodyText(t.Context(), archivedMessage(t, imp.store, sum.SourceID, 1, 1))
	requires.NoError(err)
	assertions.Equal("refreshed", body)
}

func TestLimitedRunsIgnoreProgressOfAnInterruptedPass(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs = []int64{1, 2}
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "original")}
	for id := int64(1); id <= 6; id++ {
		client.messages[2] = append(client.messages[2], syntheticMessage(2, id, "busy chat"))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.beforePage = func(_ context.Context, chatID, _ int64) error {
		if chatID == 2 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	sum, err := imp.Import(ctx, opts)
	requires.ErrorIs(err, context.Canceled)
	requires.Equal([]int64{1}, storedState(t, imp, sum.SourceID, opts.Account.Identifier()).PassDone)

	client.beforePage = nil
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 2, "arrival"))
	opts.Limit = 1
	for range 2 {
		_, err = imp.Import(t.Context(), opts)
		requires.NoError(err)
	}
	archivedMessage(t, imp.store, sum.SourceID, 1, 2)
	assertions.Equal([]int64{1}, storedState(t, imp, sum.SourceID, opts.Account.Identifier()).PassDone, "the interrupted unlimited pass resumes later")
}

func TestFailedChatDoesNotStarveChatsFinishedEarlier(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	opts.ChatIDs = []int64{1, 2}
	client.chats[2] = Conversation{ID: 2, Type: "dm"}
	client.messages[1] = []Message{syntheticMessage(1, 1, "original")}
	client.messages[2] = []Message{syntheticMessage(2, 1, "unreachable")}
	unavailable := errors.New("synthetic provider failure")
	client.beforePage = func(_ context.Context, chatID, _ int64) error {
		if chatID == 2 {
			return unavailable
		}
		return nil
	}
	var sourceID int64
	for run := range int64(2) {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, run+2, "arrival"))
		sum, err := imp.Import(t.Context(), opts)
		requires.ErrorIs(err, unavailable)
		sourceID = sum.SourceID
		archivedMessage(t, imp.store, sourceID, 1, run+2)
	}
	assertions.Empty(storedState(t, imp, sourceID, opts.Account.Identifier()).PassDone)
}

func TestLimitedImportFinishesHistoryDespiteOngoingArrivals(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)
	imp, client, opts := importerFixture(t)
	client.pageSize, opts.Limit = 1, 1
	client.messages[1] = fiveMessages("initial history")
	first, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	client.messages[1] = append(client.messages[1], syntheticMessage(1, 6, "arrival before interruption"))
	// The unlimited path still starts a scan. Interrupt it after a durable
	// message to exercise a checkpoint saved before history-first capture.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.beforePage = func(_ context.Context, _ int64, beforeID int64) error {
		if beforeID == 6 {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	opts.Limit = 0
	_, err = imp.Import(ctx, opts)
	requires.ErrorIs(err, context.Canceled)
	prior := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	assertions.True(prior.ScanActive)
	assertions.Equal(int64(6), prior.ScanBefore)
	assertions.Equal(int64(5), prior.HistoryBefore)
	client.beforePage, opts.Limit = nil, 1
	for run := range int64(4) {
		client.messages[1] = append(client.messages[1], syntheticMessage(1, run+7, "ongoing arrival"))
		imp = NewImporter(imp.store, client)
		sum, err := imp.Import(t.Context(), opts)
		requires.NoError(err)
		assertions.Equal(1, sum.MessagesProcessed)
		chat := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
		assertions.True(chat.ScanActive, "history progress retains the pinned interrupted scan")
		assertions.Equal(prior.ScanBefore, chat.ScanBefore)
		assertions.Equal(prior.ScanHead, chat.ScanHead)
		assertions.Equal(prior.ScanFloor, chat.ScanFloor)
	}
	assertions.True(storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1).HistoryDone)
	for id := int64(1); id <= 5; id++ {
		archivedMessage(t, imp.store, first.SourceID, 1, id)
	}
	// Once arrivals stop, the retained scan and newer messages converge too.
	for range 6 {
		imp = NewImporter(imp.store, client)
		sum, err := imp.Import(t.Context(), opts)
		requires.NoError(err)
		assertions.LessOrEqual(sum.MessagesProcessed, 1)
	}
	for id := int64(6); id <= 10; id++ {
		archivedMessage(t, imp.store, first.SourceID, 1, id)
	}
	chat := storedState(t, imp, first.SourceID, opts.Account.Identifier()).chat(1)
	assertions.False(chat.ScanActive)
	assertions.Equal(int64(10), chat.Head)
}

func TestDiscoveredChatsWithoutNewMessagesAreSkipped(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	imp, client, opts := importerFixture(t)
	opts.ChatIDs = nil
	client.chats[2] = Conversation{ID: 2, Type: "dm", Title: "Second chat"}
	for chatID := int64(1); chatID <= 2; chatID++ {
		for id := int64(1); id <= 3; id++ {
			client.messages[chatID] = append(client.messages[chatID], syntheticMessage(chatID, id, fmt.Sprintf("message %d", id)))
		}
	}
	list := func(chatID, lastMessageID int64) {
		chat := client.chats[chatID]
		chat.LastMessageID, chat.LastMessageKnown = lastMessageID, true
		client.chats[chatID] = chat
	}
	list(1, 3)
	list(2, 3)
	// Two-message pages leave chat 2's older history unfinished after a limited run.
	opts.Limit = 4
	_, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal([]historyRequest{{1, 0}, {1, 2}, {1, 0}, {1, 2}, {2, 0}}, client.requests, "a limited run scans after finishing history with budget left")
	opts.Limit = 0
	client.requests = nil
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal([]historyRequest{{2, 0}, {2, 2}, {2, 3}}, client.requests, "unfinished history is read even when nothing is new")

	client.requests = nil
	client.messages[2] = append(client.messages[2], syntheticMessage(2, 4, "arrival"))
	list(2, 4)
	changed, err := imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal(1, changed.MessagesAdded)
	assertions.Equal(1, changed.ConversationsProcessed)
	assertions.Equal([]historyRequest{{2, 0}, {2, 3}}, client.requests, "only the chat with a new message is read")

	client.requests = nil
	opts.ChatIDs = []int64{1, 2}
	_, err = imp.Import(t.Context(), opts)
	requires.NoError(err)
	assertions.Equal([]historyRequest{{1, 0}, {1, 2}, {2, 0}, {2, 3}}, client.requests, "an explicit selection has no catalog to compare")
}

func TestImporterPanicFailsRunAndFreesSource(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	account := Account{UserID: 42, Origin: ProductionOrigin}
	source, err := st.GetOrCreateSource(SourceType, account.Identifier())
	require.NoError(err)
	client := &fakeClient{
		account: account, chats: map[int64]Conversation{7: {ID: 7}},
		beforePage: func(context.Context, int64, int64) error { panic("synthetic panic") },
	}
	opts := ImportOptions{Account: account, ChatIDs: []int64{7}}
	require.PanicsWithValue("synthetic panic", func() { _, _ = NewImporter(st, client).Import(t.Context(), opts) })

	run, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
	client.beforePage = nil
	_, err = NewImporter(st, client).Import(t.Context(), opts)
	require.NoError(err, "the account is free to sync again")
}
