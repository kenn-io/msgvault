package analytics

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

type domainPopulationProfile struct {
	Type             string                    `json:"type"`
	ExtraInfo        map[string]any            `json:"extra_info"`
	Children         []domainPopulationProfile `json:"children"`
	IntermediateRows int64                     `json:"intermediate_rows"`
}

// Profile the public entry point so the regression also exercises dispatch
// and parameter binding, rather than manually selecting a query-builder mode.
func profileDomainPopulation(t *testing.T, engine *Engine, request query.ExploreRequest) (domainPopulationProfile, error) {
	t.Helper()
	return profileQuery(t, engine, func() error {
		_, err := engine.Explore(t.Context(), request)
		return err
	})
}

func profileQuery(t *testing.T, engine *Engine, query func() error) (domainPopulationProfile, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "listing.json")
	_, err := engine.DB().ExecContext(t.Context(), "SET enable_profiling = 'json'")
	require.NoError(t, err)
	_, err = engine.DB().ExecContext(t.Context(), "SET profiling_output = '"+parquettest.EscapePath(path)+"'")
	require.NoError(t, err)
	queryErr := query()
	_, err = engine.DB().ExecContext(t.Context(), "PRAGMA disable_profiling")
	require.NoError(t, err)
	if queryErr != nil {
		return domainPopulationProfile{}, queryErr
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var profile struct {
		Operators []domainPopulationProfile `json:"operator"`
	}
	require.NoError(t, json.Unmarshal(data, &profile))
	require.NotEmpty(t, profile.Operators)
	return domainPopulationProfile{Children: profile.Operators}, nil
}

func (p domainPopulationProfile) domainEvaluations() int {
	count := 0
	if strings.TrimSpace(p.Type) == "FILTER" {
		expression, _ := p.ExtraInfo["Expression"].(string)
		if strings.Contains(expression, "sender_domain") {
			count++
		}
	}
	for _, child := range p.Children {
		count += child.domainEvaluations()
	}
	return count
}

// The domain predicate joins recipients and conversation rosters. Regardless
// of its spelling or which domain-group field carries it, those joins must
// not be rebuilt for page selection, membership and total counting.
func FuzzExploreDomainPopulationShared(f *testing.F) {
	f.Add("example.com", false)
	f.Add("EXAMPLE.COM", true)
	f.Add("corp.example", false)
	f.Add("missing.example", true)
	f.Add("quote'\x00.example", false)
	f.Fuzz(func(t *testing.T, domain string, additionalOnly bool) {
		t.Parallel()
		engine, _ := buildFastPathEquivalenceEngine(t)
		filter := query.Context{Domains: []string{domain}}
		if additionalOnly {
			filter = query.Context{AdditionalDomainGroups: [][]string{{domain}}}
		}
		request := query.ExploreRequest{Context: filter, Page: query.PageSpec{Limit: 3}}
		profile, err := profileDomainPopulation(t, engine, request)
		if err != nil {
			// Native parameter binding can reject invalid UTF-8. Preserve the
			// legacy rejection rather than broadening the accepted domain here.
			engine.exploreFastPathDisabled = true
			_, legacyErr := engine.Explore(t.Context(), request)
			require.EqualError(t, legacyErr, err.Error())
			return
		}
		// A predicate that cannot match may disappear entirely through Parquet
		// statistics pruning. Any remaining domain predicate is evaluated once.
		assert.LessOrEqual(t, profile.domainEvaluations(), 1)
	})
}

