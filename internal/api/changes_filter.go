package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

type changesFilter struct {
	PersonID                   int64
	SourceIDs, ConversationIDs []int64
	IncomingOnly               bool
	participants               []int64
	grantRefs                  []changeGrantRef
	hideCalendarEvents         bool
}

func (f changesFilter) hasSelectors() bool {
	return f.PersonID != 0 || len(f.SourceIDs) != 0 || len(f.ConversationIDs) != 0 || f.IncomingOnly
}

func parseChangesFilter(r *http.Request) (changesFilter, error) {
	var f changesFilter
	var err error
	f.PersonID, _, err = apiwire.QueryInt64(r, "person_id")
	if err != nil {
		return f, err
	}
	if r.URL.Query().Has("person_id") && f.PersonID <= 0 {
		return f, apiwire.NewParamError("person_id", "person_id must be positive")
	}
	for _, item := range []struct {
		name   string
		target *[]int64
	}{{"source_id", &f.SourceIDs}, {"conversation_id", &f.ConversationIDs}} {
		values, _, e := apiwire.QueryInt64s(r, item.name)
		if e != nil {
			return f, e
		}
		if len(values) > 50 {
			return f, apiwire.NewParamError(item.name, item.name+" accepts at most 50 values")
		}
		for _, id := range values {
			if id <= 0 {
				return f, apiwire.NewParamError(item.name, item.name+" values must be positive")
			}
		}
		slices.Sort(values)
		*item.target = slices.Compact(values)
	}
	f.IncomingOnly, _, err = apiwire.QueryBool(r, "incoming_only")
	if err != nil {
		return f, err
	}
	if r.URL.Query().Has("incoming_only") && r.URL.Query().Get("incoming_only") == "" {
		return f, apiwire.NewParamError("incoming_only", "incoming_only must be a boolean")
	}
	return f, nil
}

type changeGrantRef struct{ Type, Identifier string }

func (f changesFilter) bindGrant(grant *agentgrant.Grant) changesFilter {
	// A non-nil slice distinguishes even an empty grant from an owner.
	f.grantRefs = make([]changeGrantRef, 0, len(grant.Sources))
	for _, ref := range grant.Sources {
		f.grantRefs = append(f.grantRefs, changeGrantRef{ref.Type, ref.Identifier})
	}
	slices.SortFunc(f.grantRefs, func(a, b changeGrantRef) int {
		if n := strings.Compare(a.Type, b.Type); n != 0 {
			return n
		}
		return strings.Compare(a.Identifier, b.Identifier)
	})
	f.hideCalendarEvents = !grant.HasPermission(agentgrant.PermissionCalendarEventRead)
	return f
}

func (f changesFilter) digest() string {
	if !f.hasSelectors() && f.grantRefs == nil {
		return ""
	}
	// Omit nil grant references to preserve the owner's filter encoding.
	data, err := json.Marshal(struct {
		PersonID                   int64
		SourceIDs, ConversationIDs []int64
		IncomingOnly               bool
		GrantRefs                  []changeGrantRef `json:",omitzero"`
		HideCalendarEvents         bool             `json:",omitzero"`
	}{f.PersonID, f.SourceIDs, f.ConversationIDs, f.IncomingOnly, f.grantRefs, f.hideCalendarEvents}, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func (f changesFilter) matches(m store.ChangedMessage) bool {
	return (f.PersonID == 0 || slices.Contains(f.participants, m.SenderID)) &&
		(len(f.SourceIDs) == 0 || slices.Contains(f.SourceIDs, m.SourceID)) &&
		(len(f.ConversationIDs) == 0 || slices.Contains(f.ConversationIDs, m.ConversationID)) &&
		(!f.IncomingOnly || !m.SentByOwner)
}
