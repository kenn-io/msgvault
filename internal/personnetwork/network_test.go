package personnetwork_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personnetwork"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type networkSourceRead struct {
	limit int
	count int
}

func TestGetPersonNetworkContextUsesCuratedEdgesOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	s := f.Store
	root := createNetworkPerson(t, s, "Root")
	peer := createNetworkPerson(t, s, "Peer")
	organization := createNetworkOrganization(t, s, "Example Works")
	createNetworkRelationship(t, s, root.ID, peer.ID, "colleague")
	createNetworkEmployment(t, s, peer.ID, organization.ID, true)
	messageOnlyParticipantID, err := s.EnsureParticipant("message-only@example.test", "Message Only", "example.test")
	require.NoError(err)
	messageOnly, _, err := s.CreatePersonFromParticipantContext(t.Context(), messageOnlyParticipantID)
	require.NoError(err)
	messageID := f.CreateMessage("archive-linked-message-only")
	require.NotEmpty(root.ParticipantIDs)
	require.NoError(s.ReplaceMessageRecipients(messageID, "from", []int64{root.ParticipantIDs[0]}, []string{"Root"}))
	require.NoError(s.ReplaceMessageRecipients(messageID, "to", []int64{messageOnlyParticipantID}, []string{"Message Only"}))

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(err)
	assert.Len(graph.Nodes, 3)
	assert.Len(graph.Edges, 2)
	assert.NotContains(networkNodeIDs(graph.Nodes), fmt.Sprintf("person:%d", messageOnly.ID))
}

func TestGetPersonNetworkContextReturnsRootOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 1})
	require.NoError(err)
	require.Len(graph.Nodes, 1)
	assert.Equal(personnetwork.NetworkNode{
		ID:       fmt.Sprintf("person:%d", root.ID),
		Kind:     "person",
		EntityID: root.ID,
		Label:    "Root",
		Hop:      0,
	}, graph.Nodes[0])
	assert.Empty(graph.Edges)
}

func TestGetPersonNetworkContextUsesFirstHopAndStableFrontierOrder(t *testing.T) {
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")
	zulu := createNetworkPerson(t, f.Store, "Zulu")
	alpha := createNetworkPerson(t, f.Store, "Alpha")
	organization := createNetworkOrganization(t, f.Store, "Example Works")
	createNetworkRelationship(t, f.Store, root.ID, zulu.ID, "friend")
	createNetworkRelationship(t, f.Store, root.ID, alpha.ID, "friend")
	createNetworkEmployment(t, f.Store, alpha.ID, organization.ID, true)

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(t, err)
	require.Len(t, graph.Nodes, 4)
	assert.Equal(t, []personnetwork.NetworkNode{
		{ID: fmt.Sprintf("person:%d", root.ID), Kind: "person", EntityID: root.ID, Label: "Root", Hop: 0},
		{ID: fmt.Sprintf("person:%d", alpha.ID), Kind: "person", EntityID: alpha.ID, Label: "Alpha", Hop: 1},
		{ID: fmt.Sprintf("person:%d", zulu.ID), Kind: "person", EntityID: zulu.ID, Label: "Zulu", Hop: 1},
		{ID: fmt.Sprintf("organization:%d", organization.ID), Kind: "organization", EntityID: organization.ID, Label: "Example Works", Hop: 2},
	}, graph.Nodes)
}

func TestGetPersonNetworkContextReachesIncomingRelationships(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")
	incoming := createNetworkPerson(t, f.Store, "Incoming")
	_, err := f.Store.CreateRelationshipTypeContext(t.Context(), store.RelationshipTypeInput{
		Slug: "incoming", ForwardLabel: "source", ReverseLabel: "target",
	})
	require.NoError(err)
	createNetworkRelationship(t, f.Store, incoming.ID, root.ID, "incoming")

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 1})
	require.NoError(err)
	assert.Equal([]string{
		fmt.Sprintf("person:%d", root.ID),
		fmt.Sprintf("person:%d", incoming.ID),
	}, networkNodeIDs(graph.Nodes))
	require.Len(graph.Edges, 1)
	assert.Equal(fmt.Sprintf("person:%d", incoming.ID), graph.Edges[0].SourceNodeID)
	assert.Equal(fmt.Sprintf("person:%d", root.ID), graph.Edges[0].TargetNodeID)
}

