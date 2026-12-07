package signalexport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func recipientPeer(r recipient) peer {
	n := 0
	if r.Self != nil {
		n++
	}
	if r.Contact != nil {
		n++
	}
	if r.Group != nil {
		n++
	}
	if n != 1 {
		return peer{}
	}
	if r.Self != nil {
		return peer{key: "self", kind: "direct_chat"}
	}
	if c := r.Contact; c != nil {
		name := strings.TrimSpace(c.Given + " " + c.Family)
		if name == "" {
			name = strings.TrimSpace(c.SystemGiven + " " + c.SystemFamily)
		}
		p := peer{name: name, kind: "direct_chat"}
		if c.E164 != "" && c.E164 != "0" {
			p.phone = "+" + string(c.E164)
		}
		if p.name == "" {
			p.name = p.phone
		}
		if len(c.ACI) == 16 {
			p.key = "aci:" + hex.EncodeToString(c.ACI)
		} else if p.phone == "" {
			return peer{}
		}
		return p
	}
	if g := r.Group; g != nil && len(g.MasterKey) == 32 {
		h := sha256.Sum256(g.MasterKey)
		return peer{key: "group:" + hex.EncodeToString(h[:]), name: g.Snapshot.Title.Title, kind: "group_chat"}
	}
	return peer{}
}
func accountScope(account string) string {
	h := sha256.Sum256([]byte(account))
	return hex.EncodeToString(h[:])
}
func scopedKey(scope, key string) string { return "v1:" + scope + ":" + key }
func messageKey(conversation, author string, date, received decimal, ordinal int) string {
	// A JSON array avoids delimiter ambiguity and versions the identity format.
	b, _ := json.Marshal([]string{"v" + strconv.Itoa(formatVersion), conversation, author, string(date), string(received), strconv.Itoa(ordinal)})
	return string(b)
}

// slotCounter holds one small entry per distinct conversation, author, and time tuple.
type slotCounter struct {
	tuples map[[sha256.Size]byte]slotState
}

type slotState struct {
	count, next int
	ambiguous   bool
}

func newSlotCounter() *slotCounter {
	return &slotCounter{tuples: map[[sha256.Size]byte]slotState{}}
}

func (c *slotCounter) count(tuple [sha256.Size]byte) {
	state := c.tuples[tuple]
	state.count++
	c.tuples[tuple] = state
}

func slotTuple(conversation, author string, date, received decimal) [sha256.Size]byte {
	return sha256.Sum256([]byte(messageKey(conversation, author, date, received, 0)))
}

