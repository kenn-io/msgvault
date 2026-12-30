package beeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/beeper/bridge"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/store"
)

const rosterMatchFailed = "failed"

// rosterPhaseMembers is the roster phase that resolves members before matching.
const rosterPhaseMembers = "members"

type rosterWork struct {
	Phase            string `json:"phase,omitempty"`
	Next             int    `json:"next,omitzero"`
	MemberFirst      bool   `json:"member_first,omitzero"`
	Verified         bool   `json:"verified,omitzero"`
	Signature        string `json:"signature"`
	ListingSignature string `json:"listing_signature,omitempty"`
	DetailBacked     bool   `json:"detail_backed,omitzero"`
}

// shortDigest keeps 128 bits of SHA-256, enough to detect a changed input
// while keeping the per-chat sync state small.
func shortDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func rosterSignature(ch *wire.Chat, accountID string) (string, error) {
	type member struct {
		ID, Username, Phone, Email, Name, Native string
		Self, Admin                              bool
	}
	members := make([]jsontext.Value, 0, len(ch.Participants.Items))
	for _, p := range ch.Participants.Items {
		native, _ := bridge.ProviderNativeUserID(p.Raw)
		data, err := json.Marshal(member{p.ID, p.Username, p.PhoneNumber, p.Email, p.FullName, native, p.IsSelf, p.IsAdmin}, json.Deterministic(true))
		if err != nil {
			return "", fmt.Errorf("encode Beeper roster member: %w", err)
		}
		members = append(members, data)
	}
	slices.SortFunc(members, func(a, b jsontext.Value) int { return bytes.Compare(a, b) })
	snapshot := struct {
		Account, ID, ChatAccount, Type, Network string
		Total                                   int
		HasMore                                 bool
		Members                                 []jsontext.Value
	}{accountID, ch.ID, ch.AccountID, ch.Type, ch.Network, ch.Participants.Total, ch.Participants.HasMore, members}
	data, err := json.Marshal(snapshot, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode Beeper roster: %w", err)
	}
	return shortDigest(data), nil
}

func rosterMemberSignature(u *wire.User, ch *wire.Chat, accountID, bridgePrefix string) (string, error) {
	native, _ := bridge.ProviderNativeUserID(u.Raw)
	projection := struct {
		ID, Username, Phone, Email, Name, Native, Network, Account, Bridge string
		Self                                                               bool
	}{u.ID, u.Username, u.PhoneNumber, u.Email, u.FullName, native, ch.Network, accountID, bridgePrefix, u.IsSelf}
	data, err := json.Marshal(projection, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode Beeper roster member: %w", err)
	}
	return shortDigest(data), nil
}

func rosterProvider(chatID string) string {
	return fmt.Sprintf("beeper-roster:%x", sha256.Sum256([]byte(chatID)))
}

