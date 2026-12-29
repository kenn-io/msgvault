package api

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGetPersonCardResolutionAndFormats(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	mustPart := func(email, displayName string) int64 {
		id, err := st.EnsureParticipantContext(ctx, email, displayName, "example.com")
		require.NoError(t, err)
		return id
	}

	partID := mustPart("alex@example.com", "Alex Rivera")
	person, _, err := st.CreatePersonFromParticipantContext(ctx, partID)
	require.NoError(t, err)
	name := "Alex Rivera"
	_, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, &name)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "Alex@Example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)

	// Private note must be excluded from person cards.
	_, err = st.AppendPersonNoteContext(ctx, store.PersonNoteAppendInput{
		PersonID: person.ID,
		Text:     "TOP SECRET PRIVATE NOTE",
		Source:   store.ProvenanceUser,
	})
	require.NoError(t, err)

	obsPartID := mustPart("observed@example.com", "Observed Contact")

	// Ambiguous email shared across two durable people.
	dup1 := mustPart("dup1@example.com", "Dup One")
	pDup1, _, err := st.CreatePersonFromParticipantContext(ctx, dup1)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, pDup1.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "shared@example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	dup2 := mustPart("dup2@example.com", "Dup Two")
	pDup2, _, err := st.CreatePersonFromParticipantContext(ctx, dup2)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, pDup2.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "shared@example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)

	getCard := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	// JSON format by person:<id>
	rec := getCard(fmt.Sprintf("/api/v1/people/person:%d/card", person.ID))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.NotContains(t, rec.Body.String(), "TOP SECRET PRIVATE NOTE")

	var result personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	assert.Equal(t, "ok", result.Status)
	assert.Equal(t, personcard.FormatJSON, result.Format)
	require.NotNil(t, result.Card)
	assert.Nil(t, result.Content)
	assert.Equal(t, person.ID, result.Card.Person.PersonID)
	assert.Equal(t, "Alex Rivera", result.Card.Person.UntrustedText.DisplayName)
	assert.Equal(t, []string{"alex@example.com"}, result.Card.Person.Emails)
	assert.Equal(t, []string{"sensitive_attributes", "notes", "media"}, result.Card.Excluded)

	// Markdown format by email:<addr>
	rec = getCard("/api/v1/people/email:alex@example.com/card?format=markdown")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var mdResult personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &mdResult))
	assert.Equal(t, "ok", mdResult.Status)
	assert.Equal(t, personcard.FormatMarkdown, mdResult.Format)
	assert.Nil(t, mdResult.Card)
	require.NotNil(t, mdResult.Content)
	assert.Contains(t, *mdResult.Content, "# Alex Rivera")
	assert.NotContains(t, *mdResult.Content, "TOP SECRET PRIVATE NOTE")

	// Participant bound to person resolves to ok.
	rec = getCard(fmt.Sprintf("/api/v1/people/participant:%d/card", partID))
	require.Equal(t, http.StatusOK, rec.Code)
	var partResult personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &partResult))
	assert.Equal(t, "ok", partResult.Status)
	require.NotNil(t, partResult.Card)
	assert.Equal(t, person.ID, partResult.Card.Person.PersonID)

	// Observed-only participant and email do not create contacts.
	for _, path := range []string{
		fmt.Sprintf("/api/v1/people/participant:%d/card", obsPartID),
		"/api/v1/people/email:observed@example.com/card",
	} {
		rec = getCard(path)
		require.Equal(t, http.StatusOK, rec.Code)
		var obs personcard.PersonCardResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &obs))
		assert.Equal(t, "observed_only", obs.Status)
		require.NotNil(t, obs.ParticipantID)
		assert.Equal(t, obsPartID, *obs.ParticipantID)
		assert.Equal(t, []string{"not_a_saved_profile"}, obs.Gaps)
	}

	// Ambiguous email returns sorted candidates.
	rec = getCard("/api/v1/people/email:shared@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code)
	var amb personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &amb))
	assert.Equal(t, "ambiguous", amb.Status)
	require.Len(t, amb.Candidates, 2)
	assert.Equal(t, pDup1.ID, amb.Candidates[0].PersonID)
	assert.Equal(t, pDup2.ID, amb.Candidates[1].PersonID)

	// Unknown email returns status=unknown.
	rec = getCard("/api/v1/people/email:missing@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code)
	var unk personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unk))
	assert.Equal(t, "unknown", unk.Status)
	assert.Equal(t, []string{"not_in_archive"}, unk.Gaps)

	// Promoted participant with NO saved email contact point must still resolve
	// by email:<addr> and match calendar invitations via linked participant email.
	promotedOnlyPart := mustPart("promoted@example.com", "Promoted Only")
	promotedPerson, _, err := st.CreatePersonFromParticipantContext(ctx, promotedOnlyPart)
	require.NoError(t, err)
	src, err := st.GetOrCreateSourceContext(ctx, "gcal", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-cal-promo", "Calendar")
	require.NoError(t, err)
	meetAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	var evtID int64
	err = st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-promo-1', 'calendar_event', 'Promoted Sync', ?)
		RETURNING id`), src.ID, convID, meetAt).Scan(&evtID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-promo', 'pevt-promo', 'single', 'confirmed', ?, ?, 'UTC', 'UTC')`),
		evtID, meetAt, meetAt.Add(time.Hour))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'promoted@example.com', 'Promoted Only', 'attendee', 'accepted')`), evtID)
	require.NoError(t, err)

	rec = getCard("/api/v1/people/email:promoted@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var promotedResult personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &promotedResult))
	assert.Equal(t, "ok", promotedResult.Status)
	require.NotNil(t, promotedResult.Card)
	assert.Equal(t, promotedPerson.ID, promotedResult.Card.Person.PersonID)
	assert.Equal(t, 1, promotedResult.Card.Meetings.Count)

	// Shared email across two promoted participants with saved profiles but NO
	// saved contact points must return status=ambiguous with sorted candidates.
	ambPart1 := mustPart("shared-promoted@example.com", "Shared Promoted One")
	ambPerson1, _, err := st.CreatePersonFromParticipantContext(ctx, ambPart1)
	require.NoError(t, err)
	ambPart2 := mustPart("alt-promoted@example.com", "Shared Promoted Two")
	ambPerson2, _, err := st.CreatePersonFromParticipantContext(ctx, ambPart2)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value, is_primary)
		VALUES (?, 'email', 'Shared-Promoted@Example.com', FALSE)`), ambPart2)
	require.NoError(t, err)

	rec = getCard("/api/v1/people/email:shared-promoted@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ambPromoted personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ambPromoted))
	assert.Equal(t, "ambiguous", ambPromoted.Status)
	require.Len(t, ambPromoted.Candidates, 2)
	assert.Equal(t, ambPerson1.ID, ambPromoted.Candidates[0].PersonID)
	assert.Equal(t, ambPerson2.ID, ambPromoted.Candidates[1].PersonID)

	// Saved contact on person A + bound participant on person B must be ambiguous, not ok for A.
	disagreeA := mustPart("disagree-a@example.com", "Disagree A")
	pDisagreeA, _, err := st.CreatePersonFromParticipantContext(ctx, disagreeA)
	require.NoError(t, err)
	// B exists first; promoting it after A's address is saved would attach it to A.
	disagreeB := mustPart("disagree@example.com", "Disagree B")
	pDisagreeB, _, err := st.CreatePersonFromParticipantContext(ctx, disagreeB)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, pDisagreeA.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "disagree@example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)

	rec = getCard("/api/v1/people/email:disagree@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var disagreeRes personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &disagreeRes))
	assert.Equal(t, "ambiguous", disagreeRes.Status)
	require.Len(t, disagreeRes.Candidates, 2)
	assert.Equal(t, pDisagreeA.ID, disagreeRes.Candidates[0].PersonID)
	assert.Equal(t, pDisagreeB.ID, disagreeRes.Candidates[1].PersonID)

	// Unrelated unbound participants sharing an email must return ambiguous participant candidates.
	unlinked1 := mustPart("unlinked-pair@example.com", "Unlinked One")
	unlinked2 := mustPart("unlinked-other@example.com", "Unlinked Two")
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value, is_primary)
		VALUES (?, 'email', 'Unlinked-Pair@Example.com', FALSE)`), unlinked2)
	require.NoError(t, err)

	rec = getCard("/api/v1/people/email:unlinked-pair@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var unlinkedRes personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &unlinkedRes))
	assert.Equal(t, "ambiguous", unlinkedRes.Status)
	require.Len(t, unlinkedRes.Candidates, 2)
	assert.Equal(t, unlinked1, unlinkedRes.Candidates[0].ParticipantID)
	assert.Equal(t, unlinked2, unlinkedRes.Candidates[1].ParticipantID)

	// Saved person whose email exists only in a current participant contact
	// observation must resolve by email AND match calendar invitations for it.
	obsOnlyPart := mustPart("obs-matrix-handle@matrix.example", "Obs Invite")
	obsOnlyPerson, _, err := st.CreatePersonFromParticipantContext(ctx, obsOnlyPart)
	require.NoError(t, err)
	_, err = st.RecordContactObservationContext(ctx, obsOnlyPart, store.ParticipantContactObservationInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "Observed-Invite@Example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	var obsEvtID int64
	err = st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-obs-1', 'calendar_event', 'Observed Email Sync', ?)
		RETURNING id`), src.ID, convID, meetAt).Scan(&obsEvtID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-obs', 'pevt-obs', 'single', 'confirmed', ?, ?, 'UTC', 'UTC')`),
		obsEvtID, meetAt, meetAt.Add(time.Hour))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'observed-invite@example.com', 'Obs Invite', 'attendee', 'accepted')`), obsEvtID)
	require.NoError(t, err)

	rec = getCard("/api/v1/people/email:observed-invite@example.com/card")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var obsInviteRes personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &obsInviteRes))
	assert.Equal(t, "ok", obsInviteRes.Status)
	require.NotNil(t, obsInviteRes.Card)
	assert.Equal(t, obsOnlyPerson.ID, obsInviteRes.Card.Person.PersonID)
	assert.Equal(t, 1, obsInviteRes.Card.Meetings.Count)
	assert.NotContains(t, obsInviteRes.Gaps, "no_recent_meetings")

	// An address that also belongs to somebody else says nothing about invitations.
	claimant := mustPart("claimant@example.org", "Claimant")
	claimantPerson, _, err := st.CreatePersonFromParticipantContext(ctx, claimant)
	require.NoError(t, err)
	_, err = st.RecordContactObservationContext(ctx, claimant, store.ParticipantContactObservationInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "promoted@example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	for id, want := range map[int64]int{claimantPerson.ID: 0, promotedPerson.ID: 1} {
		rec = getCard(fmt.Sprintf("/api/v1/people/person:%d/card", id))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var claimed personcard.PersonCardResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &claimed))
		require.NotNil(t, claimed.Card)
		assert.Equal(t, want, claimed.Card.Meetings.Count)
	}

	// Missing durable person ID returns 404.
	rec = getCard("/api/v1/people/person:999999/card")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Invalid parameters return 400.
	for _, bad := range []string{
		"/api/v1/people/bad-ref/card",
		fmt.Sprintf("/api/v1/people/%d/card?max_items=0", person.ID),
		fmt.Sprintf("/api/v1/people/%d/card?max_bytes=100", person.ID),
		fmt.Sprintf("/api/v1/people/%d/card?format=xml", person.ID),
		fmt.Sprintf("/api/v1/people/%d/card?as_of=not-a-date", person.ID),
	} {
		rec = getCard(bad)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "path=%s", bad)
	}
}

func TestGetPersonCardRejectsDelegatedAndRemoteCredentials(t *testing.T) {
	srv, grants := newTestServerWithAgentGrants(t)
	_, token, _, err := grants.Issue(
		"delegated-reader",
		[]agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionCalendarEventRead},
		[]agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "owner@example.com"}},
		time.Now().Add(time.Hour),
	)
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/people/person:1/card", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "delegated token must not read person cards")

	remote := newRemoteClientFixture(t, true)
	rec = remote.do(t, remoteClientTestReaderKey, http.MethodGet, "/api/v1/people/person:1/card", "")
	assert.Equal(t, http.StatusForbidden, rec.Code, "remote client must not read person cards")
}

func TestGetPersonCardPaginatesFactDecisionsAndReportsScanLimit(t *testing.T) {
	origPageSize := personCardFactDecisionPageSize
	origMaxPages := personCardFactDecisionMaxPages
	t.Cleanup(func() {
		personCardFactDecisionPageSize = origPageSize
		personCardFactDecisionMaxPages = origMaxPages
	})

	st := testutil.NewTestStore(t)
	personID, targets := apitest.SeedPersonFactTargets(t, st)
	apitest.ApplyPersonFactGeneration(t, st, personID, targets[store.AttributeSlugPrimaryChannel], "first", `"chat"`)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	target := targets[store.AttributeSlugPrimaryChannel]

	// Save one non-sensitive fact change ("phone"), then record 4 newer
	// retained decisions on top of it.
	apitest.ApplyPersonFactGeneration(t, st, personID, target, "saved-phone", `"phone"`)
	for i := range 4 {
		apitest.ApplyPersonFactGeneration(t, st, personID, target, fmt.Sprintf("retained-%d", i), `"phone"`)
	}
	allDecisions, err := st.ListPersonFactDecisionsContext(t.Context(), personID, personfacts.DecisionFilter{Limit: 100})
	require.NoError(t, err)
	require.Greater(t, len(allDecisions), 4)

	// With page size 2 and enough pages to cover all decisions, pagination
	// crosses multiple pages, recovers the older saved "phone" change, and
	// does NOT mark facts_truncated.
	personCardFactDecisionPageSize = 2
	personCardFactDecisionMaxPages = (len(allDecisions) + 1) / 2
	rec := apitest.DoRequest(t, srv.Router(), http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card", personID), nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var full personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &full))
	require.NotNil(t, full.Card)
	assert.Equal(t, "phone", full.Card.Person.PrimaryChannel)
	assert.NotContains(t, full.Gaps, "facts_truncated")
	assert.True(t, func() bool {
		for _, item := range full.Card.Items {
			if item.Kind == "fact" && item.UntrustedText.Text == "phone" {
				return true
			}
		}
		return false
	}(), "saved non-sensitive fact change must survive pagination past newer retained decisions")

	// With page size 2 and max pages 1 (bound=2 < len(allDecisions)), the scan
	// reaches its page limit before seeing all decisions and records facts_truncated.
	personCardFactDecisionPageSize = 2
	personCardFactDecisionMaxPages = 1
	rec = apitest.DoRequest(t, srv.Router(), http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card", personID), nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var capped personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &capped))
	assert.Contains(t, capped.Gaps, "facts_truncated")
}

func TestPersonCardBriefSweepEvidenceRefAndStaleEmptyContactState(t *testing.T) {
	convRef, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane:      peoplesweep.SourceConversationText,
		SourceID:        1,
		MessageID:       101,
		SourceMessageID: "msg-101",
		SpanStart:       0,
		SpanEnd:         10,
	})
	require.NoError(t, err)
	meetRef, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane:      peoplesweep.SourceMeetingText,
		SourceID:        1,
		MessageID:       202,
		SourceMessageID: "meet-202",
		SpanStart:       0,
		SpanEnd:         10,
	})
	require.NoError(t, err)
	assert.Equal(t, "message:101", personCardBriefEvidenceRef(convRef))
	assert.Equal(t, "meeting:202", personCardBriefEvidenceRef(meetRef))
	assert.Equal(t, "message:55", personCardBriefEvidenceRef("message:55"))

	// Unprojected message makes ContactStateContext return 0 interactions with
	// Stale=true; card must keep LastInteraction.ProjectionStale=true instead of
	// discarding it and emitting contact_state_none.
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	partID, err := st.EnsureParticipantContext(ctx, "stale@example.com", "Stale Contact", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, partID)
	require.NoError(t, err)
	src, err := st.GetOrCreateSourceContext(ctx, "gmail", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-stale", "Subject")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'msg-stale-1', 'email', ?, 'Hello', ?)`),
		src.ID, convID, partID, time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card", person.ID), nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var res personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.NotNil(t, res.Card)
	require.NotNil(t, res.Card.LastInteraction, "stale empty contact state must not be discarded")
	assert.True(t, res.Card.LastInteraction.ProjectionStale)
	assert.Nil(t, res.Card.LastInteraction.At)
	assert.NotContains(t, res.Gaps, "contact_state_none")
}

