package signalexport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// messageKeyVersion is fixed independently of sync-cursor state format bumps so
// cursor migrations never re-key or duplicate archived messages.
const messageKeyVersion = "v1"

// defaultMaxSlots bounds in-memory collision tracking during the counting pass.
// Tests may override it temporarily to exercise the limit on small fixtures.
var defaultMaxSlots = 500000

var errSlotLimit = errors.New("signal export: timestamp tracking limit exceeded")

func parseSignalUUID(raw []byte) string {
	if len(raw) != 16 {
		return ""
	}
	u, err := uuid.FromBytes(raw)
	if err != nil || u == uuid.Nil {
		return ""
	}
	return u.String()
}

func recipientPeer(r recipient) peer {
	n := 0
	if r.Self != nil {
		n++
	}
	if r.Contact != nil {
		n++
	}
	if r.Group != nil {
		n++
	}
	if n != 1 {
		return peer{}
	}
	if r.Self != nil {
		return peer{key: "self", kind: "direct_chat"}
	}
	if c := r.Contact; c != nil {
		name := strings.TrimSpace(c.Given + " " + c.Family)
		if name == "" {
			name = strings.TrimSpace(c.SystemGiven + " " + c.SystemFamily)
		}
		p := peer{name: name, kind: "direct_chat", aci: parseSignalUUID(c.ACI), pni: parseSignalUUID(c.PNI)}
		if c.E164 != "" && c.E164 != "0" {
			p.phone = signalandroid.NormalizePhone("+" + string(c.E164))
		}
		if p.name == "" {
			p.name = p.phone
		}
		var keys []string
		if p.aci != "" {
			keys = append(keys, "aci:"+p.aci)
		}
		if p.pni != "" {
			keys = append(keys, "pni:"+p.pni)
		}
		if p.phone != "" {
			keys = append(keys, "tel:"+p.phone)
		}
		if len(keys) == 0 {
			return peer{}
		}
		p.key = keys[0]
		p.fallbacks = keys[1:]
		return p
	}
	if g := r.Group; g != nil && len(g.MasterKey) == 32 {
		h := sha256.Sum256(g.MasterKey)
		return peer{key: "group:" + hex.EncodeToString(h[:]), name: g.Snapshot.Title.Title, kind: "group_chat"}
	}
	return peer{}
}

// peerResolver preserves archived direct conversation keys and group author
// aliases when a contact gains an ACI or changes phone/PNI, using archived
// participant ownership so conflicting accounts or recycled numbers never share
// conversations or message keys.
type peerResolver struct {
	st               *store.Store
	sourceID         int64
	selfPhone        string
	ownerID          int64
	archivedConvs    map[string]bool
	conflictedPhones map[string]int64
	loaded           bool
	resolved         map[decimal]peer
}

func newPeerResolver(st *store.Store, sourceID int64, selfPhone string, conflictedPhones map[string]int64) *peerResolver {
	return &peerResolver{
		st:               st,
		sourceID:         sourceID,
		selfPhone:        selfPhone,
		conflictedPhones: conflictedPhones,
		resolved:         map[decimal]peer{},
	}
}

func (pr *peerResolver) load(ctx context.Context) error {
	if pr.loaded {
		return nil
	}
	ids, err := pr.st.ListSourceConversationIDsContext(ctx, pr.sourceID)
	if err != nil {
		return err
	}
	pr.archivedConvs = make(map[string]bool, len(ids))
	for _, id := range ids {
		pr.archivedConvs[id] = true
	}
	if len(pr.archivedConvs) > 0 {
		pr.ownerID, _, err = pr.st.ParticipantByIdentifierContext(ctx, signalandroid.SourceType, pr.selfPhone)
		if err != nil {
			return err
		}
	}
	pr.loaded = true
	return nil
}

func isRenumberableDirectKey(key string) bool {
	return strings.HasPrefix(key, "pni:") || strings.HasPrefix(key, "tel:")
}

func isDirectConvKey(key string) bool {
	return strings.HasPrefix(key, "aci:") || strings.HasPrefix(key, "pni:") || strings.HasPrefix(key, "tel:")
}

func collectIdentityTokens(identity *store.ParticipantIdentityContext) map[string]bool {
	tokens := map[string]bool{}
	for _, ident := range identity.Identifiers {
		switch ident.Type {
		case signalandroid.ACIIdentifierType:
			tokens["aci:"+ident.Value] = true
		case signalandroid.PNIIdentifierType:
			tokens["pni:"+ident.Value] = true
		case signalandroid.SourceType:
			tokens["tel:"+ident.Value] = true
		}
	}
	for _, member := range identity.Members {
		if member.Phone != "" {
			tokens["tel:"+member.Phone] = true
		}
	}
	return tokens
}

