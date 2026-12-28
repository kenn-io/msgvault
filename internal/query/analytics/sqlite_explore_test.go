package analytics

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type sqliteExploreFixture struct {
	live  *LiveExploreEngine
	cache *Engine
	store *store.Store
	path  string
}

// Reuse the analytical fixture on both backends so the comparison exercises
// real live SQL and the committed cache, including their different time formats.
func liveExploreFixture(t *testing.T) sqliteExploreFixture {
	t.Helper()
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.OpenForTest(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.test")
	other := b.AddSourceWithType("chat@example.test", "whatsapp")
	alice := b.AddParticipant("alice@example.test", "example.test", "Alice")
	bob := b.AddParticipant("bob@other.test", "ömail.test", "Bob")
	base := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "First", SentAt: base, ListID: new("<lïst@example.test>")})
	b.AddFrom(first, alice, "Alice envelope")
	b.AddTo(first, bob, "Bob")
	b.Recipients[0].EmailAddress = "älïce@example.test"
	b.AddAttachment(first, 128, "file.txt")
	for i, typ := range []string{"whatsapp", "whatsapp", "event", "meeting", "item", "email"} {
		opt := parquettest.MessageOpt{SourceID: other, MessageType: typ, SentAt: base.Add(time.Duration(i) * time.Hour), Subject: typ, SenderID: &alice}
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
	// Microseconds distinguish imported chat timestamps and adjacent date bounds.
	for _, microsecond := range []int{100, 200} {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: fmt.Sprintf("Precision %d", microsecond), SentAt: base.Add(10*time.Hour + time.Duration(microsecond)*time.Microsecond)})
	}
	for _, microsecond := range []int{200, 100} {
		b.AddMessage(parquettest.MessageOpt{SourceID: other, MessageType: "whatsapp", ConversationID: 901, ConversationType: "group_chat", ConversationTitle: "Precision chat", SentAt: base.Add(11*time.Hour + time.Duration(microsecond)*time.Microsecond)})
	}
	b.AddConversationParticipant(900, bob)
	b.AddAttachment(2, 256, "chat.txt")
	// These rows compare UTC instants whose textual ordering disagrees.
	b.Messages[2].SentAt = base.Add(30 * time.Minute)
	for _, s := range b.Sources {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO sources(id, source_type, identifier) VALUES(?, ?, ?)", s.ID, s.SourceType, s.AccountEmail)
		require.NoError(err)
	}
	for _, c := range b.Conversations {
		src := source
		for _, m := range b.Messages {
			if m.ConversationID == c.ID {
				src = m.SourceID
				break
			}
		}
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title) VALUES(?,?,?,?,?)", c.ID, src, c.SourceConversationID, c.ConversationType, c.Title)
		require.NoError(err)
	}
	for _, p := range b.Participants {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO participants(id,email_address,domain,display_name,phone_number) VALUES(?,?,?,?,NULLIF(?,''))", p.ID, p.Email, p.Domain, p.DisplayName, p.PhoneNumber)
		require.NoError(err)
	}
	for i, m := range b.Messages {
		var sent any = m.SentAt
		if i == 2 {
			sent = m.SentAt.Format(time.RFC3339)
		}
		_, err := st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at,sender_id,has_attachments,deleted_from_source_at,list_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, m.ID, m.SourceID, m.SourceMessageID, m.ConversationID, m.ResolvedMessageType(), m.Subject, m.Snippet, sent, m.SenderID, m.HasAttachments, m.DeletedFromSourceAt, m.ListID)
		require.NoError(err)
	}
	for _, r := range b.Recipients {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name,email_address) VALUES(?,?,?,?,NULLIF(?,''))", r.MessageID, r.ParticipantID, r.Type, r.DisplayName, r.EmailAddress)
		require.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), "INSERT INTO conversation_participants(conversation_id,participant_id) VALUES(900,?)", bob)
	require.NoError(err)
	for _, a := range b.Attachments {
		_, err := st.DB().ExecContext(t.Context(), "INSERT INTO attachments(id,message_id,size,filename,storage_path) VALUES(?,?,?,?,?)", a.ID, a.MessageID, a.Size, a.Filename, "synthetic")
		require.NoError(err)
	}
	// Export omits internally deleted rows and unsent rows.
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,deleted_at) VALUES(90,1,'hidden',200,'email','2026-08-01','2026-08-02'),(91,1,'unsent',200,'email',NULL,NULL)`)
	require.NoError(err)
	// One Gmail email is in the Inbox and unread; the others have no labels
	// and unknown state. The cache carries the state the archive projects.
	for _, m := range b.Messages {
		if m.SourceID == source && m.ResolvedMessageType() == "email" {
			_, err := st.DB().ExecContext(t.Context(), `INSERT INTO labels(id, source_id, source_label_id, name, label_type)
				VALUES (9001, ?, 'INBOX', 'Inbox', 'system'), (9002, ?, 'UNREAD', 'Unread', 'system')`, source, source)
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_labels(message_id, label_id) VALUES (?, 9001), (?, 9002)`, m.ID, m.ID)
			require.NoError(err)
			break
		}
	}
	rows, err := st.DB().QueryContext(t.Context(), "SELECT message_id, inbox_state, read_state FROM ("+store.MailboxStateSelectSQL("")+") state")
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var inbox, read string
		require.NoError(rows.Scan(&id, &inbox, &read))
		b.MailboxStates = append(b.MailboxStates, fmt.Sprintf("(%d::BIGINT, '%s', '%s')", id, inbox, read))
	}
	require.NoError(rows.Err())
	require.NotEmpty(b.MailboxStates)
	live := NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(live.Close()) })
	return sqliteExploreFixture{live, buildEngine(b), st, path}
}