func TestGetPersonNetworkContextExpandsOrganizationsToPeople(t *testing.T) {
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")
	peer := createNetworkPerson(t, f.Store, "Peer")
	organization := createNetworkOrganization(t, f.Store, "Example Works")
	createNetworkEmployment(t, f.Store, root.ID, organization.ID, true)
	createNetworkEmployment(t, f.Store, peer.ID, organization.ID, true)

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{
		fmt.Sprintf("person:%d", root.ID),
		fmt.Sprintf("organization:%d", organization.ID),
		fmt.Sprintf("person:%d", peer.ID),
	}, networkNodeIDs(graph.Nodes))
	assert.Len(t, graph.Edges, 2)
}

func TestGetPersonNetworkContextBoundsHighDegreeEmploymentLayerInPublicOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	reader.SetBoundsForTest(10, 20)
	root := createNetworkPerson(t, f.Store, "Root")
	organization := createNetworkOrganization(t, f.Store, "Example Works")
	createNetworkEmployment(t, f.Store, root.ID, organization.ID, true)
	reads := make([]networkSourceRead, 0, 4)
	reader.SetSourceReadHookForTest(func(limit, count int) {
		reads = append(reads, networkSourceRead{limit: limit, count: count})
	})

	const seededPeople = 40
	people := make([]int64, 0, seededPeople)
	values := make([]string, seededPeople)
	args := make([]any, 0, seededPeople*2)
	for index := range seededPeople {
		values[index] = "(?, ?)"
		args = append(args, fmt.Sprintf("network-zed-%04d", index), fmt.Sprintf("Zed %04d", index))
	}
	rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(
		`INSERT INTO persons (vcard_uid, display_name) VALUES `+strings.Join(values, ",")+` RETURNING id`), args...)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		require.NoError(rows.Scan(&id))
		people = append(people, id)
	}
	require.NoError(rows.Err())
	require.NoError(rows.Close())
	require.Len(people, seededPeople)
	slices.Sort(people)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`INSERT INTO employments (person_id, organization_id, is_current, is_primary, source)
		SELECT id, ?, true, true, 'user' FROM persons WHERE vcard_uid LIKE 'network-zed-%' ORDER BY id`), organization.ID)
	require.NoError(err)
	earlier := createNetworkPerson(t, f.Store, "AAA Beyond Employment Page")
	createNetworkEmployment(t, f.Store, earlier.ID, organization.ID, true)

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(err)
	assert.True(graph.Truncated)
	require.Len(graph.Nodes, 10)
	wantHopTwo := []string{fmt.Sprintf("person:%d", earlier.ID)}
	for _, id := range people[:7] {
		wantHopTwo = append(wantHopTwo, fmt.Sprintf("person:%d", id))
	}
	assert.Equal(wantHopTwo, networkNodeIDsAtHop(graph.Nodes, 2),
		"the kept layer prefix follows label order, not employment ID order")

	repeated, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(err)
	assert.Equal(graph, repeated)
	assert.Equal([]networkSourceRead{
		{limit: 21, count: 1},
		{limit: 20, count: 20},
		{limit: 21, count: 1},
		{limit: 20, count: 20},
	}, reads)
}

func seedNetworkBranches(tb testing.TB, st *store.Store, count int) (int64, int64, []int64) {
	tb.Helper()
	root := createNetworkPerson(tb, st, "Root")
	firstParent := createNetworkPerson(tb, st, "First Parent")
	secondParent := createNetworkPerson(tb, st, "Second Parent")
	createNetworkRelationship(tb, st, root.ID, firstParent.ID, "friend")
	createNetworkRelationship(tb, st, root.ID, secondParent.ID, "friend")
	people := make([]int64, count)
	for index := count - 1; index >= 0; index-- {
		person := createNetworkPerson(tb, st, fmt.Sprintf("Person %03d", index))
		people[index] = person.ID
		createNetworkRelationship(tb, st, firstParent.ID, person.ID, "friend")
	}
	organization := createNetworkOrganization(tb, st, "A Organization")
	createNetworkEmployment(tb, st, secondParent.ID, organization.ID, true)
	return root.ID, organization.ID, people
}

