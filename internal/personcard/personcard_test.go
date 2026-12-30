package personcard

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRef(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantKind  string
		wantID    int64
		wantEmail string
		wantErr   bool
	}{
		{name: "numeric person", input: "42", wantKind: RefKindPerson, wantID: 42},
		{name: "person prefix", input: "person:42", wantKind: RefKindPerson, wantID: 42},
		{name: "participant prefix", input: "participant:7", wantKind: RefKindParticipant, wantID: 7},
		{name: "email normalized", input: "email:Alice@Example.COM ", wantKind: RefKindEmail, wantEmail: "alice@example.com"},
		{name: "zero id rejected", input: "person:0", wantErr: true},
		{name: "negative rejected", input: "-1", wantErr: true},
		{name: "display name email rejected", input: "email:Alice <alice@example.com>", wantErr: true},
		{name: "unknown prefix rejected", input: "org:10", wantErr: true},
		{name: "empty rejected", input: "   ", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kind, id, email, err := ParseRef(tc.input)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidRef)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantKind, kind)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantEmail, email)
		})
	}
}

func TestValidCitationRef(t *testing.T) {
	assert.True(t, ValidCitationRef("message:42"))
	assert.True(t, ValidCitationRef("msg:42"))
	assert.True(t, ValidCitationRef("meeting:9"))
	assert.True(t, ValidCitationRef("evt:12"))
	assert.True(t, ValidCitationRef("evt:12@20260615T140000Z"))
	assert.True(t, ValidCitationRef("evt:12@20260615"))
	assert.True(t, ValidCitationRef("fact-decision:7"))
	assert.True(t, ValidCitationRef("attribute-value:3"))
	assert.True(t, ValidCitationRef("brief:42/2"))
	assert.True(t, ValidCitationRef("kata:proj#ABC123"))
	assert.True(t, ValidCitationRef("kata:team/docs#ABC123"))
	assert.True(t, ValidCitationRef("kata:org/team/sub-docs.v2#01JXYZ"))

	assert.False(t, ValidCitationRef("message:0"))
	assert.False(t, ValidCitationRef("evt:12@bad"))
	assert.False(t, ValidCitationRef("http://example.com"))
	assert.False(t, ValidCitationRef("kata:bad space#1"))
	assert.False(t, ValidCitationRef("kata:/team#1"))
	assert.False(t, ValidCitationRef("kata:team/#1"))
	assert.False(t, ValidCitationRef("kata:team//docs#1"))
	assert.False(t, ValidCitationRef("kata:team/..#1"))
}