func TestPersonCardPrimaryChannelFallbackSlugAndIncompleteActionCoverage(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	partID, err := st.EnsureParticipantContext(ctx, "fallback@example.com", "Fallback User", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, partID)
	require.NoError(t, err)

	// Simulate a pre-existing custom attribute occupying slug "primary_channel"
	// while the system primary-channel attribute uses a fallback slug.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		UPDATE attribute_definitions SET slug = 'primary_channel_system'
		WHERE universal_id = ?`), store.AttributeUniversalIDPrimaryChannel)
	require.NoError(t, err)
	_, err = st.CreateAttributeDefinitionContext(ctx, store.AttributeDefinitionInput{
		UniversalID: "11111111-2222-4333-8444-555555555555",
		ObjectType:  store.AttributeObjectPerson,
		Slug:        store.AttributeSlugPrimaryChannel,
		Label:       "Custom Primary Channel",
		ValueType:   store.AttributeValueText,
		FieldType:   store.AttributeFieldText,
		Cardinality: store.AttributeCardinalitySingle,
		Ownership:   store.AttributeOwnershipUser,
		APIMutable:  true,
	})
	require.NoError(t, err)
	customVal := "email"
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID:       person.ID,
		DefinitionSlug: store.AttributeSlugPrimaryChannel,
		Value:          store.AttributeValue{Type: store.AttributeValueText, Text: &customVal},
		Source:         store.ProvenanceUser,
	})
	require.NoError(t, err)
	sysVal := "in_person"
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID:       person.ID,
		DefinitionSlug: "primary_channel_system",
		Value:          store.AttributeValue{Type: store.AttributeValueText, Text: &sysVal},
		Source:         store.ProvenanceUser,
	})
	require.NoError(t, err)

	// Add a meeting transcript with no valid meeting_json payload so
	// ListMeetingActionsContext reports unavailable/unsupported coverage.
	src, err := st.GetOrCreateSourceContext(ctx, "granola", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-unproj", "Unprojected Meeting")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-unproj-1', 'meeting_transcript', ?, 'Unprojected Meeting', ?)`),
		src.ID, convID, partID, time.Now().UTC().Add(-2*time.Hour))
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card", person.ID), nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var res personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.NotNil(t, res.Card)
	assert.Equal(t, "in_person", res.Card.Person.PrimaryChannel, "must resolve system primary channel by universal_id, not custom slug")
	assert.True(t, res.Card.Coverage.ActionsTruncated, "unavailable/unsupported meeting action coverage must flag actions_truncated")
	assert.Contains(t, res.Gaps, "actions_incomplete")
}

