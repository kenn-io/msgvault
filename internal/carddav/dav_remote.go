package carddav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/netguard"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// davRemote is the CardDAV Remote. Google uses it with google set, because
// Google's CardDAV needs two workarounds.
type davRemote struct {
	client *Client
	google bool
	icloud bool
	// calendar reads CalDAV calendars instead of address books.
	calendar bool
}

func (r *davRemote) kind() collectionKind {
	if r.calendar {
		return calendarKind
	}
	return addressBookKind
}

func (r *davRemote) Discover(ctx context.Context, entered string) (Discovery, error) {
	if r.icloud {
		var discovery Discovery
		var err error
		if IsICloudDiscoveryURL(entered) {
			discovery, err = discoverICloud(ctx, r.client, entered)
		} else {
			discovery, err = Discover(ctx, r.client, entered)
		}
		if err != nil {
			err = &iCloudDiscoveryError{cause: err}
		}
		return discovery, err
	}
	if r.google {
		return discoverGoogle(ctx, r.client, entered)
	}
	return Discover(ctx, r.client, entered)
}

func (r *davRemote) Limits() (time.Duration, int64) {
	return r.client.operationTimeout, r.client.operationBytes
}

func (r *davRemote) Pull(
	ctx context.Context, book carddavrecord.AddressBook, token string, budget *Budget,
) (carddavrecord.SyncPlan, error) {
	collection := davCollection{
		URL: book.CanonicalURL, SupportsSync: book.SupportsSyncCollection, SupportsMultiget: book.SupportsMultiget,
	}
	plan, err := r.pullMembers(ctx, collection, token, budget)
	if err != nil {
		return carddavrecord.SyncPlan{}, err
	}
	resources := make([]carddavrecord.RemoteResource, 0, len(plan.Members))
	var skipped []string
	for _, member := range plan.Members {
		var resource carddavrecord.RemoteResource
		err := member.Err
		if err == nil {
			resource, err = parseRemoteResource(member.Href, member.ETag, member.Body)
		}
		if errors.Is(err, ErrGroupCard) {
			// A group is outside the people snapshot. If it replaced a
			// contact, retire the old local mapping on incremental pulls too.
			if !plan.ReplaceAll {
				plan.RemovedHrefs = append(plan.RemovedHrefs, member.Href)
			}
			continue
		}
		if err != nil {
			// Someone else can write this card. It must not stop the others.
			sqltrace.FromContext(ctx).Logger.WarnContext(ctx, "skip unreadable CardDAV contact", "href", member.Href, "error", err)
			skipped = append(skipped, member.Href)
			continue
		}
		resources = append(resources, resource)
	}
	return carddavrecord.SyncPlan{
		ReplaceAll: plan.ReplaceAll, NextSyncToken: plan.NextSyncToken,
		Upserts: resources, RemovedHrefs: plan.RemovedHrefs, SkippedHrefs: skipped,
	}, nil
}

func (r *davRemote) pullMembers(
	ctx context.Context, collection davCollection, token string, budget *Budget,
) (memberPlan, error) {
	if !collection.SupportsSync {
		return r.fetchSnapshot(ctx, collection, budget)
	}
	plan, err := r.fetchSyncCollectionPlan(ctx, collection, token, budget)
	if err == nil {
		return plan, nil
	}
	var status *StatusError
	switch {
	case errors.As(err, &status) && status.Precondition == "valid-sync-token" && token != "":
		return memberPlan{}, fmt.Errorf("%w: %w", ErrInvalidSyncToken, err)
	case errors.As(err, &status) && (status.StatusCode == http.StatusMethodNotAllowed || status.StatusCode == http.StatusNotImplemented):
		// Capability advertisements are hints. A standards-compliant snapshot
		// is the bounded downgrade when sync-collection is unavailable.
		return r.fetchSnapshot(ctx, collection, budget)
	default:
		return memberPlan{}, err
	}
}

func (r *davRemote) Put(ctx context.Context, href string, body []byte, etag string, create bool) error {
	_, err := r.client.Do(ctx, Request{Method: http.MethodPut, URL: href, Body: body, ETag: etag, Create: create})
	return err
}

func (r *davRemote) Delete(ctx context.Context, href, etag string) error {
	_, err := r.client.Do(ctx, Request{Method: http.MethodDelete, URL: href, ETag: etag})
	return err
}