func TestAssembleRanksAndEnforcesExclusions(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	duePast := now.Add(-24 * time.Hour)
	prioHigh := 1

	in := Inputs{
		CollectedAt: now,
		Person: Person{
			PersonID: 42,
			VCardUID: "uid-42",
			Tracked:  true,
			Emails:   []string{"alex@example.com", "alex@example.com"},
			UntrustedText: PersonText{
				DisplayName:      "Alex\x1b[31m Rivera",
				OrganizationName: "Acme Corp",
				Title:            "VP Engineering",
			},
		},
		ContactState: &ContactState{
			LastContactAt:    new(now.Add(-2 * 24 * time.Hour)),
			Channel:          "email",
			Ref:              "message:101",
			LastInboundAt:    new(now.Add(-2 * 24 * time.Hour)),
			LastOutboundAt:   new(now.Add(-5 * 24 * time.Hour)),
			InteractionCount: 14,
			CadenceStatus:    "overdue",
			CadenceDueAt:     &duePast,
			ComputedAt:       now.Add(-time.Hour),
			Stale:            true,
		},
		Loops: []OpenLoop{
			{
				AnchorMessageID: 200,
				Kind:            "reply_owed",
				Summary:         "Confirm Q3 roadmap dates",
				OwedSinceAt:     now.Add(-5 * 24 * time.Hour),
				LastActivityAt:  now.Add(-5 * 24 * time.Hour),
			},
		},
		Actions: []Action{
			{
				MessageID:  300,
				Ordinal:    1,
				Status:     "open",
				Text:       "Send architecture notes",
				DueDate:    "2026-06-10",
				OccurredAt: now.Add(-6 * 24 * time.Hour),
			},
			{
				MessageID:  301,
				Ordinal:    1,
				Status:     "done",
				Text:       "Completed item must be excluded",
				OccurredAt: now.Add(-2 * 24 * time.Hour),
			},
		},
		Agenda: []AgendaItem{
			{QualifiedRef: "team#T42", Title: "Review hiring plan", Priority: &prioHigh},
		},
		Facts: []FactChange{
			{
				ID:          500,
				User:        true,
				Sensitive:   true,
				ChangedAt:   now.Add(-24 * time.Hour),
				Label:       "Secret",
				Text:        "must never appear",
				EvidenceRef: "message:101",
			},
			{
				ID:          501,
				User:        false,
				ChangedAt:   now.Add(-24 * time.Hour),
				Label:       "Location",
				Text:        "Austin, TX",
				EvidenceRef: "message:101",
			},
		},
		Meetings: []Meeting{
			{Ref: "meeting:300", Start: now.Add(-6 * 24 * time.Hour), Title: "Architecture Sync", Participated: true},
			{Ref: "evt:400", Start: now.Add(-3 * 24 * time.Hour), Title: "Quarterly Planning", Invited: true},
			{Ref: "evt:401", Start: now.Add(-1 * 24 * time.Hour), Title: "Cancelled", Invited: true, Cancelled: true},
		},
	}

	opts := Options{AsOf: now, MaxItems: 3, MaxBytes: DefaultMaxBytes, Format: FormatJSON}
	card := Assemble(in, opts)

	assert.Equal(t, "Alex Rivera", card.Person.UntrustedText.DisplayName)
	assert.Equal(t, []string{"alex@example.com"}, card.Person.Emails)
	assert.Equal(t, []string{"sensitive_attributes", "notes", "media"}, card.Excluded)

	// Long valid emails (>120 chars, <=320 chars) must stay intact; over-320-char
	// addresses are omitted whole rather than truncated mid-address.
	longEmail := strings.Repeat("a", 60) + "@" + strings.Repeat("b", 60) + ".example.com"
	overLongEmail := strings.Repeat("c", 310) + "@example.com"
	longCard := Assemble(Inputs{
		CollectedAt: now,
		Person: Person{
			PersonID: 43,
			Tracked:  true,
			Emails:   []string{longEmail, overLongEmail, "short@example.com"},
		},
	}, opts)
	assert.Equal(t, []string{longEmail, "short@example.com"}, longCard.Person.Emails)

	require.NotNil(t, card.LastInteraction)
	assert.Equal(t, "inbound", card.LastInteraction.Direction)
	assert.True(t, card.LastInteraction.CadenceOverdueAtAsOf)
	assert.True(t, card.LastInteraction.ProjectionStale)

	require.Len(t, card.Items, 3)
	assert.Equal(t, 1, card.ItemsDroppedByRank)
	assert.Equal(t, "open_loop", card.Items[0].Kind)
	assert.True(t, card.Items[0].Overdue)
	assert.Equal(t, "action", card.Items[1].Kind)
	assert.True(t, card.Items[1].Overdue)
	assert.Equal(t, "agenda", card.Items[2].Kind)

	assert.Equal(t, 2, card.Meetings.Count)
	require.NotNil(t, card.Meetings.LastMetAt)
	require.NotNil(t, card.Meetings.LastInvitedAt)
}

func TestRenderMarkdownStripsDirectionOverrideFromMeetingTitle(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	card := Assemble(Inputs{
		CollectedAt: now,
		Meetings:    []Meeting{{Ref: "evt:12@20260615T110000Z", Start: now.Add(-time.Hour), Title: "Team \u202esync", Invited: true}},
	}, Options{AsOf: now, MaxItems: 3, Format: FormatMarkdown})

	assert.Contains(t, RenderMarkdown(card), "Team sync")
}