func (c *slotCounter) slot(ctx context.Context, st *store.Store, sourceID int64, conversation, author string, date, received decimal, current *standardMessage) (string, int64, bool, error) {
	tuple := slotTuple(conversation, author, date, received)
	state := c.tuples[tuple]
	n := state.next
	state.next++
	c.tuples[tuple] = state
	key := messageKey(conversation, author, date, received, n)
	next := messageKey(conversation, author, date, received, n+1)
	ids, err := st.MessageExistsBatchContext(ctx, sourceID, []string{key, next})
	if err != nil {
		return "", 0, false, err
	}
	if state.ambiguous {
		return key, ids[key], true, nil
	}
	if state.count < 2 && n == 0 && ids[next] == 0 {
		return key, ids[key], false, nil
	}
	ambiguous, err := ambiguousText(ctx, st, ids[key], current)
	if err != nil {
		return "", 0, false, err
	}
	if ambiguous {
		state.ambiguous = true
		c.tuples[tuple] = state
	}
	return key, ids[key], ambiguous, nil
}
func ambiguousText(ctx context.Context, st *store.Store, id int64, current *standardMessage) (bool, error) {
	if id == 0 {
		return false, nil
	}
	saved, err := st.GetMessageRawContext(ctx, id)
	if err != nil {
		return false, err
	}
	var old chatItem
	if err := json.Unmarshal(saved, &old); err != nil {
		return false, err
	}
	text := func(m *standardMessage) string {
		if m != nil && m.Text != nil {
			return m.Text.Body
		}
		return ""
	}
	return text(old.Standard) != text(current), nil
}
func originalReceived(m *chatItem) decimal {
	// An edit keeps the first revision's receive time, like its send time.
	if len(m.Revisions) > 0 {
		m = &m.Revisions[0]
	}
	info := m.Incoming
	if info == nil {
		info = m.Outgoing
	}
	if info == nil || info.DateReceived == nil {
		return ""
	}
	return *info.DateReceived
}
func sentTime(d decimal) (time.Time, bool) {
	n, err := strconv.ParseInt(string(d), 10, 64)
	if err != nil || n <= 0 || n > 253402300799999 {
		return time.Time{}, false
	}
	return time.UnixMilli(n).UTC(), true
}
func originalDate(m *chatItem) (decimal, bool) {
	// Revisions must describe this same message, oldest first; nested chains
	// are not native history and cannot define an unambiguous identity.
	date := decimal(m.DateSent)
	top, ok := sentTime(date)
	if !ok {
		return "", false
	}
	var previous time.Time
	for i := range m.Revisions {
		rev := &m.Revisions[i]
		at, ok := sentTime(decimal(rev.DateSent))
		if !ok || rev.ChatID != m.ChatID || rev.AuthorID != m.AuthorID || len(rev.Revisions) > 0 || (!previous.IsZero() && !at.After(previous)) || at.After(top) {
			return "", false
		}
		if i == 0 {
			date = decimal(rev.DateSent)
		}
		previous = at
	}
	return date, true
}

// observeNumber records that an export backed up at at lists an account with
// phone. numbers holds the backup times of the exports that listed the
// account, by the number each listed; at equal backup times the later import
// wins.
func observeNumber(numbers map[string][]int64, phone string, at int64) map[string][]int64 {
	if numbers == nil {
		numbers = map[string][]int64{}
	}
	for other, times := range numbers {
		if i, found := slices.BinarySearch(times, at); found && other != phone {
			if numbers[other] = slices.Delete(times, i, i+1); len(numbers[other]) == 0 {
				delete(numbers, other)
			}
		}
	}
	if i, found := slices.BinarySearch(numbers[phone], at); !found {
		numbers[phone] = slices.Insert(numbers[phone], i, at)
	}
	return numbers
}

// numberAt is the number an account held when an export backed up at at was
// made: the one the latest export by then listed, since a change counts from
// the first export showing it, or the earliest known number before any.
func numberAt(numbers map[string][]int64, at int64) string {
	latest, latestAt := "", int64(math.MinInt64)
	earliest, earliestAt := "", int64(math.MaxInt64)
	for phone, times := range numbers {
		// Ties cannot occur: each backup time lists one number.
		if i, _ := slices.BinarySearch(times, at+1); i > 0 && times[i-1] > latestAt {
			latest, latestAt = phone, times[i-1]
		}
		if times[0] < earliestAt {
			earliest, earliestAt = phone, times[0]
		}
	}
	if latest != "" {
		return latest
	}
	return earliest
}

// filing is the identity an export backed up at At gave a phone-only number.
type filing struct {
	At  int64  `json:"backup_ms"`
	Key string `json:"key"`
}

// phoneBook is what an import saves about numbers for the next one.
type phoneBook struct {
	// Keys binds each number to the first identity its phone-only contact
	// filed under: the account that listed it, or the number itself.
	Keys map[string]string `json:"signal_export_phone_keys,omitempty"`
	// History holds, for each account, the backup times of the exports that
	// listed it, by number. Every date is kept, so an export imported out of
	// order can fall between any two others.
	History map[string]map[string][]int64 `json:"signal_export_account_numbers,omitempty"`
	// Filed holds each number's identity per export backup time, so replaying
	// an export finds its archived messages after later imports reveal an
	// earlier number change.
	Filed map[string][]filing `json:"signal_export_phone_filings,omitempty"`
}

