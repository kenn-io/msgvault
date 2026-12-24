package beeper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeMsg is one message held by the fake Beeper server. Messages live in a
// per-chat slice ordered oldest→newest; SortKey doubles as the cursor value.
type fakeMsg struct {
	ID              string
	ChatID          string // overrides ch.ID when set (e.g. member chat in a merge container)
	AccountID       string // overrides ch.AccountID when set (e.g. member account in a merge container)
	OmitAccountID   bool   // omits accountID from serialized JSON (tests missing-account fallback)
	SortKey         int
	Timestamp       time.Time
	Type            string // "" defaults to TEXT
	Text            string
	SenderID        string
	SenderName      string
	SendStatus      string
	IsSender        bool
	IsDeleted       bool
	IsHidden        bool
	EditedTimestamp *time.Time
	LinkedMessageID string
	Mentions        []string
	Reactions       []map[string]any
	Attachments     []map[string]any
}

type fakeChat struct {
	Merge            *ChatMerge
	MergedIntoChatID string
	DetailTruncated  bool
	ID               string
	AccountID        string
	// SearchAccountID controls which requested account returns this chat while
	// AccountID remains the payload value. It lets importer tests model a
	// response whose account field is empty or inconsistent.
	SearchAccountID string
	// MemberAccountIDs lists additional accounts whose per-account search
	// returns this chat, modelling a Beeper merge container whose accountID is
	// the Beeper account itself while each member account's search also returns
	// the container.
	MemberAccountIDs []string
	Network          string
	Title            string
	Type             string // "single" | "group"
	LastActivity     time.Time
	Participants     []map[string]any
	// ParticipantsTruncated makes the search listing report hasMore=true so
	// the importer fetches the chat detail for the full list.
	ParticipantsTruncated bool
	// ParticipantListingLimit controls how many participants a truncated search
	// result exposes. Zero keeps the historical one-participant fixture default.
	ParticipantListingLimit int
	// ParticipantsTotalUnknown omits the participants total from every payload,
	// so a truncated listing carries no authoritative roster size.
	ParticipantsTotalUnknown bool
	// StuckHead emulates a misbehaving live API whose direction=after pages
	// re-serve the head with a non-advancing cursor.
	StuckHead bool
	// TailCountdown emulates the live API's degenerate end-of-history
	// behavior: once a before-walk passes the oldest message, pages re-serve
	// the oldest messages under a synthetic decrementing cursor instead of
	// coming back empty.
	TailCountdown bool
	Msgs          []fakeMsg // oldest → newest
}

// fakeBeeper simulates the Beeper Desktop API surface the importer uses,
// with sortKey-cursor pagination semantics matching the real API.
type fakeBeeper struct {
	t        *testing.T
	pageSize int
	// chatPageSize paginates GET /v1/chats/search (0 = one page with
	// everything, which is what most tests want). When set, chats are served
	// newest-activity-first like the live API.
	chatPageSize int

	mu sync.Mutex
	// accounts is what GET /v1/accounts reports. Beeper omits its native
	// platform-sdk accounts here even though their chats are served normally,
	// so tests can register a chat without registering its account.
	accounts []map[string]any
	// failAccounts makes GET /v1/accounts answer 401, the way a stale token
	// is rejected.
	failAccounts bool
	// failChatSearch makes GET /v1/chats/search answer 400.
	failChatSearch bool
	// failChatGets makes GET /v1/chats/{id} answer 400 for the listed chats.
	// goneChatGets makes the same request answer 404 while the chat's messages
	// stay readable, as when Beeper drops a chat from its index.
	goneChatGets map[string]bool
	failChatGets map[string]bool
	chats        []*fakeChat
	assets       map[string][]byte // asset URL (mxc://...) -> bytes served by /v1/assets/serve
	// assetErrors makes /v1/assets/serve answer with the given status and
	// body for the listed asset URLs.
	assetErrors map[string]fakeAssetError
	// failMessageGets makes GET /v1/chats/{id}/messages/{mid} answer 400
	// (a non-retryable transient error) for the listed message IDs.
	failMessageGets map[string]bool
	// failMessageLists does the same for GET /v1/chats/{id}/messages.
	failMessageLists map[string]bool
	// failMessageListsTimes fails the next N message-list fetches of a chat.
	failMessageListsTimes map[string]int
	// failMessageListCursor fails message-list fetches for chatID when the
	// requested cursor equals the stored value.
	failMessageListCursor map[string]string
	// cancelAfterPages invokes cancelFn once after that many message-list
	// pages have been fully served (0 = disabled), emulating a mid-walk
	// interrupt between pages.
	cancelAfterPages int
	cancelFn         func()
	pagesServed      int
	// cancelOnMessageListChatID invokes cancelFn once after serving a
	// message-list response for the named chat.
	cancelOnMessageListChatID string
	blockMessageListChatID    string
	messageListStarted        chan struct{}
	blockChatGetID            string
	chatGetStarted            chan struct{}
	reqs                      []string // "PATH?QUERY" per request, in order
}

