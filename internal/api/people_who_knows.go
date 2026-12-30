package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	WhoKnowsDefaultLimit    = 10
	WhoKnowsMaxLimit        = 50
	WhoKnowsDefaultEvidence = 3
	WhoKnowsMaxEvidence     = 10
	WhoKnowsSearchPool      = 200

	// whoKnowsSearchScan caps how many matches one request examines to fill
	// the pool.
	whoKnowsSearchScan = 2000

	whoKnowsHalfLifeDays  = 180.0
	whoKnowsRecencyFloor  = 0.1
	whoKnowsDeclaredBoost = 0.25
	whoKnowsMaxContacts   = 5

	WhoKnowsLimitPoolFull          = "pool_full"
	WhoKnowsLimitPartialIndex      = "partial_index"
	WhoKnowsLimitDeclaredTruncated = "declared_truncated"

	whoKnowsIgnoredWords = " a an the and or of in on for to with about vs versus who knows "
)

var (
	errWhoKnowsMissingFreeText  = errors.New("topic must contain free text")
	errWhoKnowsInvalidParameter = errors.New("invalid parameter")
)

// WhoKnowsStore is the Store capability used by GET /api/v1/people/who-knows.
type WhoKnowsStore interface {
	SearchTopicMessageIDsContext(ctx context.Context, terms []string, after, before *time.Time, limit int) (ids []int64, total int64, usedFTS bool, err error)
	OwnerFamilyContext(ctx context.Context) ([]int64, error)
	TopicAuthorsContext(ctx context.Context, messageIDs, owner []int64) (map[int64]store.TopicAuthor, error)
	AskMeAboutValuesContext(ctx context.Context, owner []int64, match func(store.PersonAskMeAbout) bool) ([]store.PersonAskMeAbout, bool, error)
}

// WhoKnowsCitation is one message a person wrote about the topic.
// SenderAuthenticated is false for sources, such as email, where the From
// header is an assertion rather than a verified identity.
type WhoKnowsCitation struct {
	MessageID           int64      `json:"message_id"`
	SentAt              *time.Time `json:"sent_at,omitempty"`
	MessageType         string     `json:"message_type"`
	Subject             string     `json:"subject,omitempty"`
	SenderAuthenticated bool       `json:"sender_authenticated"`
}

// WhoKnowsEntry is a saved person (PersonID set) or an unsaved contact
// (ParticipantID set) ranked for the topic.
type WhoKnowsEntry struct {
	Rank             int                `json:"rank"`
	PersonID         int64              `json:"person_id,omitempty"`
	ParticipantID    int64              `json:"participant_id,omitempty"`
	DisplayName      string             `json:"display_name,omitempty"`
	EmailAddress     string             `json:"email_address,omitempty"`
	Score            float64            `json:"score"`
	MessageScore     float64            `json:"message_score"`
	DeclaredBoost    float64            `json:"declared_boost"`
	AuthoredMessages int                `json:"authored_messages"`
	AskMeAbout       []string           `json:"ask_me_about,omitempty"`
	Citations        []WhoKnowsCitation `json:"citations"`
}

// WhoKnowsResponse lists ranked saved people, then unsaved contacts, plus any
// limits that left the search incomplete.
type WhoKnowsResponse struct {
	Topic           string          `json:"topic"`
	Limits          []string        `json:"limits" enum:"pool_full,partial_index,declared_truncated"`
	People          []WhoKnowsEntry `json:"people"`
	UnsavedContacts []WhoKnowsEntry `json:"unsaved_contacts"`
}

type whoKnowsParams struct {
	topic    string
	terms    []string
	freeText string
	limit    int
	evidence int
	after    *time.Time
	before   *time.Time
}

type whoKnowsAuthored struct {
	conversationID int64
	citation       WhoKnowsCitation
	listMail       bool
}

type whoKnowsCandidate struct {
	personID      int64
	participantID int64
	displayName   string
	emailAddress  string
	messages      []whoKnowsAuthored
	askMeAbout    []string
	oneWay        bool
}

func (c whoKnowsCandidate) id() int64 { return cmp.Or(c.personID, c.participantID) }

