// Package beepertest serves the Beeper Desktop API for importer and media tests.
package beepertest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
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

	"go.kenn.io/msgvault/internal/beeper/wire"
)

// Message is one message held by the fake Beeper server. Messages live in a
// per-chat slice ordered oldest→newest; SortKey doubles as the cursor value.
type Message struct {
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

type Chat struct {
	Merge            *wire.ChatMerge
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
	Msgs          []Message // oldest → newest
}

// Server simulates the Beeper Desktop API surface the importer uses,
// with sortKey-cursor pagination semantics matching the real API.
type Server struct {
	t        *testing.T
	PageSize int
	// ChatPageSize paginates GET /v1/chats/search (0 = one page with
	// everything, which is what most tests want). When set, chats are served
	// newest-activity-first like the live API.
	ChatPageSize int

	Mu sync.Mutex
	// accounts is what GET /v1/accounts reports. Beeper omits its native
	// platform-sdk accounts here even though their chats are served normally,
	// so tests can register a chat without registering its account.
	Accounts []map[string]any
	// failAccounts makes GET /v1/accounts answer 401, the way a stale token
	// is rejected.
	failAccounts bool
	// failChatSearch makes GET /v1/chats/search answer 400.
	failChatSearch bool
	// FailChatGets makes GET /v1/chats/{id} answer 400 for the listed chats.
	// GoneChatGets makes the same request answer 404 while the chat's messages
	// stay readable, as when Beeper drops a chat from its index.
	GoneChatGets map[string]bool
	FailChatGets map[string]bool
	Chats        []*Chat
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
	// FailMessageListCursor fails message-list fetches for chatID when the
	// requested cursor equals the stored value.
	FailMessageListCursor map[string]string
	// CancelAfterPages invokes cancelFn once after that many message-list
	// pages have been fully served (0 = disabled), emulating a mid-walk
	// interrupt between pages.
	CancelAfterPages int
	CancelFn         func()
	PagesServed      int
	// cancelOnMessageListChatID invokes cancelFn once after serving a
	// message-list response for the named chat.
	cancelOnMessageListChatID string
	BlockMessageListChatID    string
	MessageListStarted        chan struct{}
	BlockChatGetID            string
	chatGetStarted            chan struct{}
	Reqs                      []string // "PATH?QUERY" per request, in order
}

func New(t *testing.T) *Server {
	t.Helper()
	return &Server{t: t, PageSize: 20, assets: map[string][]byte{}, failMessageGets: map[string]bool{},
		failMessageLists: map[string]bool{}, failMessageListsTimes: map[string]int{}, FailMessageListCursor: map[string]string{}, FailChatGets: map[string]bool{}}
}

// SetMessageListFailure toggles a 400 response for message-list fetches of a chat.
func (f *Server) SetMessageListFailure(chatID string, fail bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.failMessageLists[chatID] = fail
}

// FailMessageListTimes makes the next n message-list fetches of a chat fail.
func (f *Server) FailMessageListTimes(chatID string, n int) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.failMessageListsTimes[chatID] = n
}

// SetMessageGetFailure toggles a 400 response for single-message fetches of id.
func (f *Server) SetMessageGetFailure(id string, fail bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.failMessageGets[id] = fail
}

type fakeAssetError struct {
	status int
	body   string
}

// SetAssetError makes /v1/assets/serve fail for url with status and body.
func (f *Server) SetAssetError(url string, status int, body string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.assetErrors == nil {
		f.assetErrors = map[string]fakeAssetError{}
	}
	f.assetErrors[url] = fakeAssetError{status: status, body: body}
}

// SetAsset makes an asset URL downloadable via /v1/assets/serve, replacing
// any failure set by setAssetError.
func (f *Server) SetAsset(url string, data []byte) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.assets[url] = data
	delete(f.assetErrors, url)
}

// AddAccount makes an account visible to GET /v1/accounts.
func (f *Server) AddAccount(acct map[string]any) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Accounts = append(f.Accounts, acct)
}

// SetAccountsFailure toggles a 401 response for the accounts endpoint.
func (f *Server) SetAccountsFailure(fail bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.failAccounts = fail
}

// SetChatSearchFailure toggles a 400 response for chat searches.
func (f *Server) SetChatSearchFailure(fail bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.failChatSearch = fail
}

// SetChatGetFailure toggles a 400 response for chat-detail fetches of a chat.
func (f *Server) SetChatGetFailure(chatID string, fail bool) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.FailChatGets[chatID] = fail
}

func (f *Server) AddChat(ch *Chat) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Chats = append(f.Chats, ch)
}

func (f *Server) Chat(id string) *Chat {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, ch := range f.Chats {
		if ch.ID == id {
			return ch
		}
	}
	return nil
}

// AppendMsg adds a message to a chat and advances its LastActivity.
func (f *Server) AppendMsg(chatID string, m Message) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, ch := range f.Chats {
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

// PrependMsgs adds messages behind a chat's existing oldest message, as Beeper
// Desktop does when it finishes backfilling a network's older history. The
// chat's lastActivity deliberately does not move: that is what makes the new
// history invisible to activity-filtered enumeration and head reconciliation.
func (f *Server) PrependMsgs(chatID string, msgs ...Message) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, ch := range f.Chats {
		if ch.ID == chatID {
			ch.Msgs = append(append([]Message{}, msgs...), ch.Msgs...)
			return
		}
	}
	require.Failf(f.t, "prependMsgs failed", "unknown chat %s", chatID)
}

// Requests returns the request log ("PATH?QUERY" entries).
func (f *Server) Requests() []string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]string(nil), f.Reqs...)
}