// matchRosterMembers records failures separately from the resumable scan.
func (imp *Importer) matchRosterMembers(ctx context.Context, sourceID, convID int64, provider string, detail *wire.Chat, items []wire.Participant, opts ImportOptions, bridgePrefix string, work *rosterWork, sum *ImportSummary) error {
	receipts, err := imp.store.BeeperRosterReceiptsContext(ctx, sourceID, provider)
	if err != nil {
		return err
	}
	for i := work.Next; i < len(items); i++ {
		p := &items[i]
		key := imp.res.identifierForUser(p.ID)
		receipt, ok := receipts[key]
		if !ok || (receipt.Status == "resolved" && !opts.Full) || (work.Phase == "matching_retry" && receipt.Status != rosterMatchFailed) {
			work.Next = i + 1
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.stopRequested() {
			return errBeeperBudgetExpired
		}
		owners, err := imp.store.BeeperRosterOwnersContext(ctx, []string{key})
		if err != nil {
			return err
		}
		before := sum.Errors
		imp.captureObservations(ctx, owners[key], &p.User, detail, sourceID, convID, opts.AccountID, bridgePrefix, sum)
		if err := ctx.Err(); err != nil {
			return err
		}
		status := "resolved"
		if sum.Errors != before {
			status = rosterMatchFailed
		} else if !work.Verified {
			status = "pending"
		}
		if receipt.Status != status {
			receipt.Status = status
			if err := imp.store.UpsertSourceImportItem(ctx, receipt); err != nil {
				return err
			}
			receipts[key] = receipt
		}
		work.Next = i + 1
	}
	if !work.Verified {
		work.Phase = rosterPhaseMembers
		work.Next = 0
		return nil
	}
	for i := range items {
		if receipts[imp.res.identifierForUser(items[i].ID)].Status == rosterMatchFailed {
			work.Phase = "matching_retry"
			work.Next = 0
			return nil
		}
	}
	work.Phase = "done"
	return nil
}

// replaceRosterMembership repairs changed owners before removing stale members.
func (imp *Importer) replaceRosterMembership(ctx context.Context, sourceID, convID int64, provider string, keys []string, items []wire.Participant, opts ImportOptions) (map[string]int64, error) {
	owners, err := imp.store.BeeperRosterOwnersContext(ctx, keys)
	if err != nil {
		return nil, err
	}
	existing, err := imp.store.ConversationParticipantsContext(ctx, convID)
	if err != nil {
		return nil, err
	}
	present := make(map[int64]bool, len(existing))
	for _, member := range existing {
		present[member.ParticipantID] = true
	}
	for i, key := range keys {
		id := owners[key]
		if id != 0 && present[id] {
			continue
		}
		if opts.stopRequested() {
			return nil, errBeeperBudgetExpired
		}
		if id == 0 {
			id, err = imp.res.resolveUserForPolicy(ctx, &items[i].User, convID, true)
			if err != nil {
				return nil, err
			}
			if id == 0 {
				continue
			}
		}
		role := "member"
		if items[i].IsAdmin {
			role = "admin"
		}
		id, err = imp.store.ApplyBeeperRosterMemberContext(ctx, sourceID, convID, key, role, provider, "")
		if err != nil {
			return nil, err
		}
		owners[key] = id
		present[id] = true
	}
	desired := make(map[int64]bool, len(owners))
	for _, id := range owners {
		desired[id] = true
	}
	for _, member := range existing {
		if desired[member.ParticipantID] {
			continue
		}
		if opts.stopRequested() {
			return nil, errBeeperBudgetExpired
		}
		if err := imp.store.RemoveBeeperRosterMemberContext(ctx, convID, member.ParticipantID); err != nil {
			return nil, err
		}
	}
	if err := imp.cleanRosterReceipts(ctx, sourceID, provider, keys, opts); err != nil {
		return nil, err
	}
	return owners, nil
}

func (imp *Importer) cleanRosterReceipts(ctx context.Context, sourceID int64, provider string, active []string, opts ImportOptions) error {
	receipts, err := imp.store.BeeperRosterReceiptsContext(ctx, sourceID, provider)
	if err != nil {
		return err
	}
	for _, key := range active {
		delete(receipts, key)
	}
	keys := make([]string, 0, len(receipts))
	for key := range receipts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for len(keys) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.stopRequested() {
			return errBeeperBudgetExpired
		}
		n := min(16, len(keys))
		if err := imp.store.DeleteBeeperRosterReceiptsContext(ctx, sourceID, provider, keys[:n]); err != nil {
			return err
		}
		keys = keys[n:]
	}
	return nil
}