func registerWhoKnowsRoutes(api huma.API) {
	op := rawAPIV1Operation("findPeopleWhoKnow", http.MethodGet, "/people/who-knows",
		"Find people who wrote about a topic")
	op.Description = "Ranks saved people, then unsaved contacts, by how many recent full-text matching messages they wrote " +
		"plus matching declared ask_me_about topics. Each entry cites its messages. limits lists each way the search came up " +
		"short: pool_full when more messages matched beyond the search pool, partial_index when full-text search was unavailable " +
		"and fell back to subjects and snippets, and declared_truncated when declared topics were searched only in part. " +
		"A message's From address is not a verified identity unless its citation has sender_authenticated."
	op.Parameters = []*huma.Param{
		apiwire.QueryStringParam("topic", "Plain words; search operators are refused", true),
		apiwire.QueryIntegerParam("limit", "Saved people to return, 1-50; default 10"),
		apiwire.QueryIntegerParam("evidence", "Citations per person, 1-10; default 3"),
		apiwire.QueryStringParam("after", "Messages at or after this time (RFC3339 or YYYY-MM-DD)", false),
		apiwire.QueryStringParam("before", "Messages before this time (RFC3339 or YYYY-MM-DD)", false),
	}
	op.Responses = apiwire.JSONResponsesFor[WhoKnowsResponse](api)
	apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleWhoKnows))
}

func parseWhoKnowsParams(r *http.Request) (whoKnowsParams, error) {
	p := whoKnowsParams{
		topic:    strings.TrimSpace(r.URL.Query().Get("topic")),
		limit:    WhoKnowsDefaultLimit,
		evidence: WhoKnowsDefaultEvidence,
	}
	for _, field := range []struct {
		name   string
		target *int
	}{{"limit", &p.limit}, {"evidence", &p.evidence}} {
		value, ok, err := apiwire.QueryInt(r, field.name)
		if err != nil {
			return p, err
		}
		if ok {
			*field.target = value
		}
	}
	for _, field := range []struct {
		name   string
		target **time.Time
	}{{"after", &p.after}, {"before", &p.before}} {
		value, ok, err := apiwire.QueryDate(r, field.name)
		if err != nil {
			return p, err
		}
		if ok {
			*field.target = &value
		}
	}
	parsed := search.Parse(p.topic)
	if parsed.HasOperators() || parsed.Err() != nil || len(parsed.UnsupportedOperators) > 0 || len(parsed.Exclude.TextTerms) > 0 {
		return p, fmt.Errorf("%w: topic must be plain words, without search operators", errWhoKnowsInvalidParameter)
	}
	p.terms = parsed.TextTerms
	p.freeText = strings.Join(p.terms, " ")
	if strings.TrimSpace(p.freeText) == "" {
		return p, errWhoKnowsMissingFreeText
	}
	if p.limit < 1 || p.limit > WhoKnowsMaxLimit {
		return p, fmt.Errorf("%w: limit must be between 1 and %d", errWhoKnowsInvalidParameter, WhoKnowsMaxLimit)
	}
	if p.evidence < 1 || p.evidence > WhoKnowsMaxEvidence {
		return p, fmt.Errorf("%w: evidence must be between 1 and %d", errWhoKnowsInvalidParameter, WhoKnowsMaxEvidence)
	}
	if p.after != nil && p.before != nil && !p.after.Before(*p.before) {
		return p, fmt.Errorf("%w: after must precede before", errWhoKnowsInvalidParameter)
	}
	return p, nil
}

func (s *Server) handleWhoKnows(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	params, err := parseWhoKnowsParams(r)
	if err != nil {
		switch {
		case errors.Is(err, errWhoKnowsMissingFreeText):
			apiwire.WriteError(w, http.StatusBadRequest, "missing_free_text", err.Error())
		case errors.Is(err, errWhoKnowsInvalidParameter):
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
		default:
			apiwire.RejectBadParam(w, err)
		}
		return
	}
	reader, ok := s.store.(WhoKnowsStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "who_knows_unavailable", "Who-knows is unavailable")
		return
	}
	ctx := r.Context()
	owner, err := reader.OwnerFamilyContext(ctx)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("who-knows owner lookup failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "who_knows_failed", "Failed to look up topic authors")
		return
	}
	ids, total, usedFTS, err := reader.SearchTopicMessageIDsContext(ctx, params.terms, params.after, params.before, whoKnowsSearchScan)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("who-knows search failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "who_knows_failed", "Failed to search topic messages")
		return
	}
	ids, authors, err := whoKnowsPool(ctx, reader, ids, owner, WhoKnowsSearchPool)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("who-knows author lookup failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "who_knows_failed", "Failed to resolve topic authors")
		return
	}
	candidates := buildWhoKnowsCandidates(ids, authors)
	authored := map[int64]bool{}
	for _, c := range candidates {
		if c.personID != 0 {
			authored[c.personID] = true
		}
	}
	declared, truncated, err := reader.AskMeAboutValuesContext(ctx, owner, func(v store.PersonAskMeAbout) bool {
		if authored[v.PersonID] {
			return whoKnowsMatches(params.freeText, v.Value)
		}
		return whoKnowsCovers(v.Value, params.freeText)
	})
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("who-knows declared lookup failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "who_knows_failed", "Failed to read declared topics")
		return
	}
	candidates = mergeWhoKnowsDeclared(candidates, declared, params.freeText)

	now := s.clockNow().UTC()
	if params.before != nil && params.before.Before(now) {
		now = params.before.UTC()
	}
	people, contacts := rankWhoKnows(candidates, params.limit, params.evidence, now)
	limits := []string{}
	if total > int64(len(ids)) {
		limits = append(limits, WhoKnowsLimitPoolFull)
	}
	if !usedFTS {
		limits = append(limits, WhoKnowsLimitPartialIndex)
	}
	if truncated {
		limits = append(limits, WhoKnowsLimitDeclaredTruncated)
	}
	apiwire.WriteJSON(w, http.StatusOK, WhoKnowsResponse{
		Topic:           params.topic,
		Limits:          limits,
		People:          people,
		UnsavedContacts: contacts,
	})
}