func newFakeBeeper(t *testing.T) *fakeBeeper {
	t.Helper()
	return &fakeBeeper{t: t, pageSize: 20, assets: map[string][]byte{}, failMessageGets: map[string]bool{},
		failMessageLists: map[string]bool{}, failMessageListsTimes: map[string]int{}, failMessageListCursor: map[string]string{}, failChatGets: map[string]bool{}}
}

// setMessageListFailure toggles a 400 response for message-list fetches of a chat.
func (f *fakeBeeper) setMessageListFailure(chatID string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failMessageLists[chatID] = fail
}

// failMessageListTimes makes the next n message-list fetches of a chat fail.
func (f *fakeBeeper) failMessageListTimes(chatID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failMessageListsTimes[chatID] = n
}

// setMessageGetFailure toggles a 400 response for single-message fetches of id.
func (f *fakeBeeper) setMessageGetFailure(id string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failMessageGets[id] = fail
}

type fakeAssetError struct {
	status int
	body   string
}

// setAssetError makes /v1/assets/serve fail for url with status and body.
func (f *fakeBeeper) setAssetError(url string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.assetErrors == nil {
		f.assetErrors = map[string]fakeAssetError{}
	}
	f.assetErrors[url] = fakeAssetError{status: status, body: body}
}

// setAsset makes an asset URL downloadable via /v1/assets/serve, replacing
// any failure set by setAssetError.
func (f *fakeBeeper) setAsset(url string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assets[url] = data
	delete(f.assetErrors, url)
}

// addAccount makes an account visible to GET /v1/accounts.
func (f *fakeBeeper) addAccount(acct map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accounts = append(f.accounts, acct)
}

// setAccountsFailure toggles a 401 response for the accounts endpoint.
func (f *fakeBeeper) setAccountsFailure(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAccounts = fail
}

// setChatSearchFailure toggles a 400 response for chat searches.
func (f *fakeBeeper) setChatSearchFailure(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failChatSearch = fail
}

// setChatGetFailure toggles a 400 response for chat-detail fetches of a chat.
func (f *fakeBeeper) setChatGetFailure(chatID string, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failChatGets[chatID] = fail
}

func (f *fakeBeeper) addChat(ch *fakeChat) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.chats = append(f.chats, ch)
}

func (f *fakeBeeper) chat(id string) *fakeChat {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.chats {
		if ch.ID == id {
			return ch
		}
	}
	return nil
}

// appendMsg adds a message to a chat and advances its LastActivity.
func (f *fakeBeeper) appendMsg(chatID string, m fakeMsg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.chats {
		if ch.ID == chatID {
			ch.Msgs = append(ch.Msgs, m)
			if m.Timestamp.After(ch.LastActivity) {
				ch.LastActivity = m.Timestamp
			}
			return
		}
	}
	require.Failf(f.t, "appendMsg failed", "unknown chat %s", chatID)
}

// prependMsgs adds messages behind a chat's existing oldest message, as Beeper
// Desktop does when it finishes backfilling a network's older history. The
// chat's lastActivity deliberately does not move: that is what makes the new
// history invisible to activity-filtered enumeration and head reconciliation.
func (f *fakeBeeper) prependMsgs(chatID string, msgs ...fakeMsg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.chats {
		if ch.ID == chatID {
			ch.Msgs = append(append([]fakeMsg{}, msgs...), ch.Msgs...)
			return
		}
	}
	require.Failf(f.t, "prependMsgs failed", "unknown chat %s", chatID)
}

