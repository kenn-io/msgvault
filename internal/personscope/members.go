package personscope

import (
	"context"
	"slices"
)

// clusterExpander is implemented by analytics engines that expand Explore
// participant filters through committed identity clusters.
type clusterExpander interface {
	ExpandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error)
}

// ClusterLinks reads the archive's current identity links.
type ClusterLinks interface {
	ClusterMembers(id int64) ([]int64, error)
}

// ExpandMembers adds the identities linked to ids. It asks engine for committed
// clusters and falls back to links when engine has none.
func ExpandMembers(ctx context.Context, engine any, links ClusterLinks, ids []int64) ([]int64, error) {
	if clusters, ok := engine.(clusterExpander); ok {
		return clusters.ExpandParticipantClusterMembers(ctx, ids)
	}
	if links == nil {
		return ids, nil
	}
	var members []int64
	for _, id := range ids {
		linked, err := links.ClusterMembers(id)
		if err != nil {
			return nil, err
		}
		members = append(members, linked...)
	}
	slices.Sort(members)
	return slices.Compact(members), nil
}

// ExpandGroups applies ExpandMembers to each group in place.
func ExpandGroups(ctx context.Context, engine any, links ClusterLinks, groups [][]int64) error {
	for i, ids := range groups {
		members, err := ExpandMembers(ctx, engine, links, ids)
		if err != nil {
			return err
		}
		groups[i] = members
	}
	return nil
}
