package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/beeperidentity"
)

type ghostAnchor struct {
	participant                             int64
	account, user, service, network, native string
	sources                                 []int64
	disagrees                               bool
}

func (a *ghostAnchor) check() string {
	switch {
	case a.account == "":
		return "no_account"
	case a.network == "":
		return "unsupported_network"
	case a.native == "":
		return "unparsed"
	case a.service == "":
		return "service_unverified"
	case a.service != a.network && !(a.network == "messenger" && a.service == "facebook"):
		return "service_mismatch"
	case len(a.sources) == 0:
		return "account_unproven"
	case a.disagrees:
		return "native_id_disagrees"
	}
	return ""
}

func (a *ghostAnchor) agrees(provider string) bool {
	if provider == "" || provider == beeperidentity.Fallback(a.account, a.user) {
		return true
	}
	service, kind, scope, id, ok := beeperidentity.DecodeProvider(provider)
	if !ok || service != a.service {
		return false
	}
	if kind != "account" || scope != a.account {
		// Telegram also records its global export identity.
		if service != "telegram" || kind != "service" || scope != "" {
			return false
		}
	}
	return id == a.native || a.network == "signal" && strings.EqualFold(id, a.native)
}

// Match the Beeper branch of fullParticipantIdentifierWhere, retaining the
// actual sources and native keys. A source merge moves room support but leaves
// the account in source_ref. Only follow recorded Beeper-to-Beeper merges.
func readGhostAnchors(ctx context.Context, tx *loggedTx) ([]ghostAnchor, error) {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE accounts(origin,account,source_id) AS (
		SELECT id,identifier,id FROM sources WHERE source_type='beeper'
		UNION
		SELECT a.origin,a.account,d.id FROM accounts a
		JOIN source_settings ss ON ss.source_id=a.source_id
		JOIN sources d ON d.id=ss.merged_into_source_id AND d.source_type='beeper'
	)
	SELECT pi.id,pi.participant_id,pi.identifier_value,COALESCE(cs.slug,''),
		COALESCE(a.origin,0),COALESCE(a.account,''),COALESCE(o.source_ref,''),COALESCE(o.provider_user_id,''),
		CASE WHEN o.service_id=pi.service_id
		 AND (o.scope_kind=pi.scope_kind OR (o.scope_kind IS NULL AND pi.scope_kind IS NULL))
		 AND (o.scope_value=pi.scope_value OR (o.scope_value IS NULL AND pi.scope_value IS NULL))
		 THEN true ELSE false END
	FROM participant_identifiers pi
	LEFT JOIN communication_services cs ON cs.id=pi.service_id
	LEFT JOIN participant_contact_observations o ON o.participant_id=pi.participant_id
	 AND o.active_until IS NULL AND o.superseded_at IS NULL AND o.source='archive_observation'
	 AND `+FullObservationWhere("o")+`
	LEFT JOIN accounts a ON a.source_id=o.source_id
	WHERE pi.identifier_type='beeper' ORDER BY pi.id,a.origin`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var anchors []ghostAnchor
	var last int64
	for rows.Next() {
		var row, pid, source int64
		var value, service, account, ref, provider string
		var classified bool
		if err := rows.Scan(&row, &pid, &value, &service, &source, &account, &ref, &provider, &classified); err != nil {
			return nil, err
		}
		if len(anchors) == 0 || last != row {
			last = row
			origin, user, _ := beeperidentity.Decode(value)
			network, native, _ := beeperidentity.ParseGhost(user)
			anchors = append(anchors, ghostAnchor{participant: pid, account: origin, user: user, service: service, network: network, native: native})
		}
		a := &anchors[len(anchors)-1]
		if source == 0 || account != a.account || ref != "beeper:"+account+":"+a.user {
			continue
		}
		if classified && !slices.Contains(a.sources, source) {
			a.sources = append(a.sources, source)
		}
		if !a.agrees(provider) {
			a.disagrees = true
		}
	}
	return anchors, rows.Err()
}

type ghostLink struct {
	A, B int64
	Key  string
}

func (r *BeeperGhostLinkResult) skip(network, reason string) {
	for i := range r.Skipped {
		item := &r.Skipped[i]
		if item.Network == network && item.Reason == reason {
			item.Count++
			return
		}
	}
	r.Skipped = append(r.Skipped, BeeperGhostSkip{Network: network, Reason: reason, Count: 1})
}

func ghostBindings(ctx context.Context, tx *loggedTx) (map[int64]int64, error) {
	rows, err := tx.QueryContext(ctx, "SELECT participant_id,person_id FROM person_participants")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	bindings := map[int64]int64{}
	for rows.Next() {
		var id, person int64
		if err := rows.Scan(&id, &person); err != nil {
			return nil, err
		}
		bindings[id] = person
	}
	return bindings, rows.Err()
}

func ghostComponent(components map[int64]int64, id int64) int64 {
	if root := components[id]; root != 0 {
		return root
	}
	return id
}

func ghostDeclines(ctx context.Context, tx *loggedTx, components map[int64]int64) (map[linkEdge]bool, map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT left_id,right_id,COALESCE(normalized_value,'')
	FROM identity_match_candidates WHERE left_kind='participant' AND right_kind='participant'
	AND state IN ('rejected','conflict')`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	pairs, keys := map[linkEdge]bool{}, map[string]bool{}
	for rows.Next() {
		var a, b int64
		var key string
		if err := rows.Scan(&a, &b, &key); err != nil {
			return nil, nil, err
		}
		lo, hi := normalizeEdge(ghostComponent(components, a), ghostComponent(components, b))
		pairs[linkEdge{lo, hi}] = true
		keys[key] = true
	}
	return pairs, keys, rows.Err()
}

func (s *Store) planBeeperGhostLinksTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult) ([]ghostLink, error) {
	anchors, err := readGhostAnchors(ctx, tx)
	if err != nil {
		return nil, err
	}
	edges, err := s.loadLinkEdgesTxContext(ctx, tx)
	if err != nil {
		return nil, err
	}
	components := clustersFromEdges(edges)
	adj := buildAdjacency(edges)
	bindings, err := ghostBindings(ctx, tx)
	if err != nil {
		return nil, err
	}
	declined, declinedKeys, err := ghostDeclines(ctx, tx, components)
	if err != nil {
		return nil, err
	}

	// An existing link can bridge two otherwise disjoint groups. Apply the
	// multiple-key veto to the whole component before planning any edge.
	groups := map[string]map[int64][]int64{}
	networks := map[string]string{}
	firstKey := map[int64]string{}
	multiple := map[int64]bool{}
	for _, a := range anchors {
		if reason := a.check(); reason != "" {
			result.skip(a.network, reason)
			continue
		}
		key := ProviderIdentityKey(a.network, "network", "", a.native)
		root := ghostComponent(components, a.participant)
		if firstKey[root] != "" && firstKey[root] != key {
			multiple[root] = true
		}
		firstKey[root] = key
		networks[key] = a.network
		if groups[key] == nil {
			groups[key] = map[int64][]int64{}
		}
		groups[key][a.participant] = append(groups[key][a.participant], a.sources...)
	}

	var plan []ghostLink
	var countIDs []int64
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		group := groups[key]
		if len(group) < 2 {
			continue
		}
		cluster := BeeperGhostCluster{Network: networks[key]}
		roots := map[int64]bool{}
		people := map[int64]bool{}
		participants := map[int64]bool{}
		var representatives []int64
		for _, id := range slices.Sorted(maps.Keys(group)) {
			root := ghostComponent(components, id)
			if roots[root] {
				continue
			}
			if multiple[root] {
				cluster.Conflict = "multiple_keys"
			}
			for other := range roots {
				lo, hi := normalizeEdge(root, other)
				if declined[linkEdge{lo, hi}] || declinedKeys[key] {
					cluster.Conflict = "declined"
				}
			}
			roots[root] = true
			representatives = append(representatives, id)
			for member := range componentOfAdj(id, adj) {
				participants[member] = true
			}
		}
		if len(roots) == 1 {
			result.skip(cluster.Network, "already_linked")
			continue
		}
		// Include existing peers in the review. Joining their component can
		// attach them to a person even when they have no Beeper identifier.
		unbound := 0
		for _, id := range slices.Sorted(maps.Keys(participants)) {
			sources := group[id]
			slices.Sort(sources)
			if bindings[id] != 0 {
				people[bindings[id]] = true
			} else {
				unbound++
			}
			cluster.Participants = append(cluster.Participants, BeeperGhostParticipant{
				ParticipantID: id, PersonID: bindings[id], SourceIDs: slices.Compact(sources), ComponentID: ghostComponent(components, id),
			})
			countIDs = append(countIDs, id)
		}
		if len(people) > 1 {
			cluster.Conflict = "two_people"
		}
		result.Clusters = append(result.Clusters, cluster)
		if cluster.Conflict != "" {
			continue
		}
		if len(people) > 0 {
			result.Memberships += unbound
			// Join the covering person first. Each later edge then owns
			// just the new component it attaches, even if the person has
			// the highest participant ID in a multi-way match.
			if bindings[representatives[0]] == 0 {
				for i, id := range representatives[1:] {
					if bindings[id] != 0 {
						representatives[1], representatives[i+1] = id, representatives[1]
						break
					}
				}
			}
		}
		for _, id := range representatives[1:] {
			plan = append(plan, ghostLink{representatives[0], id, key})
		}
	}
	result.Links = len(plan)
	if err := countGhostMessages(ctx, tx, result, countIDs); err != nil {
		return nil, err
	}
	// Bind the hidden network keys as well as every displayed participant,
	// component, source, membership and count to the reviewed request.
	h := sha256.New()
	if err := hashIdentityMatchValue(h, plan); err != nil {
		return nil, err
	}
	if err := hashIdentityMatchValue(h, result.Clusters); err != nil {
		return nil, err
	}
	result.ReviewToken = hex.EncodeToString(h.Sum(nil))
	return plan, nil
}

func countGhostMessages(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, ids []int64) error {
	counts := map[int64]int64{}
	for chunk := range slices.Chunk(ids, 500) {
		marks, args := sortedIDPlaceholders(chunk)
		rows, err := tx.QueryContext(ctx, `SELECT m.sender_id,COUNT(*) FROM messages m
			WHERE m.sender_id IN (`+marks+`) AND `+LiveMessagesWhere("m", true)+` AND `+FullMessageWhere("m")+`
			GROUP BY m.sender_id`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, n int64
			if err := rows.Scan(&id, &n); err != nil {
				_ = rows.Close()
				return err
			}
			counts[id] = n
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for _, cluster := range result.Clusters {
		for i, p := range cluster.Participants {
			cluster.Participants[i].MessagesSent = counts[p.ParticipantID]
		}
	}
	return nil
}
