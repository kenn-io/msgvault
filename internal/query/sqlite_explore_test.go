package query

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

type sqliteExploreFixture struct {
	live  *LiveExploreEngine
	cache *DuckDBEngine
	store *store.Store
	path  string
}

// Reuse the analytical fixture on both backends so the comparison exercises
// real live SQL and the committed cache, including their different time formats.
func liveExploreFixture(t *testing.T) sqliteExploreFixture {
	t.Helper()
	return liveExploreFixtureWithOwners(t, false)
}

func liveExploreFixtureWithOwners(t *testing.T, withOwners bool) sqliteExploreFixture {
	t.Helper()
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.OpenForTest(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())
	b := NewTestDataBuilder(t)
	source := b.AddSource("archive@example.test")
	other := b.AddSourceWithType("chat@example.test", "whatsapp")
	alice := b.AddParticipant("alice@example.test", "example.test", "Alice")
	bob := b.AddParticipant("bob@other.test", "ömail.test", "Bob")
	var owner, alias, room int64
	if withOwners {
		owner = b.AddParticipant("", "", "Owner")
		alias = b.AddParticipant("alias@example.test", "example.test", "Owner alias")
		room = b.AddParticipant("room@example.test", "resource.calendar.google.com", "Room")
		b.AddOwnerParticipant(source, owner)
		b.LinkCluster(owner, alias)
		b.AddParticipantIdentifier(owner, "email", "owner@example.test", "owner@example.test", false)
	}
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	first := b.AddMessage(MessageOpt{SourceID: source, Subject: "First", SentAt: base, ListID: new("<lïst@example.test>")})
	b.AddFrom(first, alice, "Alice envelope")
	b.AddTo(first, bob, "Bob")
	b.recipients[0].EmailAddress = "älïce@example.test"
	b.AddAttachment(first, 128, "file.txt")
	for i, typ := range []string{"whatsapp", "whatsapp", "calendar_event", "meeting_transcript", "item", "email"} {
		opt := MessageOpt{SourceID: other, MessageType: typ, SentAt: base.Add(time.Duration(i) * time.Hour), Subject: typ, SenderID: &alice}
		if i < 2 {
			opt.ConversationID = 900
			opt.ConversationType = "group_chat"
			opt.ConversationTitle = "Chat"
		}
		if i == 1 {
			opt.DeletedFromSourceAt = &base
			opt.HasAttachments = true
		}
		b.AddMessage(opt)
	}
	if withOwners {
		linkedEvent := b.AddMessage(MessageOpt{SourceID: source, MessageType: "calendar_event", Subject: "Linked owner", SentAt: base.Add(12 * time.Hour), SenderID: &alice})
		b.AddTo(linkedEvent, alias, "Owner alias")
		identifierEvent := b.AddMessage(MessageOpt{SourceID: source, MessageType: "meeting_note", Subject: "Identifier owner", SentAt: base.Add(13 * time.Hour), SenderID: &alice})
		b.AddTo(identifierEvent, owner, "Owner")
		envelopeEvent := b.AddMessage(MessageOpt{SourceID: source, MessageType: "meeting_minutes", Subject: "Envelope owner", SentAt: base.Add(14 * time.Hour), SenderID: &room, OwnerParticipantID: &alice, IsFromMe: true})
		b.AddFrom(envelopeEvent, alice, "Alice")
		b.recipients[len(b.recipients)-1].EmailAddress = "owner@example.test"
		b.AddFrom(envelopeEvent, bob, "Bob")
		b.AddTo(envelopeEvent, bob, "Bob")
	}
	// Microseconds distinguish imported chat timestamps and adjacent date bounds.
	for _, microsecond := range []int{100, 200} {
		b.AddMessage(MessageOpt{SourceID: source, Subject: fmt.Sprintf("Precision %d", microsecond), SentAt: base.Add(10*time.Hour + time.Duration(microsecond)*time.Microsecond)})
	}
	for _, microsecond := range []int{200, 100} {
		b.AddMessage(MessageOpt{SourceID: other, MessageType: "whatsapp", ConversationID: 901, ConversationType: "group_chat", ConversationTitle: "Precision chat", SentAt: base.Add(11*time.Hour + time.Duration(microsecond)*time.Microsecond)})
	}
	b.AddConversationParticipant(900, bob)
	b.AddAttachment(2, 256, "chat.txt")
	// These rows compare UTC instants whose textual ordering disagrees.
	b.messages[2].SentAt = base.Add(30 * time.Minute)
	for _, s := range b.sources {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO sources(id, source_type, identifier) VALUES(?, ?, ?)", s.ID, s.SourceType, s.AccountEmail)
		require.NoError(err)
	}
	for _, c := range b.conversations {
		src := source
		for _, m := range b.messages {
			if m.ConversationID == c.ID {
				src = m.SourceID
				break
			}
		}
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title) VALUES(?,?,?,?,?)", c.ID, src, c.SourceConversationID, c.ConversationType, c.Title)
		require.NoError(err)
	}
	for _, p := range b.participants {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO participants(id,email_address,domain,display_name,phone_number) VALUES(?,?,?,?,NULLIF(?,''))", p.ID, p.Email, p.Domain, p.DisplayName, p.PhoneNumber)
		require.NoError(err)
	}
	if withOwners {
		_, err = st.DB().ExecContext(t.Context(), "INSERT INTO account_identities(source_id,address) VALUES(?,?)", source, "owner@example.test")
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), "INSERT INTO participant_identifiers(participant_id,identifier_type,identifier_value) VALUES(?,?,?)", owner, "email", "owner@example.test")
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), "INSERT INTO participant_links(participant_a,participant_b) VALUES(?,?)", owner, alias)
		require.NoError(err)
	}
	for i, m := range b.messages {
		var sent any = m.SentAt
		if i == 2 {
			sent = m.SentAt.Format(time.RFC3339)
		}
		_, err := st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at,sender_id,has_attachments,deleted_from_source_at,list_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.SourceID, m.SourceMessageID, m.ConversationID, m.resolvedMessageType(), m.Subject, m.Snippet, sent, m.SenderID, m.HasAttachments, m.DeletedFromSourceAt, m.ListID)
		require.NoError(err)
		if m.Subject == "Envelope owner" {
			_, err = st.DB().ExecContext(t.Context(), "UPDATE messages SET is_from_me=TRUE, identity_is_from_me=TRUE WHERE id=?", m.ID)
			require.NoError(err)
		}
	}
	for _, r := range b.recipients {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name,email_address) VALUES(?,?,?,?,NULLIF(?,''))", r.MessageID, r.ParticipantID, r.Type, r.DisplayName, r.EmailAddress)
		require.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), "INSERT INTO conversation_participants(conversation_id,participant_id) VALUES(900,?)", bob)
	require.NoError(err)
	for _, a := range b.attachments {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO attachments(id,message_id,size,filename,storage_path) VALUES(?,?,?,?,?)", a.ID, a.MessageID, a.Size, a.Filename, "synthetic")
		require.NoError(err)
	}
	// Export omits internally deleted rows and unsent rows.
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,deleted_at) VALUES(90,1,'hidden',200,'email','2026-08-01','2026-08-02'),(91,1,'unsent',200,'email',NULL,NULL)`)
	require.NoError(err)
	live := NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(live.Close()) })
	return sqliteExploreFixture{live, b.BuildEngine(), st, path}
}

func TestSQLiteExploreMatchesCache(t *testing.T) {
	t.Parallel()
	fixture := liveExploreFixture(t)
	live, cache := fixture.live, fixture.cache
	after := time.Date(2026, 7, 1, 12, 15, 0, 0, time.UTC)
	before := after.Add(3 * time.Hour)
	precisionAfter := time.Date(2026, 7, 1, 22, 0, 0, 150000, time.UTC)
	precisionBefore := precisionAfter.Add(100 * time.Microsecond)
	cases := []struct {
		name     string
		request  ExploreRequest
		wantRows bool
	}{
		{"all", ExploreRequest{}, true},
		{"microsecond dates", ExploreRequest{Context: Context{After: &precisionAfter, Before: &precisionBefore}}, true},
		{"source", ExploreRequest{Context: Context{SourceIDs: []int64{2}}}, true},
		{"participant", ExploreRequest{Context: Context{ParticipantIDs: []int64{1}}}, true},
		{"participant groups", ExploreRequest{Context: Context{ParticipantIDs: []int64{1}, AdditionalParticipantGroups: [][]int64{{2}}}}, true},
		{"person interactions", ExploreRequest{Context: Context{ParticipantIDs: []int64{1}}, SentOnly: true, PersonInteractionsOnly: true}, true},
		{"account", ExploreRequest{Context: Context{AccountScopes: []search.AccountScope{{SourceID: new(int64(1)), Unattributed: true}}}}, true},
		{"dates", ExploreRequest{Context: Context{After: &after, Before: &before}}, true},
		{"kind", ExploreRequest{Context: Context{Kinds: []EntryKind{EntryConversation}}}, true},
		{"type", ExploreRequest{Context: Context{MessageTypes: []string{"email"}}}, true},
		{"domain", ExploreRequest{Context: Context{Domains: []string{"ömail.test"}}}, true},
		{"unicode domain", ExploreRequest{Context: Context{Domains: []string{"ÖMAIL.TEST"}}}, true},
		{"unicode envelope", ExploreRequest{Context: Context{Identity: &IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, EmailIdentifier: "ÄLÏCE@example.test", Direction: IdentityDirectionSender}}}, true},
		{"domain conjunction", ExploreRequest{Context: Context{Domains: []string{"example.test"}, AdditionalDomainGroups: [][]string{{"ömail.test"}}}}, true},
		{"mailing list", ExploreRequest{Context: Context{MailingLists: []string{"<LÏST@example.test>"}}}, true},
		{"list conjunction", ExploreRequest{Context: Context{MailingLists: []string{"<lïst@example.test>"}, AdditionalMailingListGroups: [][]string{{"<LÏST@example.test>"}}}}, true},
		{"active", ExploreRequest{Context: Context{Deletion: DeletionActive}}, true},
		{"deleted", ExploreRequest{Context: Context{Deletion: DeletionDeleted}}, true},
		{"full text", ExploreRequest{Search: SearchSpec{Mode: SearchFullText, Query: "fixture", CandidateMessageIDs: []int64{1, 2, 3}, LexicalIndexRevision: "fts5:fixture"}}, true},
		{"empty full text", ExploreRequest{Search: SearchSpec{Mode: SearchFullText, Query: "missing", CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:fixture"}}, false},
		{"page", ExploreRequest{Page: PageSpec{Limit: 2, Offset: 1}}, true},
		{"past end", ExploreRequest{Page: PageSpec{Limit: 2, Offset: 100}}, false},
		{"identity any", ExploreRequest{Context: Context{Identity: &IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, Direction: IdentityDirectionAny}}}, true},
		{"identity sender", ExploreRequest{Context: Context{Identity: &IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, Direction: IdentityDirectionSender}}}, true},
		{"identity recipient", ExploreRequest{Context: Context{Identity: &IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{2}, Direction: IdentityDirectionRecipient}}}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			expected, err := cache.Explore(t.Context(), tc.request)
			require.NoError(err)
			if tc.wantRows {
				require.NotEmpty(expected.Rows)
			} else {
				require.Empty(expected.Rows)
			}
			got, err := live.Explore(t.Context(), tc.request)
			require.NoError(err)
			assert.Equal(expected.Rows, got.Rows)
			assert.Equal(expected.TotalCount, got.TotalCount)
			assert.Equal(expected.SearchProvenance, got.SearchProvenance)
		})
	}
}

func TestSQLiteExplorePersonInteractionsWithOwnerAliases(t *testing.T) {
	fixture := liveExploreFixtureWithOwners(t, true)
	request := ExploreRequest{Context: Context{ParticipantIDs: []int64{1}}, SentOnly: true, PersonInteractionsOnly: true}
	cache, err := fixture.cache.Explore(t.Context(), request)
	require.NoError(t, err)
	live, err := fixture.live.Explore(t.Context(), request)
	require.NoError(t, err)
	titles := func(rows []EntryRow) []string {
		var result []string
		for _, row := range rows {
			result = append(result, row.Title)
		}
		return result
	}
	assert.Contains(t, titles(cache.Rows), "Identifier owner")
	assert.Contains(t, titles(cache.Rows), "Linked owner")
	assert.Contains(t, titles(cache.Rows), "Envelope owner")
	assert.Contains(t, titles(live.Rows), "Envelope owner")
	assert.Equal(t, titles(cache.Rows), titles(live.Rows))
	assert.Equal(t, cache.TotalCount, live.TotalCount)
	assert.Equal(t, cache.Rows, live.Rows)
}

func TestSQLiteExploreExpandsParticipantFilters(t *testing.T) {
	fixture := liveExploreFixtureWithOwners(t, true)
	for _, tc := range []struct {
		name    string
		context Context
	}{
		{"primary", Context{ParticipantIDs: []int64{3}}},
		{"combined", Context{ParticipantIDs: []int64{1}, AdditionalParticipantGroups: [][]int64{{3}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := ExploreRequest{Context: tc.context}
			cache, err := fixture.cache.Explore(t.Context(), request)
			require.NoError(t, err)
			live, err := fixture.live.Explore(t.Context(), request)
			require.NoError(t, err)
			var titles []string
			for _, row := range live.Rows {
				titles = append(titles, row.Title)
			}
			assert.Contains(t, titles, "Linked owner")
			assert.Equal(t, cache.Rows, live.Rows)
			assert.Equal(t, cache.TotalCount, live.TotalCount)
		})
	}
}

func TestSQLiteExplorePaginatesConversationAcrossSources(t *testing.T) {
	requirements := require.New(t)
	fixture := liveExploreFixture(t)
	// The normal write path accepts a message whose source differs from its conversation.
	_, err := fixture.store.UpsertMessage(&store.Message{SourceID: 1, SourceMessageID: "cross-source", ConversationID: 900, MessageType: "whatsapp", SenderID: sql.NullInt64{Int64: 1, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC), Valid: true}})
	requirements.NoError(err)
	for offset := 0; offset < 3; offset++ {
		page, err := fixture.live.Explore(t.Context(), ExploreRequest{Context: Context{ParticipantIDs: []int64{1}, Kinds: []EntryKind{EntryConversation}}, Page: PageSpec{Limit: 1, Offset: offset}})
		requirements.NoError(err)
		assert.Equal(t, int64(2), page.TotalCount)
		if offset == 2 {
			assert.Empty(t, page.Rows)
			continue
		}
		requirements.Len(page.Rows, 1)
		assert.Equal(t, int64(offset+1), page.Rows[0].SourceID)
		assert.Equal(t, int64(1+offset), page.Rows[0].MessageCount)
	}
}

func TestSQLiteExploreRepairsInvalidParticipantLabels(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := liveExploreFixture(t)
	_, err := fixture.store.DB().ExecContext(t.Context(), "UPDATE participants SET display_name=? WHERE id=2", "Bo\xffb")
	requirements.NoError(err)
	before := time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC)
	page, err := fixture.live.Explore(t.Context(), ExploreRequest{Context: Context{SourceIDs: []int64{1}, Before: &before}})
	requirements.NoError(err)
	requirements.Len(page.Rows, 1)
	assertions.Equal([]string{"Alice", "Bo\ufffdb"}, page.Rows[0].ParticipantLabels)
}

func TestSQLiteExploreOmitsColdRooms(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := liveExploreFixture(t)
	st := fixture.store
	source, err := st.GetOrCreateSource("slack", "policy-explore")
	requirements.NoError(err)
	sentAt := sql.NullTime{Time: time.Date(2026, 7, 2, 9, 0, 0, 0, time.UTC), Valid: true}
	for _, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
		room, err := st.EnsureConversationWithType(source.ID, string(tier), "group_chat", string(tier)+" room")
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, string(tier), tier))
		_, err = st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room,
			SourceMessageID: string(tier), MessageType: "slack", SentAt: sentAt})
		requirements.NoError(err)
	}

	page, err := fixture.live.Explore(t.Context(), ExploreRequest{Context: Context{SourceIDs: []int64{source.ID}}})
	requirements.NoError(err)
	assertions.Equal(int64(1), page.TotalCount)
	requirements.Len(page.Rows, 1)
	assertions.Equal("full room", page.Rows[0].Title)
}

func TestSQLiteExploreReaderLifecycle(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := liveExploreFixture(t)
	live, path := fixture.live, fixture.path
	writer, err := store.OpenForTest(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(writer.Close()) })
	initial, err := live.Explore(t.Context(), ExploreRequest{})
	require.NoError(err)
	again, err := live.Explore(t.Context(), ExploreRequest{})
	require.NoError(err)
	assert.Equal(initial.CacheRevision, again.CacheRevision)
	ctx, release, version, err := live.BeginExploreSnapshot(t.Context())
	require.NoError(err)
	// The listing stays on its original snapshot after a writer commits.
	_, err = writer.DB().ExecContext(t.Context(), "INSERT INTO messages(source_id,source_message_id,conversation_id,message_type,sent_at) VALUES(1,'new',200,'email','2026-09-01')")
	require.NoError(err)
	inside, err := live.Explore(ctx, ExploreRequest{})
	require.NoError(err)
	assert.Equal(version, inside.CacheRevision)
	assert.Equal(initial.Rows, inside.Rows)
	assert.Equal(initial.TotalCount, inside.TotalCount)
	release()
	next, err := live.Explore(t.Context(), ExploreRequest{})
	require.NoError(err)
	assert.NotEqual(version, next.CacheRevision)
	assert.Equal(initial.TotalCount+1, next.TotalCount)
	_, release, _, err = live.BeginExploreSnapshot(t.Context())
	require.NoError(err)
	defer release()
	waiting, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		close(started)
		_, end, _, err := live.BeginExploreSnapshot(waiting)
		if err == nil {
			end()
		}
		finished <- err
	}()
	<-started
	cancel()
	select {
	case err := <-finished:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow("cancelled Explore remained blocked on the reader")
	}
	release()
	require.NoError(live.Close())
	_, end, revision, err := live.BeginExploreSnapshot(t.Context())
	require.ErrorIs(err, sql.ErrConnDone)
	assert.Nil(end)
	assert.Empty(revision)
}

func TestSQLiteExploreReaderCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		live := liveExploreFixture(t).live
		cancelled, cancel := context.WithCancel(t.Context())
		_, end, cancelledRevision, err := live.BeginExploreSnapshot(cancelled)
		require.NoError(err)
		cancel()
		// Wait for database/sql's cancellation rollback to discard the reader.
		synctest.Wait()
		end()
		result, err := live.Explore(t.Context(), ExploreRequest{})
		require.NoError(err)
		assert.NotEmpty(result.Rows)
		assert.NotEqual(cancelledRevision, result.CacheRevision)
	})
}

func TestSQLiteExploreRefusesSemanticSearch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	live := liveExploreFixture(t).live
	for name, request := range map[string]ExploreRequest{
		"semantic": {Search: SearchSpec{Mode: SearchSemantic}}, "hybrid": {Search: SearchSpec{Mode: SearchHybrid}},
	} {
		_, err := live.Explore(t.Context(), request)
		var unavailable *CacheUnavailableError
		assert.ErrorAs(err, &unavailable, name)
	}
}
