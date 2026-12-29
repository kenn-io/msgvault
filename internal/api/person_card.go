package api

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
)

// PersonCardStore supplies bounded profile resolution for person cards.
// Optional card inputs use existing feature-local store interfaces.
type PersonCardStore interface {
	GetPersonContext(ctx context.Context, personID int64) (*store.Person, error)
	ResolveEmailMatchesContext(ctx context.Context, email string) (store.PersonEmailMatches, error)
	GetParticipantIdentityContext(ctx context.Context, participantIDs []int64) (*store.ParticipantIdentityContext, error)
	ListParticipantObservationsContext(ctx context.Context, participantID int64, currentOnly bool) ([]store.ParticipantContactObservation, error)
	ListPersonContactPointsContext(ctx context.Context, personID int64, currentOnly bool) ([]store.PersonContactPoint, error)
	ListPersonCategoriesContext(ctx context.Context, personID int64, currentOnly bool) ([]store.PersonCategory, error)
}

// PersonCardMeetingsStore supplies bounded recent meetings for person cards.
type PersonCardMeetingsStore interface {
	ListPersonRecentMeetingsContext(
		ctx context.Context,
		participantIDs []int64,
		emails []string,
		from, to time.Time,
		limit int,
	) (store.PersonRecentMeetings, error)
}

var (
	personCardFactDecisionPageSize = 100
	personCardFactDecisionMaxPages = 5
)

var (
	_ PersonCardStore         = (*store.Store)(nil)
	_ PersonCardMeetingsStore = (*store.Store)(nil)
)

func registerPersonCardRoutes(api huma.API) {
	op := rawAPIV1Operation("getPersonCard", http.MethodGet, "/people/{ref}/card", "Prepare a bounded person card (owner only)")
	op.Description = "Read-only current profile projection with dated citations, ranked follow-ups, and explicit gaps. as_of is an evaluation time, not a historical snapshot."
	minItems := float64(personcard.MinMaxItems)
	maxItems := float64(personcard.MaxItemsLimit)
	itemsParam := apiwire.QueryIntegerParam("max_items", "Ranked follow-up items (default 3, range 1-10)")
	itemsParam.Schema.Minimum = &minItems
	itemsParam.Schema.Maximum = &maxItems
	itemsParam.Schema.Default = personcard.DefaultMaxItems

	minBytes := float64(personcard.MinMaxBytes)
	maxBytes := float64(personcard.MaxMaxBytes)
	bytesParam := apiwire.QueryIntegerParam("max_bytes", "Rendered payload byte budget (default 16384, range 2048-65536)")
	bytesParam.Schema.Minimum = &minBytes
	bytesParam.Schema.Maximum = &maxBytes
	bytesParam.Schema.Default = personcard.DefaultMaxBytes

	formatParam := apiwire.QueryStringParam("format", "json (default) or markdown; both return a JSON envelope", false)
	formatParam.Schema.Enum = []any{string(personcard.FormatJSON), string(personcard.FormatMarkdown)}

	op.Parameters = []*huma.Param{
		{
			Name:        "ref",
			In:          apiwire.PathKey,
			Required:    true,
			Schema:      &huma.Schema{Type: huma.TypeString},
			Description: "Numeric person ID, person:<id>, participant:<id>, or email:<address>",
		},
		apiwire.QueryStringParam("as_of", "RFC3339 evaluation time; defaults to collection time", false),
		itemsParam,
		bytesParam,
		formatParam,
	}
	op.Responses = apiwire.JSONResponsesFor[personcard.PersonCardResult](api)
	apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleGetPersonCard))
}

