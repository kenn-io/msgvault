package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/personfacts"
)

// DeliveryScopeSource identifies an account rule in an admission decision.
const DeliveryScopeSource = "source"

func (q DeliveryPolicyQuery) acceptsPolicy(policy DeliveryPolicy) bool {
	return policy == DeliveryDraftOnly || policy == DeliverySendAllowed || (q.SourceID > 0 && policy == DeliveryOff)
}

func (q DeliveryPolicyQuery) scope() string {
	if q.SourceID != 0 {
		return "source:" + strconv.FormatInt(q.SourceID, 10)
	}
	return "domain:" + q.Domain
}

func (q DeliveryPolicyQuery) validateScope() error {
	if q.PersonUID != "" || q.Endpoint != "" || q.SourceID < 0 || (q.SourceID > 0 && q.Domain != "") {
		return ErrDeliveryPolicyInvalid
	}
	if q.Domain != "" {
		host, err := personfacts.NormalizeExactDomain(q.Domain)
		if err != nil || host != q.Domain {
			return ErrDeliveryPolicyInvalid
		}
	}
	return nil
}

// BlocksPublicDelivery reports whether the owner restricted replies and guest notifications.
func (state *DeliveryPolicyState) BlocksPublicDelivery() bool {
	return state.StoredPolicy != nil && *state.StoredPolicy != DeliverySendAllowed
}

var ErrAccountSendingBlocked = errors.New("account sending is off or draft_only; set send_allowed or remove the account rule")

// GmailSendingBlockedContext checks the owner's account veto even when a delegated
// calendar writer can't list the mail source. Return only the decision.
func (s *Store) GmailSendingBlockedContext(ctx context.Context, email string) (bool, error) {
	var off bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM sources s
		JOIN delivery_source_policies p ON p.source_id = s.id
		LEFT JOIN source_settings ss ON ss.source_id = s.id
		WHERE s.source_type = 'gmail' AND LOWER(s.identifier) = LOWER(?)
		AND ss.merged_into_source_id IS NULL AND p.policy <> ?
	)`, email, DeliverySendAllowed).Scan(&off)
	return off, err
}

func deliveryScopePolicyTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery) (DeliveryPolicy, error) {
	var policy DeliveryPolicy
	var err error
	if q.SourceID != 0 {
		err = tx.QueryRowContext(ctx, `SELECT policy FROM delivery_source_policies WHERE source_id=?`, q.SourceID).Scan(&policy)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT policy FROM delivery_domain_policies WHERE domain=?`, q.Domain).Scan(&policy)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !q.acceptsPolicy(policy) {
		return "", errors.New("invalid stored delivery scope policy")
	}
	return policy, nil
}

func (state *DeliveryPolicyState) inheritScope(scope *DeliveryPolicyState) {
	if scope != nil && scope.StoredPolicy != nil {
		state.Domain, state.EffectivePolicy = scope.Domain, scope.EffectivePolicy
		state.InheritanceSource, state.Reason = scope.InheritanceSource, scope.Reason
	}
}

// inheritPolicyTx applies the account fallback first, then replaces it
// only for email recipients with an explicit rule on the exact host.
func (cache *deliveryHolderCache) inheritPolicyTx(ctx context.Context, tx *loggedTx, state *DeliveryPolicyState) error {
	state.inheritScope(cache.source)
	if state.Endpoint == "" {
		return nil
	}
	domain, err := personfacts.NormalizeExactDomain(mime.ExtractDomain(state.Endpoint))
	if err != nil {
		return nil //nolint:nilerr // A valid mailbox need not have a DNS host.
	}
	rule := cache.domains[domain]
	if rule == nil {
		rule, err = deliveryScopeTx(ctx, tx, DeliveryPolicyQuery{Domain: domain})
		if err != nil {
			return err
		}
		cache.domains[domain] = rule
	}
	state.inheritScope(rule)
	return nil
}

// An inherited allow must not bypass a saved address or restriction under
// another IDNA spelling. Compare keys only, preserving explicit policy bindings.
func (cache *deliveryHolderCache) hasAliasTx(ctx context.Context, tx *loggedTx, state *DeliveryPolicyState) (bool, error) {
	local, host, _ := strings.CutLast(state.Endpoint, "@")
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		return true, nil
	}
	isAlias := func(mailbox string) bool {
		other, domain, ok := strings.CutLast(mailbox, "@")
		if !ok || other != local || domain == host {
			return false
		}
		ascii, err := personfacts.NormalizeExactDomain(domain)
		return err == nil && ascii == strings.TrimSuffix(host, ".")
	}
	// deliveryEmailPointsTx already loaded every non-ASCII email spelling.
	for mailbox, holders := range cache.spelled[host] {
		if isAlias(mailbox) && slices.ContainsFunc(holders, func(h deliveryHolder) bool { return h.plain && h.declared }) {
			return true, nil
		}
	}
	// A policy can outlive its saved contact point.
	mailboxes, err := queryProfileRowsTx(ctx, tx, `SELECT mailbox FROM delivery_policies
		WHERE person_id=? AND LENGTH(mailbox) <> OCTET_LENGTH(mailbox)`, func(row scanner) (*string, error) {
		var mailbox string
		return &mailbox, row.Scan(&mailbox)
	}, state.PersonID)
	return slices.ContainsFunc(mailboxes, isAlias), err
}