// whoKnowsPool keeps the matches, best first, up to the one that fills the pool
// with messages contacts wrote. Notifications and your own messages do not use
// up the pool, and mail that ranking counts once per contact uses one place.
func whoKnowsPool(
	ctx context.Context, reader WhoKnowsStore, ids, owner []int64, pool int,
) ([]int64, map[int64]store.TopicAuthor, error) {
	authors := make(map[int64]store.TopicAuthor, len(ids))
	counted := 0
	countedOnce := map[int64]bool{}
	for start := 0; start < len(ids); start += pool {
		batch := ids[start:min(start+pool, len(ids))]
		found, err := reader.TopicAuthorsContext(ctx, batch, owner)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(authors, found)
		for i, id := range batch {
			a := found[id]
			if !a.Counts {
				continue
			}
			if whoKnowsCountsOnce(a.ListMail, a.Contact.OneWay, a.MessageType) {
				if countedOnce[a.Contact.Key] {
					continue
				}
				countedOnce[a.Contact.Key] = true
			}
			if counted++; counted == pool {
				return ids[:start+i+1], authors, nil
			}
		}
	}
	return ids, authors, nil
}

// whoKnowsCountsOnce reports whether ranking counts a contact's messages of
// this kind once in total: mailing-list mail, and email from someone you have
// never written to.
func whoKnowsCountsOnce(listMail, oneWay bool, messageType string) bool {
	return listMail || oneWay && store.IsEmailMessageType(messageType)
}

func buildWhoKnowsCandidates(ids []int64, authors map[int64]store.TopicAuthor) []whoKnowsCandidate {
	byKey := map[int64]int{}
	var out []whoKnowsCandidate
	for _, id := range ids {
		a, ok := authors[id]
		if !ok || !a.Counts {
			continue
		}
		contact := a.Contact
		idx, exists := byKey[contact.Key]
		if !exists {
			c := whoKnowsCandidate{personID: contact.PersonID, displayName: contact.Name, oneWay: contact.OneWay}
			if contact.PersonID == 0 {
				c.participantID, c.emailAddress = contact.Key, contact.Email
			}
			out = append(out, c)
			idx = len(out) - 1
			byKey[contact.Key] = idx
		}
		out[idx].messages = append(out[idx].messages, whoKnowsAuthored{
			conversationID: a.ConversationID,
			listMail:       a.ListMail,
			citation: WhoKnowsCitation{
				MessageID:           a.MessageID,
				SentAt:              a.SentAt,
				MessageType:         a.MessageType,
				Subject:             a.Subject,
				SenderAuthenticated: a.SenderAuthenticated,
			},
		})
	}
	return out
}

func mergeWhoKnowsDeclared(candidates []whoKnowsCandidate, values []store.PersonAskMeAbout, freeText string) []whoKnowsCandidate {
	index := map[int64]int{}
	authored := map[int64]bool{}
	for i, c := range candidates {
		if c.personID != 0 {
			index[c.personID] = i
			authored[c.personID] = true
		}
	}
	for _, v := range values {
		if authored[v.PersonID] && !whoKnowsMatches(freeText, v.Value) || !authored[v.PersonID] && !whoKnowsCovers(v.Value, freeText) {
			continue
		}
		i, ok := index[v.PersonID]
		if !ok {
			candidates = append(candidates, whoKnowsCandidate{personID: v.PersonID, displayName: v.PersonName})
			i = len(candidates) - 1
			index[v.PersonID] = i
		}
		candidates[i].askMeAbout = append(candidates[i].askMeAbout, v.Value)
	}
	return candidates
}