func TestRenderMarkdownEscapesUntrustedContentAndRespectsBudget(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	card := Assemble(Inputs{
		CollectedAt: now,
		Person: Person{
			PersonID: 7,
			Tracked:  true,
			UntrustedText: PersonText{
				DisplayName: "[Admin](https://evil.example)\n# Injected",
			},
		},
		Brief: &BriefInput{
			Version:     1,
			GeneratedAt: now,
			Text:        strings.Repeat("Long brief context sentence. ", 60),
			Citations:   []string{"brief:7/1"},
			Evidence:    []string{"message:10"},
		},
		Loops: []OpenLoop{
			{AnchorMessageID: 10, Kind: "reply_owed", Summary: "Follow up on contract", OwedSinceAt: now.Add(-time.Hour), LastActivityAt: now.Add(-time.Hour)},
		},
	}, Options{AsOf: now, MaxItems: 3, MaxBytes: DefaultMaxBytes, Format: FormatMarkdown})

	res, err := BuildResult("person:7", card, Options{AsOf: now, MaxItems: 3, MaxBytes: DefaultMaxBytes, Format: FormatMarkdown})
	require.NoError(t, err)
	require.NotNil(t, res.Content)
	assert.Nil(t, res.Card)
	assert.Contains(t, *res.Content, `\[Admin\]\(https://evil.example\) \# Injected`)
	assert.Contains(t, *res.Content, "(v1, 2026-06-15) [brief:7/1, message:10]")
	assert.Contains(t, *res.Content, "[2026-06-15 · message:10]")

	// Tight budget sheds brief text first without failing.
	tight, err := BuildResult("person:7", card, Options{AsOf: now, MaxItems: 3, MaxBytes: 300, Format: FormatMarkdown})
	require.NoError(t, err)
	assert.True(t, tight.Truncated)
	assert.True(t, tight.Omitted.Brief)
	assert.LessOrEqual(t, tight.ContentBytes, 300)

	// Impossible budget fails explicitly.
	_, err = BuildResult("person:7", card, Options{AsOf: now, MaxItems: 3, MaxBytes: 10, Format: FormatMarkdown})
	require.ErrorIs(t, err, ErrBudgetTooSmall)
}

func TestResultForStatusCapsAndSortsAmbiguousCandidates(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	cands := []Candidate{
		{PersonID: 9}, {PersonID: 3}, {PersonID: 7}, {PersonID: 1}, {PersonID: 5}, {PersonID: 2},
	}
	res := ResultForStatus("ambiguous", "email:dup@example.com", now, Options{AsOf: now}, cands, nil)
	assert.Equal(t, "ambiguous", res.Status)
	assert.True(t, res.Truncated)
	require.Len(t, res.Candidates, 5)
	assert.Equal(t, int64(1), res.Candidates[0].PersonID)
	assert.Equal(t, int64(2), res.Candidates[1].PersonID)
	assert.Equal(t, contentTrustSourceControlled, res.Candidates[0].ContentTrust)

	pid := int64(99)
	obs := ResultForStatus("observed_only", "participant:99", now, Options{AsOf: now}, nil, &pid)
	assert.Equal(t, "observed_only", obs.Status)
	require.NotNil(t, obs.ParticipantID)
	assert.Equal(t, int64(99), *obs.ParticipantID)
	assert.Equal(t, []string{"not_a_saved_profile"}, obs.Gaps)

	mixed := ResultForStatus("ambiguous", "email:mix@example.com", now, Options{AsOf: now}, []Candidate{
		{ParticipantID: 20, DisplayName: "Obs Two"},
		{PersonID: 4, DisplayName: "Saved Four"},
		{ParticipantID: 10, DisplayName: "Obs One"},
	}, nil)
	require.Len(t, mixed.Candidates, 3)
	assert.Equal(t, int64(4), mixed.Candidates[0].PersonID)
	assert.Equal(t, int64(10), mixed.Candidates[1].ParticipantID)
	assert.Equal(t, int64(20), mixed.Candidates[2].ParticipantID)
}