// phoneOwnerConflicts reports whether an archived participant holding p.phone
// belongs to a different Signal account than p: either a different ACI, or
// (when p has no ACI) an archived ACI already claimed by another recipient in
// this export.
func phoneOwnerConflicts(identity *store.ParticipantIdentityContext, p peer, claims map[string]int) bool {
	for _, ident := range identity.Identifiers {
		if ident.Type != signalandroid.ACIIdentifierType {
			continue
		}
		if p.aci != "" && ident.Value != p.aci {
			return true
		}
		if p.aci == "" && claims["aci:"+ident.Value] > 0 {
			return true
		}
	}
	return false
}

// phoneConflictRecorded reports whether p.phone has a persisted cross-import
// conflict with the current phone holder (or an unresolved same-export
// conflict) that p has not proven ownership of via aciPID.
func phoneConflictRecorded(conflicted map[string]int64, phone string, curPID, aciPID int64) bool {
	if phone == "" {
		return false
	}
	holder, ok := conflicted[phone]
	if !ok {
		return false
	}
	if aciPID != 0 && curPID != 0 && aciPID == curPID {
		return false
	}
	return holder == 0 || curPID == 0 || curPID == holder
}

// recordExportPhoneConflicts persists phone conflicts discovered across
// export recipients and archived phone ownership before identity decisions are
// cached or messages are filtered, returning true if any new conflict was
// persisted. Conflicts are retained until the former owner's move to another
// number is actually committed.
func recordExportPhoneConflicts(ctx context.Context, st *store.Store, peers map[decimal]peer, claims map[string]int, conflicted map[string]int64, record func(phone string, holderPID int64) (bool, error)) (bool, error) {
	added := false
	var multiPhones []string
	for tok, count := range claims {
		if count > 1 && strings.HasPrefix(tok, "tel:") {
			multiPhones = append(multiPhones, strings.TrimPrefix(tok, "tel:"))
		}
	}
	slices.Sort(multiPhones)
	for _, phone := range multiPhones {
		changed, err := record(phone, 0)
		if err != nil {
			return false, err
		}
		added = added || changed
	}

	var peerIDs []decimal
	for id, p := range peers {
		if p.kind == "direct_chat" && p.key != "self" && p.phone != "" && (p.aci != "" || p.pni != "") {
			peerIDs = append(peerIDs, id)
		}
	}
	slices.Sort(peerIDs)
	for _, id := range peerIDs {
		p := peers[id]
		curPID, err := st.ParticipantByPhoneContext(ctx, p.phone)
		if err != nil {
			return false, err
		}
		if curPID == 0 {
			continue
		}
		if prev, ok := conflicted[p.phone]; ok && (prev == 0 || prev == curPID) {
			continue
		}
		identity, err := st.GetParticipantIdentityContext(ctx, []int64{curPID})
		if err != nil {
			return false, err
		}
		if phoneOwnerConflicts(identity, p, claims) {
			changed, err := record(p.phone, curPID)
			if err != nil {
				return false, err
			}
			added = added || changed
		}
	}
	return added, nil
}

func uniqueOwnedPhoneKey(phoneOwnedChats []string, phoneTokens map[string]bool, claims map[string]int, ambiguousPhone bool) string {
	if ambiguousPhone {
		return ""
	}
	if len(phoneOwnedChats) == 1 && claims[phoneOwnedChats[0]] == 0 {
		return phoneOwnedChats[0]
	}
	var aciKey string
	for tok := range phoneTokens {
		if strings.HasPrefix(tok, "aci:") && claims[tok] == 0 {
			if aciKey != "" {
				return ""
			}
			aciKey = tok
		}
	}
	return aciKey
}

