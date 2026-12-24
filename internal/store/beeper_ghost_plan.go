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
	case a.native == "" && beeperidentity.IsPhoneGhost(a.user):
		return "phone_based"
	case a.network == "":
		return "unsupported_network"
	case a.native == "":
		return "unparsed"
	// Instagram shares the opaque Meta bridge prefix, so only an explicit
	// messenger or facebook service verifies that network.
	case a.service == "" || a.service == "sh-meta":
		return "service_unverified"
	case !a.carries(a.service):
		return "service_mismatch"
	case len(a.sources) == 0:
		return "account_unproven"
	case a.disagrees:
		return "native_id_disagrees"
	}
	return ""
}

func (a *ghostAnchor) carries(service string) bool {
	return service == a.network || beeperidentity.GhostNetwork(service) == a.network ||
		a.network == "messenger" && service == "facebook"
}

// A sync that learns the network's name reclassifies the contact, but its
// earlier observations keep the bridge's name for that same network.
func (a *ghostAnchor) agrees(provider string) bool {
	if provider == "" || provider == beeperidentity.Fallback(a.account, a.user) {
		return true
	}
	service, kind, scope, id, ok := beeperidentity.DecodeProvider(provider)
	if !ok || !a.carries(service) {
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
// actual sources and native keys. Signal username normalization retries
// without service or scope, retaining the account-qualified provider key.
// The classified anchor, source reference and provider must still agree.
// A source merge moves room support but leaves the account in source_ref.
// Only follow recorded Beeper-to-Beeper merges.
func (s *Store) readGhostAnchors(ctx context.Context, tx *loggedTx) ([]ghostAnchor, error) {
	_, originMatch := beeperIdentifierOriginSQL("pi", "o", "src", "origin", s.IsPostgreSQL())
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE accounts(origin,source_id) AS (
		SELECT id,id FROM sources WHERE source_type='beeper'
		UNION
		SELECT a.origin,d.id FROM accounts a
		JOIN source_settings ss ON ss.source_id=a.source_id
		JOIN sources d ON d.id=ss.merged_into_source_id AND d.source_type='beeper'
	)
	SELECT pi.id,pi.participant_id,pi.identifier_value,COALESCE(cs.slug,''),
		COALESCE(origin.id,0),COALESCE(o.provider_user_id,''),
		CASE WHEN cs.slug='signal' AND o.address_kind='username'
		 AND o.service_id IS NULL AND o.scope_kind IS NULL AND o.scope_value IS NULL
		 AND COALESCE(o.provider_user_id,'')<>'' THEN true
		 WHEN `+identifierClassificationWhere("pi", "o", s.IsPostgreSQL())+` THEN true ELSE false END
	FROM participant_identifiers pi
	LEFT JOIN communication_services cs ON cs.id=pi.service_id
	LEFT JOIN participant_contact_observations o ON o.participant_id=pi.participant_id
	 AND o.active_until IS NULL AND o.superseded_at IS NULL AND o.source='archive_observation'
	 AND `+FullObservationWhere("o")+`
	LEFT JOIN sources src ON src.id=o.source_id
	LEFT JOIN accounts a ON a.source_id=o.source_id
	LEFT JOIN sources origin ON origin.id=a.origin AND `+originMatch+`
	WHERE pi.identifier_type='beeper' ORDER BY pi.id,a.origin`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var anchors []ghostAnchor
	var last int64
	for rows.Next() {
		var row, pid, source int64
		var value, service, provider string
		var classified bool
		if err := rows.Scan(&row, &pid, &value, &service, &source, &provider, &classified); err != nil {
			return nil, err
		}
		if len(anchors) == 0 || last != row {
			last = row
			origin, user, _ := beeperidentity.Decode(value)
			network, native, _ := beeperidentity.ParseGhost(user)
			anchors = append(anchors, ghostAnchor{participant: pid, account: origin, user: user, service: service, network: network, native: native})
		}
		a := &anchors[len(anchors)-1]
		if source == 0 {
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

// keep records a link that undo left in place. A link already gone is not one.
func (r *BeeperGhostLinkResult) keep(reason string) {
	r.skip("", reason)
	if reason != "already_gone" {
		r.Kept++
	}
}

func ghostComponent(components map[int64]int64, id int64) int64 {
	if root := components[id]; root != 0 {
		return root
	}
	return id
}

// A rejection separates components, even when a third participant would
// be the proposed hub. A later explicit link reunites the endpoints and
// leaves the historical decision in place without vetoing new participants.
type ghostDecisions struct {
	declined map[int64][]int64
	existing map[string][]linkEdge
}

func readGhostDecisions(ctx context.Context, tx *loggedTx, components map[int64]int64) (ghostDecisions, error) {
	// Generated username and provider ID collisions can reflect different
	// account scopes. Address conflicts and explicit decisions still veto.
	// Re-accepting an undone batch candidate commits the decision before
	// applying the link. Don't propose a duplicate while recovery is pending.
	rows, err := tx.QueryContext(ctx, `SELECT left_id,right_id,COALESCE(normalized_value,''),
		state IN ('rejected','conflict')
	FROM identity_match_candidates WHERE left_kind='participant' AND right_kind='participant'
	AND (state='rejected' OR (state='conflict' AND
		(COALESCE(observation_conflict_origin,'')<>'generated' OR decided_by='user'
			OR basis NOT IN ('service_scope_username','stable_provider_id')))
		OR (application_pending AND basis='stable_provider_id' AND service_id IS NULL AND scope_kind IS NULL
			AND scope_value IS NULL AND normalized_value LIKE 'provider:%'))`)
	d := ghostDecisions{declined: map[int64][]int64{}, existing: map[string][]linkEdge{}}
	if err != nil {
		return d, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var link ghostLink
		var declined bool
		if err := rows.Scan(&link.A, &link.B, &link.Key, &declined); err != nil {
			return d, err
		}
		left, right := ghostComponent(components, link.A), ghostComponent(components, link.B)
		if left == right {
			continue
		}
		if declined {
			d.declined[left] = append(d.declined[left], right)
		} else {
			d.existing[link.Key] = append(d.existing[link.Key], linkEdge{left, right})
		}
	}
	return d, rows.Err()
}

func (s *Store) planBeeperGhostLinksTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult) ([]ghostLink, error) {
	anchors, err := s.readGhostAnchors(ctx, tx)
	if err != nil {
		return nil, err
	}
	edges, err := s.loadLinkEdgesTxContext(ctx, tx)
	if err != nil {
		return nil, err
	}
	adj := buildAdjacency(edges)
	components := clustersFromAdjacency(adj)
	decisions, err := readGhostDecisions(ctx, tx, components)
	if err != nil {
		return nil, err
	}

	// A peer on another network is not a competing provider identity.
	type componentNetwork struct {
		root    int64
		network string
	}
	groups := map[string]map[int64][]int64{}
	networks := map[string]string{}
	firstKey := map[componentNetwork]string{}
	multiple := map[componentNetwork]bool{}
	for _, a := range anchors {
		if reason := a.check(); reason != "" {
			result.skip(a.network, reason)
			continue
		}
		key := ProviderIdentityKey(a.network, "network", "", a.native)
		root := componentNetwork{ghostComponent(components, a.participant), a.network}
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

	needed := map[int64]bool{}
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		for id := range group {
			if !needed[id] {
				for member := range componentOfAdj(id, adj) {
					needed[member] = true
				}
			}
		}
	}
	bindings := map[int64]int64{}
	err = queryInChunksContext(ctx, tx, slices.Sorted(maps.Keys(needed)), nil,
		"SELECT participant_id,person_id FROM person_participants WHERE participant_id IN (%s)", func(rows *loggedRows) error {
			var id, person int64
			if err := rows.Scan(&id, &person); err != nil {
				return err
			}
			bindings[id] = person
			return nil
		})
	if err != nil {
		return nil, err
	}

	// One component may participate in exact matches on two networks.
	// Detect competing person assignments before selecting either proposal.
	type proposal struct {
		index           int
		key             string
		representatives []int64
		memberships     int
	}
	var proposals []proposal
	proposedPerson := map[int64]int64{}
	competing := map[int64]bool{}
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
			if multiple[componentNetwork{root, cluster.Network}] {
				cluster.Conflict = "multiple_keys"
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
		for root := range roots {
			for _, other := range decisions.declined[root] {
				if roots[other] {
					cluster.Conflict = "declined"
				}
			}
		}
		// Include existing peers in the review. Joining their component can
		// attach them to a person even when they have no Beeper identifier.
		bound := map[int64]bool{}
		unbound := 0
		for _, id := range slices.Sorted(maps.Keys(participants)) {
			sources := group[id]
			slices.Sort(sources)
			if bindings[id] != 0 {
				people[bindings[id]] = true
				bound[ghostComponent(components, id)] = true
			} else {
				unbound++
			}
			cluster.Participants = append(cluster.Participants, BeeperGhostParticipant{
				ParticipantID: id, PersonID: bindings[id], SourceIDs: slices.Compact(sources), ComponentID: ghostComponent(components, id),
			})
			countIDs = append(countIDs, id)
		}
		for _, pair := range decisions.existing[key] {
			if roots[pair.a] && roots[pair.b] && cluster.Conflict == "" {
				cluster.Conflict = "existing_candidate"
			}
		}
		if len(people) > 1 {
			cluster.Conflict = "two_people"
		}
		result.Clusters = append(result.Clusters, cluster)
		if cluster.Conflict != "" {
			continue
		}
		if len(people) == 0 {
			unbound = 0
		}
		for person := range people {
			for root := range roots {
				if prior := proposedPerson[root]; prior != 0 && prior != person {
					competing[root] = true
				}
				proposedPerson[root] = person
			}
			// Include the covering person in the first link even when only
			// a peer of the representative is assigned (e.g. after CardDAV undo).
			for i, id := range representatives {
				if bound[ghostComponent(components, id)] {
					if i > 1 {
						representatives[1], representatives[i] = id, representatives[1]
					}
					break
				}
			}
		}
		proposals = append(proposals, proposal{len(result.Clusters) - 1, key, representatives, unbound})
	}

	// Overlapping joins would change the reviewed components during apply.
	// Defer the second join until it can be reviewed with its new peers.
	planned := map[int64]bool{}
	var plan []ghostLink
	for _, p := range proposals {
		cluster := &result.Clusters[p.index]
		for _, id := range p.representatives {
			root := ghostComponent(components, id)
			if competing[root] {
				cluster.Conflict = "two_people"
				break
			}
			if planned[root] {
				cluster.Conflict = "overlapping_cluster"
			}
		}
		if cluster.Conflict != "" {
			continue
		}
		result.Memberships += p.memberships
		for _, id := range p.representatives {
			planned[ghostComponent(components, id)] = true
		}
		for _, id := range p.representatives[1:] {
			plan = append(plan, ghostLink{p.representatives[0], id, p.key})
		}
	}
	result.Links = len(plan)
	// Bind the hidden keys and reviewed identities before adding names and
	// live message counts. Neither changes a decision.
	h := sha256.New()
	if err := hashIdentityMatchValue(h, plan); err != nil {
		return nil, err
	}
	if err := hashIdentityMatchValue(h, result.Clusters); err != nil {
		return nil, err
	}
	result.ReviewToken = hex.EncodeToString(h.Sum(nil))
	return plan, describeGhostParticipants(ctx, tx, result, countIDs)
}

func describeGhostParticipants(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, ids []int64) error {
	counts := map[int64]int64{}
	err := queryInChunksContext(ctx, tx, ids, nil, `SELECT m.sender_id,COUNT(*) FROM messages m
		WHERE m.sender_id IN (%s) AND `+LiveMessagesWhere("m", true)+` AND `+FullMessageWhere("m")+`
		GROUP BY m.sender_id`, func(rows *loggedRows) error {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			return err
		}
		counts[id] = n
		return nil
	})
	if err != nil {
		return err
	}
	names := map[int64]string{}
	err = queryInChunksContext(ctx, tx, ids, nil, `SELECT p.id,COALESCE(`+participantNameValueSQL("p.display_name")+`,'')
		FROM participants p WHERE p.id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		names[id] = name
		return nil
	})
	if err != nil {
		return err
	}
	for _, cluster := range result.Clusters {
		for i, p := range cluster.Participants {
			cluster.Participants[i].Name = names[p.ParticipantID]
			cluster.Participants[i].MessagesSent = counts[p.ParticipantID]
		}
	}
	return nil
}
