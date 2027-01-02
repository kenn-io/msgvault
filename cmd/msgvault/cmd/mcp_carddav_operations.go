package cmd

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// operationContextUnavailable refuses a write whose approval context could not be read.
const operationContextUnavailable = "operation_context_unavailable"

type daemonMCPCardDAV struct {
	*daemonclient.Client

	selector bool
}

func newDaemonMCPCardDAV(client *daemonclient.Client, caps *apiprotocol.MCPCapabilities) *daemonMCPCardDAV {
	b := &daemonMCPCardDAV{Client: client}
	b.selector = hasRoute(caps, "syncCardDAV", http.MethodPost, "/api/v1/carddav/sync") &&
		mcpRequestPropertiesPresent(caps, "syncCardDAV", "connection") &&
		hasRoute(caps, "getCardDAVStatus", http.MethodGet, "/api/v1/carddav/status", "connection")
	return b
}

func (b *daemonMCPCardDAV) SupportsCardDAVSelector() bool { return b.selector }

func cardDAVMCPCapabilities(has mcpRouteCheck, caps *apiprotocol.MCPCapabilities) []string {
	var names []string
	for _, r := range []struct {
		name, id, method, path string
		query                  []string
		props                  []string
	}{
		{"list_carddav_connections", "listCardDAVConnections", "GET", "/api/v1/carddav/connections", nil, nil},
		{"list_carddav_books", "listCardDAVBooks", "GET", "/api/v1/carddav/books", []string{"connection"}, nil},
		{"list_carddav_runs", "listCardDAVRuns", "GET", "/api/v1/carddav/runs", []string{"connection", "limit", "before_id"}, nil},
		{"list_carddav_conflicts", "listCardDAVConflicts", "GET", "/api/v1/carddav/conflicts", nil, nil},
		{"get_carddav_conflict", "getCardDAVConflict", "GET", "/api/v1/carddav/conflicts/{id}", nil, nil},
		{"update_carddav_book_roles", "updateCardDAVBookRoles", "PATCH", "/api/v1/carddav/books/{id}", nil, []string{"write_target", "subscribed", "lookup_source", "expected"}},
		{"resolve_carddav_conflict", "resolveCardDAVConflict", "POST", "/api/v1/carddav/conflicts/{id}/resolve", nil, []string{"choice", "expected_review_revision", "discard_unsaved_details"}},
		{"unpublish_carddav_person", "unpublishCardDAVPerson", "DELETE", "/api/v1/carddav/publications/{person_id}", []string{"expected_address_book_id", "discard_unsaved_details", "expected_card_etag"}, nil},
	} {
		if has(r.id, r.method, r.path, r.query...) && mcpRequestPropertiesPresent(caps, r.id, r.props...) {
			names = append(names, r.name)
		}
	}
	// Every write disclosure resolves the book to its owning connection.
	if !slices.Contains(names, "list_carddav_books") {
		names = slices.DeleteFunc(names, func(n string) bool {
			return n == "update_carddav_book_roles" || n == "resolve_carddav_conflict" || n == "unpublish_carddav_person"
		})
	}
	if !slices.Contains(names, "get_carddav_conflict") {
		names = slices.DeleteFunc(names, func(n string) bool { return n == "resolve_carddav_conflict" })
	}
	if !has("getCardDAVPublication", http.MethodGet, "/api/v1/carddav/publications/{person_id}") {
		names = slices.DeleteFunc(names, func(n string) bool { return n == "unpublish_carddav_person" })
	}
	return names
}

type cardDAVArguments struct {
	Connection   *string `json:"connection,omitempty"`
	Limit        *int64  `json:"limit,omitempty"`
	BeforeID     *int64  `json:"before_id,omitempty"`
	BookID       int64   `json:"book_id,omitempty"`
	ConflictID   int64   `json:"conflict_id,omitempty"`
	PersonID     int64   `json:"person_id,omitempty"`
	WriteTarget  bool    `json:"write_target,omitempty"`
	Subscribed   bool    `json:"subscribed,omitempty"`
	LookupSource bool    `json:"lookup_source,omitempty"`
	Choice       string  `json:"choice,omitempty"`
	// Expected is set by the disclosure from the books it showed, never by
	// the assistant, so the daemon refuses a change to a different state.
	Expected               *generated.CardDAVBookRolesExpectation `json:"expected,omitempty"`
	ExpectedReviewRevision *int64                                 `json:"expected_review_revision,omitempty"`
	ExpectedAddressBookID  *int64                                 `json:"expected_address_book_id,omitempty"`
	ExpectedCardETag       *string                                `json:"expected_card_etag,omitempty"`
	DiscardUnsavedDetails  *bool                                  `json:"discard_unsaved_details,omitempty"`
}