func (pr *peerResolver) resolve(ctx context.Context, peers map[decimal]peer, claims map[string]int, id decimal) (peer, error) {
	if p, ok := pr.resolved[id]; ok {
		return p, nil
	}
	p := peers[id]
	if p.key == "" || p.key == "self" || p.kind != "direct_chat" {
		pr.resolved[id] = p
		return p, nil
	}
	if err := pr.load(ctx); err != nil {
		return peer{}, err
	}

	ambiguousPNI := p.pni != "" && claims["pni:"+p.pni] > 1
	ambiguousPhone := p.phone != "" && claims["tel:"+p.phone] > 1

	pids, aciPID, aciTokens, currentPhonePID, phoneTokens, pniPID, phoneConflict, histPhoneConflict, pniConflict, err := pr.compatibleParticipants(ctx, p, claims, ambiguousPNI)
	if err != nil {
		return peer{}, err
	}

	var ownedDirectChats, ownedChats, aciOwnedChats, phoneOwnedChats, pniOwnedChats []string
	ownedMap := map[string]bool{}
	aciOwnedMap := map[string]bool{}
	if pr.ownerID != 0 {
		for _, pid := range pids {
			shared, err := pr.st.ListSharedSourceConversationIDsContext(ctx, pr.sourceID, pr.ownerID, pid)
			if err != nil {
				return peer{}, err
			}
			for _, key := range shared {
				if !pr.archivedConvs[key] || !isDirectConvKey(key) {
					continue
				}
				if !ownedMap[key] {
					ownedMap[key] = true
					ownedDirectChats = append(ownedDirectChats, key)
					if isRenumberableDirectKey(key) {
						ownedChats = append(ownedChats, key)
					}
				}
				if pid == aciPID && isRenumberableDirectKey(key) && !aciOwnedMap[key] {
					aciOwnedMap[key] = true
					aciOwnedChats = append(aciOwnedChats, key)
				}
				if pid == currentPhonePID && !slices.Contains(phoneOwnedChats, key) {
					phoneOwnedChats = append(phoneOwnedChats, key)
				}
				if pid == pniPID && !slices.Contains(pniOwnedChats, key) {
					pniOwnedChats = append(pniOwnedChats, key)
				}
			}
		}
	}

	rawFallbacks := slices.Clone(p.fallbacks)

	// Validate primary PNI key against conflicts, unowned archived chats, and
	// competing claims in the same export.
	if strings.HasPrefix(p.key, "pni:") {
		provenPNIOwner := currentPhonePID != 0 && !ambiguousPhone && phoneTokens[p.key]
		invalidPNI := pniConflict || (pr.archivedConvs[p.key] && !ownedMap[p.key]) || (ambiguousPNI && !provenPNIOwner)
		if invalidPNI {
			oldKey := p.key
			telKey := "tel:" + p.phone
			switch {
			case p.phone != "" && !phoneConflict && !histPhoneConflict && !ambiguousPhone && (!pr.archivedConvs[telKey] || ownedMap[telKey]):
				p.key = telKey
				rawFallbacks = slices.DeleteFunc(rawFallbacks, func(k string) bool { return k == p.key || k == oldKey })
			default:
				if alt := uniqueOwnedPhoneKey(phoneOwnedChats, phoneTokens, claims, ambiguousPhone); alt != "" {
					p.key = alt
					rawFallbacks = slices.DeleteFunc(rawFallbacks, func(k string) bool { return k == p.key || k == oldKey })
				} else {
					p.ambiguous = true
					pr.resolved[id] = p
					return p, nil
				}
			}
		}
	}

	// Validate primary phone key against conflicts (current or historical),
	// competing claims in the same export, and unowned archived tel: chats (for
	// example, a former holder who moved numbers).
	if strings.HasPrefix(p.key, "tel:") {
		invalidPhone := phoneConflict || histPhoneConflict || ambiguousPhone || (pr.archivedConvs[p.key] && !ownedMap[p.key])
		if invalidPhone {
			if alt := uniqueOwnedPhoneKey(phoneOwnedChats, phoneTokens, claims, ambiguousPhone); alt != "" {
				p.key = alt
				rawFallbacks = slices.DeleteFunc(rawFallbacks, func(k string) bool { return k == p.key })
			} else {
				p.ambiguous = true
				pr.resolved[id] = p
				return p, nil
			}
		}
	}

	// Build verified fallbacks separately from ambiguous competing claims so
	// group-author lookups report ambiguous_message instead of silently matching.
	var fallbacks, ambiguousFallbacks []string
	addFallback := func(k string) {
		if k == "" || k == p.key || slices.Contains(fallbacks, k) || slices.Contains(ambiguousFallbacks, k) {
			return
		}
		if pniConflict && k == "pni:"+p.pni {
			return
		}
		provenToken := aciTokens[k] || (p.aci == "" && !ambiguousPhone && strings.HasPrefix(k, "pni:") && phoneTokens[k])
		if claims[k] > 1 && !provenToken {
			ambiguousFallbacks = append(ambiguousFallbacks, k)
			return
		}
		if (phoneConflict || histPhoneConflict) && k == "tel:"+p.phone {
			return
		}
		fallbacks = append(fallbacks, k)
	}
	for _, fb := range rawFallbacks {
		addFallback(fb)
	}

	// Reuse an owned archived direct conversation when no primary chat exists
	// yet, preserving chat and message keys across ACI discovery, phone/PNI
	// changes, and phone-only or PNI-only replays. An existing ACI bypasses
	// ambiguous token claims only when that ACI's participant itself owns the chat.
	if !pr.archivedConvs[p.key] {
		chosen := ""
		if len(ownedChats) > 0 {
			for _, fb := range fallbacks {
				if aciOwnedMap[fb] || (ownedMap[fb] && claims[fb] == 1) {
					chosen = fb
					break
				}
			}
			if chosen == "" && len(aciOwnedChats) > 0 {
				chosen = aciOwnedChats[0]
			}
		}
		if chosen == "" && p.aci == "" && len(phoneOwnedChats) == 1 && !ambiguousPhone && claims[phoneOwnedChats[0]] == 0 {
			chosen = phoneOwnedChats[0]
		}
		if chosen == "" && p.aci == "" && (p.phone == "" || phoneConflict) && len(pniOwnedChats) == 1 && !ambiguousPNI && claims[pniOwnedChats[0]] == 0 {
			chosen = pniOwnedChats[0]
		}
		if chosen != "" {
			prevKey := p.key
			p.key = chosen
			fallbacks = slices.DeleteFunc(fallbacks, func(k string) bool { return k == chosen })
			ambiguousFallbacks = slices.DeleteFunc(ambiguousFallbacks, func(k string) bool { return k == chosen })
			addFallback(prevKey)
		}
	}

	// Append durable archived identifiers from compatible participants so group
	// history archived under earlier ACIs, phone numbers, or PNIs still matches.
	if len(pids) > 0 && len(pr.archivedConvs) > 0 {
		identity, err := pr.st.GetParticipantIdentityContext(ctx, pids)
		if err != nil {
			return peer{}, err
		}
		for _, ident := range identity.Identifiers {
			switch ident.Type {
			case signalandroid.ACIIdentifierType:
				addFallback("aci:" + ident.Value)
			case signalandroid.PNIIdentifierType:
				addFallback("pni:" + ident.Value)
			case signalandroid.SourceType:
				addFallback("tel:" + ident.Value)
			}
		}
		for _, member := range identity.Members {
			if member.Phone != "" {
				addFallback("tel:" + member.Phone)
			}
		}
	}

	for _, key := range ownedDirectChats {
		addFallback(key)
	}

	var directFallbacks, ambiguousDirectFallbacks []string
	for _, fb := range fallbacks {
		if ownedMap[fb] {
			directFallbacks = append(directFallbacks, fb)
		}
	}
	for _, amb := range ambiguousFallbacks {
		if pr.archivedConvs[amb] {
			ambiguousDirectFallbacks = append(ambiguousDirectFallbacks, amb)
		}
	}

	p.fallbacks = fallbacks
	p.ambiguousFallbacks = ambiguousFallbacks
	p.directFallbacks = directFallbacks
	p.ambiguousDirectFallbacks = ambiguousDirectFallbacks
	pr.resolved[id] = p
	return p, nil
}