func TestExploreDomainPopulationKeepsMembershipAndPages(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("owner@example.com")
	alpha := b.AddParticipant("sender@alpha.example", "alpha.example", "Alpha")
	beta := b.AddParticipant("recipient@beta.example", "beta.example", "Beta")
	other := b.AddParticipant("person@other.example", "other.example", "Other")
	rosterOnly := b.AddParticipant("member@roster.example", "roster.example", "Roster")
	excluded := b.AddParticipant("sender@excluded.example", "excluded.example", "Excluded")
	base := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	addEmail := func(sender int64, minute int) int64 {
		return b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &sender, SentAt: base.Add(time.Duration(minute) * time.Minute)})
	}
	senderMatch := addEmail(alpha, 1)
	b.AddTo(senderMatch, beta, "Beta")
	recipientMatch := addEmail(other, 2)
	b.AddTo(recipientMatch, alpha, "Alpha")
	b.AddCc(recipientMatch, beta, "Beta")
	const rosterConversation = int64(900)
	rosterMatch := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, SenderID: &other, SentAt: base.Add(3 * time.Minute),
		MessageType: "imessage", ConversationType: "group_chat", ConversationID: rosterConversation,
	})
	b.AddConversationParticipant(rosterConversation, alpha)
	b.AddConversationParticipant(rosterConversation, beta)
	b.AddConversationParticipant(rosterConversation, rosterOnly)
	b.AddMessage(parquettest.MessageOpt{
		SourceID: source, SenderID: &excluded, SentAt: base.Add(10 * time.Minute),
		MessageType: "imessage", ConversationType: "group_chat", ConversationID: rosterConversation,
	})
	before := base.Add(7 * time.Minute)
	addEmail(alpha, 4)            // Matches only the primary group.
	betaOnly := addEmail(beta, 5) // Matches only the additional group.
	addEmail(other, 6)
	engine := buildEngine(b)

	messageKey := func(id int64) string { return fmt.Sprintf("source:%d:message:msg%d", source, id) }
	rosterKey := fmt.Sprintf("source:%d:conversation:%d", source, rosterConversation)
	intersection := query.Context{Before: &before, Domains: []string{"ALPHA.EXAMPLE", "absent.example"}, AdditionalDomainGroups: [][]string{{"beta.example"}}}
	for _, tc := range []struct {
		name    string
		context query.Context
		page    query.PageSpec
		keys    []string
		count   int64
	}{
		{"intersection", intersection, query.PageSpec{Limit: 50}, []string{rosterKey, messageKey(recipientMatch), messageKey(senderMatch)}, 3},
		{"middle page", intersection, query.PageSpec{Limit: 1, Offset: 1}, []string{messageKey(recipientMatch)}, 3},
		{"at end", intersection, query.PageSpec{Limit: 1, Offset: 3}, []string{}, 3},
		{"beyond end", intersection, query.PageSpec{Limit: 1, Offset: 30}, []string{}, 3},
		{"additional group alone", query.Context{Before: &before, AdditionalDomainGroups: [][]string{{"beta.example"}}}, query.PageSpec{Limit: 50}, []string{messageKey(betaOnly), rosterKey, messageKey(recipientMatch), messageKey(senderMatch)}, 4},
		{"no matches", query.Context{Domains: []string{"absent.example"}}, query.PageSpec{Limit: 50}, []string{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			result, err := engine.Explore(t.Context(), query.ExploreRequest{Context: tc.context, Page: tc.page})
			require.NoError(err)
			keys := make([]string, 0, len(result.Rows))
			for _, row := range result.Rows {
				keys = append(keys, row.Key)
			}
			assert.Equal(tc.keys, keys)
			assert.Equal(tc.count, result.TotalCount)
			if tc.name == "intersection" {
				require.Len(result.Rows, 3)
				require.NotNil(result.Rows[0].AnchorMessageID)
				assert.Equal(rosterMatch, *result.Rows[0].AnchorMessageID)
				assert.ElementsMatch([]int64{alpha, beta, other, rosterOnly}, result.Rows[0].ParticipantIDs)
				assert.Equal(int64(1), result.Rows[0].MessageCount)
				assert.ElementsMatch([]string{"Alpha", "Beta", "Other", "Roster"}, result.Rows[0].ParticipantLabels)
			}
		})
	}
}

func (p domainPopulationProfile) hasFilteredPopulation() bool {
	if p.ExtraInfo["CTE Name"] == "filtered" {
		return true
	}
	for _, child := range p.Children {
		if child.hasFilteredPopulation() {
			return true
		}
	}
	return false
}