func TestGetPersonNetworkContextAppliesNodeCapAfterLayerOrdering(t *testing.T) {
	st := storetest.New(t).Store
	reader := st.PersonNetwork()
	reader.SetBoundsForTest(6, 10)
	root, organization, people := seedNetworkBranches(t, st, 4)

	graph, err := reader.Read(t.Context(), root, personnetwork.Options{Depth: 2})
	require.NoError(t, err)
	assert.True(t, graph.Truncated)
	require.Len(t, graph.Nodes, 6)
	assert.Equal(t, []string{
		fmt.Sprintf("organization:%d", organization),
		fmt.Sprintf("person:%d", people[0]),
		fmt.Sprintf("person:%d", people[1]),
	}, networkNodeIDsAtHop(graph.Nodes, 2))
}

func seedParallelRelationships(tb testing.TB, st *store.Store, count int) int64 {
	tb.Helper()
	root := createNetworkPerson(tb, st, "Root")
	peer := createNetworkPerson(tb, st, "Peer")
	for index := range count {
		slug := fmt.Sprintf("edge-%03d", index)
		_, err := st.CreateRelationshipTypeContext(tb.Context(), store.RelationshipTypeInput{
			Slug: slug, ForwardLabel: slug, ReverseLabel: slug, IsSymmetric: true,
		})
		require.NoError(tb, err)
		createNetworkRelationship(tb, st, root.ID, peer.ID, slug)
	}
	return root.ID
}

func TestGetPersonNetworkContextAppliesEdgeCapSeparately(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	reader := st.PersonNetwork()
	reader.SetBoundsForTest(6, 3)
	root := seedParallelRelationships(t, st, 4)
	reads := make([]networkSourceRead, 0, 2)
	reader.SetSourceReadHookForTest(func(limit, count int) {
		reads = append(reads, networkSourceRead{limit: limit, count: count})
	})

	graph, err := reader.Read(t.Context(), root, personnetwork.Options{Depth: 1})
	require.NoError(err)
	assert.True(graph.Truncated)
	assert.Len(graph.Nodes, 2)
	require.Len(graph.Edges, 3)
	assert.Equal([]string{"edge-000", "edge-001", "edge-002"}, networkRelationshipSlugs(graph.Edges))

	repeated, err := reader.Read(t.Context(), root, personnetwork.Options{Depth: 1})
	require.NoError(err)
	assert.Equal(graph, repeated)
	assert.Equal([]networkSourceRead{
		{limit: 4, count: 4},
		{limit: 4, count: 4},
	}, reads)
}

// Insert the clique in reverse label order so choosing edges by ID alone
// keeps the wrong prefix when the second layer is truncated.
func seedNetworkClique(tb testing.TB, st *store.Store, peerCount, cliqueSize int) (int64, []int64, [][]int64) {
	tb.Helper()
	root := createNetworkPerson(tb, st, "Root")
	peers := make([]int64, peerCount)
	for index := range peerCount {
		peer := createNetworkPerson(tb, st, fmt.Sprintf("Peer %03d", index))
		peers[index] = peer.ID
		createNetworkRelationship(tb, st, root.ID, peer.ID, "friend")
	}
	cliqueEdges := make([][]int64, cliqueSize)
	for left := cliqueSize - 1; left >= 0; left-- {
		for right := cliqueSize - 1; right > left; right-- {
			id := createNetworkRelationship(tb, st, peers[left], peers[right], "friend")
			cliqueEdges[left] = append(cliqueEdges[left], id)
		}
	}
	return root.ID, peers, cliqueEdges
}

// This catches an edge budget charged for rows the traversal already holds:
// every hop-two edge here joins two frontier peers, so a naive read sees it
// once from each endpoint, and the root edges are visible again from every
// peer. Distinct unseen edges stay under the cap, so nothing may be dropped.
func TestGetPersonNetworkContextChargesEdgeBudgetForDistinctUnseenEdgesOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	reader := st.PersonNetwork()
	reader.SetBoundsForTest(6, 12)
	root, _, _ := seedNetworkClique(t, st, 5, 4)
	reads := make([]networkSourceRead, 0, 2)
	reader.SetSourceReadHookForTest(func(limit, count int) {
		reads = append(reads, networkSourceRead{limit: limit, count: count})
	})

	graph, err := reader.Read(t.Context(), root, personnetwork.Options{Depth: 3})
	require.NoError(err)
	assert.False(graph.Truncated)
	assert.Len(graph.Nodes, 6)
	assert.Len(graph.Edges, 11)
	assert.Equal([]networkSourceRead{
		{limit: 13, count: 5},
		{limit: 8, count: 6},
	}, reads, "already-admitted edges must not be read or charged again")
}