func hasPhoneOrEmail(identity *store.ParticipantIdentityContext, participantID int64) bool {
	if identity == nil {
		return false
	}
	for _, member := range identity.Members {
		if member.ParticipantID == participantID && (member.Phone != "" || member.Email != "") {
			return true
		}
	}
	for _, ident := range identity.Identifiers {
		if ident.ParticipantID == participantID && (ident.Type == "phone" || ident.Type == "email") && ident.Value != "" {
			return true
		}
	}
	return false
}

func (pr *peerResolver) compatibleParticipants(ctx context.Context, p peer, claims map[string]int, ambiguousPNI bool) (
	pids []int64,
	aciPID int64, aciTokens map[string]bool,
	currentPhonePID int64, phoneTokens map[string]bool,
	pniPID int64,
	phoneConflict, histPhoneConflict, pniConflict bool,
	err error,
) {
	addPID := func(pid int64) {
		if pid != 0 && !slices.Contains(pids, pid) {
			pids = append(pids, pid)
		}
	}
	var aciIdentity *store.ParticipantIdentityContext
	if p.aci != "" {
		aciPID, _, err = pr.st.ParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci)
		if err != nil {
			return nil, 0, nil, 0, nil, 0, false, false, false, err
		}
		if aciPID != 0 {
			aciIdentity, err = pr.st.GetParticipantIdentityContext(ctx, []int64{aciPID})
			if err != nil {
				return nil, 0, nil, 0, nil, 0, false, false, false, err
			}
			aciTokens = collectIdentityTokens(aciIdentity)
			addPID(aciPID)
		}
	}
	if p.phone != "" {
		curPID, err := pr.st.ParticipantByPhoneContext(ctx, p.phone)
		if err != nil {
			return nil, 0, nil, 0, nil, 0, false, false, false, err
		}
		histPID, _, err := pr.st.ParticipantByIdentifierContext(ctx, signalandroid.SourceType, p.phone)
		if err != nil {
			return nil, 0, nil, 0, nil, 0, false, false, false, err
		}
		if phoneConflictRecorded(pr.conflictedPhones, p.phone, curPID, aciPID) {
			phoneConflict = true
		} else if curPID != 0 {
			if curPID == aciPID {
				currentPhonePID = curPID
				phoneTokens = aciTokens
			} else if aciPID != 0 && hasPhoneOrEmail(aciIdentity, aciPID) {
				// Both contacts already exist with their own phone or email
				// (e.g., a recycled number from another source). Keep them separate.
				phoneConflict = true
			} else {
				identity, err := pr.st.GetParticipantIdentityContext(ctx, []int64{curPID})
				if err != nil {
					return nil, 0, nil, 0, nil, 0, false, false, false, err
				}
				if phoneOwnerConflicts(identity, p, claims) {
					phoneConflict = true
				} else {
					currentPhonePID = curPID
					phoneTokens = collectIdentityTokens(identity)
					addPID(curPID)
				}
			}
			// If another participant retains the historical signal:phone
			// identifier (e.g. a former holder who moved numbers), do not use
			// tel:<phone> as a group-author fallback for this contact.
			if histPID != 0 && histPID != curPID && histPID != aciPID {
				histPhoneConflict = true
			}
		} else if histPID != 0 && histPID != aciPID {
			// No participant currently owns phone_number = p.phone; check whether
			// a historical signal identifier belongs to a moved or conflicting account.
			identity, err := pr.st.GetParticipantIdentityContext(ctx, []int64{histPID})
			if err != nil {
				return nil, 0, nil, 0, nil, 0, false, false, false, err
			}
			if phoneOwnerConflicts(identity, p, claims) {
				phoneConflict = true
			}
			if !phoneConflict {
				for _, member := range identity.Members {
					if member.ParticipantID == histPID && member.Phone != "" && member.Phone != p.phone {
						phoneConflict = true
						break
					}
				}
			}
			if !phoneConflict {
				addPID(histPID)
			}
		}
	}
	if p.pni != "" {
		rawPNIPID, _, err := pr.st.ParticipantByIdentifierContext(ctx, signalandroid.PNIIdentifierType, p.pni)
		if err != nil {
			return nil, 0, nil, 0, nil, 0, false, false, false, err
		}
		if rawPNIPID != 0 {
			if rawPNIPID == aciPID {
				pniPID = rawPNIPID
			} else {
				identity, err := pr.st.GetParticipantIdentityContext(ctx, []int64{rawPNIPID})
				if err != nil {
					return nil, 0, nil, 0, nil, 0, false, false, false, err
				}
				for _, ident := range identity.Identifiers {
					if ident.Type == signalandroid.ACIIdentifierType {
						if p.aci != "" && ident.Value != p.aci {
							pniConflict = true
							break
						}
						// A phone+PNI contact without ACI only matches an ACI-bound
						// PNI participant when that participant already owns the phone,
						// unless the phone itself is conflicted across accounts (so the
						// PNI is the disambiguating identifier).
						if p.aci == "" && p.phone != "" && !phoneConflict && rawPNIPID != currentPhonePID {
							pniConflict = true
							break
						}
					}
				}
				if !pniConflict && p.phone != "" {
					for _, member := range identity.Members {
						if member.ParticipantID == rawPNIPID && member.Phone != "" && member.Phone != p.phone {
							pniConflict = true
							break
						}
					}
				}
				// Never combine an independently established PNI owner (for
				// example one owning a conflicted phone) with a distinct ACI
				// contact that already has its own phone or email.
				if !pniConflict && aciPID != 0 && hasPhoneOrEmail(identity, rawPNIPID) && (phoneConflict || hasPhoneOrEmail(aciIdentity, aciPID)) {
					pniConflict = true
				}
				if !pniConflict && (!ambiguousPNI || rawPNIPID == currentPhonePID) {
					pniPID = rawPNIPID
					addPID(pniPID)
				}
			}
		}
	}
	return pids, aciPID, aciTokens, currentPhonePID, phoneTokens, pniPID, phoneConflict, histPhoneConflict, pniConflict, nil
}