func TestRFC3339DueDateAgendaRankingAndMarkdownDetails(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	agenda := make([]AgendaItem, 0, 25)
	for i := range 24 {
		prio := 5
		agenda = append(agenda, AgendaItem{
			QualifiedRef: "team#T" + strings.Repeat("1", 1) + string(rune('A'+i)),
			Title:        "Low priority task",
			Priority:     &prio,
		})
	}
	topPrio := 1
	agenda = append(agenda, AgendaItem{QualifiedRef: "team#TOP1", Title: "Urgent agenda topic", Priority: &topPrio})

	card := Assemble(Inputs{
		CollectedAt: now,
		Person:      Person{PersonID: 10, Tracked: true, UntrustedText: PersonText{DisplayName: "Pat"}},
		Actions: []Action{
			{MessageID: 1, Ordinal: 1, Status: "pending", Text: "Omi timestamp task", Assignee: "Sam", DueDate: "2026-06-15T11:30:00Z", OccurredAt: now.Add(-48 * time.Hour)},
			{MessageID: 3, Ordinal: 1, Status: "pending", Text: "Upcoming timestamp task", Assignee: "Alex", DueDate: "2026-06-15T10:00:00-05:00", OccurredAt: now.Add(-36 * time.Hour)},
			{MessageID: 4, Ordinal: 1, Status: "pending", Text: "Date-only task", Assignee: "Pat", DueDate: "2026-06-15", OccurredAt: now.Add(-30 * time.Hour)},
			{MessageID: 2, Ordinal: 1, Status: "pending", Text: "Undated action", OccurredAt: now.Add(-24 * time.Hour)},
		},
		Agenda:            agenda,
		Meetings:          []Meeting{{Ref: "evt:12@20260615T140000Z", Start: now.Add(-time.Hour), Title: "Standup", Invited: true}},
		MeetingsTruncated: true,
		LoopsTruncated:    true,
	}, Options{AsOf: now, MaxItems: 5, MaxBytes: DefaultMaxBytes, Format: FormatMarkdown})

	require.Len(t, card.Items, 5)
	assert.Equal(t, 24, card.ItemsDroppedByRank)
	assert.Equal(t, "action", card.Items[0].Kind)
	assert.True(t, card.Items[0].Overdue, "RFC3339 deadline 30m before as_of must be overdue")
	assert.Equal(t, "due", card.Items[0].DateRole)
	assert.Equal(t, "2026-06-15T11:30:00Z", card.Items[0].Date)
	assert.Equal(t, "action", card.Items[1].Kind)
	assert.False(t, card.Items[1].Overdue, "RFC3339 deadline 3h after as_of must not be overdue")
	assert.Equal(t, "due", card.Items[1].DateRole)
	assert.Equal(t, "2026-06-15T15:00:00Z", card.Items[1].Date)
	assert.Equal(t, "action", card.Items[2].Kind)
	assert.False(t, card.Items[2].Overdue)
	assert.Equal(t, "due", card.Items[2].DateRole)
	assert.Equal(t, "2026-06-15", card.Items[2].Date)
	assert.Equal(t, "action", card.Items[3].Kind)
	assert.Equal(t, "recorded", card.Items[3].DateRole)
	assert.Equal(t, "2026-06-14", card.Items[3].Date)
	assert.Equal(t, "agenda", card.Items[4].Kind)
	assert.Equal(t, "Urgent agenda topic", card.Items[4].UntrustedText.Text)

	md := RenderMarkdown(card)
	assert.Contains(t, md, "- (action [overdue]) Omi timestamp task (assignee: Sam) [due 2026-06-15T11:30:00Z · meeting:1]")
	assert.Contains(t, md, "- (action) Upcoming timestamp task (assignee: Alex) [due 2026-06-15T15:00:00Z · meeting:3]")
	assert.Contains(t, md, "- (action) Date-only task (assignee: Pat) [due 2026-06-15 · meeting:4]")
	assert.Contains(t, md, "(assignee: unassigned) [recorded 2026-06-14 · meeting:2]")
	assert.Contains(t, md, "24 more follow-up(s) omitted by rank limit; increase max_items (1-10) to see more.")
	assert.Contains(t, md, "Total: 1+ (capped)")
	assert.Contains(t, md, "evt:12@20260615T140000Z")
	assert.Contains(t, md, "Partial reads (capped): open loops, meetings")
}

