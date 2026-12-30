package store

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
)

func TestSearchTopicMessageIDsExcludesFromMeMeetingsAndAppliesDates(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-1", "Kubernetes")
	require.NoError(err)
	aliceID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(err)
	ownerID, err := st.EnsureParticipant("owner@example.test", "Owner Example", "example.test")
	require.NoError(err)

	addMsgWithEnvelope := func(srcMsgID, msgType, subject, body, fromAddr, toAddr, ccAddr string, senderID int64, fromMe bool, sentAt time.Time) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: srcMsgID,
			MessageType: msgType, SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			Subject: sql.NullString{String: subject, Valid: true},
			Snippet: sql.NullString{String: body, Valid: true},
			SentAt:  sql.NullTime{Time: sentAt, Valid: true}, IsFromMe: fromMe,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(st.UpsertFTS(id, subject, body, fromAddr, toAddr, ccAddr))
		return id
	}
	addMsg := func(srcMsgID, msgType, subject, body string, senderID int64, fromMe bool, sentAt time.Time) int64 {
		return addMsgWithEnvelope(srcMsgID, msgType, subject, body, "", "", "", senderID, fromMe, sentAt)
	}

	t1 := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	oldID := addMsg("m-old", "email", "kubernetes cluster notes", "kubernetes networking details", aliceID, false, t1)
	newID := addMsg("m-new", "email", "kubernetes ingress", "kubernetes networking update", aliceID, false, t2)
	addMsg("m-me", "email", "kubernetes self", "kubernetes networking from owner", ownerID, true, t2)
	addMsg("m-meeting", "meeting_transcript", "kubernetes sync", "kubernetes networking transcript", aliceID, false, t2)
	addMsg("m-cal", "calendar_event", "kubernetes invite", "kubernetes networking invite", aliceID, false, t2)
	synctechCallID := addMsg("m-synctech-call", MessageTypeSynctechCall, "Call incoming", "kubernetes networking 30 seconds", aliceID, false, t2)
	gvCallID := addMsg("m-gv-call", MessageTypeGoogleVoiceCall, "Call incoming", "kubernetes networking 45 seconds", aliceID, false, t2)
	threadID := addMsg("m-github", "github_thread", "kubernetes networking", "kubernetes networking issue closed", aliceID, false, t2)
	parcelID := addMsg("m-parcel", "parcel_event", "kubernetes networking", "kubernetes networking book delivered", aliceID, false, t2)
	smsID := addMsg("m-sms", "sms", "", "kubernetes networking text", aliceID, false, t2)
	// Envelope-only hit: sender/recipient addresses mention the topic, subject and body do not.
	addMsgWithEnvelope("m-envelope-only", "email", "Lunch plans", "See you at noon",
		"alice@kubernetes-networking.example.test", "kubernetes@networking.example.test", "cc@kubernetes.example.test",
		aliceID, false, t2)

	ids, total, usedFTS, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, nil, nil, 10)
	require.NoError(err)
	assert.True(usedFTS)
	assert.Equal(int64(3), total)
	assert.ElementsMatch([]int64{oldID, newID, smsID}, ids)

	// TopicAuthorsContext also excludes call logs while keeping authored SMS.
	authors, err := st.TopicAuthorsContext(ctx, []int64{synctechCallID, gvCallID, threadID, parcelID, smsID}, nil)
	require.NoError(err)
	assert.False(authors[synctechCallID].Counts)
	assert.False(authors[gvCallID].Counts)
	assert.False(authors[threadID].Counts)
	assert.False(authors[parcelID].Counts)
	assert.True(authors[smsID].Counts)

	// Pool truncation check with limit=1.
	capped, cappedTotal, _, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, nil, nil, 1)
	require.NoError(err)
	assert.Len(capped, 1)
	assert.Equal(int64(3), cappedTotal)

	// Date window check.
	after := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	windowed, winTotal, _, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, &after, nil, 10)
	require.NoError(err)
	assert.Equal(int64(2), winTotal)
	assert.ElementsMatch([]int64{newID, smsID}, windowed)

	// Dropping messages_fts falls back to subject/snippet on SQLite.
	if !st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(ctx, `DROP TABLE messages_fts`)
		require.NoError(err)
		fallbackIDs, fallbackTotal, fallbackFTS, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, nil, nil, 10)
		require.NoError(err)
		assert.False(fallbackFTS)
		assert.Equal(int64(3), fallbackTotal)
		assert.ElementsMatch([]int64{oldID, newID, smsID}, fallbackIDs)
	}
}

