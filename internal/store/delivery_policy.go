package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/mime"
)

// DeliveryPolicy gates explicit outbound sending independently of drafting,
// provider credentials and confirmation.
type DeliveryPolicy string

const (
	DeliveryOff         DeliveryPolicy = "off"
	DeliveryDraftOnly   DeliveryPolicy = "draft_only"
	DeliverySendAllowed DeliveryPolicy = "send_allowed"

	// DeliveryPersonAllRoutes acknowledges approving a person-wide default.
	DeliveryPersonAllRoutes = "person_all_routes"
)

var (
	ErrDeliveryPolicyInvalid          = errors.New("invalid delivery policy request")
	ErrDeliveryPolicyRevisionConflict = errors.New("delivery policy revision conflict")
	ErrDeliveryPersonUnknown          = errors.New("unknown or retired canonical person UID")
)

// DeliveryPolicyQuery identifies one person (optionally a saved address),
// source account or exact email domain.
type DeliveryPolicyQuery struct {
	SourceID  int64  `json:"source_id,omitempty,omitzero"`
	Domain    string `json:"domain,omitempty"`
	PersonUID string `json:"person_uid,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
}

// DeliveryPolicyState describes the stored and effective delivery policy.
type DeliveryPolicyState struct {
	SourceID          int64           `json:"source_id,omitempty,omitzero"`
	Domain            string          `json:"domain,omitempty"`
	PersonUID         string          `json:"person_uid,omitempty"`
	PersonID          int64           `json:"-"`
	Revision          int64           `json:"revision"`
	StoredPolicy      *DeliveryPolicy `json:"stored_policy,omitempty"`
	EffectivePolicy   DeliveryPolicy  `json:"effective_policy"`
	InheritanceSource string          `json:"inheritance_source"`
	Reason            string          `json:"reason"`
	Endpoint          string          `json:"endpoint,omitempty"`

	points          []int64
	approvedThrough sql.NullInt64
}

// DeliveryPolicyWrite sets or clears a delivery policy with optimistic locking.
type DeliveryPolicyWrite struct {
	SourceID             int64          `json:"source_id,omitempty,omitzero"`
	Domain               string         `json:"domain,omitempty"`
	PersonUID            string         `json:"person_uid,omitempty"`
	Endpoint             string         `json:"endpoint,omitempty"`
	ExpectedRevision     int64          `json:"expected_revision"`
	Policy               DeliveryPolicy `json:"policy,omitempty"`
	Clear                bool           `json:"clear,omitempty"`
	ScopeAcknowledgement string         `json:"scope_acknowledgement,omitempty"`
	Actor                string         `json:"-"`
	Reason               string         `json:"reason"`
}

// DeliveryPolicyAudit records a persisted policy mutation.
type DeliveryPolicyAudit struct {
	Actor          string          `json:"actor"`
	Reason         string          `json:"reason"`
	CreatedAt      time.Time       `json:"created_at"`
	Scope          string          `json:"scope"`
	BeforePolicy   *DeliveryPolicy `json:"before_policy,omitempty"`
	AfterPolicy    *DeliveryPolicy `json:"after_policy,omitempty"`
	ContactPointID *int64          `json:"contact_point_id,omitempty"`
}

// DeliveryPolicyReceipt returns before/after policy state; Audit is nil on no-op writes.
type DeliveryPolicyReceipt struct {
	Before DeliveryPolicyState  `json:"before"`
	After  DeliveryPolicyState  `json:"after"`
	Audit  *DeliveryPolicyAudit `json:"audit,omitempty"`
}

// DeliveryAdmissionError explains why a send attempt was blocked or left uncertain.
type DeliveryAdmissionError struct {
	Code              string                `json:"code"`
	Reason            string                `json:"reason"`
	ProviderAttempted bool                  `json:"provider_attempted"`
	Policies          []DeliveryPolicyState `json:"policies"`
	cause             error
}

func (e *DeliveryAdmissionError) Error() string { return e.Code + ": " + e.Reason }
func (e *DeliveryAdmissionError) Unwrap() error { return e.cause }

// DeliveryReceipt is returned by ExecuteDeliveryContext. Blocked sends return
// Content untouched so callers can preserve the draft.
type DeliveryReceipt struct {
	Policies          []DeliveryPolicyState
	Code              string
	Content           []byte
	ProviderAttempted bool
}

type deliveryInvalidError struct{ reason string }

func (e *deliveryInvalidError) Error() string {
	return e.reason + ": " + ErrDeliveryPolicyInvalid.Error()
}
func (e *deliveryInvalidError) Unwrap() error { return ErrDeliveryPolicyInvalid }

func deliveryInvalid(reason string) error { return &deliveryInvalidError{reason: reason} }

func deliveryStringValid(v string) bool {
	return v != "" && len(v) <= 1024 && strings.TrimSpace(v) == v && !strings.ContainsFunc(v, unicode.IsControl)
}

func parseDeliveryMailbox(s string) (string, bool) {
	address, ok := parseMailboxAddress(s)
	return strings.ToLower(address), ok
}

func deliveryMailbox(endpoint string) string {
	if !deliveryStringValid(endpoint) {
		return ""
	}
	key, err := NormalizeServiceValue(nil, ContactAddressEmail, endpoint)
	if err != nil {
		return ""
	}
	if parsed, ok := parseDeliveryMailbox(key); !ok || parsed != key {
		return ""
	}
	return key
}

// Validate rejects a malformed target with ErrDeliveryPolicyInvalid, so callers
// can refuse it before prompting for confirmation.
func (q DeliveryPolicyQuery) Validate() error {
	_, err := resolveDeliveryQuery(q)
	return err
}

func resolveDeliveryQuery(q DeliveryPolicyQuery) (DeliveryPolicyQuery, error) {
	if q.SourceID != 0 || q.Domain != "" {
		return q, q.validateScope()
	}
	if !deliveryStringValid(q.PersonUID) {
		return q, ErrDeliveryPolicyInvalid
	}
	if q.Endpoint != "" {
		if q.Endpoint = deliveryMailbox(q.Endpoint); q.Endpoint == "" {
			return q, ErrDeliveryPolicyInvalid
		}
	}
	return q, nil
}

// DeliveryErrorCode maps store delivery policy and admission errors to stable wire codes.
func DeliveryErrorCode(err error) string {
	if admission, ok := errors.AsType[*DeliveryAdmissionError](err); ok {
		return admission.Code
	}
	switch {
	case errors.Is(err, ErrDeliveryPolicyRevisionConflict):
		return "revision_conflict"
	case errors.Is(err, ErrSourceNotFound):
		return "unknown_source"
	case errors.Is(err, ErrDeliveryPersonUnknown):
		return "unknown_person"
	case errors.Is(err, ErrDeliveryPolicyInvalid):
		if cause, ok := errors.AsType[*deliveryInvalidError](err); ok {
			return cause.reason
		}
		return "invalid_policy"
	default:
		return "delivery_policy_unavailable"
	}
}

// GetDeliveryPolicyContext reads stored and effective delivery policy state.
func (s *Store) GetDeliveryPolicyContext(ctx context.Context, q DeliveryPolicyQuery) (*DeliveryPolicyState, error) {
	q, err := resolveDeliveryQuery(q)
	if err != nil {
		return nil, err
	}
	var state *DeliveryPolicyState
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		if q.PersonUID == "" {
			state, err = deliveryScopeStateTx(ctx, tx, q)
		} else {
			state, _, err = s.deliveryStateTx(ctx, tx, q, false, false, nil)
		}
		return err
	})
	return state, err
}

// SetDeliveryPolicyContext sets an explicit delivery policy.
func (s *Store) SetDeliveryPolicyContext(ctx context.Context, w DeliveryPolicyWrite) (*DeliveryPolicyReceipt, error) {
	return s.writeDeliveryPolicy(ctx, w, false)
}

// ClearDeliveryPolicyContext clears an explicit policy back to inheritance/default.
func (s *Store) ClearDeliveryPolicyContext(ctx context.Context, w DeliveryPolicyWrite) (*DeliveryPolicyReceipt, error) {
	return s.writeDeliveryPolicy(ctx, w, true)
}

// WithDeliveryAdmissionContext checks every exact recipient in one fresh read
// snapshot, then invokes attempt once with no lock held. Denial never calls attempt.
func (s *Store) WithDeliveryAdmissionContext(ctx context.Context, sourceID int64, recipients []DeliveryPolicyQuery, attempt func(context.Context) error) ([]DeliveryPolicyState, error) {
	if len(recipients) == 0 {
		return nil, deliveryBlocked(ctx, "exact_recipients_required", ErrDeliveryPolicyInvalid, nil)
	}
	return s.admitDelivery(ctx, sourceID, attempt, func(tx *loggedTx, cache *deliveryHolderCache) ([]DeliveryPolicyState, *DeliveryAdmissionError, error) {
		states := make([]DeliveryPolicyState, 0, len(recipients))
		var denied *DeliveryAdmissionError
		for _, recipient := range recipients {
			q, err := resolveDeliveryQuery(recipient)
			var state *DeliveryPolicyState
			if err == nil && q.Endpoint != "" {
				state, _, err = s.deliveryStateTx(ctx, tx, q, false, false, cache)
				if err != nil && !errors.Is(err, ErrDeliveryPersonUnknown) && !errors.Is(err, ErrDeliveryPolicyInvalid) {
					return nil, nil, err
				}
			} else {
				// Malformed recipients are still subject to the account veto.
				state = cache.sourceVeto(recipient)
			}
			if state == nil {
				state = &DeliveryPolicyState{PersonUID: recipient.PersonUID, Endpoint: recipient.Endpoint, EffectivePolicy: DeliveryDraftOnly, Reason: "unresolved_recipient"}
			}
			states = append(states, *state)
			if state.EffectivePolicy != DeliverySendAllowed && denied == nil {
				denied = deliveryBlocked(ctx, state.Reason, err, nil)
			}
		}
		return states, denied, nil
	})
}

// deliveryBlocked builds a draft_required denial, or admission_cancelled when
// ctx has ended.
func deliveryBlocked(ctx context.Context, reason string, cause error, states []DeliveryPolicyState) *DeliveryAdmissionError {
	code := "draft_required"
	if err := ctx.Err(); err != nil {
		code, reason, cause = "admission_cancelled", "admission_cancelled", err
	}
	return &DeliveryAdmissionError{Code: code, Reason: reason, Policies: states, cause: cause}
}

// admitDelivery runs check in one fresh read snapshot and invokes attempt
// once, with no lock held, only when check admits every recipient.
func (s *Store) admitDelivery(ctx context.Context, sourceID int64, attempt func(context.Context) error, check func(*loggedTx, *deliveryHolderCache) ([]DeliveryPolicyState, *DeliveryAdmissionError, error)) ([]DeliveryPolicyState, error) {
	if attempt == nil {
		return nil, deliveryBlocked(ctx, "exact_recipients_required", ErrDeliveryPolicyInvalid, nil)
	}
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.db.DB {
		return nil, deliveryBlocked(ctx, "admission_snapshot_inherited", ErrDeliveryPolicyInvalid, nil)
	}
	var states []DeliveryPolicyState
	var denied *DeliveryAdmissionError
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var source *DeliveryPolicyState
		err := ErrSourceNotFound
		if sourceID > 0 {
			source, err = deliveryScopeTx(ctx, tx, DeliveryPolicyQuery{SourceID: sourceID})
		}
		if errors.Is(err, ErrSourceNotFound) {
			source = &DeliveryPolicyState{SourceID: sourceID, Reason: "unknown_source", EffectivePolicy: DeliveryDraftOnly}
		} else if err != nil {
			return err
		}
		cache := newDeliveryHolderCache()
		cache.source = source
		states, denied, err = check(tx, cache)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			return nil, &DeliveryAdmissionError{Code: "admission_unavailable", Reason: "admission_unavailable", cause: err}
		}
		return nil, deliveryBlocked(ctx, "admission_cancelled", err, nil)
	}
	if denied != nil {
		denied.Policies = states
		return states, denied
	}
	if err = ctx.Err(); err != nil {
		return states, deliveryBlocked(ctx, "admission_cancelled", err, states)
	}
	if err = attempt(ctx); err != nil {
		return states, &DeliveryAdmissionError{Code: "delivery_uncertain", Reason: "provider_attempt_failed", ProviderAttempted: true, Policies: states, cause: err}
	}
	return states, nil
}

// ExecuteDeliveryContext runs admission across all recipients before invoking send.
func (s *Store) ExecuteDeliveryContext(ctx context.Context, sourceID int64, recipients []DeliveryPolicyQuery, content []byte, send func(context.Context) error) (*DeliveryReceipt, error) {
	receipt := &DeliveryReceipt{Content: append([]byte(nil), content...)}
	var err error
	receipt.Policies, err = s.WithDeliveryAdmissionContext(ctx, sourceID, recipients, send)
	if err != nil {
		receipt.Code = DeliveryErrorCode(err)
		if admission, ok := errors.AsType[*DeliveryAdmissionError](err); ok {
			receipt.ProviderAttempted = admission.ProviderAttempted
		}
		return receipt, err
	}
	receipt.Code, receipt.ProviderAttempted = "sent", true
	return receipt, nil
}

// deliveryActiveEmailSQL and deliverySpelledSQL must match the partial index
// idx_person_contact_points_email_spelling in both schemas.
const (
	deliveryActiveEmailSQL = `address_kind='email' AND active_until IS NULL AND superseded_at IS NULL`
	deliverySpelledSQL     = `(normalized_value LIKE '% %' OR normalized_value LIKE '%	%' OR normalized_value LIKE '%<%' OR normalized_value LIKE '%>%' OR normalized_value LIKE '%"%' OR normalized_value LIKE '%(%' OR normalized_value LIKE '%)%' OR normalized_value LIKE '%:%' OR normalized_value LIKE '%;%' OR normalized_value LIKE '%,%' OR normalized_value <> LOWER(normalized_value) OR LENGTH(normalized_value) <> OCTET_LENGTH(normalized_value))`
)

type deliveryHolder struct {
	id, owner int64
	plain     bool
	declared  bool
}

type deliveryHolderCache struct {
	source  *DeliveryPolicyState
	domains map[string]*DeliveryPolicyState
	plain   map[string][]deliveryHolder
	spelled map[string]map[string][]deliveryHolder
}

func newDeliveryHolderCache() *deliveryHolderCache {
	return &deliveryHolderCache{
		domains: map[string]*DeliveryPolicyState{},
		plain:   map[string][]deliveryHolder{},
		spelled: map[string]map[string][]deliveryHolder{},
	}
}

func (cache *deliveryHolderCache) sourceVeto(q DeliveryPolicyQuery) *DeliveryPolicyState {
	if source := cache.source; source != nil {
		switch source.Reason {
		case "source_off", "source_retired", "unknown_source":
			return &DeliveryPolicyState{
				SourceID: source.SourceID, PersonUID: q.PersonUID, Endpoint: q.Endpoint,
				EffectivePolicy: DeliveryDraftOnly, InheritanceSource: DeliveryScopeSource, Reason: source.Reason,
			}
		}
	}
	return nil
}

func (s *Store) deliveryStateTx(ctx context.Context, tx *loggedTx, q DeliveryPolicyQuery, lock, approving bool, cache *deliveryHolderCache) (*DeliveryPolicyState, string, error) {
	if cache == nil {
		cache = newDeliveryHolderCache()
	}
	if veto := cache.sourceVeto(q); veto != nil {
		return veto, "", nil
	}
	state := &DeliveryPolicyState{
		PersonUID: q.PersonUID, Endpoint: q.Endpoint,
		EffectivePolicy: DeliveryDraftOnly, InheritanceSource: "system_default", Reason: "draft_required",
	}
	query := `SELECT id, revision + delivery_revision FROM persons WHERE vcard_uid=?`
	if lock {
		query += s.dialect.SelectForUpdate()
	}
	err := tx.QueryRowContext(ctx, query, q.PersonUID).Scan(&state.PersonID, &state.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrDeliveryPersonUnknown
	}
	if err != nil {
		return nil, "", err
	}
	var override, stored DeliveryPolicy
	var hasOverride, hasDefault bool
	var boundPoint sql.NullInt64
	rows, err := tx.QueryContext(ctx, `SELECT mailbox, policy, contact_point_id, approved_through_contact_point_id
		FROM delivery_policies WHERE person_id=? AND mailbox IN ('', ?)`, state.PersonID, q.Endpoint)
	if err != nil {
		return nil, "", err
	}
	for rows.Next() {
		var key string
		var policy DeliveryPolicy
		var point, approvedThrough sql.NullInt64
		if err := rows.Scan(&key, &policy, &point, &approvedThrough); err != nil {
			_ = rows.Close()
			return nil, "", err
		}
		if key == "" {
			stored, hasDefault = policy, true
			state.approvedThrough = approvedThrough
		} else {
			override, hasOverride, boundPoint = policy, true, point
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, "", err
	}
	switch {
	case q.Endpoint == "" && hasDefault:
		state.StoredPolicy, state.EffectivePolicy, state.InheritanceSource = new(stored), stored, "person_default"
	case hasOverride:
		state.StoredPolicy, state.EffectivePolicy, state.InheritanceSource = new(override), override, "contact_method"
	case q.Endpoint != "" && hasDefault:
		state.EffectivePolicy, state.InheritanceSource = stored, "person_default"
	}
	// Only absent rules inherit. A stale approval must fail its binding
	// check below, even if a broader rule would allow the address.
	if !hasOverride && !hasDefault {
		if err := cache.inheritPolicyTx(ctx, tx, state); err != nil {
			return nil, "", err
		}
	} else if state.EffectivePolicy == DeliverySendAllowed {
		if hasOverride {
			state.Reason = "explicit_approval"
		} else {
			state.Reason = "explicit_person_default"
		}
	}
	if q.Endpoint == "" {
		return state, "", nil
	}
	if !approving && state.EffectivePolicy == DeliveryDraftOnly {
		return state, "", nil
	}
	own, holders, err := s.deliveryEmailPointsTx(ctx, tx, state.PersonID, q.Endpoint, cache)
	if err != nil {
		return nil, "", err
	}
	state.points = own
	unavailable := ""
	switch {
	case len(own) == 0:
		unavailable = "detached_endpoint"
	case holders > 1:
		unavailable = "ambiguous_endpoint"
	}
	bindingChanged := hasOverride && override == DeliverySendAllowed && unavailable == "" &&
		(!boundPoint.Valid || !slices.Contains(own, boundPoint.Int64))
	covered := false
	if state.EffectivePolicy == DeliverySendAllowed && state.InheritanceSource == "person_default" && unavailable == "" {
		covered, err = s.deliveryApprovalCoversPointsTx(ctx, tx, q.PersonUID, state.approvedThrough, own)
		if err != nil {
			return nil, "", err
		}
	}
	if state.EffectivePolicy == DeliverySendAllowed {
		switch {
		case unavailable != "":
			state.EffectivePolicy, state.Reason = DeliveryDraftOnly, unavailable
		case !hasOverride && !hasDefault && internationalDeliveryDomain(mime.ExtractDomain(state.Endpoint)):
			state.SourceID, state.Domain = 0, ""
			state.EffectivePolicy, state.InheritanceSource, state.Reason = DeliveryDraftOnly, "system_default", "draft_required"
		case bindingChanged:
			state.EffectivePolicy, state.Reason = DeliveryDraftOnly, "binding_changed"
		case state.InheritanceSource == "person_default" && !covered:
			state.EffectivePolicy, state.Reason = DeliveryDraftOnly, "approval_predates_address"
		}
	}
	return state, unavailable, nil
}

func (s *Store) deliveryApprovalCoversPointsQuery() string {
	return `SELECT EXISTS (SELECT 1 FROM person_contact_points,
		(SELECT created_at FROM delivery_policy_audit WHERE person_uid=? AND scope=? ORDER BY revision DESC LIMIT 1) approval
		WHERE id=? AND (active_from IS NULL OR ` + s.deliveryActiveFromComparison("approval.created_at") + `))`
}

func (s *Store) deliveryApprovalCoversPointsTx(ctx context.Context, tx *loggedTx, personUID string, approvedThrough sql.NullInt64, pointIDs []int64) (bool, error) {
	if !approvedThrough.Valid {
		return false, nil
	}
	for _, pointID := range pointIDs {
		if pointID > approvedThrough.Int64 {
			continue
		}
		var covered bool
		err := tx.QueryRowContext(ctx, s.deliveryApprovalCoversPointsQuery(),
			personUID, DeliveryPersonAllRoutes, pointID).Scan(&covered)
		if err != nil || covered {
			return covered, err
		}
	}
	return false, nil
}

func (s *Store) deliveryActiveFromComparison(at string) string {
	if s.IsPostgreSQL() {
		return "active_from <= " + at
	}
	return "julianday(active_from) <= julianday(" + at + ")"
}

func (s *Store) deliveryEmailPointsTx(ctx context.Context, tx *loggedTx, personID int64, mailbox string, cache *deliveryHolderCache) ([]int64, int, error) {
	domain := mailbox[strings.LastIndex(mailbox, "@")+1:]
	plain, ok := cache.plain[mailbox]
	if !ok {
		var err error
		if plain, err = s.deliveryPlainHoldersTx(ctx, tx, mailbox); err != nil {
			return nil, 0, err
		}
		cache.plain[mailbox] = plain
	}
	byMailbox, ok := cache.spelled[domain]
	if !ok {
		var err error
		if byMailbox, err = s.deliverySpelledHoldersTx(ctx, tx, domain); err != nil {
			return nil, 0, err
		}
		cache.spelled[domain] = byMailbox
	}
	var own []int64
	people := map[int64]bool{}
	seen := map[int64]bool{}
	for _, h := range slices.Concat(plain, byMailbox[mailbox]) {
		if seen[h.id] {
			continue
		}
		seen[h.id] = true
		people[h.owner] = true
		if h.plain && h.owner == personID && h.declared {
			own = append(own, h.id)
		}
	}
	slices.Sort(own)
	return own, len(people), nil
}

func (s *Store) deliveryPlainHoldersTx(ctx context.Context, tx *loggedTx, mailbox string) ([]deliveryHolder, error) {
	holders, err := s.deliveryHoldersTx(ctx, tx, `SELECT id, person_id, source, normalized_value, service_id IS NULL AND scope_kind IS NULL AND scope_value IS NULL
		FROM person_contact_points
		WHERE `+deliveryActiveEmailSQL+` AND (active_from IS NULL OR `+s.deliveryActiveFromComparison("?")+`) AND normalized_value=?
		ORDER BY id`, time.Now().UTC(), mailbox)
	return holders[mailbox], err
}

func (s *Store) deliverySpelledHoldersTx(ctx context.Context, tx *loggedTx, domain string) (map[string][]deliveryHolder, error) {
	escaped := strings.NewReplacer(`!`, `!!`, `%`, `!%`, `_`, `!_`).Replace(domain)
	from := "person_contact_points"
	if !s.IsPostgreSQL() {
		from += " INDEXED BY idx_person_contact_points_email_spelling"
	}
	return s.deliveryHoldersTx(ctx, tx, `SELECT id, person_id, source, normalized_value, service_id IS NULL AND scope_kind IS NULL AND scope_value IS NULL
		FROM `+from+`
		WHERE `+deliveryActiveEmailSQL+` AND `+deliverySpelledSQL+` AND (active_from IS NULL OR `+s.deliveryActiveFromComparison("?")+`)
		AND (LOWER(normalized_value) LIKE ? ESCAPE '!' OR LENGTH(normalized_value) <> OCTET_LENGTH(normalized_value))
		ORDER BY id`, time.Now().UTC(), "%"+escaped+"%")
}

func (s *Store) deliveryHoldersTx(ctx context.Context, tx *loggedTx, query string, args ...any) (map[string][]deliveryHolder, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byMailbox := map[string][]deliveryHolder{}
	for rows.Next() {
		var h deliveryHolder
		var source Provenance
		var value string
		if err := rows.Scan(&h.id, &h.owner, &source, &value, &h.declared); err != nil {
			return nil, err
		}
		mailbox, ok := parseDeliveryMailbox(value)
		if !ok {
			continue
		}
		h.plain, h.declared = value == mailbox, h.declared && source.IsDeclared()
		byMailbox[mailbox] = append(byMailbox[mailbox], h)
	}
	return byMailbox, rows.Err()
}

// HasOneDeliveryTarget counts explicit selectors before decoding drops zero values.
func HasOneDeliveryTarget[T any](fields map[string]T) bool {
	count := 0
	for _, key := range []string{"person_uid", "source_id", "domain"} {
		if _, present := fields[key]; present {
			count++
		}
	}
	return count == 1
}

// Validate checks the selector before asking the owner to confirm a write.
func (w DeliveryPolicyWrite) Validate() error { return w.target().Validate() }

func (w DeliveryPolicyWrite) target() DeliveryPolicyQuery {
	return DeliveryPolicyQuery{PersonUID: w.PersonUID, Endpoint: w.Endpoint, SourceID: w.SourceID, Domain: w.Domain}
}

func (w DeliveryPolicyWrite) validatePolicy(q DeliveryPolicyQuery, reset bool) error {
	if (q.PersonUID == "" && w.ScopeAcknowledgement != "") ||
		(!reset && !q.acceptsPolicy(w.Policy)) ||
		(reset && w.Policy != "") ||
		w.ExpectedRevision < 1 || !deliveryStringValid(w.Actor) || !deliveryStringValid(w.Reason) {
		return ErrDeliveryPolicyInvalid
	}
	if q.PersonUID != "" && !reset && w.Policy == DeliverySendAllowed && w.Endpoint == "" && w.ScopeAcknowledgement != DeliveryPersonAllRoutes {
		return deliveryInvalid("scope_acknowledgement_missing")
	}
	if w.Policy == DeliverySendAllowed && internationalDeliveryDomain(q.Domain) {
		return fmt.Errorf("%w: approve each address separately for international domains", ErrDeliveryPolicyInvalid)
	}
	return nil
}

func (s *Store) writeDeliveryPolicy(ctx context.Context, w DeliveryPolicyWrite, reset bool) (*DeliveryPolicyReceipt, error) {
	q, err := resolveDeliveryQuery(w.target())
	if err != nil {
		return nil, err
	}
	if err := w.validatePolicy(q, reset); err != nil {
		return nil, err
	}
	var receipt *DeliveryPolicyReceipt
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if q.PersonUID == "" {
			receipt, err = writeDeliveryScopeTx(ctx, tx, q, w, reset)
			return err
		}
		holders := newDeliveryHolderCache()
		before, unavailable, err := s.deliveryStateTx(ctx, tx, q, true, !reset && w.Policy == DeliverySendAllowed, holders)
		if err != nil {
			return err
		}
		if before.Revision != w.ExpectedRevision {
			return ErrDeliveryPolicyRevisionConflict
		}
		if !reset && w.Policy == DeliverySendAllowed && unavailable != "" {
			return deliveryInvalid(unavailable)
		}
		if !reset && w.Policy == DeliveryDraftOnly && q.Endpoint != "" && before.StoredPolicy == nil {
			plain, ok := holders.plain[q.Endpoint]
			if !ok {
				plain, err = s.deliveryPlainHoldersTx(ctx, tx, q.Endpoint)
				if err != nil {
					return err
				}
				holders.plain[q.Endpoint] = plain
			}
			if !slices.ContainsFunc(plain, func(h deliveryHolder) bool { return h.owner == before.PersonID }) {
				return deliveryInvalid("detached_endpoint")
			}
		}
		var approvedThrough sql.NullInt64
		uncovered := false
		if !reset && w.Policy == DeliverySendAllowed && q.Endpoint == "" {
			points, err := s.deliveryHoldersTx(ctx, tx, `SELECT id, person_id, source, normalized_value, service_id IS NULL AND scope_kind IS NULL AND scope_value IS NULL
				FROM person_contact_points
				WHERE person_id=? AND `+deliveryActiveEmailSQL+` AND (active_from IS NULL OR `+s.deliveryActiveFromComparison("?")+`)`, before.PersonID, time.Now().UTC())
			if err != nil {
				return err
			}
			for _, hs := range points {
				var own []int64
				for _, h := range hs {
					if h.plain && h.declared {
						approvedThrough.Int64 = max(approvedThrough.Int64, h.id)
						own = append(own, h.id)
					}
				}
				if len(own) != 0 && !uncovered {
					covered, err := s.deliveryApprovalCoversPointsTx(ctx, tx, q.PersonUID, before.approvedThrough, own)
					if err != nil {
						return err
					}
					uncovered = !covered
				}
			}
			approvedThrough.Valid = true
			if !uncovered && before.StoredPolicy != nil {
				uncovered, err = s.hasUncoveredDeliveryChatsTx(ctx, tx, before.PersonID)
				if err != nil {
					return err
				}
			}
		}
		unchanged := before.StoredPolicy == nil
		if !reset {
			unchanged = before.StoredPolicy != nil && *before.StoredPolicy == w.Policy && before.Reason != "binding_changed" && !uncovered
		}
		if unchanged {
			receipt = &DeliveryPolicyReceipt{Before: *before, After: *before}
			return nil
		}
		receipt, err = s.applyDeliveryPolicyTx(ctx, tx, w, reset, before, approvedThrough, holders)
		return err
	})
	return receipt, err
}

func (s *Store) applyDeliveryPolicyTx(ctx context.Context, tx *loggedTx, w DeliveryPolicyWrite, reset bool, before *DeliveryPolicyState, approvedThrough sql.NullInt64, holders *deliveryHolderCache) (*DeliveryPolicyReceipt, error) {
	scope, mailbox := DeliveryPersonAllRoutes, before.Endpoint
	if mailbox != "" {
		scope = mailbox
	}
	var point sql.NullInt64
	var err error
	if reset {
		_, err = tx.ExecContext(ctx, `DELETE FROM delivery_policies WHERE person_id=? AND mailbox=?`, before.PersonID, mailbox)
	} else {
		if w.Policy == DeliverySendAllowed && mailbox != "" {
			point = sql.NullInt64{Int64: before.points[0], Valid: true}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO delivery_policies(person_id,mailbox,policy,contact_point_id,approved_through_contact_point_id) VALUES (?,?,?,?,?)
			ON CONFLICT(person_id,mailbox) DO UPDATE SET policy=excluded.policy, contact_point_id=excluded.contact_point_id, approved_through_contact_point_id=excluded.approved_through_contact_point_id`,
			before.PersonID, mailbox, w.Policy, point, approvedThrough)
	}
	if err != nil {
		return nil, err
	}
	if mailbox == "" {
		if err = s.replaceDeliveryApprovedChatsTx(ctx, tx, before.PersonID, !reset && w.Policy == DeliverySendAllowed); err != nil {
			return nil, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE persons SET delivery_revision = delivery_revision + 1 WHERE id=?`, before.PersonID); err != nil {
		return nil, err
	}
	after, _, err := s.deliveryStateTx(ctx, tx, DeliveryPolicyQuery{PersonUID: w.PersonUID, Endpoint: mailbox}, false, false, holders)
	if err != nil {
		return nil, err
	}
	return deliveryReceiptTx(ctx, tx, w, scope, before, after, point)
}

func deliveryReceiptTx(ctx context.Context, tx *loggedTx, w DeliveryPolicyWrite, scope string, before, after *DeliveryPolicyState, point sql.NullInt64) (*DeliveryPolicyReceipt, error) {
	now := time.Now().UTC()
	if err := insertDeliveryAuditTx(ctx, tx, deliveryAuditRow{
		PersonUID: w.PersonUID, Revision: after.Revision, Scope: scope, Before: before.StoredPolicy,
		After: after.StoredPolicy, Actor: w.Actor, Reason: w.Reason, At: now, Point: point,
	}); err != nil {
		return nil, err
	}
	return &DeliveryPolicyReceipt{Before: *before, After: *after, Audit: &DeliveryPolicyAudit{
		Actor: w.Actor, Reason: w.Reason, CreatedAt: now, Scope: scope,
		BeforePolicy: before.StoredPolicy, AfterPolicy: after.StoredPolicy, ContactPointID: nullInt64Ptr(point),
	}}, nil
}

type deliveryAuditRow struct {
	PersonUID, Scope, Actor, Reason string
	Revision                        int64
	Before, After                   *DeliveryPolicy
	At                              time.Time
	Point                           sql.NullInt64
}

func insertDeliveryAuditTx(ctx context.Context, tx *loggedTx, r deliveryAuditRow) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO delivery_policy_audit(person_uid,revision,scope,before_policy,after_policy,actor,reason,created_at,contact_point_id) VALUES (?,?,?,?,?,?,?,?,?)`,
		r.PersonUID, r.Revision, r.Scope, r.Before, r.After, r.Actor, r.Reason, r.At, r.Point)
	return err
}

