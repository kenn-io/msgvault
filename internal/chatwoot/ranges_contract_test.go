package chatwoot

import (
	"context"
	"math"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/chatwootapi"
	"golang.org/x/time/rate"
)

type contractAPI struct {
	*chatwootapi.API

	server      *httptest.Server
	mediaRouter *chatwootMediaRouter
}

func newContractAPI(t *testing.T, pageCap int, messages []map[string]any) *contractAPI {
	t.Helper()
	api := &contractAPI{API: chatwootapi.New(pageCap, messages, func() time.Time { return now() })}
	api.server = httptest.NewServer(api.API)
	t.Cleanup(api.server.Close)
	return api
}

func (api *contractAPI) client(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient(api.server.URL, 3, "synthetic-token")
	require.NoError(t, err)
	client.limiter = rate.NewLimiter(rate.Inf, 1)
	client.messageRangeCap = api.Cap
	if api.mediaRouter != nil {
		api.mediaRouter.attach(client)
	}
	return client
}

func contractRegister(t *testing.T, st *store.Store, api *contractAPI) (*Importer, *store.Source) {
	t.Helper()
	importer := NewImporter(st, api.client(t))
	sources, err := importer.Register(t.Context(), []Inbox{{ID: 7, Name: "Example Inbox"}})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, "chatwoot", sources[0].SourceType)
	return importer, sources[0]
}

