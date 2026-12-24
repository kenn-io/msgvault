package messages

import (
	"context"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

// AccountSelection is a resolved account argument: a physical source, a
// virtual account of one source, or an address matched on every source.
type AccountSelection struct {
	SourceID  *int64
	Scope     *search.AccountScope
	sourceIDs []int64
}

var errAccountSelectionConflict = errors.New(
	"the account argument and the query's account: or received: operator select different addresses")

// ResolveAccount reads the account argument. A physical source identifier
// keeps its old meaning; a virtual account key from get_stats selects one
// identity or the unattributed rows of its source; the exact address of a
// confirmed identity selects mail attributed to it on every source. Any other
// value is "account not found", so a typo never silently matches nothing.
func (h *Handlers) ResolveAccount(ctx context.Context, account string) (AccountSelection, error) {
	if account == "" {
		return AccountSelection{}, nil
	}
	if _, scopes, err := virtualAccountScopes(account); err != nil {
		return AccountSelection{}, err
	} else if len(scopes) > 0 {
		sourceID := *scopes[0].SourceID
		accounts, err := h.Engine.ListAccounts(ctx)
		if err != nil {
			return AccountSelection{}, contract.NewInternalError("list accounts", err)
		}
		if !slices.ContainsFunc(accounts, func(a query.AccountInfo) bool { return a.ID == sourceID }) {
			return AccountSelection{}, &expectedHandlerError{message: "account not found: " + account}
		}
		return AccountSelection{SourceID: &sourceID, Scope: &scopes[0]}, nil
	}
	sourceID, err := h.getAccountID(ctx, account)
	if err == nil {
		return AccountSelection{SourceID: sourceID}, nil
	}
	if !isAccountNotFound(err) {
		return AccountSelection{}, err
	}
	address, parseErr := search.ParseAccountAddress(account)
	if parseErr != nil {
		return AccountSelection{}, err
	}
	known, knownErr := h.isConfirmedIdentity(ctx, address)
	if knownErr != nil {
		return AccountSelection{}, contract.NewInternalError("list virtual accounts", knownErr)
	}
	if !known {
		return AccountSelection{}, err
	}
	return AccountSelection{Scope: &search.AccountScope{Addresses: []string{address}}}, nil
}

// isConfirmedIdentity reports whether any source lists address as a confirmed
// identity in the virtual account catalog.
func (h *Handlers) isConfirmedIdentity(ctx context.Context, address string) (bool, error) {
	lister, ok := h.Engine.(query.VirtualAccountLister)
	if !ok {
		return false, nil
	}
	catalog, err := lister.ListVirtualAccounts(ctx)
	if err != nil {
		return false, err
	}
	for _, children := range catalog {
		if slices.ContainsFunc(children, func(v store.VirtualAccount) bool {
			return !v.Unattributed && v.AccountAddress == address
		}) {
			return true, nil
		}
	}
	return false, nil
}

// scopes returns the selection as filter scopes.
func (a AccountSelection) scopes() []search.AccountScope {
	if a.Scope == nil {
		return nil
	}
	return search.CloneAccountScopes([]search.AccountScope{*a.Scope})
}

// ApplyToFilter narrows a message filter to the selection.
func (a AccountSelection) ApplyToFilter(filter *query.MessageFilter) {
	filter.SourceID = a.SourceID
	filter.SourceIDs = a.sourceIDs
	filter.AccountScopes = append(filter.AccountScopes, a.scopes()...)
}

// ApplyToQuery narrows a parsed query. An address selection becomes the
// account: operator; the unattributed bucket, which no operator can express,
// rides the query's structured scopes.
func (a AccountSelection) ApplyToQuery(q *search.Query) error {
	if a.sourceIDs != nil {
		q.AccountIDs = slices.Clone(a.sourceIDs)
	} else if a.SourceID != nil {
		q.AccountIDs = []int64{*a.SourceID}
	}
	if a.Scope == nil {
		return nil
	}
	if a.Scope.Unattributed {
		// Unattributed mail has no address for an operator to match.
		if len(q.AccountAddrs) > 0 || len(q.ReceivedAddrs) > 0 {
			return errAccountSelectionConflict
		}
		q.AccountScopes = append(q.AccountScopes, a.scopes()...)
		return nil
	}
	if len(q.ReceivedAddrs) > 0 {
		// received: values are alternatives; keep those the selection allows.
		received, _ := search.IntersectValues(q.ReceivedAddrs, a.Scope.Addresses)
		if len(received) == 0 {
			return errAccountSelectionConflict
		}
		q.ReceivedAddrs = received
	}
	if len(q.AccountAddrs) == 0 {
		q.AccountAddrs = slices.Clone(a.Scope.Addresses)
		return nil
	}
	// account: values are alternatives, so the selection must intersect them.
	kept, _ := search.IntersectValues(q.AccountAddrs, a.Scope.Addresses)
	if len(kept) == 0 {
		return errAccountSelectionConflict
	}
	q.AccountAddrs = kept
	return nil
}

// resolveForwardedAccount resolves the account argument for requests the
// daemon answers: a value naming a source by identifier or display name goes
// to the daemon unchanged, which resolves names, account families and
// ambiguity itself; anything else becomes a scope. A name MCP cannot place
// also goes through unchanged, but an unknown virtual account key is still
// rejected here.
func (h *Handlers) resolveForwardedAccount(ctx context.Context, account string) (string, []search.AccountScope, error) {
	if account == "" || h.Engine == nil {
		return virtualAccountScopes(account)
	}
	accounts, err := h.Engine.ListAccounts(ctx)
	if err != nil {
		return "", nil, contract.NewInternalError("list accounts", err)
	}
	if slices.ContainsFunc(accounts, func(a query.AccountInfo) bool {
		return strings.EqualFold(a.Identifier, account) || (a.DisplayName != "" && strings.EqualFold(a.DisplayName, account))
	}) {
		return account, nil, nil
	}
	selection, err := h.ResolveAccount(ctx, account)
	if err != nil {
		if _, scopes, _ := virtualAccountScopes(account); len(scopes) == 0 && isAccountNotFound(err) {
			return account, nil, nil
		}
		return "", nil, err
	}
	if selection.Scope == nil {
		return account, nil, nil
	}
	return "", selection.scopes(), nil
}

// virtualAccountScopes turns a virtual account key into a scope for paths
// that hand the account to the daemon, which resolves physical sources
// itself. Any other account value is returned unchanged.
func virtualAccountScopes(account string) (string, []search.AccountScope, error) {
	if !store.IsVirtualAccountKey(account) {
		return account, nil, nil
	}
	sourceID, address, unattributed, err := store.ParseVirtualAccountKey(account)
	if err != nil {
		return "", nil, &expectedHandlerError{message: err.Error()}
	}
	scope := search.AccountScope{SourceID: &sourceID, Unattributed: unattributed}
	if !unattributed {
		if address, err = search.ParseAccountAddress(address); err != nil {
			return "", nil, &expectedHandlerError{message: "invalid virtual account key: " + account}
		}
		scope.Addresses = []string{address}
	}
	return "", []search.AccountScope{scope}, nil
}

// isAccountNotFound reports whether err is the "account not found" answer
// resolveAccount gives for a value it cannot place.
func isAccountNotFound(err error) bool {
	expected, ok := errors.AsType[*expectedHandlerError](err)
	return ok && strings.HasPrefix(expected.message, "account not found")
}
