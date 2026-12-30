package api

import (
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestWhoKnowsTokenMatching(t *testing.T) {
	assert := assert.New(t)
	assert.True(whoKnowsMatches("kubernetes networking", "Kubernetes"))
	assert.True(whoKnowsMatches("Straße", "strasse"))
	assert.True(whoKnowsMatches("C++ templates", "c++"))
	assert.False(whoKnowsMatches("C++", "C"))
	assert.False(whoKnowsCovers("sales", "sales tax filing"))
	assert.True(whoKnowsCovers("sales tax filing", "sales tax"))
}

func TestRankWhoKnowsAppliesRecencyConversationDiminishingOneWayAndBoost(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	recent := now
	halfLifeAgo := now.AddDate(0, 0, -180)
	ancient := now.AddDate(-5, 0, 0)

	candidates := []whoKnowsCandidate{
		{
			// Two conversations, recent + half-life decay, plus declared boost.
			personID: 10, displayName: "Alice",
			askMeAbout: []string{"kubernetes"},
			messages: []whoKnowsAuthored{
				{conversationID: 1, citation: WhoKnowsCitation{MessageID: 1, SentAt: &recent, MessageType: "email"}},
				{conversationID: 1, citation: WhoKnowsCitation{MessageID: 2, SentAt: &recent, MessageType: "email"}},
				{conversationID: 2, citation: WhoKnowsCitation{MessageID: 3, SentAt: &halfLifeAgo, MessageType: "email"}},
			},
		},
		{
			// Declared-only saved person.
			personID: 20, displayName: "Bob",
			askMeAbout: []string{"kubernetes networking"},
		},
		{
			// One-way email sender: capped to best single message despite 3 messages.
			participantID: 30, displayName: "Vendor", emailAddress: "sales@vendor.example.test",
			oneWay: true,
			messages: []whoKnowsAuthored{
				{conversationID: 3, citation: WhoKnowsCitation{MessageID: 4, SentAt: &ancient, MessageType: "email"}},
				{conversationID: 4, citation: WhoKnowsCitation{MessageID: 5, SentAt: &recent, MessageType: "email"}},
				{conversationID: 5, citation: WhoKnowsCitation{MessageID: 6, SentAt: &recent, MessageType: "email"}},
			},
		},
	}

	people, contacts := rankWhoKnows(candidates, 10, 2, now)
	require.Len(people, 2)
	assert.Equal(int64(10), people[0].PersonID)
	assert.Equal(1, people[0].Rank)
	// conv 1: 1.0 + 0.1*1.0 = 1.1; conv 2: 0.5 -> total 1.6 -> log1p(1.6) + 0.25
	assert.InDelta(math.Log1p(1.6), people[0].MessageScore, 1e-6)
	assert.InDelta(whoKnowsDeclaredBoost, people[0].DeclaredBoost, 1e-9)
	assert.Len(people[0].Citations, 2)

	assert.Equal(int64(20), people[1].PersonID)
	assert.Equal(2, people[1].Rank)
	assert.Zero(people[1].AuthoredMessages)
	assert.InDelta(whoKnowsDeclaredBoost, people[1].Score, 1e-9)
	assert.Empty(people[1].Citations)

	require.Len(contacts, 1)
	assert.Equal(int64(30), contacts[0].ParticipantID)
	assert.InDelta(math.Log1p(1.0), contacts[0].MessageScore, 1e-6)
}

func TestWhoKnowsHTTPValidationAndOwnerOnlyResults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))
	convID, err := st.EnsureConversation(ctx, src.ID, "c1", "Kubernetes")
	require.NoError(err)

	alicePID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(err)
	alice, _, err := st.CreatePersonFromParticipantContext(ctx, alicePID)
	require.NoError(err)
	askVal := "kubernetes"
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: alice.ID, DefinitionSlug: store.AttributeSlugAskMeAbout,
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &askVal}, Source: store.ProvenanceUser,
	})
	require.NoError(err)

	bobPID, err := st.EnsureParticipant("bob@example.test", "Bob Example", "example.test")
	require.NoError(err)
	sentAt := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)

	addMsg := func(key, subject, body string, sender int64) int64 {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: key, MessageType: "email",
			SenderID: sql.NullInt64{Int64: sender, Valid: true},
			Subject:  sql.NullString{String: subject, Valid: true},
			Snippet:  sql.NullString{String: body, Valid: true},
			SentAt:   sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(st.UpsertFTS(id, subject, body, "", "", ""))
		return id
	}
	aliceMsgID := addMsg("m1", "Kubernetes CNI setup", "kubernetes networking pod routes", alicePID)
	bobMsgID := addMsg("m2", "Kubernetes ingress", "kubernetes networking ingress", bobPID)

	reg := agentgrant.NewRegistry()
	_, agentSecret, _, err := reg.Issue(
		"scoped-agent",
		[]agentgrant.Permission{agentgrant.PermissionSearchRead},
		[]agentgrant.SourceRef{{ID: src.ID, Type: "gmail", Identifier: "owner@example.test"}},
		time.Time{},
	)
	require.NoError(err)

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "owner-secret"}},
		Store:  st,
		Engine: &querytest.MockEngine{},
		Logger: testLogger(),
	})
	srv.agentGrants = reg
	srv.clock = func() time.Time { return time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC) }

	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", "owner-secret")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	// Restricted agent tokens must be rejected on this owner-only route.
	agentReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/people/who-knows?topic=kubernetes", nil)
	agentReq.Header.Set(apiprotocol.AgentTokenHeader, agentSecret)
	agentRec := httptest.NewRecorder()
	srv.Router().ServeHTTP(agentRec, agentReq)
	assert.Equal(http.StatusUnauthorized, agentRec.Code, agentRec.Body.String())

	ok := get("/api/v1/people/who-knows?topic=kubernetes+networking")
	require.Equal(http.StatusOK, ok.Code, ok.Body.String())
	assert.Equal("no-store", ok.Header().Get("Cache-Control"))
	var body WhoKnowsResponse
	require.NoError(json.Unmarshal(ok.Body.Bytes(), &body))
	assert.Equal("kubernetes networking", body.Topic)
	assert.Empty(body.Limits)
	require.Len(body.People, 1)
	assert.Equal(alice.ID, body.People[0].PersonID)
	assert.Equal([]string{"kubernetes"}, body.People[0].AskMeAbout)
	require.Len(body.People[0].Citations, 1)
	assert.Equal(aliceMsgID, body.People[0].Citations[0].MessageID)
	require.Len(body.UnsavedContacts, 1)
	assert.Equal(bobPID, body.UnsavedContacts[0].ParticipantID)
	assert.Equal(bobMsgID, body.UnsavedContacts[0].Citations[0].MessageID)

	// Validation errors.
	for _, tc := range []struct {
		name string
		path string
		code string
	}{
		{"blank topic", "/api/v1/people/who-knows?topic=+++", "missing_free_text"},
		{"operator refused", "/api/v1/people/who-knows?topic=from:alice+kubernetes", "invalid_parameter"},
		{"negated word refused", "/api/v1/people/who-knows?topic=kubernetes+-networking", "invalid_parameter"},
		{"negated phrase refused", `/api/v1/people/who-knows?topic=kubernetes+-%22service+mesh%22`, "invalid_parameter"},
		{"limit out of range", "/api/v1/people/who-knows?topic=kubernetes&limit=51", "invalid_parameter"},
		{"evidence out of range", "/api/v1/people/who-knows?topic=kubernetes&evidence=0", "invalid_parameter"},
		{"after not before", "/api/v1/people/who-knows?topic=kubernetes&after=2026-08-01&before=2026-07-01", "invalid_parameter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := get(tc.path)
			require.Equal(http.StatusBadRequest, rec.Code, rec.Body.String())
			var errResp apiwire.ErrorResponse
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &errResp))
			assert.Equal(tc.code, errResp.Error)
		})
	}
}