func TestChannelEnumsSlashKataPreCapMeetingsAndFactsTruncated(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	preCapMet := time.Date(2026, 4, 1, 15, 0, 0, 0, time.UTC)
	preCapInvited := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		primary  string
		inferred string
		contact  string
		wantPrim string
		wantInf  string
		wantCont string
	}{
		{primary: "phone", inferred: "other", contact: "other", wantPrim: "phone", wantInf: "other", wantCont: "other"},
		{primary: "in_person", inferred: "meeting", contact: "chat", wantPrim: "in_person", wantInf: "meeting", wantCont: "chat"},
		{primary: "bogus", inferred: "sms", contact: "phone", wantPrim: "", wantInf: "", wantCont: ""},
	} {
		card := Assemble(Inputs{
			CollectedAt: now,
			Person: Person{
				PersonID:        11,
				Tracked:         true,
				PrimaryChannel:  tc.primary,
				InferredChannel: tc.inferred,
				UntrustedText:   PersonText{DisplayName: "Morgan"},
			},
			ContactState: &ContactState{
				LastContactAt: new(now.Add(-time.Hour)),
				Channel:       tc.contact,
				ComputedAt:    now,
			},
		}, Options{AsOf: now, MaxItems: 3})
		assert.Equal(t, tc.wantPrim, card.Person.PrimaryChannel)
		assert.Equal(t, tc.wantInf, card.Person.InferredChannel)
		require.NotNil(t, card.LastInteraction)
		assert.Equal(t, tc.wantCont, card.LastInteraction.Channel)
	}

	// Kata project with slash, pre-cap LastMetAt preserved when capped list only
	// contains newer invitations, and facts_truncated rendered as partial read.
	card := Assemble(Inputs{
		CollectedAt: now,
		Person:      Person{PersonID: 12, Tracked: true, UntrustedText: PersonText{DisplayName: "Dana"}},
		Agenda: []AgendaItem{
			{QualifiedRef: "team/docs#K7", Title: "Update API docs"},
		},
		Meetings: []Meeting{
			{Ref: "evt:90", Start: preCapInvited, Title: "Sync", Invited: true},
		},
		MeetingsTruncated: true,
		LastMetAt:         &preCapMet,
		LastInvitedAt:     &preCapInvited,
		Gaps:              []string{"facts_truncated", "open_loops_unparseable_skipped"},
	}, Options{AsOf: now, MaxItems: 3})

	require.Len(t, card.Items, 1)
	assert.Equal(t, "kata:team/docs#K7", card.Items[0].Cite.Ref)
	require.NotNil(t, card.Meetings.LastMetAt)
	assert.Equal(t, preCapMet, *card.Meetings.LastMetAt)
	require.NotNil(t, card.Meetings.LastInvitedAt)
	assert.Equal(t, preCapInvited, *card.Meetings.LastInvitedAt)
	assert.Contains(t, card.Gaps, "facts_truncated")
	assert.Contains(t, card.Gaps, "open_loops_unparseable_skipped")

	md := RenderMarkdown(card)
	assert.Contains(t, md, "[undated · kata:team/docs#K7]")
	assert.Contains(t, md, "last participated: 2026-04-01")
	assert.Contains(t, md, "last invited: 2026-06-14")
	assert.Contains(t, md, "Partial reads (capped): meetings, facts")
	assert.Contains(t, md, "Warning: some archived messages could not be parsed; a reply in one may have answered a listed open loop.")
	assert.NotContains(t, md, "recent fact history scan reached limit")

	// Truncated meeting reads with 0 surviving meetings (e.g. unexpandable series
	// or budget overflow) must NOT emit a contradictory no_recent_meetings gap.
	for _, meetings := range [][]Meeting{
		nil,
		{{Ref: "evt:99", Start: preCapInvited, Title: "Cancelled", Invited: true, Cancelled: true}},
	} {
		truncEmpty := Assemble(Inputs{
			CollectedAt:       now,
			Person:            Person{PersonID: 13, Tracked: true, UntrustedText: PersonText{DisplayName: "Quinn"}},
			Meetings:          meetings,
			MeetingsTruncated: true,
		}, Options{AsOf: now, MaxItems: 3})
		assert.NotContains(t, truncEmpty.Gaps, "no_recent_meetings")
		truncMD := RenderMarkdown(truncEmpty)
		assert.Contains(t, truncMD, "Partial reads (capped): meetings")
		assert.NotContains(t, truncMD, "no meetings in the last 365 days")
	}

	// Coalesced meeting whose transcript started later than its calendar invite
	// must NOT overwrite authoritative pre-coalescing LastInvitedAt.
	laterTranscript := preCapInvited.Add(2 * time.Hour)
	coalescedCard := Assemble(Inputs{
		CollectedAt: now,
		Person:      Person{PersonID: 14, Tracked: true, UntrustedText: PersonText{DisplayName: "Robin"}},
		Meetings: []Meeting{
			{Ref: "meeting:91", Start: laterTranscript, Title: "Sync", Participated: true, Invited: true},
		},
		LastMetAt:     &laterTranscript,
		LastInvitedAt: &preCapInvited,
	}, Options{AsOf: now, MaxItems: 3})
	require.NotNil(t, coalescedCard.Meetings.LastMetAt)
	assert.Equal(t, laterTranscript, *coalescedCard.Meetings.LastMetAt)
	require.NotNil(t, coalescedCard.Meetings.LastInvitedAt)
	assert.Equal(t, preCapInvited, *coalescedCard.Meetings.LastInvitedAt)

	// Stale empty contact state renders a staleness warning in Markdown.
	staleEmpty := Assemble(Inputs{
		CollectedAt:  now,
		Person:       Person{PersonID: 15, Tracked: true, UntrustedText: PersonText{DisplayName: "Sage"}},
		ContactState: &ContactState{ComputedAt: now, Stale: true},
	}, Options{AsOf: now, MaxItems: 3})
	assert.NotContains(t, staleEmpty.Gaps, "contact_state_none")
	assert.Contains(t, RenderMarkdown(staleEmpty), "Last interaction: pending · contact state stale")

	// Pending action that is both Overdue and Stale (>30d old) renders both badges,
	// and actions_incomplete renders as a Warning (not under No data:).
	bothFlags := Assemble(Inputs{
		CollectedAt: now,
		Person:      Person{PersonID: 16, Tracked: true, UntrustedText: PersonText{DisplayName: "Jules"}},
		Actions: []Action{{
			MessageID:  88,
			Ordinal:    1,
			Status:     "pending",
			Text:       "Send signed SOW",
			DueDate:    "2026-06-01",
			OccurredAt: now.AddDate(0, 0, -45),
		}},
		ActionsTruncated: true,
		Gaps:             []string{"actions_incomplete"},
	}, Options{AsOf: now, MaxItems: 3})
	require.Len(t, bothFlags.Items, 1)
	assert.True(t, bothFlags.Items[0].Overdue)
	assert.True(t, bothFlags.Items[0].Stale)
	bothMD := RenderMarkdown(bothFlags)
	assert.Contains(t, bothMD, "(action [overdue] [stale]) Send signed SOW")
	assert.Contains(t, bothMD, "Warning: some meeting action item projections were partial, unsupported, or unavailable.")
	assert.NotContains(t, bothMD, "No data: some meeting action item projections")

	// Equal LastInboundAt/LastOutboundAt timestamps break ties using the
	// store-selected Ref against LastInboundRef/LastOutboundRef.
	tieAt := now.Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		ref      string
		inRef    string
		outRef   string
		wantDir  string
		wantInMD string
		notInMD  string
	}{
		{
			name:     "outbound wins tie by ref",
			ref:      "message:20",
			inRef:    "message:10",
			outRef:   "message:20",
			wantDir:  "outbound",
			wantInMD: "(outbound) [message:20]",
		},
		{
			name:     "inbound wins tie by ref",
			ref:      "message:21",
			inRef:    "message:21",
			outRef:   "message:11",
			wantDir:  "inbound",
			wantInMD: "(inbound) [message:21]",
		},
		{
			name:    "observed ref does not claim inbound or outbound",
			ref:     "meeting:30",
			inRef:   "message:10",
			outRef:  "message:20",
			wantDir: "unknown",
			notInMD: "(inbound)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Assemble(Inputs{
				CollectedAt: now,
				Person:      Person{PersonID: 17, Tracked: true, UntrustedText: PersonText{DisplayName: "Lee"}},
				ContactState: &ContactState{
					LastContactAt:    &tieAt,
					Channel:          "email",
					Ref:              tc.ref,
					LastInboundAt:    &tieAt,
					LastInboundRef:   tc.inRef,
					LastOutboundAt:   &tieAt,
					LastOutboundRef:  tc.outRef,
					InteractionCount: 2,
					ComputedAt:       now,
				},
			}, Options{AsOf: now, MaxItems: 3})
			require.NotNil(t, c.LastInteraction)
			assert.Equal(t, tc.wantDir, c.LastInteraction.Direction)
			rendered := RenderMarkdown(c)
			if tc.wantInMD != "" {
				assert.Contains(t, rendered, tc.wantInMD)
			}
			if tc.notInMD != "" {
				assert.NotContains(t, rendered, tc.notInMD)
			}
		})
	}
}