func cardDAVRoleRefusal(code string) bool {
	switch code {
	case "conflict", "server_busy", "carddav_unavailable", "carddav_paused_for_upgrade", "carddav_roles_changed":
		return true
	}
	return false
}

// Native recovery and post-prepare stages can return these codes after a
// remote or local mutation has already occurred; an unpublication can settle
// an earlier pending create before it finds the publication changed or an
// unresolved conflict, and a post-write confirmation read can fail
// authorization after the remote write. The code is kept so the owner can act
// on it, such as resolving an existing conflict, previewing and approving
// publication again, reauthorizing, or reducing an oversized Outlook contact.
func cardDAVUncertainRefusals(extra ...string) []string {
	codes := []string{
		"not_found",
		"carddav_conflict_stale",
		"carddav_conflict_pending",
		"carddav_publication_changed",
		"carddav_inference_review_required",
		"carddav_review_stale",
		"google_authorization_required",
		"microsoft_authorization_required",
	}
	return append(codes, extra...)
}

func cardDAVRefusalText(code, choice string) string {
	switch code {
	case string(operations.PublicErrorMicrosoftContactTooLarge):
		return code + ": " + operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message
	case "carddav_conflict_pending":
		return code + ": Resolve the existing CardDAV conflict before trying again."
	case "carddav_review_stale":
		if choice == "keep_remote" {
			return code + ": CardDAV conflict ownership changed; reread the conflict before retrying."
		}
		return code + ": CardDAV publication review is stale; preview the publication and approve it again before retrying."
	case "carddav_inference_review_required":
		return code + ": Inferred profile changes need review; preview the publication and approve it with the returned token before retrying."
	case "carddav_unsaved_card_details":
		if choice == "keep_local" {
			return code + ": Keeping the local version deletes card details msgvault does not keep in this profile; confirm discarding those details and retry with discard_unsaved_details=true."
		}
		return code + ": Unpublishing deletes card details msgvault does not keep in this profile; confirm discarding those details and retry with discard_unsaved_details=true."
	default:
		return ""
	}
}

func applyCardDAVRefusalText(result *mcpserver.OperationResult, choice string) {
	if result == nil || !result.IsError {
		return
	}
	if failure, ok := result.Output.(operationFailureOutput); ok {
		if text := cardDAVRefusalText(failure.Error, choice); text != "" {
			result.Text = text
		}
	}
}