func (b phoneBook) equal(o phoneBook) bool {
	return maps.Equal(b.Keys, o.Keys) &&
		maps.EqualFunc(b.History, o.History, func(x, y map[string][]int64) bool { return maps.EqualFunc(x, y, slices.Equal[[]int64]) }) &&
		maps.EqualFunc(b.Filed, o.Filed, slices.Equal[[]filing])
}

func (b phoneBook) clone() phoneBook {
	c := phoneBook{Keys: maps.Clone(b.Keys), History: map[string]map[string][]int64{}, Filed: map[string][]filing{}}
	if c.Keys == nil {
		c.Keys = map[string]string{}
	}
	for account, numbers := range b.History {
		c.History[account] = map[string][]int64{}
		for phone, times := range numbers {
			c.History[account][phone] = slices.Clone(times)
		}
	}
	for phone, filed := range b.Filed {
		c.Filed[phone] = slices.Clone(filed)
	}
	return c
}

// backupMillis reads an export's backup time; an export without one counts
// as older than any dated export.
func backupMillis(d decimal) int64 {
	at, ok := sentTime(d)
	if !ok {
		return 0
	}
	return at.UnixMilli()
}

// phoneKeys picks the identity each phone-only contact files under, by its
// number, and returns the number bindings to save with it. A number keeps the
// first identity the archive recorded for it, so a contact whose account ID is
// missing from a later export stays in its earlier conversations. A number is
// never moved to a different contact: when an account in this export lists the
// number and the archive had not already bound it to that account, the
// phone-only contact is left unresolved and skipped; when the export was made
// while the bound account held another number, the number's phone-only contact
// gets an identity of its own. Each account's dated number history decides
// that, so exports imported out of order agree on when the number changed, and
// a replayed export reuses the identities it filed under before.
func phoneKeys(peers map[decimal]peer, saved phoneBook, at int64) (resolved map[string]string, book phoneBook) {
	holders := map[string][]string{}
	book = saved.clone()
	for _, p := range peers {
		if strings.HasPrefix(p.key, "aci:") && p.phone != "" {
			if !slices.Contains(holders[p.phone], p.key) {
				holders[p.phone] = append(holders[p.phone], p.key)
			}
			book.History[p.key] = observeNumber(book.History[p.key], p.phone, at)
		}
	}
	resolved = map[string]string{}
	for _, p := range peers {
		if p.key != "" || p.phone == "" {
			continue
		}
		if i := slices.IndexFunc(book.Filed[p.phone], func(f filing) bool { return f.At == at }); i >= 0 {
			resolved[p.phone] = book.Filed[p.phone][i].Key
			continue
		}
		bound, ok := book.Keys[p.phone]
		if numbers, account := book.History[bound]; account && numberAt(numbers, at) != p.phone {
			bound = "tel:" + p.phone
		}
		switch accounts := holders[p.phone]; {
		case len(accounts) > 0:
			if !ok || len(accounts) != 1 || accounts[0] != bound {
				continue
			}
		case !ok:
			bound = "tel:" + p.phone
			book.Keys[p.phone] = bound
		}
		resolved[p.phone] = bound
		book.Filed[p.phone] = append(book.Filed[p.phone], filing{At: at, Key: bound})
	}
	// A number an account lists for the first time is bound to it, so a later
	// export that lacks the account ID still finds its conversations.
	for phone, accounts := range holders {
		if _, bound := book.Keys[phone]; !bound && len(accounts) == 1 {
			book.Keys[phone] = accounts[0]
		}
	}
	return resolved, book
}

// applyPhoneKeys gives each phone-only contact its resolved identity.
func applyPhoneKeys(peers map[decimal]peer, resolved map[string]string) {
	for id, p := range peers {
		if key, ok := resolved[p.phone]; ok && p.key == "" && p.phone != "" {
			p.key = key
			peers[id] = p
		}
	}
}