func TestNewMailRoomCounterparts(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("owner@example.com")
	room := b.AddParticipant("room@resource.calendar.google.com", "resource.calendar.google.com", "Room")
	linked := b.AddParticipant("linked@resource.calendar.google.com", "resource.calendar.google.com", "Linked")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.LinkCluster(linked, alice)
	b.AddFrom(b.AddMessage(parquettest.MessageOpt{SourceID: source}), alice, "Alice")
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	engine := buildEngine(b)
	engine.live = NewLiveExploreEngine(st.DB(), path)
	_, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(t, err)
	for _, p := range b.Participants {
		_, err = st.DB().ExecContext(t.Context(), "INSERT INTO participants(id,email_address,domain,display_name) VALUES (?,?,?,?)", p.ID, p.Email, p.Domain, p.DisplayName)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), "INSERT INTO account_identities(source_id,address) VALUES (?,?)", source, "owner@example.com")
	require.NoError(t, err)
	for _, id := range []int64{room, linked} {
		key := fmt.Sprintf("invite-%d", id)
		thread, err := st.EnsureConversationWithType(source, key, "email", "Invite")
		require.NoError(t, err)
		messageID, err := st.UpsertMessage(&store.Message{
			SourceID: source, SourceMessageID: key, ConversationID: thread, MessageType: "email",
			SenderID: sql.NullInt64{Int64: alice, Valid: true}, SentAt: sql.NullTime{Time: time.Now(), Valid: true},
		})
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), "INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES (?,?,'to'),(?,?,'to')", messageID, id, messageID, owner)
		require.NoError(t, err)
	}
	page, err := engine.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(t, err)
	added, err := engine.AddNewMail(t.Context(), page, 10)
	require.NoError(t, err)
	require.Equal(t, 2, added)
	for _, row := range page.Rows {
		if !row.NotInCache {
			continue
		}
		if slices.Contains(row.ParticipantIDs, room) {
			assert.Nil(t, row.CounterpartParticipantID)
			assert.Contains(t, row.ParticipantLabels, "Room")
		} else {
			assert.Equal(t, &linked, row.CounterpartParticipantID)
		}
	}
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
		request  query.ExploreRequest
		wantRows bool
	}{
		{"all", query.ExploreRequest{}, true},
		{"microsecond dates", query.ExploreRequest{Context: query.Context{After: &precisionAfter, Before: &precisionBefore}}, true},
		{"source", query.ExploreRequest{Context: query.Context{SourceIDs: []int64{2}}}, true},
		{"account", query.ExploreRequest{Context: query.Context{AccountScopes: []search.AccountScope{{SourceID: new(int64(1)), Unattributed: true}}}}, true},
		{"dates", query.ExploreRequest{Context: query.Context{After: &after, Before: &before}}, true},
		{"kind", query.ExploreRequest{Context: query.Context{Kinds: []query.EntryKind{query.EntryConversation}}}, true},
		{"type", query.ExploreRequest{Context: query.Context{MessageTypes: []string{"email"}}}, true},
		{"provider state", query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}}, true},
		{"domain", query.ExploreRequest{Context: query.Context{Domains: []string{"ömail.test"}}}, true},
		{"unicode domain", query.ExploreRequest{Context: query.Context{Domains: []string{"ÖMAIL.TEST"}}}, true},
		{"unicode envelope", query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, EmailIdentifier: "ÄLÏCE@example.test", Direction: query.IdentityDirectionSender}}}, true},
		{"domain conjunction", query.ExploreRequest{Context: query.Context{Domains: []string{"example.test"}, AdditionalDomainGroups: [][]string{{"ömail.test"}}}}, true},
		{"provider state with domain conjunction", query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}, Domains: []string{"example.test"}, AdditionalDomainGroups: [][]string{{"ömail.test"}}}}, true},
		{"mailing list", query.ExploreRequest{Context: query.Context{MailingLists: []string{"<LÏST@example.test>"}}}, true},
		{"list conjunction", query.ExploreRequest{Context: query.Context{MailingLists: []string{"<lïst@example.test>"}, AdditionalMailingListGroups: [][]string{{"<LÏST@example.test>"}}}}, true},
		{"active", query.ExploreRequest{Context: query.Context{Deletion: query.DeletionActive}}, true},
		{"deleted", query.ExploreRequest{Context: query.Context{Deletion: query.DeletionDeleted}}, true},
		{"full text", query.ExploreRequest{Search: query.SearchSpec{Mode: query.SearchFullText, Query: "fixture", CandidateMessageIDs: []int64{1, 2, 3}, LexicalIndexRevision: "fts5:fixture"}}, true},
		{"empty full text", query.ExploreRequest{Search: query.SearchSpec{Mode: query.SearchFullText, Query: "missing", CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:fixture"}}, false},
		{"page", query.ExploreRequest{Page: query.PageSpec{Limit: 2, Offset: 1}}, true},
		{"past end", query.ExploreRequest{Page: query.PageSpec{Limit: 2, Offset: 100}}, false},
		{"oldest first", query.ExploreRequest{Sort: []query.SortSpec{{Field: "sent_at", Direction: query.SortDirectionAsc}}}, true},
		{"oldest first page", query.ExploreRequest{Sort: []query.SortSpec{{Field: "sent_at", Direction: query.SortDirectionAsc}}, Page: query.PageSpec{Limit: 2, Offset: 1}}, true},
		{"identity any", query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, Direction: query.IdentityDirectionAny}}}, true},
		{"identity sender", query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{1}, Direction: query.IdentityDirectionSender}}}, true},
		{"identity recipient", query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{SourceID: 1, ParticipantIDs: []int64{2}, Direction: query.IdentityDirectionRecipient}}}, true},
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