func TestSearchTopicMessageIDsDoesNotFallbackOnNonFTSErrors(t *testing.T) {
	st := openTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("SQLite-only FTS virtual table check")
	}
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-1", "Kubernetes")
	require.NoError(t, err)
	aliceID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&Message{
		ConversationID: convID, SourceID: src.ID, SourceMessageID: "m-1",
		MessageType: "email", SenderID: sql.NullInt64{Int64: aliceID, Valid: true},
		Subject: sql.NullString{String: "kubernetes networking", Valid: true},
		Snippet: sql.NullString{String: "kubernetes networking", Valid: true},
		SentAt:  sql.NullTime{Time: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(t, err)

	// Replace messages_fts with a plain table so MATCH fails with a non-missing-table
	// SQLite error while messages itself still has a matching row (so an erroneous
	// fallback to subject/snippet would succeed instead of returning an error).
	_, err = st.DB().ExecContext(ctx, `DROP TABLE messages_fts; CREATE TABLE messages_fts (rowid INTEGER)`)
	require.NoError(t, err)

	ids, total, usedFTS, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes"}, nil, nil, 10)
	require.Error(t, err)
	assert.Empty(t, ids)
	assert.Zero(t, total)
	assert.False(t, usedFTS)
	assert.Contains(t, err.Error(), "no such column: messages_fts")
}

func TestSearchTopicMessageIDsOrdersEqualRelevanceNewestFirst(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-recency", "Kubernetes")
	require.NoError(err)
	aliceID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(err)

	addEqualMsg := func(srcMsgID string, sentAt, receivedAt, internalDate sql.NullTime) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: srcMsgID,
			MessageType: "email", SenderID: sql.NullInt64{Int64: aliceID, Valid: true},
			Subject:      sql.NullString{String: "kubernetes networking", Valid: true},
			Snippet:      sql.NullString{String: "kubernetes networking notes", Valid: true},
			SentAt:       sentAt,
			ReceivedAt:   receivedAt,
			InternalDate: internalDate,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: "kubernetes networking notes", Valid: true}, sql.NullString{}))
		require.NoError(st.UpsertFTS(id, "kubernetes networking", "kubernetes networking notes", "", "", ""))
		return id
	}

	ts := func(year int, month time.Month, day int) sql.NullTime {
		return sql.NullTime{Time: time.Date(year, month, day, 10, 0, 0, 0, time.UTC), Valid: true}
	}

	// Insert newest first so m.id DESC opposes effective-date DESC, and mix
	// sent_at, received_at, and internal_date so fallback-aware ordering is required.
	newestReceivedID := addEqualMsg("m-1", sql.NullTime{}, ts(2026, 8, 1), sql.NullTime{})
	secondInternalID := addEqualMsg("m-2", sql.NullTime{}, sql.NullTime{}, ts(2026, 4, 1))
	thirdSentID := addEqualMsg("m-3", ts(2025, 6, 1), sql.NullTime{}, sql.NullTime{})
	addEqualMsg("m-4", ts(2025, 1, 1), sql.NullTime{}, sql.NullTime{})

	ids, total, usedFTS, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, nil, nil, 2)
	require.NoError(err)
	assert.True(usedFTS)
	assert.Equal(int64(4), total)
	assert.Equal([]int64{newestReceivedID, secondInternalID}, ids)

	ids3, _, _, err := st.SearchTopicMessageIDsContext(ctx, []string{"kubernetes", "networking"}, nil, nil, 3)
	require.NoError(err)
	assert.Equal([]int64{newestReceivedID, secondInternalID, thirdSentID}, ids3)
}