func TestWhoKnowsSkipsRawBotChecksForUnmatchedDeclaredTopics(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	slackSrc, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, slackSrc.ID, "c1", "General")
	require.NoError(err)

	carolPID, err := st.EnsureParticipantByIdentifier("slack", "T1:U_CAROL", "Carol Chat")
	require.NoError(err)
	carol, _, err := st.CreatePersonFromParticipantContext(ctx, carolPID)
	require.NoError(err)
	topic := "kubernetes"
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: carol.ID, DefinitionSlug: store.AttributeSlugAskMeAbout,
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &topic}, Source: store.ProvenanceUser,
	})
	require.NoError(err)

	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID: convID, SourceID: slackSrc.ID, SourceMessageID: "s1", MessageType: "slack",
		SenderID: sql.NullInt64{Int64: carolPID, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, msgID, []byte(`{"type":"message","user":"U_CAROL","text":"hello"}`), "slack_json"))

	// Dropping message_raw guarantees any unnecessary raw-payload scan fails the request.
	_, err = st.DB().ExecContext(ctx, `DROP TABLE message_raw`)
	require.NoError(err)

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "owner-secret"}},
		Store:  st,
		Engine: &querytest.MockEngine{},
		Logger: testLogger(),
	})
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/people/who-knows?topic=rust", nil)
	req.Header.Set("X-Api-Key", "owner-secret")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(http.StatusOK, rec.Code, rec.Body.String())

	var body WhoKnowsResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Empty(body.People)
	assert.Empty(body.UnsavedContacts)
}