func TestSQLiteExploreRepairsInvalidParticipantLabels(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	fixture := liveExploreFixture(t)
	_, err := fixture.store.DB().ExecContext(t.Context(), "UPDATE participants SET display_name=? WHERE id=2", "Bo\xffb")
	requirements.NoError(err)
	before := time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC)
	page, err := fixture.live.Explore(t.Context(), query.ExploreRequest{Context: query.Context{SourceIDs: []int64{1}, Before: &before}})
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
	var ids []int64
	for _, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
		room, err := st.EnsureConversationWithType(source.ID, string(tier), "group_chat", string(tier)+" room")
		requirements.NoError(err)
		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, string(tier), tier))
		id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room,
			SourceMessageID: string(tier), MessageType: "slack", SentAt: sentAt})
		requirements.NoError(err)
		ids = append(ids, id)
	}

	page, err := fixture.live.Explore(t.Context(), query.ExploreRequest{Context: query.Context{SourceIDs: []int64{source.ID}}})
	requirements.NoError(err)
	assertions.Equal(int64(1), page.TotalCount)
	requirements.Len(page.Rows, 1)
	assertions.Equal("full room", page.Rows[0].Title)

	candidates, err := fixture.live.Explore(t.Context(), query.ExploreRequest{
		Search: query.SearchSpec{Mode: query.SearchFullText, CandidateMessageIDs: ids, LexicalIndexRevision: "fts5:fixture"},
	})
	requirements.NoError(err)
	assertions.Equal(page.Rows, candidates.Rows)
	assertions.Equal(page.TotalCount, candidates.TotalCount)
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
	initial, err := live.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	again, err := live.Explore(t.Context(), query.ExploreRequest{})
	require.NoError(err)
	assert.Equal(initial.CacheRevision, again.CacheRevision)
	ctx, release, version, err := live.BeginExploreSnapshot(t.Context())
	require.NoError(err)
	// The listing stays on its original snapshot after a writer commits.
	_, err = writer.DB().ExecContext(t.Context(), "INSERT INTO messages(source_id,source_message_id,conversation_id,message_type,sent_at) VALUES(1,'new',200,'email','2026-09-01')")
	require.NoError(err)
	inside, err := live.Explore(ctx, query.ExploreRequest{})
	require.NoError(err)
	assert.Equal(version, inside.CacheRevision)
	assert.Equal(initial.Rows, inside.Rows)
	assert.Equal(initial.TotalCount, inside.TotalCount)
	release()
	next, err := live.Explore(t.Context(), query.ExploreRequest{})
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
		_, end, _, err := live.BeginExploreSnapshot(cancelled)
		require.NoError(err)
		cancel()
		// Wait for database/sql's cancellation rollback to finish.
		// go-sqlite3 1.14.55 can roll that transaction back without
		// discarding the reader, so the next read may keep the same revision.
		synctest.Wait()
		end()
		result, err := live.Explore(t.Context(), query.ExploreRequest{})
		require.NoError(err)
		assert.NotEmpty(result.Rows)
		assert.NotEmpty(result.CacheRevision)
	})
}