func (r *davRemote) do(ctx context.Context, request Request, budget *Budget) (*Response, error) {
	var response *Response
	err := GateRequest(ctx, func(ctx context.Context) error {
		var err error
		response, err = r.client.Do(ctx, request)
		return err
	})
	if response != nil {
		if budgetErr := budget.consume(response); budgetErr != nil {
			return nil, budgetErr
		}
	}
	return response, err
}

// fetchSyncCollectionPlan runs sync-collection, substituting an enumerated
// snapshot for the initial empty-token request when the server rejects it
// with 400, as Google does. See fetchSnapshot for why Google never queries.
func (r *davRemote) fetchSyncCollectionPlan(
	ctx context.Context, book davCollection, token string, budget *Budget,
) (memberPlan, error) {
	if token == "" && r.google {
		return r.fetchEnumeratedSnapshot(ctx, book, budget)
	}
	plan, err := r.fetchSyncCollection(ctx, book, token, budget)
	if token == "" && isStatus(err, http.StatusBadRequest) {
		return r.fetchEnumeratedSnapshot(ctx, book, budget)
	}
	return plan, err
}

func (r *davRemote) fetchSyncCollection(
	ctx context.Context, book davCollection, token string, budget *Budget,
) (memberPlan, error) {
	collection, err := url.Parse(book.URL)
	if err != nil {
		return memberPlan{}, ErrUnsafeTarget
	}
	events := map[string]bool{} // true = changed, false = removed
	seenTokens := map[string]bool{}
	pageToken := token
	var nextToken string
	for page := range maxSyncPages {
		seenTokens[pageToken] = true
		body, err := SyncCollectionBody(pageToken)
		if err != nil {
			return memberPlan{}, err
		}
		// RFC 6578 section 3.3 requires Depth: 0; DAV:sync-level scopes the report.
		depth := 0
		response, err := r.do(ctx, Request{Method: "REPORT", URL: book.URL, Depth: &depth, Body: body}, budget)
		if err != nil {
			return memberPlan{}, err
		}
		multiStatus, err := r.kind().parseMultiStatus(response.Body, DefaultXMLLimits())
		if err != nil {
			return memberPlan{}, err
		}
		if response.EffectiveURL != nil {
			collection = response.EffectiveURL
		}
		changed, removed, continuation, truncated, err := r.parseSyncPage(ctx, collection, multiStatus)
		if err != nil {
			return memberPlan{}, err
		}
		for _, href := range changed {
			events[href] = true
		}
		for _, href := range removed {
			events[href] = false
		}
		if len(events) > maxSyncMembers {
			return memberPlan{}, fmt.Errorf("%s sync exceeds %d members", r.kind().name, maxSyncMembers)
		}
		nextToken = continuation
		if !truncated {
			break
		}
		if seenTokens[continuation] {
			return memberPlan{}, ErrSyncTokenCycle
		}
		pageToken = continuation
		if page == maxSyncPages-1 {
			return memberPlan{}, fmt.Errorf("%s sync exceeds %d pages", r.kind().name, maxSyncPages)
		}
	}

	changed := make([]string, 0, len(events))
	removed := make([]string, 0, len(events))
	for href, isChanged := range events {
		if isChanged {
			changed = append(changed, href)
		} else {
			removed = append(removed, href)
		}
	}
	slices.Sort(changed)
	slices.Sort(removed)
	members, missing, err := r.fetchMembers(ctx, book, collection, changed, budget)
	if err != nil {
		return memberPlan{}, err
	}
	removed = append(removed, missing...)
	return memberPlan{
		ReplaceAll: token == "", NextSyncToken: nextToken,
		Members: members, RemovedHrefs: removed,
	}, nil
}