// resolveParticipant reconciles Signal contacts using signalandroid's guarded
// identity rules (EnsureParticipantByPhone + signal_aci / signal_pni), merging
// earlier ACI-only, PNI-only, or previous-number participants for the same
// Signal account while keeping recycled numbers and conflicting accounts
// separate.
func resolveParticipant(ctx context.Context, st *store.Store, p peer, selfPhone string, claims map[string]int, conflictedPhones map[string]int64, recordConflict func(phone string, holderPID int64) (bool, error), clearConflictHolder func(holderPID int64, movedToPhone string) error, cache map[string]int64) (int64, bool, error) {
	if p.key == "self" {
		pid, err := st.EnsureParticipantByPhone(ctx, selfPhone, "", signalandroid.SourceType)
		return pid, false, err
	}
	ambiguousPNI := p.pni != "" && claims["pni:"+p.pni] > 1
	ambiguousPhone := p.phone != "" && claims["tel:"+p.phone] > 1
	merged := false
	mergeInto := func(existing, target int64) error {
		if existing == 0 || existing == target {
			return nil
		}
		if err := st.MergeParticipantsContext(ctx, existing, target); err != nil {
			return fmt.Errorf("merge Signal contacts: %w", err)
		}
		merged = true
		for k, pid := range cache {
			if pid == existing {
				cache[k] = target
			}
		}
		return clearConflictHolder(existing, p.phone)
	}
	bindACI := func(target int64, aci string) error {
		if aci == "" {
			return nil
		}
		existing, _, err := st.ParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, aci)
		if err != nil {
			return fmt.Errorf("look up Signal ACI: %w", err)
		}
		if err := mergeInto(existing, target); err != nil {
			return err
		}
		return st.SetParticipantIdentifierContext(ctx, target, signalandroid.ACIIdentifierType, aci)
	}
	bindPNI := func(target int64, pni, aci, phone string) error {
		if pni == "" {
			return nil
		}
		existing, _, err := st.ParticipantByIdentifierContext(ctx, signalandroid.PNIIdentifierType, pni)
		if err != nil {
			return fmt.Errorf("look up Signal PNI: %w", err)
		}
		if existing == target {
			return nil
		}
		if ambiguousPNI {
			// Competing claims to the same PNI in one export must not merge or
			// rebind an unowned archived participant based on message order.
			return nil
		}
		if existing != 0 {
			identity, err := st.GetParticipantIdentityContext(ctx, []int64{existing, target})
			if err != nil {
				return fmt.Errorf("read Signal PNI identity: %w", err)
			}
			targetPhone := phone
			for _, member := range identity.Members {
				if member.ParticipantID == target && targetPhone == "" {
					targetPhone = member.Phone
				}
			}
			targetACIs := map[string]bool{}
			if aci != "" {
				targetACIs[aci] = true
			}
			for _, id := range identity.Identifiers {
				if id.ParticipantID == target && id.Type == signalandroid.ACIIdentifierType {
					targetACIs[id.Value] = true
				}
			}
			for _, id := range identity.Identifiers {
				if id.ParticipantID == existing && id.Type == signalandroid.ACIIdentifierType {
					if len(targetACIs) == 0 || !targetACIs[id.Value] {
						return nil
					}
				}
			}
			for _, member := range identity.Members {
				if member.ParticipantID == existing && member.Phone != "" && targetPhone != "" && member.Phone != targetPhone {
					return nil
				}
			}
			// Never merge two independently established contacts (for example,
			// an email-backed ACI contact and a phone-backed PNI owner on a
			// conflicted number).
			if hasPhoneOrEmail(identity, existing) && hasPhoneOrEmail(identity, target) {
				return nil
			}
			if err := mergeInto(existing, target); err != nil {
				return err
			}
		}
		return st.SetParticipantIdentifierContext(ctx, target, signalandroid.PNIIdentifierType, pni)
	}
	if p.phone != "" {
		if ambiguousPhone {
			// When multiple contacts in the same export claim one phone number,
			// only reuse the phone participant if this contact's Signal ID owns it.
			if p.aci != "" {
				aciPID, _, err := st.ParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci)
				if err != nil {
					return 0, false, err
				}
				phonePID, err := st.ParticipantByPhoneContext(ctx, p.phone)
				if err != nil {
					return 0, false, err
				}
				if phonePID == 0 || phonePID != aciPID {
					if _, err := recordConflict(p.phone, 0); err != nil {
						return 0, false, err
					}
					pid, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci, p.name)
					if err != nil {
						return 0, false, err
					}
					return pid, merged, bindPNI(pid, p.pni, p.aci, "")
				}
				return aciPID, merged, bindPNI(aciPID, p.pni, p.aci, p.phone)
			}
			if p.pni != "" {
				if _, err := recordConflict(p.phone, 0); err != nil {
					return 0, false, err
				}
				pid, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.PNIIdentifierType, p.pni, p.name)
				return pid, merged, err
			}
		}
		existingPhonePID, err := st.ParticipantByPhoneContext(ctx, p.phone)
		if err != nil {
			return 0, false, err
		}
		if p.aci != "" && existingPhonePID != 0 {
			existingACIPID, _, err := st.ParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci)
			if err != nil {
				return 0, false, fmt.Errorf("look up Signal ACI: %w", err)
			}
			if existingACIPID != 0 && existingACIPID != existingPhonePID {
				aciIdentity, err := st.GetParticipantIdentityContext(ctx, []int64{existingACIPID})
				if err != nil {
					return 0, false, err
				}
				if hasPhoneOrEmail(aciIdentity, existingACIPID) {
					if _, err := recordConflict(p.phone, existingPhonePID); err != nil {
						return 0, false, err
					}
					aciPID, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci, p.name)
					if err != nil {
						return 0, false, err
					}
					return aciPID, merged, bindPNI(aciPID, p.pni, p.aci, "")
				}
			}
		}
		pid, err := st.EnsureParticipantByPhone(ctx, p.phone, "", signalandroid.SourceType)
		if err != nil {
			return 0, false, err
		}
		if p.aci != "" || p.pni != "" {
			identity, err := st.GetParticipantIdentityContext(ctx, []int64{pid})
			if err != nil {
				return 0, false, err
			}
			var aciPID int64
			if p.aci != "" {
				for _, ident := range identity.Identifiers {
					if ident.Type == signalandroid.ACIIdentifierType && ident.Value == p.aci {
						aciPID = pid
						break
					}
				}
			}
			if phoneOwnerConflicts(identity, p, claims) || phoneConflictRecorded(conflictedPhones, p.phone, pid, aciPID) {
				if _, err := recordConflict(p.phone, pid); err != nil {
					return 0, false, err
				}
				// Recycled phone belongs to another Signal account; file this
				// contact under its own Signal identifier without touching pid.
				if p.aci != "" {
					aciPID, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci, p.name)
					if err != nil {
						return 0, false, err
					}
					return aciPID, merged, bindPNI(aciPID, p.pni, p.aci, "")
				}
				pniPID, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.PNIIdentifierType, p.pni, p.name)
				return pniPID, merged, err
			}
		}
		if p.name != "" {
			pid, err = st.EnsureParticipantByPhone(ctx, p.phone, p.name, signalandroid.SourceType)
			if err != nil {
				return 0, false, err
			}
		}
		if err := bindACI(pid, p.aci); err != nil {
			return 0, false, err
		}
		return pid, merged, bindPNI(pid, p.pni, p.aci, p.phone)
	}
	if p.aci != "" {
		pid, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.ACIIdentifierType, p.aci, p.name)
		if err != nil {
			return 0, false, err
		}
		return pid, merged, bindPNI(pid, p.pni, p.aci, "")
	}
	pid, err := st.EnsureParticipantByIdentifierContext(ctx, signalandroid.PNIIdentifierType, p.pni, p.name)
	return pid, merged, err
}