// requests returns the request log ("PATH?QUERY" entries).
func (f *fakeBeeper) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func (f *fakeBeeper) resetRequests() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = nil
}

func (f *fakeBeeper) cancelMessageListFor(chatID string, cancelFn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelOnMessageListChatID = chatID
	f.cancelFn = cancelFn
}

func (f *fakeBeeper) blockChatGetFor(chatID string) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blockChatGetID = chatID
	f.chatGetStarted = make(chan struct{})
	return f.chatGetStarted
}

func (f *fakeBeeper) server() *httptest.Server {
	return httptest.NewServer(f.handler())
}

func (f *fakeBeeper) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		entry := r.URL.Path
		if r.URL.RawQuery != "" {
			entry += "?" + r.URL.RawQuery
		}
		f.reqs = append(f.reqs, entry)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/v1/accounts/"):
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failAccounts {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			for _, acct := range f.accounts {
				if acct["accountID"] == strings.TrimPrefix(path, "/v1/accounts/") {
					writeJSON(f.t, w, acct)
					return
				}
			}
			http.NotFound(w, r)
		case path == "/v1/accounts":
			f.writeAccounts(w)
		case path == "/v1/assets/serve":
			f.writeAsset(w, r)
		case path == "/v1/chats/search":
			f.writeChatSearch(w, r)
		case strings.HasPrefix(path, "/v1/chats/"):
			rest := strings.TrimPrefix(path, "/v1/chats/")
			switch parts := strings.SplitN(rest, "/", 3); {
			case len(parts) == 1:
				f.mu.Lock()
				blocked := f.blockChatGetID == parts[0]
				started := f.chatGetStarted
				if blocked {
					f.blockChatGetID = ""
				}
				f.mu.Unlock()
				if blocked {
					close(started)
					<-r.Context().Done()
					return
				}
				f.writeChat(w, parts[0])
			case len(parts) == 2 && parts[1] == "messages":
				f.mu.Lock()
				blocked := f.blockMessageListChatID == parts[0]
				started := f.messageListStarted
				if blocked {
					f.blockMessageListChatID = ""
				}
				f.mu.Unlock()
				if blocked {
					close(started)
					<-r.Context().Done()
					return
				}
				f.writeMessages(w, r, parts[0])
			case len(parts) == 3 && parts[1] == "messages":
				f.writeMessage(w, parts[0], parts[2])
			default:
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			}
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}
}