func parsePersonCardOptions(q url.Values, now time.Time) (personcard.Options, string) {
	opts := personcard.Options{
		AsOf:     now.UTC(),
		MaxItems: personcard.DefaultMaxItems,
		MaxBytes: personcard.DefaultMaxBytes,
		Format:   personcard.FormatJSON,
	}
	for _, bound := range []struct {
		name   string
		dst    *int
		lo, hi int
	}{
		{"max_items", &opts.MaxItems, personcard.MinMaxItems, personcard.MaxItemsLimit},
		{"max_bytes", &opts.MaxBytes, personcard.MinMaxBytes, personcard.MaxMaxBytes},
	} {
		if q.Has(bound.name) {
			values := q[bound.name]
			if len(values) != 1 {
				return opts, "invalid_" + bound.name
			}
			n, err := strconv.Atoi(values[0])
			if err != nil || n < bound.lo || n > bound.hi {
				return opts, "invalid_" + bound.name
			}
			*bound.dst = n
		}
	}
	if q.Has("as_of") {
		values := q["as_of"]
		if len(values) != 1 {
			return opts, "invalid_as_of"
		}
		t, err := time.Parse(time.RFC3339, values[0])
		if err != nil || t.Before(now.AddDate(-10, 0, 0)) || t.After(now.AddDate(1, 0, 0)) {
			return opts, "invalid_as_of"
		}
		opts.AsOf = t.UTC()
	}
	if q.Has("format") {
		values := q["format"]
		if len(values) != 1 {
			return opts, "invalid_format"
		}
		opts.Format = personcard.Format(values[0])
		if opts.Format != personcard.FormatJSON && opts.Format != personcard.FormatMarkdown {
			return opts, "invalid_format"
		}
	}
	return opts, ""
}

