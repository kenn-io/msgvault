// Package carddav provides the standards-only CardDAV client used by msgvault.
package carddav

import (
	"context"
	"encoding/xml"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"time"
)

var (
	ErrUnsafeRedirect  = errors.New("carddav redirect leaves credential origin")
	ErrUnsafeHref      = errors.New("carddav href leaves collection")
	ErrUnsafeTarget    = errors.New("carddav target is unsafe")
	ErrUnsafeXML       = errors.New("unsafe XML")
	ErrXMLLimit        = errors.New("XML limit exceeded")
	ErrResponseLimit   = errors.New("CardDAV response exceeds byte limit")
	ErrOperationLimit  = errors.New("CardDAV operation exceeds byte limit")
	ErrInvalidProperty = errors.New("unsupported DAV property")
)

const (
	davNamespace     = "DAV:"
	calDAVNamespace  = "urn:ietf:params:xml:ns:caldav"
	cardDAVNamespace = "urn:ietf:params:xml:ns:carddav"
)

const (
	defaultRequestTimeout   = 30 * time.Second
	defaultOperationTimeout = 5 * time.Minute
	defaultResponseBytes    = 32 << 20
	defaultOperationBytes   = 256 << 20
)

// ClientOptions controls bounded, authenticated DAV requests.
type ClientOptions struct {
	CredentialOrigin *url.URL
	Username         string
	Password         string
	// BearerToken obtains a current token after the request target is validated.
	BearerToken func(context.Context) (string, error)
	// BearerTokenRejected runs when the server answers a bearer request with
	// 401, so a token cache can stop reusing a token the server refuses.
	BearerTokenRejected func()
	RequestTimeout      time.Duration
	OperationTimeout    time.Duration
	ResponseBytes       int64
	OperationBytes      int64
	Resolver            *net.Resolver
	DialContext         func(context.Context, string, string) (net.Conn, error)
	// TrustedOrigin and TrustedAddresses are operator-supplied local policy.
	// The pins apply only to requests whose origin matches TrustedOrigin.
	// Exact private pins replace DNS only for this HTTPS credential origin.
	TrustedOrigin    *url.URL
	TrustedAddresses []netip.Addr
	// AllowInsecureCredentials permits Basic authentication over HTTP. It is
	// intended only for controlled test fixtures; production callers must use
	// the zero value so credentials require HTTPS.
	AllowInsecureCredentials bool
}

// Request is one DAV request. ETag selects If-Match unless Create selects
// If-None-Match: * instead.
type Request struct {
	Method string
	URL    string
	Depth  *int
	Body   []byte
	ETag   string
	Create bool
}

// Response contains an already-bounded response body.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	// transferredBytes includes bounded bodies consumed from redirect hops as
	// well as Body so callers can enforce budgets spanning multiple requests.
	transferredBytes int64
	// EffectiveURL is the final validated same-origin URL after redirects.
	EffectiveURL *url.URL
}

// Budget is the byte limit that one sync shares across all its requests.
type Budget struct {
	remaining int64
}

// Consume charges bytes to the budget, and returns ErrOperationLimit when the
// budget is spent.
func (b *Budget) Consume(bytes int64) error {
	b.remaining -= bytes
	if b.remaining < 0 {
		return ErrOperationLimit
	}
	return nil
}

func (b *Budget) consume(response *Response) error {
	consumed := response.transferredBytes
	if consumed == 0 {
		consumed = int64(len(response.Body))
	}
	return b.Consume(consumed)
}

// StatusError represents an HTTP error response that callers can branch on
// without parsing strings. RetryAfter is populated when the server supplied a
// valid value, clamped to one hour.
type StatusError struct {
	StatusCode   int
	RetryAfter   time.Duration
	Precondition string
}

func (e *StatusError) Error() string { return http.StatusText(e.StatusCode) }

// XMLLimits bounds untrusted DAV XML before it is unmarshaled.
type XMLLimits struct {
	MaxBytes     int64
	MaxDepth     int
	MaxElements  int
	MaxResponses int
	MaxPropStats int
}

// DefaultXMLLimits returns the CardDAV operation's per-response XML budget.
func DefaultXMLLimits() XMLLimits {
	return XMLLimits{
		MaxBytes: defaultResponseBytes, MaxDepth: 64,
		MaxElements: 500_000, MaxResponses: 50_001, MaxPropStats: 100_000,
	}
}

// MultiStatus is a parsed DAV multistatus response.
type MultiStatus struct {
	Responses []MultiStatusResponse
	SyncToken string
}

type MultiStatusResponse struct {
	Href       string
	StatusCode int
	PropStats  []PropStat
}

type PropStat struct {
	StatusCode int
	Properties Properties
}