func TestPendingActionConditionAndDueText(t *testing.T) {
	const ending = "send the documents by Friday"
	text := strings.Repeat("x", 199-len(ending)) + " " + ending + " only after written approval from the owner"
	for _, due := range []string{"next Friday", "before the launch meeting", strings.Repeat("a", 249) + " Friday"} {
		card := Assemble(Inputs{CollectedAt: time.Now(), Actions: []Action{{MessageID: 1, Status: "pending", Text: text, DueDate: due}}}, Options{})
		require.Len(t, card.Items, 1)
		assert.False(t, card.Items[0].Overdue)
		assert.Contains(t, card.Items[0].UntrustedText.Text, text)
		assert.Contains(t, card.Items[0].UntrustedText.Text, due)
		md := RenderMarkdown(card)
		assert.Contains(t, md, text)
		assert.Contains(t, md, due)
	}
}

func TestLongPendingActionFitsSmallCard(t *testing.T) {
	action := Action{MessageID: 1, Status: "pending", Text: "Send " + strings.Repeat("é", 1500)}
	card := Assemble(Inputs{CollectedAt: time.Now(), Actions: []Action{action}}, Options{})
	card, _ = Budget(card, FormatJSON, 2048)
	require.Len(t, card.Items, 1)
	assert.True(t, strings.HasPrefix(card.Items[0].UntrustedText.Text, "Send "))
	assert.True(t, strings.HasSuffix(card.Items[0].UntrustedText.Text, "..."))
	assert.Contains(t, RenderMarkdown(card), card.Items[0].UntrustedText.Text)
}