func TestExploreEmptyDomainGroupsKeepScalarRescans(t *testing.T) {
	t.Parallel()
	engine, _ := buildFastPathEquivalenceEngine(t)
	for _, tc := range []struct {
		name   string
		filter query.Context
		shared bool
	}{
		{"unfiltered", query.Context{}, false},
		{"empty groups", query.Context{AdditionalDomainGroups: [][]string{nil, {}}}, false},
		{"nonempty among empty groups", query.Context{AdditionalDomainGroups: [][]string{nil, {"example.com"}, {}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile, err := profileDomainPopulation(t, engine, query.ExploreRequest{Context: tc.filter, Page: query.PageSpec{Limit: 3}})
			require.NoError(t, err)
			assert.Equal(t, tc.shared, profile.hasFilteredPopulation())
		})
	}
}

// Domain groups intersect per message before chat fragments are collapsed.
// Matching different groups in separate fragments must not qualify the chat.
func TestExploreDomainIntersectionIsPerMessage(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("owner@example.com")
	alpha := b.AddParticipant("person@alpha.example", "alpha.example", "Alpha")
	beta := b.AddParticipant("person@beta.example", "beta.example", "Beta")
	for _, sender := range []int64{alpha, beta} {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &sender,
			MessageType: "imessage", ConversationType: "group_chat", ConversationID: 900})
	}
	engine := buildEngine(b)
	result, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{
		Domains: []string{"alpha.example"}, AdditionalDomainGroups: [][]string{{"beta.example"}},
	}})
	require.NoError(t, err)
	assert.Empty(t, result.Rows)
	assert.Zero(t, result.TotalCount)
}

func FuzzExploreDomainGroupFormsAgree(f *testing.F) {
	f.Add("example.com", 1, 0)
	f.Add("EXAMPLE.COM", 2, 1)
	f.Add("corp.example", 0, 500)
	f.Add("missing.example", 1000, 0)
	f.Add("\xc5XAMPLE.COM", 1, 0)
	f.Fuzz(func(t *testing.T, domain string, limit, offset int) {
		t.Parallel()
		if limit < 0 || limit > maxExploreLimit || offset < 0 {
			t.Skip("pagination is outside Explore's supported range")
		}

		engine, _ := buildFastPathEquivalenceEngine(t)
		page := query.PageSpec{Limit: limit, Offset: offset}
		primaryRequest := query.ExploreRequest{
			Context: query.Context{Domains: []string{domain}}, Page: page,
		}
		primary, primaryErr := engine.Explore(t.Context(), primaryRequest)
		additional, additionalErr := engine.Explore(t.Context(), query.ExploreRequest{
			Context: query.Context{AdditionalDomainGroups: [][]string{nil, {domain}, {}}}, Page: page,
		})
		if !utf8.ValidString(domain) {
			require.Error(t, primaryErr, "invalid UTF-8 domain must be rejected")
		}
		if primaryErr != nil {
			require.EqualError(t, additionalErr, primaryErr.Error())
			engine.exploreFastPathDisabled = true
			_, legacyErr := engine.Explore(t.Context(), primaryRequest)
			require.EqualError(t, legacyErr, primaryErr.Error())
			return
		}
		require.NoError(t, additionalErr)
		assert.Equal(t, primary, additional)
	})
}

func (p domainPopulationProfile) maxCardinality() int {
	count := int(p.IntermediateRows)
	for _, child := range p.Children {
		count = max(count, child.maxCardinality())
	}
	return count
}