// Properties preserves the DAV/CardDAV properties needed by discovery and
// synchronization without retaining unbounded arbitrary XML.
type Properties struct {
	GetETag                   string
	AddressData               string
	CalendarData              string
	CalendarHomeSet           []string
	CalendarComponentsPresent bool
	CalendarComponents        []string
	IsCalendar                bool
	SyncToken                 string
	DisplayName               string
	CurrentUserPrincipal      string
	AddressbookHomeSet        []string
	ResourceTypePresent       bool
	IsCollection              bool
	IsAddressBook             bool
	PrivilegesPresent         bool
	Privileges                []string
	SupportsSync              bool
	SupportsMultiget          bool
	SupportedVCard            []string
}

// PropertyName identifies a DAV XML property.
type PropertyName struct {
	Namespace string
	Local     string
}

var (
	SupportedCalendarComponentsProperty = PropertyName{Namespace: calDAVNamespace, Local: "supported-calendar-component-set"}
	CalendarHomeSetProperty             = PropertyName{Namespace: calDAVNamespace, Local: "calendar-home-set"}
	CalendarDataProperty                = PropertyName{Namespace: calDAVNamespace, Local: "calendar-data"}
	CurrentUserPrincipalProperty        = PropertyName{Namespace: davNamespace, Local: "current-user-principal"}
	AddressbookHomeSetProperty          = PropertyName{Namespace: cardDAVNamespace, Local: "addressbook-home-set"}
	GetETagProperty                     = PropertyName{Namespace: davNamespace, Local: "getetag"}
	AddressDataProperty                 = PropertyName{Namespace: cardDAVNamespace, Local: "address-data"}
	DisplayNameProperty                 = PropertyName{Namespace: davNamespace, Local: "displayname"}
	SyncTokenProperty                   = PropertyName{Namespace: davNamespace, Local: "sync-token"}
	ResourceTypeProperty                = PropertyName{Namespace: davNamespace, Local: "resourcetype"}
	SupportedReportSetProperty          = PropertyName{Namespace: davNamespace, Local: "supported-report-set"}
	CurrentUserPrivilegesProperty       = PropertyName{Namespace: davNamespace, Local: "current-user-privilege-set"}
	SupportedAddressDataProperty        = PropertyName{Namespace: cardDAVNamespace, Local: "supported-address-data"}
)

// collectionKind selects the collection type that discovery and member reads handle.
type collectionKind struct {
	name        string
	wellKnown   string
	homeSet     PropertyName
	discovery   []PropertyName
	isMember    func(Properties) bool
	multiget    xml.Name
	data        PropertyName
	dataOf      func(Properties) string
	defaultName string
	// complete rejects a listing with an unreadable member, because callers
	// treat a collection that discovery leaves out as deleted.
	complete bool
}

var (
	// addressBookKind reads CardDAV address books.
	addressBookKind = collectionKind{
		name:        "CardDAV",
		wellKnown:   "carddav",
		homeSet:     AddressbookHomeSetProperty,
		discovery:   []PropertyName{CurrentUserPrivilegesProperty, SupportedAddressDataProperty},
		isMember:    func(p Properties) bool { return p.IsAddressBook },
		multiget:    xml.Name{Space: cardDAVNamespace, Local: "addressbook-multiget"},
		data:        AddressDataProperty,
		dataOf:      func(p Properties) string { return p.AddressData },
		defaultName: "Contacts",
	}
	// calendarKind reads CalDAV calendars.
	calendarKind = collectionKind{
		name:      "CalDAV",
		wellKnown: "caldav",
		homeSet:   CalendarHomeSetProperty,
		discovery: []PropertyName{SupportedCalendarComponentsProperty},
		isMember: func(p Properties) bool {
			return p.IsCalendar && (!p.CalendarComponentsPresent || slices.Contains(p.CalendarComponents, "VEVENT"))
		},
		multiget:    xml.Name{Space: calDAVNamespace, Local: "calendar-multiget"},
		data:        CalendarDataProperty,
		dataOf:      func(p Properties) string { return p.CalendarData },
		defaultName: "Calendar",
		complete:    true,
	}
)

// davCollection identifies one collection whose members are read.
type davCollection struct {
	URL                            string
	SupportsSync, SupportsMultiget bool
}

// Member is one fetched collection member with its unparsed body.
type Member struct {
	Href, ETag string
	Body       []byte
	// Err is set, and Body empty, when the server has the member but it is too
	// large to read.
	Err error
}

// memberPlan is the result of one collection read. ReplaceAll means Members
// is the complete collection; otherwise it holds only changed members.
type memberPlan struct {
	ReplaceAll    bool
	NextSyncToken string
	Members       []Member
	RemovedHrefs  []string
}