func (imp *Importer) resolveRosterMembers(ctx context.Context, sourceID, convID int64, provider string, detail *wire.Chat, items []wire.Participant, keys []string, opts ImportOptions, bridgePrefix string, full bool) error {
	receipts, err := imp.store.BeeperRosterReceiptsContext(ctx, sourceID, provider)
	if err != nil {
		return err
	}
	owners, err := imp.store.BeeperRosterOwnersContext(ctx, keys)
	if err != nil {
		return err
	}
	for i := range items {
		p := &items[i]
		key := keys[i]
		role := "member"
		if p.IsAdmin {
			role = "admin"
		}
		checksum, err := rosterMemberInputs(p, detail, opts.AccountID, bridgePrefix, !full)
		if err != nil {
			return err
		}
		if receipt, ok := receipts[key]; !opts.Full && ok && owners[key] != 0 && receipt.Checksum == store.BeeperRosterReceiptChecksum(checksum, owners[key]) {
			imp.res.rememberRosterOwner(p.ID, owners[key])
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if opts.stopRequested() {
			return errBeeperBudgetExpired
		}
		imp.res.forgetUser(p.ID)
		pid, err := imp.res.resolveUserForPolicy(ctx, &p.User, convID, true)
		if err != nil {
			return err
		}
		if pid != 0 {
			if _, err := imp.store.ApplyBeeperRosterMemberContext(ctx, sourceID, convID, key, role, provider, checksum); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyRosterMembers rereads a complete roster after its member writes. A
// yield requested during the last write stops before the request, so the next
// visit skips the committed members and verifies.
func (imp *Importer) verifyRosterMembers(ctx context.Context, chatID string, complete bool, opts ImportOptions) (*wire.Chat, error) {
	if !complete {
		return nil, errors.New("beeper roster is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.stopRequested() {
		return nil, errBeeperBudgetExpired
	}
	requestCtx, cancel := opts.requestContext(ctx)
	defer cancel()
	verified, err := imp.client.GetChat(requestCtx, chatID)
	return verified, opts.budgetError(ctx, err)
}

func (imp *Importer) rosterKeys(items []wire.Participant) []string {
	keys := make([]string, len(items))
	for i := range items {
		keys[i] = imp.res.identifierForUser(items[i].ID)
	}
	return keys
}

func (imp *Importer) publishRosterEvidence(ctx context.Context, convID int64, evidence store.MessagingRouteEvidence, items []wire.Participant, keys []string, owners map[string]int64, membership chatMembership) error {
	evidence.MembershipComplete = membership.known && len(owners) == membership.count
	for i, key := range keys {
		if id := owners[key]; id != 0 {
			evidence.ParticipantIDs = append(evidence.ParticipantIDs, id)
			if items[i].IsSelf {
				evidence.SelfParticipantIDs = append(evidence.SelfParticipantIDs, id)
			}
		}
	}
	return imp.store.SetConversationMessagingRouteEvidence(ctx, convID, evidence)
}

func (imp *Importer) refreshRosterProof(ctx context.Context, sourceID, convID int64, provider string, detail *wire.Chat, items []wire.Participant, keys []string, accountID string, evidence store.MessagingRouteEvidence, membership chatMembership, work *rosterWork) (bool, error) {
	owners, err := imp.store.BeeperRosterOwnersContext(ctx, keys)
	if err != nil {
		return false, err
	}
	receipts, err := imp.store.BeeperRosterReceiptsContext(ctx, sourceID, provider)
	if err != nil {
		return false, err
	}
	bridgePrefix := ""
	if !detail.Participants.HasMore {
		bridgePrefix = bridge.ParticipantPrefix(detail.Participants.Items)
	}
	full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
	if err != nil {
		return false, err
	}
	for i, key := range keys {
		inputs, err := rosterMemberInputs(&items[i], detail, accountID, bridgePrefix, !full)
		if err != nil {
			return false, err
		}
		if owners[key] == 0 || receipts[key].Checksum != store.BeeperRosterReceiptChecksum(inputs, owners[key]) {
			return false, nil
		}
	}
	members, err := imp.store.ConversationParticipantsContext(ctx, convID)
	if err != nil {
		return false, err
	}
	desired := make(map[int64]bool, len(owners))
	for _, id := range owners {
		desired[id] = true
	}
	if len(members) != len(desired) {
		return false, nil
	}
	for _, member := range members {
		if !desired[member.ParticipantID] {
			return false, nil
		}
	}
	// Failed receipts behind an active cursor have already had their turn.
	// Pending receipts can belong to an owner changed after that cursor was saved.
	for i, key := range keys {
		status := receipts[key].Status
		if work.Phase == "done" && (status == "pending" || status == rosterMatchFailed) {
			work.Phase, work.Next = "matching", i
			break
		}
		if status == "pending" && (work.Phase == "matching" || work.Phase == "matching_retry") {
			work.Phase = "matching"
			work.Next = min(work.Next, i)
		}
	}
	return true, imp.publishRosterEvidence(ctx, convID, evidence, items, keys, owners, membership)
}

// rosterInputsRevision changes when member resolution starts recording
// something that saved receipts do not attest, so every room resolves its
// members once more. Revision 1 links each member's contact observations to
// the room that supports them; receipts saved before it have no such links.
const rosterInputsRevision = ":r2"

// rosterMemberInputs names what one member's resolution consumed. A cold room
// resolves members without their phone or email, so its receipts differ from
// a Full room's, and a tier change resolves each member again.
func rosterMemberInputs(p *wire.Participant, detail *wire.Chat, accountID, bridgePrefix string, cold bool) (string, error) {
	role := "member"
	if p.IsAdmin {
		role = "admin"
	}
	prefix := ""
	if strings.HasPrefix(p.PhoneNumber, "+") || strings.Contains(p.Email, "@") {
		prefix = store.BeeperRosterRichPrefix
	}
	signature, err := rosterMemberSignature(&p.User, detail, accountID, bridgePrefix)
	if err != nil {
		return "", err
	}
	inputs := prefix + signature + ":" + role
	if cold {
		inputs += ":cold"
	}
	return inputs + rosterInputsRevision, nil
}