func contractMessageIDs(t *testing.T, st *store.Store) []int64 {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id FROM messages WHERE message_type = 'chatwoot'`)
	require.NoError(t, err)
	defer func() { assert.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		id, err := strconv.ParseInt(raw, 10, 64)
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	slices.Sort(ids)
	return ids
}

// Replacing range traversal with a min/max cursor or treating a short page as
// complete must lose records in at least one of these independent fixtures.
func TestImportContractRangesPreserveDisorderedIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		pageCap, limit int
		full           bool
	}{
		{"cap_1", 1, 0, false}, {"cap_1000", 1000, 0, false}, {"capped", 3, 2, false}, {"full", 20, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checks, must := assert.New(t), require.New(t)
			want := []int64{1, 2, 7, 9, 15, 33, 41, 70, 111, 901, 904, 1301, 2100, math.MaxInt32}
			if tc.limit > 0 {
				want = want[:7]
			}
			messages := make([]map[string]any, 0, len(want))
			for i, id := range want {
				offset := int64((i * 7) % 5)
				if tc.limit > 0 {
					offset = int64(len(want) - i)
				}
				messages = append(messages, chatwootapi.Message(id, 1767225600+offset, nil))
			}
			api := newContractAPI(t, tc.pageCap, messages)
			st := testutil.NewTestStore(t)
			contractRegister(t, st, api)
			opts := ImportOptions{InboxID: 7, IncludePrivate: true, Limit: tc.limit, Full: tc.full}
			runs := 1
			if tc.limit > 0 {
				runs = len(want) + 2
			}
			for range runs {
				sum, err := NewImporter(st, api.client(t)).Import(t.Context(), opts)
				must.NoError(err)
				if tc.limit > 0 {
					checks.LessOrEqual(sum.MessagesProcessed, tc.limit)
				}
				if len(contractMessageIDs(t, st)) == len(want) {
					break
				}
			}
			checks.Equal(want, contractMessageIDs(t, st), "unfinished ranges survive importer restarts")
			_, err := NewImporter(st, api.client(t)).Import(t.Context(), opts)
			must.NoError(err)
			checks.Equal(want, contractMessageIDs(t, st), "restart must not create duplicates")
		})
	}
}

func TestImportContractMaximumIDMediaAndCall(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"initial", "limited", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			assert, require := assert.New(t), require.New(t)
			media := newMediaRefreshServer(t)
			router := newChatwootMediaRouter(t, media.server)
			attachment := map[string]any{"id": int64(2001), "file_type": "audio"}
			message := chatwootapi.Message(math.MaxInt32, now().Unix(), map[string]any{"id": int64(8), "type": "user"})
			message["content_type"], message["message_type"] = "voice_call", 1
			message["call"] = map[string]any{"id": 601, "direction": "outgoing", "status": "completed"}
			message["attachments"] = []any{attachment}
			api := newContractAPI(t, 1, []map[string]any{chatwootapi.Message(math.MaxInt32-1, now().Add(-time.Second).Unix(), nil), message})
			api.mediaRouter = router
			st := testutil.NewTestStore(t)
			imp, source := contractRegister(t, st, api)
			opts := mediaRefreshOptions(t)
			if mode == "limited" {
				opts.Limit = 1
			}
			if mode == "legacy" {
				api.Conversations[42] = api.Conversations[42][:1]
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
				legacy := savedState(t, st, source)
				legacy.Conversations["42"] = &conversationState{Pending: []idRange{{math.MaxInt32 - 1, math.MaxInt32}}}
				blob, err := legacy.marshal()
				require.NoError(err)
				parsed, err := parseSyncState(blob)
				require.NoError(err)
				assert.Equal(legacy.Conversations["42"].Pending, parsed.Conversations["42"].Pending)
				syncID, err := st.StartSyncContext(t.Context(), source.ID, SourceType)
				require.NoError(err)
				require.NoError(st.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, source.ID, blob))
				api.Conversations[42] = append(api.Conversations[42], message)
			}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			for tries := 0; sum.Partial && tries < 10; tries++ {
				sum, err = NewImporter(st, api.client(t)).Import(t.Context(), opts)
				require.NoError(err)
			}
			require.False(sum.Partial)
			if mode == "legacy" {
				_, err = NewImporter(st, api.client(t)).Import(t.Context(), opts)
				require.NoError(err)
			}
			chatID := contractArchivedMessageID(t, st, "2147483647")
			meetingID := contractArchivedMessageID(t, st, "call:2147483647")
			require.Contains(savedState(t, st, source).Conversations["42"].Artifacts, "2147483647")
			attachment["data_url"] = router.url(t, media.server, "/recording-a.ogg")
			attachment["transcribed_text"] = "maximumquartz transcript"
			_, err = NewImporter(st, api.client(t)).Import(t.Context(), opts)
			require.NoError(err)
			for _, id := range []int64{chatID, meetingID} {
				body, err := st.GetMessageBodyText(t.Context(), id)
				require.NoError(err)
				assert.Contains(body, "maximumquartz")
				_, payloads := readMediaRefreshBytes(t, st, id, opts.AttachmentsDir)
				assert.Equal([]string{"synthetic recording A bytes"}, payloads)
			}
			opts.Limit, opts.Full = 0, true
			_, err = NewImporter(st, api.client(t)).Import(t.Context(), opts)
			require.NoError(err)
			assert.Equal(chatID, contractArchivedMessageID(t, st, "2147483647"))
			assert.Equal(meetingID, contractArchivedMessageID(t, st, "call:2147483647"))
		})
	}
}

func TestImportContractRejectsIgnoredRangeBoundsWithoutPoisoningResume(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	api := newContractAPI(t, 20, []map[string]any{chatwootapi.Message(101, 1767225600, nil), chatwootapi.Message(102, 1767225601, nil)})
	st := testutil.NewTestStore(t)
	importer, _ := contractRegister(t, st, api)
	api.Mu.Lock()
	api.IgnoreBounds = true
	api.Mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := importer.Import(ctx, ImportOptions{InboxID: 7, IncludePrivate: true})
	require.ErrorContains(err, "does not support exact combined message bounds", "an incompatible range API must fail explicitly")
	require.NotErrorIs(err, context.DeadlineExceeded, "reject violated bounds rather than looping until cancellation")
	api.Mu.Lock()
	api.IgnoreBounds = false
	api.Mu.Unlock()
	_, err = NewImporter(st, api.client(t)).Import(t.Context(), ImportOptions{InboxID: 7, IncludePrivate: true})
	require.NoError(err)
	assert.Equal([]int64{101, 102}, contractMessageIDs(t, st))
}

func TestOversizedResponsesSplitAndResume(t *testing.T) {
	t.Parallel()
	for _, artifact := range []bool{false, true} {
		t.Run(strconv.FormatBool(artifact), func(t *testing.T) {
			t.Parallel()
			assert, require := assert.New(t), require.New(t)
			api := newContractAPI(t, 1000, nil)
			for id := int64(100); id < 360; id++ {
				api.AddMessage(1, id, now())
			}
			st := testutil.NewTestStore(t)
			imp, source := contractRegister(t, st, api)
			opts := ImportOptions{InboxID: 7}
			var lastAttachment map[string]any
			if artifact {
				for _, m := range api.Conversations[1] {
					lastAttachment = map[string]any{"id": m["id"], "file_type": "audio"}
					m["attachments"] = []any{lastAttachment}
				}
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
			}
			for _, m := range api.Conversations[1] {
				m["content"] = strings.Repeat("x", 150000)
				if !artifact {
					delete(m, "attachments")
				}
			}
			if artifact {
				lastAttachment["transcribed_text"] = "latequartz transcript"
			}
			imp.requestBudget = 8
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			require.True(sum.Partial)
			require.NotEmpty(savedState(t, st, source).Conversations)
			for range 60 {
				restarted := NewImporter(st, api.client(t))
				restarted.requestBudget = 20
				sum, err = restarted.Import(t.Context(), opts)
				require.NoError(err)
				if artifact {
					body, err := st.GetMessageBodyText(t.Context(), contractArchivedMessageID(t, st, "359"))
					require.NoError(err)
					if strings.Contains(body, "latequartz") {
						break
					}
				} else if !sum.Partial {
					break
				}
			}
			if artifact {
				body, err := st.GetMessageBodyText(t.Context(), contractArchivedMessageID(t, st, "359"))
				require.NoError(err)
				assert.Contains(body, "latequartz")
			} else {
				assert.False(sum.Partial)
			}
			assert.Len(contractMessageIDs(t, st), 260)
		})
	}
}

func TestOversizedSingleMessageFailsClearly(t *testing.T) {
	t.Parallel()
	api := newContractAPI(t, 1000, nil)
	api.AddMessage(1, 101, now())
	api.Conversations[1][0]["content"] = strings.Repeat("x", maxAPIBytes)
	st := testutil.NewTestStore(t)
	imp, _ := contractRegister(t, st, api)
	_, err := imp.Import(t.Context(), ImportOptions{InboxID: 7})
	require.ErrorIs(t, err, ErrResponseTooLarge)
	assert.Contains(t, err.Error(), "single message")
}

func TestRegisterToleratesDisplayNameAliasConflict(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	owner, err := st.GetOrCreateSource("mbox", "alias-owner@example.test")
	require.NoError(err)
	alias := "Support"
	_, err = st.UpdateSourceSettingsContext(t.Context(), owner.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)
	client, err := NewClient("https://chat.example.test", 3, "synthetic-token")
	require.NoError(err)
	imp := NewImporter(st, client)
	for range 2 {
		sources, err := imp.Register(t.Context(), []Inbox{{ID: 7, Name: "Support"}})
		require.NoError(err)
		require.Len(sources, 1)
		assert.Empty(sources[0].DisplayName.String)
		saved, err := st.GetSourceByID(sources[0].ID)
		require.NoError(err)
		assert.Empty(saved.DisplayName.String)
	}
}

func TestSearchStoredContactAddress(t *testing.T) {
	ctx := t.Context()
	contact := map[string]any{"id": int64(7), "type": "contact", "phone_number": "+12025550101", "email": "ann@example.org"}
	incoming := chatwootapi.Message(1, 1767225600, contact)
	outgoing := chatwootapi.Message(2, 1767225601, map[string]any{"id": int64(99), "type": "user", "name": "Example Assignee"})
	outgoing["message_type"] = 1
	api := newContractAPI(t, 10, []map[string]any{incoming, outgoing})
	api.Contact = contact
	st := testutil.NewTestStore(t)
	importer, _ := contractRegister(t, st, api)
	_, err := importer.Import(ctx, ImportOptions{InboxID: 7, Full: true})
	require.NoError(t, err)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	for _, tc := range []struct{ input, sourceID string }{
		{"from:ann@example.org", "1"}, {"to:ann@example.org", "2"}, {"-from:ann@example.org", "2"}, {"-to:ann@example.org", "1"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var want int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM messages WHERE source_message_id = ?"), tc.sourceID).Scan(&want))
			q := search.Parse(tc.input)
			rows, err := engine.Search(t.Context(), q, 10, 0)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, want, rows[0].ID)
			hits, _, err := st.SearchMessagesQueryContext(t.Context(), q, 0, 10)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.Equal(t, want, hits[0].ID)
		})
	}
}