func TestTopicAuthorsResolvesPeopleClustersOwnerAutomationAndOneWay(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()
	mailSrc, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	slackSrc, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(mailSrc.ID, "owner@example.test", "manual"))

	ownerID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	ownerAliasID, err := st.EnsureParticipant("owner-alt@example.test", "Owner Alt", "example.test")
	require.NoError(err)
	_, err = st.LinkParticipants(ownerID, ownerAliasID)
	require.NoError(err)

	aliceID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(err)
	alicePerson, _, err := st.CreatePersonFromParticipantContext(ctx, aliceID)
	require.NoError(err)

	bobID, err := st.EnsureParticipant("bob@example.test", "Bob Example", "example.test")
	require.NoError(err)
	botID, err := st.EnsureParticipant("noreply@alerts.example.test", "Alerts", "alerts.example.test")
	require.NoError(err)
	slackBotID, err := st.EnsureParticipant("slack-bot@example.test", "Deploy Bot", "example.test")
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value, is_primary) VALUES (?, 'slack', 'T1:bot:B1', 'Deploy Bot', TRUE)`), slackBotID)
	require.NoError(err)
	// GitHub notification mail names its real sender, not GitHub's address.
	githubBotID, err := st.EnsureParticipantByIdentifier("github", "build[bot]", "build[bot]")
	require.NoError(err)
	githubHumanID, err := st.EnsureParticipantByIdentifier("github", "erin", "erin")
	require.NoError(err)
	slackHumanID, err := st.EnsureParticipant("carol@example.test", "Carol Chat", "example.test")
	require.NoError(err)
	slackUserBotID, err := st.EnsureParticipant("ci-user-bot@example.test", "CI Bot User", "example.test")
	require.NoError(err)
	teamsSrc, err := st.GetOrCreateSource("teams", "tenant-1")
	require.NoError(err)
	teamsAppID, err := st.EnsureParticipant("teams-app@example.test", "Pager App", "example.test")
	require.NoError(err)
	teamsHumanID, err := st.EnsureParticipant("dana@example.test", "Dana Teams", "example.test")
	require.NoError(err)

	convMail, err := st.EnsureConversation(ctx, mailSrc.ID, "c-mail", "Mail")
	require.NoError(err)
	convSlack, err := st.EnsureConversation(ctx, slackSrc.ID, "c-slack", "Slack")
	require.NoError(err)
	convTeams, err := st.EnsureConversation(ctx, teamsSrc.ID, "c-teams", "Teams")
	require.NoError(err)
	sentAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	msg := func(srcID, convID int64, key, msgType string, senderID int64, fromMe bool, listID string) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: srcID, SourceMessageID: key, MessageType: msgType,
			SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			Subject:  sql.NullString{String: "Topic " + key, Valid: true},
			SentAt:   sql.NullTime{Time: sentAt, Valid: true}, IsFromMe: fromMe,
			ListID: sql.NullString{String: listID, Valid: listID != ""},
		})
		require.NoError(err)
		return id
	}

	aliceMsg := msg(mailSrc.ID, convMail, "alice-1", "email", aliceID, false, "")
	// Owner replied to Alice, so Alice is reciprocal (OneWay == false).
	replyMsg := msg(mailSrc.ID, convMail, "reply-1", "email", ownerID, true, "")
	require.NoError(st.ReplaceMessageRecipients(replyMsg, "to", []int64{aliceID}, []string{"Alice Example"}))

	bobMsg := msg(mailSrc.ID, convMail, "bob-1", "email", bobID, false, "dev.lists.example.test")
	ownerAliasMsg := msg(mailSrc.ID, convMail, "owner-alt-1", "email", ownerAliasID, false, "")
	noreplyMsg := msg(mailSrc.ID, convMail, "bot-1", "email", botID, false, "")
	githubBotMsg := msg(mailSrc.ID, convMail, "gh-bot-1", "email", githubBotID, false, "")
	githubHumanMsg := msg(mailSrc.ID, convMail, "gh-erin-1", "email", githubHumanID, false, "")
	slackBotMsg := msg(slackSrc.ID, convSlack, "sbot-1", "slack", slackBotID, false, "")
	slackHumanMsg := msg(slackSrc.ID, convSlack, "carol-1", "slack", slackHumanID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, slackHumanMsg, []byte(`{"type":"message","user":"U_CAROL","text":"hello"}`), "slack_json"))
	slackUserBotMsg := msg(slackSrc.ID, convSlack, "sbot-user-1", "slack", slackUserBotID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, slackUserBotMsg, []byte(`{"type":"message","user":"U_BOT","bot_id":"B999","text":"build green"}`), "slack_json"))
	slackJoinMsg := msg(slackSrc.ID, convSlack, "sjoin-1", "slack", slackHumanID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, slackJoinMsg, []byte(`{"type":"message","user":"U_CAROL","subtype":"channel_join"}`), "slack_json"))
	teamsAppMsg := msg(teamsSrc.ID, convTeams, "tapp-1", "teams", teamsAppID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, teamsAppMsg, []byte(`{"messageType":"message","from":{"application":{"id":"app-1","displayName":"Pager App"}}}`), "teams_json"))
	teamsSysMsg := msg(teamsSrc.ID, convTeams, "tsys-1", "teams", teamsHumanID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, teamsSysMsg, []byte(`{"messageType":"systemEventMessage","from":{"user":{"id":"u-dana"}}}`), "teams_json"))
	teamsHumanMsg := msg(teamsSrc.ID, convTeams, "tdana-1", "teams", teamsHumanID, false, "")
	require.NoError(st.UpsertMessageRawWithFormatContext(ctx, teamsHumanMsg, []byte(`{"messageType":"message","from":{"user":{"id":"u-dana"}}}`), "teams_json"))

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	assert.Contains(owner, ownerID)
	assert.Contains(owner, ownerAliasID)

	authors, err := st.TopicAuthorsContext(ctx, []int64{
		aliceMsg, bobMsg, ownerAliasMsg, noreplyMsg, slackBotMsg, slackHumanMsg,
		slackUserBotMsg, slackJoinMsg, teamsAppMsg, teamsSysMsg, teamsHumanMsg,
		githubBotMsg, githubHumanMsg,
	}, owner)
	require.NoError(err)

	require.True(authors[aliceMsg].Counts)
	assert.Equal(alicePerson.ID, authors[aliceMsg].Contact.PersonID)
	assert.False(authors[aliceMsg].Contact.OneWay)
	assert.False(authors[aliceMsg].ListMail)
	assert.False(authors[aliceMsg].SenderAuthenticated)

	require.True(authors[bobMsg].Counts)
	assert.Zero(authors[bobMsg].Contact.PersonID)
	assert.Equal(bobID, authors[bobMsg].Contact.Key)
	assert.True(authors[bobMsg].Contact.OneWay)
	assert.True(authors[bobMsg].ListMail)

	assert.False(authors[ownerAliasMsg].Counts)
	assert.False(authors[noreplyMsg].Counts)
	assert.False(authors[githubBotMsg].Counts)
	assert.True(authors[githubHumanMsg].Counts)
	assert.False(authors[slackBotMsg].Counts)
	assert.False(authors[slackUserBotMsg].Counts)
	assert.False(authors[slackJoinMsg].Counts)
	assert.False(authors[teamsAppMsg].Counts)
	assert.False(authors[teamsSysMsg].Counts)

	require.True(authors[slackHumanMsg].Counts)
	assert.True(authors[slackHumanMsg].SenderAuthenticated)
	require.True(authors[teamsHumanMsg].Counts)
	assert.True(authors[teamsHumanMsg].SenderAuthenticated)
}

func TestAskMeAboutValuesFiltersOwnerAutomatedAndReportsTruncation(t *testing.T) {
	// serial: overrides package-level declaredValueLimit.
	assert := assert.New(t)
	require := require.New(t)

	previous := declaredValueLimit
	declaredValueLimit = 3
	t.Cleanup(func() { declaredValueLimit = previous })

	st := openTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))

	ownerPID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	ownerPerson, _, err := st.CreatePersonFromParticipantContext(ctx, ownerPID)
	require.NoError(err)

	botPID, err := st.EnsureParticipant("noreply@example.test", "System Bot", "example.test")
	require.NoError(err)
	botPerson, _, err := st.CreatePersonFromParticipantContext(ctx, botPID)
	require.NoError(err)

	setAskMeAbout := func(personID int64, text string, provenance Provenance) {
		_, err := st.SetPersonAttributeValueContext(ctx, PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: AttributeSlugAskMeAbout,
			Value: AttributeValue{Type: AttributeValueText, Text: &text}, Source: provenance,
		})
		require.NoError(err)
	}

	setAskMeAbout(ownerPerson.ID, "kubernetes", ProvenanceUser)
	setAskMeAbout(botPerson.ID, "kubernetes", ProvenanceUser)

	// Create the extracted-provenance person before the declared people so its
	// lower person_id falls inside declaredValueLimit if provenance filtering regresses.
	inferredPID, err := st.EnsureParticipant("inferred@example.test", "Inferred", "example.test")
	require.NoError(err)
	inferredPerson, _, err := st.CreatePersonFromParticipantContext(ctx, inferredPID)
	require.NoError(err)
	setAskMeAbout(inferredPerson.ID, "kubernetes", ProvenanceExtraction)

	for i := 1; i <= 3; i++ {
		pid, err := st.EnsureParticipant(fmt.Sprintf("person-%d@example.test", i), fmt.Sprintf("Person %d", i), "example.test")
		require.NoError(err)
		p, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(err)
		setAskMeAbout(p.ID, "kubernetes networking", ProvenanceUser)
	}

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	values, truncated, err := st.AskMeAboutValuesContext(ctx, owner, nil)
	require.NoError(err)
	assert.True(truncated)
	require.Len(values, 2)
	for _, v := range values {
		assert.NotEqual(ownerPerson.ID, v.PersonID)
		assert.NotEqual(botPerson.ID, v.PersonID)
		assert.NotEqual(inferredPerson.ID, v.PersonID)
		assert.Equal("kubernetes networking", v.Value)
	}
}

func TestAskMeAboutValuesFiltersStandaloneOwnerAndAutomatedContactPoints(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()
	src, err := st.GetOrCreateSource("gmail", "owner-standalone@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner-standalone@example.test", "manual"))

	// Standalone owner profile (no linked participant row, only saved email contact point).
	standaloneOwner, err := st.CreateStandalonePersonContext(ctx, PersonCreateInput{
		Name:   "Owner Standalone",
		Emails: []PersonCreateContact{{Value: "Owner-Standalone@Example.Test"}},
	})
	require.NoError(err)

	// Standalone automated profile (no linked participant row, only saved noreply email).
	standaloneBot, err := st.CreateStandalonePersonContext(ctx, PersonCreateInput{
		Name:   "Alerts Standalone",
		Emails: []PersonCreateContact{{Value: "noreply@alerts.example.test"}},
	})
	require.NoError(err)

	// Ordinary standalone human contact remains eligible.
	standaloneHuman, err := st.CreateStandalonePersonContext(ctx, PersonCreateInput{
		Name:   "Carol Standalone",
		Emails: []PersonCreateContact{{Value: "carol@example.test"}},
	})
	require.NoError(err)

	for _, personID := range []int64{standaloneOwner.ID, standaloneBot.ID, standaloneHuman.ID} {
		topic := "kubernetes networking"
		_, err := st.SetPersonAttributeValueContext(ctx, PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: AttributeSlugAskMeAbout,
			Value: AttributeValue{Type: AttributeValueText, Text: &topic}, Source: ProvenanceUser,
		})
		require.NoError(err)
	}

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	values, truncated, err := st.AskMeAboutValuesContext(ctx, owner, nil)
	require.NoError(err)
	assert.False(truncated)
	require.Len(values, 1)
	assert.Equal(standaloneHuman.ID, values[0].PersonID)
	assert.Equal("kubernetes networking", values[0].Value)
}

func TestAskMeAboutValuesExcludesSlackAndTeamsRawBotsWhileKeepingHumans(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()
	slackSrc, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(err)
	teamsSrc, err := st.GetOrCreateSource("teams", "tenant-1")
	require.NoError(err)
	convSlack, err := st.EnsureConversation(ctx, slackSrc.ID, "c-slack", "Slack")
	require.NoError(err)
	convTeams, err := st.EnsureConversation(ctx, teamsSrc.ID, "c-teams", "Teams")
	require.NoError(err)
	sentAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	createChatPerson := func(identType, identValue, name string) (int64, int64) {
		pid, err := st.EnsureParticipantByIdentifier(identType, identValue, name)
		require.NoError(err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(err)
		topic := "kubernetes"
		_, err = st.SetPersonAttributeValueContext(ctx, PersonAttributeValueInput{
			PersonID: person.ID, DefinitionSlug: AttributeSlugAskMeAbout,
			Value: AttributeValue{Type: AttributeValueText, Text: &topic}, Source: ProvenanceUser,
		})
		require.NoError(err)
		return pid, person.ID
	}

	addRawMsg := func(srcID, convID, senderID int64, key, msgType, rawFormat, rawJSON string) {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: srcID, SourceMessageID: key, MessageType: msgType,
			SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			SentAt:   sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageRawWithFormatContext(ctx, id, []byte(rawJSON), rawFormat))
	}

	slackBotPID, slackBotPersonID := createChatPerson("slack", "T1:U_BOT", "CI Bot User")
	// Sandwich the bot_id message between channel_join and channel_leave events
	// that carry no bot_id so first/last-only sampling would miss the bot.
	addRawMsg(slackSrc.ID, convSlack, slackBotPID, "sb-0", "slack", "slack_json",
		`{"type":"message","user":"U_BOT","subtype":"channel_join"}`)
	addRawMsg(slackSrc.ID, convSlack, slackBotPID, "sb-1", "slack", "slack_json",
		`{"type":"message","user":"U_BOT","bot_id":"B999","text":"deploy ok"}`)
	addRawMsg(slackSrc.ID, convSlack, slackBotPID, "sb-2", "slack", "slack_json",
		`{"type":"message","user":"U_BOT","subtype":"channel_leave"}`)

	teamsAppPID, teamsAppPersonID := createChatPerson("teams", "app-1", "Pager App")
	addRawMsg(teamsSrc.ID, convTeams, teamsAppPID, "ta-1", "teams", "teams_json",
		`{"messageType":"message","from":{"application":{"id":"app-1","displayName":"Pager App"}}}`)

	slackHumanPID, slackHumanPersonID := createChatPerson("slack", "T1:U_CAROL", "Carol Chat")
	addRawMsg(slackSrc.ID, convSlack, slackHumanPID, "sh-1", "slack", "slack_json",
		`{"type":"message","user":"U_CAROL","text":"happy to help"}`)
	addRawMsg(slackSrc.ID, convSlack, slackHumanPID, "sh-2", "slack", "slack_json",
		`{"type":"message","user":"U_CAROL","subtype":"channel_join"}`)

	teamsHumanPID, teamsHumanPersonID := createChatPerson("teams", "u-dana", "Dana Teams")
	addRawMsg(teamsSrc.ID, convTeams, teamsHumanPID, "th-1", "teams", "teams_json",
		`{"messageType":"message","from":{"user":{"id":"u-dana"}}}`)
	addRawMsg(teamsSrc.ID, convTeams, teamsHumanPID, "th-2", "teams", "teams_json",
		`{"messageType":"systemEventMessage","from":{"user":{"id":"u-dana"}}}`)

	values, truncated, err := st.AskMeAboutValuesContext(ctx, nil, nil)
	require.NoError(err)
	assert.False(truncated)

	var gotIDs []int64
	for _, v := range values {
		gotIDs = append(gotIDs, v.PersonID)
	}
	assert.ElementsMatch([]int64{slackHumanPersonID, teamsHumanPersonID}, gotIDs)
	assert.NotContains(gotIDs, slackBotPersonID)
	assert.NotContains(gotIDs, teamsAppPersonID)

	// Filtering out irrelevant declarations runs before any message_raw lookup.
	if !st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(ctx, `DROP TABLE message_raw`)
		require.NoError(err)
		unmatched, unmatchedTruncated, err := st.AskMeAboutValuesContext(ctx, nil, func(v PersonAskMeAbout) bool {
			return v.Value == "rust"
		})
		require.NoError(err)
		assert.False(unmatchedTruncated)
		assert.Empty(unmatched)
	}
}

func TestOwnerFamilyScopesNativeIdentifiersToProviderNamespace(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()

	redditSrc, err := st.GetOrCreateSource("reddit", "user12345")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(redditSrc.ID, "user12345", "manual"))

	gmailSrc, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(gmailSrc.ID, "owner@example.test", "manual"))

	telegramSrc, err := st.GetOrCreateSource("telegram", "tg-owner")
	require.NoError(err)
	telegramSyncSrc, err := st.GetOrCreateSource("telegram_sync", "user54321")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(telegramSyncSrc.ID, "user54321", "manual"))
	signalExportSrc, err := st.GetOrCreateSource("signal_export", "+12025550161")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(signalExportSrc.ID, "+12025550161", "manual"))

	redditOwnerPID, err := st.EnsureParticipantByIdentifier("reddit", "user12345", "Owner Reddit")
	require.NoError(err)
	telegramSyncOwnerPID, err := st.EnsureParticipantByIdentifier("telegram", "user54321", "Owner Live Telegram")
	require.NoError(err)
	signalExportOwnerPID, err := st.EnsureParticipantByIdentifier("signal", "+12025550161", "Owner Signal Export")
	require.NoError(err)
	telegramContactPID, err := st.EnsureParticipantByIdentifier("telegram", "user12345", "Unrelated Telegram")
	require.NoError(err)
	// Cross-source email matching must remain active for email identifiers.
	crossSourceEmailPID, err := st.EnsureParticipantByIdentifier("email", "owner@example.test", "Owner Email Alias")
	require.NoError(err)

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	assert.Contains(owner, redditOwnerPID)
	assert.Contains(owner, telegramSyncOwnerPID, "telegram_sync account identity must match telegram participant identifier")
	assert.Contains(owner, signalExportOwnerPID, "signal_export account identity must match signal participant identifier")
	assert.Contains(owner, crossSourceEmailPID)
	assert.NotContains(owner, telegramContactPID, "identical native ID from Telegram must not match a Reddit owner identity")

	// Owners from telegram_sync or signal_export with no outgoing messages and a declared topic stay excluded.
	for _, pid := range []int64{telegramSyncOwnerPID, signalExportOwnerPID} {
		ownerPerson, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(err)
		topic := "kubernetes"
		_, err = st.SetPersonAttributeValueContext(ctx, PersonAttributeValueInput{
			PersonID: ownerPerson.ID, DefinitionSlug: AttributeSlugAskMeAbout,
			Value: AttributeValue{Type: AttributeValueText, Text: &topic}, Source: ProvenanceUser,
		})
		require.NoError(err)
	}
	values, _, err := st.AskMeAboutValuesContext(ctx, owner, nil)
	require.NoError(err)
	assert.Empty(values)

	convTG, err := st.EnsureConversation(ctx, telegramSrc.ID, "tg-chat", "Telegram Chat")
	require.NoError(err)
	tgMsgID, err := st.UpsertMessage(&Message{
		ConversationID: convTG, SourceID: telegramSrc.ID, SourceMessageID: "tg-1", MessageType: "telegram",
		SenderID: sql.NullInt64{Int64: telegramContactPID, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)

	authors, err := st.TopicAuthorsContext(ctx, []int64{tgMsgID}, owner)
	require.NoError(err)
	assert.True(authors[tgMsgID].Counts)
}

func TestTopicAuthorsExcludesColdConversationsFromReciprocity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()

	mailSrc, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(mailSrc.ID, "owner@example.test", "manual"))
	slackSrc, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(err)

	ownerPID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	bobEmailPID, err := st.EnsureParticipant("bob@example.test", "Bob Example", "example.test")
	require.NoError(err)
	bobSlackPID, err := st.EnsureParticipantByIdentifier("slack", "T1:U_BOB", "Bob Slack")
	require.NoError(err)

	_, err = st.LinkParticipants(bobEmailPID, bobSlackPID)
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipantContext(ctx, bobEmailPID)
	require.NoError(err)

	mailConv, err := st.EnsureConversation(ctx, mailSrc.ID, "mail-1", "Mail")
	require.NoError(err)
	coldSlackConv, err := st.EnsureConversation(ctx, slackSrc.ID, "C_COLD", "Big Room")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, slackSrc.ID, "C_COLD", conversationpolicy.Cold))

	sentAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	bobEmailMsg, err := st.UpsertMessage(&Message{
		ConversationID: mailConv, SourceID: mailSrc.ID, SourceMessageID: "bob-mail-1", MessageType: "email",
		SenderID: sql.NullInt64{Int64: bobEmailPID, Valid: true},
		Subject:  sql.NullString{String: "Kubernetes", Valid: true},
		SentAt:   sql.NullTime{Time: sentAt, Valid: true},
	})
	require.NoError(err)

	// Outbound reply to Bob's linked Slack identity lives solely in a Cold room.
	coldReplyMsg, err := st.UpsertMessage(&Message{
		ConversationID: coldSlackConv, SourceID: slackSrc.ID, SourceMessageID: "owner-slack-1", MessageType: "slack",
		SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
		SentAt:   sql.NullTime{Time: sentAt, Valid: true}, IsFromMe: true,
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(coldReplyMsg, "to", []int64{bobSlackPID}, []string{"Bob Slack"}))

	owner, err := st.OwnerFamilyContext(ctx)
	require.NoError(err)
	authors, err := st.TopicAuthorsContext(ctx, []int64{bobEmailMsg}, owner)
	require.NoError(err)
	require.True(authors[bobEmailMsg].Counts)
	assert.True(authors[bobEmailMsg].Contact.OneWay, "outbound contact solely in a cold conversation must leave OneWay capped")

	// Promoting the conversation to Full makes the same outbound contact count as reciprocal.
	require.NoError(st.SetConversationPolicyOverride(ctx, slackSrc.ID, "C_COLD", conversationpolicy.Full))
	authorsAfter, err := st.TopicAuthorsContext(ctx, []int64{bobEmailMsg}, owner)
	require.NoError(err)
	require.True(authorsAfter[bobEmailMsg].Counts)
	assert.False(authorsAfter[bobEmailMsg].Contact.OneWay)
}

func TestTopicAuthorsExcludesChatwootCallEventsWhileKeepingMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()

	cwSrc, err := st.GetOrCreateSource("chatwoot", "https://chat.example.test/accounts/1/inboxes/7")
	require.NoError(err)
	convID, err := st.EnsureConversationWithTypeContext(ctx, cwSrc.ID, "42", "direct_chat", "Dana Caller")
	require.NoError(err)
	callerPID, err := st.EnsureParticipantByIdentifier("chatwoot", "https://chat.example.test/accounts/1/contact/9", "Dana Caller")
	require.NoError(err)
	sentAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	addCW := func(srcMsgID, subject, body, rawJSON, metadata string) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: cwSrc.ID, SourceMessageID: srcMsgID, MessageType: "chatwoot",
			SenderID: sql.NullInt64{Int64: callerPID, Valid: true},
			Subject:  sql.NullString{String: subject, Valid: true},
			Snippet:  sql.NullString{String: body, Valid: true},
			SentAt:   sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(err)
		if metadata != "" {
			require.NoError(st.SetMessageMetadataContext(ctx, id, sql.NullString{String: metadata, Valid: true}))
		}
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(st.UpsertFTS(id, subject, body, "", "", ""))
		require.NoError(st.UpsertMessageRawWithFormatContext(ctx, id, []byte(rawJSON), "chatwoot_json"))
		return id
	}

	// Unanswered Chatwoot voice call from a human sender (without meeting_message_id metadata).
	unansweredCallID := addCW(
		"cw-call-unanswered", "Dana Caller", "Voice call",
		`{"id":101,"message_type":0,"content_type":"voice_call","content":"Voice call","call":{"direction":"incoming","status":"no-answer"}}`,
		`{"provider":"chatwoot","message_type":0}`,
	)
	// Linked Chatwoot voice call with meeting_message_id metadata.
	linkedCallID := addCW(
		"cw-call-linked", "Dana Caller", "Voice call",
		`{"id":102,"message_type":0,"content_type":"voice_call","content":"Voice call","call":{"direction":"incoming","status":"completed"}}`,
		`{"provider":"chatwoot","message_type":0,"meeting_message_id":999}`,
	)
	// Chatwoot activity/system event.
	activityID := addCW(
		"cw-activity", "Dana Caller", "Voice call assigned",
		`{"id":103,"message_type":2,"content_type":"text","content":"Voice call assigned"}`,
		`{"provider":"chatwoot","message_type":2}`,
	)
	// Genuine human-authored Chatwoot message discussing voice calls.
	authoredMsgID := addCW(
		"cw-authored", "Dana Caller", "Our voice call routing uses SIP trunks",
		`{"id":104,"message_type":0,"content_type":"text","content":"Our voice call routing uses SIP trunks"}`,
		`{"provider":"chatwoot","message_type":0}`,
	)

	authors, err := st.TopicAuthorsContext(ctx, []int64{unansweredCallID, linkedCallID, activityID, authoredMsgID}, nil)
	require.NoError(err)
	assert.False(authors[unansweredCallID].Counts, "unanswered Chatwoot voice call must be excluded")
	assert.False(authors[linkedCallID].Counts, "linked Chatwoot voice call must be excluded")
	assert.False(authors[activityID].Counts, "Chatwoot activity event must be excluded")
	require.True(authors[authoredMsgID].Counts, "genuine human-authored Chatwoot message must remain eligible")

	// Search pool must also exclude metadata-linked call events and activity events while keeping authored messages.
	ids, _, _, err := st.SearchTopicMessageIDsContext(ctx, []string{"voice", "call"}, nil, nil, 10)
	require.NoError(err)
	assert.Contains(ids, authoredMsgID)
	assert.NotContains(ids, linkedCallID)
	assert.NotContains(ids, activityID)
}

func TestTopicAuthorsFallsBackToReceivedAndInternalDate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := openTestStore(t)
	ctx := t.Context()

	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-dates", "Dates")
	require.NoError(err)
	alicePID, err := st.EnsureParticipant("alice@example.test", "Alice Example", "example.test")
	require.NoError(err)

	tSent := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	tRecv := time.Date(2026, 7, 11, 13, 0, 0, 0, time.UTC)
	tInternal := time.Date(2026, 7, 12, 14, 0, 0, 0, time.UTC)

	insert := func(key string, sent, recv, internal sql.NullTime) int64 {
		id, err := st.UpsertMessage(&Message{
			ConversationID: convID, SourceID: src.ID, SourceMessageID: key, MessageType: "email",
			SenderID:     sql.NullInt64{Int64: alicePID, Valid: true},
			Subject:      sql.NullString{String: "Topic " + key, Valid: true},
			SentAt:       sent,
			ReceivedAt:   recv,
			InternalDate: internal,
		})
		require.NoError(err)
		return id
	}

	withSentID := insert("m-sent", sql.NullTime{Time: tSent, Valid: true}, sql.NullTime{Time: tRecv, Valid: true}, sql.NullTime{Time: tInternal, Valid: true})
	withRecvID := insert("m-recv", sql.NullTime{}, sql.NullTime{Time: tRecv, Valid: true}, sql.NullTime{Time: tInternal, Valid: true})
	withInternalID := insert("m-internal", sql.NullTime{}, sql.NullTime{}, sql.NullTime{Time: tInternal, Valid: true})
	undatedID := insert("m-undated", sql.NullTime{}, sql.NullTime{}, sql.NullTime{})

	authors, err := st.TopicAuthorsContext(ctx, []int64{withSentID, withRecvID, withInternalID, undatedID}, nil)
	require.NoError(err)

	require.NotNil(authors[withSentID].SentAt)
	assert.True(authors[withSentID].SentAt.Equal(tSent), "want %v, got %v", tSent, *authors[withSentID].SentAt)

	require.NotNil(authors[withRecvID].SentAt, "received_at must be used when sent_at is absent")
	assert.True(authors[withRecvID].SentAt.Equal(tRecv), "want %v, got %v", tRecv, *authors[withRecvID].SentAt)

	require.NotNil(authors[withInternalID].SentAt, "internal_date must be used when sent_at and received_at are absent")
	assert.True(authors[withInternalID].SentAt.Equal(tInternal), "want %v, got %v", tInternal, *authors[withInternalID].SentAt)

	assert.Nil(authors[undatedID].SentAt, "citation must stay undated when all three timestamps are absent")
}