func TestWhoKnowsUsesFallbackDatesForRankingAndCitations(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))
	convID, err := st.EnsureConversation(ctx, src.ID, "c1", "Storage")
	require.NoError(err)

	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	alicePID, err := st.EnsureParticipant("alice@example.test", "Alice Recv", "example.test")
	require.NoError(err)
	bobPID, err := st.EnsureParticipant("bob@example.test", "Bob Undated", "example.test")
	require.NoError(err)

	addMsg := func(key string, sender int64, recv sql.NullTime) int64 {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: key, MessageType: "email",
			SenderID:   sql.NullInt64{Int64: sender, Valid: true},
			Subject:    sql.NullString{String: "Storage tuning", Valid: true},
			Snippet:    sql.NullString{String: "storage wal checkpoints", Valid: true},
			ReceivedAt: recv,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: "storage wal checkpoints", Valid: true}, sql.NullString{}))
		require.NoError(st.UpsertFTS(id, "Storage tuning", "storage wal checkpoints", "", "", ""))
		return id
	}

	addMsg("m-recv", alicePID, sql.NullTime{Time: now, Valid: true})
	addMsg("m-undated", bobPID, sql.NullTime{})

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "owner-secret"}},
		Store:  st,
		Engine: &querytest.MockEngine{},
		Logger: testLogger(),
	})
	srv.clock = func() time.Time { return now }

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/people/who-knows?topic=storage+checkpoints", nil)
	req.Header.Set("X-Api-Key", "owner-secret")
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, req)
	require.Equal(http.StatusOK, rec.Code, rec.Body.String())

	var body WhoKnowsResponse
	require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(body.UnsavedContacts, 2)
	assert.Equal(alicePID, body.UnsavedContacts[0].ParticipantID)
	assert.InDelta(math.Log1p(1.0), body.UnsavedContacts[0].MessageScore, 1e-6)
	require.Len(body.UnsavedContacts[0].Citations, 1)
	require.NotNil(body.UnsavedContacts[0].Citations[0].SentAt)
	assert.True(body.UnsavedContacts[0].Citations[0].SentAt.Equal(now))

	assert.Equal(bobPID, body.UnsavedContacts[1].ParticipantID)
	assert.InDelta(math.Log1p(whoKnowsRecencyFloor), body.UnsavedContacts[1].MessageScore, 1e-6)
	require.Len(body.UnsavedContacts[1].Citations, 1)
	assert.Nil(body.UnsavedContacts[1].Citations[0].SentAt)
}

func TestWhoKnowsPoolLooksPastSendersThatDoNotCount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "c1", "Kubernetes")
	require.NoError(err)
	addMsg := func(key, from string) int64 {
		sender, err := st.EnsureParticipant(from, "", "example.test")
		require.NoError(err)
		id, err := st.UpsertMessage(&store.Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: key, MessageType: "email",
			SenderID: sql.NullInt64{Int64: sender, Valid: true},
			SentAt:   sql.NullTime{Time: time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(err)
		return id
	}
	var ids []int64
	for _, key := range []string{"n1", "n2", "n3"} {
		ids = append(ids, addMsg(key, "noreply@example.test"))
	}
	// The owner never wrote to these senders, so each one's mail ranks once.
	alice, again := addMsg("a1", "alice@example.test"), addMsg("a2", "alice@example.test")
	bob := addMsg("b1", "bob@example.test")
	ids = append(ids, alice, again, bob, addMsg("c1", "carol@example.test"))

	kept, authors, err := whoKnowsPool(ctx, st, ids, nil, 2)
	require.NoError(err)
	assert.Equal(ids[:6], kept, "the pool stops at the message that fills it")
	var wrote []int64
	for _, c := range buildWhoKnowsCandidates(kept, authors) {
		for _, m := range c.messages {
			wrote = append(wrote, m.citation.MessageID)
		}
	}
	assert.Equal([]int64{alice, again, bob}, wrote)
}
