package personcard

import (
	"cmp"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	contentTrustSourceControlled = "source_controlled"
	maxSafeJSONInt               = 9007199254740991
)

var (
	digitsRe    = regexp.MustCompile(`^[0-9]+$`)
	qualifiedRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}(?:/[A-Za-z0-9][A-Za-z0-9_.-]{0,63}){0,7}#[A-Za-z0-9]{1,64}$`)
)

var gapLabels = map[string]string{
	"not_tracked":                    "person is not tracked",
	"not_a_saved_profile":            "observed participant only, not a saved person profile",
	"not_in_archive":                 "reference not found in archive",
	"contact_state_unavailable":      "contact state unavailable",
	"contact_state_none":             "no contact history",
	"open_loops_unavailable":         "open loops unavailable",
	"open_loops_unparseable_skipped": "some archived messages could not be parsed; a reply in one may have answered a listed open loop",
	"actions_unavailable":            "meeting action items unavailable",
	"actions_incomplete":             "some meeting action item projections were partial, unsupported, or unavailable",
	"agenda_unavailable":             "Kata agenda unavailable",
	"facts_unavailable":              "recent fact changes unavailable",
	"facts_truncated":                "recent fact history scan reached limit",
	"meetings_unavailable":           "meeting history unavailable",
	"no_recent_meetings":             "no meetings in the last 365 days",
	"brief_unavailable":              "person brief unavailable",
	"brief_unsupported":              "person brief omitted because cited evidence was invalidated",
	"no_brief":                       "no generated brief",
}

// ParseRef parses a numeric person ID, person:<id>, participant:<id>, or email:<address>.
func ParseRef(ref string) (kind string, id int64, email string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", 0, "", ErrInvalidRef
	}
	if value, ok := strings.CutPrefix(ref, "email:"); ok {
		email = strings.ToLower(strings.TrimSpace(value))
		if email == "" || len(email) > 320 || strings.Count(email, "@") != 1 || strings.ContainsAny(email, "\r\n\t ") {
			return "", 0, "", ErrInvalidRef
		}
		addr, parseErr := mail.ParseAddress(email)
		if parseErr != nil || addr.Address != email || addr.Name != "" {
			return "", 0, "", ErrInvalidRef
		}
		return RefKindEmail, 0, email, nil
	}
	if value, ok := strings.CutPrefix(ref, "person:"); ok {
		id, ok := parsePositiveID(value)
		if !ok {
			return "", 0, "", ErrInvalidRef
		}
		return RefKindPerson, id, "", nil
	}
	if value, ok := strings.CutPrefix(ref, "participant:"); ok {
		id, ok := parsePositiveID(value)
		if !ok {
			return "", 0, "", ErrInvalidRef
		}
		return RefKindParticipant, id, "", nil
	}
	if id, ok := parsePositiveID(ref); ok {
		return RefKindPerson, id, "", nil
	}
	return "", 0, "", ErrInvalidRef
}