func messageKey(conversation, author string, date decimal, ordinal int) string {
	// A JSON array avoids delimiter ambiguity and keeps the key version fixed.
	return textutil.JSONStrings(messageKeyVersion, conversation, author, string(date), strconv.Itoa(ordinal))
}

type slotCounter struct {
	tuples map[[sha256.Size]byte]slotState
	max    int
}

type slotState struct {
	count, next int
	ambiguous   bool
}

func newSlotCounter(maxSlots int) *slotCounter {
	return &slotCounter{tuples: map[[sha256.Size]byte]slotState{}, max: maxSlots}
}

func slotTuple(conversation, author string, date decimal) [sha256.Size]byte {
	return sha256.Sum256([]byte(messageKey(conversation, author, date, 0)))
}

func (c *slotCounter) count(tuple [sha256.Size]byte) error {
	state, ok := c.tuples[tuple]
	if !ok && c.max > 0 && len(c.tuples) >= c.max {
		return fmt.Errorf("%w (%d)", errSlotLimit, c.max)
	}
	state.count++
	c.tuples[tuple] = state
	return nil
}

func (c *slotCounter) reserve(conversation, author string, date decimal) (tuple [sha256.Size]byte, key, next string, ordinal, total int) {
	tuple = slotTuple(conversation, author, date)
	state := c.tuples[tuple]
	ordinal = state.next
	state.next++
	c.tuples[tuple] = state
	return tuple, messageKey(conversation, author, date, ordinal), messageKey(conversation, author, date, ordinal+1), ordinal, state.count
}

