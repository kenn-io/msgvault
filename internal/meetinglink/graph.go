package meetinglink

import "slices"

// Edge is a stored choice between two meeting copies.
type Edge struct {
	ID          int64
	Left, Right Endpoint
	Decision    string
}

func newerMeetingDecision(a, b Edge) bool {
	return a.ID > b.ID
}

// Graph holds automatic groups and saved choices. The caller keeps the
// associated record for each reference and uses the roots to assemble a view.
type Graph[T any] struct {
	Nodes      map[string]T
	Groups     [][]Endpoint
	Candidates []Edge
}

// Conflict checks the requested relationship and previously active links.
func (g *Graph[T]) Conflict(a, b Endpoint, linked bool, active []Edge) (Edge, bool) {
	root, _ := g.Reduce()
	if (root(a.Reference()) == root(b.Reference())) != linked {
		return Edge{Left: a, Right: b}, true
	}
	for _, link := range active {
		if root(link.Left.Reference()) != root(link.Right.Reference()) {
			return link, true
		}
	}
	return Edge{}, false
}

// Reduce returns the root of each reference and the effective explicit links.
func (g *Graph[T]) Reduce() (func(string) string, []Edge) {
	var explicit, splits []Edge
	// Choose one effective contribution per pair.
	effective := map[string]Edge{}
	for _, choice := range g.Candidates {
		left, right := choice.Left, choice.Right
		if Compare(left, right) > 0 {
			left, right = right, left
		}
		choice.Left, choice.Right = left, right
		key := left.Reference() + "/" + right.Reference()
		old, exists := effective[key]
		if !exists || newerMeetingDecision(choice, old) {
			effective[key] = choice
		}
	}
	for _, choice := range effective {
		if choice.Decision == "split" {
			splits = append(splits, choice)
		} else {
			explicit = append(explicit, choice)
		}
	}
	parent := map[string]string{}
	for key := range g.Nodes {
		parent[key] = key
	}
	var root func(string) string
	root = func(key string) string {
		if parent[key] != key {
			parent[key] = root(parent[key])
		}
		return parent[key]
	}
	groupByMember := map[string][][]Endpoint{}
	var vertices []Endpoint
	for _, group := range g.Groups {
		for _, member := range group {
			key := member.Reference()
			if len(groupByMember[key]) == 0 {
				vertices = append(vertices, member)
			}
			groupByMember[key] = append(groupByMember[key], group)
		}
	}
	slices.SortFunc(explicit, func(a, b Edge) int {
		if c := Compare(a.Left, b.Left); c != 0 {
			return c
		}
		return Compare(a.Right, b.Right)
	})
	join := func(edge Edge) {
		a, b := root(edge.Left.Reference()), root(edge.Right.Reference())
		if a == b {
			return
		}
		for _, split := range splits {
			x, y := root(split.Left.Reference()), root(split.Right.Reference())
			if x == a && y == b || x == b && y == a {
				return
			}
		}
		parent[b] = a
	}
	slices.SortFunc(vertices, Compare)
	// Join copies first so a note split applies to every copy still joined.
	var others []Endpoint
	for _, events := range []bool{true, false} {
		for _, pair := range explicit {
			if (pair.Left.Kind == Event && pair.Right.Kind == Event) == events {
				join(pair)
			}
		}
		for _, member := range vertices {
			others = others[:0]
			for _, group := range groupByMember[member.Reference()] {
				for _, other := range group {
					if Compare(member, other) < 0 {
						others = append(others, other)
					}
				}
			}
			slices.SortFunc(others, Compare)
			for _, other := range others {
				if (member.Kind == Event && other.Kind == Event) == events {
					join(Edge{Left: member, Right: other})
				}
			}
		}
	}
	return root, explicit
}