// This catches a truncated layer that keeps edges in frontier or ID order.
// The kept prefix must follow the public ordering: the organization reached
// from the last peer sorts before every person, and the clique edges follow
// their lesser endpoint's label.
func TestGetPersonNetworkContextTruncatesLayerInPublicOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	reader := st.PersonNetwork()
	reader.SetBoundsForTest(6, 9)
	root, peers, cliqueEdges := seedNetworkClique(t, st, 4, 4)
	organization := createNetworkOrganization(t, st, "Zeta Works")
	createNetworkEmployment(t, st, peers[3], organization.ID, true)

	graph, err := reader.Read(t.Context(), root, personnetwork.Options{Depth: 2})
	require.NoError(err)
	assert.True(graph.Truncated)
	assert.Len(graph.Nodes, 6)
	require.Len(graph.Edges, 9)

	// Four root edges leave room for the employment, all three edges
	// from Peer 000 and only the lower ID of Peer 001's two edges.
	wantHopTwo := []string{fmt.Sprintf("employment:%d", employmentEdgeID(t, st, peers[3]))}
	for _, id := range cliqueEdges[0] {
		wantHopTwo = append(wantHopTwo, fmt.Sprintf("relationship:%d", id))
	}
	wantHopTwo = append(wantHopTwo, fmt.Sprintf("relationship:%d", slices.Min(cliqueEdges[1])))
	rootID := fmt.Sprintf("person:%d", root)
	gotHopTwo := make([]string, 0, len(wantHopTwo))
	for _, edge := range graph.Edges {
		if edge.SourceNodeID != rootID && edge.TargetNodeID != rootID {
			gotHopTwo = append(gotHopTwo, edge.ID)
		}
	}
	assert.ElementsMatch(wantHopTwo, gotHopTwo)
}

func BenchmarkPersonNetwork(b *testing.B) {
	for _, tc := range []struct {
		name                string
		depth, nodes, edges int
		truncated           bool
	}{
		{"branches", 2, 250, 249, true},
		{"parallel", 1, 2, 500, true},
		{"distinct", 3, 250, 439, false},
		{"truncated", 2, 250, 500, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			st, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "network.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, st.Close()) })
			require.NoError(b, st.InitSchemaContext(b.Context()))
			var root int64
			switch tc.name {
			case "branches":
				root, _, _ = seedNetworkBranches(b, st, 248)
			case "parallel":
				root = seedParallelRelationships(b, st, 501)
			case "distinct":
				root, _, _ = seedNetworkClique(b, st, 249, 20)
			case "truncated":
				var peers []int64
				root, peers, _ = seedNetworkClique(b, st, 248, 24)
				organization := createNetworkOrganization(b, st, "Zeta Works")
				createNetworkEmployment(b, st, peers[23], organization.ID, true)
			}
			reader := st.PersonNetwork()
			var graph personnetwork.PersonNetwork
			for b.Loop() {
				graph, err = reader.Read(b.Context(), root, personnetwork.Options{Depth: tc.depth})
				if err != nil {
					require.NoError(b, err)
				}
			}
			require.Len(b, graph.Nodes, tc.nodes)
			require.Len(b, graph.Edges, tc.edges)
			require.Equal(b, tc.truncated, graph.Truncated)
		})
	}
}

func TestGetPersonNetworkContextIncludesEndedRowsOnlyWhenRequested(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")
	peer := createNetworkPerson(t, f.Store, "Peer")
	organization := createNetworkOrganization(t, f.Store, "Example Works")
	ended := storetest.PartialDate(2024, 0, 0)
	_, err := f.Store.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
		SourcePersonID: root.ID, TargetPersonID: peer.ID, TypeSlug: "friend",
		EndDate: &ended, Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	createNetworkEmployment(t, f.Store, peer.ID, organization.ID, false)

	current, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2})
	require.NoError(err)
	assert.Len(current.Nodes, 1)
	assert.Empty(current.Edges)

	history, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 2, IncludeEnded: true})
	require.NoError(err)
	assert.Len(history.Nodes, 3)
	assert.Len(history.Edges, 2)
}

