package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/personfacts"
)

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
	return policy, err
}

// inheritPolicyTx applies the account fallback first, then replaces it
// only for email recipients with an explicit rule on the exact host.
func (cache *deliveryHolderCache) inheritPolicyTx(ctx context.Context, tx *loggedTx, state *DeliveryPolicyState) error {
	if cache.source != nil && cache.source.StoredPolicy != nil {
		state.EffectivePolicy, state.InheritanceSource = cache.source.EffectivePolicy, "source"
	}
	if state.Endpoint == "" {
		return nil
	}
	domain, err := personfacts.NormalizeExactDomain(mime.ExtractDomain(state.Endpoint))
	if err != nil {
		return nil //nolint:nilerr // A valid mailbox need not have a DNS host.
	}
	policy, ok := cache.domains[domain]
	if !ok {
		policy, err = deliveryScopePolicyTx(ctx, tx, DeliveryPolicyQuery{Domain: domain})
		if err != nil {
			return err
		}
		cache.domains[domain] = policy
	}
	if policy != "" {
		state.Domain, state.EffectivePolicy, state.InheritanceSource = domain, policy, "domain"
	}
	return nil
}

// Scope revisions live in the retained audit log so clears and source ID
// reuse cannot make an old expected_revision valid again.
func deliveryScopeStateTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery) (*DeliveryPolicyState, error) {
	state := &DeliveryPolicyState{SourceID: q.SourceID, Domain: q.Domain}
	var retired bool
	if q.SourceID != 0 {
		settings, err := sourceSettingsWith(ctx, tx, q.SourceID)
		if err != nil {
			return nil, err
		}
		retired = settings.MergedIntoSourceID != 0
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),1) FROM delivery_policy_audit WHERE person_uid='' AND scope=?`, q.scope()).Scan(&state.Revision); err != nil {
		return nil, err
	}
	policy, err := deliveryScopePolicyTx(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	state.setScopePolicy(policy)
	if retired {
		state.InheritanceSource, state.EffectivePolicy, state.Reason = "source", DeliveryDraftOnly, "source_retired"
	}
	return state, nil
}

func (state *DeliveryPolicyState) setScopePolicy(policy DeliveryPolicy) {
	state.StoredPolicy = nil
	state.EffectivePolicy, state.InheritanceSource, state.Reason = DeliveryDraftOnly, "system_default", "draft_required"
	if policy != "" {
		state.StoredPolicy = &policy
		state.InheritanceSource = "domain"
		if state.SourceID != 0 {
			state.InheritanceSource = "source"
		}
		if policy == DeliverySendAllowed {
			state.EffectivePolicy, state.Reason = policy, "explicit_"+state.InheritanceSource+"_default"
		} else if policy == DeliveryOff {
			state.Reason = "source_off"
		}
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