// deliveryDraftOnlyMailboxesTx lists a person's explicit draft_only scopes; the
// empty mailbox is the person-wide restriction.
func deliveryDraftOnlyMailboxesTx(ctx context.Context, tx *loggedTx, personID int64) ([]string, error) {
	return queryProfileRowsTx(ctx, tx, `SELECT mailbox FROM delivery_policies WHERE person_id=? AND policy='draft_only' ORDER BY mailbox`, func(row scanner) (*string, error) {
		var mailbox string
		return &mailbox, row.Scan(&mailbox)
	}, personID)
}

func (s *Store) endAbsorbedDeliveryPoliciesTx(ctx context.Context, tx *loggedTx, absorbed *Person, actor string) ([]string, error) {
	restricted, err := deliveryDraftOnlyMailboxesTx(ctx, tx, absorbed.ID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(restricted))
	for _, mailbox := range restricted {
		seen[mailbox] = struct{}{}
	}
	// Keep the empty mailbox for the survivor's person-wide restriction.
	if _, wideDraftOnly := seen[""]; wideDraftOnly {
		// Materialize an explicit person-wide draft_only restriction onto each
		// active saved email address of the absorbed person so merging cannot
		// reactivate a survivor's earlier approval for an overlapping address.
		points, err := s.deliveryHoldersTx(ctx, tx, `SELECT id, person_id, source, normalized_value, service_id IS NULL AND scope_kind IS NULL AND scope_value IS NULL
			FROM person_contact_points
			WHERE person_id=? AND `+deliveryActiveEmailSQL, absorbed.ID)
		if err != nil {
			return nil, err
		}
		for _, mailbox := range slices.Sorted(maps.Keys(points)) {
			if _, ok := seen[mailbox]; !ok {
				seen[mailbox] = struct{}{}
				restricted = append(restricted, mailbox)
			}
		}
	}
	if err := s.endDeliveryPoliciesTx(ctx, tx, absorbed, absorbed.Revision+1, actor, "person_merged", false); err != nil {
		return nil, err
	}
	return restricted, nil
}