// Scope revisions live in the retained audit log so clears and source ID
// reuse cannot make an old expected_revision valid again.
func deliveryScopeStateTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery) (*DeliveryPolicyState, error) {
	state, err := deliveryScopeTx(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),1) FROM delivery_policy_audit WHERE person_uid='' AND scope=?`, q.scope()).Scan(&state.Revision); err != nil {
		return nil, err
	}
	return state, nil
}

func deliveryScopeTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery) (*DeliveryPolicyState, error) {
	state := &DeliveryPolicyState{SourceID: q.SourceID, Domain: q.Domain}
	var retired bool
	if q.SourceID != 0 {
		settings, err := sourceSettingsWith(ctx, tx, q.SourceID)
		if err != nil {
			return nil, err
		}
		retired = settings.MergedIntoSourceID != 0
	}
	policy, err := deliveryScopePolicyTx(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	state.setScopePolicy(policy)
	if retired {
		state.InheritanceSource, state.EffectivePolicy, state.Reason = DeliveryScopeSource, DeliveryDraftOnly, "source_retired"
	}
	return state, nil
}

func (state *DeliveryPolicyState) setScopePolicy(policy DeliveryPolicy) {
	if policy == "" {
		state.StoredPolicy = nil
		state.EffectivePolicy, state.InheritanceSource, state.Reason = DeliveryDraftOnly, "system_default", "draft_required"
		return
	}
	state.StoredPolicy = &policy
	state.InheritanceSource = "domain"
	if state.SourceID != 0 {
		state.InheritanceSource = DeliveryScopeSource
	}
	switch policy {
	case DeliverySendAllowed:
		state.EffectivePolicy, state.Reason = policy, "explicit_"+state.InheritanceSource+"_default"
	case DeliveryOff:
		state.EffectivePolicy, state.Reason = DeliveryDraftOnly, "source_off"
	case DeliveryDraftOnly:
		state.EffectivePolicy, state.Reason = DeliveryDraftOnly, "draft_required"
	}
}

func writeDeliveryScopeTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery, w DeliveryPolicyWrite, reset bool) (*DeliveryPolicyReceipt, error) {
	before, err := deliveryScopeStateTx(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	if before.Reason == "source_retired" {
		return nil, deliveryInvalid("source_retired")
	}
	if before.Revision != w.ExpectedRevision {
		return nil, ErrDeliveryPolicyRevisionConflict
	}
	if (reset && before.StoredPolicy == nil) || (before.StoredPolicy != nil && *before.StoredPolicy == w.Policy) {
		return &DeliveryPolicyReceipt{Before: *before, After: *before}, nil
	}
	switch {
	case q.SourceID != 0 && reset:
		_, err = tx.ExecContext(ctx, `DELETE FROM delivery_source_policies WHERE source_id=?`, q.SourceID)
	case q.SourceID != 0:
		_, err = tx.ExecContext(ctx, `INSERT INTO delivery_source_policies(source_id,policy) VALUES (?,?) ON CONFLICT(source_id) DO UPDATE SET policy=excluded.policy`, q.SourceID, w.Policy)
	case reset:
		_, err = tx.ExecContext(ctx, `DELETE FROM delivery_domain_policies WHERE domain=?`, q.Domain)
	default:
		_, err = tx.ExecContext(ctx, `INSERT INTO delivery_domain_policies(domain,policy) VALUES (?,?) ON CONFLICT(domain) DO UPDATE SET policy=excluded.policy`, q.Domain, w.Policy)
	}
	if err != nil {
		return nil, err
	}
	after := *before
	after.Revision++
	after.setScopePolicy(w.Policy)
	return deliveryReceiptTx(ctx, tx, w, q.scope(), before, &after, sql.NullInt64{})
}

// Record removal even without a rule. SQLite can reuse the highest source ID.
func endSourceDeliveryPolicyTx(ctx context.Context, tx *loggedTx, sourceID int64) error {
	q := DeliveryPolicyQuery{SourceID: sourceID}
	state, err := deliveryScopeStateTx(ctx, tx, q)
	if err != nil {
		return err
	}
	return insertDeliveryAuditTx(ctx, tx, deliveryAuditRow{Scope: q.scope(), Revision: state.Revision + 1, Before: state.StoredPolicy, Actor: "system", Reason: "source_removed", At: time.Now().UTC()})
}