func TestSQLiteExploreRefusesCacheOperations(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	live := liveExploreFixture(t).live
	after := time.Unix(0, 0).UTC()
	_, err := live.Explore(t.Context(), query.ExploreRequest{Context: query.Context{Timezone: "Invalid/Zone", After: &after}})
	require.ErrorIs(t, err, query.ErrInvalidExploreRequest)
	for _, c := range []query.Context{{Timezone: "America/New_York"}, {Timezone: "UTC", After: &after}} {
		result, err := live.Explore(t.Context(), query.ExploreRequest{Context: c})
		if assert.NoError(err, c.Timezone) {
			assert.NotEmpty(result.Rows)
		}
	}
	for name, request := range map[string]query.ExploreRequest{
		"timezone":                {Context: query.Context{Timezone: "America/New_York", After: &after}},
		"participant":             {Context: query.Context{ParticipantIDs: []int64{1}}},
		"participant conjunction": {Context: query.Context{AdditionalParticipantGroups: [][]int64{{1}}}},
		"sent only":               {SentOnly: true}, "person interactions": {PersonInteractionsOnly: true},
		"semantic": {Search: query.SearchSpec{Mode: query.SearchSemantic}}, "hybrid": {Search: query.SearchSpec{Mode: query.SearchHybrid}},
	} {
		_, err := live.Explore(t.Context(), request)
		var unavailable *cachepub.CacheUnavailableError
		assert.ErrorAs(err, &unavailable, name)
	}
}