func (s *Store) mergeSurvivorDeliveryPoliciesTx(ctx context.Context, tx *loggedTx, survivor *Person, actor string, restrictedMailboxes []string) error {
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id=?`, survivor.ID).Scan(&revision); err != nil {
		return err
	}
	if err := s.endDeliveryPoliciesTx(ctx, tx, survivor, revision, actor, "person_merged", true); err != nil {
		return err
	}
	return s.restrictDeliveryMailboxesTx(ctx, tx, survivor.VCardUID, actor, "person_merged", restrictedMailboxes)
}

// splitDeliveryRestrictionsTx carries the source person's draft_only scopes
// (person-wide and per-address, never an allow) to the person a split creates,
// because a split cannot tell which side a restriction protected.
func (s *Store) splitDeliveryRestrictionsTx(ctx context.Context, tx *loggedTx, sourceID int64, newUID, actor string) error {
	if err := s.pruneDeliveryApprovedChatsTx(ctx, tx, sourceID); err != nil {
		return err
	}
	mailboxes, err := deliveryDraftOnlyMailboxesTx(ctx, tx, sourceID)
	if err != nil {
		return err
	}
	return s.restrictDeliveryMailboxesTx(ctx, tx, newUID, actor, "person_split", mailboxes)
}

// restrictDeliveryMailboxesTx stores an audited draft_only policy for each
// mailbox ("" is person-wide) that is not already draft_only.
func (s *Store) restrictDeliveryMailboxesTx(ctx context.Context, tx *loggedTx, personUID, actor, reason string, mailboxes []string) error {
	for _, mailbox := range mailboxes {
		before, _, err := s.deliveryStateTx(ctx, tx, DeliveryPolicyQuery{PersonUID: personUID, Endpoint: mailbox}, false, false, nil)
		if err != nil {
			return err
		}
		if before.StoredPolicy != nil && *before.StoredPolicy == DeliveryDraftOnly {
			continue
		}
		if _, err := s.applyDeliveryPolicyTx(ctx, tx, DeliveryPolicyWrite{
			PersonUID: personUID, Policy: DeliveryDraftOnly, Actor: actor, Reason: reason,
		}, false, before, sql.NullInt64{}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) endDeliveryPoliciesTx(ctx context.Context, tx *loggedTx, owner *Person, revision int64, actor, reason string, wideSendOnly bool) error {
	scopeFilter := ""
	if wideSendOnly {
		scopeFilter = " AND policy='send_allowed' AND mailbox=''"
	}
	var delivery int64
	if err := tx.QueryRowContext(ctx, `SELECT delivery_revision FROM persons WHERE id=?`, owner.ID).Scan(&delivery); err != nil {
		return err
	}
	revision += delivery
	rows, err := tx.QueryContext(ctx, `SELECT mailbox, policy FROM delivery_policies WHERE person_id=?`+scopeFilter+` ORDER BY mailbox`, owner.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var ended []deliveryAuditRow
	for rows.Next() {
		var mailbox string
		var policy DeliveryPolicy
		if err := rows.Scan(&mailbox, &policy); err != nil {
			_ = rows.Close()
			return err
		}
		scope := mailbox
		if mailbox == "" {
			scope = DeliveryPersonAllRoutes
		}
		ended = append(ended, deliveryAuditRow{
			PersonUID: owner.VCardUID, Revision: revision, Scope: scope, Before: &policy,
			Actor: actor, Reason: reason, At: now,
		})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range ended {
		if err := insertDeliveryAuditTx(ctx, tx, row); err != nil {
			return err
		}
	}
	if len(ended) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM delivery_policies WHERE person_id=?`+scopeFilter, owner.ID); err != nil {
			return err
		}
		if slices.ContainsFunc(ended, func(row deliveryAuditRow) bool { return row.Scope == DeliveryPersonAllRoutes }) {
			if err := s.replaceDeliveryApprovedChatsTx(ctx, tx, owner.ID, false); err != nil {
				return err
			}
		}
	}
	return nil
}