func TestPersonCardLastInteractionDirectionUsesSelectedRefOnTimestampTie(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	require.NoError(t, f.Store.AddAccountIdentity(f.Source.ID, "owner@example.com", "manual"))
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	counterpart := f.EnsureParticipant("tie@example.com", "Tie Contact", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(counterpart)
	require.NoError(t, err)

	// Inbound message inserted first (lower ID), outbound reply inserted second
	// (higher ID) with the exact same timestamp. The store selects the outbound
	// message as LastContactRef, so the card must report "outbound", not "inbound".
	sameTime := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	inboundID := f.NewMessage().
		WithSourceMessageID("tie-inbound").
		WithSentAt(sameTime).
		Create(t, f.Store)
	require.NoError(t, f.Store.ReplaceMessageRecipients(inboundID, "from", []int64{counterpart}, []string{"Tie Contact"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(inboundID, "to", []int64{owner}, []string{"Owner"}))

	outboundID := f.NewMessage().
		WithSourceMessageID("tie-outbound").
		WithSentAt(sameTime).
		Create(t, f.Store)
	require.Greater(t, outboundID, inboundID)
	require.NoError(t, f.Store.ReplaceMessageRecipients(outboundID, "from", []int64{owner}, []string{"Owner"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(outboundID, "to", []int64{counterpart}, []string{"Tie Contact"}))

	projector, err := activity.NewProjector(f.Store, activity.Options{
		Timezone: "UTC", BatchSize: 10, MaxDirectCounterparts: 25,
	})
	require.NoError(t, err)
	_, err = projector.RunOnce(ctx)
	require.NoError(t, err)

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, f.Store, nil, testLogger())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card", person.ID), nil)
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var res personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.NotNil(t, res.Card)
	require.NotNil(t, res.Card.LastInteraction)
	assert.Equal(t, fmt.Sprintf("message:%d", outboundID), res.Card.LastInteraction.Ref)
	assert.Equal(t, "outbound", res.Card.LastInteraction.Direction)

	mdReq := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/people/person:%d/card?format=markdown", person.ID), nil)
	mdRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(mdRec, mdReq)
	require.Equal(t, http.StatusOK, mdRec.Code, mdRec.Body.String())
	var mdRes personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(mdRec.Body.Bytes(), &mdRes))
	require.NotNil(t, mdRes.Content)
	assert.Contains(t, *mdRes.Content, fmt.Sprintf("(outbound) [message:%d]", outboundID))
}

func TestPersonCardSameNameAssignees(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{}, st, nil, testLogger())
	src, err := st.GetOrCreateSourceContext(ctx, "meeting_import", "owner@example.org")
	require.NoError(t, err)
	id, err := st.EnsureParticipantContext(ctx, "owner@example.org", "Owner", "example.org")
	require.NoError(t, err)
	for _, email := range []string{"east@example.org", "west@example.org"} {
		_, err = st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: src.ID, SourceMessageID: email, MessageType: "meeting_transcript", SenderID: sql.NullInt64{Int64: id, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: email, ConversationType: "meeting"},
			RawFormat:    "meeting_json",
			RawMIME:      []byte(fmt.Sprintf(`{"attendees":[{"name":"Alex","email":"east@example.org"},{"name":"Alex","email":"west@example.org"}],"action_items":[{"title":"Send recap","status":"pending","assignee_name":"Alex","assignee_email":%q}]}`, email)),
		})
		require.NoError(t, err)
	}
	var in personcard.Inputs
	srv.gatherPersonCardActions(ctx, &store.Person{ParticipantIDs: []int64{id}}, &in)
	card := personcard.Assemble(in, personcard.Options{})
	require.Len(t, card.Items, 2)
	var owners []string
	for _, item := range card.Items {
		owners = append(owners, item.UntrustedText.Assignee)
	}
	assert.ElementsMatch(t, []string{"Alex <east@example.org>", "Alex <west@example.org>"}, owners)
	md := personcard.RenderMarkdown(card)
	assert.Contains(t, md, "east@example.org")
	assert.Contains(t, md, "west@example.org")
}