func (b *daemonMCPOperations) executeCardDAVOperation(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	if !slices.Contains([]string{"list_carddav_connections", "list_carddav_books", "list_carddav_runs", "list_carddav_conflicts", "get_carddav_conflict", "update_carddav_book_roles", "resolve_carddav_conflict", "unpublish_carddav_person"}, name) {
		return nil, false, nil
	}
	invalid := func() (*mcpserver.OperationResult, bool, error) {
		return operationFailure("invalid_arguments", false), true, nil
	}
	a, err := decodeMCPOperationArguments[cardDAVArguments](args)
	if err != nil {
		return invalid()
	}
	var result *mcpserver.OperationResult
	switch name {
	case "list_carddav_connections":
		result, err = readMCPOperationJSON[generated.CardDAVConnectionsResponse](ctx, b.client, "GET", "/api/v1/carddav/connections", nil, 200)
		if result != nil && !result.IsError {
			out, ok := result.Output.(generated.CardDAVConnectionsResponse)
			if !ok {
				return operationFailure("invalid_operation_response", false), true, nil
			}
			items := make([]mcpserver.CardDAVConnection, 0, len(out.Connections))
			for _, c := range out.Connections {
				items = append(items, mcpserver.CardDAVConnection{AccountID: c.AccountID, Connection: c.Connection, Orphaned: c.Orphaned, Provider: c.Provider, Status: c.Status})
			}
			result.Output = mcpserver.CardDAVConnections{Connections: items}
		}
	case "list_carddav_books":
		result, err = readMCPOperationJSON[generated.CardDAVBooksResponse](ctx, b.client, "GET", "/api/v1/carddav/books", &generated.ListCardDAVBooksRequestOptions{Query: &generated.ListCardDAVBooksQuery{Connection: a.Connection}}, 200)
	case "list_carddav_runs":
		result, err = readMCPOperationJSON[generated.CardDAVRunsResponse](ctx, b.client, "GET", "/api/v1/carddav/runs", &generated.ListCardDAVRunsRequestOptions{Query: &generated.ListCardDAVRunsQuery{Connection: a.Connection, Limit: a.Limit, BeforeID: a.BeforeID}}, 200)
	case "list_carddav_conflicts":
		result, err = readMCPOperationJSON[generated.CardDAVConflictsResponse](ctx, b.client, "GET", "/api/v1/carddav/conflicts", nil, 200)
	case "get_carddav_conflict":
		result, err = readMCPOperationJSON[generated.CardDAVConflictDetailResponse](ctx, b.client, "GET", "/api/v1/carddav/conflicts/{id}", &generated.GetCardDAVConflictRequestOptions{PathParams: &generated.GetCardDAVConflictPath{ID: a.ConflictID}}, 200)
	case "update_carddav_book_roles":
		result, err = readMCPOperationJSONWithUncertainCodes[generated.CardDAVBookResponse](ctx, b.client, "PATCH", "/api/v1/carddav/books/{id}", &generated.UpdateCardDAVBookRolesRequestOptions{PathParams: &generated.UpdateCardDAVBookRolesPath{ID: a.BookID}, Body: &generated.UpdateCardDAVBookRolesBody{WriteTarget: a.WriteTarget, Subscribed: a.Subscribed, LookupSource: a.LookupSource, Expected: a.Expected}}, cardDAVRoleRefusal, []string{"not_found"}, 200)
	case "resolve_carddav_conflict":
		var uncertain []string
		if a.Choice == "keep_local" {
			uncertain = cardDAVUncertainRefusals(string(operations.PublicErrorMicrosoftContactTooLarge))
		}
		result, err = readMCPOperationJSONWithUncertainCodes[generated.CardDAVConflictResolutionResponse](ctx, b.client, "POST", "/api/v1/carddav/conflicts/{id}/resolve", &generated.ResolveCardDAVConflictRequestOptions{PathParams: &generated.ResolveCardDAVConflictPath{ID: a.ConflictID}, Body: &generated.ResolveCardDAVConflictBody{Choice: generated.CardDAVResolveRequestChoice(a.Choice), ExpectedReviewRevision: a.ExpectedReviewRevision, DiscardUnsavedDetails: a.DiscardUnsavedDetails}}, func(code string) bool {
			if code == "carddav_unavailable" || code == "carddav_paused_for_upgrade" || code == "server_busy" || code == "carddav_unsaved_card_details" {
				return true
			}
			if a.Choice == "keep_remote" {
				switch code {
				case "google_authorization_required", "microsoft_authorization_required", "carddav_conflict_stale", "carddav_review_stale", "carddav_remote_protected", "carddav_remote_invalid", "carddav_retry_after", "carddav_publication_pending":
					return true
				}
			}
			return false
		}, uncertain, 200)
		applyCardDAVRefusalText(result, a.Choice)
	case "unpublish_carddav_person":
		result, err = readMCPOperationJSONWithUncertainCodes[generated.CardDAVPublicationResponse](ctx, b.client, "DELETE", "/api/v1/carddav/publications/{person_id}", &generated.UnpublishCardDAVPersonRequestOptions{PathParams: &generated.UnpublishCardDAVPersonPath{PersonID: a.PersonID}, Query: &generated.UnpublishCardDAVPersonQuery{ExpectedAddressBookID: a.ExpectedAddressBookID, DiscardUnsavedDetails: a.DiscardUnsavedDetails, ExpectedCardEtag: a.ExpectedCardETag}}, func(code string) bool {
			return code == "carddav_unavailable" || code == "carddav_paused_for_upgrade" || code == "server_busy" || code == "carddav_unsaved_card_details"
		}, cardDAVUncertainRefusals(), 200)
		applyCardDAVRefusalText(result, "")
	}
	return result, true, err
}