func TestGetPersonNetworkContextUsesEmploymentTitleRoleLabelFallback(t *testing.T) {
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")
	titleOrganization := createNetworkOrganization(t, f.Store, "Title Works")
	roleOrganization := createNetworkOrganization(t, f.Store, "Role Works")
	defaultOrganization := createNetworkOrganization(t, f.Store, "Default Works")
	title, role, empty := "Engineer", "Advisor", ""
	for _, input := range []store.EmploymentInput{
		{PersonID: root.ID, OrganizationID: titleOrganization.ID, Title: &title, Role: &role},
		{PersonID: root.ID, OrganizationID: roleOrganization.ID, Role: &role},
		{PersonID: root.ID, OrganizationID: defaultOrganization.ID, Title: &empty, Role: &empty},
	} {
		current := true
		input.IsCurrent = &current
		input.Source = store.ProvenanceUser
		_, err := f.Store.AddEmploymentContext(t.Context(), input)
		require.NoError(t, err)
	}

	graph, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: 1})
	require.NoError(t, err)
	labels := make(map[string]string, len(graph.Edges))
	for _, edge := range graph.Edges {
		labels[edge.TargetNodeID] = edge.Label
	}
	assert.Equal(t, map[string]string{
		fmt.Sprintf("organization:%d", titleOrganization.ID):   "Engineer",
		fmt.Sprintf("organization:%d", roleOrganization.ID):    "Advisor",
		fmt.Sprintf("organization:%d", defaultOrganization.ID): "employment",
	}, labels)
}

func TestGetPersonNetworkContextValidatesBoundsAndRoot(t *testing.T) {
	f := storetest.New(t)
	reader := f.Store.PersonNetwork()
	root := createNetworkPerson(t, f.Store, "Root")

	for _, depth := range []int{0, 4} {
		_, err := reader.Read(t.Context(), root.ID, personnetwork.Options{Depth: depth})
		require.ErrorIs(t, err, personnetwork.ErrInvalid)
	}
	_, err := reader.Read(t.Context(), root.ID+999, personnetwork.Options{Depth: 1})
	assert.ErrorIs(t, err, store.ErrPersonNotFound)
}

func createNetworkPerson(tb testing.TB, s *store.Store, name string) *store.Person {
	tb.Helper()
	identifier := strings.ToLower(strings.ReplaceAll(name, " ", "-")) + "@example.test"
	participantID, err := s.EnsureParticipant(identifier, name, "example.test")
	require.NoError(tb, err)
	person, _, err := s.CreatePersonFromParticipantContext(tb.Context(), participantID)
	require.NoError(tb, err)
	person, err = s.UpdatePersonDisplayNameContext(tb.Context(), person.ID, person.Revision, &name)
	require.NoError(tb, err)
	return person
}

func createNetworkOrganization(tb testing.TB, s *store.Store, name string) *store.Organization {
	tb.Helper()
	organization, err := s.CreateOrganizationContext(tb.Context(), store.OrganizationInput{Name: name})
	require.NoError(tb, err)
	return organization
}

func createNetworkRelationship(tb testing.TB, s *store.Store, sourceID, targetID int64, typeSlug string) int64 {
	tb.Helper()
	relationship, err := s.AddPersonRelationshipContext(tb.Context(), store.PersonRelationshipInput{
		SourcePersonID: sourceID,
		TargetPersonID: targetID,
		TypeSlug:       typeSlug,
		Source:         store.ProvenanceUser,
		Actor:          "test",
	})
	require.NoError(tb, err)
	return relationship.ID
}

func createNetworkEmployment(tb testing.TB, s *store.Store, personID, organizationID int64, current bool) {
	tb.Helper()
	_, err := s.AddEmploymentContext(tb.Context(), store.EmploymentInput{
		PersonID:       personID,
		OrganizationID: organizationID,
		IsCurrent:      &current,
		Source:         store.ProvenanceUser,
	})
	require.NoError(tb, err)
}

func networkNodeIDs(nodes []personnetwork.NetworkNode) []string {
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	return ids
}

func networkNodeIDsAtHop(nodes []personnetwork.NetworkNode, hop int) []string {
	ids := make([]string, 0)
	for _, node := range nodes {
		if node.Hop == hop {
			ids = append(ids, node.ID)
		}
	}
	return ids
}

func networkRelationshipSlugs(edges []personnetwork.NetworkEdge) []string {
	slugs := make([]string, 0, len(edges))
	for _, edge := range edges {
		if edge.RelationshipTypeSlug != nil {
			slugs = append(slugs, *edge.RelationshipTypeSlug)
		}
	}
	return slugs
}

func employmentEdgeID(t *testing.T, s *store.Store, personID int64) int64 {
	t.Helper()
	var id int64
	require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT id FROM employments WHERE person_id = ?`), personID).Scan(&id))
	return id
}