func (f *Server) ResetRequests() {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.Reqs = nil
}

func (f *Server) CancelMessageListFor(chatID string, cancelFn func()) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.cancelOnMessageListChatID = chatID
	f.CancelFn = cancelFn
}

func (f *Server) BlockChatGetFor(chatID string) <-chan struct{} {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.BlockChatGetID = chatID
	f.chatGetStarted = make(chan struct{})
	return f.chatGetStarted
}

func (f *Server) HTTPServer() *httptest.Server {
	return httptest.NewServer(f.Handler())
}

func (f *Server) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.Mu.Lock()
		entry := r.URL.Path
		if r.URL.RawQuery != "" {
			entry += "?" + r.URL.RawQuery
		}
		f.Reqs = append(f.Reqs, entry)
		f.Mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasPrefix(path, "/v1/accounts/"):
			f.Mu.Lock()
			defer f.Mu.Unlock()
			if f.failAccounts {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
			for _, acct := range f.Accounts {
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
				f.Mu.Lock()
				blocked := f.BlockChatGetID == parts[0]
				started := f.chatGetStarted
				if blocked {
					f.BlockChatGetID = ""
				}
				f.Mu.Unlock()
				if blocked {
					close(started)
					<-r.Context().Done()
					return
				}
				f.writeChat(w, parts[0])
			case len(parts) == 2 && parts[1] == "messages":
				f.Mu.Lock()
				blocked := f.BlockMessageListChatID == parts[0]
				started := f.MessageListStarted
				if blocked {
					f.BlockMessageListChatID = ""
				}
				f.Mu.Unlock()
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

func (f *Server) writeAsset(w http.ResponseWriter, r *http.Request) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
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

func (f *Server) writeAccounts(w http.ResponseWriter) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.failAccounts {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	accounts := f.Accounts
	if accounts == nil {
		accounts = []map[string]any{}
	}
	writeJSON(f.t, w, accounts)
}

func (f *Server) writeChatSearch(w http.ResponseWriter, r *http.Request) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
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
	var matched []*Chat
	for _, ch := range f.Chats {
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
	if f.ChatPageSize > 0 {
		sort.SliceStable(matched, func(i, j int) bool {
			return matched[i].LastActivity.After(matched[j].LastActivity)
		})
		start, _ := strconv.Atoi(q.Get("cursor"))
		start = min(max(start, 0), len(matched))
		end := min(start+f.ChatPageSize, len(matched))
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

func (f *Server) writeChat(w http.ResponseWriter, chatID string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.FailChatGets[chatID] {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	if f.GoneChatGets[chatID] {
		http.Error(w, `{"error":"chat not found"}`, http.StatusNotFound)
		return
	}
	for _, ch := range f.Chats {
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
func (f *Server) chatJSON(ch *Chat, listing bool) map[string]any {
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

func (f *Server) writeMessages(w http.ResponseWriter, r *http.Request, chatID string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	f.PagesServed++
	if f.CancelAfterPages > 0 && f.PagesServed == f.CancelAfterPages && f.CancelFn != nil {
		defer f.CancelFn() // after the response is written
	}
	if f.cancelOnMessageListChatID == chatID && f.CancelFn != nil {
		defer f.CancelFn() // after the response is written
		f.cancelOnMessageListChatID = ""
	}
	var ch *Chat
	for _, c := range f.Chats {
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
	if failCursor, ok := f.FailMessageListCursor[chatID]; ok && cursor == failCursor {
		http.Error(w, `{"error":"cursor fetch failed"}`, http.StatusBadRequest)
		return
	}
	direction := q.Get("direction")
	if cursor != "" && direction == "" {
		direction = "before"
	}

	msgs := ch.Msgs // oldest → newest
	var window []Message
	switch {
	case cursor == "":
		start := max(0, len(msgs)-f.PageSize)
		window = msgs[start:]
	case direction == "before":
		cur, _ := strconv.Atoi(cursor)
		end := sort.Search(len(msgs), func(i int) bool { return msgs[i].SortKey >= cur })
		start := max(0, end-f.PageSize)
		window = msgs[start:end]
	default: // "after"
		cur, _ := strconv.Atoi(cursor)
		start := sort.Search(len(msgs), func(i int) bool { return msgs[i].SortKey > cur })
		end := min(len(msgs), start+f.PageSize)
		window = msgs[start:end]
	}

	// Non-advancing head emulation: direction=after re-serves the head page
	// under the caller's own cursor.
	if ch.StuckHead && direction == "after" && cursor != "" {
		start := max(0, len(msgs)-f.PageSize)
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

func (f *Server) writeMessage(w http.ResponseWriter, chatID, messageID string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.failMessageGets[messageID] {
		http.Error(w, `{"error":"transient"}`, http.StatusBadRequest)
		return
	}
	for _, ch := range f.Chats {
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

func (f *Server) messageJSON(ch *Chat, m *Message) map[string]any {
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
	// Keep the Desktop fixture's sorted keys, null collections and trailing newline.
	enc := jsontext.NewEncoder(w, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true))
	assert.NoError(t, json.MarshalEncode(enc, v, json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true)), "encode fake response")
}

func Token(context.Context) (string, error) { return "test-token", nil }

// HandlerTransport serves requests in process, so a synctest bubble sees a
// blocked provider request as durably blocked and advances its fake clock.
type HandlerTransport http.HandlerFunc

func (h HandlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

// ExpiredAssetBody is the error body Beeper returns when the network has
// deleted the media from its servers.
const ExpiredAssetBody = `{"message":"Failed to download asset: Transfer failed for localmxc://local-whatsapp/example: downloadFileWithParams failed: Media is no longer available on WhatsApp"}`
