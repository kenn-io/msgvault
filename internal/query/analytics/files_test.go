package analytics

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestPersonFileMatchCTEsBoundsRoleAggregationToAttachmentMessages(t *testing.T) {
	dbtest.SkipIfPostgres(t, "DuckDB fixtures run on DuckDB only")
	t.Parallel()
	requirements := require.New(t)
	db, err := sql.Open("duckdb", "")
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(db.Close()) })

	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE messages AS
		SELECT i::BIGINT AS id, 2::BIGINT AS sender_id, 700::BIGINT AS conversation_id, false AS is_from_me
		FROM generate_series(1, 10) rows(i);
		CREATE TABLE conversations(id BIGINT, conversation_type VARCHAR);
		INSERT INTO conversations VALUES (700, 'channel');
		CREATE TABLE conversation_participants(conversation_id BIGINT, participant_id BIGINT);
		INSERT INTO conversation_participants VALUES (700, 1);
		CREATE TABLE message_recipients(message_id BIGINT, participant_id BIGINT, recipient_type VARCHAR);
		CREATE TABLE attachments(attachment_id BIGINT, message_id BIGINT);
		INSERT INTO attachments VALUES (1, 10);
	`)
	requirements.NoError(err)

	ctes, args := personFileMatchCTEs(query.PersonFileScope{
		ParticipantIDs: []int64{1},
		Directions:     []query.PersonFileDirection{query.PersonFileGroup},
	})
	var aggregatedMessages int64
	err = db.QueryRowContext(
		t.Context(),
		"WITH "+ctes+" SELECT COUNT(*) FROM person_matches_unfiltered", args...).Scan(&aggregatedMessages)
	requirements.NoError(err)
	requirements.Equal(int64(1), aggregatedMessages,
		"role aggregation must exclude rostered channel messages without attachments")
}

func BenchmarkPersonFileMatchCTEs(b *testing.B) {
	db, err := sql.Open("duckdb", "")
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })

	_, err = db.ExecContext(b.Context(), `
		CREATE TABLE messages AS
		SELECT i::BIGINT AS id, 2::BIGINT AS sender_id, 700::BIGINT AS conversation_id, false AS is_from_me
		FROM generate_series(1, 100000) rows(i);
		CREATE TABLE conversations(id BIGINT, conversation_type VARCHAR);
		INSERT INTO conversations VALUES (700, 'channel');
		CREATE TABLE conversation_participants(conversation_id BIGINT, participant_id BIGINT);
		INSERT INTO conversation_participants VALUES (700, 1);
		CREATE TABLE message_recipients(message_id BIGINT, participant_id BIGINT, recipient_type VARCHAR);
		CREATE TABLE attachments(attachment_id BIGINT, message_id BIGINT);
		INSERT INTO attachments VALUES (1, 100000);
	`)
	require.NoError(b, err)

	ctes, args := personFileMatchCTEs(query.PersonFileScope{
		ParticipantIDs: []int64{1},
		Directions:     []query.PersonFileDirection{query.PersonFileGroup},
	})
	stmt := "WITH " + ctes + " SELECT COUNT(*) FROM person_matches_unfiltered"
	for b.Loop() {
		var aggregatedMessages int64
		require.NoError(b, db.QueryRowContext(b.Context(), stmt, args...).Scan(&aggregatedMessages))
		require.Equal(b, int64(1), aggregatedMessages)
	}
}

func TestSearchFilesAppliesCanonicalContextAndFileFilters(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceA := b.AddSourceWithType("archive-a@example.com", "gmail")
	sourceB := b.AddSourceWithType("archive-b@example.com", "imap")
	person := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	other := b.AddParticipant("bob@example.net", "example.net", "Bob Example")
	inside := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	after := inside.Add(-time.Hour)
	before := inside.Add(time.Hour)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, ConversationID: 71, Subject: "Containing item", SentAt: inside})
	b.AddFrom(first, person, "Alice")
	b.AddAttachmentWithMIME(41, first, 2048, "Quarterly Report.PDF", "application/pdf")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, ConversationID: 72, Subject: "Wrong person", SentAt: inside})
	b.AddFrom(second, other, "Bob")
	b.AddAttachmentWithMIME(42, second, 1024, "quarterly-report.pdf", "application/pdf")
	third := b.AddMessage(parquettest.MessageOpt{SourceID: sourceB, ConversationID: 73, Subject: "Wrong source", SentAt: inside})
	b.AddFrom(third, person, "Alice")
	b.AddAttachmentWithMIME(43, third, 512, "quarterly-report.pdf", "application/pdf")

	result, err := buildEngine(b).SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			SourceIDs: []int64{sourceA}, ParticipantIDs: []int64{person}, Domains: []string{"example.com"},
			After: &after, Before: &before,
		}},
		FilenameQuery: "report", MIMEFamilies: []query.FileMIMEFamily{query.FileMIMEPDF},
		Sort: query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1)
	file := result.Files[0]
	assertions.Equal(int64(41), file.ID)
	assertions.Equal("source:1:message:msg1:file:41", file.Key)
	assertions.Equal("source:1:message:msg1", file.EntryKey)
	assertions.Equal(int64(71), file.ConversationID)
	assertions.Equal("Containing item", file.ContainingTitle)
	assertions.Equal("application/pdf", file.MimeType)
	assertions.Equal(query.FileMIMEPDF, file.MIMEFamily)
	assertions.Equal([]int64{person}, file.ParticipantIDs)
	assertions.Equal([]string{"Alice Example"}, file.ParticipantLabels)
	assertions.Equal(int64(1), result.TotalCount)
	assertions.NotEmpty(result.CacheRevision)
}

func TestSearchFilesRestrictsVisualCandidateAttachmentIDsAfterHardFilters(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Visual candidates"})
	b.AddAttachmentWithMIME(71, message, 10, "first.png", "image/png")
	b.AddAttachmentWithMIME(72, message, 20, "second.pdf", "application/pdf")
	b.AddAttachmentWithMIME(73, message, 30, "third.png", "image/png")

	result, err := buildEngine(b).SearchFiles(t.Context(), query.FileSearchRequest{
		AttachmentIDs: []int64{72, 73}, MIMEFamilies: []query.FileMIMEFamily{query.FileMIMEImage},
		Sort: query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1)
	assertions.Equal(int64(73), result.Files[0].ID)
	assertions.Equal(int64(1), result.TotalCount)
}

func TestFilesIdentityPredicateSeparatesDirectionsAndSources(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	sourceA := b.AddSource("archive-a@example.com")
	sourceB := b.AddSource("archive-b@example.com")
	identityID := b.AddParticipant("identity@example.com", "example.com", "Identity")
	otherID := b.AddParticipant("other@example.net", "example.net", "Other")
	base := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)

	sent := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "sent", SentAt: base})
	b.AddFrom(sent, identityID, "Identity")
	b.AddTo(sent, otherID, "Other")
	b.AddAttachmentWithMIME(801, sent, 10, "sent.pdf", "application/pdf")
	received := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "received", SentAt: base.Add(-time.Hour)})
	b.AddFrom(received, otherID, "Other")
	b.AddRecipient(received, identityID, "bcc", "Identity")
	b.AddAttachmentWithMIME(802, received, 20, "received.pdf", "application/pdf")
	otherSource := b.AddMessage(parquettest.MessageOpt{SourceID: sourceB, Subject: "other source", SentAt: base.Add(time.Hour)})
	b.AddFrom(otherSource, identityID, "Identity")
	b.AddAttachmentWithMIME(803, otherSource, 30, "other-source.pdf", "application/pdf")

	engine := buildEngine(b)
	search := func(direction query.IdentityDirection) *query.FileSearchResponse {
		result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
			Explore: query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{
				SourceID: sourceA, ParticipantIDs: []int64{identityID}, Direction: direction,
			}}},
			Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err)
		return result
	}

	sender := search(query.IdentityDirectionSender)
	requirements.Len(sender.Files, 1)
	assertions.Equal("sent.pdf", sender.Files[0].Filename)
	assertions.Equal(sourceA, sender.Files[0].SourceID)
	assertions.Equal(int64(1), sender.TotalCount)

	recipient := search(query.IdentityDirectionRecipient)
	requirements.Len(recipient.Files, 1)
	assertions.Equal("received.pdf", recipient.Files[0].Filename)
	assertions.Equal(sourceA, recipient.Files[0].SourceID)
	assertions.Equal(int64(1), recipient.TotalCount)

	anyDirection := search(query.IdentityDirectionAny)
	requirements.Len(anyDirection.Files, 2)
	assertions.Equal([]string{"sent.pdf", "received.pdf"}, []string{anyDirection.Files[0].Filename, anyDirection.Files[1].Filename})
	assertions.Equal(int64(2), anyDirection.TotalCount)

	grouped, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{
		Explore: query.ExploreRequest{Context: query.Context{Identity: &query.IdentityPredicate{
			SourceID: sourceA, ParticipantIDs: []int64{identityID}, Direction: query.IdentityDirectionAny,
		}}},
		Dimension: "source", Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(grouped.Rows, 1)
	assertions.Equal("1", grouped.Rows[0].Key)
	assertions.Equal(int64(2), grouped.Rows[0].Count)
}

func TestSearchFilesPersonScopeSeparatesDirectionsAndPreservesProvenance(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	alias := b.AddParticipant("person.alias@example.net", "example.net", "Person Alias")
	other := b.AddParticipant("other@example.org", "example.org", "Other")
	base := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	groupConversation := int64(701)
	incoming := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: groupConversation, ConversationType: "group_chat",
		Subject: "from person", SentAt: base, SenderID: &person,
	})
	b.AddFrom(incoming, person, "Person")
	b.AddConversationParticipant(groupConversation, person)
	b.AddConversationParticipant(groupConversation, other)
	b.AddAttachmentWithMIME(901, incoming, 10, "from-person.png", "image/png")

	outgoing := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, Subject: "to person", SentAt: base.Add(-time.Hour), SenderID: &other,
	})
	b.AddTo(outgoing, alias, "Person Alias")
	b.AddCc(outgoing, person, "Person")
	b.AddRecipient(outgoing, alias, "bcc", "Person Alias")
	b.AddAttachmentWithMIME(902, outgoing, 20, "to-person.pdf", "application/pdf")

	groupOnlyConversation := int64(702)
	groupOnly := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: groupOnlyConversation, ConversationType: "channel",
		Subject: "group exchange", SentAt: base.Add(-2 * time.Hour), SenderID: &other,
	})
	b.AddConversationParticipant(groupOnlyConversation, person)
	b.AddConversationParticipant(groupOnlyConversation, other)
	b.AddAttachmentWithMIME(903, groupOnly, 30, "group-only.mp4", "video/mp4")

	directConversation := int64(703)
	directRosterOnly := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: directConversation, ConversationType: "direct_chat",
		Subject: "direct roster", SentAt: base.Add(-3 * time.Hour), SenderID: &other,
	})
	b.AddConversationParticipant(directConversation, person)
	b.AddAttachmentWithMIME(904, directRosterOnly, 40, "direct-roster.txt", "text/plain")

	legacyConversation := int64(704)
	legacyRosterOnly := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: legacyConversation, ConversationType: "legacy_chat",
		Subject: "legacy roster", SentAt: base.Add(-4 * time.Hour), SenderID: &other,
	})
	b.AddConversationParticipant(legacyConversation, person)
	b.AddAttachmentWithMIME(907, legacyRosterOnly, 45, "legacy-roster.txt", "text/plain")

	deletedAt := base.Add(time.Hour)
	deletedFromSource := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, Subject: "deleted from source", SentAt: base.Add(time.Hour),
		SenderID: &person, DeletedFromSourceAt: &deletedAt,
	})
	b.AddAttachmentWithMIME(905, deletedFromSource, 50, "deleted-source.pdf", "application/pdf")
	internallyDeleted := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, Subject: "internally deleted", SentAt: base.Add(2 * time.Hour),
		SenderID: &person, InternalDeletedAt: &deletedAt,
	})
	b.AddAttachmentWithMIME(906, internallyDeleted, 60, "deleted-internal.pdf", "application/pdf")

	engine := buildEngine(b)
	search := func(directions ...query.PersonFileDirection) *query.FileSearchResponse {
		result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
			Explore: query.ExploreRequest{Context: query.Context{Deletion: query.DeletionActive}},
			Person:  &query.PersonFileScope{ParticipantIDs: []int64{person, alias}, Directions: directions},
			Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err)
		return result
	}

	fromPerson := search(query.PersonFileFromPerson)
	requirements.Len(fromPerson.Files, 1)
	assertions.Equal("from-person.png", fromPerson.Files[0].Filename)
	requirements.NotNil(fromPerson.Files[0].PersonProvenance)
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person},
		Roles:          []query.PersonFileRole{query.PersonFileRoleFrom, query.PersonFileRoleConversationMember},
		Directions:     []query.PersonFileDirection{query.PersonFileFromPerson, query.PersonFileGroup},
	}, fromPerson.Files[0].PersonProvenance)

	toPerson := search(query.PersonFileToPerson)
	requirements.Len(toPerson.Files, 2)
	assertions.Equal([]string{"to-person.pdf", "direct-roster.txt"}, []string{
		toPerson.Files[0].Filename, toPerson.Files[1].Filename,
	})
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person, alias},
		Roles:          []query.PersonFileRole{query.PersonFileRoleTo, query.PersonFileRoleCC, query.PersonFileRoleBCC},
		Directions:     []query.PersonFileDirection{query.PersonFileToPerson},
	}, toPerson.Files[0].PersonProvenance)
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person}, Roles: []query.PersonFileRole{query.PersonFileRoleTo},
		Directions: []query.PersonFileDirection{query.PersonFileToPerson},
	}, toPerson.Files[1].PersonProvenance)

	group := search(query.PersonFileGroup)
	requirements.Len(group.Files, 2)
	assertions.Equal([]string{"from-person.png", "group-only.mp4"},
		[]string{group.Files[0].Filename, group.Files[1].Filename})
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person}, Roles: []query.PersonFileRole{query.PersonFileRoleConversationMember},
		Directions: []query.PersonFileDirection{query.PersonFileGroup},
	}, group.Files[1].PersonProvenance)

	allDirections := search(query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup)
	requirements.Len(allDirections.Files, 4)
	assertions.Equal([]int64{901, 902, 903, 904}, []int64{
		allDirections.Files[0].ID, allDirections.Files[1].ID,
		allDirections.Files[2].ID, allDirections.Files[3].ID,
	})
	assertions.Equal(int64(4), allDirections.TotalCount)

	defaultScope, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{Deletion: query.DeletionActive}},
		Person: &query.PersonFileScope{
			ParticipantIDs: []int64{person, alias},
			Directions: []query.PersonFileDirection{
				query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup,
			},
			IncludeUnclassifiedRosterRows: true,
		},
		Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(defaultScope.Files, 5)
	assertions.Equal([]int64{901, 902, 903, 904, 907}, []int64{
		defaultScope.Files[0].ID, defaultScope.Files[1].ID, defaultScope.Files[2].ID,
		defaultScope.Files[3].ID, defaultScope.Files[4].ID,
	})
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person}, Roles: []query.PersonFileRole{query.PersonFileRoleConversationMember},
		Directions: []query.PersonFileDirection{query.PersonFileGroup},
	}, defaultScope.Files[4].PersonProvenance)
	assertions.Equal(int64(5), defaultScope.TotalCount)

	unrestricted, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Person: &query.PersonFileScope{
			ParticipantIDs: []int64{person, alias},
			Directions:     []query.PersonFileDirection{query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup},
		},
		Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(unrestricted.Files, 5)
	assertions.Equal([]int64{905, 901, 902, 903, 904}, []int64{
		unrestricted.Files[0].ID, unrestricted.Files[1].ID,
		unrestricted.Files[2].ID, unrestricted.Files[3].ID, unrestricted.Files[4].ID,
	})
	assertions.Equal(int64(5), unrestricted.TotalCount)

	deletedOnly, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{Deletion: query.DeletionDeleted}},
		Person:  &query.PersonFileScope{ParticipantIDs: []int64{person, alias}, Directions: []query.PersonFileDirection{query.PersonFileFromPerson}},
		Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(deletedOnly.Files, 1)
	assertions.Equal(int64(905), deletedOnly.Files[0].ID)
	assertions.Equal(int64(1), deletedOnly.TotalCount)
}

func TestSearchFilesPersonScopeDirectChatSenderUsesWholeCluster(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	alias := b.AddParticipant("person.alias@example.net", "example.net", "Person Alias")
	other := b.AddParticipant("other@example.org", "example.org", "Other")
	base := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

	nullSender := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 801, ConversationType: "direct_chat",
		Subject: "null sender", SentAt: base,
	})
	b.AddFrom(nullSender, alias, "Person Alias")
	b.AddConversationParticipant(801, person)
	b.AddAttachmentWithMIME(1001, nullSender, 10, "null-sender.txt", "text/plain")

	linkedSender := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 802, ConversationType: "direct_chat",
		Subject: "linked sender", SentAt: base.Add(-time.Hour), SenderID: &alias,
	})
	b.AddConversationParticipant(802, person)
	b.AddAttachmentWithMIME(1002, linkedSender, 20, "linked-sender.txt", "text/plain")

	otherSender := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 803, ConversationType: "direct_chat",
		Subject: "other sender", SentAt: base.Add(-2 * time.Hour), SenderID: &other,
	})
	b.AddConversationParticipant(803, person)
	b.AddAttachmentWithMIME(1003, otherSender, 30, "to-person.txt", "text/plain")

	authorless := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 804, ConversationType: "direct_chat",
		Subject: "authorless", SentAt: base.Add(-3 * time.Hour), IsFromMe: false,
	})
	b.AddConversationParticipant(804, person)
	b.AddAttachmentWithMIME(1004, authorless, 40, "authorless.txt", "text/plain")

	engine := buildEngine(b)
	search := func(direction query.PersonFileDirection) *query.FileSearchResponse {
		result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
			Explore: query.ExploreRequest{Context: query.Context{Deletion: query.DeletionActive}},
			Person:  &query.PersonFileScope{ParticipantIDs: []int64{person, alias}, Directions: []query.PersonFileDirection{direction}},
			Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
		})
		requirements.NoError(err)
		return result
	}

	fromPerson := search(query.PersonFileFromPerson)
	requirements.Len(fromPerson.Files, 2)
	assertions.Equal([]string{"null-sender.txt", "linked-sender.txt"}, []string{
		fromPerson.Files[0].Filename, fromPerson.Files[1].Filename,
	})
	for _, file := range fromPerson.Files {
		requirements.NotNil(file.PersonProvenance)
		assertions.Equal([]query.PersonFileDirection{query.PersonFileFromPerson}, file.PersonProvenance.Directions)
	}

	toPerson := search(query.PersonFileToPerson)
	requirements.Len(toPerson.Files, 1)
	assertions.Equal("to-person.txt", toPerson.Files[0].Filename)
	requirements.NotNil(toPerson.Files[0].PersonProvenance)
	assertions.Equal([]query.PersonFileDirection{query.PersonFileToPerson}, toPerson.Files[0].PersonProvenance.Directions)

	unclassified, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{Deletion: query.DeletionActive}},
		Person: &query.PersonFileScope{
			ParticipantIDs: []int64{person, alias},
			Directions: []query.PersonFileDirection{
				query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup,
			},
			IncludeUnclassifiedRosterRows: true,
		},
		Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(unclassified.Files, 4)
	assertions.Equal([]string{"null-sender.txt", "linked-sender.txt", "to-person.txt", "authorless.txt"}, []string{
		unclassified.Files[0].Filename, unclassified.Files[1].Filename,
		unclassified.Files[2].Filename, unclassified.Files[3].Filename,
	})
	assertions.Equal(&query.PersonFileProvenance{
		ParticipantIDs: []int64{person},
		Roles:          []query.PersonFileRole{query.PersonFileRoleConversationMember},
		Directions:     []query.PersonFileDirection{query.PersonFileGroup},
	}, unclassified.Files[3].PersonProvenance)
}

func TestSearchFilesPersonScopeValidation(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	engine := buildEngine(b)

	tests := []struct {
		name  string
		scope query.PersonFileScope
	}{
		{name: "non-positive participant ID", scope: query.PersonFileScope{ParticipantIDs: []int64{0}, Directions: []query.PersonFileDirection{query.PersonFileFromPerson}}},
		{name: "missing directions", scope: query.PersonFileScope{ParticipantIDs: []int64{1}}},
		{name: "unknown direction", scope: query.PersonFileScope{ParticipantIDs: []int64{1}, Directions: []query.PersonFileDirection{"sideways"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{Person: &test.scope})
			require.ErrorIs(t, err, query.ErrInvalidExploreRequest)
		})
	}
}

func TestSearchFilesEmptyPersonPopulationReturnsNoFiles(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.test")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "unrelated"})
	b.AddAttachmentWithMIME(1, message, 10, "unrelated.pdf", "application/pdf")

	result, err := buildEngine(b).SearchFiles(t.Context(), query.FileSearchRequest{
		Person: &query.PersonFileScope{Directions: []query.PersonFileDirection{query.PersonFileFromPerson}},
		Page:   query.PageSpec{Limit: 10},
	})

	require.NoError(t, err)
	assert.Empty(t, result.Files)
	assert.Zero(t, result.TotalCount)
}

func TestSearchFilesFlattensSnippetMarkupInContainingTitle(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("meeting@example.com", "meeting")
	when := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, Subject: "", Snippet: "### Meeting notes\n- Action item", SentAt: when,
	})
	b.AddAttachmentWithMIME(61, message, 1024, "notes.pdf", "application/pdf")

	result, err := buildEngine(b).SearchFiles(t.Context(), query.FileSearchRequest{
		Sort: query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1)
	assertions.Equal("Meeting notes Action item", result.Files[0].ContainingTitle)
}

func TestSearchFilesPreservesSubjectContainingTitleWithMarkdownLikeCharacters(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	when := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, Subject: "Re: 2 ** 3 == 8?", Snippet: "### Meeting notes\n- Action item", SentAt: when,
	})
	b.AddAttachmentWithMIME(62, message, 1024, "notes.pdf", "application/pdf")

	result, err := buildEngine(b).SearchFiles(t.Context(), query.FileSearchRequest{
		Sort: query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1)
	assertions.Equal("Re: 2 ** 3 == 8?", result.Files[0].ContainingTitle)
}

func TestSearchFilesUsesStableDateNameAndSizeSorts(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	when := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Duplicates", SentAt: when})
	b.AddAttachmentWithMIME(51, message, 20, "same.png", "image/png")
	b.AddAttachmentWithMIME(52, message, 10, "same.png", "image/png")
	b.AddAttachmentWithMIME(53, message, 10, "alpha.png", "image/png")
	engine := buildEngine(b)

	tests := []struct {
		name      string
		sort      query.SortSpec
		wantFirst int64
	}{
		{name: "date", sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, wantFirst: 51},
		{name: "name", sort: query.SortSpec{Field: "filename", Direction: "asc"}, wantFirst: 53},
		{name: "size", sort: query.SortSpec{Field: "size", Direction: "asc"}, wantFirst: 53},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
				Sort: test.sort, Page: query.PageSpec{Limit: 1},
			})
			requirements.NoError(err)
			requirements.Len(result.Files, 1)
			assertions.Equal(test.wantFirst, result.Files[0].ID)
			assertions.Equal(int64(3), result.TotalCount)

			second, secondErr := engine.SearchFiles(t.Context(), query.FileSearchRequest{
				Sort: test.sort, Page: query.PageSpec{Limit: 1, Offset: 1},
			})
			requirements.NoError(secondErr)
			requirements.Len(second.Files, 1)
			assertions.NotEqual(result.Files[0].Key, second.Files[0].Key)
		})
	}
}

func TestSearchFilesNamesUnavailableCache(t *testing.T) {
	t.Parallel()
	engine, err := Open(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	_, err = engine.SearchFiles(t.Context(), query.FileSearchRequest{})
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, cachepub.CacheAbsent, unavailable.Readiness)
}

func TestGroupFilesUsesExactFilteredFilePopulation(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	sourceA := b.AddSourceWithType("archive-a@example.com", "gmail")
	sourceB := b.AddSourceWithType("archive-b@example.com", "imap")
	inside := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "First", SentAt: inside})
	b.AddAttachmentWithMIME(101, first, 100, "invoice-one.pdf", "application/pdf")
	b.AddAttachmentWithMIME(102, first, 25, "invoice-image.png", "image/png")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: sourceA, Subject: "Second", SentAt: inside.Add(-time.Hour)})
	b.AddAttachmentWithMIME(103, second, 200, "invoice-two.pdf", "application/pdf")
	third := b.AddMessage(parquettest.MessageOpt{SourceID: sourceB, Subject: "Other source", SentAt: inside})
	b.AddAttachmentWithMIME(104, third, 400, "invoice-three.pdf", "application/pdf")

	engine := buildEngine(b)
	request := query.FileGroupRequest{
		Explore:       query.ExploreRequest{Context: query.Context{SourceIDs: []int64{sourceA}}},
		FilenameQuery: "invoice", MIMEFamilies: []query.FileMIMEFamily{query.FileMIMEPDF},
		Dimension: "source", Sort: query.SortSpec{Field: "count", Direction: "desc"},
		Page: query.PageSpec{Limit: 10},
	}
	grouped, err := engine.GroupFiles(t.Context(), request)
	requirements.NoError(err)
	requirements.Equal(int64(1), grouped.TotalCount)
	requirements.Len(grouped.Rows, 1)
	assertions.Equal("1", grouped.Rows[0].Key)
	assertions.Equal(int64(2), grouped.Rows[0].Count)
	assertions.Equal(int64(300), grouped.Rows[0].EstimatedBytes)
	assertions.NotEmpty(grouped.CacheRevision)

	files, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: request.Explore, FilenameQuery: request.FilenameQuery, MIMEFamilies: request.MIMEFamilies,
		Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Equal(files.TotalCount, grouped.Rows[0].Count, "group count must equal filtered Files rows")
	request.Dimension = querydialect.TimeGranularityDay
	days, err := engine.GroupFiles(t.Context(), request)
	requirements.NoError(err)
	requirements.Len(days.Rows, 1)
	assertions.Equal("2026-07-18", days.Rows[0].Key)
	assertions.Equal(int64(2), days.Rows[0].Count)
}

func TestGroupFilesByMailingList(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.test")
	upper := "<Dev@Example.Test>"
	lower := "<dev@example.test>"
	digest := "<digest@example.test>"
	first := b.AddMessage(parquettest.MessageOpt{Subject: "First", ListID: &upper})
	b.AddAttachmentWithMIME(201, first, 100, "first.pdf", "application/pdf")
	second := b.AddMessage(parquettest.MessageOpt{Subject: "Second", ListID: &lower})
	b.AddAttachmentWithMIME(202, second, 25, "second.png", "image/png")
	third := b.AddMessage(parquettest.MessageOpt{Subject: "Third", ListID: &digest})
	b.AddAttachmentWithMIME(203, third, 50, "third.txt", "text/plain")
	withoutList := b.AddMessage(parquettest.MessageOpt{Subject: "No list"})
	b.AddAttachmentWithMIME(204, withoutList, 200, "fourth.pdf", "application/pdf")

	result, err := buildEngine(b).GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: "mailing_list",
		Sort:      query.SortSpec{Field: "count", Direction: "desc"},
		Page:      query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal("<Dev@Example.Test>", result.Rows[0].Key)
	assertions.Equal(int64(2), result.Rows[0].Count)
	assertions.Equal(int64(125), result.Rows[0].EstimatedBytes)
	assertions.Equal("<digest@example.test>", result.Rows[1].Key)
	assertions.Equal(int64(1), result.Rows[1].Count)
}

// TestGroupFilesMessageTypeCollapsesLegacyRowsIntoEmail pins the file-group
// side of the legacy-row rule: attachments on rows imported before
// message_type existed (blank value) are email files (see
// duckDBMessageTypeCondition and store.IsEmailMessageType), so the
// message-type dimension must fold them into the 'email' group instead of
// emitting a separate unlabeled row — and the 'email' file filter that group
// row drills into must reproduce the group row's count.
func TestGroupFilesMessageTypeCollapsesLegacyRowsIntoEmail(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	base := time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)
	typed := b.AddMessage(parquettest.MessageOpt{Subject: "typed email", MessageType: query.MessageTypeEmail, SentAt: base})
	b.AddAttachmentWithMIME(401, typed, 100, "typed.pdf", "application/pdf")
	legacy := b.AddMessage(parquettest.MessageOpt{Subject: "legacy email", LegacyEmptyMessageType: true, SentAt: base.Add(time.Hour)})
	b.AddAttachmentWithMIME(402, legacy, 30, "legacy.pdf", "application/pdf")
	calendar := b.AddMessage(parquettest.MessageOpt{Subject: "calendar", MessageType: query.MessageTypeCalendar, SentAt: base.Add(2 * time.Hour)})
	b.AddAttachmentWithMIME(403, calendar, 7, "invite.ics", "text/calendar")
	engine := buildEngine(b)

	result, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: parquetviews.MessageTypeDimension,
		Sort:      query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2, "legacy blank rows must fold into 'email', not form a third group")
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal(query.MessageTypeEmail, result.Rows[0].Key)
	assertions.Equal(query.MessageTypeEmail, result.Rows[0].Label)
	assertions.Equal(int64(2), result.Rows[0].Count, "'email' group must include the legacy row's file")
	assertions.Equal(int64(130), result.Rows[0].EstimatedBytes)
	assertions.Equal(query.MessageTypeCalendar, result.Rows[1].Key)
	assertions.Equal(int64(1), result.Rows[1].Count)

	drilled, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{MessageTypes: []string{query.MessageTypeEmail}}},
		Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Equal(result.Rows[0].Count, drilled.TotalCount, "drill-down file filter must reproduce the group count")
}

func TestGroupFilesDeduplicatesParticipantAndDomainMembershipPerFile(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob Example")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 77, SenderID: &alice, Subject: "Participants"})
	b.AddFrom(message, alice, "Alice duplicate sender")
	b.AddTo(message, alice, "Alice duplicate recipient")
	b.AddTo(message, bob, "Bob")
	b.AddConversationParticipant(77, alice)
	b.AddConversationParticipant(77, bob)
	b.AddAttachmentWithMIME(201, message, 125, "people.pdf", "application/pdf")

	engine := buildEngine(b)
	participants, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: "participant", Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(participants.Rows, 2)
	assertions.Equal([]query.ExploreGroupRow{
		{Key: "1", Label: "Alice Example", Count: 1, EstimatedBytes: 125, LatestAt: participants.Rows[0].LatestAt},
		{Key: "2", Label: "Bob Example", Count: 1, EstimatedBytes: 125, LatestAt: participants.Rows[1].LatestAt},
	}, participants.Rows)

	domains, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: "domain", Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 1},
	})
	requirements.NoError(err)
	requirements.Len(domains.Rows, 1)
	assertions.Equal(int64(1), domains.TotalCount)
	assertions.Equal("example.com", domains.Rows[0].Key)
	assertions.Equal(int64(1), domains.Rows[0].Count)
	assertions.Equal(int64(125), domains.Rows[0].EstimatedBytes)
}

// TestGroupFilesLabelsRosterOnlyParticipants pins label completeness for a
// participant whose only archive activity is conversation-roster membership
// on a non-chat message: files still attribute to them (matching the legacy
// direct-plus-roster membership), but the relationship_people dataset has no
// row for them — the label must come from the base participant record, not
// the "Unknown person #" fallback.
func TestGroupFilesLabelsRosterOnlyParticipants(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	carol := b.AddParticipant("carol@example.com", "example.com", "Carol Example")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 88, SenderID: &alice, Subject: "Roster"})
	b.AddFrom(message, alice, "Alice Example")
	b.AddConversationParticipant(88, alice)
	b.AddConversationParticipant(88, carol)
	b.AddAttachmentWithMIME(401, message, 55, "roster.pdf", "application/pdf")

	result, err := buildEngine(b).GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: "participant", Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal("Alice Example", result.Rows[0].Label)
	assertions.Equal("Carol Example", result.Rows[1].Label,
		"a roster-only participant must keep their real name")
	assertions.Equal(int64(1), result.Rows[1].Count)
}

// linkedParticipantFilesFixture builds an attachment archive where alice and
// her work alias are one linked identity cluster (canonical = alice, the
// smallest member ID): one file's message lists BOTH aliases, one file's
// message lists only the alias, and one file involves only the unlinked bob.
func linkedParticipantFilesFixture(t *testing.T) (b *parquettest.Builder, alice, alias int64) {
	t.Helper()
	b = parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice = b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	alias = b.AddParticipant("alice@work.example", "work.example", "Alice (Work)")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob Example")
	b.LinkCluster(alice, alias)

	both := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Both aliases",
		SentAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)})
	b.AddTo(both, alice, "")
	b.AddCc(both, alias, "")
	b.AddAttachmentWithMIME(301, both, 100, "both.pdf", "application/pdf")
	aliasOnly := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Alias only",
		SentAt: time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)})
	b.AddTo(aliasOnly, alias, "")
	b.AddAttachmentWithMIME(302, aliasOnly, 30, "alias.pdf", "application/pdf")
	bobOnly := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Bob only",
		SentAt: time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)})
	b.AddTo(bobOnly, bob, "")
	b.AddAttachmentWithMIME(303, bobOnly, 7, "bob.pdf", "application/pdf")
	return b, alice, alias
}

func TestGroupFilesMergesLinkedParticipantIdentities(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b, _, _ := linkedParticipantFilesFixture(t)

	result, err := buildEngine(b).GroupFiles(t.Context(), query.FileGroupRequest{
		Dimension: "participant", Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2, "linked aliases must merge into one canonical row")
	// The file whose message lists both aliases counts ONCE; the alias-only
	// file merges into the canonical row; the label follows the cluster
	// best-name policy (smallest named member), not the latest alias's name.
	assertions.Equal([]query.ExploreGroupRow{
		{Key: "1", Label: "Alice Example", Count: 2, EstimatedBytes: 130, LatestAt: result.Rows[0].LatestAt},
		{Key: "3", Label: "Bob Example", Count: 1, EstimatedBytes: 7, LatestAt: result.Rows[1].LatestAt},
	}, result.Rows)
}

func TestSearchFilesParticipantFilterMatchesLinkedAliases(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b, alice, alias := linkedParticipantFilesFixture(t)
	engine := buildEngine(b)

	byCanonical, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{alice}}},
		Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(byCanonical.Files, 2, "canonical-ID filter must include alias-owned files")
	assertions.Equal(int64(302), byCanonical.Files[0].ID, "alias-only file")
	assertions.Equal(int64(301), byCanonical.Files[1].ID)

	byAlias, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{alias}}},
		Sort:    query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Len(byAlias.Files, 2, "a member ID widens to its whole cluster")
}

// TestSearchFilesAdditionalParticipantGroupIntersects proves the files
// endpoint honors a conjunctive drill-down (A∩B) rather than replacing the
// base participant filter with the drilled-into group.
func TestSearchFilesAdditionalParticipantGroupIntersects(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob")

	onlyAlice := b.AddMessage(parquettest.MessageOpt{SourceID: source,
		SentAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)})
	b.AddTo(onlyAlice, alice, "")
	b.AddAttachmentWithMIME(401, onlyAlice, 10, "alice.pdf", "application/pdf")
	onlyBob := b.AddMessage(parquettest.MessageOpt{SourceID: source,
		SentAt: time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)})
	b.AddTo(onlyBob, bob, "")
	b.AddAttachmentWithMIME(402, onlyBob, 10, "bob.pdf", "application/pdf")
	both := b.AddMessage(parquettest.MessageOpt{SourceID: source,
		SentAt: time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)})
	b.AddTo(both, alice, "")
	b.AddCc(both, bob, "")
	b.AddAttachmentWithMIME(403, both, 10, "both.pdf", "application/pdf")
	engine := buildEngine(b)

	result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			ParticipantIDs: []int64{alice}, AdditionalParticipantGroups: [][]int64{{bob}},
		}},
		Sort: query.SortSpec{Field: query.SortFieldOccurredAt, Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1, "only the file on the entry involving both Alice and Bob must match")
	assertions.Equal(int64(403), result.Files[0].ID)
}

func TestGroupFilesNamesUnavailableCache(t *testing.T) {
	t.Parallel()
	engine, err := Open(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	_, err = engine.GroupFiles(t.Context(), query.FileGroupRequest{})
	var unavailable *cachepub.CacheUnavailableError
	require.ErrorAs(t, err, &unavailable)
	assert.Equal(t, cachepub.CacheAbsent, unavailable.Readiness)
}

func TestSearchFilesSentOnlyExcludesDraftAttachments(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	sent := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Sent report"})
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Draft report"})
	b.AddAttachmentWithMIME(41, sent, 100, "report.pdf", "application/pdf")
	b.AddAttachmentWithMIME(42, draft, 100, "draft.pdf", "application/pdf")
	b.UnsentMessages = "(SELECT " + strconv.FormatInt(draft, 10) + "::BIGINT AS message_id)"
	engine := buildEngine(b)
	for _, sentOnly := range []bool{false, true} {
		result, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
			Explore: query.ExploreRequest{SentOnly: sentOnly},
			Sort:    query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 25},
		})
		requirements.NoError(err)
		var filenames []string
		for _, file := range result.Files {
			filenames = append(filenames, file.Filename)
		}
		if sentOnly {
			assertions.Equal([]string{"report.pdf"}, filenames)
		} else {
			assertions.Equal([]string{"draft.pdf", "report.pdf"}, filenames)
		}
	}
}

func TestSearchFilesSenderLabelsUseEnvelopeAndDirectSender(t *testing.T) {
	builder := parquettest.NewBuilder(t)
	builder.AddSource("archive@example.com")
	sender := builder.AddParticipant("sender@example.com", "example.com", "Sender")
	phone := builder.AddPhoneParticipant("+12025550123", "")
	recipient := builder.AddParticipant("recipient@example.com", "example.com", "Recipient")
	envelope := builder.AddMessage(parquettest.MessageOpt{})
	builder.AddFrom(envelope, sender, "Envelope Alias")
	direct := builder.AddMessage(parquettest.MessageOpt{SenderID: &phone})
	labels := map[int64]string{envelope: "Envelope Alias", direct: "+12025550123"}
	for id := range labels {
		builder.AddAttachment(id, 10, "example.pdf")
		builder.AddTo(id, recipient, "Recipient")
	}
	engine := buildEngine(builder)
	for _, variant := range []struct {
		name   string
		legacy bool
		person bool
	}{
		{name: "fast"},
		{name: "legacy", legacy: true},
		{name: "person/fast", person: true},
		{name: "person/legacy", legacy: true, person: true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			assert := assert.New(t)
			engine.exploreFastPathDisabled = variant.legacy
			request := query.FileSearchRequest{Page: query.PageSpec{Limit: 20}}
			if variant.person {
				request.Person = &query.PersonFileScope{ParticipantIDs: []int64{recipient}, Directions: []query.PersonFileDirection{query.PersonFileToPerson}}
			}
			result, err := engine.SearchFiles(t.Context(), request)
			require.NoError(t, err)
			actual := make(map[int64]string)
			for _, row := range result.Files {
				actual[row.MessageID] = row.SenderLabel
			}
			assert.Equal(labels, actual)
		})
	}
}