// fetchMembers retrieves the bodies for hrefs in multiget batches when the book
// advertises multiget, downgrading to individual GETs when the advertisement
// proves wrong. Members that vanished between listing and fetch are returned
// separately as missing.
func (r *davRemote) fetchMembers(
	ctx context.Context, book davCollection, collection *url.URL, hrefs []string, budget *Budget,
) ([]Member, []string, error) {
	if !book.SupportsMultiget {
		return r.fetchMembersIndividually(ctx, collection, hrefs, budget)
	}
	resources := make([]Member, 0, len(hrefs))
	missing := make([]string, 0)
	for offset := 0; offset < len(hrefs); offset += multigetBatch {
		end := min(offset+multigetBatch, len(hrefs))
		cards, absent, err := r.fetchMultiget(ctx, collection, hrefs[offset:end], budget)
		if isStatus(err, http.StatusMethodNotAllowed) || isStatus(err, http.StatusNotImplemented) {
			cards, absent, err = r.fetchMembersIndividually(ctx, collection, hrefs[offset:], budget)
			if err != nil {
				return nil, nil, err
			}
			return append(resources, cards...), append(missing, absent...), nil
		}
		if err != nil {
			return nil, nil, err
		}
		resources = append(resources, cards...)
		missing = append(missing, absent...)
	}
	return resources, missing, nil
}

// fetchEnumeratedSnapshot replaces the book's contents by listing its members
// with PROPFIND and fetching them with the usual member path. The sync token
// is read before the listing so anything that changes while the snapshot runs
// is reported by the next incremental sync rather than lost.
func (r *davRemote) fetchEnumeratedSnapshot(
	ctx context.Context, book davCollection, budget *Budget,
) (memberPlan, error) {
	collection, err := url.Parse(book.URL)
	if err != nil {
		return memberPlan{}, ErrUnsafeTarget
	}
	token, err := r.fetchCollectionSyncToken(ctx, collection, budget)
	if err != nil {
		return memberPlan{}, err
	}
	hrefs, collection, err := r.fetchMemberListing(ctx, collection, budget)
	if err != nil {
		return memberPlan{}, err
	}
	members, _, err := r.fetchMembers(ctx, book, collection, hrefs, budget)
	if err != nil {
		return memberPlan{}, err
	}
	return memberPlan{ReplaceAll: true, NextSyncToken: token, Members: members}, nil
}

// fetchCollectionSyncToken reads the collection's current DAV:sync-token. A
// server that omits the property yields an empty token, which repeats the
// enumerated snapshot on every sync; that is logged so the degradation is not
// silent.
func (r *davRemote) fetchCollectionSyncToken(
	ctx context.Context, collection *url.URL, budget *Budget,
) (string, error) {
	body, err := PropfindBody([]PropertyName{SyncTokenProperty})
	if err != nil {
		return "", err
	}
	depth := 0
	response, err := r.do(ctx, Request{Method: "PROPFIND", URL: collection.String(), Depth: &depth, Body: body}, budget)
	if err != nil {
		return "", err
	}
	multiStatus, err := r.kind().parseMultiStatus(response.Body, DefaultXMLLimits())
	if err != nil {
		return "", err
	}
	if response.EffectiveURL != nil {
		collection = response.EffectiveURL
	}
	for _, davResponse := range multiStatus.Responses {
		if davResponse.StatusCode != 0 && (davResponse.StatusCode < 200 || davResponse.StatusCode >= 300) {
			continue
		}
		resolved, err := r.resolveMemberHref(ctx, collection, davResponse.Href, true)
		if err != nil {
			return "", err
		}
		if SameCollectionURL(resolved, collection) {
			token := mergeSuccessfulProperties(davResponse.PropStats).SyncToken
			if token == "" {
				sqltrace.FromContext(ctx).Logger.WarnContext(ctx, r.kind().name+" collection reported no sync token; every sync will enumerate the collection",
					"collection", collection.String())
			}
			return token, nil
		}
	}
	sqltrace.FromContext(ctx).Logger.WarnContext(ctx, r.kind().name+" collection omitted its own response; every sync will enumerate the collection",
		"collection", collection.String())
	return "", nil
}