func (s *Server) handleGetPersonCard(w http.ResponseWriter, r *http.Request) {
	now := s.clockNow().UTC()
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "Invalid query parameters")
		return
	}
	opts, code := parsePersonCardOptions(r.URL.Query(), now)
	if code != "" {
		apiwire.WriteError(w, http.StatusBadRequest, code, "Invalid person card parameter")
		return
	}
	ref := strings.TrimSpace(r.PathValue("ref"))
	kind, id, email, err := personcard.ParseRef(ref)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_ref", "Invalid person reference")
		return
	}
	if kind == personcard.RefKindEmail {
		ref = "email:" + email
	}
	backend, ok := s.store.(PersonCardStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_cards_unavailable", "Person cards are unavailable")
		return
	}

	person, status, participantID, candidates, err := resolvePersonCard(r.Context(), backend, kind, id, email)
	if err != nil {
		if errors.Is(err, store.ErrPersonNotFound) || errors.Is(err, sql.ErrNoRows) {
			apiwire.WriteError(w, http.StatusNotFound, "person_not_found", "Person not found")
		} else if !apiwire.WriteIfContextError(w, err) {
			s.logger.Error("resolve person card", "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "person_card_failed", "Could not read person card")
		}
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	if status != "ok" {
		result := personcard.ResultForStatus(status, ref, now, opts, candidates, participantID)
		writePersonCardJSON(w, result)
		return
	}

	in := personcard.Inputs{
		CollectedAt: now,
		Person: personcard.Person{
			PersonID: person.ID,
			VCardUID: person.VCardUID,
		},
	}
	if person.DisplayName != nil {
		in.Person.UntrustedText.DisplayName = *person.DisplayName
	}

	points, err := backend.ListPersonContactPointsContext(r.Context(), person.ID, true)
	if err != nil {
		s.writePersonCardRequiredError(w, err)
		return
	}
	for _, point := range points {
		if point.AddressKind != store.ContactAddressEmail {
			continue
		}
		addr := point.NormalizedValue
		if addr == "" {
			addr = strings.ToLower(strings.TrimSpace(point.OriginalValue))
		}
		if addr != "" {
			in.Person.Emails = append(in.Person.Emails, addr)
		}
	}
	categories, err := backend.ListPersonCategoriesContext(r.Context(), person.ID, true)
	if err != nil {
		s.writePersonCardRequiredError(w, err)
		return
	}
	for _, category := range categories {
		in.Person.UntrustedText.Categories = append(in.Person.UntrustedText.Categories, category.OriginalValue)
	}
	if err := s.fillPersonCardProfile(r.Context(), person.ID, &in); err != nil {
		s.writePersonCardRequiredError(w, err)
		return
	}

	s.gatherPersonCardInputs(r.Context(), person, &in, opts)
	card := personcard.Assemble(in, opts)
	result, err := personcard.BuildResult(ref, card, opts)
	if err != nil {
		if errors.Is(err, personcard.ErrBudgetTooSmall) {
			apiwire.WriteError(w, http.StatusBadRequest, "budget_too_small", "Card cannot fit this byte budget; increase max_bytes")
			return
		}
		s.logger.Error("encode person card", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_card_failed", "Could not encode person card")
		return
	}
	writePersonCardJSON(w, result)
}

func (s *Server) writePersonCardRequiredError(w http.ResponseWriter, err error) {
	if !apiwire.WriteIfContextError(w, err) {
		s.logger.Error("read person card profile", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_card_failed", "Could not read required person profile")
	}
}

func resolvePersonCard(
	ctx context.Context,
	b PersonCardStore,
	kind string,
	id int64,
	email string,
) (*store.Person, string, *int64, []personcard.Candidate, error) {
	if kind == personcard.RefKindEmail {
		matches, err := b.ResolveEmailMatchesContext(ctx, email)
		if err != nil {
			return nil, "", nil, nil, err
		}
		total := len(matches.PersonIDs) + len(matches.ParticipantIDs)
		switch {
		case total == 0:
			return nil, personcard.StatusUnknown, nil, nil, nil
		case len(matches.PersonIDs) == 1 && len(matches.ParticipantIDs) == 0:
			id = matches.PersonIDs[0]
			kind = personcard.RefKindPerson
		case len(matches.PersonIDs) == 0 && len(matches.ParticipantIDs) == 1:
			pid := matches.ParticipantIDs[0]
			return nil, "observed_only", &pid, nil, nil
		default:
			candidates := make([]personcard.Candidate, 0, len(matches.Candidates))
			for _, c := range matches.Candidates {
				candidates = append(candidates, personcard.Candidate{
					PersonID:      c.PersonID,
					ParticipantID: c.ParticipantID,
					DisplayName:   c.DisplayName,
				})
			}
			return nil, "ambiguous", nil, candidates, nil
		}
	}
	if kind == personcard.RefKindParticipant {
		identity, err := b.GetParticipantIdentityContext(ctx, []int64{id})
		if err != nil {
			return nil, "", nil, nil, err
		}
		if identity == nil || len(identity.Members) == 0 {
			return nil, personcard.StatusUnknown, nil, nil, nil
		}
		resolved, err := resolver.Resolve(ctx, b, resolver.Reference{Kind: resolver.ReferenceParticipant, ID: id}, nil)
		if err != nil && !errors.Is(err, resolver.ErrEmptyPopulation) {
			return nil, "", nil, nil, err
		}
		if resolved.PersonID == 0 {
			return nil, "observed_only", &id, nil, nil
		}
		id = resolved.PersonID
	}
	p, err := b.GetPersonContext(ctx, id)
	return p, "ok", nil, nil, err
}

func (s *Server) fillPersonCardProfile(ctx context.Context, personID int64, in *personcard.Inputs) error {
	if emp, ok := s.store.(directory.EmploymentStore); ok {
		proj, found, err := emp.PrimaryCurrentEmploymentContext(ctx, personID)
		if err != nil {
			return err
		}
		if found {
			in.Person.UntrustedText.OrganizationName = proj.OrganizationName
			in.Person.UntrustedText.Title = proj.Title
		}
	}
	if tracking, ok := s.store.(directory.PersonTrackingStore); ok {
		state, err := tracking.GetPersonTrackingContext(ctx, personID)
		if err != nil && !errors.Is(err, store.ErrPersonNotFound) {
			return err
		}
		if state != nil {
			in.Person.Tracked = state.Tracked
		}
	}
	if attrs, ok := s.store.(directory.PersonAttributeStore); ok {
		defs, defErr := attrs.ListAttributeDefinitionsContext(ctx, store.AttributeDefinitionFilter{
			ObjectType:    store.AttributeObjectPerson,
			IncludeHidden: true,
		})
		if defErr == nil {
			for _, def := range defs {
				if def.UniversalID == store.AttributeUniversalIDPrimaryChannel {
					vals, err := attrs.ListPersonAttributeValuesContext(ctx, personID, store.PersonAttributeQuery{
						DefinitionSlug: def.Slug,
					})
					if err == nil && len(vals) > 0 {
						if canonical, canonErr := vals[0].Value.CanonicalString(); canonErr == nil {
							in.Person.PrimaryChannel = canonical
						}
					}
					break
				}
			}
		}
	}
	return nil
}

func (s *Server) gatherPersonCardInputs(ctx context.Context, person *store.Person, in *personcard.Inputs, opts personcard.Options) {
	s.gatherPersonCardContactState(ctx, person.ID, in, opts)
	s.gatherPersonCardBrief(ctx, person.ID, in)
	s.gatherPersonCardLoops(ctx, person.ID, in, opts)
	s.gatherPersonCardActions(ctx, person, in)
	s.gatherPersonCardMeetings(ctx, person, in, opts)
	s.gatherPersonCardAgenda(ctx, person.ID, in)
	s.gatherPersonCardFacts(ctx, person.ID, in, opts)
}

func (s *Server) recordPersonCardGap(in *personcard.Inputs, code string, err error) {
	if err != nil {
		s.logger.Warn("person card optional reader failed", "gap", code, "error", err)
	}
	in.Gaps = append(in.Gaps, code)
}

func (s *Server) gatherPersonCardContactState(ctx context.Context, personID int64, in *personcard.Inputs, opts personcard.Options) {
	act, ok := s.store.(directory.ActivityStore)
	if !ok {
		s.recordPersonCardGap(in, "contact_state_unavailable", nil)
		return
	}
	cs, err := act.ContactStateContext(ctx, personID, opts.AsOf)
	if err != nil {
		s.recordPersonCardGap(in, "contact_state_unavailable", err)
		return
	}
	in.Person.InferredChannel = string(cs.InferredChannel)
	if cs.LastContactAt == nil && cs.InteractionCount == 0 && !cs.Stale {
		return
	}
	in.ContactState = &personcard.ContactState{
		LastContactAt:    cs.LastContactAt,
		Channel:          string(cs.LastContactChannel),
		Ref:              cs.LastContactRef,
		LastInboundAt:    cs.LastInboundAt,
		LastInboundRef:   cs.LastInboundRef,
		LastOutboundAt:   cs.LastOutboundAt,
		LastOutboundRef:  cs.LastOutboundRef,
		InteractionCount: cs.InteractionCount,
		CadenceStatus:    cs.CadenceStatus,
		CadenceDueAt:     cs.CadenceDueAt,
		ComputedAt:       cs.ComputedAt,
		Stale:            cs.Stale,
	}
}

func (s *Server) gatherPersonCardBrief(ctx context.Context, personID int64, in *personcard.Inputs) {
	briefs, ok := s.store.(directory.PersonBriefStore)
	if !ok {
		s.recordPersonCardGap(in, "brief_unavailable", nil)
		return
	}
	brief, err := briefs.GetPersonBriefContext(ctx, personID, 0)
	if err != nil {
		if errors.Is(err, store.ErrPersonBriefNotFound) {
			return
		}
		s.recordPersonCardGap(in, "brief_unavailable", err)
		return
	}
	if brief == nil || brief.Status == "rejected" {
		return
	}
	pointers, err := s.directoryHandler().PersonBriefEvidence(ctx, briefs, brief.ID)
	if err != nil {
		s.recordPersonCardGap(in, "brief_unavailable", err)
		return
	}
	bi := &personcard.BriefInput{
		Version:     brief.Version,
		GeneratedAt: brief.GeneratedAt,
		Text:        brief.RenderedText,
		Citations:   []string{fmt.Sprintf("brief:%d/%d", personID, brief.Version)},
	}
	for _, ptr := range pointers {
		if !ptr.Supported {
			s.recordPersonCardGap(in, "brief_unsupported", nil)
			return
		}
		if ref := personCardBriefEvidenceRef(ptr.SourceRef); ref != "" {
			bi.Evidence = append(bi.Evidence, ref)
		}
	}
	in.Brief = bi
}

func personCardBriefEvidenceRef(raw string) string {
	if raw == "" {
		return ""
	}
	if decoded, err := peoplesweep.DecodePersonSweepEvidenceRef(raw); err == nil && decoded.MessageID > 0 {
		if decoded.SourceLane == peoplesweep.SourceMeetingText {
			return fmt.Sprintf("meeting:%d", decoded.MessageID)
		}
		return fmt.Sprintf("message:%d", decoded.MessageID)
	}
	return raw
}

func (s *Server) gatherPersonCardLoops(ctx context.Context, personID int64, in *personcard.Inputs, opts personcard.Options) {
	loopStore, ok := s.store.(loops.Store)
	if !ok {
		s.recordPersonCardGap(in, "open_loops_unavailable", nil)
		return
	}
	evidence := &gatedLoopEvidence{Store: loopStore, gate: s.operationGate}
	res, err := loops.List(ctx, evidence, loops.Options{PersonID: personID, Limit: 20}, opts.AsOf)
	if err != nil {
		s.recordPersonCardGap(in, "open_loops_unavailable", err)
		return
	}
	in.LoopsTruncated = res.Truncated || res.CoverageIncomplete
	if res.SkippedUnparseable > 0 {
		s.recordPersonCardGap(in, "open_loops_unparseable_skipped", nil)
	}
	for _, l := range res.Loops {
		in.Loops = append(in.Loops, personcard.OpenLoop{
			AnchorMessageID: l.Anchor.ID,
			Kind:            l.Kind,
			Summary:         l.Summary,
			OwedSinceAt:     l.OwedSince,
			LastActivityAt:  l.LastActivity,
		})
	}
}

func (s *Server) gatherPersonCardActions(ctx context.Context, person *store.Person, in *personcard.Inputs) {
	meetings, ok := s.store.(MeetingStore)
	if !ok {
		s.recordPersonCardGap(in, "actions_unavailable", nil)
		return
	}
	if len(person.ParticipantIDs) == 0 {
		return
	}
	page, err := meetings.ListMeetingActionsContext(ctx, store.MeetingActionsQuery{
		Scope:  store.MeetingQueryScope{ParticipantIDs: person.ParticipantIDs},
		Status: meetingcontent.StatusPending,
		Limit:  20,
	})
	if err != nil {
		s.recordPersonCardGap(in, "actions_unavailable", err)
		return
	}
	incompleteCoverage := page.Coverage.Partial > 0 || page.Coverage.Unsupported > 0 || page.Coverage.Unavailable > 0
	in.ActionsTruncated = page.NextCursor != "" || incompleteCoverage
	if incompleteCoverage {
		s.recordPersonCardGap(in, "actions_incomplete", nil)
	}
	for _, row := range page.Rows {
		text := strings.TrimSpace(row.Action.Title)
		if text == "" {
			text = strings.TrimSpace(row.Action.Description)
		}
		var occurred time.Time
		if row.Meeting.OccurredAt != nil {
			occurred = *row.Meeting.OccurredAt
		}
		in.Actions = append(in.Actions, personcard.Action{
			MessageID:     row.Meeting.MessageID,
			Ordinal:       row.Action.Ordinal,
			Status:        string(row.Action.Status),
			Text:          text,
			Assignee:      row.Action.AssigneeName,
			AssigneeEmail: row.Action.AssigneeEmail,
			DueDate:       row.Action.DueDate,
			OccurredAt:    occurred,
		})
	}
}

func (s *Server) gatherPersonCardMeetings(ctx context.Context, person *store.Person, in *personcard.Inputs, opts personcard.Options) {
	ms, ok := s.store.(PersonCardMeetingsStore)
	if !ok {
		s.recordPersonCardGap(in, "meetings_unavailable", nil)
		return
	}
	emails := slices.Clone(in.Person.Emails)
	addEmail := func(raw string) {
		if e := strings.ToLower(strings.TrimSpace(raw)); e != "" && !slices.Contains(emails, e) {
			emails = append(emails, e)
		}
	}
	if len(person.ParticipantIDs) > 0 {
		if backend, ok := s.store.(PersonCardStore); ok {
			obsParticipantIDs := slices.Clone(person.ParticipantIDs)
			if identity, err := backend.GetParticipantIdentityContext(ctx, person.ParticipantIDs); err == nil && identity != nil {
				for _, m := range identity.Members {
					addEmail(m.Email)
					if m.ParticipantID > 0 && !slices.Contains(obsParticipantIDs, m.ParticipantID) {
						obsParticipantIDs = append(obsParticipantIDs, m.ParticipantID)
					}
				}
				for _, ident := range identity.Identifiers {
					if strings.EqualFold(ident.Type, string(store.ContactAddressEmail)) {
						addEmail(ident.Value)
					}
				}
			}
			for _, pid := range obsParticipantIDs {
				observations, err := backend.ListParticipantObservationsContext(ctx, pid, true)
				if err != nil {
					s.recordPersonCardGap(in, "meetings_unavailable", err)
					return
				}
				for _, obs := range observations {
					if obs.AddressKind != store.ContactAddressEmail {
						continue
					}
					address := cmp.Or(obs.NormalizedValue, obs.OriginalValue)
					if normalized, normErr := store.NormalizeServiceValue(nil, store.ContactAddressEmail, obs.OriginalValue); normErr == nil && normalized != "" {
						address = normalized
					}
					if slices.Contains(emails, strings.ToLower(strings.TrimSpace(address))) {
						continue
					}
					// A chat contact can report the address of somebody else, whose
					// invitations do not belong on this card.
					matches, err := backend.ResolveEmailMatchesContext(ctx, address)
					if err != nil {
						s.recordPersonCardGap(in, "meetings_unavailable", err)
						return
					}
					if slices.ContainsFunc(matches.PersonIDs, func(id int64) bool { return id != person.ID }) ||
						slices.ContainsFunc(matches.ParticipantIDs, func(id int64) bool { return !slices.Contains(obsParticipantIDs, id) }) {
						continue
					}
					addEmail(address)
				}
			}
		}
	}
	from := opts.AsOf.AddDate(0, 0, -personcard.MeetingWindowDays)
	res, err := ms.ListPersonRecentMeetingsContext(ctx, person.ParticipantIDs, emails, from, opts.AsOf, 50)
	if err != nil {
		s.recordPersonCardGap(in, "meetings_unavailable", err)
		return
	}
	in.MeetingsTruncated = res.Truncated
	in.LastMetAt = res.LastMetAt
	in.LastInvitedAt = res.LastInvitedAt
	for _, m := range res.Items {
		in.Meetings = append(in.Meetings, personcard.Meeting{
			Ref:          m.Ref,
			Start:        m.Start,
			Title:        m.Title,
			Invited:      m.Invited,
			Participated: m.Participated,
			Cancelled:    m.Cancelled,
		})
	}
}

func (s *Server) gatherPersonCardAgenda(ctx context.Context, personID int64, in *personcard.Inputs) {
	if s.personAgendaOperations == nil {
		s.recordPersonCardGap(in, "agenda_unavailable", nil)
		return
	}
	result, err := s.personAgendaOperations.List(ctx, personID)
	if err != nil {
		s.recordPersonCardGap(in, "agenda_unavailable", err)
		return
	}
	in.AgendaTruncated = result.Truncated
	for _, item := range result.Items {
		var prio *int
		if item.PriorityValue != nil {
			v := int(*item.PriorityValue)
			prio = &v
		}
		in.Agenda = append(in.Agenda, personcard.AgendaItem{
			QualifiedRef: item.QualifiedRef,
			Title:        item.Title,
			List:         item.List,
			WebURL:       item.WebURL,
			Priority:     prio,
		})
	}
}

func (s *Server) gatherPersonCardFacts(ctx context.Context, personID int64, in *personcard.Inputs, opts personcard.Options) {
	attrs, hasAttrs := s.store.(directory.PersonAttributeStore)
	facts, hasFacts := s.store.(directory.PersonFactStore)
	if !hasAttrs && !hasFacts {
		s.recordPersonCardGap(in, "facts_unavailable", nil)
		return
	}
	cutoff := opts.AsOf.AddDate(0, 0, -90)

	// Load person attribute definitions once so neither user values nor fact
	// decisions perform per-row definition queries or full catalog rebuilds.
	bySlug := map[string]store.AttributeDefinition{}
	byUniversalID := map[string]store.AttributeDefinition{}
	if hasAttrs {
		defs, err := attrs.ListAttributeDefinitionsContext(ctx, store.AttributeDefinitionFilter{
			ObjectType:    store.AttributeObjectPerson,
			IncludeHidden: true,
		})
		if err != nil {
			s.recordPersonCardGap(in, "facts_unavailable", err)
			return
		}
		for _, def := range defs {
			bySlug[def.Slug] = def
			byUniversalID[def.UniversalID] = def
		}
		values, err := attrs.ListPersonAttributeValuesContext(ctx, personID, store.PersonAttributeQuery{})
		if err != nil {
			s.recordPersonCardGap(in, "facts_unavailable", err)
			return
		}
		for _, v := range values {
			if v.Source != store.ProvenanceUser || v.SupersededAt != nil || v.CreatedAt.Before(cutoff) || v.CreatedAt.After(opts.AsOf) {
				continue
			}
			def, ok := bySlug[v.DefinitionSlug]
			if !ok || def.IsSensitive || def.Slug == store.AttributeSlugNotes || def.UniversalID == store.AttributeUniversalIDNotes {
				continue
			}
			text, err := v.Value.CanonicalString()
			if err != nil {
				continue
			}
			in.Facts = append(in.Facts, personcard.FactChange{
				ID:        v.ID,
				User:      true,
				ChangedAt: v.CreatedAt,
				Label:     def.Label,
				Text:      text,
			})
		}
	}
	if hasFacts {
		pageSize := personCardFactDecisionPageSize
		maxPages := personCardFactDecisionMaxPages
		for page := range maxPages {
			decisions, err := facts.ListPersonFactDecisionsContext(ctx, personID, personfacts.DecisionFilter{
				Limit:  pageSize + 1,
				Offset: page * pageSize,
			})
			if err != nil {
				s.recordPersonCardGap(in, "facts_unavailable", err)
				return
			}
			hasMore := len(decisions) > pageSize
			if hasMore {
				decisions = decisions[:pageSize]
			}
			for _, d := range decisions {
				if d.Action != personfacts.DecisionApplied || d.Projection == nil || d.Outcome == nil || *d.Outcome != personfacts.OutcomeSaved || d.CreatedAt.Before(cutoff) || d.CreatedAt.After(opts.AsOf) {
					continue
				}
				var label string
				switch d.Target.Kind {
				case personfacts.TargetEmployment:
					label = "Employment"
				case personfacts.TargetAttribute:
					def, ok := byUniversalID[d.Target.Key]
					if !ok || def.IsSensitive || def.Slug == store.AttributeSlugNotes || def.UniversalID == store.AttributeUniversalIDNotes {
						continue
					}
					label = def.Label
					if label == "" {
						label = def.Slug
					}
				default:
					continue
				}
				text := strings.Trim(strings.TrimSpace(d.ClaimValue), `"`)
				if text == "" {
					continue
				}
				in.Facts = append(in.Facts, personcard.FactChange{
					ID:        d.ID,
					User:      false,
					ChangedAt: d.CreatedAt,
					Label:     label,
					Text:      text,
				})
			}
			if !hasMore {
				break
			}
			if page == maxPages-1 {
				s.recordPersonCardGap(in, "facts_truncated", nil)
			}
		}
	}
}

func writePersonCardJSON(w http.ResponseWriter, result personcard.PersonCardResult) {
	data, err := json.Marshal(result,
		json.FormatNilSliceAsNull(false),
		jsontext.AllowInvalidUTF8(true),
		json.Deterministic(true),
	)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "person_card_failed", "Could not encode person card")
		return
	}
	w.Header().Set("Content-Type", apiwire.JSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- The body is JSON-encoded, served as application/json, and marked nosniff.
	_, _ = w.Write(data)
}