func (b *daemonMCPOperations) cardDAVOperationDisclosure(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	if name != "update_carddav_book_roles" && name != "resolve_carddav_conflict" && name != "unpublish_carddav_person" {
		return "", false, nil
	}
	a, err := decodeMCPOperationArguments[cardDAVArguments](args)
	if err != nil {
		return "", true, &mcpserver.OperationRefusalError{Code: "invalid_arguments"}
	}
	bookID := a.BookID
	var current any
	var reviewRevision, publicationBook int64
	var unsavedDetails []string
	var unsavedCardETag string
	switch name {
	case "resolve_carddav_conflict":
		r, _, e := b.executeCardDAVOperation(ctx, "get_carddav_conflict", map[string]any{"conflict_id": a.ConflictID})
		if e != nil || r == nil || r.IsError {
			return "", true, busyOrRefusal(r, operationContextUnavailable)
		}
		v, ok := r.Output.(generated.CardDAVConflictDetailResponse)
		if !ok {
			return "", true, &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
		}
		bookID, current, reviewRevision, unsavedDetails = v.AddressBook.ID, v, v.ReviewRevision, v.UnsavedCardDetails
	case "unpublish_carddav_person":
		r, e := readMCPOperationJSON[generated.CardDAVPublicationResponse](ctx, b.client, "GET", "/api/v1/carddav/publications/{person_id}", &generated.GetCardDAVPublicationRequestOptions{PathParams: &generated.GetCardDAVPublicationPath{PersonID: a.PersonID}}, 200)
		if e != nil || r == nil || r.IsError {
			return "", true, busyOrRefusal(r, operationContextUnavailable)
		}
		v, ok := r.Output.(generated.CardDAVPublicationResponse)
		if !ok || v.AddressBook == nil {
			return "", true, &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
		}
		bookID, current, publicationBook, unsavedDetails = v.AddressBook.ID, v, v.AddressBook.ID, v.UnsavedCardDetails
		if v.UnsavedCardDetailsEtag != nil {
			unsavedCardETag = *v.UnsavedCardDetailsEtag
		}
	}
	r, _, e := b.executeCardDAVOperation(ctx, "list_carddav_books", nil)
	if e != nil || r == nil || r.IsError {
		return "", true, busyOrRefusal(r, operationContextUnavailable)
	}
	books, ok := r.Output.(generated.CardDAVBooksResponse)
	if !ok {
		return "", true, &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
	}
	var target *generated.CardDAVBookResponse
	for i := range books.Books {
		if books.Books[i].WriteTarget {
			target = &books.Books[i]
		}
	}
	// A role change is refused if the write target moves, so its approval
	// names that target, or its absence.
	var currentTarget any
	if name == "update_carddav_book_roles" {
		currentTarget = "none"
		if target != nil {
			if a.WriteTarget && target.ID != bookID && (target.Connection == nil || *target.Connection == "") {
				return "", true, &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
			}
			currentTarget = target
		}
	}
	for _, book := range books.Books {
		if book.ID == bookID && book.Connection != nil && *book.Connection != "" {
			if current == nil {
				current = book
			}
			resolveEffect := "resolve the conflict by keeping the local version; this can create, update or remove a remote contact"
			if a.Choice == "keep_remote" {
				resolveEffect = "resolve the conflict by keeping the remote version; this can change the local person"
			} else if len(unsavedDetails) > 0 {
				resolveEffect = fmt.Sprintf("resolve the conflict by keeping the local version; this removes the remote contact and permanently deletes card details msgvault does not keep in the profile (%s)", strings.Join(unsavedDetails, ", "))
			}
			unpublishEffect := "unpublish the person; this can remove a remote contact while retaining the local person"
			if len(unsavedDetails) > 0 {
				unpublishEffect = fmt.Sprintf("unpublish the person; this removes the remote contact and permanently deletes card details msgvault does not keep in the profile (%s) while retaining the local person", strings.Join(unsavedDetails, ", "))
			}
			effect := map[string]string{"update_carddav_book_roles": "replace all three address book roles; setting the write target releases the previous target; removing subscription or lookup can demote or remove local CardDAV resource mappings; removing subscription can delete untouched imported local people", "resolve_carddav_conflict": resolveEffect, "unpublish_carddav_person": unpublishEffect}[name]
			data, e := json.Marshal(struct {
				Operation     string         `json:"operation"`
				Connection    string         `json:"connection"`
				BookID        int64          `json:"book_id"`
				Current       any            `json:"current"`
				CurrentTarget any            `json:"current_write_target,omitempty"`
				Changes       map[string]any `json:"changes"`
				Effect        string         `json:"effect"`
			}{name, *book.Connection, bookID, current, currentTarget, args, effect}, json.Deterministic(true))
			if name == "update_carddav_book_roles" {
				expected := generated.CardDAVBookRolesExpectation{Subscribed: book.Subscribed, LookupSource: book.LookupSource}
				if target != nil {
					expected.WriteTargetBookID = target.ID
				}
				// ExecuteOperation receives this same map after approval.
				args["expected"] = expected
			}
			switch name {
			case "resolve_carddav_conflict":
				args["expected_review_revision"] = reviewRevision
			case "unpublish_carddav_person":
				args["expected_address_book_id"] = publicationBook
				if unsavedCardETag != "" {
					args["expected_card_etag"] = unsavedCardETag
				}
			}
			return string(data), true, e
		}
	}
	return "", true, &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
}