// fetchMemberListing enumerates the collection's members with a Depth 1
// PROPFIND. The result feeds a ReplaceAll plan, so anything the listing drops
// is removed locally; the listing therefore fails rather than guesses. RFC
// 4918 requires the collection's own response, so a listing without it is
// treated as incomplete. Nested collections are identified by resourcetype
// and skipped; any other member must carry an ETag.
func (r *davRemote) fetchMemberListing(
	ctx context.Context, collection *url.URL, budget *Budget,
) ([]string, *url.URL, error) {
	body, err := PropfindBody([]PropertyName{GetETagProperty, ResourceTypeProperty})
	if err != nil {
		return nil, nil, err
	}
	depth := 1
	response, err := r.do(ctx, Request{Method: "PROPFIND", URL: collection.String(), Depth: &depth, Body: body}, budget)
	if err != nil {
		if isStatus(err, http.StatusInsufficientStorage) {
			return nil, nil, ErrTruncatedSnapshot
		}
		return nil, nil, err
	}
	multiStatus, err := r.kind().parseMultiStatus(response.Body, DefaultXMLLimits())
	if err != nil {
		return nil, nil, err
	}
	if response.EffectiveURL != nil {
		collection = response.EffectiveURL
	}
	hrefs := make([]string, 0, len(multiStatus.Responses))
	seen := map[string]bool{}
	sawCollection := false
	for _, davResponse := range multiStatus.Responses {
		resolved, err := r.resolveMemberHref(ctx, collection, davResponse.Href, true)
		if err != nil {
			return nil, nil, err
		}
		isCollection := SameCollectionURL(resolved, collection)
		if davResponse.StatusCode == http.StatusInsufficientStorage {
			return nil, nil, ErrTruncatedSnapshot
		}
		if isAbsentStatusCode(davResponse.StatusCode) && !isCollection {
			continue
		}
		if davResponse.StatusCode != 0 && (davResponse.StatusCode < 200 || davResponse.StatusCode >= 300) {
			return nil, nil, &StatusError{StatusCode: davResponse.StatusCode}
		}
		tagged, nested := false, false
		for _, propStat := range davResponse.PropStats {
			switch {
			case propStat.StatusCode == http.StatusInsufficientStorage:
				return nil, nil, ErrTruncatedSnapshot
			case isAbsentStatusCode(propStat.StatusCode):
				continue
			case propStat.StatusCode < 200 || propStat.StatusCode >= 300:
				return nil, nil, &StatusError{StatusCode: propStat.StatusCode}
			}
			tagged = tagged || propStat.Properties.GetETag != ""
			nested = nested || propStat.Properties.IsCollection
		}
		if isCollection {
			sawCollection = true
			continue
		}
		if nested {
			continue
		}
		if !tagged {
			return nil, nil, fmt.Errorf("%s listed member lacks ETag", r.kind().name)
		}
		identity := canonicalDAVURLIdentity(resolved)
		if seen[identity] {
			return nil, nil, ErrIncompleteMultiget
		}
		seen[identity] = true
		hrefs = append(hrefs, identity)
		if len(hrefs) > maxSyncMembers {
			return nil, nil, fmt.Errorf("%s member listing exceeds %d members", r.kind().name, maxSyncMembers)
		}
	}
	if !sawCollection {
		return nil, nil, fmt.Errorf("%s member listing omitted the collection", r.kind().name)
	}
	slices.Sort(hrefs)
	return hrefs, collection, nil
}