func parsePositiveID(s string) (int64, bool) {
	if !digitsRe.MatchString(s) {
		return 0, false
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil && id > 0 && id <= maxSafeJSONInt
}

// ValidCitationRef validates external citation references before inclusion.
func ValidCitationRef(ref string) bool {
	kind, value, ok := strings.Cut(ref, ":")
	if !ok {
		return false
	}
	switch kind {
	case "kata":
		return len(value) <= 128 && qualifiedRe.MatchString(value)
	case "brief":
		a, b, hasSlash := strings.Cut(value, "/")
		_, okA := parsePositiveID(a)
		_, okB := parsePositiveID(b)
		return hasSlash && okA && okB
	case "message", "msg", "meeting", "fact-decision", "attribute-value":
		_, ok := parsePositiveID(value)
		return ok
	case "evt":
		number, key, hasKey := strings.Cut(value, "@")
		if _, ok := parsePositiveID(number); !ok {
			return false
		}
		if !hasKey {
			return true
		}
		_, _, ok := calrecur.ParseInstanceID("e_" + key)
		return ok
	default:
		return false
	}
}

func validEvidenceRef(ref string) bool {
	if !ValidCitationRef(ref) {
		return false
	}
	return strings.HasPrefix(ref, "message:") ||
		strings.HasPrefix(ref, "msg:") ||
		strings.HasPrefix(ref, "meeting:") ||
		strings.HasPrefix(ref, "evt:")
}

func cleanText(s string, maxRunes int) string {
	s = strings.TrimSpace(textutil.StripImportControlsLine(strings.ToValidUTF8(s, "\uFFFD")))
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes > 0 {
		runes := []rune(s)
		if len(runes) > maxRunes {
			return string(runes[:maxRunes])
		}
	}
	return s
}

func allowEnum(s string, allowed ...string) string {
	if slices.Contains(allowed, s) {
		return s
	}
	return ""
}

func cappedEmails(in []string, maxCount int) []string {
	out := make([]string, 0, min(maxCount, len(in)))
	for _, raw := range in {
		v := cleanText(raw, 0)
		if v == "" || len([]rune(v)) > 320 || slices.Contains(out, v) {
			continue
		}
		out = append(out, v)
		if len(out) >= maxCount {
			break
		}
	}
	return out
}

func cappedStrings(in []string, maxCount, maxRunes int) []string {
	out := make([]string, 0, min(maxCount, len(in)))
	for _, raw := range in {
		v := cleanText(raw, maxRunes)
		if v == "" || slices.Contains(out, v) {
			continue
		}
		out = append(out, v)
		if len(out) >= maxCount {
			break
		}
	}
	return out
}

func formatDate(t time.Time) string {
	if t.IsZero() {
		return "undated"
	}
	return t.UTC().Format(time.DateOnly)
}

func utcTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// Assemble builds a deterministic Card from bounded current archive snapshots.
// as_of sets the evaluation clock for overdue and staleness checks.
func Assemble(in Inputs, opts Options) Card {
	if opts.AsOf.IsZero() {
		opts.AsOf = in.CollectedAt
	}
	asOf := opts.AsOf.UTC()
	if opts.MaxItems <= 0 {
		opts.MaxItems = DefaultMaxItems
	}
	opts.MaxItems = min(opts.MaxItems, MaxItemsLimit)

	p := in.Person
	p.ContentTrust = contentTrustSourceControlled
	p.UntrustedText.DisplayName = cleanText(p.UntrustedText.DisplayName, 120)
	p.UntrustedText.OrganizationName = cleanText(p.UntrustedText.OrganizationName, 120)
	p.UntrustedText.Title = cleanText(p.UntrustedText.Title, 120)
	p.UntrustedText.Categories = cappedStrings(p.UntrustedText.Categories, 5, 60)
	p.Emails = cappedEmails(p.Emails, 5)
	p.VCardUID = cleanText(p.VCardUID, 120)
	p.PrimaryChannel = allowEnum(strings.ToLower(p.PrimaryChannel), "email", "phone", "sms", "chat", "in_person")
	p.InferredChannel = allowEnum(strings.ToLower(p.InferredChannel), "email", "chat", "meeting", "other")

	card := Card{
		Person: p,
		Items:  []Item{},
		Coverage: Coverage{
			ActionsTruncated:  in.ActionsTruncated,
			AgendaTruncated:   in.AgendaTruncated,
			LoopsTruncated:    in.LoopsTruncated || len(in.Loops) > 20,
			MeetingsTruncated: in.MeetingsTruncated,
		},
		Meetings: Meetings{
			WindowDays: MeetingWindowDays,
			Recent:     []RecentMeeting{},
		},
		Excluded:    []string{"sensitive_attributes", "notes", "media"},
		Gaps:        []string{},
		AsOf:        asOf,
		CollectedAt: in.CollectedAt.UTC(),
	}

	for _, g := range in.Gaps {
		card.addGap(g)
	}
	if !p.Tracked {
		card.addGap("not_tracked")
	}

	card.buildContact(in.ContactState)
	card.buildBrief(in.Brief)
	card.buildItems(in, opts)
	card.buildMeetings(in.Meetings, in.LastMetAt, in.LastInvitedAt)
	return card
}

func (c *Card) addGap(code string) {
	if _, ok := gapLabels[code]; ok && !slices.Contains(c.Gaps, code) {
		c.Gaps = append(c.Gaps, code)
	}
}

func (c *Card) buildContact(cs *ContactState) {
	if cs == nil {
		if !slices.Contains(c.Gaps, "contact_state_unavailable") {
			c.addGap("contact_state_none")
		}
		return
	}
	dir := "unknown"
	switch {
	case cs.Ref != "" && cs.Ref == cs.LastOutboundRef && cs.Ref != cs.LastInboundRef:
		dir = "outbound"
	case cs.Ref != "" && cs.Ref == cs.LastInboundRef && cs.Ref != cs.LastOutboundRef:
		dir = "inbound"
	case cs.Ref != "" && (cs.LastInboundRef != "" || cs.LastOutboundRef != ""):
		dir = "unknown"
	case cs.LastInboundAt != nil && cs.LastOutboundAt != nil:
		if cs.LastOutboundAt.After(*cs.LastInboundAt) {
			dir = "outbound"
		} else if cs.LastInboundAt.After(*cs.LastOutboundAt) {
			dir = "inbound"
		}
	case cs.LastInboundAt != nil:
		dir = "inbound"
	case cs.LastOutboundAt != nil:
		dir = "outbound"
	}
	ref := cs.Ref
	if !ValidCitationRef(ref) {
		ref = ""
	}
	c.LastInteraction = &LastInteraction{
		At:                   cs.LastContactAt,
		Channel:              allowEnum(strings.ToLower(cs.Channel), "email", "chat", "meeting", "other"),
		Direction:            dir,
		Ref:                  ref,
		LastInboundAt:        cs.LastInboundAt,
		LastOutboundAt:       cs.LastOutboundAt,
		InteractionCount:     cs.InteractionCount,
		CadenceStatus:        allowEnum(cs.CadenceStatus, "ok", "due", "overdue", "unset", "none"),
		CadenceDueAt:         cs.CadenceDueAt,
		CadenceOverdueAtAsOf: cs.CadenceDueAt != nil && cs.CadenceDueAt.Before(c.AsOf),
		ProjectionComputedAt: cs.ComputedAt.UTC(),
		ProjectionStale:      cs.Stale,
	}
}

func (c *Card) buildBrief(in *BriefInput) {
	if in == nil {
		if !slices.Contains(c.Gaps, "brief_unavailable") {
			c.addGap("no_brief")
		}
		return
	}
	citations := make([]string, 0, min(10, len(in.Citations)))
	for _, ref := range in.Citations {
		if ValidCitationRef(ref) && !slices.Contains(citations, ref) {
			citations = append(citations, ref)
			if len(citations) >= 10 {
				break
			}
		}
	}
	evidence := make([]string, 0, min(10, len(in.Evidence)))
	for _, ref := range in.Evidence {
		if validEvidenceRef(ref) && !slices.Contains(evidence, ref) {
			evidence = append(evidence, ref)
			if len(evidence) >= 10 {
				break
			}
		}
	}
	c.Brief = &Brief{
		Version:        in.Version,
		GeneratedAt:    in.GeneratedAt.UTC(),
		ContentTrust:   contentTrustSourceControlled,
		Text:           cleanText(in.Text, 1200),
		Citations:      citations,
		Evidence:       evidence,
		CitationsCount: len(in.Citations),
	}
}

func (c *Card) buildItems(in Inputs, opts Options) {
	candidates := make([]Item, 0, len(in.Loops)+len(in.Actions)+len(in.Agenda)+len(in.Facts))

	for _, loop := range in.Loops[:min(20, len(in.Loops))] {
		if loop.AnchorMessageID <= 0 {
			continue
		}
		ref := fmt.Sprintf("message:%d", loop.AnchorMessageID)
		when := loop.LastActivityAt
		if when.IsZero() {
			when = loop.OwedSinceAt
		}
		subkind := allowEnum(loop.Kind, "reply_owed", "awaiting_reply")
		candidates = append(candidates, Item{
			ID:            "loop:" + strconv.FormatInt(loop.AnchorMessageID, 10),
			Kind:          "open_loop",
			Subkind:       subkind,
			Date:          formatDate(when),
			DateRole:      "last_activity",
			Overdue:       subkind == "reply_owed" && !loop.OwedSinceAt.IsZero() && c.AsOf.Sub(loop.OwedSinceAt) > 3*24*time.Hour,
			Stale:         !when.IsZero() && c.AsOf.Sub(when) > 14*24*time.Hour,
			ContentTrust:  contentTrustSourceControlled,
			UntrustedText: ItemText{Text: cleanText(loop.Summary, 200)},
			Cite:          Cite{Kind: "message", Ref: ref, At: utcTimePtr(when)},
			when:          when.UTC(),
			kindOrder:     0,
		})
	}

	for _, action := range in.Actions[:min(20, len(in.Actions))] {
		status := strings.ToLower(strings.TrimSpace(action.Status))
		if action.MessageID <= 0 || (status != "" && status != "open" && status != "pending" && status != "in_progress") {
			continue
		}
		text := textutil.TruncateRunes(cleanText(action.Text, 0), 300)
		if text == "" {
			continue
		}
		assignee := cleanText(action.Assignee, 80)
		if email := cleanText(action.AssigneeEmail, 320); email != "" {
			if assignee == "" || strings.EqualFold(assignee, email) {
				assignee = email
			} else {
				assignee += " <" + email + ">"
			}
		}
		when := action.OccurredAt
		date := formatDate(when)
		dateRole := "recorded"
		overdue := false
		if dueRaw := strings.TrimSpace(action.DueDate); dueRaw != "" {
			if due, err := time.Parse(time.DateOnly, dueRaw); err == nil {
				when = due.UTC()
				date = formatDate(when)
				dateRole = "due"
				overdue = due.UTC().Before(c.AsOf.Truncate(24 * time.Hour))
			} else if dueTS, err := time.Parse(time.RFC3339Nano, dueRaw); err == nil {
				when = dueTS.UTC()
				date = when.Format(time.RFC3339)
				dateRole = "due"
				overdue = dueTS.UTC().Before(c.AsOf)
			} else if hint := cleanText(dueRaw, 0); hint != "" {
				text += " (due: " + textutil.TruncateRunes(hint, 256) + ")"
			}
		}
		candidates = append(candidates, Item{
			ID:           fmt.Sprintf("action:%d:%d", action.MessageID, action.Ordinal),
			Kind:         "action",
			Date:         date,
			DateRole:     dateRole,
			Overdue:      overdue,
			Stale:        !action.OccurredAt.IsZero() && c.AsOf.Sub(action.OccurredAt) > 30*24*time.Hour,
			ContentTrust: contentTrustSourceControlled,
			UntrustedText: ItemText{
				Text:        text,
				Assignee:    assignee,
				StatusLabel: status,
			},
			Cite:      Cite{Kind: "meeting", Ref: fmt.Sprintf("meeting:%d", action.MessageID), At: utcTimePtr(action.OccurredAt)},
			when:      when.UTC(),
			kindOrder: 1,
		})
	}

	for _, ag := range in.Agenda {
		ref := "kata:" + ag.QualifiedRef
		if !ValidCitationRef(ref) {
			continue
		}
		title := cleanText(ag.Title, 200)
		if title == "" {
			continue
		}
		webURL := cleanText(ag.WebURL, 240)
		candidates = append(candidates, Item{
			ID:           ref,
			Kind:         "agenda",
			Date:         "undated",
			DateRole:     "agenda",
			ContentTrust: contentTrustSourceControlled,
			UntrustedText: ItemText{
				Text:   title,
				List:   cleanText(ag.List, 60),
				WebURL: webURL,
			},
			Cite:      Cite{Kind: "kata", Ref: ref, WebURL: webURL},
			priority:  ag.Priority,
			kindOrder: 2,
		})
	}

	cutoff := c.AsOf.AddDate(0, 0, -90)
	for _, f := range in.Facts {
		if f.Sensitive || f.ID <= 0 || f.ChangedAt.IsZero() || f.ChangedAt.Before(cutoff) || f.ChangedAt.After(c.AsOf) {
			continue
		}
		text := cleanText(f.Text, 200)
		if text == "" {
			continue
		}
		refKind := "fact-decision"
		if f.User {
			refKind = "attribute-value"
		}
		ref := fmt.Sprintf("%s:%d", refKind, f.ID)
		cite := Cite{Kind: refKind, Ref: ref, At: utcTimePtr(f.ChangedAt)}
		if validEvidenceRef(f.EvidenceRef) {
			cite.EvidenceRef = f.EvidenceRef
		}
		candidates = append(candidates, Item{
			ID:           ref,
			Kind:         "fact",
			Date:         formatDate(f.ChangedAt),
			DateRole:     "changed",
			ContentTrust: contentTrustSourceControlled,
			UntrustedText: ItemText{
				Text:  text,
				Label: cleanText(f.Label, 80),
			},
			Cite:      cite,
			when:      f.ChangedAt.UTC(),
			kindOrder: 3,
		})
	}

	slices.SortStableFunc(candidates, func(a, b Item) int {
		if a.Overdue != b.Overdue {
			if a.Overdue {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.kindOrder, b.kindOrder); c != 0 {
			return c
		}
		if a.priority != nil && b.priority != nil {
			if c := cmp.Compare(*a.priority, *b.priority); c != 0 {
				return c
			}
		} else if a.priority != nil {
			return -1
		} else if b.priority != nil {
			return 1
		}
		if !a.when.Equal(b.when) {
			if a.when.After(b.when) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.ID, b.ID)
	})

	limit := min(opts.MaxItems, len(candidates))
	c.ItemsDroppedByRank = len(candidates) - limit
	c.Items = make([]Item, 0, limit)
	for i := range limit {
		item := candidates[i]
		item.Rank = i + 1
		c.Items = append(c.Items, item)
	}
}

func (c *Card) buildMeetings(in []Meeting, preCapLastMet, preCapLastInvited *time.Time) {
	hasPreCapMet := preCapLastMet != nil && !preCapLastMet.IsZero()
	if hasPreCapMet {
		t := preCapLastMet.UTC()
		c.Meetings.LastMetAt = &t
	}
	hasPreCapInvited := preCapLastInvited != nil && !preCapLastInvited.IsZero()
	if hasPreCapInvited {
		t := preCapLastInvited.UTC()
		c.Meetings.LastInvitedAt = &t
	}
	if len(in) == 0 {
		if !c.Coverage.MeetingsTruncated && !slices.Contains(c.Gaps, "meetings_unavailable") {
			c.addGap("no_recent_meetings")
		}
		return
	}
	sorted := slices.Clone(in)
	slices.SortStableFunc(sorted, func(a, b Meeting) int {
		if !a.Start.Equal(b.Start) {
			if a.Start.After(b.Start) {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Ref, b.Ref)
	})

	for _, m := range sorted {
		if m.Cancelled || !ValidCitationRef(m.Ref) {
			continue
		}
		basis := "observed"
		switch {
		case m.Participated:
			basis = "participated"
		case m.Invited:
			basis = "invited"
		}
		c.Meetings.Count++
		start := m.Start.UTC()
		if !hasPreCapMet && m.Participated && (c.Meetings.LastMetAt == nil || start.After(*c.Meetings.LastMetAt)) {
			t := start
			c.Meetings.LastMetAt = &t
		}
		if !hasPreCapInvited && m.Invited && (c.Meetings.LastInvitedAt == nil || start.After(*c.Meetings.LastInvitedAt)) {
			t := start
			c.Meetings.LastInvitedAt = &t
		}
		if len(c.Meetings.Recent) < 5 {
			c.Meetings.Recent = append(c.Meetings.Recent, RecentMeeting{
				Ref:          m.Ref,
				Start:        start,
				Basis:        basis,
				ContentTrust: contentTrustSourceControlled,
				Title:        cleanText(m.Title, 140),
			})
		}
	}
	if c.Meetings.Count == 0 && !c.Coverage.MeetingsTruncated && !slices.Contains(c.Gaps, "meetings_unavailable") {
		c.addGap("no_recent_meetings")
	}
}