func whoKnowsTokens(s string) map[string]bool {
	runes := []rune(cases.Fold().String(norm.NFC.String(s)))
	isWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }
	out := map[string]bool{}
	for i := 0; i < len(runes); {
		if !isWord(runes[i]) {
			i++
			continue
		}
		start := i
		for i < len(runes) && (isWord(runes[i]) || unicode.IsMark(runes[i])) {
			i++
		}
		for i < len(runes) && (runes[i] == '+' || runes[i] == '#') {
			i++
		}
		if word := string(runes[start:i]); !strings.Contains(whoKnowsIgnoredWords, " "+word+" ") {
			out[word] = true
		}
	}
	return out
}

func whoKnowsSubset(x, y map[string]bool) bool {
	for k := range x {
		if !y[k] {
			return false
		}
	}
	return true
}

func whoKnowsMatches(topic, value string) bool {
	a, b := whoKnowsTokens(topic), whoKnowsTokens(value)
	return len(a) > 0 && len(b) > 0 && (whoKnowsSubset(a, b) || whoKnowsSubset(b, a))
}

func whoKnowsCovers(value, topic string) bool {
	t := whoKnowsTokens(topic)
	return len(t) > 0 && whoKnowsSubset(t, whoKnowsTokens(value))
}

func whoKnowsRecency(sentAt *time.Time, now time.Time) float64 {
	if sentAt == nil {
		return whoKnowsRecencyFloor
	}
	days := math.Max(0, now.Sub(*sentAt).Hours()/24)
	return math.Max(whoKnowsRecencyFloor, math.Exp2(-days/whoKnowsHalfLifeDays))
}

func rankWhoKnows(candidates []whoKnowsCandidate, limit, evidence int, now time.Time) (people, contacts []WhoKnowsEntry) {
	type weighted struct {
		whoKnowsAuthored

		weight float64
	}
	type ranked struct {
		whoKnowsCandidate

		messageScore float64
		boost        float64
		score        float64
		citations    []WhoKnowsCitation
	}
	var all []ranked
	for _, c := range candidates {
		msgs := make([]weighted, len(c.messages))
		for i, m := range c.messages {
			msgs[i] = weighted{m, whoKnowsRecency(m.citation.SentAt, now)}
		}
		slices.SortFunc(msgs, func(a, b weighted) int {
			return cmp.Compare(a.citation.MessageID, b.citation.MessageID)
		})
		r := ranked{whoKnowsCandidate: c}
		if len(msgs) > 0 {
			var total, bounded float64
			best := make(map[int64]float64)
			for _, m := range msgs {
				if whoKnowsCountsOnce(m.listMail, c.oneWay, m.citation.MessageType) {
					bounded = max(bounded, m.weight)
				} else {
					total += m.weight * 0.1
					best[m.conversationID] = max(best[m.conversationID], m.weight)
				}
			}
			for _, m := range msgs {
				if v := best[m.conversationID]; v > 0 {
					total += v * 0.9
					delete(best, m.conversationID)
				}
			}
			r.messageScore = math.Log1p(total + bounded)
		}
		if len(c.askMeAbout) > 0 {
			r.boost = whoKnowsDeclaredBoost
		}
		r.score = r.messageScore + r.boost
		if r.score == 0 {
			continue
		}
		slices.SortFunc(msgs, func(a, b weighted) int {
			return cmp.Or(cmp.Compare(b.weight, a.weight), cmp.Compare(a.citation.MessageID, b.citation.MessageID))
		})
		r.citations = make([]WhoKnowsCitation, 0, min(evidence, len(msgs)))
		for _, m := range msgs[:min(evidence, len(msgs))] {
			r.citations = append(r.citations, m.citation)
		}
		all = append(all, r)
	}
	slices.SortFunc(all, func(a, b ranked) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(len(b.messages), len(a.messages)),
			cmp.Compare(a.id(), b.id()),
		)
	})
	people, contacts = []WhoKnowsEntry{}, []WhoKnowsEntry{}
	for _, r := range all {
		entry := WhoKnowsEntry{
			PersonID: r.personID, ParticipantID: r.participantID,
			DisplayName: r.displayName, EmailAddress: r.emailAddress,
			Score: r.score, MessageScore: r.messageScore, DeclaredBoost: r.boost,
			AuthoredMessages: len(r.messages), AskMeAbout: r.askMeAbout, Citations: r.citations,
		}
		if r.personID != 0 && len(people) < limit {
			entry.Rank = len(people) + 1
			people = append(people, entry)
		} else if r.personID == 0 && len(contacts) < whoKnowsMaxContacts {
			entry.Rank = len(contacts) + 1
			contacts = append(contacts, entry)
		}
	}
	return people, contacts
}