func (r *davRemote) fetchMembersIndividually(
	ctx context.Context, collection *url.URL, hrefs []string, budget *Budget,
) ([]Member, []string, error) {
	resources := make([]Member, 0, len(hrefs))
	missing := make([]string, 0)
	for _, href := range hrefs {
		response, err := r.do(ctx, Request{Method: http.MethodGet, URL: href}, budget)
		if isAbsentStatus(err) {
			missing = append(missing, href)
			continue
		}
		if errors.Is(err, ErrResponseLimit) {
			resources = append(resources, Member{Href: href, Err: err})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		effective := response.EffectiveURL
		if effective == nil {
			effective, err = url.Parse(href)
			if err != nil {
				return nil, nil, ErrUnsafeHref
			}
		}
		if _, err := r.resolveMemberHref(ctx, collection, effective.String(), false); err != nil {
			return nil, nil, err
		}
		etag := strings.TrimSpace(response.Header.Get("ETag"))
		if etag == "" || len(response.Body) == 0 {
			return nil, nil, ErrIncompleteMultiget
		}
		resources = append(resources, Member{Href: href, ETag: etag, Body: response.Body})
	}
	return resources, missing, nil
}

func (r *davRemote) parseSyncPage(
	ctx context.Context, collection *url.URL, multiStatus MultiStatus,
) ([]string, []string, string, bool, error) {
	if multiStatus.SyncToken == "" {
		return nil, nil, "", false, fmt.Errorf("%s sync response lacks a usable sync token", r.kind().name)
	}
	changed, removed := []string{}, []string{}
	seen := map[string]bool{}
	truncated := false
	for _, davResponse := range multiStatus.Responses {
		resolved, err := r.resolveMemberHref(ctx, collection, davResponse.Href, true)
		if err != nil {
			return nil, nil, "", false, err
		}
		isCollection := SameCollectionURL(resolved, collection)
		if davResponse.StatusCode != 0 {
			identity := canonicalDAVURLIdentity(resolved)
			switch {
			case davResponse.StatusCode == http.StatusInsufficientStorage && isCollection:
				truncated = true
				continue
			case isAbsentStatusCode(davResponse.StatusCode) && !isCollection:
				if seen[identity] {
					return nil, nil, "", false, ErrIncompleteMultiget
				}
				seen[identity] = true
				removed = append(removed, identity)
				continue
			default:
				return nil, nil, "", false, &StatusError{StatusCode: davResponse.StatusCode}
			}
		}
		if isCollection {
			for _, propStat := range davResponse.PropStats {
				if propStat.StatusCode < 200 || propStat.StatusCode >= 300 {
					return nil, nil, "", false, &StatusError{StatusCode: propStat.StatusCode}
				}
			}
			continue
		}
		identity := canonicalDAVURLIdentity(resolved)
		if seen[identity] {
			return nil, nil, "", false, ErrIncompleteMultiget
		}
		seen[identity] = true
		etag := ""
		for _, propStat := range davResponse.PropStats {
			if propStat.StatusCode < 200 || propStat.StatusCode >= 300 {
				return nil, nil, "", false, &StatusError{StatusCode: propStat.StatusCode}
			}
			if propStat.Properties.GetETag != "" {
				etag = propStat.Properties.GetETag
			}
		}
		if etag == "" {
			return nil, nil, "", false, fmt.Errorf("%s sync member lacks ETag", r.kind().name)
		}
		changed = append(changed, identity)
	}
	return changed, removed, multiStatus.SyncToken, truncated, nil
}

func (r *davRemote) fetchMultiget(
	ctx context.Context, collection *url.URL, hrefs []string, budget *Budget,
) ([]Member, []string, error) {
	requestHrefs, err := multigetHrefs(collection, hrefs)
	if err != nil {
		return nil, nil, err
	}
	body, err := multigetBody(r.kind().multiget, []PropertyName{GetETagProperty, r.kind().data}, requestHrefs)
	if err != nil {
		return nil, nil, err
	}
	depth := 0
	response, err := r.do(ctx, Request{Method: "REPORT", URL: collection.String(), Depth: &depth, Body: body}, budget)
	if errors.Is(err, ErrResponseLimit) {
		if len(hrefs) == 1 {
			return []Member{{Href: hrefs[0], Err: err}}, nil, nil
		}
		mid := len(hrefs) / 2
		left, leftMissing, err := r.fetchMultiget(ctx, collection, hrefs[:mid], budget)
		if err != nil {
			return nil, nil, err
		}
		right, rightMissing, err := r.fetchMultiget(ctx, collection, hrefs[mid:], budget)
		if err != nil {
			return nil, nil, err
		}
		return append(left, right...), append(leftMissing, rightMissing...), nil
	}
	if err != nil {
		return nil, nil, err
	}
	multiStatus, err := r.kind().parseMultiStatus(response.Body, DefaultXMLLimits())
	if err != nil {
		return nil, nil, err
	}
	if response.EffectiveURL != nil {
		collection = response.EffectiveURL
	}
	wanted := make(map[string]bool, len(hrefs))
	for _, href := range hrefs {
		resolved, err := collection.Parse(href)
		if err != nil {
			return nil, nil, ErrIncompleteMultiget
		}
		identity := canonicalDAVURLIdentity(resolved)
		if wanted[identity] {
			return nil, nil, ErrIncompleteMultiget
		}
		wanted[identity] = true
	}
	seen := map[string]bool{}
	resources := make([]Member, 0, len(hrefs))
	missing := []string{}
	for _, davResponse := range multiStatus.Responses {
		resolved, err := r.resolveMemberHref(ctx, collection, davResponse.Href, false)
		if err != nil {
			return nil, nil, err
		}
		identity := canonicalDAVURLIdentity(resolved)
		href := identity
		if !wanted[identity] || seen[identity] {
			return nil, nil, ErrIncompleteMultiget
		}
		seen[identity] = true
		if isAbsentStatusCode(davResponse.StatusCode) {
			missing = append(missing, href)
			continue
		}
		if davResponse.StatusCode != 0 {
			return nil, nil, &StatusError{StatusCode: davResponse.StatusCode}
		}
		etag, data := "", ""
		for _, propStat := range davResponse.PropStats {
			if propStat.StatusCode < 200 || propStat.StatusCode >= 300 {
				return nil, nil, &StatusError{StatusCode: propStat.StatusCode}
			}
			if propStat.Properties.GetETag != "" {
				etag = propStat.Properties.GetETag
			}
			if value := r.kind().dataOf(propStat.Properties); value != "" {
				data = value
			}
		}
		if etag == "" || strings.TrimSpace(data) == "" {
			return nil, nil, ErrIncompleteMultiget
		}
		resources = append(resources, Member{Href: href, ETag: etag, Body: []byte(data)})
	}
	if len(seen) != len(wanted) {
		return nil, nil, ErrIncompleteMultiget
	}
	return resources, missing, nil
}

// multigetHrefs renders member identities as absolute-path references. RFC 4918
// accepts either an absolute URI or an absolute path, but Apple's CardDAV rejects
// an absolute URI in addressbook-multiget with HTTP 400.
func multigetHrefs(collection *url.URL, hrefs []string) ([]string, error) {
	rendered := make([]string, 0, len(hrefs))
	for _, href := range hrefs {
		resolved, err := collection.Parse(href)
		if err != nil {
			return nil, ErrUnsafeHref
		}
		target := resolved.EscapedPath()
		if target == "" {
			target = "/"
		}
		if resolved.RawQuery != "" {
			target += "?" + resolved.RawQuery
		}
		rendered = append(rendered, target)
	}
	return rendered, nil
}

// fetchSnapshot replaces the book's contents without a sync token. Google's
// addressbook-query answers a populated book with an empty multistatus, which
// a ReplaceAll plan would apply as the removal of every contact, so Google
// always enumerates with PROPFIND instead.
func (r *davRemote) fetchSnapshot(
	ctx context.Context, book davCollection, budget *Budget,
) (memberPlan, error) {
	if r.google {
		return r.fetchEnumeratedSnapshot(ctx, book, budget)
	}
	return r.fetchQuerySnapshot(ctx, book, budget)
}

func (r *davRemote) fetchQuerySnapshot(
	ctx context.Context, book davCollection, budget *Budget,
) (memberPlan, error) {
	collection, err := url.Parse(book.URL)
	if err != nil {
		return memberPlan{}, ErrUnsafeTarget
	}
	body, err := AddressbookQueryBody([]PropertyName{GetETagProperty, AddressDataProperty})
	if err != nil {
		return memberPlan{}, err
	}
	depth := 1
	response, err := r.do(ctx, Request{Method: "REPORT", URL: book.URL, Depth: &depth, Body: body}, budget)
	if err != nil {
		var status *StatusError
		if errors.As(err, &status) && status.StatusCode == http.StatusInsufficientStorage {
			return memberPlan{}, ErrTruncatedSnapshot
		}
		return memberPlan{}, err
	}
	multiStatus, err := r.kind().parseMultiStatus(response.Body, DefaultXMLLimits())
	if err != nil {
		return memberPlan{}, err
	}
	if response.EffectiveURL != nil {
		collection = response.EffectiveURL
	}
	resources := make([]Member, 0, len(multiStatus.Responses))
	seen := map[string]bool{}
	for _, davResponse := range multiStatus.Responses {
		resolved, err := r.resolveMemberHref(ctx, collection, davResponse.Href, true)
		if err != nil {
			return memberPlan{}, err
		}
		if davResponse.StatusCode == http.StatusInsufficientStorage {
			return memberPlan{}, ErrTruncatedSnapshot
		}
		if isAbsentStatusCode(davResponse.StatusCode) && !SameCollectionURL(resolved, collection) {
			continue
		}
		if davResponse.StatusCode != 0 && (davResponse.StatusCode < 200 || davResponse.StatusCode >= 300) {
			return memberPlan{}, &StatusError{StatusCode: davResponse.StatusCode}
		}
		if SameCollectionURL(resolved, collection) {
			for _, propStat := range davResponse.PropStats {
				if propStat.StatusCode == http.StatusInsufficientStorage {
					return memberPlan{}, ErrTruncatedSnapshot
				}
				if !isAbsentStatusCode(propStat.StatusCode) &&
					(propStat.StatusCode < 200 || propStat.StatusCode >= 300) {
					return memberPlan{}, &StatusError{StatusCode: propStat.StatusCode}
				}
			}
			continue
		}
		href := canonicalDAVURLIdentity(resolved)
		if seen[href] {
			return memberPlan{}, ErrIncompleteMultiget
		}
		seen[href] = true
		etag, data := "", ""
		for _, propStat := range davResponse.PropStats {
			if propStat.StatusCode < 200 || propStat.StatusCode >= 300 {
				return memberPlan{}, &StatusError{StatusCode: propStat.StatusCode}
			}
			if propStat.Properties.GetETag != "" {
				etag = propStat.Properties.GetETag
			}
			if value := r.kind().dataOf(propStat.Properties); value != "" {
				data = value
			}
		}
		if etag == "" || strings.TrimSpace(data) == "" {
			return memberPlan{}, ErrIncompleteMultiget
		}
		resources = append(resources, Member{Href: href, ETag: etag, Body: []byte(data)})
	}
	return memberPlan{ReplaceAll: true, Members: resources}, nil
}

func (r *davRemote) resolveMemberHref(
	ctx context.Context, collection *url.URL, href string, allowCollection bool,
) (*url.URL, error) {
	resolved, err := r.client.ValidateChildHref(ctx, collection, href)
	if err != nil {
		return nil, err
	}
	if SameCollectionURL(resolved, collection) {
		if allowCollection {
			return resolved, nil
		}
		return nil, ErrUnsafeHref
	}
	collectionPath := strings.TrimSuffix(path.Clean(collection.EscapedPath()), "/")
	if path.Dir(path.Clean(resolved.EscapedPath())) != collectionPath {
		return nil, ErrUnsafeHref
	}
	return resolved, nil
}

func (r *davRemote) CreateHref(collectionURL, uid string) (string, error) {
	if strings.TrimSpace(uid) == "" {
		return "", ErrUnsafeTarget
	}
	collection, err := url.Parse(collectionURL)
	if err != nil || !validHTTPURL(collection) || !netguard.SameOrigin(r.client.origin, collection) {
		return "", fmt.Errorf("CardDAV publication collection: %w", ErrUnsafeTarget)
	}
	child := *collection
	child.RawQuery = ""
	child.ForceQuery = false
	child.Fragment = ""
	escapedBase := strings.TrimSuffix(collection.EscapedPath(), "/") + "/"
	child.Path = strings.TrimSuffix(collection.Path, "/") + "/" + uid + ".vcf"
	child.RawPath = escapedBase + url.PathEscape(uid) + ".vcf"
	if !netguard.SameOrigin(collection, &child) || !netguard.SameOrigin(r.client.origin, &child) {
		return "", fmt.Errorf("CardDAV publication href: %w", ErrUnsafeTarget)
	}
	return canonicalDAVURLIdentity(&child), nil
}

func (r *davRemote) Get(ctx context.Context, href string) (carddavrecord.RemoteResource, bool, error) {
	target, err := url.Parse(href)
	if err != nil || !validHTTPURL(target) || !netguard.SameOrigin(r.client.origin, target) {
		return carddavrecord.RemoteResource{}, false, ErrUnsafeTarget
	}
	href = canonicalDAVURLIdentity(target)
	// An absent card is not an error, so the gate must see the status first.
	var response *Response
	err = GateRequest(ctx, func(ctx context.Context) error {
		var err error
		response, err = r.client.Do(ctx, Request{Method: http.MethodGet, URL: href})
		return err
	})
	if isAbsentStatus(err) {
		return carddavrecord.RemoteResource{Href: href}, true, nil
	}
	if err != nil {
		return carddavrecord.RemoteResource{}, false, err
	}
	etag := strings.TrimSpace(response.Header.Get("ETag"))
	if etag == "" || len(response.Body) == 0 {
		return carddavrecord.RemoteResource{}, false, ErrIncompleteMultiget
	}
	remote, err := parseRemoteResource(href, etag, response.Body)
	return remote, false, err
}