func (c *slotCounter) markAmbiguous(tuple [sha256.Size]byte) {
	state := c.tuples[tuple]
	state.ambiguous = true
	c.tuples[tuple] = state
}

func (c *slotCounter) checkAmbiguous(ctx context.Context, st *store.Store, tuple [sha256.Size]byte, id, nextID int64, ordinal, total int, current *standardMessage, requireMatch bool) (bool, error) {
	state := c.tuples[tuple]
	if state.ambiguous {
		return true, nil
	}
	if !requireMatch && total < 2 && ordinal == 0 && nextID == 0 {
		return false, nil
	}
	if id == 0 {
		return false, nil
	}
	saved, err := st.GetMessageRawContext(ctx, id)
	if err != nil {
		return false, err
	}
	var old chatItem
	if err := json.Unmarshal(saved, &old); err != nil {
		return false, err
	}
	if !sameSnapshotContent(old.Standard, current) {
		state.ambiguous = true
		c.tuples[tuple] = state
		return true, nil
	}
	return false, nil
}

// sameSnapshotContent checks that two standardMessage snapshots share the same
// text and compatible attachment / long-text identities. Attachment-only
// messages must match on at least one concrete media identifier so reordered
// same-millisecond media messages cannot swap slots.
func sameSnapshotContent(old, current *standardMessage) bool {
	if old == nil || current == nil {
		return false
	}
	oldText, curText := "", ""
	if old.Text != nil {
		oldText = old.Text.Body
	}
	if current.Text != nil {
		curText = current.Text.Body
	}
	if oldText != curText {
		return false
	}
	if len(old.Attachments) != len(current.Attachments) || (old.LongText == nil) != (current.LongText == nil) {
		return false
	}
	matchedMedia := false
	for i := range old.Attachments {
		ok, matched := sameAttachmentIdentity(old.Attachments[i], current.Attachments[i])
		if !ok {
			return false
		}
		matchedMedia = matchedMedia || matched
	}
	if old.LongText != nil {
		ok, matched := samePointerIdentity(old.LongText, current.LongText)
		if !ok {
			return false
		}
		matchedMedia = matchedMedia || matched
	}
	if oldText == "" && (len(old.Attachments) > 0 || old.LongText != nil) && !matchedMedia {
		return false
	}
	return true
}