func (f *fakeBeeper) writeAsset(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if failure, failing := f.assetErrors[r.URL.Query().Get("url")]; failing {
		http.Error(w, failure.body, failure.status)
		return
	}
	data, ok := f.assets[r.URL.Query().Get("url")]
	if !ok {
		http.Error(w, `{"error":"asset not found"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(data)
}

func (f *fakeBeeper) writeAccounts(w http.ResponseWriter) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failAccounts {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	accounts := f.accounts
	if accounts == nil {
		accounts = []map[string]any{}
	}
	writeJSON(f.t, w, accounts)
}

func (f *fakeBeeper) writeChatSearch(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failChatSearch {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	accountID := q.Get("accountIDs")
	var after time.Time
	if v := q.Get("lastActivityAfter"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			http.Error(w, `{"error":"bad lastActivityAfter"}`, http.StatusBadRequest)
			return
		}
		after = t
	}
	var matched []*fakeChat
	for _, ch := range f.chats {
		filterAccountID := ch.AccountID
		if ch.SearchAccountID != "" {
			filterAccountID = ch.SearchAccountID
		}
		if accountID != "" && filterAccountID != accountID && !slices.Contains(ch.MemberAccountIDs, accountID) {
			continue
		}
		if !after.IsZero() && !ch.LastActivity.After(after) {
			continue
		}
		matched = append(matched, ch)
	}

	// Unpaginated by default: one page with everything, as most tests expect.
	// With chatPageSize set, mirror the live API's newest-activity-first order
	// and hand out an opaque cursor (here: the offset of the next page).
	window, oldestCursor, hasMore := matched, any(nil), false
	if f.chatPageSize > 0 {
		sort.SliceStable(matched, func(i, j int) bool {
			return matched[i].LastActivity.After(matched[j].LastActivity)
		})
		start, _ := strconv.Atoi(q.Get("cursor"))
		start = min(max(start, 0), len(matched))
		end := min(start+f.chatPageSize, len(matched))
		window = matched[start:end]
		if end < len(matched) {
			oldestCursor, hasMore = strconv.Itoa(end), true
		}
	}

	items := []map[string]any{}
	for _, ch := range window {
		items = append(items, f.chatJSON(ch, true))
	}
	writeJSON(f.t, w, map[string]any{
		"items": items, "hasMore": hasMore, "oldestCursor": oldestCursor, "newestCursor": nil,
	})
}

func (f *fakeBeeper) writeChat(w http.ResponseWriter, chatID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failChatGets[chatID] {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	if f.goneChatGets[chatID] {
		http.Error(w, `{"error":"chat not found"}`, http.StatusNotFound)
		return
	}
	for _, ch := range f.chats {
		if ch.ID == chatID {
			writeJSON(f.t, w, f.chatJSON(ch, false))
			return
		}
	}
	http.Error(w, `{"error":"chat not found"}`, http.StatusNotFound)
}

// chatJSON renders a chat. Listing entries truncate the participant list when
// ParticipantsTruncated is set (mirroring the API's 20-participant cap on
// search results); the detail endpoint always returns everyone.
func (f *fakeBeeper) chatJSON(ch *fakeChat, listing bool) map[string]any {
	parts := ch.Participants
	hasMore := false
	if (listing && ch.ParticipantsTruncated) || (!listing && ch.DetailTruncated) {
		limit := ch.ParticipantListingLimit
		if limit <= 0 || limit > len(parts) {
			limit = 1
		}
		parts = parts[:limit]
		hasMore = true
	}
	if parts == nil {
		parts = []map[string]any{}
	}
	participants := map[string]any{"items": parts, "hasMore": hasMore}
	if !ch.ParticipantsTotalUnknown {
		participants["total"] = len(ch.Participants)
	}
	return map[string]any{
		"merge":            ch.Merge,
		"mergedIntoChatID": ch.MergedIntoChatID,
		"id":               ch.ID,
		"accountID":        ch.AccountID,
		"network":          ch.Network,
		"title":            ch.Title,
		"type":             ch.Type,
		"participants":     participants,
		"lastActivity":     ch.LastActivity.UTC().Format(time.RFC3339Nano),
		"unreadCount":      0,
	}
}

func (f *fakeBeeper) writeMessages(w http.ResponseWriter, r *http.Request, chatID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pagesServed++
	if f.cancelAfterPages > 0 && f.pagesServed == f.cancelAfterPages && f.cancelFn != nil {
		defer f.cancelFn() // after the response is written
	}
	if f.cancelOnMessageListChatID == chatID && f.cancelFn != nil {
		defer f.cancelFn() // after the response is written
		f.cancelOnMessageListChatID = ""
	}
	var ch *fakeChat
	for _, c := range f.chats {
		if c.ID == chatID {
			ch = c
			break
		}
	}
	if ch == nil {
		http.Error(w, `{"error":"chat not found"}`, http.StatusNotFound)
		return
	}
	if f.failMessageLists[chatID] {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	if f.failMessageListsTimes[chatID] > 0 {
		f.failMessageListsTimes[chatID]--
		http.Error(w, `{"error":"timeout"}`, http.StatusRequestTimeout)
		return
	}
	q := r.URL.Query()
	cursor := q.Get("cursor")
	if failCursor, ok := f.failMessageListCursor[chatID]; ok && cursor == failCursor {
		http.Error(w, `{"error":"cursor fetch failed"}`, http.StatusBadRequest)
		return
	}
	direction := q.Get("direction")
	if cursor != "" && direction == "" {
		direction = "before"
	}

	msgs := ch.Msgs // oldest → newest
	var window []fakeMsg
	switch {
	case cursor == "":
		start := max(0, len(msgs)-f.pageSize)
		window = msgs[start:]
	case direction == "before":
		cur, _ := strconv.Atoi(cursor)
		end := sort.Search(len(msgs), func(i int) bool { return msgs[i].SortKey >= cur })
		start := max(0, end-f.pageSize)
		window = msgs[start:end]
	default: // "after"
		cur, _ := strconv.Atoi(cursor)
		start := sort.Search(len(msgs), func(i int) bool { return msgs[i].SortKey > cur })
		end := min(len(msgs), start+f.pageSize)
		window = msgs[start:end]
	}

	// Non-advancing head emulation: direction=after re-serves the head page
	// under the caller's own cursor.
	if ch.StuckHead && direction == "after" && cursor != "" {
		start := max(0, len(msgs)-f.pageSize)
		window = msgs[start:]
	}

	oldestCursor := ""
	if len(window) > 0 {
		oldestCursor = strconv.Itoa(window[0].SortKey)
	}
	// Degenerate end-of-history emulation: past the oldest message, re-serve
	// the oldest few under a synthetic decrementing cursor (live API quirk).
	if ch.TailCountdown && direction == "before" && len(window) == 0 && len(msgs) > 0 {
		window = msgs[:min(3, len(msgs))]
		cur, _ := strconv.Atoi(cursor)
		oldestCursor = strconv.Itoa(cur - 1)
	}

	items := make([]map[string]any, 0, len(window))
	// The real API returns pages newest-first.
	for _, m := range slices.Backward(window) {
		items = append(items, f.messageJSON(ch, &m))
	}
	// Like the live API, hasMore is not a reliable termination signal: it
	// stays true even on the final and even on empty pages.
	out := map[string]any{"items": items, "hasMore": true}
	if len(window) > 0 {
		out["oldestCursor"] = oldestCursor
		out["newestCursor"] = strconv.Itoa(window[len(window)-1].SortKey)
		if ch.StuckHead && direction == "after" && cursor != "" {
			out["newestCursor"] = cursor
		}
	} else {
		out["oldestCursor"] = nil
		out["newestCursor"] = nil
	}
	writeJSON(f.t, w, out)
}

func (f *fakeBeeper) writeMessage(w http.ResponseWriter, chatID, messageID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failMessageGets[messageID] {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	for _, ch := range f.chats {
		if ch.ID != chatID {
			continue
		}
		for i := range ch.Msgs {
			if ch.Msgs[i].ID == messageID {
				writeJSON(f.t, w, f.messageJSON(ch, &ch.Msgs[i]))
				return
			}
		}
	}
	http.Error(w, `{"error":"message not found"}`, http.StatusNotFound)
}

func (f *fakeBeeper) messageJSON(ch *fakeChat, m *fakeMsg) map[string]any {
	typ := m.Type
	if typ == "" {
		typ = "TEXT"
	}
	chatID := ch.ID
	if m.ChatID != "" {
		chatID = m.ChatID
	}
	out := map[string]any{
		"id":         m.ID,
		"chatID":     chatID,
		"senderID":   m.SenderID,
		"senderName": m.SenderName,
		"timestamp":  m.Timestamp.UTC().Format(time.RFC3339Nano),
		"sortKey":    strconv.Itoa(m.SortKey),
		"type":       typ,
		"isSender":   m.IsSender,
		"isDeleted":  m.IsDeleted,
	}
	if m.SendStatus != "" {
		out["sendStatus"] = map[string]string{"status": m.SendStatus}
	}
	if !m.OmitAccountID {
		accountID := ch.AccountID
		if m.AccountID != "" {
			accountID = m.AccountID
		}
		out["accountID"] = accountID
	}
	if m.Text != "" {
		out["text"] = m.Text
	}
	if m.IsHidden {
		out["isHidden"] = true
	}
	if m.EditedTimestamp != nil {
		out["editedTimestamp"] = m.EditedTimestamp.UTC().Format(time.RFC3339Nano)
	}
	if m.LinkedMessageID != "" {
		out["linkedMessageID"] = m.LinkedMessageID
	}
	if m.Mentions != nil {
		out["mentions"] = m.Mentions
	}
	if m.Reactions != nil {
		out["reactions"] = m.Reactions
	}
	if m.Attachments != nil {
		out["attachments"] = m.Attachments
	}
	return out
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	assert.NoError(t, json.NewEncoder(w).Encode(v), "encode fake response")
}

func testToken(context.Context) (string, error) { return "test-token", nil }