func conversationCounterpartFixture(t *testing.T, accountIdentity, inboundLatest, secondOwner bool) sqliteExploreFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.db")
	st, err := store.OpenForTest(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	require.NoError(t, st.InitSchema())
	b := parquettest.NewBuilder(t)
	identifier := "chat"
	if accountIdentity {
		identifier = "owner@example.test"
	}
	source := b.AddSourceWithType(identifier, "whatsapp")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	var ownerTwo int64
	if secondOwner {
		ownerTwo = b.AddParticipant("owner2@example.test", "example.test", "Owner Two")
		b.AddConversationParticipant(900, ownerTwo)
	}
	var alias int64
	if accountIdentity {
		alias = b.AddParticipant("alias@example.test", "example.test", "Owner alias")
		b.LinkCluster(owner, alias)
		b.AddOwnerParticipant(source, owner)
		b.AddConversationParticipant(900, alias)
	}
	bob := b.AddParticipant("bob@example.test", "example.test", "Bob")
	b.AddConversationParticipant(900, owner)
	b.AddConversationParticipant(900, bob)
	sender := owner
	if accountIdentity {
		sender = bob
	}
	at := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "direct_chat", MessageType: "whatsapp", SenderID: &sender, IsFromMe: !accountIdentity, SentAt: at})
	if secondOwner {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "direct_chat", MessageType: "whatsapp", SenderID: &ownerTwo, IsFromMe: true, SentAt: at.Add(time.Minute)})
	}
	if inboundLatest {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "direct_chat", MessageType: "whatsapp", SenderID: &bob, SentAt: at.Add(time.Hour)})
	}
	for _, src := range b.Sources {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO sources(id, source_type, identifier) VALUES (?, ?, ?)`, src.ID, src.SourceType, src.AccountEmail)
		require.NoError(t, err)
	}
	for _, participant := range b.Participants {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participants(id,email_address,domain,display_name) VALUES (?, ?, ?, ?)`, participant.ID, participant.Email, participant.Domain, participant.DisplayName)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES (900,?, 'direct', 'direct_chat')`, source)
	require.NoError(t, err)
	for _, participant := range b.ConversationParticipants {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversation_participants(conversation_id,participant_id) VALUES (?,?)`, participant.ConversationID, participant.ParticipantID)
		require.NoError(t, err)
	}
	if accountIdentity {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO account_identities(source_id, address) VALUES (?, 'owner@example.test')`, source)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participant_links(participant_a,participant_b) VALUES (?,?)`, owner, alias)
		require.NoError(t, err)
	}
	for _, message := range b.Messages {
		_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sender_id,is_from_me,source_is_from_me,sent_at) VALUES (?,?,?,?,?,?,?,?,?)`, message.ID, message.SourceID, message.SourceMessageID, message.ConversationID, message.MessageType, message.SenderID, message.IsFromMe, message.IsFromMe, message.SentAt)
		require.NoError(t, err)
	}
	live := NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(t, live.Close()) })
	return sqliteExploreFixture{live, buildEngine(b), st, path}
}

func TestExploreConversationCounterpartAcrossEngines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		accountIdentity bool
		inboundLatest   bool
		secondOwner     bool
	}{
		{name: "inbound with owner alias", accountIdentity: true},
		{name: "inbound after two unlinked outgoing owners", inboundLatest: true, secondOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := conversationCounterpartFixture(t, tc.accountIdentity, tc.inboundLatest, tc.secondOwner)
			request := query.ExploreRequest{}
			live, err := fixture.live.Explore(t.Context(), request)
			require.NoError(t, err)
			fast, legacy := runExploreBothPaths(t, fixture.cache, request)
			for name, page := range map[string]*query.ExploreResponse{"sqlite": live, "duckdb fast": fast, "duckdb logical": legacy} {
				t.Run(name, func(t *testing.T) {
					require.Len(t, page.Rows, 1)
					assert.Equal(t, "Bob", page.Rows[0].CounterpartLabel)
				})
			}
		})
	}
}