func sameAttachmentIdentity(a, b messageAttachment) (ok, matched bool) {
	if len(a.ClientUUID) > 0 && len(b.ClientUUID) > 0 {
		if !bytes.Equal(a.ClientUUID, b.ClientUUID) {
			return false, false
		}
		matched = true
	}
	if (a.Pointer == nil) != (b.Pointer == nil) {
		return false, false
	}
	if a.Pointer != nil {
		pOK, pMatched := samePointerIdentity(a.Pointer, b.Pointer)
		if !pOK {
			return false, false
		}
		matched = matched || pMatched
	}
	return true, matched
}

func samePointerIdentity(a, b *filePointer) (ok, matched bool) {
	if len(a.Locator.Hash) > 0 && len(b.Locator.Hash) > 0 {
		if !bytes.Equal(a.Locator.Hash, b.Locator.Hash) {
			return false, false
		}
		matched = true
	}
	if len(a.Locator.Key) > 0 && len(b.Locator.Key) > 0 {
		if !bytes.Equal(a.Locator.Key, b.Locator.Key) {
			return false, false
		}
		matched = true
	}
	return true, matched
}

func sentTime(d decimal) (time.Time, bool) {
	n, err := strconv.ParseInt(string(d), 10, 64)
	if err != nil || n <= 0 || n > 253402300799999 {
		return time.Time{}, false
	}
	return time.UnixMilli(n).UTC(), true
}

func originalDate(m *chatItem) (decimal, bool) {
	// Revisions must describe this same message, oldest first; nested chains
	// are not native history and cannot define an unambiguous identity.
	date := decimal(m.DateSent)
	top, ok := sentTime(date)
	if !ok {
		return "", false
	}
	var previous time.Time
	for i := range m.Revisions {
		rev := &m.Revisions[i]
		at, ok := sentTime(decimal(rev.DateSent))
		if !ok || rev.ChatID != m.ChatID || rev.AuthorID != m.AuthorID || len(rev.Revisions) > 0 || (!previous.IsZero() && !at.After(previous)) || at.After(top) {
			return "", false
		}
		if i == 0 {
			date = decimal(rev.DateSent)
		}
		previous = at
	}
	return date, true
}