func TestDomainMembersMatchLivePredicate(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("owner@example.test")
	sender := b.AddParticipant("sender@sender.test", "sender.test", "Sender")
	mixed := b.AddParticipant("member@mixed.test", "Mixed.Test", "Member")
	recipient := b.AddParticipant("recipient@recipient.test", "recipient.test", "Recipient")
	relay := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &sender})
	b.AddRecipientWithEnvelope(relay, sender, "from", "Sender", "via@relay.test")
	b.Recipients[len(b.Recipients)-1].IsRelayed = true
	b.AddTo(relay, recipient, "Recipient")
	b.AddCc(relay, mixed, "Member")
	const conversation = int64(900)
	firstFragment := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &sender, MessageType: "chat", ConversationType: "group_chat", ConversationID: conversation})
	fragment := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &recipient, MessageType: "chat", ConversationType: "group_chat", ConversationID: conversation})
	roster := b.AddParticipant("roster@roster.test", "roster.test", "Roster")
	b.AddConversationParticipant(conversation, mixed)
	b.AddConversationParticipant(conversation, roster)
	engine := buildEngine(b)
	rows, err := engine.DB().QueryContext(t.Context(), "SELECT id FROM read_parquet(?) WHERE domain = 'roster.test' AND kind = 0 ORDER BY id", engine.ParquetPath(identityindex.DatasetDomainMembers))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var rosterIDs []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		rosterIDs = append(rosterIDs, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{firstFragment, fragment}, rosterIDs)
	ids := func(condition string, args ...any) []int64 {
		rows, err := engine.DB().QueryContext(t.Context(), "SELECT message_id FROM analytical_entries WHERE "+condition+" ORDER BY message_id", args...)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var result []int64
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			result = append(result, id)
		}
		require.NoError(t, rows.Err())
		return result
	}
	requests := []query.ExploreRequest{
		{Context: query.Context{Domains: []string{"sender.test"}}},
		{Context: query.Context{Domains: []string{"recipient.test"}}},
		{Context: query.Context{Domains: []string{"mixed.test"}}},
		{Context: query.Context{Domains: []string{"missing.test"}}},
		{Context: query.Context{Domains: []string{"roster.test"}}},
		{Context: query.Context{Domains: []string{"relay.test", "sender.test"}, AdditionalDomainGroups: [][]string{{"recipient.test", "mixed.test"}}}},
	}
	for _, request := range requests {
		cached, cachedArgs := engine.exploreConditions(request)
		live, liveArgs := buildExploreConditions(request)
		assert.Equal(t, ids(live, liveArgs...), ids(cached, cachedArgs...), "%+v", request.Context)
	}
	activity := parquetviews.QuotePath(engine.ParquetPath(identityindex.DatasetActivity))
	for _, domain := range []string{"sender.test", "recipient.test", "mixed.test", "Mixed.Test", "roster.test", "missing.test"} {
		live := `message_id IN (SELECT message_id FROM read_parquet('` + activity + `') WHERE is_direct AND participant_domain = ?)
			OR conversation_id IN (SELECT conversation_id FROM read_parquet('` + activity + `') WHERE is_direct AND participant_domain = ?)
			OR conversation_id IN (SELECT cp.conversation_id FROM conversation_participants cp JOIN participants p ON p.id = cp.participant_id WHERE lower(p.domain) = ?)`
		cached := `message_id IN (` + engine.domainMessagesSQL(identityindex.DomainOverview, "?") + `)`
		assert.Equal(t, ids(live, domain, domain, domain), ids(cached, domain, domain), "%s", domain)
	}
}

func TestDomainQueriesReadMembership(t *testing.T) {
	engine, _ := buildFastPathEquivalenceEngine(t)
	explore := query.ExploreRequest{Context: query.Context{Domains: []string{"example.com"}}, Page: query.PageSpec{Limit: 50}}
	cases := []struct {
		name  string
		query func() error
	}{
		{"explore", func() error { _, err := engine.Explore(t.Context(), explore); return err }},
		{"calendar", func() error {
			_, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Explore: explore, Dimension: "day", Timezone: "UTC"})
			return err
		}},
		{"overview", func() error {
			_, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "domain", GroupKey: "example.com"})
			return err
		}},
	}
	var readsMembers func(domainPopulationProfile) bool
	readsMembers = func(p domainPopulationProfile) bool {
		if strings.Contains(fmt.Sprint(p.ExtraInfo["Filename(s)"]), "explore_domain_members") {
			return true
		}
		return slices.ContainsFunc(p.Children, readsMembers)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profile, err := profileQuery(t, engine, tc.query)
			require.NoError(t, err)
			assert.True(t, readsMembers(profile))
		})
	}
}
